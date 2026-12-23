// The console log follow handler, driven through gated fakes: a follow's
// history and live lines with their output source, the lease renewed by a
// repeat, a stop and a passing lease ending it STOPPED, the replica's
// processes ending it INTERRUPTED, the refusals ending it FAILED in one
// chunk, a direct-process engine's capture, and the node's shutdown.
package consolelogfollow

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

const (
	testInferenceNodeID = "487be2ba-ef1e-453b-9d6b-9f6b75732ff5"
	testReplicaID       = "5b0f7d2c-0d7e-4d2f-9a51-3c1d2e4f6a70"
	testStreamID        = "1c9e8d7b-6a5f-4e3d-8c2b-1a0f9e8d7c6b"
)

// recordingSend records every chunk and wakes a waiter per chunk.
type recordingSend struct {
	mu     sync.Mutex
	chunks []*platformv1.ConsoleLogChunk
	wake   chan struct{}
}

func newRecordingSend() *recordingSend { return &recordingSend{wake: make(chan struct{}, 1)} }

func (s *recordingSend) send(chunk *platformv1.ConsoleLogChunk) bool {
	s.mu.Lock()
	s.chunks = append(s.chunks, chunk)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return true
}

func (s *recordingSend) delivered() []*platformv1.ConsoleLogChunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*platformv1.ConsoleLogChunk(nil), s.chunks...)
}

// sourcedLines renders every delivered line as "[source] line".
func (s *recordingSend) sourcedLines() []string {
	var lines []string
	for _, chunk := range s.delivered() {
		for _, line := range chunk.GetLines() {
			if chunk.GetOutputSource() != "" {
				line = "[" + chunk.GetOutputSource() + "] " + line
			}
			lines = append(lines, line)
		}
	}
	return lines
}

func (s *recordingSend) terminal() *platformv1.ConsoleLogChunk {
	for _, chunk := range s.delivered() {
		if chunk.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED {
			return chunk
		}
	}
	return nil
}

// waitUntil blocks until the condition holds over the delivered chunks; the
// send's wake token is the rhythm, the test's context the loud bound.
func (s *recordingSend) waitUntil(t *testing.T, condition func() bool, what string) {
	t.Helper()
	for !condition() {
		select {
		case <-s.wake:
		case <-t.Context().Done():
			t.Fatalf("the test ended waiting for %s; delivered lines: %q", what, s.sourcedLines())
		}
	}
}

func (s *recordingSend) waitForTerminal(t *testing.T) *platformv1.ConsoleLogChunk {
	t.Helper()
	s.waitUntil(t, func() bool { return s.terminal() != nil }, "the terminal chunk")
	return s.terminal()
}

func (s *recordingSend) waitForLine(t *testing.T, want string) {
	t.Helper()
	s.waitUntil(t, func() bool {
		for _, line := range s.sourcedLines() {
			if line == want {
				return true
			}
		}
		return false
	}, "the line "+want)
}

// fakeContainers follows each container's log from a channel the test
// writes to; closing a container's channel ends its log (the container
// stopped). Every follow records the tail it asked for.
type fakeContainers struct {
	mu       sync.Mutex
	logs     map[string]chan string
	history  map[string][]string
	tails    []int
	started  chan string
	endError map[string]error
}

func newFakeContainers(containerIDs ...string) *fakeContainers {
	fake := &fakeContainers{
		logs:     map[string]chan string{},
		history:  map[string][]string{},
		started:  make(chan string, 16),
		endError: map[string]error{},
	}
	for _, containerID := range containerIDs {
		fake.logs[containerID] = make(chan string, 16)
	}
	return fake
}

func (f *fakeContainers) FollowContainerLogs(
	ctx context.Context, containerID string, tail int, onLine func(containers.LogLine),
) error {
	f.mu.Lock()
	lines := f.logs[containerID]
	history := f.history[containerID]
	f.tails = append(f.tails, tail)
	f.mu.Unlock()
	for _, line := range history {
		onLine(containers.LogLine{Stream: containers.LogStreamStdout, Text: line})
	}
	f.started <- containerID
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, open := <-lines:
			if !open {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.endError[containerID]
			}
			onLine(containers.LogLine{Stream: containers.LogStreamStdout, Text: line})
		}
	}
}

