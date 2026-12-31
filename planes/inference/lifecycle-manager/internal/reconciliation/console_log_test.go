// The deployment console log, pinned end to end through the same harness
// the container lifecycle tests drive: the stream exists exactly while a
// container replica deploys, the containers' lines reach the chunks with
// their container as the chunk's output_source, the status carries the stream id from
// CONTAINER_STARTING, the outcome follows the transition's end (READY ends
// it SUCCEEDED, a failed start ends it FAILED), a refused log read costs
// the viewer a quiet poll and never the deployment, and a reconciler
// without the seams wired (the CLI, the bare tests) builds no stream at
// all.
package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// consoleLogRecordingSend records every chunk the producer offers, and can
// be told to refuse (the management stream absent or behind) so the send
// window's re-offer is exercisable.
type consoleLogRecordingSend struct {
	mu              sync.Mutex
	chunks          []*platformv1.ConsoleLogChunk
	refuse          bool
	terminalOffered chan struct{}
	releaseTerminal <-chan struct{}
}

func (s *consoleLogRecordingSend) send(chunk *platformv1.ConsoleLogChunk) bool {
	if chunk.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED && s.terminalOffered != nil {
		close(s.terminalOffered)
		<-s.releaseTerminal
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refuse {
		return false
	}
	s.chunks = append(s.chunks, chunk)
	return true
}

func (s *consoleLogRecordingSend) delivered() []*platformv1.ConsoleLogChunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*platformv1.ConsoleLogChunk(nil), s.chunks...)
}

