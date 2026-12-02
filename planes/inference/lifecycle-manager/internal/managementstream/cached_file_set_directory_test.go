package managementstream

import (
	"context"
	"sync"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

func changeRequest(requestID, directory string) *platformv1.ControlPlaneMessage {
	return &platformv1.ControlPlaneMessage{
		Payload: &platformv1.ControlPlaneMessage_ChangeCachedFileSetDirectoryRequest{
			ChangeCachedFileSetDirectoryRequest: &platformv1.ChangeCachedFileSetDirectoryRequest{
				RequestId: requestID, CachedFileSetDirectory: directory,
			},
		},
	}
}

func TestAChangedCachedFileSetDirectoryIsAnsweredThenSnapshotted(t *testing.T) {
	client := New(testSettings("node-changing-its-directory"), nil, nil, nil)
	nodeData := &fakeNodeData{dataDirectory: "/data", cachedFileSetDirectory: "/data/model-weights"}
	client.SetNodeData(nodeData)
	var asked []string
	client.SetCachedFileSetDirectoryChanger(func(_ context.Context, requested string) *platformv1.ChangeCachedFileSetDirectoryResult {
		asked = append(asked, requested)
		nodeData.mu.Lock()
		nodeData.cachedFileSetDirectory = requested
		nodeData.mu.Unlock()
		return &platformv1.ChangeCachedFileSetDirectoryResult{CachedFileSetDirectory: requested}
	})
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	var commands sync.WaitGroup
	perConnection := &connectionState{
		outbound: outbound, context: context.Background(), commands: &commands,
		inventory: &platformv1.NodeHardwareInventory{},
	}

	if err := client.handleControlPlaneMessage(context.Background(), changeRequest("request-1", "/fast/model-weights"), perConnection); err != nil {
		t.Fatalf("handleControlPlaneMessage() error = %v", err)
	}
	// The join the connection's close waits on.
	commands.Wait()

	if len(asked) != 1 || asked[0] != "/fast/model-weights" {
		t.Fatalf("the change ran with %v", asked)
	}
	answer := (<-outbound).GetChangeCachedFileSetDirectoryResult()
	if answer.GetRequestId() != "request-1" || answer.GetCachedFileSetDirectory() != "/fast/model-weights" || answer.GetError() != nil {
		t.Fatalf("answer = %v", answer)
	}
	snapshot := (<-outbound).GetSnapshot()
	if snapshot.GetDataDirectories().GetCachedFileSetDirectory() != "/fast/model-weights" {
		t.Fatalf("the snapshot after the change reports %v", snapshot.GetDataDirectories())
	}
}

func TestARefusedChangeIsAnsweredWithoutASnapshot(t *testing.T) {
	client := New(testSettings("node-refusing-a-change"), nil, nil, nil)
	client.SetNodeData(&fakeNodeData{})
	client.SetCachedFileSetDirectoryChanger(func(context.Context, string) *platformv1.ChangeCachedFileSetDirectoryResult {
		return &platformv1.ChangeCachedFileSetDirectoryResult{
			CachedFileSetDirectory: "/data/model-weights",
			Error:                  &platformv1.ErrorDetail{Code: "cached-file-set-directory-not-empty", Message: "it holds onprem-ai"},
		}
	})
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	perConnection := &connectionState{outbound: outbound, inventory: &platformv1.NodeHardwareInventory{}}
	if err := client.handleControlPlaneMessage(context.Background(), changeRequest("request-2", "/x"), perConnection); err != nil {
		t.Fatal(err)
	}
	if len(outbound) != 1 {
		t.Fatalf("queued %d messages, want only the answer", len(outbound))
	}
	answer := (<-outbound).GetChangeCachedFileSetDirectoryResult()
	if answer.GetRequestId() != "request-2" || answer.GetError().GetCode() != "cached-file-set-directory-not-empty" ||
		answer.GetError().GetMessage() != "it holds onprem-ai" {
		t.Fatalf("answer = %v, want the node's refusal whole", answer)
	}
}

func TestANodeWithoutTheChangeWiredAnswersWithADefect(t *testing.T) {
	client := New(testSettings("node-without-the-change"), nil, nil, nil)
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	perConnection := &connectionState{outbound: outbound}
	if err := client.handleControlPlaneMessage(context.Background(), changeRequest("request-3", "/x"), perConnection); err != nil {
		t.Fatal(err)
	}
	answer := (<-outbound).GetChangeCachedFileSetDirectoryResult()
	if answer.GetRequestId() != "request-3" || answer.GetError().GetCode() != changeCachedFileSetDirectoryNotWired {
		t.Fatalf("answer = %v", answer)
	}
}
