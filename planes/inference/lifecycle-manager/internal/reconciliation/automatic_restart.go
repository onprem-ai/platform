// The automatic restart of a replica that stopped serving after it was
// READY: its container (or engine process) died, or its health check kept
// failing. The node restarts it on its own, also while it has no connection
// to the control plane, with the rule the control plane's own keeper uses for
// its services: at most three starts in 15 minutes, then one start after 15
// minutes, then one start every hour, until the replica stays running.
//
// The restart is not a second reconciler. WatchReplicas observes the replicas
// every replicaWatchInterval (the same observation the node's connection to
// the control plane reports, which demotes a READY replica that stopped
// serving), and a replica whose next start is due is started by applying the
// desired state in force again, under the same lock as every desired state:
// the diff treats it like a Retry, so the replica is started again only while
// it is still in the desired state with the same spec on the same GPUs, and
// its start stops the dead materialization and waits for its GPUs' memory to
// drain exactly as a Retry's does.
//
// One streak of failures writes one error report per cause: its first failure
// writes one, a later failure with the same code and message (its changing
// figures aside, streakCause) names that report again and counts one more
// occurrence on it, and a later failure with a different code or message writes a report
// of its own, so the report a customer copies always holds the cause the
// replica shows. Every automatic start of the streak carries the newest
// report's id on the replica's history. The streak ends when the replica stays READY
// for automaticRestartWindow after its last automatic start, when the replica
// leaves the desired state, or when the control plane starts it again (a
// Retry or a changed spec), which starts the count over.

package reconciliation

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// automaticRestartLimit and automaticRestartWindow: a replica started
	// this many times within the window waits before its next start.
	automaticRestartLimit  = 3
	automaticRestartWindow = 15 * time.Minute
	// replicaWatchInterval is how often the node checks its replicas on its
	// own, whether or not it is connected to the control plane.
	replicaWatchInterval = 30 * time.Second
)

// automaticRestartWaits are the waits between starts once a streak reached
// its limit: 15 minutes, then every hour.
var automaticRestartWaits = []time.Duration{15 * time.Minute, time.Hour}

// restartStreak is one replica's streak of failures after it was READY.
type restartStreak struct {
	// starts are the automatic starts within automaticRestartWindow.
	starts []time.Time
	// lastStart is the newest automatic start; zero before the first.
	lastStart time.Time
	// notBefore is the earliest moment of the next automatic start; zero
	// while the streak has not reached its limit.
	notBefore time.Time
	// waitStep is how many waits the streak has taken.
	waitStep int
	// errorReportID is the report of the streak's newest failure.
	errorReportID string
	// errorReportIDByCause is the report each cause of the streak wrote,
	// keyed by streakCause: a repeat names its cause's report, a new cause
	// writes one.
	errorReportIDByCause map[string]string
}

// streakCause is the key of one cause within a streak: the failure's code and
// its message as the replica shows it (redacted, before the restart note),
// with the figures that change on every failure left out (streakCauseFigures),
// so a crash loop whose message quotes free memory, a process id, a time or
// a container id is one cause, not a new report on every automatic start.
// The writer coalesces repeats only inside 60 seconds, and a streak's
// failures are minutes or hours apart, so the streak keeps the key itself.
func streakCause(code, message string) string {
	normalized := streakCauseFigures.ReplaceAllString(redactSensitiveText(strings.TrimRight(message, ". ")), "#")
	return code + "\x00" + normalized
}

// streakCauseFigures are the parts of a failure's message that differ
// between two failures of one cause: UUIDs, hexadecimal ids (a container id,
// an address), and every run of digits (memory figures, process ids, times,
// counts). Alternatives are tried in order, so a UUID or a hexadecimal id is
// replaced whole before its digits are.
var streakCauseFigures = regexp.MustCompile(
	`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|` +
		`0x[0-9a-fA-F]+|\b[0-9a-fA-F]{12,}\b|[0-9]+`)

// rememberReport records the report a cause of the streak wrote and makes it
// the streak's newest. The caller holds the reconciler mutex.
func (streak *restartStreak) rememberReport(cause, errorReportID string) {
	if errorReportID == "" {
		return
	}
	if streak.errorReportIDByCause == nil {
		streak.errorReportIDByCause = map[string]string{}
	}
	streak.errorReportIDByCause[cause] = errorReportID
	streak.errorReportID = errorReportID
}