// lines renders the delivered lines as a viewer does: each prefixed by its
// chunk's output_source, "[source] line". The prefix is never in a line's
// text, so an assertion on it pins the chunk's output_source.
func (s *consoleLogRecordingSend) lines() string {
	var lines []string
	for _, chunk := range s.delivered() {
		for _, line := range chunk.GetLines() {
			if chunk.GetOutputSource() != "" {
				line = "[" + chunk.GetOutputSource() + "] " + line
			}
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func (s *consoleLogRecordingSend) terminalOutcome() (platformv1.ConsoleLogStreamOutcome, bool) {
	for _, chunk := range s.delivered() {
		if chunk.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED {
			return chunk.GetStreamFinished(), true
		}
	}
	return 0, false
}

// specOfContainerTestDesiredState is the container test spec, validated
// into the domain's ReplicaSpec.
func specOfContainerTestDesiredState() *ReplicaSpec {
	spec, err := replicaSpecFromProtobuf(containerSpec())
	if err != nil {
		panic(err)
	}
	return spec
}

// consoleLogTestReconciler is the container lifecycle harness with the
// console log seams wired: the fake executor's container answers its log
// reads with the given text, written at the nanosecond the container
// started, so the follower's cursor deduplication is exercised against the
// daemon's own since semantics.
func consoleLogTestReconciler(
	t *testing.T,
	send *consoleLogRecordingSend,
	initialLogsByContainerName map[string]string,
) (*ReplicaReconciler, *fakeContainerExecutor, string) {
	t.Helper()
	executor := &fakeContainerExecutor{initialLogsByContainerID: initialLogsByContainerName}
	directory := t.TempDir()
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:     testPlanStore,
		ModelWeightsRoot:    func() string { return "/mw" },
		ContainerExecutor:   executor,
		ConsoleLogSend:      send.send,
		ConsoleLogDirectory: directory,
		InferenceNodeID:     "487be2ba-ef1e-453b-9d6b-9f6b75732ff5",
		// Fast polls: the follower samples at this cadence.
		TransitionPollIntervalSeconds: 0.05,
	})
	return reconciler, executor, directory
}

// PhaseReady is published before console-log finalization. The transition's
// done channel, not that intermediate observation, joins all of its work.
func awaitConsoleLogTransition(t *testing.T, reconciler *ReplicaReconciler) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testwait.DefaultTimeout)
	defer cancel()
	if err := reconciler.WaitForTransitions(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestDeploymentConsoleLogStreamsTheContainersOutputToReady(t *testing.T) {
	send := &consoleLogRecordingSend{}
	reconciler, executor, directory := consoleLogTestReconciler(t, send, map[string]string{
		"engine": "Loading weights: 10%\n47% |███ | 32 MiB/s",
	})

	// The deployment parks in MODEL_LOADING: the engine declares a startup
	// marker, and nothing has matched it yet — the exact window a console
	// log stream exists for.
	if err := reconciler.Reconcile(context.Background(), logPhaseMarkerDesiredState()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	var streamID string
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		if len(statuses) != 1 || statuses[0].Phase != phaseModelLoading {
			return false
		}
		streamID = statuses[0].ConsoleLogStreamID
		return streamID != ""
	}, "the status to carry the console log stream id while the model loads")

	// The containers' lines stream, each chunk naming the container that
	// printed them as its output_source, and the first chunk marks the
	// stream started.
	testwait.Eventually(t, func() bool {
		return strings.Contains(send.lines(), "[engine] 47% |███ | 32 MiB/s")
	}, "the container's lines to reach the console log chunks")
	firstChunk := send.delivered()[0]
	if !firstChunk.GetStreamStarted() {
		t.Fatalf("the first chunk does not mark the stream started")
	}
	if firstChunk.GetConsoleLogSource() != platformv1.ConsoleLogSource_CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_DEPLOYMENT {
		t.Fatalf("the chunk names source %v, want the replica deployment source", firstChunk.GetConsoleLogSource())
	}
	if firstChunk.GetOperationReference() == "" {
		t.Fatalf("the chunk carries no operation reference (the replica id)")
	}
	for _, chunk := range send.delivered() {
		if chunk.GetConsoleLogStreamId() != streamID {
			t.Fatalf("a chunk names stream %q, want the status's %q", chunk.GetConsoleLogStreamId(), streamID)
		}
		if chunk.GetInferenceNodeId() != "487be2ba-ef1e-453b-9d6b-9f6b75732ff5" {
			t.Fatalf("a chunk names inference node %q", chunk.GetInferenceNodeId())
		}
		if len(chunk.GetLines()) > 0 && chunk.GetOutputSource() != "engine" {
			t.Fatalf("a chunk with lines names output source %q, want the container's name", chunk.GetOutputSource())
		}
		for _, line := range chunk.GetLines() {
			if strings.HasPrefix(line, "[engine]") {
				t.Fatalf("a line carries the container prefix in its text: %q", line)
			}
		}
	}
	// The cursor deduplicates: the initial text streams once, however many
	// polls read it.
	if got := strings.Count(send.lines(), "[engine] 47% |███ | 32 MiB/s"); got != 1 {
		t.Fatalf("the container's progress line streamed %d times, want exactly 1 (the cursor must deduplicate): %q", got, send.lines())
	}

	// The engine keeps loading aloud: a line the marker does not match
	// streams while the deployment is still in MODEL_LOADING.
	executor.appendContainerLogs("container-1", "warming up")
	testwait.Eventually(t, func() bool {
		return strings.Contains(send.lines(), "[engine] warming up")
	}, "the appended line to stream")
	if got := strings.Count(send.lines(), "[engine] warming up"); got != 1 {
		t.Fatalf("the appended line streamed %d times, want exactly 1: %q", got, send.lines())
	}
	// The engine finishes loading: its own log says so, the marker matches,
	// and the deployment reaches READY. The marker line itself is the
	// transition's evidence, not the stream's: it can end the transition
	// inside the follower's own poll interval, and a line written in the
	// deployment's last instant is the file's to keep, never guaranteed the
	// live stream's.
	executor.appendContainerLogs("container-1", testEngineLoadedLine)
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")
	// READY ends the stream SUCCEEDED, and the terminal chunk is the last.
	awaitConsoleLogTransition(t, reconciler)
	outcome, terminal := send.terminalOutcome()
	if !terminal || outcome != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED {
		t.Fatalf("the stream's terminal outcome is (%v, %v), want SUCCEEDED", outcome, terminal)
	}
	chunks := send.delivered()
	if chunks[len(chunks)-1].GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED {
		t.Fatalf("the terminal chunk is not the last chunk delivered")
	}
	// The log file keeps the whole run, named by the replica and the stream.
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("reading the console log directory: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("the console log directory holds %d files, want 1", len(entries))
	}
	archived, err := os.ReadFile(filepath.Join(directory, entries[0].Name()))
	if err != nil {
		t.Fatalf("reading the console log file: %v", err)
	}
	if !strings.Contains(string(archived), "[engine] warming up") {
		t.Fatalf("the console log file lost the run's lines: %q", string(archived))
	}
	if !strings.HasPrefix(entries[0].Name(), firstChunk.GetOperationReference()+"-"+streamID) {
		t.Fatalf("the console log file is named %q, want the replica and stream id", entries[0].Name())
	}
	// After the finish the status KEEPS the id: the deploy it named is over,
	// and an operator reading its output is mid-diagnosis — the panel reopens
	// the finished stream with its replay window.
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].ConsoleLogStreamID == streamID
	}, "the status to keep the finished stream's id")
}

