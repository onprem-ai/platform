package nodeidentity

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestEveryRefusalCodeNamesTheNextStep pins the classification: every
// refusal an operator can fix is expected and names the Add Inference Node
// dialog; the signing request refusal is a defect; no internal component and
// no join token reaches the text.
func TestEveryRefusalCodeNamesTheNextStep(t *testing.T) {
	cases := []struct {
		code     codes.Code
		reason   Reason
		message  string
		expected bool
		contains string
	}{
		{codes.InvalidArgument, ReasonJoinTokenUnknown, "The control plane does not know this join token.", true, "does not know this join token"},
		{codes.FailedPrecondition, ReasonJoinTokenExpired, "This join token expired at 14:32.", true, "valid for 15 minutes"},
		{codes.FailedPrecondition, ReasonJoinTokenUsed, "This join token was used at 14:20.", true, "already used"},
		{codes.PermissionDenied, ReasonJoinTokenWrongPurpose, "This join token was made for the API gateway.", true, "made for something other"},
		{codes.FailedPrecondition, ReasonPreviousInferenceNodeNotRemoved, "Inference node ___probe___ is active.", true, "does not hold inference node"},
		{codes.PermissionDenied, ReasonPreviousInferenceNodeProofInvalid, "The signature does not verify.", true, "confirm the match"},
		{codes.InvalidArgument, ReasonCertificateSigningRequestInvalid, "The request is not P-256.", false, "defect"},
		{codes.Unavailable, "", "connection refused", true, "Could not reach the control plane"},
	}
	for _, testCase := range cases {
		err := status.Error(testCase.code, testCase.message)
		if testCase.reason != "" {
			err = RefusalStatus(testCase.code, testCase.reason, testCase.message, nil)
		}
		failure := enrollmentRefusal("192.168.0.240:8453", "00000000-0000-4000-8000-000000000001", err)
		if failure.Expected != testCase.expected {
			t.Errorf("%s: expected = %v, want %v", testCase.message, failure.Expected, testCase.expected)
		}
		if !strings.Contains(failure.Message, testCase.contains) {
			t.Errorf("%s: message %q lacks %q", testCase.message, failure.Message, testCase.contains)
		}
		if testCase.expected && !strings.Contains(failure.Message, "Add Inference Node") &&
			testCase.code != codes.Unavailable {
			t.Errorf("%s: an expected refusal must name the dialog: %q", testCase.message, failure.Message)
		}
		for _, internal := range []string{"enrollment endpoint", "management stream", "lifecycle manager", "EnrollInferenceNode"} {
			if strings.Contains(failure.Message, internal) {
				t.Errorf("%s: operator text names %q: %q", testCase.message, internal, failure.Message)
			}
		}
	}
}

// TestAStillActiveNodeIsToldHowToKeepItsData: a node the control plane still
// holds as active needs another address, never a removal of its data.
func TestAStillActiveNodeIsToldHowToKeepItsData(t *testing.T) {
	err := RefusalStatus(codes.FailedPrecondition, ReasonPreviousInferenceNodeNotRemoved, "is active",
		map[string]string{"administrative_state": "active"})
	failure := enrollmentRefusal("192.0.2.20:443", "00000000-0000-4000-8000-000000000001", err)
	if failure.Code != CodeInferenceNodeStillMember || !strings.Contains(failure.Message, "--control-plane-gateway-address") ||
		strings.Contains(failure.Message, "--remove-data") {
		t.Fatalf("failure = %+v", failure)
	}
}

// TestARefusalIsReadFromItsReasonNeverFromItsMessage pins the contract: a
// status whose message merely starts with a reason's old spelling, with no
// ErrorInfo, is not that refusal; it is an unexpected refusal, named whole.
func TestARefusalIsReadFromItsReasonNeverFromItsMessage(t *testing.T) {
	failure := enrollmentRefusal("192.168.0.240:8453", "",
		status.Error(codes.InvalidArgument, "join-token-unknown: no such token"))
	if failure.Code != codeEnrollmentRefusedForAnotherReason || failure.Expected {
		t.Fatalf("failure = %+v, want the unexpected refusal, not join-token-unknown", failure)
	}
	if !strings.Contains(failure.Message, "join-token-unknown: no such token") {
		t.Fatalf("failure message %q does not quote the status message whole", failure.Message)
	}
	refused, ok := RefusalOf(RefusalStatus(codes.PermissionDenied, ReasonInferenceNodeRemoved,
		"This inference node was removed.", map[string]string{"inference_node_id": "___probe___"}))
	if !ok || refused.Reason != ReasonInferenceNodeRemoved || refused.Metadata["inference_node_id"] != "___probe___" ||
		refused.Message != "This inference node was removed." {
		t.Fatalf("RefusalOf = %+v, %v; want the reason, the metadata and the message as sent", refused, ok)
	}
}