// automaticRestartStart is what one automatic start records on the replica's
// history: the FAILED to PENDING phase change with this message and the
// streak's error report.
type automaticRestartStart struct {
	message       string
	errorReportID string
}

// WatchReplicas checks the replicas every replicaWatchInterval until ctx
// ends: it notices a replica that stopped serving after it was READY and
// starts it again when its next start is due. It runs whether or not the
// node is connected to the control plane.
func (r *ReplicaReconciler) WatchReplicas(ctx context.Context) {
	ticker := time.NewTicker(replicaWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.checkReplicas(ctx)
		}
	}
}

// checkReplicas is one round of WatchReplicas.
func (r *ReplicaReconciler) checkReplicas(ctx context.Context) {
	// The observation demotes a READY replica that stopped serving; the
	// join awaits the FAILED phase and its error report landing.
	_ = r.ObserveDetailed()
	if err := r.WaitForDemotions(ctx); err != nil {
		return // the node is stopping
	}
	if !r.endStreaksAndFindDueRestart(r.clock().Now()) {
		return
	}
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	r.mu.Lock()
	desiredState := r.desiredState
	r.mu.Unlock()
	if desiredState == nil {
		return
	}
	if err := r.apply(ctx, desiredState, true); err != nil {
		r.logError("could not start a stopped replica again",
			"desired_state_revision", desiredState.GetDesiredStateRevision(), "error", err.Error())
	}
}

// endStreaksAndFindDueRestart ends the streaks of replicas that stayed
// running or left the node, and reports whether any replica's automatic
// start is due now.
func (r *ReplicaReconciler) endStreaksAndFindDueRestart(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	due := false
	for replicaID, streak := range r.restartStreaks {
		tracked, ok := r.trackedReplicas[replicaID]
		switch {
		case !ok:
			delete(r.restartStreaks, replicaID)
		case tracked.phase == PhaseReady && transitionFinished(tracked) &&
			now.Sub(streak.lastStart) >= automaticRestartWindow:
			delete(r.restartStreaks, replicaID)
		case r.automaticRestartDueLocked(tracked, now):
			due = true
		}
	}
	return due
}

// automaticRestartDueLocked reports whether the replica's next automatic
// start is due: it is FAILED in a streak, with a failure a new start can
// change, and its wait has passed. The caller holds the reconciler mutex.
func (r *ReplicaReconciler) automaticRestartDueLocked(tracked *trackedReplica, now time.Time) bool {
	streak := r.restartStreaks[tracked.spec.InferenceServiceReplicaID]
	return streak != nil && tracked.phase == phaseFailed && transitionFinished(tracked) &&
		tracked.err != nil && tracked.err.Retryable && !now.Before(streak.notBefore)
}

// takeAutomaticRestartLocked records one automatic start of the replica when
// it is due, and sets the wait before the next one once the streak reached
// its limit. nil when no start is due. The caller holds the reconciler mutex.
func (r *ReplicaReconciler) takeAutomaticRestartLocked(tracked *trackedReplica, now time.Time) *automaticRestartStart {
	if !r.automaticRestartDueLocked(tracked, now) {
		return nil
	}
	streak := r.restartStreaks[tracked.spec.InferenceServiceReplicaID]
	streak.starts = slices.DeleteFunc(streak.starts, func(start time.Time) bool {
		return now.Sub(start) >= automaticRestartWindow
	})
	streak.starts = append(streak.starts, now)
	streak.lastStart = now
	if streak.waitStep > 0 || len(streak.starts) >= automaticRestartLimit {
		streak.notBefore = now.Add(automaticRestartWaits[min(streak.waitStep, len(automaticRestartWaits)-1)])
		streak.waitStep++
	}
	return &automaticRestartStart{
		message: fmt.Sprintf("Starting again on its own, because it stopped serving after it was running "+
			"(start %d in the last 15 minutes)", len(streak.starts)),
		errorReportID: streak.errorReportID,
	}
}

