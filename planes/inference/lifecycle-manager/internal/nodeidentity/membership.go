package nodeidentity

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// The codes of the node's own membership failures (Failure.Code): the
// refusal reasons' lowercase spellings, and the failures the node finds
// itself. Contract vocabulary shared with the control plane.
const (
	CodeJoinTokenUnknown                = "join-token-unknown" //nolint:gosec // a failure code, contract vocabulary; not a credential
	codeJoinTokenExpired                = "join-token-expired" //nolint:gosec // a failure code, contract vocabulary; not a credential
	codeJoinTokenWrongPurpose           = "join-token-wrong-purpose"
	CodeJoinTokenUsed                   = "join-token-used"
	CodePreviousInferenceNodeNotRemoved = "previous-inference-node-not-removed"
	// CodeInferenceNodeStillMember: the control plane still holds this node as
	// an active member, so there is nothing to join; the join token stays unused.
	CodeInferenceNodeStillMember          = "inference-node-still-a-member"
	CodePreviousInferenceNodeProofInvalid = "previous-inference-node-proof-invalid"
	CodeCertificateSigningRequestInvalid  = "certificate-signing-request-invalid"
	codeServerCertificateRefused          = "server-certificate-refused"
	// CodeControlPlaneUnreachable is a join that got no answer of the control plane.
	CodeControlPlaneUnreachable           = "control-plane-unreachable"
	codeEnrollmentResponseInvalid         = "enrollment-response-invalid"
	codeEnrollmentRefusedForAnotherReason = "enrollment-refused"
)

// Failure is a membership failure classified for the operator: an expected
// one names the next step; an unexpected one is a defect the caller reports.
type Failure struct {
	Code     string
	Message  string
	Expected bool
}

func (f *Failure) Error() string { return f.Message }

// EnrollRequest is one join.
type EnrollRequest struct {
	// ControlPlaneAddress is the control-plane machine to join, host:port
	// (controlplaneaddress.ParseList): the address every connection dials. Its
	// host is the TLS server name sent and the name the server certificate
	// must carry.
	ControlPlaneAddress string
	// JoinToken is the secret from the join command; it never appears in an
	// error or a log line.
	JoinToken string
	// PinnedRootFingerprint is --control-plane-root-certificate-sha256, normalized.
	PinnedRootFingerprint string
	// Previous is the identity a removed node holds and asks to come back
	// as: the join sends its id, its certificate, and a signature by its key
	// over the join token and the new key. Nil for a new node.
	Previous *Material
	// Dial opens the enrollment connection to the control plane (the
	// inference node transport's enrollment connection, which verifies the
	// control plane by the pinned root on both of its layers); pin.verify is
	// its server rule for the outer layer, so a refusal reaches the operator
	// in the pin's words. It answers the dial options of the connection.
	Dial func(verifyOuter func(tls.ConnectionState) error) []grpc.DialOption
	// ExplainCertificateRefusal, when set, explains a refused server
	// certificate in the connection's own terms: through a forward proxy, a
	// proxy that decrypts TLS. Nil passes the refusal through.
	ExplainCertificateRefusal func(address string, refusal error) error
	// Target is the dial target for the address (grpctransport.Target);
	// empty dials the address as written.
	Target string
}

// EnrollResult is a successful join: the material to store and the id the
// node runs as from now on.
type EnrollResult struct {
	InferenceNodeID string
	Enrollment      Enrollment
}