func (f *fakeContainers) waitStarted(t *testing.T, count int) {
	t.Helper()
	for range count {
		select {
		case <-f.started:
		case <-t.Context().Done():
			t.Fatal("the test ended waiting for the container follows to start")
		}
	}
}

// fakeEngine is a direct-process engine's output over the real capture.
type fakeEngine struct {
	capture     *engines.OutputCapture
	notCaptured bool
}

func (e *fakeEngine) FollowOutput(historyLineCount int) ([]string, *engines.OutputSubscription, error) {
	if e.notCaptured {
		return nil, nil, engines.ErrOutputNotCaptured
	}
	history, subscription := e.capture.Subscribe(historyLineCount)
	return history, subscription, nil
}

func (e *fakeEngine) RecentOutput() ([]engines.OutputLine, error) {
	return e.capture.Recent(), nil
}

func containerSources() reconciliation.ReplicaOutputSources {
	return reconciliation.ReplicaOutputSources{
		Tracked: true,
		Containers: []reconciliation.ReplicaContainerOutput{
			{ContainerName: "vllm", ContainerID: "container-vllm"},
			{ContainerName: "router", ContainerID: "container-router"},
		},
	}
}

func newTestHandler(
	send *recordingSend,
	containerFollower containerLogFollower,
	sources func(string) reconciliation.ReplicaOutputSources,
) *Handler {
	return NewHandler(Dependencies{
		InferenceNodeID:      testInferenceNodeID,
		Send:                 send.send,
		ReplicaOutputSources: sources,
		Containers:           containerFollower,
		FlushInterval:        time.Millisecond,
	})
}

func followRequest(streamID string, historyLineCount uint32, followUntil time.Time) *platformv1.ConsoleLogFollowRequest {
	request := &platformv1.ConsoleLogFollowRequest{
		ConsoleLogStreamId: streamID,
		Target: &platformv1.ConsoleLogFollowRequest_InferenceServiceReplica{
			InferenceServiceReplica: &platformv1.InferenceServiceReplicaOutputTarget{
				InferenceServiceReplicaId: testReplicaID,
			},
		},
		HistoryLineCount: historyLineCount,
	}
	if !followUntil.IsZero() {
		request.FollowUntil = timestamppb.New(followUntil)
	}
	return request
}

func stop(streamID string) *platformv1.ConsoleLogFollowStop {
	return &platformv1.ConsoleLogFollowStop{ConsoleLogStreamId: streamID}
}

func TestAFollowStreamsHistoryAndLiveLinesWithTheirSourceUntilStopped(t *testing.T) {
	send := newRecordingSend()
	fake := newFakeContainers("container-vllm", "container-router")
	fake.history["container-vllm"] = []string{"loaded the weights"}
	handler := newTestHandler(send, fake, func(string) reconciliation.ReplicaOutputSources { return containerSources() })

	handler.HandleConsoleLogFollowRequest(followRequest(testStreamID, 0, time.Now().Add(time.Minute)))
	fake.waitStarted(t, 2)
	fake.logs["container-router"] <- "GET /v1/models 200"
	fake.logs["container-vllm"] <- "Authorization: Bearer secret-token-value"
	send.waitForLine(t, "[vllm] loaded the weights")
	send.waitForLine(t, "[router] GET /v1/models 200")
	handler.HandleConsoleLogFollowStop(stop(testStreamID))

	terminal := send.waitForTerminal(t)
	if terminal.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_STOPPED {
		t.Fatalf("outcome = %v, want STOPPED", terminal.GetStreamFinished())
	}
	chunks := send.delivered()
	for index, chunk := range chunks {
		if chunk.GetConsoleLogStreamId() != testStreamID ||
			chunk.GetConsoleLogSource() != platformv1.ConsoleLogSource_CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_OUTPUT ||
			chunk.GetOperationReference() != testReplicaID || chunk.GetInferenceNodeId() != testInferenceNodeID {
			t.Fatalf("chunk %d names the wrong stream: %+v", index, chunk)
		}
	}
	if !chunks[0].GetStreamStarted() {
		t.Fatal("the first chunk does not mark the stream started")
	}
	for _, line := range send.sourcedLines() {
		if strings.Contains(line, "secret-token-value") {
			t.Fatalf("a secret crossed the stream: %q", line)
		}
	}
	for _, tail := range fake.tails {
		if tail != defaultHistoryLineCount {
			t.Fatalf("a container follow asked for %d history lines, want the default %d", tail, defaultHistoryLineCount)
		}
	}
}