func TestADeploymentConsoleLogMintsAFreshStreamForTheNextRun(t *testing.T) {
	send := &consoleLogRecordingSend{}
	reconciler, _, _ := consoleLogTestReconciler(t, send, nil)
	spec := specOfContainerTestDesiredState()
	tracked := newTrackedReplica(spec, 1, nil)
	reconciler.mu.Lock()
	reconciler.trackedReplicas[spec.InferenceServiceReplicaID] = tracked
	reconciler.mu.Unlock()

	// The first deploy runs and finishes.
	reconciler.startDeploymentConsoleLog(tracked)
	first := consoleLogStreamIDOf(tracked)
	if first == "" {
		t.Fatalf("the first deploy minted no stream")
	}
	reconciler.finishReplicaConsoleLog(
		tracked, platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_FAILED)
	// The finished id stays: the failed deploy's output stays reachable.
	if got := consoleLogStreamIDOf(tracked); got != first {
		t.Fatalf("the finished id = %q, want the finished stream's %q", got, first)
	}

	// The second deploy mints its own stream and the status carries the new
	// one, not the failed one it just replaced.
	reconciler.startDeploymentConsoleLog(tracked)
	second := consoleLogStreamIDOf(tracked)
	if second == "" || second == first {
		t.Fatalf("the second deploy reused the first stream's id %q", first)
	}
	reconciler.finishReplicaConsoleLog(
		tracked, platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
	if got := consoleLogStreamIDOf(tracked); got != second {
		t.Fatalf("the finished id = %q, want the second stream's %q", got, second)
	}
}

func TestDeploymentConsoleLogEndsFailedWhenTheContainersCannotStart(t *testing.T) {
	send := &consoleLogRecordingSend{}
	reconciler, executor, _ := consoleLogTestReconciler(t, send, nil)
	executor.startError = errors.New("Docker refused to create the container: no space left on device")

	if err := reconciler.Reconcile(context.Background(), containerTestDesiredState()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseFailed
	}, "the replica to fail")
	outcome, terminal := send.terminalOutcome()
	if !terminal || outcome != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_FAILED {
		t.Fatalf("the stream's terminal outcome is (%v, %v), want FAILED", outcome, terminal)
	}
}

