package managementstream

import (
	"context"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

func restartRequest(requestID string) *platformv1.ControlPlaneMessage {
	return &platformv1.ControlPlaneMessage{
		Payload: &platformv1.ControlPlaneMessage_RestartLifecycleManagerRequest{
			RestartLifecycleManagerRequest: &platformv1.RestartLifecycleManagerRequest{RequestId: requestID},
		},
	}
}

func TestARestartIsAnsweredBeforeItBegins(t *testing.T) {
	client := New(testSettings("node-restarting"), nil, nil, nil)
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	// The answer must already be queued when the restart runs: the graceful
	// shutdown the restart triggers flushes what is queued, nothing later.
	var queuedWhenRestarted int
	var reasons []string
	client.SetLifecycleManagerRestarter(func(reason string) {
		queuedWhenRestarted = len(outbound)
		reasons = append(reasons, reason)
	})
	perConnection := &connectionState{outbound: outbound}

	if err := client.handleControlPlaneMessage(context.Background(), restartRequest("request-1"), perConnection); err != nil {
		t.Fatalf("handleControlPlaneMessage() error = %v", err)
	}

	if len(reasons) != 1 || !strings.Contains(reasons[0], "request-1") {
		t.Fatalf("restarted with %v, want once naming the request", reasons)
	}
	if queuedWhenRestarted != 1 {
		t.Fatalf("%d messages were queued when the restart began, want the answer", queuedWhenRestarted)
	}
	answer := (<-outbound).GetRestartLifecycleManagerResult()
	if answer.GetRequestId() != "request-1" || answer.GetError() != nil {
		t.Fatalf("answer = %v, want an accepted restart for request-1", answer)
	}
}

func TestANodeWithoutAServiceManagerRefusesToRestart(t *testing.T) {
	client := New(testSettings("node-in-a-checkout"), nil, nil, nil)
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	perConnection := &connectionState{outbound: outbound}

	if err := client.handleControlPlaneMessage(context.Background(), restartRequest("request-2"), perConnection); err != nil {
		t.Fatal(err)
	}

	answer := (<-outbound).GetRestartLifecycleManagerResult()
	if answer.GetRequestId() != "request-2" || answer.GetError().GetCode() != restartLifecycleManagerUnsupervised {
		t.Fatalf("answer = %v, want the unsupervised refusal", answer)
	}
	if !strings.Contains(answer.GetError().GetMessage(), "did not restart") {
		t.Fatalf("the refusal does not say the node kept running: %q", answer.GetError().GetMessage())
	}
}

func TestTheRestartPayloadsCarryTheirContractNames(t *testing.T) {
	if name := payloadName(restartRequest("r")); name != "restart_lifecycle_manager_request" {
		t.Fatalf("payloadName() = %q", name)
	}
	result := &platformv1.InferenceNodeMessage{Payload: &platformv1.InferenceNodeMessage_RestartLifecycleManagerResult{
		RestartLifecycleManagerResult: &platformv1.RestartLifecycleManagerResult{},
	}}
	if name := outboundPayloadName(result); name != "restart_lifecycle_manager_result" {
		t.Fatalf("outboundPayloadName() = %q", name)
	}
}
