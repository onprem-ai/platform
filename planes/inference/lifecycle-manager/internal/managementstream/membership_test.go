package managementstream

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"google.golang.org/grpc/codes"
)

// waitForClient waits until the condition holds, re-checking after every
// membership change the client latches, bounded.
func waitForClient(t *testing.T, client *Client, condition func() bool, description string) {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for !condition() {
		select {
		case <-client.MembershipChanged():
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s; status %+v", description, client.Status())
		}
	}
}

func waitForFake(t *testing.T, fake *fakecontrolplane.Server, condition func() bool, description string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := fake.WaitForMembership(ctx, condition); err != nil {
		t.Fatalf("%s: %v", description, err)
	}
}

// TestTheManagementStreamNegotiatesTLS13WithTheHybridPostQuantumKeyExchange
// asserts the negotiated connection from the fake control plane's own side,
// not the configuration: TLS 1.3, X25519MLKEM768, and the node's certificate
// presented and verified.
func TestTheManagementStreamNegotiatesTLS13WithTheHybridPostQuantumKeyExchange(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))
	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")

	handshakes := fake.Handshakes()
	if len(handshakes) == 0 {
		t.Fatal("the fake recorded no handshake")
	}
	for _, handshake := range handshakes {
		if handshake.Version != tls.VersionTLS13 {
			t.Fatalf("negotiated TLS version %x, want TLS 1.3", handshake.Version)
		}
		if handshake.CurveID != tls.X25519MLKEM768 {
			t.Fatalf("negotiated key exchange %s, want X25519MLKEM768", handshake.CurveID)
		}
		if handshake.PresentedInferenceNodeID != nodeID {
			t.Fatalf("the presented certificate names %q, want %q", handshake.PresentedInferenceNodeID, nodeID)
		}
	}
}

// TestARemovedNodeStopsRetryingAndSaysSoOnce: the control plane refuses a
// removed node's stream with inference-node-removed; the loop ends with the
// operator's next step instead of retrying forever.
func TestARemovedNodeStopsRetryingAndSaysSoOnce(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	fake.RemoveInferenceNode(nodeID)
	logs := &recordedLogs{}
	settings := withNodeIdentity(t, testSettings(nodeID))
	client := New(settings, store, nodeevents.New(store, nodeID, nil), slog.New(logs))

	runError := client.Run(context.Background())
	if !errors.Is(runError, ErrMembershipStopped) {
		t.Fatalf("Run() = %v, want the membership stop", runError)
	}
	membership := client.Status().Membership
	if membership == nil || membership.Code != "inference-node-removed" ||
		!strings.Contains(membership.Message, "run onprem-ai-node connect with a new join token") {
		t.Fatalf("membership = %+v, want the removed-node wording", membership)
	}
	if fake.ConnectionCount() != 0 {
		t.Fatalf("the fake confirmed %d streams for a removed node", fake.ConnectionCount())
	}
	removedLines := 0
	for _, message := range logs.snapshot() {
		if strings.HasPrefix(message, "This inference node was removed from the control plane") {
			removedLines++
		}
	}
	if removedLines != 1 {
		t.Fatalf("the removal was logged %d times, want once", removedLines)
	}
}

// TestOtherRefusalsKeepTheRetryGoing: a coded refusal that is not the
// removal is retried, and its operator wording is reported while it lasts.
func TestOtherRefusalsKeepTheRetryGoing(t *testing.T) {
	fake := startFake(t)
	fake.RefuseStreamsWith(codes.PermissionDenied, nodeidentity.ReasonInferenceNodeCertificateNotRecognized,
		"The inference node's certificate (naming ___probe___) was not issued by this control plane.")
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, cancel, done := startClient(t, store, testSettings(nodeID))
	// Three refused streams prove the loop goes on past the refusal.
	waitForFake(t, fake, func() bool { return fake.StreamRefusals() >= 3 }, "the loop to retry after the refusal")
	waitForClient(t, client, func() bool { return client.Status().LastRefusal != "" }, "the refusal wording")
	if !strings.Contains(client.Status().LastRefusal, "does not recognize this inference node's certificate") {
		t.Fatalf("refusal = %q", client.Status().LastRefusal)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v, want nil after cancellation", err)
	}
	if client.Status().Membership != nil {
		t.Fatalf("membership = %+v, want the loop still running until cancelled", client.Status().Membership)
	}
}