func TestARepeatedRequestOnlyRenewsTheLeaseAndTheLeaseEndsTheFollow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		send := newRecordingSend()
		fake := newFakeContainers("container-vllm", "container-router")
		handler := newTestHandler(send, fake, func(string) reconciliation.ReplicaOutputSources { return containerSources() })
		defer handler.Shutdown(0)
		start := time.Now()

		handler.HandleConsoleLogFollowRequest(followRequest(testStreamID, 500, start.Add(90*time.Second)))
		fake.waitStarted(t, 2)
		// The control plane renews 30 seconds in, as it does while someone
		// watches: the same stream id, a later lease.
		time.Sleep(30 * time.Second)
		handler.HandleConsoleLogFollowRequest(followRequest(testStreamID, 500, time.Now().Add(90*time.Second)))
		synctest.Wait()
		// Past the first lease, inside the renewed one: still following.
		time.Sleep(70 * time.Second)
		synctest.Wait()
		if terminal := send.terminal(); terminal != nil {
			t.Fatalf("the follow ended at the first lease despite the renewal: %v", terminal.GetStreamFinished())
		}
		if len(fake.tails) != 2 {
			t.Fatalf("the repeat restarted the follow: %d container follows, want 2", len(fake.tails))
		}
		// Past the renewed lease: the follow ends STOPPED, nothing said.
		time.Sleep(25 * time.Second)
		synctest.Wait()
		terminal := send.terminal()
		if terminal == nil || terminal.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_STOPPED {
			t.Fatalf("the terminal chunk after the lease = %v, want STOPPED", terminal)
		}
		// A repeat after the stream ended does not start it again.
		handler.HandleConsoleLogFollowRequest(followRequest(testStreamID, 500, time.Now().Add(90*time.Second)))
		synctest.Wait()
		if len(fake.tails) != 2 {
			t.Fatalf("a request for an ended stream restarted it: %d container follows", len(fake.tails))
		}
	})
}

func TestTheClampsAreSaidInTheFirstLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		send := newRecordingSend()
		fake := newFakeContainers("container-vllm", "container-router")
		handler := newTestHandler(send, fake, func(string) reconciliation.ReplicaOutputSources { return containerSources() })

		defer handler.Shutdown(0)

		handler.HandleConsoleLogFollowRequest(followRequest(testStreamID, 5000, time.Now().Add(time.Hour)))
		fake.waitStarted(t, 2)
		// One coalescing interval of virtual time: the line's chunk goes out.
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		lines := send.sourcedLines()
		if len(lines) == 0 || !strings.Contains(lines[0], "last 1000 lines") || !strings.Contains(lines[0], "5000") ||
			!strings.Contains(lines[0], "at most 5 minutes ahead") {
			t.Fatalf("the first line = %q, want both clamps said", lines)
		}
		for _, tail := range fake.tails {
			if tail != maximumHistoryLineCount {
				t.Fatalf("a container follow asked for %d history lines, want the clamp %d", tail, maximumHistoryLineCount)
			}
		}
		// The clamped lease: five minutes, not an hour.
		time.Sleep(maximumLease + time.Second)
		synctest.Wait()
		if terminal := send.terminal(); terminal == nil ||
			terminal.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_STOPPED {
			t.Fatalf("the follow outlived the clamped lease: %v", terminal)
		}
	})
}

