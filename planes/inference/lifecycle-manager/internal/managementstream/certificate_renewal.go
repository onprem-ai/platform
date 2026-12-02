package managementstream

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// renewalRetryDelay is how long a refused or unanswered renewal waits
// before the node asks again on the same connection. The certificate stays
// valid for the remaining third of its lifetime, so there is time.
var renewalRetryDelay = 5 * time.Minute

// certificateRenewal is the inference node certificate's renewal state:
// one request in flight at a time, the new key kept in memory until its
// certificate arrives, and a wake channel that ends the wait when the trust
// bundle changes.
type certificateRenewal struct {
	mu sync.Mutex
	// pendingRequestID and pendingKey are the request in flight.
	pendingRequestID string
	pendingKey       *ecdsa.PrivateKey
	// trustBundleChanged latches one wake token when the desired state
	// replaced the trust bundle, so the due time is re-read at once.
	trustBundleChanged chan struct{}
	// renewed latches one wake token when a renewed certificate was
	// stored: the one answer that ends the retry wait early. A refusal or a
	// certificate that could not be stored leaves the wait to the retry
	// delay, so a control plane that refuses every renewal is asked once per
	// renewalRetryDelay, not in a loop.
	renewed chan struct{}
}

func newCertificateRenewal() *certificateRenewal {
	return &certificateRenewal{
		trustBundleChanged: make(chan struct{}, 1),
		renewed:            make(chan struct{}, 1),
	}
}

func latch(signal chan struct{}) {
	select {
	case signal <- struct{}{}:
	default:
	}
}

// renewalDue is when the stored certificate must be renewed: at once when
// the trust bundle's newest root did not sign it (a root rotation) or when
// it names another node than the one this node runs as (an adopted
// identity), otherwise at two-thirds of its lifetime.
func renewalDue(material *nodeidentity.Material, inferenceNodeID string) (time.Time, string) {
	leaf := material.Leaf()
	if material.InferenceNodeID != inferenceNodeID {
		return time.Time{}, fmt.Sprintf(
			"the certificate names inference node %s, and this node runs as %s", material.InferenceNodeID, inferenceNodeID)
	}
	if newest := nodeidentity.NewestRoot(material.TrustBundleCertificates); newest != nil && !nodeidentity.SignedBy(leaf, newest) {
		return time.Time{}, "the control plane's trust bundle carries a new root certificate that did not sign the current certificate"
	}
	return nodeidentity.RenewalDueAt(leaf), "the certificate reached two-thirds of its lifetime"
}

// renewCertificateWhenDue waits until the certificate is due and sends one
// renewal request on this connection, then waits for the renewed
// certificate to be stored or the retry delay, for as long as the
// connection lives. A refused renewal, or one whose certificate could not be
// stored, is asked for again only after renewalRetryDelay.
func (c *Client) renewCertificateWhenDue(
	ctx context.Context,
	send func(context.Context, *platformv1.InferenceNodeMessage) error,
) {
	for {
		material, err := c.settings.NodeIdentity.Load()
		if err != nil {
			// The connection presented this certificate a moment ago, so a
			// load failure here is a defect of this node's own files.
			c.log.ErrorContext(ctx, "could not read this inference node's certificate to schedule its renewal",
				"error", err.Error())
			c.recordUnexpectedException(ctx, err, "renew this inference node's certificate")
			return
		}
		due, reason := renewalDue(material, c.settings.InferenceNodeID)
		if wait := time.Until(due); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-c.certificates.trustBundleChanged:
				timer.Stop()
				continue
			case <-timer.C:
				continue
			}
		}
		if err := c.requestRenewal(ctx, send, reason); err != nil {
			return
		}
		retry := time.NewTimer(renewalRetryDelay)
		select {
		case <-ctx.Done():
			retry.Stop()
			return
		case <-c.certificates.renewed:
			retry.Stop()
		case <-c.certificates.trustBundleChanged:
			retry.Stop()
		case <-retry.C:
		}
	}
}