// Enroll joins a control plane. It generates a new key on this machine,
// opens TLS 1.3 to the control plane without a client certificate, and
// verifies the server BEFORE anything is sent (VerifyServerCertificate: the
// certificate names the address and chains to the system's roots or to the
// root the join command pinned): the join token travels only over a
// connection to the control plane the operator named. The returned material
// is verified (the certificate belongs to the new key, names an inference
// node, and is signed by a root in the returned trust bundle) but not
// stored; the caller stores it once it decided the join stands.
func Enroll(ctx context.Context, request EnrollRequest) (*EnrollResult, error) {
	key, err := NewKey()
	if err != nil {
		return nil, err
	}
	signingRequest, err := CertificateSigningRequestPEM(key)
	if err != nil {
		return nil, err
	}
	previousInferenceNodeID, previousCertificatePEM, previousProof := "", "", []byte(nil)
	if request.Previous != nil {
		previousInferenceNodeID = request.Previous.InferenceNodeID
		previousCertificatePEM, previousProof, err = request.Previous.RejoinProof(request.JoinToken, &key.PublicKey)
		if err != nil {
			return nil, err
		}
	}
	response, err := callEnroll(ctx, request, &platformv1.EnrollInferenceNodeRequest{
		JoinToken:                           request.JoinToken,
		CertificateSigningRequestPem:        signingRequest,
		PreviousInferenceNodeId:             previousInferenceNodeID,
		PreviousInferenceNodeCertificatePem: previousCertificatePEM,
		PreviousInferenceNodeProof:          previousProof,
	})
	if err != nil {
		return nil, err
	}
	result, err := verifiedEnrollment(key, response, request.PinnedRootFingerprint)
	if err != nil {
		return nil, &Failure{Code: codeEnrollmentResponseInvalid, Message: fmt.Sprintf(
			"the control plane at %s answered the join with material this inference node cannot use: %v. "+
				"This is a defect, not something to fix on this machine", request.ControlPlaneAddress, err)}
	}
	return result, nil
}

// CheckEnrollment asks the control plane whether it would take this join, and
// changes nothing there: the call carries the join token and no certificate
// request, so the control plane checks the token, refuses the call for the missing
// request and leaves the token unused. nil when it does so: its services run and
// the token is good. Any other refusal is the one the join would get.
func CheckEnrollment(ctx context.Context, request EnrollRequest) error {
	_, err := callEnroll(ctx, request, &platformv1.EnrollInferenceNodeRequest{JoinToken: request.JoinToken})
	var refusal *Failure
	if errors.As(err, &refusal) && refusal.Code == CodeCertificateSigningRequestInvalid {
		return nil
	}
	if err == nil {
		return fmt.Errorf("the control plane at %s took a join without a certificate request", request.ControlPlaneAddress)
	}
	return err
}

// callEnroll makes one EnrollInferenceNode call. The control plane proves itself
// before anything is sent (rootPin).
func callEnroll(ctx context.Context, request EnrollRequest, call *platformv1.EnrollInferenceNodeRequest) (*platformv1.EnrollInferenceNodeResponse, error) {
	pin := &rootPin{fingerprint: request.PinnedRootFingerprint, address: request.ControlPlaneAddress,
		explain: request.ExplainCertificateRefusal}
	target := request.Target
	if target == "" {
		target = request.ControlPlaneAddress
	}
	if request.Dial == nil {
		return nil, errors.New("the join has no connection to dial the control plane with")
	}
	connection, err := grpc.NewClient(target, request.Dial(pin.verify)...)
	if err != nil {
		return nil, fmt.Errorf("could not prepare the connection to the control plane at %s: %w", request.ControlPlaneAddress, err)
	}
	defer func() { _ = connection.Close() }()
	response, err := platformv1.NewInferenceNodeEnrollmentServiceClient(connection).EnrollInferenceNode(ctx, call, grpc.WaitForReady(false))
	if refused := pin.mismatch(); refused != nil {
		return nil, refused
	}
	if err != nil {
		return nil, enrollmentRefusal(request.ControlPlaneAddress, call.GetPreviousInferenceNodeId(), err)
	}
	return response, nil
}

// rootPin verifies one joining handshake and remembers why it refused, so
// the refusal reaches the operator in its own words rather than as the
// transport's "connection closed". The join token is sent only once the
// server passed.
type rootPin struct {
	fingerprint string
	// address is the control-plane address the operator wrote: the name
	// the server certificate must carry.
	address string
	// explain rewords a refusal for the connection it happened on (a
	// decrypting proxy); nil keeps it.
	explain func(address string, refusal error) error
	mu      sync.Mutex
	refused *Failure
}

func (p *rootPin) mismatch() *Failure {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refused
}

func (p *rootPin) refuse(failure *Failure) error {
	p.mu.Lock()
	p.refused = failure
	p.mu.Unlock()
	return errors.New(failure.Message)
}

// verify applies the one server rule (VerifyServerCertificate): the
// certificate names the dialled address and chains to the system's roots or
// to the control plane's own root. The own root is the presented certificate
// whose fingerprint the install command pinned: a root found by fingerprint
// is trusted only as the anchor of a chain that verifies, never on its own.
// A control plane serving a public certificate need not present its own root
// at all.
func (p *rootPin) verify(state tls.ConnectionState) error {
	ownRoots := PresentedPinnedRoots(state.PeerCertificates, p.fingerprint)
	if err := VerifyServerCertificate(state.PeerCertificates, p.address, ownRoots); err != nil {
		if p.explain != nil {
			err = p.explain(p.address, err)
		}
		return p.refuse(&Failure{Code: codeServerCertificateRefused, Expected: true, Message: err.Error()})
	}
	return nil
}