func TestDeploymentConsoleLogSurvivesARefusedLogRead(t *testing.T) {
	send := &consoleLogRecordingSend{}
	reconciler, executor, _ := consoleLogTestReconciler(t, send, map[string]string{
		"engine": "Loading weights: 10%",
	})
	executor.readLogsError = errors.New("the daemon reset the connection mid-read")

	if err := reconciler.Reconcile(context.Background(), containerTestDesiredState()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	// The observation must not fail the deployment it observes: the replica
	// reaches READY with a quiet stream.
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY despite the refused log read")
	awaitConsoleLogTransition(t, reconciler)
	outcome, terminal := send.terminalOutcome()
	if !terminal || outcome != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED {
		t.Fatalf("the stream's terminal outcome is (%v, %v), want SUCCEEDED", outcome, terminal)
	}
}

func TestDeploymentConsoleLogStreamsAgainAfterTheSendWindowRefuses(t *testing.T) {
	send := &consoleLogRecordingSend{}
	reconciler, executor, _ := consoleLogTestReconciler(t, send, map[string]string{
		"engine": "Loading weights: 10%",
	})
	// The management stream is behind while the model loads: every chunk
	// waits in the producer's send window.
	send.mu.Lock()
	send.refuse = true
	send.mu.Unlock()
	if err := reconciler.Reconcile(context.Background(), logPhaseMarkerDesiredState()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseModelLoading
	}, "the replica to park in MODEL_LOADING behind the refused send")
	if delivered := send.delivered(); len(delivered) != 0 {
		t.Fatalf("chunks were delivered while the send refused: %d", len(delivered))
	}
	// The stream comes back mid-run: the next flush re-offers the window
	// oldest-first, the new lines behind it, densely sequenced.
	send.mu.Lock()
	send.refuse = false
	send.mu.Unlock()
	testwait.Eventually(t, func() bool {
		return strings.Contains(send.lines(), "[engine] Loading weights: 10%")
	}, "the re-offered window's lines")
	// Post-recovery streaming, on a line the marker does not match (a line
	// that ends the transition can beat the follower's next poll, and a
	// last-instant line is the file's to keep, never the stream's promise).
	executor.appendContainerLogs("container-1", "warming up")
	testwait.Eventually(t, func() bool {
		return strings.Contains(send.lines(), "[engine] warming up")
	}, "the lines written after the recovery")
	executor.appendContainerLogs("container-1", testEngineLoadedLine)
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")
	awaitConsoleLogTransition(t, reconciler)
	_, terminal := send.terminalOutcome()
	if !terminal {
		t.Fatalf("the recovered stream never ended")
	}
	var last uint64
	for _, chunk := range send.delivered() {
		if chunk.GetSequence() != last+1 {
			t.Fatalf("the delivered sequences are not dense: %d after %d", chunk.GetSequence(), last)
		}
		last = chunk.GetSequence()
	}
}

// Force the ordering that CI exposed rather than hoping the scheduler hits it:
// READY is visible while terminal delivery is held, and only the completion
// channel guarantees that the terminal outcome can be asserted.
func TestDeploymentCompletionWaitsForConsoleLogFinalization(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	send := &consoleLogRecordingSend{terminalOffered: make(chan struct{}), releaseTerminal: release}
	reconciler, _, _ := consoleLogTestReconciler(t, send, nil)
	// Registered after the reconciler (and its temporary directory), so it
	// runs first: the held transition is released and joined before the
	// directory it finalizes its log file into is removed.
	t.Cleanup(func() {
		unblock()
		ctx, cancel := context.WithTimeout(context.Background(), testwait.DefaultTimeout)
		defer cancel()
		if err := reconciler.WaitForTransitions(ctx); err != nil {
			t.Error(err)
		}
	})
	if err := reconciler.Reconcile(t.Context(), containerTestDesiredState()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-send.terminalOffered:
	case <-time.After(testwait.DefaultTimeout):
		t.Fatal("the deployment never offered its terminal console-log chunk")
	}
	statuses := reconciler.Observe()
	if len(statuses) != 1 || statuses[0].Phase != PhaseReady {
		t.Fatalf("statuses while finalization is held = %+v, want READY", statuses)
	}
	reconciler.mu.Lock()
	done := reconciler.trackedReplicas[statuses[0].InferenceServiceReplicaID].transitionDone
	reconciler.mu.Unlock()
	select {
	case <-done:
		t.Fatal("the transition completed before terminal delivery finished")
	default:
	}
	if _, terminal := send.terminalOutcome(); terminal {
		t.Fatal("the held terminal chunk was already delivered")
	}
	unblock()
	awaitConsoleLogTransition(t, reconciler)
	if outcome, terminal := send.terminalOutcome(); !terminal || outcome != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED {
		t.Fatalf("terminal outcome after completion = (%v, %v), want SUCCEEDED", outcome, terminal)
	}
}

