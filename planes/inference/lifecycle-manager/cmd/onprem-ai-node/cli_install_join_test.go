package main

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// startJoinFake starts a fake control plane: one address, its edge, where
// the join is told apart from every other connection by its server name.
func startJoinFake(t *testing.T, options ...fakecontrolplane.Option) *fakecontrolplane.Server {
	t.Helper()
	fake, err := fakecontrolplane.Start("", options...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Stop)
	return fake
}

func (f *installFixture) joinSettings() config.Settings {
	return config.Settings{DistributionBaseURL: f.distribution.URL, Version: "0.0.0-test"}
}

// TestInstallJoinsBeforeItDownloads: the join token is traded for the
// certificate before anything is downloaded, the material lands in the data
// directory with the key at 0600, and the enrolled id becomes the node's
// identity.
func TestInstallJoinsBeforeItDownloads(t *testing.T) {
	fake := startJoinFake(t)
	fake.AddJoinToken("___probe___join-token")
	fixture := newInstallFixture(t, "3.2.0")
	fixture.node.set(true, true)
	code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-gateway-address", fake.Address(),
		"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", fake.Authority().Fingerprint())
	if code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	// Before this test opens the database itself (its own reads add
	// journal files the model would rightly count as root's).
	fixture.ownership.assertOneOwnerPerTree(t, fixture.ownershipRunner, "the install with a join")
	out := fixture.stdout.String()
	joinedAt := strings.Index(out, "==> Joined: this machine is inference node")
	fetchedAt := strings.Index(out, "Fetching the latest-release pointer")
	if joinedAt < 0 || fetchedAt < 0 || joinedAt > fetchedAt {
		t.Fatalf("the join did not come before the download:\n%s", out)
	}
	if strings.Contains(out+fixture.stderr.String(), "___probe___join-token") {
		t.Fatal("the join token was printed")
	}
	dataDirectory := filepath.Join(fixture.root, fixture.layout.DataDirectory)
	identity := nodeidentity.In(dataDirectory)
	material, err := identity.Load()
	if err != nil {
		t.Fatalf("the membership was not stored: %v", err)
	}
	info, err := os.Stat(identity.CredentialsPath())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the key file mode = %v (%v), want 0600", info.Mode().Perm(), err)
	}
	store, err := state.Open(filepath.Join(dataDirectory, "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	persisted, err := store.LoadInferenceNodeID(context.Background())
	if err != nil || persisted != material.InferenceNodeID {
		t.Fatalf("the node's identity = %q (%v), want the enrolled %q", persisted, err, material.InferenceNodeID)
	}
	if !fixture.ownership.ranStep(stepJoin) {
		t.Fatal("the join did not run as the service account")
	}
	if enrollments := fake.Enrollments(); len(enrollments) != 1 || enrollments[0].PreviousInferenceNodeID != "" {
		t.Fatalf("enrollments = %+v, want one as a new node", enrollments)
	}
}

// TestInstallWithAnUnknownTokenDownloadsNothing: a refused join
// stops the install with the dialog's next step and nothing downloaded.
func TestInstallWithAnUnknownTokenDownloadsNothing(t *testing.T) {
	fake := startJoinFake(t)
	fixture := newInstallFixture(t, "3.2.0")
	code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-gateway-address", fake.Address(),
		"--join-token", "___probe___not-a-token", "--control-plane-root-certificate-sha256", fake.Authority().Fingerprint())
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, fixture.stderr.String())
	}
	if !strings.Contains(fixture.stderr.String(), "does not know this join token") ||
		!strings.Contains(fixture.stderr.String(), "Servers, Add Inference Node") {
		t.Fatalf("the refusal lacks its next step:\n%s", fixture.stderr.String())
	}
	if fixture.downloads.Load() != 0 {
		t.Fatalf("%d downloads after a refused join, want none", fixture.downloads.Load())
	}
}

