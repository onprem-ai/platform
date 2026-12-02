// Package consolelogfollow serves the control plane's console log follows
// (docs/proposals/console-log-follow.md; the contract's "Console log
// streams" section in contracts/management.md): ConsoleLogFollowRequest
// starts, or renews, one followed console log stream of an inference service
// replica's output, and ConsoleLogFollowStop ends it.
//
// One follow is one consolelog.Producer: source
// CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_OUTPUT, the control plane's
// console_log_stream_id, the replica id as the operation reference, and no
// log file — the follow observes a log the container engine (or the engine
// process capture) already keeps, and it is never archived. The node
// resolves the replica's output sources itself: every container of a
// container replica, followed concurrently through the container engine, or
// the engine process of a direct-process replica. Each line carries its
// source as the chunk's output_source.
//
// A follow ends one of three ways. A stop, or its lease (follow_until)
// passing, finishes it STOPPED. The replica's processes ending — a
// container stopping or being removed, the engine process exiting, which is
// what an undeploy or a restart does — finishes it INTERRUPTED with a line
// saying what happened; the follow never re-attaches to the new processes,
// because the operator should see the restart. The inference node shutting
// down finishes it INTERRUPTED too. A follow the node cannot serve is one
// terminal FAILED chunk whose line says why.
//
// A follow is not tied to one connection to the control plane: it keeps
// running across a redial (the producer's send window re-offers what the
// connection could not take), and its lease bounds it. The control plane
// renews the lease by repeating the request, and repeats it for every live
// follow after a redial; a repeat for a stream that is running only moves
// its lease, it never restarts the history.
package consolelogfollow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/consolelog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// The bounds of the follow design, constants with their reasons: no
// operator acts on these numbers, and each keeps one node's follows from
// costing more than a viewer can use.
const (
	// maximumConcurrentFollows is how many follows one inference node runs
	// at once. Each is one reader per output source (one container engine
	// log stream per container, or one subscriber on the engine's output),
	// and a handful of operators watching is the use; more is a runaway
	// client, not observation.
	maximumConcurrentFollows = 8
	// defaultHistoryLineCount is the recent lines per output source a
	// request that asks for none (zero) gets.
	defaultHistoryLineCount = 500
	// maximumHistoryLineCount is the recent lines per output source a follow
	// starts from at most: more than a live view can show usefully, and the
	// engine capture keeps 2000.
	maximumHistoryLineCount = 1000
	// defaultLease is the lease a request without a usable follow_until
	// (missing, or already past) gets: the control plane's own lease, which
	// it renews every 30 seconds.
	defaultLease = 90 * time.Second
	// maximumLease is how far ahead a follow_until may reach: a viewer that
	// vanished stops renewing, and the follow must end within minutes of
	// that, whatever the request said.
	maximumLease = 5 * time.Minute
	// recentlyEndedStreamLimit is how many ended stream ids are remembered,
	// so a repeat that arrives after its stream ended is not taken for a new
	// stream (see HandleConsoleLogFollowRequest).
	recentlyEndedStreamLimit = 1024
)

// containerLogFollower is the container engine's log follow (implemented by
// *containers.EngineClient).
type containerLogFollower interface {
	FollowContainerLogs(ctx context.Context, containerID string, tail int, onLine func(containers.LogLine)) error
}

// Dependencies are the seams the handler is built with.
type Dependencies struct {
	// InferenceNodeID is this node's id, on every chunk.
	InferenceNodeID string
	// Send offers one chunk to the node's connection to the control plane
	// (the management stream client's SendConsoleLogChunk); non-blocking.
	Send consolelog.Send
	// ReplicaOutputSources answers what a replica runs right now (the
	// replica reconciler's ReplicaOutputSources).
	ReplicaOutputSources func(inferenceServiceReplicaID string) reconciliation.ReplicaOutputSources
	// Containers follows a container's log; nil on a node that runs no
	// containers.
	Containers containerLogFollower
	// FlushInterval is the producers' coalescing time bound; zero keeps the
	// producer's default.
	FlushInterval time.Duration
	Logger        *slog.Logger
}