// requestRenewal generates a new key on this machine and sends its signing
// request. The key stays in memory until the certificate for it arrives.
func (c *Client) requestRenewal(
	ctx context.Context,
	send func(context.Context, *platformv1.InferenceNodeMessage) error,
	reason string,
) error {
	key, err := nodeidentity.NewKey()
	if err != nil {
		c.recordUnexpectedException(ctx, err, "renew this inference node's certificate")
		return err
	}
	signingRequest, err := nodeidentity.CertificateSigningRequestPEM(key)
	if err != nil {
		c.recordUnexpectedException(ctx, err, "renew this inference node's certificate")
		return err
	}
	requestID := uuid.NewString()
	c.certificates.mu.Lock()
	c.certificates.pendingRequestID = requestID
	c.certificates.pendingKey = key
	c.certificates.mu.Unlock()
	c.log.InfoContext(ctx, "asking the control plane to renew this inference node's certificate",
		"reason", reason, "request_id", requestID)
	return send(ctx, &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_InferenceNodeCertificateRenewal{
			InferenceNodeCertificateRenewal: &platformv1.InferenceNodeCertificateRenewal{
				RequestId:                    requestID,
				CertificateSigningRequestPem: signingRequest,
			},
		},
	})
}

// handleCertificateIssued stores a renewed certificate with the key it was
// issued for, in one rename; the next connection presents it. A refusal or
// a certificate this node cannot use is logged in full and reported, and
// the renewal is asked again after the retry delay.
func (c *Client) handleCertificateIssued(ctx context.Context, issued *platformv1.InferenceNodeCertificateIssued) {
	c.certificates.mu.Lock()
	key := c.certificates.pendingKey
	if issued.GetRequestId() != c.certificates.pendingRequestID || key == nil {
		c.certificates.mu.Unlock()
		c.log.WarnContext(ctx, "ignoring a certificate the control plane issued for a renewal this node is not waiting for",
			"request_id", issued.GetRequestId())
		return
	}
	c.certificates.pendingRequestID = ""
	c.certificates.pendingKey = nil
	c.certificates.mu.Unlock()
	if refusal := issued.GetError(); refusal != nil && issued.GetInferenceNodeCertificatePem() == "" {
		// The control plane's message is kept whole: for its own defect
		// (code unexpected-exception) it names the error report id the
		// operator hands over, and this node asks again after the delay.
		err := fmt.Errorf("the control plane refused to renew this inference node's certificate (%s): %s; "+
			"the node asks again in %s and keeps using its current certificate until it expires",
			refusal.GetCode(), redaction.RedactSensitiveText(refusal.GetMessage(), redaction.DefaultTextLimit), renewalRetryDelay)
		c.log.ErrorContext(ctx, err.Error(), "error_code", refusal.GetCode())
		c.recordUnexpectedException(ctx, err, "renew this inference node's certificate")
		return
	}
	if err := c.storeRenewedCertificate(key, issued.GetInferenceNodeCertificatePem()); err != nil {
		c.log.ErrorContext(ctx, "could not store the renewed inference node certificate", "error", err.Error())
		c.recordUnexpectedException(ctx, err, "renew this inference node's certificate")
		return
	}
	c.countMessage(func(status *Status) { status.CertificateRenewals++ })
	latch(c.certificates.renewed)
	latch(c.membershipChanged)
	latch(c.credentialsChanged)
	c.log.InfoContext(ctx, "stored the renewed inference node certificate; new connections present it",
		"request_id", issued.GetRequestId())
}

