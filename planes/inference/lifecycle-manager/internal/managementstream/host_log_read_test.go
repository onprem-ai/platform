package managementstream

import (
	"context"
	"sync"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
)

func hostLogReadRequest(requestID string) *platformv1.ControlPlaneMessage {
	return &platformv1.ControlPlaneMessage{
		Payload: &platformv1.ControlPlaneMessage_HostLogReadRequest{
			HostLogReadRequest: &platformv1.HostLogReadRequest{
				RequestId: requestID,
				HostLog:   platformv1.HostLog_HOST_LOG_KERNEL,
			},
		},
	}
}

func TestAHostLogReadIsAnsweredOnTheConnectionThatAsked(t *testing.T) {
	client := New(testSettings("node-reading-logs"), nil, nil, nil)
	var asked []*platformv1.HostLogReadRequest
	client.SetHostLogReader(func(_ context.Context, request *platformv1.HostLogReadRequest) *platformv1.HostLogReadResult {
		asked = append(asked, request)
		return &platformv1.HostLogReadResult{Lines: []string{"2026-12-01T07:52:33.000000Z kernel: Out of memory"}}
	})
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	var commands sync.WaitGroup
	perConnection := &connectionState{outbound: outbound, context: context.Background(), commands: &commands}

	if err := client.handleControlPlaneMessage(context.Background(), hostLogReadRequest("request-1"), perConnection); err != nil {
		t.Fatalf("handleControlPlaneMessage() error = %v", err)
	}
	// The read runs off the receive loop and joins the connection's
	// commands: the join is the completion.
	commands.Wait()

	if len(asked) != 1 || asked[0].GetHostLog() != platformv1.HostLog_HOST_LOG_KERNEL {
		t.Fatalf("the reader was asked %v", asked)
	}
	answer := (<-outbound).GetHostLogReadResult()
	if answer.GetRequestId() != "request-1" || len(answer.GetLines()) != 1 {
		t.Fatalf("answer = %v, want the reader's answer for request-1", answer)
	}
}

func TestANodeWithoutAHostLogReaderRefusesTheRead(t *testing.T) {
	client := New(testSettings("node-without-reader"), nil, nil, nil)
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	perConnection := &connectionState{outbound: outbound}

	if err := client.handleControlPlaneMessage(context.Background(), hostLogReadRequest("request-2"), perConnection); err != nil {
		t.Fatal(err)
	}

	answer := (<-outbound).GetHostLogReadResult()
	if answer.GetRequestId() != "request-2" || answer.GetError().GetCode() != hostlog.ReadFailedCode {
		t.Fatalf("answer = %v, want the read-failed refusal", answer)
	}
}

func TestTheHostLogReadPayloadsCarryTheirContractNames(t *testing.T) {
	if name := payloadName(hostLogReadRequest("r")); name != "host_log_read_request" {
		t.Fatalf("payloadName() = %q", name)
	}
	result := &platformv1.InferenceNodeMessage{Payload: &platformv1.InferenceNodeMessage_HostLogReadResult{
		HostLogReadResult: &platformv1.HostLogReadResult{},
	}}
	if name := outboundPayloadName(result); name != "host_log_read_result" {
		t.Fatalf("outboundPayloadName() = %q", name)
	}
}