// Handler runs the follows of one inference node. Safe for concurrent use;
// its two handle methods return at once, because they run in the receive
// loop of the node's connection to the control plane.
type Handler struct {
	dependencies Dependencies
	logger       *slog.Logger

	mu            sync.Mutex
	follows       map[string]*follow
	recentlyEnded map[string]struct{}
	endedOrder    []string
	shuttingDown  bool
}

// follow is one running follow.
type follow struct {
	consoleLogStreamID string
	replicaID          string
	producer           *consolelog.Producer
	// leaseUpdates carries a renewed lease to the follow's goroutine;
	// capacity one, the newest replacing an unread older one.
	leaseUpdates chan time.Time
	// end asks the follow's goroutine to finish with a reason; closed once.
	end       chan followEnd
	endOnce   sync.Once
	done      chan struct{}
	leaseLock sync.Mutex
	lease     time.Time
}

// followEnd is why a follow was asked to end from outside: a stop, or the
// node shutting down.
type followEnd int

const (
	endStopped followEnd = iota + 1
	endShutdown
)

// NewHandler creates the follow handler.
func NewHandler(dependencies Dependencies) *Handler {
	logger := dependencies.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Handler{
		dependencies:  dependencies,
		logger:        logger,
		follows:       map[string]*follow{},
		recentlyEnded: map[string]struct{}{},
	}
}

// HandleConsoleLogFollowRequest starts the follow the request names, or
// renews its lease when it is already running. A request for a stream that
// already ended on this node is ignored and logged: its stream is finished,
// and starting it again would restart its sequence at 1, which the control
// plane deduplicates away — a new follow is a new stream id.
func (h *Handler) HandleConsoleLogFollowRequest(request *platformv1.ConsoleLogFollowRequest) {
	consoleLogStreamID := request.GetConsoleLogStreamId()
	if _, err := uuid.Parse(consoleLogStreamID); err != nil {
		// No stream can carry an answer without a valid id: the control
		// plane mints it, so this is its defect, and the log says so whole.
		h.logger.Error("ignoring a console log follow request whose console log stream id is not a UUID",
			"console_log_stream_id", consoleLogStreamID, "error", err.Error())
		return
	}
	now := time.Now()
	lease, leaseClamped := leaseOf(request.GetFollowUntil(), now)

	h.mu.Lock()
	if running, ok := h.follows[consoleLogStreamID]; ok {
		h.mu.Unlock()
		running.renew(lease)
		return
	}
	if _, ended := h.recentlyEnded[consoleLogStreamID]; ended {
		h.mu.Unlock()
		h.logger.Info("ignoring a console log follow request for a stream that already ended on this node",
			"console_log_stream_id", consoleLogStreamID)
		return
	}
	replicaID := request.GetInferenceServiceReplica().GetInferenceServiceReplicaId()
	producer, err := h.newProducer(consoleLogStreamID, replicaID)
	if err != nil {
		h.mu.Unlock()
		h.logger.Error("could not start a console log follow", "console_log_stream_id", consoleLogStreamID,
			"error", err.Error())
		return
	}
	if refusal := h.refusalLocked(request, replicaID); refusal != "" {
		h.rememberEndedLocked(consoleLogStreamID)
		h.mu.Unlock()
		producer.Write(refusal)
		producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_FAILED)
		return
	}
	sources := h.dependencies.ReplicaOutputSources(replicaID)
	running := &follow{
		consoleLogStreamID: consoleLogStreamID,
		replicaID:          replicaID,
		producer:           producer,
		leaseUpdates:       make(chan time.Time, 1),
		end:                make(chan followEnd, 1),
		done:               make(chan struct{}),
		lease:              lease,
	}
	failure := unservableReason(replicaID, sources, h.dependencies.Containers)
	if failure == "" {
		h.follows[consoleLogStreamID] = running
	} else {
		h.rememberEndedLocked(consoleLogStreamID)
	}
	h.mu.Unlock()
	if failure != "" {
		producer.Write(failure)
		producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_FAILED)
		return
	}
	historyLineCount, historyClamped := historyLineCountOf(request.GetHistoryLineCount())
	if clamp := clampLine(request, historyLineCount, historyClamped, lease, leaseClamped); clamp != "" {
		producer.Write(clamp)
	}
	go h.run(running, sources, historyLineCount)
}