func TestAMissingOrPastLeaseGetsTheDefault(t *testing.T) {
	now := time.Now()
	for name, followUntil := range map[string]*timestamppb.Timestamp{
		"missing": nil,
		"past":    timestamppb.New(now.Add(-time.Minute)),
	} {
		lease, clamped := leaseOf(followUntil, now)
		if !lease.Equal(now.Add(defaultLease)) || clamped {
			t.Fatalf("%s follow_until: lease %v (clamped %v), want the default %v", name, lease, clamped, defaultLease)
		}
	}
}

func TestAContainerEndingInterruptsTheFollowAndSaysWhy(t *testing.T) {
	send := newRecordingSend()
	fake := newFakeContainers("container-vllm", "container-router")
	handler := newTestHandler(send, fake, func(string) reconciliation.ReplicaOutputSources { return containerSources() })

	handler.HandleConsoleLogFollowRequest(followRequest(testStreamID, 0, time.Now().Add(time.Minute)))
	fake.waitStarted(t, 2)
	fake.endError["container-router"] = &containers.DockerNotFoundError{What: "container container-router"}
	close(fake.logs["container-router"])

	terminal := send.waitForTerminal(t)
	if terminal.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED {
		t.Fatalf("outcome = %v, want INTERRUPTED", terminal.GetStreamFinished())
	}
	joined := strings.Join(send.sourcedLines(), "\n")
	if !strings.Contains(joined, "The container router was removed") || !strings.Contains(joined, "open the live logs again") {
		t.Fatalf("the lines = %q, want the removal said with the next step", joined)
	}
	assertOperatorWording(t, joined)
	// The other container's follow was ended too: no reader outlives the
	// stream, and nothing re-attaches.
	if len(fake.tails) != 2 {
		t.Fatalf("%d container follows were started, want 2 and no re-attach", len(fake.tails))
	}
}

func TestAFollowTheNodeCannotServeIsOneFailedChunk(t *testing.T) {
	cases := []struct {
		name    string
		sources reconciliation.ReplicaOutputSources
		want    string
	}{
		{name: "an unknown replica", sources: reconciliation.ReplicaOutputSources{}, want: "does not run replica " + testReplicaID},
		{name: "nothing running", sources: reconciliation.ReplicaOutputSources{Tracked: true}, want: "has nothing running"},
		{
			name:    "an engine started before the last restart",
			sources: reconciliation.ReplicaOutputSources{Tracked: true, Engine: &fakeEngine{notCaptured: true}},
			want:    "started before the inference node's last restart",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			send := newRecordingSend()
			handler := newTestHandler(send, newFakeContainers(), func(replicaID string) reconciliation.ReplicaOutputSources {
				if replicaID != testReplicaID {
					t.Errorf("resolved replica %q, want %q", replicaID, testReplicaID)
				}
				return testCase.sources
			})
			handler.HandleConsoleLogFollowRequest(followRequest(testStreamID, 0, time.Now().Add(time.Minute)))
			terminal := send.waitForTerminal(t)
			assertOneFailedChunk(t, send, terminal, testCase.want)
		})
	}
}

func TestTheFollowLimitIsOneFailedChunk(t *testing.T) {
	send := newRecordingSend()
	engine := &fakeEngine{capture: engines.NewOutputCapture()}
	handler := newTestHandler(send, nil, func(string) reconciliation.ReplicaOutputSources {
		return reconciliation.ReplicaOutputSources{Tracked: true, Engine: engine}
	})
	t.Cleanup(func() { handler.Shutdown(0) })
	for index := range maximumConcurrentFollows {
		handler.HandleConsoleLogFollowRequest(followRequest(streamIDOf(index), 0, time.Now().Add(time.Minute)))
	}
	limited := newRecordingSend()
	handler.dependencies.Send = limited.send
	handler.HandleConsoleLogFollowRequest(followRequest(testStreamID, 0, time.Now().Add(time.Minute)))
	terminal := limited.waitForTerminal(t)
	assertOneFailedChunk(t, limited, terminal, "already following live logs for 8 viewers")
}

func streamIDOf(index int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", index)
}

