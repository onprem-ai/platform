package nodeidentity

import (
	"errors"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RefusalDomain is the ErrorInfo domain of every refusal the control plane
// answers this node's calls with (contracts/management.md, "Refusals"). It
// is contract vocabulary, a fixed string under the reserved .invalid domain;
// no connection sends it as a server name and no certificate carries it.
const RefusalDomain = "management.control-plane.onprem-ai.invalid"

// Reason is a refusal's ErrorInfo reason: contract vocabulary, the one thing
// the node reads to tell refusals apart. Never the status message, which is
// the operator's text.
type Reason string

// The refusal reasons this node receives (contracts/management.md,
// "Refusals"; the control-plane component reasons are the API gateway's).
const (
	ReasonInferenceNodeRemoved                  Reason = "INFERENCE_NODE_REMOVED"
	ReasonInferenceNodeCertificateMissing       Reason = "INFERENCE_NODE_CERTIFICATE_MISSING"
	ReasonInferenceNodeCertificateNotRecognized Reason = "INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED"
	ReasonInferenceNodeIdentityMismatch         Reason = "INFERENCE_NODE_IDENTITY_MISMATCH"
	// ReasonInferenceAPITunnelReachedAnotherAPIGateway is the API gateway's refusal of an
	// inference API tunnel whose hello named another control-plane machine.
	ReasonInferenceAPITunnelReachedAnotherAPIGateway Reason = "INFERENCE_API_TUNNEL_REACHED_ANOTHER_API_GATEWAY"
	ReasonJoinTokenUnknown                           Reason = "JOIN_TOKEN_UNKNOWN" //nolint:gosec // a refusal reason, contract vocabulary; not a credential
	ReasonJoinTokenExpired                           Reason = "JOIN_TOKEN_EXPIRED" //nolint:gosec // a refusal reason, contract vocabulary; not a credential
	ReasonJoinTokenUsed                              Reason = "JOIN_TOKEN_USED"    //nolint:gosec // a refusal reason, contract vocabulary; not a credential
	ReasonJoinTokenWrongPurpose                      Reason = "JOIN_TOKEN_WRONG_PURPOSE"
	ReasonPreviousInferenceNodeNotRemoved            Reason = "PREVIOUS_INFERENCE_NODE_NOT_REMOVED"
	ReasonPreviousInferenceNodeProofInvalid          Reason = "PREVIOUS_INFERENCE_NODE_PROOF_INVALID"
	ReasonCertificateSigningRequestInvalid           Reason = "CERTIFICATE_SIGNING_REQUEST_INVALID"
	// ReasonControlPlaneUpdateRequired: this node's major version is newer than
	// the control plane's; updating the control plane resolves it.
	ReasonControlPlaneUpdateRequired Reason = "CONTROL_PLANE_UPDATE_REQUIRED"
)

// Refusal is a refusal read from a gRPC status: its class, its reason, the
// values the operator message names, and that message.
type Refusal struct {
	Code     codes.Code
	Reason   Reason
	Metadata map[string]string
	Message  string
}

// RefusalOf reads the refusal in err's gRPC status: the one ErrorInfo of
// the refusal domain. It answers false for an error that is not a gRPC
// status, or a status without such an ErrorInfo (a transport failure, or a
// control-plane defect the caller names by the status code and message).
func RefusalOf(err error) (Refusal, bool) {
	var carrier interface{ GRPCStatus() *status.Status }
	if !errors.As(err, &carrier) {
		return Refusal{}, false
	}
	refused := carrier.GRPCStatus()
	for _, detail := range refused.Details() {
		info, ok := detail.(*errdetails.ErrorInfo)
		if !ok || info.GetDomain() != RefusalDomain {
			continue
		}
		return Refusal{
			Code:     refused.Code(),
			Reason:   Reason(info.GetReason()),
			Metadata: info.GetMetadata(),
			Message:  refused.Message(),
		}, true
	}
	return Refusal{}, false
}

// RefusalStatus is the status the control plane refuses with: the operator
// message, and the ErrorInfo carrying the reason and the message's values.
// The node's test control planes build their refusals with it.
func RefusalStatus(code codes.Code, reason Reason, message string, metadata map[string]string) error {
	refusal, err := status.New(code, message).WithDetails(&errdetails.ErrorInfo{
		Reason:   string(reason),
		Domain:   RefusalDomain,
		Metadata: metadata,
	})
	if err != nil {
		// WithDetails fails only for an OK code, which no refusal is; the
		// status without its detail still names the code and the message.
		return status.Error(code, message)
	}
	return refusal.Err()
}
