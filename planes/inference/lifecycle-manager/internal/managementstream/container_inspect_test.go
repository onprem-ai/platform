package managementstream

import (
	"context"
	"strings"
	"sync"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

func containerInspectRequest(requestID string) *platformv1.ControlPlaneMessage {
	return &platformv1.ControlPlaneMessage{
		Payload: &platformv1.ControlPlaneMessage_ContainerInspectRequest{
			ContainerInspectRequest: &platformv1.ContainerInspectRequest{
				RequestId:                 requestID,
				InferenceServiceReplicaId: "replica-1",
				ContainerName:             "engine",
			},
		},
	}
}

func TestAContainerInspectIsAnsweredOnTheConnectionThatAsked(t *testing.T) {
	client := New(testSettings("node-inspecting"), nil, nil, nil)
	var asked []*platformv1.ContainerInspectRequest
	client.SetContainerInspector(func(_ context.Context, request *platformv1.ContainerInspectRequest) *platformv1.ContainerInspectResult {
		asked = append(asked, request)
		return &platformv1.ContainerInspectResult{InspectJson: `{"Id":"container-id-engine"}`}
	})
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	var commands sync.WaitGroup
	perConnection := &connectionState{outbound: outbound, context: context.Background(), commands: &commands}

	if err := client.handleControlPlaneMessage(context.Background(), containerInspectRequest("request-1"), perConnection); err != nil {
		t.Fatalf("handleControlPlaneMessage() error = %v", err)
	}
	// The inspection runs off the receive loop and joins the connection's
	// commands: the join is the completion.
	commands.Wait()

	if len(asked) != 1 || asked[0].GetContainerName() != "engine" || asked[0].GetInferenceServiceReplicaId() != "replica-1" {
		t.Fatalf("the inspector was asked %v", asked)
	}
	answer := (<-outbound).GetContainerInspectResult()
	if answer.GetRequestId() != "request-1" || answer.GetInspectJson() != `{"Id":"container-id-engine"}` {
		t.Fatalf("answer = %v, want the inspector's answer for request-1", answer)
	}
}

func TestANodeWithoutAContainerRuntimeRefusesTheInspection(t *testing.T) {
	client := New(testSettings("node-without-docker"), nil, nil, nil)
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	perConnection := &connectionState{outbound: outbound}

	if err := client.handleControlPlaneMessage(context.Background(), containerInspectRequest("request-2"), perConnection); err != nil {
		t.Fatal(err)
	}

	answer := (<-outbound).GetContainerInspectResult()
	if answer.GetRequestId() != "request-2" || answer.GetError().GetCode() != containerInspectRuntimeUnreachable {
		t.Fatalf("answer = %v, want the runtime-unreachable refusal", answer)
	}
	if !strings.Contains(answer.GetError().GetMessage(), "engine") || !strings.Contains(answer.GetError().GetMessage(), "replica-1") {
		t.Fatalf("the refusal does not name the container: %q", answer.GetError().GetMessage())
	}
}

func TestTheContainerInspectPayloadsCarryTheirContractNames(t *testing.T) {
	if name := payloadName(containerInspectRequest("r")); name != "container_inspect_request" {
		t.Fatalf("payloadName() = %q", name)
	}
	result := &platformv1.InferenceNodeMessage{Payload: &platformv1.InferenceNodeMessage_ContainerInspectResult{
		ContainerInspectResult: &platformv1.ContainerInspectResult{},
	}}
	if name := outboundPayloadName(result); name != "container_inspect_result" {
		t.Fatalf("outboundPayloadName() = %q", name)
	}
}
