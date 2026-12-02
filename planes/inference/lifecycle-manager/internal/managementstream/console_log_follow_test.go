package managementstream

import (
	"context"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// fakeConsoleLogFollowHandler records what the client hands it.
type fakeConsoleLogFollowHandler struct {
	mu              sync.Mutex
	requests        []string
	stops           []string
	shutdownTimeout time.Duration
	shutdowns       int
}

func (h *fakeConsoleLogFollowHandler) HandleConsoleLogFollowRequest(request *platformv1.ConsoleLogFollowRequest) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, request.GetConsoleLogStreamId())
}

func (h *fakeConsoleLogFollowHandler) HandleConsoleLogFollowStop(stop *platformv1.ConsoleLogFollowStop) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stops = append(h.stops, stop.GetConsoleLogStreamId())
}

func (h *fakeConsoleLogFollowHandler) Shutdown(timeout time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.shutdowns++
	h.shutdownTimeout = timeout
}

func TestTheConsoleLogFollowPayloadsReachTheFollowHandler(t *testing.T) {
	client := New(testSettings("node-following"), nil, nil, nil)
	handler := &fakeConsoleLogFollowHandler{}
	client.SetConsoleLogFollowHandler(handler)
	outbound := make(chan *platformv1.InferenceNodeMessage, 8)
	perConnection := &connectionState{outbound: outbound}

	request := &platformv1.ControlPlaneMessage{Payload: &platformv1.ControlPlaneMessage_ConsoleLogFollowRequest{
		ConsoleLogFollowRequest: &platformv1.ConsoleLogFollowRequest{ConsoleLogStreamId: "stream-1"},
	}}
	stop := &platformv1.ControlPlaneMessage{Payload: &platformv1.ControlPlaneMessage_ConsoleLogFollowStop{
		ConsoleLogFollowStop: &platformv1.ConsoleLogFollowStop{ConsoleLogStreamId: "stream-1"},
	}}
	for _, message := range []*platformv1.ControlPlaneMessage{request, stop} {
		if err := client.handleControlPlaneMessage(context.Background(), message, perConnection); err != nil {
			t.Fatalf("handleControlPlaneMessage(%s) = %v", payloadName(message), err)
		}
	}

	if len(handler.requests) != 1 || handler.requests[0] != "stream-1" || len(handler.stops) != 1 || handler.stops[0] != "stream-1" {
		t.Fatalf("the handler got requests %v and stops %v, want one of each for stream-1", handler.requests, handler.stops)
	}
	if len(outbound) != 0 {
		t.Fatalf("the follow payloads queued %d answers, want none: the stream itself is the answer", len(outbound))
	}
	if payloadName(request) != "console_log_follow_request" || payloadName(stop) != "console_log_follow_stop" {
		t.Fatalf("payload names = %q, %q", payloadName(request), payloadName(stop))
	}
}

func TestWithoutAFollowHandlerTheFollowPayloadsAreLoggedNotFatal(t *testing.T) {
	client := New(testSettings("node-not-following"), nil, nil, nil)
	perConnection := &connectionState{outbound: make(chan *platformv1.InferenceNodeMessage, 1)}
	message := &platformv1.ControlPlaneMessage{Payload: &platformv1.ControlPlaneMessage_ConsoleLogFollowRequest{
		ConsoleLogFollowRequest: &platformv1.ConsoleLogFollowRequest{ConsoleLogStreamId: "stream-2"},
	}}
	if err := client.handleControlPlaneMessage(context.Background(), message, perConnection); err != nil {
		t.Fatalf("an unserved follow request ended the connection: %v", err)
	}
}

func TestStopShutsTheFollowsDownWhileTheStreamIsUp(t *testing.T) {
	fake := startFake(t, fakecontrolplane.WithMessagesAfterConfirmation())
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	handler := &fakeConsoleLogFollowHandler{}
	client, _, _ := startClient(t, store, testSettings(nodeID))
	client.SetConsoleLogFollowHandler(handler)
	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")

	client.Stop()

	handler.mu.Lock()
	defer handler.mu.Unlock()
	if handler.shutdowns != 1 || handler.shutdownTimeout != consoleLogFollowShutdownTimeout {
		t.Fatalf("shutdowns = %d with timeout %v, want one with %v", handler.shutdowns, handler.shutdownTimeout, consoleLogFollowShutdownTimeout)
	}
}