// TestInstallStopsBeforeSendingTheTokenWhenTheRootDiffers: the control
// plane's certificate chains to a root it presents other than the pinned one
// (and to none this machine trusts): the address belongs to a different
// control plane, and the install stops before the token is sent, naming the
// address, both roots and the next step.
func TestInstallStopsBeforeSendingTheTokenWhenTheRootDiffers(t *testing.T) {
	fake := startJoinFake(t)
	fake.AddJoinToken("___probe___join-token")
	other, err := testpki.NewAuthority("a machine in the middle")
	if err != nil {
		t.Fatal(err)
	}
	fixture := newInstallFixture(t, "3.2.0")
	code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-gateway-address", fake.Address(),
		"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", other.Fingerprint())
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	for _, want := range []string{
		fake.Address() + " belongs to a different control plane: its certificate is issued by another root (SHA-256 " +
			fake.Authority().Fingerprint() + "), not by the root this command pins (" + other.Fingerprint() + ").",
		"Nothing was installed.",
		"copy a fresh install command from Servers, Add Inference Node.",
	} {
		if !strings.Contains(fixture.stderr.String(), want) {
			t.Fatalf("stderr lacks %q:\n%s", want, fixture.stderr.String())
		}
	}
	if len(fake.Enrollments()) != 0 {
		t.Fatalf("the token reached the control plane: %+v", fake.Enrollments())
	}
	if fixture.downloads.Load() != 0 {
		t.Fatal("the install downloaded after a pinning mismatch")
	}
}

// TestInstallWithoutAJoinTokenNamesTheDialog: a machine without a
// certificate cannot install without a token, and the message says where
// the command comes from.
func TestInstallWithoutAJoinTokenNamesTheDialog(t *testing.T) {
	fixture := newInstallFixture(t, "3.2.0")
	if code := fixture.run(t, "--control-plane-gateway-address", "cp.example.com:8451"); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(fixture.stderr.String(), "Servers, Add Inference Node") {
		t.Fatalf("stderr does not name the dialog:\n%s", fixture.stderr.String())
	}
	if fixture.downloads.Load() != 0 {
		t.Fatal("the install downloaded without a join")
	}
}

// TestInstallReadsTheJoinTokenFile: the bootstrap's file carries both
// values; giving the file and a flag together is a usage error.
func TestInstallReadsTheJoinTokenFile(t *testing.T) {
	fake := startJoinFake(t)
	fake.AddJoinToken("___probe___join-token")
	fixture := newInstallFixture(t, "3.2.0")
	fixture.node.set(true, true)
	file := filepath.Join(t.TempDir(), "join-token")
	if err := os.WriteFile(file, []byte("join_token=___probe___join-token\nca_sha256="+fake.Authority().Fingerprint()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-gateway-address", fake.Address(), "--join-token", "x", "--join-token-file", file); code != 2 {
		t.Fatalf("file and flag together: exit %d, want 2", code)
	}
	if code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-gateway-address", fake.Address(), "--join-token-file", file); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if len(fake.Enrollments()) != 1 {
		t.Fatalf("enrollments = %d, want 1", len(fake.Enrollments()))
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Fatalf("the join token file survived the join: %v", err)
	}
}

// TestTheJoinNegotiatesTLS13WithTheHybridKeyExchangeAndNoClientCertificate:
// the enrollment connection, read from the fake's side.
func TestTheJoinNegotiatesTLS13WithTheHybridKeyExchangeAndNoClientCertificate(t *testing.T) {
	fake := startJoinFake(t)
	fake.AddJoinToken("___probe___join-token")
	fixture := newInstallFixture(t, "3.2.0")
	fixture.node.set(true, true)
	if code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-gateway-address", fake.Address(),
		"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", fake.Authority().Fingerprint()); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	handshakes := fake.Handshakes()
	if len(handshakes) != 1 {
		t.Fatalf("handshakes = %d, want the one join", len(handshakes))
	}
	if handshakes[0].ServerName != "" {
		t.Fatalf("the join to an IP address sent server name %q, want none", handshakes[0].ServerName)
	}
	if handshakes[0].Version != tls.VersionTLS13 || handshakes[0].CurveID != tls.X25519MLKEM768 || handshakes[0].PresentedClientCertificate {
		t.Fatalf("the join negotiated %+v", handshakes[0])
	}
}