func TestADirectProcessEngineIsFollowedAndItsExitInterrupts(t *testing.T) {
	send := newRecordingSend()
	engine := &fakeEngine{capture: engines.NewOutputCapture()}
	engine.capture.Publish("listening on 127.0.0.1:8000")
	handler := newTestHandler(send, nil, func(string) reconciliation.ReplicaOutputSources {
		return reconciliation.ReplicaOutputSources{Tracked: true, Engine: engine}
	})

	handler.HandleConsoleLogFollowRequest(followRequest(testStreamID, 10, time.Now().Add(time.Minute)))
	send.waitForLine(t, "[engine] listening on 127.0.0.1:8000")
	engine.capture.Publish("request served")
	send.waitForLine(t, "[engine] request served")
	engine.capture.End()

	terminal := send.waitForTerminal(t)
	if terminal.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED {
		t.Fatalf("outcome = %v, want INTERRUPTED", terminal.GetStreamFinished())
	}
	joined := strings.Join(send.sourcedLines(), "\n")
	if !strings.Contains(joined, "engine process ended") {
		t.Fatalf("the lines = %q, want the engine's end said", joined)
	}
	assertOperatorWording(t, joined)
}

func TestShutdownInterruptsEveryFollowAndRefusesNewOnes(t *testing.T) {
	send := newRecordingSend()
	fake := newFakeContainers("container-vllm", "container-router")
	handler := newTestHandler(send, fake, func(string) reconciliation.ReplicaOutputSources { return containerSources() })
	handler.HandleConsoleLogFollowRequest(followRequest(testStreamID, 0, time.Now().Add(time.Minute)))
	fake.waitStarted(t, 2)

	handler.Shutdown(0)

	terminal := send.terminal()
	if terminal == nil || terminal.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED {
		t.Fatalf("the terminal chunk after shutdown = %v, want INTERRUPTED (Shutdown joins it)", terminal)
	}
	if joined := strings.Join(send.sourcedLines(), "\n"); !strings.Contains(joined, "shutting down") {
		t.Fatalf("the lines = %q, want the shutdown said", joined)
	}
	refused := newRecordingSend()
	handler.dependencies.Send = refused.send
	handler.HandleConsoleLogFollowRequest(followRequest(streamIDOf(1), 0, time.Now().Add(time.Minute)))
	assertOneFailedChunk(t, refused, refused.waitForTerminal(t), "shutting down")
}

func TestAStopForAStreamNotRunningIsHarmless(t *testing.T) {
	send := newRecordingSend()
	handler := newTestHandler(send, nil, func(string) reconciliation.ReplicaOutputSources {
		return reconciliation.ReplicaOutputSources{}
	})
	handler.HandleConsoleLogFollowStop(stop(testStreamID))
	if chunks := send.delivered(); len(chunks) != 0 {
		t.Fatalf("a stop for no follow sent %d chunks", len(chunks))
	}
}

func assertOneFailedChunk(t *testing.T, send *recordingSend, terminal *platformv1.ConsoleLogChunk, want string) {
	t.Helper()
	if chunks := send.delivered(); len(chunks) != 1 {
		t.Fatalf("%d chunks, want exactly one terminal chunk", len(chunks))
	}
	if terminal.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_FAILED ||
		!terminal.GetStreamStarted() || terminal.GetConsoleLogStreamId() == "" {
		t.Fatalf("the chunk = %+v, want one started-and-FAILED chunk", terminal)
	}
	joined := strings.Join(terminal.GetLines(), "\n")
	if !strings.Contains(joined, want) {
		t.Fatalf("the line = %q, want it to say %q", joined, want)
	}
	assertOperatorWording(t, joined)
}

// assertOperatorWording pins the operator vocabulary: no internal
// component names reach the viewer.
func assertOperatorWording(t *testing.T, text string) {
	t.Helper()
	for _, internal := range []string{"lifecycle manager", "management stream", "compute device", "reconcil", "adopt"} {
		if strings.Contains(strings.ToLower(text), internal) {
			t.Fatalf("operator text %q names %q", text, internal)
		}
	}
}