// TestARefusalMessageAloneIsNotReadAsAReason: the node reads a refusal from
// its ErrorInfo reason, never from its message. A status whose message starts
// with the removal's lowercase code, and carries no reason, is not the
// removal: the node keeps retrying and holds no operator wording for it.
// Reading the code back out of the message fails this test.
func TestARefusalMessageAloneIsNotReadAsAReason(t *testing.T) {
	fake := startFake(t)
	fake.RefuseStreamsWithoutReason(codes.PermissionDenied, "inference-node-removed: inference node removed")
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, cancel, done := startClient(t, store, testSettings(nodeID))
	// Three refused streams prove the loop goes on past the refusal.
	waitForFake(t, fake, func() bool { return fake.StreamRefusals() >= 3 }, "the loop to retry after the refusal")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v, want nil after cancellation: the message alone must not stop the node", err)
	}
	if membership := client.Status().Membership; membership != nil {
		t.Fatalf("membership = %+v, want no membership stop from a message without a reason", membership)
	}
	if refusal := client.Status().LastRefusal; refusal != "" {
		t.Fatalf("refusal = %q, want no operator wording for a refusal without a reason", refusal)
	}
}

// TestANodeWithoutACertificateStopsWithTheJoinStep: no certificate means no
// connection at all, and the reason names Add Inference Node.
func TestANodeWithoutACertificateStopsWithTheJoinStep(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	settings := testSettings(nodeID)
	settings.NodeIdentity = nodeidentity.In(t.TempDir())
	client := New(settings, store, nodeevents.New(store, nodeID, nil), nil)
	if err := client.Run(context.Background()); !errors.Is(err, ErrMembershipStopped) {
		t.Fatalf("Run() = %v, want the membership stop", err)
	}
	if membership := client.Status().Membership; membership == nil ||
		!strings.Contains(membership.Message, "Servers, Add Inference Node") {
		t.Fatalf("membership = %+v, want the join step", membership)
	}
	if len(fake.Handshakes()) != 0 {
		t.Fatal("a node without a certificate opened a connection")
	}
}