// HandleConsoleLogFollowStop ends the follow the stop names, STOPPED. A stop
// for a stream this node does not run is logged and ignored: it ended
// already, or it never started here.
func (h *Handler) HandleConsoleLogFollowStop(stop *platformv1.ConsoleLogFollowStop) {
	h.mu.Lock()
	running, ok := h.follows[stop.GetConsoleLogStreamId()]
	h.mu.Unlock()
	if !ok {
		h.logger.Info("ignoring a console log follow stop for a stream this node does not run",
			"console_log_stream_id", stop.GetConsoleLogStreamId())
		return
	}
	running.ask(endStopped)
}

// Shutdown ends every follow INTERRUPTED, saying the inference node is
// shutting down, and refuses new ones; it waits for their terminal chunks
// to be offered, at most timeout (zero or less waits for all). Called while
// the node's connection to the control plane is still up, so the terminal
// chunks have a queue to go out on. Idempotent.
func (h *Handler) Shutdown(timeout time.Duration) {
	h.mu.Lock()
	h.shuttingDown = true
	running := make([]*follow, 0, len(h.follows))
	for _, each := range h.follows {
		running = append(running, each)
	}
	h.mu.Unlock()
	for _, each := range running {
		each.ask(endShutdown)
	}
	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	for _, each := range running {
		select {
		case <-each.done:
		case <-deadline:
			h.logger.Warn("stopping with console log follows that did not finish in time",
				"timeout", timeout.String())
			return
		}
	}
}

// newProducer builds one follow's producer. Called with the mutex held; it
// opens no file and does no I/O.
func (h *Handler) newProducer(consoleLogStreamID, replicaID string) (*consolelog.Producer, error) {
	return consolelog.NewProducer(consolelog.Options{
		InferenceNodeID:    h.dependencies.InferenceNodeID,
		ConsoleLogSource:   platformv1.ConsoleLogSource_CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_OUTPUT,
		OperationReference: replicaID,
		Send:               h.dependencies.Send,
		WithoutLogFile:     true,
		ConsoleLogStreamID: consoleLogStreamID,
		FlushInterval:      h.dependencies.FlushInterval,
		Logger:             h.logger,
	})
}

// refusalLocked is the reason a request is refused before its target is
// looked at, in operator words, or empty. Called with the mutex held.
func (h *Handler) refusalLocked(request *platformv1.ConsoleLogFollowRequest, replicaID string) string {
	switch {
	case h.shuttingDown:
		return "The inference node is shutting down, so its live logs cannot be followed right now. " +
			"Open the live logs again once the inference node is back."
	case request.GetInferenceServiceReplica() == nil || replicaID == "":
		return "The request to follow live logs named no replica, so there is nothing to follow. " +
			"Open the live logs again from the replica."
	case len(h.follows) >= maximumConcurrentFollows:
		return fmt.Sprintf(
			"This inference node is already following live logs for %d viewers, the most it follows at "+
				"once. Close a live logs view you no longer need, then open this one again.",
			maximumConcurrentFollows)
	}
	return ""
}

// unservableReason is why the resolved target cannot be followed, in
// operator words, or empty.
func unservableReason(
	replicaID string,
	sources reconciliation.ReplicaOutputSources,
	containerFollower containerLogFollower,
) string {
	switch {
	case !sources.Tracked:
		return fmt.Sprintf(
			"This inference node does not run replica %s: it was removed from this node or never "+
				"deployed here. Open the live logs from the replica's current entry on the inference "+
				"service.", replicaID)
	case sources.Engine == nil && len(sources.Containers) == 0:
		return fmt.Sprintf(
			"Replica %s has nothing running on this inference node right now (it is starting, stopping, "+
				"or stopped), so there is no output to follow. Open the live logs again once the replica "+
				"is running.", replicaID)
	case sources.Engine == nil && containerFollower == nil:
		return fmt.Sprintf(
			"Replica %s runs containers, but this inference node has no connection to its container "+
				"engine to read their output. Check that Docker is running on the inference node, then "+
				"open the live logs again.", replicaID)
	}
	return ""
}