// verifiedEnrollment checks the answer before anything is stored.
func verifiedEnrollment(key *ecdsa.PrivateKey, response *platformv1.EnrollInferenceNodeResponse, pinnedRootFingerprint string) (*EnrollResult, error) {
	certificates, err := ParseCertificates(response.GetInferenceNodeCertificatePem())
	if err != nil {
		return nil, fmt.Errorf("the inference node certificate: %w", err)
	}
	if len(certificates) == 0 {
		return nil, errors.New("the answer carries no inference node certificate")
	}
	leaf := certificates[0]
	inferenceNodeID, err := InferenceNodeIDOf(leaf)
	if err != nil {
		return nil, err
	}
	if inferenceNodeID != response.GetInferenceNodeId() {
		return nil, fmt.Errorf("the certificate names inference node %s, but the answer says %s",
			inferenceNodeID, response.GetInferenceNodeId())
	}
	var roots []*x509.Certificate
	for _, entry := range response.GetTrustBundlePem() {
		parsed, err := ParseCertificates(entry)
		if err != nil {
			return nil, fmt.Errorf("the trust bundle: %w", err)
		}
		roots = append(roots, parsed...)
	}
	signed := false
	for _, root := range roots {
		if SignedBy(leaf, root) {
			signed = true
		}
	}
	if !signed {
		return nil, errors.New("no root in the trust bundle signed the inference node certificate")
	}
	if !key.PublicKey.Equal(leaf.PublicKey) {
		return nil, errors.New("the inference node certificate is not for the key this node generated")
	}
	if pinnedRootFingerprint != "" && !bundleHolds(roots, pinnedRootFingerprint) {
		return nil, errors.New("the trust bundle does not hold the root certificate the join command names")
	}
	return &EnrollResult{
		InferenceNodeID: inferenceNodeID,
		Enrollment: Enrollment{
			Key:                   key,
			CertificatePEM:        response.GetInferenceNodeCertificatePem(),
			TrustBundlePEM:        response.GetTrustBundlePem(),
			PinnedRootFingerprint: pinnedRootFingerprint,
		},
	}, nil
}