// TestTheCertificateRenewsAtTwoThirdsOfItsLifetime: a certificate past
// two-thirds of its life is renewed over the stream with a NEW key; the new
// certificate and key replace the stored pair, and the next connection
// presents the new certificate.
func TestTheCertificateRenewsAtTwoThirdsOfItsLifetime(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	identity, err := authority.NodeIdentityValid(t.TempDir(), nodeID,
		time.Now().Add(-21*24*time.Hour), time.Now().Add(9*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	before, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	settings := testSettings(nodeID)
	settings.NodeIdentity = identity
	client, _, _ := startClient(t, store, settings)

	waitForClient(t, client, func() bool { return client.Status().CertificateRenewals >= 1 }, "the renewal")
	if len(fake.Renewals()) != 1 {
		t.Fatalf("the fake answered %d renewals, want 1", len(fake.Renewals()))
	}
	after, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	if after.Leaf().SerialNumber.Cmp(before.Leaf().SerialNumber) == 0 {
		t.Fatal("the stored certificate was not replaced")
	}
	if after.Leaf().PublicKey.(*ecdsa.PublicKey).Equal(before.Leaf().PublicKey) {
		t.Fatal("the renewal kept the old key; it must generate a new one")
	}
	if !after.Leaf().NotAfter.After(before.Leaf().NotAfter) {
		t.Fatal("the renewed certificate does not outlive the old one")
	}
	// The renewed certificate is not due, so the connection asks no more.
	if len(fake.Renewals()) != 1 {
		t.Fatalf("renewals = %d after storing a fresh certificate", len(fake.Renewals()))
	}
}

// TestANewRootInTheTrustBundleRenewsTheCertificateAtOnce: during a root
// rotation the desired state's trust bundle carries the successor; the
// bundle is stored and the certificate the old root signed is renewed.
func TestANewRootInTheTrustBundleRenewsTheCertificateAtOnce(t *testing.T) {
	oldRoot, err := testpki.NewAuthorityValidFrom("old root", time.Now().Add(-48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	newRoot, err := testpki.NewAuthority("new root")
	if err != nil {
		t.Fatal(err)
	}
	// The control plane's endpoint still presents a certificate from the
	// old root; the fake issues from the new one.
	fake := startFake(t, fakecontrolplane.WithAuthority(oldRoot))
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	identity, err := oldRoot.NodeIdentity(t.TempDir(), nodeID)
	if err != nil {
		t.Fatal(err)
	}
	settings := testSettings(nodeID)
	settings.NodeIdentity = identity
	client, _, _ := startClient(t, store, settings)
	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")
	if len(fake.Renewals()) != 0 {
		t.Fatal("a current certificate was renewed")
	}

	fake.PushDesiredState(&platformv1.DesiredState{
		InferenceNodeId:      nodeID,
		DesiredStateRevision: 1,
		Connections:          &platformv1.ConnectionSpec{TrustBundlePem: []string{oldRoot.PEM, newRoot.PEM}},
	})
	waitForFake(t, fake, func() bool { return len(fake.Renewals()) >= 1 }, "the renewal after the new root arrived")
	material, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(material.TrustBundleCertificates) != 2 {
		t.Fatalf("the stored trust bundle holds %d roots, want both", len(material.TrustBundleCertificates))
	}
}

// TestAnAdoptedIdentityRenewsTheCertificateForIt: after an identity
// adoption the node runs as the adopted id while its certificate still names
// the id it was minted with; it asks for a certificate naming the adopted id
// on the first stream.
func TestAnAdoptedIdentityRenewsTheCertificateForIt(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	mintedID := "00000000-0000-4000-8000-0000000000aa"
	identity, err := authority.NodeIdentity(t.TempDir(), mintedID)
	if err != nil {
		t.Fatal(err)
	}
	settings := testSettings(nodeID)
	settings.NodeIdentity = identity
	client, _, _ := startClient(t, store, settings)
	waitForClient(t, client, func() bool { return client.Status().CertificateRenewals >= 1 }, "the renewal for the adopted id")
	material, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	if material.InferenceNodeID != nodeID {
		t.Fatalf("the stored certificate names %s, want the adopted %s", material.InferenceNodeID, nodeID)
	}
}

func (r *recordedLogs) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.messages...)
}

// TestACertificateTheControlPlaneDoesNotAcceptIsRetriedWithItsWording: a
// certificate from another root is refused by the control plane's edge
// proxy (gRPC status UNAUTHENTICATED, no refusal reason); the loop retries,
// and readiness names the certificate.
func TestACertificateTheControlPlaneDoesNotAcceptIsRetriedWithItsWording(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	stranger, err := testpki.NewAuthority("another control plane's root")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := stranger.NodeIdentity(t.TempDir(), nodeID)
	if err != nil {
		t.Fatal(err)
	}
	// The node trusts the fake's root, so it is the fake that refuses.
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identity.ReplaceTrustBundle([]string{authority.PEM}); err != nil {
		t.Fatal(err)
	}
	settings := testSettings(nodeID)
	settings.NodeIdentity = identity
	client, cancel, done := startClient(t, store, settings)
	waitForClient(t, client, func() bool { return client.Status().LastRefusal != "" }, "the certificate refusal wording")
	if client.Status().LastRefusal != certificateNotAcceptedMessage {
		t.Fatalf("refusal = %q", client.Status().LastRefusal)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v, want nil: the loop kept retrying until cancelled", err)
	}
}

// TestARefusedRenewalKeepsTheCertificateAndNamesTheErrorReport: the control
// plane's defect names its error report id; the node keeps its certificate,
// logs the whole message, and reports it.
func TestARefusedRenewalKeepsTheCertificateAndNamesTheErrorReport(t *testing.T) {
	fake := startFake(t)
	fake.RefuseRenewalsWith(&platformv1.ErrorDetail{Code: "unexpected-exception",
		Message: "An error report has been generated: 0193aaaa-0000-7000-8000-000000000001"})
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	identity, err := authority.NodeIdentityValid(t.TempDir(), nodeID,
		time.Now().Add(-21*24*time.Hour), time.Now().Add(9*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	before, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	reported := make(chan string, 1)
	settings := testSettings(nodeID)
	settings.NodeIdentity = identity
	startClient(t, store, settings, func(client *Client) {
		client.SetUnexpectedExceptionRecorder(func(_ context.Context, err error, _ string) string {
			select {
			case reported <- err.Error():
			default:
			}
			return "___probe___report"
		})
	})
	select {
	case message := <-reported:
		if !strings.Contains(message, "0193aaaa-0000-7000-8000-000000000001") || !strings.Contains(message, "unexpected-exception") {
			t.Fatalf("report = %q, want the control plane's error report id", message)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the refused renewal was not reported")
	}
	after, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	if after.Leaf().SerialNumber.Cmp(before.Leaf().SerialNumber) != 0 {
		t.Fatal("a refused renewal replaced the certificate")
	}
}

// TestARefusedRenewalIsAskedForAgainOnlyAfterTheRetryDelay: a refused
// renewal does not end the wait early. The node asks once, then once per
// renewalRetryDelay, not in a loop on the refusal (#113); and it writes one
// report per refusal it received, not one per turn of a loop.
func TestARefusedRenewalIsAskedForAgainOnlyAfterTheRetryDelay(t *testing.T) {
	const delay = 300 * time.Millisecond
	const window = 1500 * time.Millisecond
	previousDelay := renewalRetryDelay
	renewalRetryDelay = delay
	t.Cleanup(func() { renewalRetryDelay = previousDelay })

	fake := startFake(t)
	fake.RefuseRenewalsWith(&platformv1.ErrorDetail{Code: "inference-node-certificate-renewal-unavailable",
		Message: "___probe___ this control-plane backend instance cannot renew certificates"})
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	identity, err := authority.NodeIdentityValid(t.TempDir(), nodeID,
		time.Now().Add(-21*24*time.Hour), time.Now().Add(9*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	reports := make(chan struct{}, 10000)
	settings := testSettings(nodeID)
	settings.NodeIdentity = identity
	startClient(t, store, settings, func(client *Client) {
		client.SetUnexpectedExceptionRecorder(func(context.Context, error, string) string {
			reports <- struct{}{}
			return "___probe___report"
		})
	})
	waitForFake(t, fake, func() bool { return len(fake.Renewals()) >= 1 }, "the first renewal request")
	first := time.Now()
	// The bounded window the retry delay governs: a fixed time span is the
	// assertion itself here (how many requests fit into it), not a wait for
	// work to finish.
	<-time.After(window)
	elapsed := time.Since(first)
	asked := len(fake.Renewals())
	// One request at the start, then one per delay: allow one more for the
	// timer and the transport.
	if limit := int(elapsed/delay) + 2; asked > limit {
		t.Fatalf("the node asked for %d renewals in %s with a %s retry delay, want at most %d: "+
			"a refusal must not end the wait early", asked, elapsed.Round(time.Millisecond), delay, limit)
	}
	if asked < 2 {
		t.Fatalf("the node asked for %d renewals in %s, want it to ask again after the %s retry delay",
			asked, elapsed.Round(time.Millisecond), delay)
	}
	if reported := len(reports); reported > asked {
		t.Fatalf("%d reports for %d refused renewals, want at most one per refusal", reported, asked)
	}
}

// TestTheManagementStreamSendsTheDialledHostNameAndNoneForAnIP: the TLS
// server name is the host of the address the node dials, so a router in
// front of several control planes can pass the connection on by it; an IP
// address carries none.
func TestTheManagementStreamSendsTheDialledHostNameAndNoneForAnIP(t *testing.T) {
	for _, testCase := range []struct {
		host       string
		serverName string
	}{{"127.0.0.1", ""}, {"localhost", "localhost"}} {
		t.Run(testCase.host, func(t *testing.T) {
			fake := startFake(t)
			_, port, err := net.SplitHostPort(fake.Address())
			if err != nil {
				t.Fatal(err)
			}
			store, nodeID, _ := openStoreWithEndpoints(t, net.JoinHostPort(testCase.host, port))
			client, _, _ := startClient(t, store, testSettings(nodeID))
			testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")
			for _, handshake := range fake.Handshakes() {
				if handshake.ServerName != testCase.serverName {
					t.Fatalf("the node sent server name %q, want %q", handshake.ServerName, testCase.serverName)
				}
			}
		})
	}
}

// TestATrustBundleWithoutACertificateIsRefusedAndReported: every desired
// state the control plane builds carries its trusted roots, so one that
// holds no certificate is a defect. The node keeps the bundle it stored,
// and the refusal reaches an error report with its reason.
func TestATrustBundleWithoutACertificateIsRefusedAndReported(t *testing.T) {
	nodeID := "00000000-0000-4000-8000-0000000000bb"
	settings := withNodeIdentity(t, testSettings(nodeID))
	before, err := settings.NodeIdentity.Load()
	if err != nil {
		t.Fatal(err)
	}
	recorder := &recordingFailureRecorder{}
	client := New(settings, nil, nil, nil)
	client.SetUnexpectedExceptionRecorder(recorder.record)

	client.applyTrustBundle(context.Background(), nil)

	operation, recorded := recorder.recorded()
	if recorded == nil || !strings.Contains(recorded.Error(), "holds no certificate") {
		t.Fatalf("the recorded error = %v, want the empty bundle's reason", recorded)
	}
	if operation != "store the control plane's trust bundle" {
		t.Fatalf("the recorded operation = %q", operation)
	}
	after, err := settings.NodeIdentity.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(after.TrustBundleCertificates) != len(before.TrustBundleCertificates) ||
		len(after.TrustBundleCertificates) == 0 {
		t.Fatalf("the stored trust bundle holds %d roots, want the %d it held before",
			len(after.TrustBundleCertificates), len(before.TrustBundleCertificates))
	}
}