// rememberEndedLocked records an ended stream id, forgetting the oldest
// beyond the bound. Called with the mutex held.
func (h *Handler) rememberEndedLocked(consoleLogStreamID string) {
	h.recentlyEnded[consoleLogStreamID] = struct{}{}
	h.endedOrder = append(h.endedOrder, consoleLogStreamID)
	for len(h.endedOrder) > recentlyEndedStreamLimit {
		delete(h.recentlyEnded, h.endedOrder[0])
		h.endedOrder = h.endedOrder[1:]
	}
}

// forget drops a finished follow from the running set.
func (h *Handler) forget(running *follow) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.follows, running.consoleLogStreamID)
	h.rememberEndedLocked(running.consoleLogStreamID)
}

// renew moves the lease to the later of the current one and lease.
func (f *follow) renew(lease time.Time) {
	f.leaseLock.Lock()
	defer f.leaseLock.Unlock()
	if !lease.After(f.lease) {
		return
	}
	f.lease = lease
	// Capacity one, and only renew sends, under the lock: an unread older
	// lease is replaced, never queued behind, so the send never blocks.
	select {
	case <-f.leaseUpdates:
	default:
	}
	f.leaseUpdates <- lease
}

// ask asks the follow's goroutine to end; the first reason wins.
func (f *follow) ask(reason followEnd) {
	f.endOnce.Do(func() { f.end <- reason })
}

// sourceEnded is one output source's reader ending on its own.
type sourceEnded struct {
	line string
}

// run is one follow, from its history to its terminal chunk.
func (h *Handler) run(running *follow, sources reconciliation.ReplicaOutputSources, historyLineCount int) {
	defer close(running.done)
	defer h.forget(running)
	ctx, cancel := context.WithCancel(context.Background())
	// Every reader is joined before the terminal chunk, so none writes after
	// Finish. A WaitGroup, not errgroup: a reader ending is data (which
	// ending decides the outcome), never a failure that cancels the others.
	var readers sync.WaitGroup
	ended := make(chan sourceEnded, len(sources.Containers)+1)
	if sources.Engine != nil {
		failure := h.startEngineReader(ctx, &readers, running, sources.Engine, historyLineCount, ended)
		if failure != "" {
			cancel()
			running.producer.Write(failure)
			running.producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_FAILED)
			return
		}
	}
	for _, container := range sources.Containers {
		readers.Add(1)
		go func() {
			defer readers.Done()
			err := h.dependencies.Containers.FollowContainerLogs(ctx, container.ContainerID, historyLineCount,
				func(line containers.LogLine) {
					running.producer.WriteFrom(container.ContainerName, line.Text)
				})
			if ctx.Err() == nil {
				ended <- sourceEnded{line: containerEndedLine(container.ContainerName, err)}
			}
		}()
	}

	outcome, finalLine := h.await(running, ended)
	cancel()
	readers.Wait()
	if finalLine != "" {
		running.producer.Write(finalLine)
	}
	running.producer.Finish(outcome)
}

// await waits for the follow's ending and answers its outcome and the line
// that says what happened (empty for a stop or a lease).
func (h *Handler) await(running *follow, ended <-chan sourceEnded) (platformv1.ConsoleLogStreamOutcome, string) {
	running.leaseLock.Lock()
	lease := running.lease
	running.leaseLock.Unlock()
	timer := time.NewTimer(time.Until(lease))
	defer timer.Stop()
	for {
		select {
		case renewed := <-running.leaseUpdates:
			timer.Reset(time.Until(renewed))
		case <-timer.C:
			return platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_STOPPED, ""
		case reason := <-running.end:
			if reason == endShutdown {
				return platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED,
					"The inference node is shutting down, so following the live logs ended. Open the " +
						"live logs again once the inference node is back."
			}
			return platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_STOPPED, ""
		case source := <-ended:
			h.logger.Info("a followed replica's process ended; the console log follow ends",
				"console_log_stream_id", running.consoleLogStreamID, "replica_id", running.replicaID)
			return platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED, source.line
		}
	}
}