// enrollmentRefusal turns the control plane's refusal into the operator's
// next step: by its ErrorInfo reason, never by its message, which is quoted
// whole where it helps.
func enrollmentRefusal(address, previousInferenceNodeID string, err error) *Failure {
	refusal, _ := status.FromError(err)
	message := refusal.Message()
	detail := redaction.RedactSensitiveText(message, redaction.DefaultTextLimit)
	reason := Reason("")
	stillMember := false
	if refused, ok := RefusalOf(err); ok {
		reason = refused.Reason
		stillMember = refused.Metadata["administrative_state"] == "active"
	}
	switch reason {
	case ReasonJoinTokenUnknown:
		return &Failure{Code: CodeJoinTokenUnknown, Expected: true, Message: fmt.Sprintf(
			"The control plane at %s does not know this join token, so this inference node did not join it. "+
				"Check that the command was copied completely, or copy a fresh install command from Servers, Add Inference Node.", address)}
	case ReasonJoinTokenExpired:
		return &Failure{Code: codeJoinTokenExpired, Expected: true, Message: fmt.Sprintf(
			"The join token expired (a join token is valid for 15 minutes), so the control plane at %s refused it. "+
				"Open Servers, Add Inference Node, generate a new token, and run the new command.", address)}
	case ReasonJoinTokenWrongPurpose:
		return &Failure{Code: codeJoinTokenWrongPurpose, Expected: true, Message: fmt.Sprintf(
			"This join token was made for something other than adding an inference node, so the control plane at %s "+
				"refused it. Copy the install command from Servers, Add Inference Node, which carries a join token "+
				"for an inference node.", address)}
	case ReasonJoinTokenUsed:
		return &Failure{Code: CodeJoinTokenUsed, Expected: true, Message: fmt.Sprintf(
			"This join token was already used to add an inference node, and each token adds exactly one, so the "+
				"control plane at %s refused it. Copy a fresh install command from Servers, Add Inference Node.", address)}
	case ReasonPreviousInferenceNodeNotRemoved:
		if stillMember {
			return &Failure{Code: CodeInferenceNodeStillMember, Expected: true, Message: fmt.Sprintf(
				"This machine is still inference node %s of the control plane at %s, so it needs no join. "+
					"To connect it through another address, run sudo onprem-ai-node connect "+
					"--control-plane-addresses HOST[:PORT]; it keeps its data. (Add Inference Node on "+
					"Servers is for a machine that is no member.)", previousInferenceNodeID, address)}
		}
		return &Failure{Code: CodePreviousInferenceNodeNotRemoved, Expected: true, Message: fmt.Sprintf(
			"The control plane at %s does not hold inference node %s as removed, so this machine cannot come back "+
				"under that identity (%s). If the node is still listed on Servers, remove it there first (the node's "+
				"menu, Remove), then copy a fresh command from Servers, Add Inference Node. To join it as a new "+
				"inference node instead, run onprem-ai-node connect with --remove-data --reset-identity.", address, previousInferenceNodeID, detail)}
	case ReasonPreviousInferenceNodeProofInvalid:
		return &Failure{Code: CodePreviousInferenceNodeProofInvalid, Expected: true, Message: fmt.Sprintf(
			"The control plane at %s did not accept this machine's proof that it is inference node %s (%s), so it "+
				"did not join. To add it as a new inference node instead, run sudo onprem-ai-node connect --remove-data "+
				"--reset-identity with a new join token from Servers, Add Inference Node; if the Servers page then "+
				"shows that it matches inference node %s's hardware, confirm the match there to bring back its history.",
			address, previousInferenceNodeID, detail, previousInferenceNodeID)}
	case ReasonCertificateSigningRequestInvalid:
		return &Failure{Code: CodeCertificateSigningRequestInvalid, Message: fmt.Sprintf(
			"The control plane at %s refused the certificate request this inference node generated (%s). "+
				"This is a defect, not something to fix on this machine; the join token was not used, so after "+
				"reporting it you can retry with the same command or a fresh one from Servers, Add Inference Node.",
			address, detail)}
	}
	switch refusal.Code() {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return &Failure{Code: CodeControlPlaneUnreachable, Expected: true, Message: fmt.Sprintf(
			"Could not reach the control plane at %s to join it (%s). Check that the address in the command is "+
				"right and that this machine can reach that port, then run the command again; the join "+
				"token stays valid for 15 minutes from when the Add Inference Node dialog created it.",
			address, redaction.RedactSensitiveText(message, redaction.DefaultTextLimit))}
	}
	return &Failure{Code: codeEnrollmentRefusedForAnotherReason, Message: fmt.Sprintf(
		"The control plane at %s refused the join (%s: %s). This is a defect, not something to fix on this machine.",
		address, refusal.Code(), redaction.RedactSensitiveText(message, redaction.DefaultTextLimit))}
}

// LeaveResult is how one LeaveInferenceNode call went.
type LeaveResult struct {
	// Removed is set when the control plane removed the node.
	Removed bool
	// Reason is why it did not, in operator terms.
	Reason string
}

// Leave asks the control plane at address to remove the node the
// certificate names. The certificate is the proof, so only the node itself
// can remove itself: dialOptions carry the connection that presents it (the
// inference node transport's management connection).
func Leave(ctx context.Context, address, target string, dialOptions ...grpc.DialOption) LeaveResult {
	connection, err := grpc.NewClient(target, dialOptions...)
	if err != nil {
		return LeaveResult{Reason: fmt.Sprintf("%s: %v", address, err)}
	}
	defer func() { _ = connection.Close() }()
	_, err = platformv1.NewInferenceNodeEnrollmentServiceClient(connection).LeaveInferenceNode(ctx, &platformv1.LeaveInferenceNodeRequest{})
	if err == nil {
		return LeaveResult{Removed: true}
	}
	refusal, _ := status.FromError(err)
	return LeaveResult{Reason: fmt.Sprintf("%s: %s", address,
		redaction.RedactSensitiveText(refusal.Message(), redaction.DefaultTextLimit))}
}

func bundleHolds(roots []*x509.Certificate, fingerprint string) bool {
	for _, root := range roots {
		if Fingerprint(root) == fingerprint {
			return true
		}
	}
	return false
}
