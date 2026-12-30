// The deployment console log: one console log stream per container replica
// deployment run (contracts/management.md). The observation
// half of a deployment — the containers' own output, from their start until
// the transition ends — deliberately separate from the startup-marker
// matcher, which reads the same logs for evidence and may fail the replica
// on a read this stream must survive: a missing console log stream never
// blocks the deployment it observes, and a Docker hiccup costs the viewer
// one quiet poll, not the replica.
//
// The stream starts when the containers do (the since-cursor is sampled
// before they exist, exactly as the marker loop's is, so an engine that
// prints its first lines while start is still waiting is still caught) and
// ends with the transition's outcome: READY ends it SUCCEEDED, a failure
// ends it FAILED, a cancellation or a stop ends it INTERRUPTED. The stream
// id rides the replica's status from CONTAINER_STARTING on, so the panel
// opens beside the phase it explains.

package reconciliation

import (
	"cmp"
	"context"
	"github.com/google/uuid"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/consolelog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// replicaConsoleLog is one deployment's console log state on a tracked
// replica: the producer, the follower's cancellation, and the follower's
// done channel (nil cancel and done while no follower runs — a deployment
// that failed before the containers existed). Guarded by the reconciler
// mutex like every tracked field.
type replicaConsoleLog struct {
	producer *consolelog.Producer
	cancel   context.CancelFunc
	done     chan struct{}
}

// consoleLogStreamIDOf is the tracked replica's console log stream id: the
// live stream's while a deploy runs, the most recent finished one's after it
// ended, empty when this process never ran one (a direct-process replica, an
// adopted one, a node without the seams wired). The caller holds the
// reconciler mutex.
func consoleLogStreamIDOf(tracked *trackedReplica) string {
	if tracked.consoleLog != nil {
		return tracked.consoleLog.producer.ID()
	}
	return tracked.finishedConsoleLogStreamID
}

// startDeploymentConsoleLog creates the deployment's console log stream and
// records it on the tracked replica, so the status carries the id from
// CONTAINER_STARTING on. A producer that cannot be built — a log directory
// that will not open — is logged with its complete reason and costs the
// deployment nothing: the stream is observation, and its absence is
// silent-by-design on the deployment's own paths (the operator still has
// the phase, the status line, and the error reports).
func (r *ReplicaReconciler) startDeploymentConsoleLog(tracked *trackedReplica) {
	replicaID := tracked.spec.InferenceServiceReplicaID
	if r.consoleLogSend == nil || r.consoleLogDirectory == "" || r.inferenceNodeID == "" {
		return
	}
	r.mu.Lock()
	alreadyRunning := tracked.consoleLog != nil
	// A new deploy is a new run: the previous id leaves the status with the
	// stream it named, and this one mints its own.
	tracked.finishedConsoleLogStreamID = ""
	r.mu.Unlock()
	if alreadyRunning {
		// Defensive only: every transition end finishes its stream, so a live
		// one here means a path that skipped its end. It ends interrupted,
		// and the new run's stream takes its place.
		r.finishReplicaConsoleLog(
			tracked, platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED)
	}
	streamID := uuid.NewString()
	logPath := filepath.Join(r.consoleLogDirectory, replicaID+"-"+streamID+".log")
	// One durable file per deployment run, BOUNDED: a node redeploying a
	// replica on every fingerprint change once accumulated one file per
	// run with no count, age, or size limit anywhere in the module — an
	// operator with a flapping deployment filled the data directory with
	// stale run logs. The sweep keeps the newest runs' files and removes
	// the rest, oldest first, at the moment a new one is created.
	r.sweepConsoleLogFiles(replicaID, logPath)
	producer, err := consolelog.NewProducer(consolelog.Options{
		InferenceNodeID:    r.inferenceNodeID,
		ConsoleLogSource:   platformv1.ConsoleLogSource_CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_DEPLOYMENT,
		OperationReference: replicaID,
		Send:               r.consoleLogSend,
		LogPath:            logPath,
		ConsoleLogStreamID: streamID,
		Logger:             r.logger,
	})
	if err != nil {
		r.logger.Error("could not start the deployment's console log stream; the deployment proceeds without it",
			"replica_id", replicaID, "error", err.Error())
		return
	}
	r.mu.Lock()
	tracked.consoleLog = &replicaConsoleLog{producer: producer}
	r.mu.Unlock()
}

// startDeploymentConsoleLogFollower starts the follower that polls every
// container's logs into the producer. Called once the runtime exists; the
// follower ends when finishReplicaConsoleLog cancels it, and a follower
// that outlives the producer's finish is harmless: the producer logs the
// late line and drops it, by its own contract.
func (r *ReplicaReconciler) startDeploymentConsoleLogFollower(
	tracked *trackedReplica,
	runtime *ContainerRuntime,
	startedAtUnixNanoseconds int64,
) {
	r.mu.Lock()
	consoleLog := tracked.consoleLog
	r.mu.Unlock()
	if consoleLog == nil || len(runtime.Containers) == 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.mu.Lock()
	if tracked.consoleLog != nil {
		tracked.consoleLog.cancel = cancel
		tracked.consoleLog.done = done
	} else {
		// The stream was finished between its start and this follower: no
		// one will ever cancel this context, so it is cancelled here.
		cancel()
	}
	r.mu.Unlock()
	executor := r.workloadExecutorOf(tracked)
	interval := secondsDuration(r.transitionPollInterval())
	go func() {
		defer close(done)
		defer cancel()
		// Where each container's next log read starts, the marker loop's own
		// convention: the first read covers everything since the containers
		// were created; every later one starts at the moment its own previous
		// read began, so a line written during a read is still seen.
		logSinceByContainer := map[string]int64{}
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			for index := range runtime.Containers {
				record := runtime.Containers[index]
				sinceUnixNanoseconds := startedAtUnixNanoseconds
				if remembered, ok := logSinceByContainer[record.ContainerName]; ok {
					sinceUnixNanoseconds = remembered
				}
				readStartedAtUnixNanoseconds := time.Now().UnixNano()
				lines, err := executor.ReadContainerLogs(ctx, record.ContainerID, sinceUnixNanoseconds)
				if err != nil {
					// The observation survives what the marker loop would
					// fail on: one refused read costs this poll's lines, and
					// the reason is logged in full for whoever is watching
					// the node's own log.
					r.logger.Error("could not read a container's log for the deployment's console log stream",
						"replica_id", tracked.spec.InferenceServiceReplicaID,
						"container_name", record.ContainerName,
						"error", err.Error())
					continue
				}
				logSinceByContainer[record.ContainerName] = readStartedAtUnixNanoseconds
				// The stream each line arrived on is deliberately not shown:
				// the console view is the merged output an operator would
				// see attached to the container, and the stream origin is
				// marker-matching evidence, not console prose. The container
				// is shown: it is the chunk's output_source.
				for _, line := range lines {
					consoleLog.producer.WriteFrom(record.ContainerName, line.Text)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	}()
}

// finishReplicaConsoleLog ends the deployment's console log stream with the
// transition's outcome. Nil-safe — a replica that never started one (a
// direct-process replica, a bare test, a failure before the containers
// started, a demotion after a deployment that already finished) finishes
// nothing. The follower is cancelled and awaited first, so its last lines
// reach the stream before the terminal chunk does; a follower that will not
// exit within the await is left to the producer's own late-line contract.
func (r *ReplicaReconciler) finishReplicaConsoleLog(
	tracked *trackedReplica,
	outcome platformv1.ConsoleLogStreamOutcome,
) {
	r.mu.Lock()
	consoleLog := tracked.consoleLog
	tracked.consoleLog = nil
	if consoleLog != nil {
		// The finished stream's id stays on the status: the deploy it named
		// is over, and an operator reading its output is mid-diagnosis.
		tracked.finishedConsoleLogStreamID = consoleLog.producer.ID()
	}
	r.mu.Unlock()
	if consoleLog == nil {
		return
	}
	if consoleLog.cancel != nil {
		consoleLog.cancel()
	}
	if consoleLog.done != nil {
		select {
		case <-consoleLog.done:
		case <-time.After(secondsDuration(r.transitionPollInterval()) + time.Second):
			r.logger.Warn(
				"the deployment console log follower did not exit in time; its late lines are logged and dropped by the producer",
				"replica_id", tracked.spec.InferenceServiceReplicaID)
		}
	}
	consoleLog.producer.Finish(outcome)
}

// consoleLogRetentionCount is how many deployment-run log files one
// replica keeps: the newest runs' evidence, a bounded set.
const consoleLogRetentionCount = 20

// consoleLogRetentionAge is how long any run log stays, whichever replica
// wrote it: a removed replica starts no new run, so the count above never
// reaches its files. Each finished file is uploaded to the control plane as
// its console log archive, so the copy here is only the node's own. 90 days:
// generous, so a replica running for months still has the log of its start.
const consoleLogRetentionAge = 90 * 24 * time.Hour

// sweepConsoleLogFiles bounds the durable run logs: every file older than
// consoleLogRetentionAge goes, and of this replica's files the newest
// consoleLogRetentionCount stay, the rest removed oldest first. The sweep
// runs when a new run's file is created, so the bound holds without a timer
// and without scanning on any other path: without new runs nothing grows.
// A removal failure is logged in full and left for the next sweep — a stale
// file costs disk, never a deployment.
func (r *ReplicaReconciler) sweepConsoleLogFiles(replicaID, keeping string) {
	entries, err := os.ReadDir(r.consoleLogDirectory)
	if err != nil {
		r.logger.Error("could not list the deployment console log directory for the retention sweep",
			"directory", r.consoleLogDirectory, "error", err.Error())
		return
	}
	prefix := replicaID + "-"
	expired := time.Now().Add(-consoleLogRetentionAge)
	var runLogs []os.DirEntry
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".log") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(expired) {
			r.removeConsoleLogFile(filepath.Join(r.consoleLogDirectory, entry.Name()), keeping)
			continue
		}
		if strings.HasPrefix(entry.Name(), prefix) {
			runLogs = append(runLogs, entry)
		}
	}
	if len(runLogs) < consoleLogRetentionCount {
		return
	}
	// Oldest first: the modification time orders the runs.
	slices.SortFunc(runLogs, func(left, right os.DirEntry) int {
		leftInfo, leftErr := left.Info()
		rightInfo, rightErr := right.Info()
		if leftErr != nil || rightErr != nil {
			return cmp.Compare(left.Name(), right.Name())
		}
		return leftInfo.ModTime().Compare(rightInfo.ModTime())
	})
	for _, stale := range runLogs[:len(runLogs)-consoleLogRetentionCount+1] {
		r.removeConsoleLogFile(filepath.Join(r.consoleLogDirectory, stale.Name()), keeping)
	}
}

// removeConsoleLogFile removes one run log for the retention sweep, never
// the file the sweep makes room for.
func (r *ReplicaReconciler) removeConsoleLogFile(stalePath, keeping string) {
	if stalePath == keeping {
		return
	}
	if err := os.Remove(stalePath); err != nil {
		r.logger.Error("could not remove a stale deployment console log file in the retention sweep",
			"path", stalePath, "error", err.Error())
	}
}
