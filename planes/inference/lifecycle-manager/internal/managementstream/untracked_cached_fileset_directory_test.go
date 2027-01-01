package managementstream

import (
	"context"
	"sync"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

func removeUntrackedRequest(requestID, provider, directoryName string) *platformv1.ControlPlaneMessage {
	return &platformv1.ControlPlaneMessage{
		Payload: &platformv1.ControlPlaneMessage_RemoveUntrackedCachedFilesetDirectoryRequest{
			RemoveUntrackedCachedFilesetDirectoryRequest: &platformv1.RemoveUntrackedCachedFilesetDirectoryRequest{
				RequestId: requestID, Provider: provider, DirectoryName: directoryName,
			},
		},
	}
}

func TestARemovedUntrackedDirectoryIsSnapshottedThenAnswered(t *testing.T) {
	client := New(testSettings("node-removing-an-untracked-directory"), nil, nil, nil)
	client.SetNodeData(&fakeNodeData{dataDirectory: "/data", cachedFileSetDirectory: "/data/model-weights"})
	var asked [][2]string
	client.SetUntrackedCachedFilesetDirectoryRemover(func(_ context.Context, provider, directoryName string) *platformv1.ErrorDetail {
		asked = append(asked, [2]string{provider, directoryName})
		return nil
	})
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	var commands sync.WaitGroup
	perConnection := &connectionState{
		outbound: outbound, context: context.Background(), commands: &commands,
		inventory: &platformv1.NodeHardwareInventory{},
	}

	if err := client.handleControlPlaneMessage(context.Background(), removeUntrackedRequest("request-1", "onprem-ai", "org--copied"), perConnection); err != nil {
		t.Fatalf("handleControlPlaneMessage() error = %v", err)
	}
	commands.Wait()

	if len(asked) != 1 || asked[0] != [2]string{"onprem-ai", "org--copied"} {
		t.Fatalf("the removal ran with %v", asked)
	}
	// The snapshot first: the answer tells the control plane its figures are current.
	if (<-outbound).GetSnapshot() == nil {
		t.Fatal("the first message after the removal must be the snapshot")
	}
	answer := (<-outbound).GetRemoveUntrackedCachedFilesetDirectoryResult()
	if answer.GetRequestId() != "request-1" || answer.GetError() != nil {
		t.Fatalf("answer = %v", answer)
	}
}

func TestARefusedRemovalIsAnsweredWholeWithoutASnapshot(t *testing.T) {
	client := New(testSettings("node-refusing-a-removal"), nil, nil, nil)
	client.SetNodeData(&fakeNodeData{})
	client.SetUntrackedCachedFilesetDirectoryRemover(func(context.Context, string, string) *platformv1.ErrorDetail {
		return &platformv1.ErrorDetail{Code: "untracked-directory-in-use", Message: "A replica running on this node may use onprem-ai/org--a"}
	})
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	perConnection := &connectionState{outbound: outbound, inventory: &platformv1.NodeHardwareInventory{}}
	if err := client.handleControlPlaneMessage(context.Background(), removeUntrackedRequest("request-2", "onprem-ai", "org--a"), perConnection); err != nil {
		t.Fatal(err)
	}
	if len(outbound) != 1 {
		t.Fatalf("queued %d messages, want only the answer", len(outbound))
	}
	answer := (<-outbound).GetRemoveUntrackedCachedFilesetDirectoryResult()
	if answer.GetRequestId() != "request-2" || answer.GetError().GetCode() != "untracked-directory-in-use" ||
		answer.GetError().GetMessage() != "A replica running on this node may use onprem-ai/org--a" {
		t.Fatalf("answer = %v, want the node's refusal whole", answer)
	}
}

func TestANodeWithoutTheRemovalWiredAnswersWithAFailure(t *testing.T) {
	client := New(testSettings("node-without-the-removal"), nil, nil, nil)
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	perConnection := &connectionState{outbound: outbound}
	if err := client.handleControlPlaneMessage(context.Background(), removeUntrackedRequest("request-3", "", "kept"), perConnection); err != nil {
		t.Fatal(err)
	}
	answer := (<-outbound).GetRemoveUntrackedCachedFilesetDirectoryResult()
	if answer.GetRequestId() != "request-3" || answer.GetError().GetCode() != removeUntrackedNotWired {
		t.Fatalf("answer = %v", answer)
	}
}