// startEngineReader subscribes to a direct-process engine's output, writes
// its history, and starts the reader of its later lines. It answers the
// operator's reason when the engine's output cannot be followed.
func (h *Handler) startEngineReader(
	ctx context.Context,
	readers *sync.WaitGroup,
	running *follow,
	engine reconciliation.EngineOutputFollower,
	historyLineCount int,
	ended chan<- sourceEnded,
) string {
	history, subscription, err := engine.FollowOutput(historyLineCount)
	if err != nil {
		if errors.Is(err, engines.ErrOutputNotCaptured) {
			return "The output of this model's engine cannot be followed: the engine was started before " +
				"the inference node's last restart, and the inference node can only follow the output " +
				"of engines it started itself. Restart the replica to follow its output."
		}
		// Not a state an operator can fix: the reason is carried whole
		// (redacted) so it reaches whoever debugs it.
		return "Following the output of this model's engine failed: " +
			redaction.RedactSensitiveText(err.Error(), redaction.DefaultTextLimit)
	}
	for _, line := range history {
		running.producer.WriteFrom(reconciliation.EngineOutputSourceName, line)
	}
	readers.Add(1)
	go func() {
		defer readers.Done()
		defer subscription.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case line, open := <-subscription.Lines():
				if omitted := subscription.TakeOmittedLineCount(); omitted > 0 {
					running.producer.WriteFrom(reconciliation.EngineOutputSourceName, fmt.Sprintf(
						"(%d lines of the engine's output are left out here: they arrived faster than "+
							"they could be sent)", omitted))
				}
				if !open {
					ended <- sourceEnded{line: "The model's engine process ended, so following the live " +
						"logs ended. If the replica restarts, open the live logs again to follow the new " +
						"engine process."}
					return
				}
				running.producer.WriteFrom(reconciliation.EngineOutputSourceName, line)
			}
		}
	}()
	return ""
}

// containerEndedLine says, in operator words, why one container's log ended.
func containerEndedLine(containerName string, err error) string {
	var notFound *containers.DockerNotFoundError
	switch {
	case err == nil:
		return fmt.Sprintf(
			"The container %s stopped, so following the live logs ended. If the replica restarts, "+
				"open the live logs again to follow its new containers.", containerName)
	case errors.As(err, &notFound):
		return fmt.Sprintf(
			"The container %s was removed, so following the live logs ended. If the replica restarts, "+
				"open the live logs again to follow its new containers.", containerName)
	default:
		return fmt.Sprintf(
			"Reading the output of container %s failed, so following the live logs ended: %s. Open "+
				"the live logs again to retry.",
			containerName, redaction.RedactSensitiveText(err.Error(), redaction.DefaultTextLimit))
	}
}

// historyLineCountOf is the recent lines per source a request gets, and
// whether it asked for more than the bound.
func historyLineCountOf(requested uint32) (int, bool) {
	switch {
	case requested == 0:
		return defaultHistoryLineCount, false
	case requested > maximumHistoryLineCount:
		return maximumHistoryLineCount, true
	}
	return int(requested), false
}

// leaseOf is when a follow ends unless renewed, and whether the request
// reached further ahead than the bound. A missing or past follow_until gets
// the default lease.
func leaseOf(followUntil *timestamppb.Timestamp, now time.Time) (time.Time, bool) {
	if followUntil == nil {
		return now.Add(defaultLease), false
	}
	requested := followUntil.AsTime()
	if !requested.After(now) {
		return now.Add(defaultLease), false
	}
	if requested.Sub(now) > maximumLease {
		return now.Add(maximumLease), true
	}
	return requested, false
}

// clampLine is the stream's first line when the request was clamped,
// saying what was asked and what the follow does instead; empty otherwise.
func clampLine(
	request *platformv1.ConsoleLogFollowRequest,
	historyLineCount int,
	historyClamped bool,
	lease time.Time,
	leaseClamped bool,
) string {
	line := ""
	if historyClamped {
		line = fmt.Sprintf(
			"Showing the last %d lines of each process's output, the most the live logs show, instead of "+
				"the %d requested.", historyLineCount, request.GetHistoryLineCount())
	}
	if leaseClamped {
		if line != "" {
			line += " "
		}
		line += fmt.Sprintf(
			"Following until %s UTC, at most %d minutes ahead; keeping the live logs open renews it.",
			lease.UTC().Format("15:04:05"), int(maximumLease/time.Minute))
	}
	return line
}