// failAfterReady fails a replica that stopped serving after it was READY and
// opens or extends its streak: the first failure of each cause writes an
// error report, a repeat names it, and each message begins with when the
// node starts it again.
func (r *ReplicaReconciler) failAfterReady(demotion *replicaDemotion) {
	tracked := demotion.tracked
	r.mu.Lock()
	replicaID := tracked.spec.InferenceServiceReplicaID
	current := r.trackedReplicas[replicaID] == tracked
	if current && r.restartStreaks[replicaID] == nil {
		r.restartStreaks[replicaID] = &restartStreak{}
	}
	r.mu.Unlock()
	if !current {
		// A newer desired state replaced the replica while this demotion
		// waited: the replica it describes is gone, and its successor has a
		// story of its own.
		return
	}
	r.failInStreak(tracked, demotion.code, demotion.message, demotion.failureContext)
}

// failInStreak fails a replica that is in a streak of automatic starts: the
// first failure of each cause in the streak writes an error report, a repeat
// of a cause (after READY, or while an automatic start was still starting)
// names that cause's report, and the message begins with when the node starts
// it again, so a cropped cause never hides the next step. A new cause's
// report names the streak's previous report under
// previousErrorReportIDContextKey, so support can follow the streak back to
// its first failure. It reports whether the replica was in a streak; one that
// is not is failed by the caller as before.
//
// A new report per cause, not an update of the first report: the node's
// error report writer counts a repeat (occurrence count, last occurrence) but
// never changes a written report's context, and a package already sent to
// the control plane is a document that stays as it was written.
func (r *ReplicaReconciler) failInStreak(tracked *trackedReplica, code, message string, failureContext map[string]string) bool {
	r.mu.Lock()
	streak := r.restartStreaks[tracked.spec.InferenceServiceReplicaID]
	r.mu.Unlock()
	if streak == nil {
		return false
	}
	// The failure is classified before the streak groups it by its cause and
	// before the restart note decorates it: the engine's log refines a
	// container exit (the out-of-memory code and its cause), and an OOMKilled
	// Cause line gets the machine's memory, which needs the bare line.
	machine := readMachineMemoryNow()
	code, message, failureContext = r.classifyFailure(tracked, code, message, failureContext, machine)
	now := r.clock().Now()
	cause := streakCause(code, message)
	r.mu.Lock()
	reportID := streak.errorReportIDByCause[cause]
	previousReportID := streak.errorReportID
	note := ""
	if !nonRetryableCodes[code] {
		note = automaticRestartNote(streak, now)
	}
	r.mu.Unlock()
	full := strings.TrimRight(message, ". ") + "."
	if note != "" {
		full = strings.TrimSpace(note) + " Why it stopped: " + full
	}
	if reportID != "" {
		r.failClassifiedReplica(tracked, code, full, failureContext, machine, reportID)
		r.mu.Lock()
		streak.errorReportID = reportID
		r.mu.Unlock()
		return true
	}
	if previousReportID != "" {
		failureContext = maps.Clone(failureContext)
		if failureContext == nil {
			failureContext = map[string]string{}
		}
		failureContext[previousErrorReportIDContextKey] = previousReportID
	}
	r.failClassifiedReplica(tracked, code, full, failureContext, machine, "")
	r.mu.Lock()
	if tracked.err != nil {
		streak.rememberReport(cause, tracked.err.Context[errorReportIDContextKey])
	}
	r.mu.Unlock()
	return true
}

// previousErrorReportIDContextKey is the context key under which a streak's
// report for a new cause names the report of the streak's previous failure.
const previousErrorReportIDContextKey = "previous_error_report_id"

// automaticRestartNote is the sentence a failure in a streak ends with: when
// the node starts the replica again.
func automaticRestartNote(streak *restartStreak, now time.Time) string {
	if !streak.notBefore.After(now) {
		return " The inference node starts it again by itself within a minute."
	}
	if streak.waitStep > 1 {
		return fmt.Sprintf(" It still did not stay running after the automatic start at %s. "+
			"The next automatic start is at %s, then one start every hour until it stays running. "+
			"Retry starts it at once.", operatorClock(streak.lastStart), operatorClock(streak.notBefore))
	}
	return fmt.Sprintf(" It was started %d times in 15 minutes and did not stay running each time. "+
		"The next automatic start is at %s, then one start every hour until it stays running. "+
		"Retry starts it at once.", len(streak.starts), operatorClock(streak.notBefore))
}

// operatorClock is a moment as an operator reads it on any machine: UTC,
// with its zone named.
func operatorClock(at time.Time) string {
	return at.UTC().Format("2006-01-02 15:04:05 MST")
}