// TestTheJoinSendsTheDialledHostName: joining by host name sends it as the
// TLS server name and verifies the certificate against it through the
// pinned root; the bare-IP join above sends none.
func TestTheJoinSendsTheDialledHostName(t *testing.T) {
	fake := startJoinFake(t)
	fake.AddJoinToken("___probe___join-token")
	fixture := newInstallFixture(t, "3.2.0")
	fixture.node.set(true, true)
	_, port, err := net.SplitHostPort(fake.Address())
	if err != nil {
		t.Fatal(err)
	}
	if code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-gateway-address", net.JoinHostPort("localhost", port),
		"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", fake.Authority().Fingerprint()); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	handshakes := fake.Handshakes()
	if len(handshakes) != 1 || handshakes[0].ServerName != "localhost" {
		t.Fatalf("handshakes = %+v, want the one join sending server name localhost", handshakes)
	}
}

// TestNodeRunJoinsFromAJoinTokenFileOnlyWithoutACertificate: a node with no
// certificate joins before it runs and the file is deleted; a node that
// already holds one ignores the file and leaves it, so a launcher may pass it
// on every start.
func TestNodeRunJoinsFromAJoinTokenFileOnlyWithoutACertificate(t *testing.T) {
	fake := startJoinFake(t)
	fake.AddJoinToken("___probe___join-token")
	dataDirectory := t.TempDir()
	settings := config.Settings{
		InferenceNodeDataDirectory:     dataDirectory,
		InferenceNodeDatabasePath:      filepath.Join(dataDirectory, "inference-node.sqlite"),
		BootstrapControlPlaneAddresses: []string{fake.Address()},
	}
	file := filepath.Join(t.TempDir(), "join-token")
	write := func() {
		t.Helper()
		if err := os.WriteFile(file, []byte("join_token=___probe___join-token\nca_sha256="+fake.Authority().Fingerprint()+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if err := joinBeforeRunning(settings, file); err != nil {
		t.Fatalf("join before running: %v", err)
	}
	if len(fake.Enrollments()) != 1 {
		t.Fatalf("enrollments = %d, want 1", len(fake.Enrollments()))
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Fatalf("the join token file survived the join: %v", err)
	}
	joined, err := nodeidentity.In(dataDirectory).HasCertificate()
	if err != nil || !joined {
		t.Fatalf("certificate after the join: %v, %v", joined, err)
	}

	write()
	if err := joinBeforeRunning(settings, file); err != nil {
		t.Fatalf("second start: %v", err)
	}
	if len(fake.Enrollments()) != 1 {
		t.Fatalf("a node that already joined joined again: %d enrollments", len(fake.Enrollments()))
	}
	if _, err := os.Lstat(file); err != nil {
		t.Fatalf("a node that already joined consumed the file: %v", err)
	}
}

// TestNodeRunWithoutAJoinTokenFileJoinsNothing: no file, no join attempt.
func TestNodeRunWithoutAJoinTokenFileJoinsNothing(t *testing.T) {
	if err := joinBeforeRunning(config.Settings{InferenceNodeDataDirectory: t.TempDir()}, ""); err != nil {
		t.Fatalf("join before running without a file: %v", err)
	}
}

// A machine that kept the identity of another control plane (its data
// directory survived an uninstall) is not installed over with a join token
// for a new one: the token was ignored, and the node came up trusting the old
// root and failed to connect forever after reporting SUCCESS (found on
// host-a). The install refuses before it downloads anything, naming the
// way to move the machine.
func TestInstallWithAnotherControlPlanesIdentityRefusesBeforeDownloading(t *testing.T) {
	fake := startJoinFake(t)
	fake.AddJoinToken("___probe___join-token")
	fixture := newJoinedInstallFixture(t, "3.2.0")
	otherRoot := strings.Repeat("ab", 32)
	if fake.Authority().Fingerprint() == otherRoot {
		t.Fatal("the fixture's root happens to be the other root")
	}
	code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-gateway-address", fake.Address(),
		"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", otherRoot)
	if code == 0 {
		t.Fatalf("the install succeeded over another control plane's identity:\n%s", fixture.stdout.String())
	}
	out := fixture.stdout.String() + fixture.stderr.String()
	for _, want := range []string{"already joined another control plane", "onprem-ai-node connect --remove-data --reset-identity", "onprem-ai-node uninstall"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the refusal does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Fetching the latest-release pointer") || strings.Contains(out, "downloading:") {
		t.Fatalf("the refused install downloaded:\n%s", out)
	}
	if len(fake.Enrollments()) != 0 {
		t.Fatalf("the refused install joined: %+v", fake.Enrollments())
	}
}