func TestDeploymentConsoleLogIsAbsentWithoutTheSeamsWired(t *testing.T) {
	// The bare reconciler — the CLI's and the bare tests' shape, no console
	// log deps at all.
	executor := &fakeContainerExecutor{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:   testPlanStore,
		ModelWeightsRoot:  func() string { return "/mw" },
		ContainerExecutor: executor,
	})
	if err := reconciler.Reconcile(context.Background(), containerTestDesiredState()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")
	statuses := reconciler.Observe()
	if statuses[0].ConsoleLogStreamID != "" {
		t.Fatalf("a reconciler without the console log seams reported stream %q", statuses[0].ConsoleLogStreamID)
	}
}

func TestDeploymentConsoleLogFollowerExitsWhenTheStreamFinishes(t *testing.T) {
	// The follower is cancelled and awaited by the finish, so a producer
	// never sees a late line from a follower that outlived its transition —
	// driven directly, because the phase machine's own paths above already
	// end-to-end the wiring.
	send := &consoleLogRecordingSend{}
	reconciler, _, _ := consoleLogTestReconciler(t, send, nil)
	spec := specOfContainerTestDesiredState()
	tracked := newTrackedReplica(spec, 1, nil)
	reconciler.mu.Lock()
	reconciler.trackedReplicas[spec.InferenceServiceReplicaID] = tracked
	reconciler.mu.Unlock()
	reconciler.startDeploymentConsoleLog(tracked)
	runtime := &ContainerRuntime{Containers: []containerRecordBoundary{{
		ContainerName: "engine",
		ContainerID:   "container-1",
	}}}
	reconciler.startDeploymentConsoleLogFollower(tracked, runtime, time.Now().Add(-time.Minute).UnixNano())
	reconciler.mu.Lock()
	consoleLog := tracked.consoleLog
	reconciler.mu.Unlock()
	if consoleLog == nil || consoleLog.done == nil {
		t.Fatalf("the follower did not start (no done channel)")
	}
	reconciler.finishReplicaConsoleLog(
		tracked, platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
	select {
	case <-consoleLog.done:
	default:
		t.Fatalf("the follower's done channel is still open after the finish")
	}
	outcome, terminal := send.terminalOutcome()
	if !terminal || outcome != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED {
		t.Fatalf("the stream's terminal outcome is (%v, %v), want SUCCEEDED", outcome, terminal)
	}
}

// TestTheConsoleLogSweepRemovesOldRunLogsOfEveryReplica: the count bound
// only ever reaches the replica that starts a run, so the age bound is what
// removes the run logs of a replica that is gone.
func TestTheConsoleLogSweepRemovesOldRunLogsOfEveryReplica(t *testing.T) {
	directory := t.TempDir()
	reconciler := &ReplicaReconciler{consoleLogDirectory: directory, logger: slog.New(slog.DiscardHandler)}
	write := func(name string, age time.Duration) string {
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte("line\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		modified := time.Now().Add(-age)
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
		return path
	}
	goneOld := write("gone-replica-1.log", consoleLogRetentionAge+time.Hour)
	goneRecent := write("gone-replica-2.log", consoleLogRetentionAge-time.Hour)
	notARunLog := write("gone-replica-3.txt", consoleLogRetentionAge+time.Hour)
	var running []string
	for run := range consoleLogRetentionCount {
		running = append(running, write(fmt.Sprintf("running-%02d.log", run), time.Duration(consoleLogRetentionCount-run)*time.Minute))
	}

	reconciler.sweepConsoleLogFiles("running", filepath.Join(directory, "running-new.log"))

	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}
	if exists(goneOld) {
		t.Fatalf("%s is older than %s and stayed", goneOld, consoleLogRetentionAge)
	}
	if !exists(goneRecent) || !exists(notARunLog) {
		t.Fatalf("the sweep removed a recent run log or a file that is not a run log")
	}
	// The new run makes the replica's count one too many: its oldest run goes.
	if exists(running[0]) {
		t.Fatalf("the oldest of %d run logs stayed", consoleLogRetentionCount)
	}
	for _, path := range running[1:] {
		if !exists(path) {
			t.Fatalf("%s is one of the newest runs and was removed", path)
		}
	}
}