// storeRenewedCertificate checks the certificate before it replaces the
// stored one: it names this node and is signed by a root the node trusts.
func (c *Client) storeRenewedCertificate(key *ecdsa.PrivateKey, certificatePEM string) error {
	certificates, err := nodeidentity.ParseCertificates(certificatePEM)
	if err != nil {
		return err
	}
	if len(certificates) == 0 {
		return errors.New("the control plane's answer carries no certificate")
	}
	inferenceNodeID, err := nodeidentity.InferenceNodeIDOf(certificates[0])
	if err != nil {
		return err
	}
	if inferenceNodeID != c.settings.InferenceNodeID {
		return fmt.Errorf("the renewed certificate names inference node %s, but this node is %s",
			inferenceNodeID, c.settings.InferenceNodeID)
	}
	material, err := c.settings.NodeIdentity.Load()
	if err != nil {
		return err
	}
	if _, err := certificates[0].Verify(x509.VerifyOptions{
		Roots:     material.TrustBundle,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return fmt.Errorf("the renewed certificate does not verify with this node's trust bundle: %w", err)
	}
	return c.settings.NodeIdentity.StoreCredentials(key, certificatePEM)
}

// applyTrustBundle stores the trust bundle the desired state carries; a
// changed bundle wakes the renewal, which renews at once when the bundle's
// newest root did not sign the current certificate. Every desired state the
// control plane builds carries its trusted roots, so a bundle that holds no
// certificate is refused with its reason and an error report, and the stored
// bundle stays as it is.
func (c *Client) applyTrustBundle(ctx context.Context, trustBundlePEM []string) {
	changed, err := c.settings.NodeIdentity.ReplaceTrustBundle(trustBundlePEM)
	if err != nil {
		c.log.ErrorContext(ctx, "could not store the trust bundle the control plane sent", "error", err.Error())
		c.recordUnexpectedException(ctx, err, "store the control plane's trust bundle")
		return
	}
	if changed {
		c.log.InfoContext(ctx, "stored the control plane's new trust bundle; new connections verify with it")
		latch(c.certificates.trustBundleChanged)
		latch(c.credentialsChanged)
	}
}

// membershipStopOf classifies a connection failure: a removed node and a
// node without a certificate end the loop; everything else is retried.
func membershipStopOf(err error) *MembershipStop {
	if errors.Is(err, nodeidentity.ErrNoCertificate) {
		return &MembershipStop{Code: membershipStopNotJoined, Message: nodeidentity.NotJoinedMessage}
	}
	if refusal, ok := nodeidentity.RefusalOf(err); ok && refusal.Reason == nodeidentity.ReasonInferenceNodeRemoved {
		return &MembershipStop{Code: membershipStopRemoved, Message: membershipRemovedMessage}
	}
	return nil
}

// statusOf finds the gRPC status inside a wrapped error.
func statusOf(err error) (*status.Status, bool) {
	var carrier interface{ GRPCStatus() *status.Status }
	if !errors.As(err, &carrier) {
		return nil, false
	}
	return carrier.GRPCStatus(), true
}

// refusalMessages are the stream refusals the control plane names by their
// reason, in operator words. The loop keeps retrying through each: the
// condition may clear (a certificate the control plane did not know yet).
var refusalMessages = map[nodeidentity.Reason]string{
	nodeidentity.ReasonInferenceNodeCertificateMissing: "The control plane refused this inference node's connection because it presented " +
		"no certificate. The node keeps retrying; if this lasts, add it again with onprem-ai-node connect and a new join " +
		"token (Servers, Add Inference Node).",
	nodeidentity.ReasonInferenceNodeCertificateNotRecognized: "The control plane does not recognize this inference node's certificate. " +
		"The node keeps retrying; if this lasts, the node was probably added to another control plane: add it again with " +
		"onprem-ai-node connect and a new join token (Servers, Add Inference Node).",
	nodeidentity.ReasonControlPlaneUpdateRequired: "The control plane refused this inference node's connection because " +
		"its software is older than this node's. Update the control plane under Updates; the node keeps retrying and " +
		"connects on its own once the control plane is updated.",
	nodeidentity.ReasonInferenceNodeIdentityMismatch: "The control plane refused this inference node's connection because its " +
		"certificate names another inference node. The node keeps retrying; if this lasts, add it again with onprem-ai-node " +
		"connect and a new join token (Servers, Add Inference Node).",
}

// certificateNotAcceptedMessage is the wording when the control plane does
// not accept this node's certificate (from another root, expired) while the
// connection is being set up. The control plane's edge proxy answers that
// itself, before any service sees the call: with gRPC status UNAUTHENTICATED
// and no refusal reason, or, from an edge that checks the certificate in the
// TLS handshake, with a TLS alert or the connection closed under the node's
// first write when that write raced the alert. All of them read the same to
// the operator, and the wording says what else it can be.
const certificateNotAcceptedMessage = "The control plane closed this inference node's connection while it was being " +
	"set up, which usually means it does not accept this node's certificate. The node keeps retrying; if this lasts, " +
	"the node was probably added to another control plane or its certificate expired: add it again with " +
	"onprem-ai-node connect and a new join token (Servers, Add Inference Node)."

// connectionSetupRefusals are how a certificate refused in the TLS handshake
// reaches the node: the server's TLS alert, or the connection closed under
// the node's first write when that write raced the alert.
var connectionSetupRefusals = []string{
	"remote error: tls: ",
	"write: broken pipe",
	"write: connection reset by peer",
}

// setupFailure marks a failure before the control plane confirmed the
// registration: the only moment a refused certificate can show.
type setupFailure struct{ err error }

func (f *setupFailure) Error() string { return f.err.Error() }
func (f *setupFailure) Unwrap() error { return f.err }

func duringSetup(err error) error { return &setupFailure{err: err} }

// refusalWording is the operator wording of a refusal the loop retries
// through, or empty when the failure is not a refusal of this node.
func refusalWording(err error) string {
	refusal, ok := statusOf(err)
	if !ok {
		return ""
	}
	if refused, ok := nodeidentity.RefusalOf(err); ok {
		return refusalMessages[refused.Reason]
	}
	var setup *setupFailure
	if !errors.As(err, &setup) {
		return ""
	}
	switch refusal.Code() {
	case codes.Unauthenticated:
		// The edge proxy's own refusal of the certificate: it carries no
		// refusal reason, only its status.
		return certificateNotAcceptedMessage
	case codes.Unavailable:
		for _, symptom := range connectionSetupRefusals {
			if strings.Contains(refusal.Message(), symptom) {
				return certificateNotAcceptedMessage
			}
		}
	}
	return ""
}

// noteRefusal records the operator wording of a refusal for readiness and
// the doctor; other failures clear nothing.
func (c *Client) noteRefusal(err error) {
	message := refusalWording(err)
	if message == "" {
		return
	}
	c.mu.Lock()
	changed := c.state.status.LastRefusal != message
	c.state.status.LastRefusal = message
	c.mu.Unlock()
	if changed {
		latch(c.membershipChanged)
	}
}

func (c *Client) clearRefusal() {
	c.mu.Lock()
	c.state.status.LastRefusal = ""
	c.mu.Unlock()
}

// stopForMembership records the stop in the status and logs it once.
func (c *Client) stopForMembership(ctx context.Context, address string, stop *MembershipStop, cause error) {
	c.mu.Lock()
	c.state.status.Membership = stop
	c.mu.Unlock()
	latch(c.membershipChanged)
	c.log.ErrorContext(ctx, stop.Message, "address", address, "code", stop.Code,
		"detail", redaction.RedactSensitiveText(cause.Error(), redaction.DefaultTextLimit))
}

// CredentialsChanged latches one wake token whenever this client stored a
// renewed certificate or a changed trust bundle; a waiter receives it and
// re-reads the node identity.
func (c *Client) CredentialsChanged() <-chan struct{} { return c.credentialsChanged }

// MembershipChanged latches one wake token whenever the membership state in
// Status changes; a waiter receives it and re-reads Status.
func (c *Client) MembershipChanged() <-chan struct{} { return c.membershipChanged }
