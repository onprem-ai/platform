// The replica transition engine: one goroutine per replica driving the one
// phase machine from PENDING to READY (or FAILED) for both execution paths.
// A container replica's workload is the Docker executor's; a direct-process
// replica's workload is its engine process — the two differ only in which
// workload executor the seam hands them, never in the machine. Every
// transition is evidence-driven — artifact readiness, image presence,
// workload state, a GPU memory sample, a log marker match, a health probe
// result — and a phase-time limit only fails a phase, never advances it.

package reconciliation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"golang.org/x/sync/semaphore"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// reconcilerErrorCode is the code for a failure the reconciler itself could
// not classify.
const reconcilerErrorCode = "inference-service-replica-reconciler-error"

// predecessorRemovalAllowanceSeconds is what a predecessor's removal — one
// forced container DELETE per container and one network DELETE — is given
// inside the STOPPING_PREDECESSOR limit, after the stop.
const predecessorRemovalAllowanceSeconds = 5.0

// nonRetryableCodes are the failures no amount of retrying on this node can
// change: the control plane has to send a different spec. Everything else —
// a Docker call, a pull, a drain, a health check, an engine launch — is
// worth another attempt.
var nonRetryableCodes = map[string]bool{
	specInvalidCode:               true,
	directProcessNotSupportedCode: true,
	gpuModeNotSupportedCode:       true,
	secretSourceNotSupportedCode:  true,
	gpuDrainPolicyMissingCode:     true,
	modelWeightNotDesiredCode:     true,
	modelImageNotDesiredCode:      true,
	// An engine this node has no adapter for cannot be launched by retrying
	// either; the domain refuses the spec up front, so reaching the
	// transition without a provider is a registry change, not a slow start.
	engineNotSupportedCode: true,
	// A deleted env file version has no bytes left to send; only a new
	// version and a restart change that.
	envFileVersionDeletedCode: true,
}

// trackedReplica is one replica this node tracks, and the transition
// currently working on it. Both execution
// paths run through it: a container replica's workload is the Docker
// executor's runtime, a direct-process replica's workload is its engine
// process.
type trackedReplica struct {
	spec *ReplicaSpec
	// demotionQueued says this replica's terminal demotion is already
	// queued for application outside the observer's lock; an overlapping
	// observation must not queue it twice — duplicate FAILED rows and
	// events for one fact.
	demotionQueued        bool
	desiredStateRevision  uint64
	pinnedImageReferences map[string]string
	// One id per transition attempt; every record about the attempt carries it.
	transitionID  string
	phase         string
	statusMessage string
	err           *replicaError
	// The started materialization (both paths): the network, the containers,
	// and the published ports for a container replica; the one port
	// allocation carrying the engine's assigned port for a direct-process
	// replica.
	runtime *ContainerRuntime
	// The direct-process workload: the engine-process adapter over this
	// replica's engine executor, and the loopback port the transition
	// allocated for the engine. nil for container replicas; for
	// direct-process replicas it is set when the transition builds the
	// workload at CONTAINER_STARTING, inherited by a self-replacement, or
	// recovered from the persisted row at restart adoption.
	directProcess *directProcessExecutorAdapter
	port          uint32
	// The compute devices the replica's GPUs resolved to.
	gpuDevices []computeDeviceForGPU
	// Per-container health as the transition last saw it
	// (CONTAINER_HEALTH_* names).
	containerHealth map[string]string
	// Published host ports per container name, as Docker reported them; nil
	// means not read yet — the next observation reads it back. The flat
	// runtime's allocations are what the status carries; the probe needs to
	// know which container each port belongs to.
	portAllocationsByContainer map[string][]PortAllocationBoundary
	// Container name → consecutive observations that said the container is
	// not serving, counted only after READY and reset by a healthy one.
	consecutiveProbeFailures map[string]int
	// Container name → how long the last health check of the running
	// replica took, published so a check that is slow but still passing
	// (an engine stuck behind a busy scheduler) is visible before it fails.
	lastProbeDuration map[string]time.Duration
	// Container name → the container's own process as the last observation's
	// inspect named it; 0 when it runs none. The per-container resource
	// series read the kernel's counters through it, without asking Docker again.
	containerProcessIDs map[string]int
	// The process ids the GPU attribution joined on at the last status
	// observation: a container replica's containers' full host process
	// trees, a direct-process replica's engine tree. The telemetry sample
	// joins on them between observations, without asking Docker again.
	// Nil before the first observation, and after one whose inspect failed.
	gpuAttributionProcessIDs map[int]bool
	// The replicas this revision takes off this node whose GPUs (or
	// exclusive resource group) this one needs. Only a replica leaving the
	// revision is ever a predecessor; a replica that stays holds its GPUs.
	predecessorIDs map[string]bool
	// The deployment's console log stream, from the containers' start until
	// the transition ends. Nil before CONTAINER_STARTING builds one, after
	// the transition's outcome finishes it, and always for a direct-process
	// replica (its engine's output is captured by the engines package and
	// reachable through a console log follow; it has no deployment stream).
	consoleLog *replicaConsoleLog
	// The most recent deploy's finished console log stream id, kept after its
	// transition ended so the status still names the stream an operator is
	// mid-diagnosis over — a failed deploy's output stays reachable for the
	// control plane's replay window, and for its console log archive.
	// Replaced by the next deploy's own id; lost with this process (a restart
	// ends the story, and the next deploy mints its own).
	finishedConsoleLogStreamID string
	// The running transition, when one is running.
	transitionCancel context.CancelFunc
	transitionDone   chan struct{}
	// previousRuntimeServing: this replica replaces itself (same id, new
	// spec), the record it replaces was READY, and the runtime it inherited
	// still serves. The replica keeps its gateway route while it prepares;
	// setPhase clears the flag on the first phase that is not preparation
	// (keepsPreviousRuntimeServing), so the route is withdrawn from
	// STOPPING_PREDECESSOR on, before the old runtime is stopped.
	previousRuntimeServing bool
	// automaticRestart is set when this transition is an automatic start of
	// a replica that stopped serving after it was READY
	// (automatic_restart.go): its first phase change, FAILED to PENDING,
	// says so and names the streak's error report.
	automaticRestart *automaticRestartStart
	// modelWeightsResolvedAt is when the running workload resolved its
	// model weight directories: taken while the directories were held, so
	// every directory replacement either precedes it (the workload uses the
	// new directory) or follows it (it uses the replaced one). Nil for a
	// runtime this process adopted and did not start.
	modelWeightsResolvedAt *time.Time
}

// keepsPreviousRuntimeServing is the set of phases a self-replacement passes
// through while its inherited runtime still runs untouched: the preparation
// and the wait for the GPUs. Every later phase stops or replaces that
// runtime.
var keepsPreviousRuntimeServing = map[string]bool{
	phasePending:             true,
	phaseDependenciesLoading: true,
	phaseDependenciesBlocked: true,
	phaseImagePulling:        true,
	phaseWaitingForGPUs:      true,
}

// newTrackedReplica creates the successor entry for one spec.
func newTrackedReplica(spec *ReplicaSpec, revision uint64, pinnedImageReferences map[string]string) *trackedReplica {
	return &trackedReplica{
		spec:                     spec,
		desiredStateRevision:     revision,
		pinnedImageReferences:    pinnedImageReferences,
		transitionID:             uuid.NewString(),
		phase:                    phasePending,
		containerHealth:          map[string]string{},
		consecutiveProbeFailures: map[string]int{},
		predecessorIDs:           map[string]bool{},
	}
}

// ---------------------------------------------------------------------------
// The seams the composition root wires.

// PhaseTransition is one replica phase transition as the dual-write seam
// receives it: the replica, the phase its row takes, and the phase-changed
// event the transition emits. The revision the event carries is the join
// key with the control plane's ledger — the audit row's trigger names the
// same revision.
type PhaseTransition struct {
	ReplicaID string
	Phase     string
	Event     ReplicaEvent
}

// phaseTransitionRecorder records one replica phase transition atomically:
// the phase row, the outbox event that delivers the transition, and the
// audit ledger row that records it commit in ONE transaction — a phase
// change without its event, or without its ledger row, rolls back together
// (the dual-write rule of docs/architecture/audit-log.md: one transition, one ledger
// row, one outbox event, same transaction; the outbox remains the event
// delivery mechanism). Implemented by the composition over the state store
// and the outbox; a failure is returned whole and fails the transition
// loudly. When no recorder is wired, the reconciler persists the phase and
// records the event separately, exactly as before.
type phaseTransitionRecorder func(ctx context.Context, transition PhaseTransition) error

// ---------------------------------------------------------------------------
// The keyed locks.

// transitionLockKeys returns every resource this transition must own alone,
// in a fixed global order: one key per GPU UUID (a successor wanting {A, B}
// and one wanting {A} must not run at the same time), one per exclusive
// resource group, and — when the replica owns neither — one per replica
// identity. Sorted, so two transitions that overlap partially can never
// deadlock on each other.
func transitionLockKeys(spec *ReplicaSpec) []string {
	keys := make([]string, 0, len(spec.GPU.GPUUUIDs)+1)
	for _, gpuUUID := range spec.GPU.GPUUUIDs {
		keys = append(keys, "gpu:"+gpuUUID)
	}
	if spec.ExclusiveResourceGroup != "" {
		keys = append(keys, "group:"+spec.ExclusiveResourceGroup)
	}
	if len(keys) == 0 {
		keys = append(keys, "replica:"+spec.InferenceServiceReplicaID)
	}
	sort.Strings(keys)
	return keys
}

// acquireTransitionLocks takes every key in order and returns the release.
// A key that is free is taken at once and onWait is never called. The first
// key another transition holds calls onWait once, with that key and the
// replica holding it ("" when the holder is not known), and the wait for it
// and every later key then follows ctx: a newer revision that cancels this
// transition ends the wait, with every key taken so far given back and
// ctx's error returned. Each key is a weight-one semaphore.Weighted rather
// than a sync.Mutex because Mutex.Lock cannot be abandoned when ctx ends.
// It blocks, so it must never be called while holding the reconciler mutex.
func (r *ReplicaReconciler) acquireTransitionLocks(
	ctx context.Context,
	replicaID string,
	keys []string,
	onWait func(key, holderReplicaID string) error,
) (func(), error) {
	locks := make([]*semaphore.Weighted, len(keys))
	r.mu.Lock()
	for index, key := range keys {
		if r.transitionLocks[key] == nil {
			r.transitionLocks[key] = semaphore.NewWeighted(1)
		}
		locks[index] = r.transitionLocks[key]
	}
	r.mu.Unlock()
	taken := 0
	release := func() {
		r.mu.Lock()
		for _, key := range keys[:taken] {
			if r.transitionLockHolders[key] == replicaID {
				delete(r.transitionLockHolders, key)
			}
		}
		r.mu.Unlock()
		for _, lock := range locks[:taken] {
			lock.Release(1)
		}
	}
	waited := false
	for index, lock := range locks {
		if !lock.TryAcquire(1) {
			if !waited {
				waited = true
				r.mu.Lock()
				holder := r.transitionLockHolders[keys[index]]
				r.mu.Unlock()
				if err := onWait(keys[index], holder); err != nil {
					release()
					return nil, err
				}
			}
			if err := lock.Acquire(ctx, 1); err != nil {
				release()
				return nil, err
			}
		}
		taken = index + 1
		r.mu.Lock()
		r.transitionLockHolders[keys[index]] = replicaID
		r.mu.Unlock()
	}
	return release, nil
}

// waitingForGPUsMessage is the status line of a replica waiting for one
// transition lock: which GPU or exclusive resource group, and which replica
// is starting on it when the node knows.
func waitingForGPUsMessage(key, holderReplicaID string) string {
	switch {
	case strings.HasPrefix(key, "gpu:"):
		gpuUUID := strings.TrimPrefix(key, "gpu:")
		if holderReplicaID != "" {
			return fmt.Sprintf("Waiting for GPU %s: inference service replica %s is starting on it", gpuUUID, holderReplicaID)
		}
		return fmt.Sprintf("Waiting for GPU %s: another replica is starting on it", gpuUUID)
	case strings.HasPrefix(key, "group:"):
		return fmt.Sprintf("Waiting for the exclusive resource group %s: another replica is starting in it",
			strings.TrimPrefix(key, "group:"))
	default:
		return "Waiting for the previous start of this replica to end"
	}
}

// transitionLockHold is the release of the transition locks one transition
// took, held by runTransition so the locks outlive the recording of the
// transition's outcome. A transition cancelled or failed before it reached
// the locks holds none, and its release does nothing.
type transitionLockHold struct {
	releaseLocks func()
}

func (h *transitionLockHold) hold(release func()) { h.releaseLocks = release }

func (h *transitionLockHold) release() {
	if h.releaseLocks != nil {
		h.releaseLocks()
		h.releaseLocks = nil
	}
}

// removalLock returns the per-identity lock so a successor's stop and a
// revision's drop tear one replica down once, not twice.
func (r *ReplicaReconciler) removalLock(replicaID string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.removalLocks[replicaID] == nil {
		r.removalLocks[replicaID] = &sync.Mutex{}
	}
	return r.removalLocks[replicaID]
}

// ---------------------------------------------------------------------------
// Phase, failure, and events.

// setPhase moves one replica to a phase: the tracked fields first, then —
// through the dual-write seam when it is wired — the phase row, the outbox
// event that delivers the transition, and the audit ledger row that records
// it, in ONE transaction. A row a concurrent removal already deleted is a
// race, not a defect — the in-memory phase is enough and the reason is
// logged. Without the seam (tests, CLI) the phase row and the event are
// written separately, exactly as before.
func (r *ReplicaReconciler) setPhase(
	ctx context.Context,
	tracked *trackedReplica,
	phase string,
	message string,
	errorReportID string,
) error {
	r.mu.Lock()
	replicaID := tracked.spec.InferenceServiceReplicaID
	previous := tracked.phase
	tracked.phase = phase
	if !keepsPreviousRuntimeServing[phase] {
		tracked.previousRuntimeServing = false
	}
	if message != "" {
		tracked.statusMessage = message
	} else if phase != previous {
		tracked.statusMessage = ""
	}
	if phase != phaseFailed {
		tracked.err = nil
	}
	err := tracked.err
	statusMessage := tracked.statusMessage
	// The event is snapshotted under the same mutex: a later revision's
	// diff may refresh the spec in place while this transition is still
	// recording (the rule recordPhaseChanged held).
	sink := r.recordEventSink
	phaseRecorder := r.phaseTransitionRecorder
	revision := r.revision
	serviceID := tracked.spec.InferenceServiceID
	fingerprint := tracked.spec.SpecFingerprint
	transitionID := tracked.transitionID
	r.mu.Unlock()

	from, to := previous, phase
	event := ReplicaEvent{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        serviceID,
		DesiredStateRevision:      revision,
		SpecFingerprint:           fingerprint,
		TransitionID:              transitionID,
		OccurredAt:                time.Now().UTC(),
		Kind:                      eventKindPhaseChanged,
		PhaseFrom:                 &from,
		PhaseTo:                   &to,
		Error:                     errorDetailOfReplicaError(err),
		ErrorReportID:             errorReportID,
		Message:                   statusMessage,
	}

	if phaseRecorder != nil {
		// The dual-write seam: one transaction carries the phase row, the
		// outbox event, and the ledger row — a phase change without its
		// event or its audit record rolls back together. The failure is
		// returned whole and fails the transition loudly.
		if err := phaseRecorder(ctx, PhaseTransition{ReplicaID: replicaID, Phase: phase, Event: event}); err != nil {
			return fmt.Errorf("could not record the replica's phase transition: %w", err)
		}
		return nil
	}

	if r.store != nil {
		if err := r.store.UpdateInferenceServiceReplicaPhase(ctx, replicaID, phase); err != nil {
			var gone *state.UnknownInferenceServiceReplicaError
			if errors.As(err, &gone) {
				r.logInfo("the replica is no longer tracked, so its phase was not persisted",
					"replica_id", replicaID, "phase", phase, "reason", err.Error())
			} else {
				return fmt.Errorf("could not persist the replica's phase: %w", err)
			}
		}
	}
	if err := sink(context.Background(), event); err != nil {
		r.logError("recording an inference service replica event failed",
			"replica_id", replicaID, "error", err.Error())
	}
	return nil
}

// failReplica fails one replica: the reason redacted and carried whole, one
// error report through the recorder seam, then the FAILED phase. The same
// revision never retries a FAILED replica; a newer one may.
func (r *ReplicaReconciler) failReplica(tracked *trackedReplica, code, message string, failureContext map[string]string) {
	machine := readMachineMemoryNow()
	code, message, failureContext = r.classifyFailure(tracked, code, message, failureContext, machine)
	r.failClassifiedReplica(tracked, code, message, failureContext, machine, "")
}

// classifyFailure decides a failure's final code and message before any
// evidence is read, so the evidence read afterwards is the one the final
// code names. It needs only the engine's log and the machine's memory:
//
//   - A container that exited is explained by its engine's log (read now
//     when the failure carries none): the out-of-memory code when the log
//     says so, and the Cause line from the engine's error line.
//   - A container the kernel killed for lack of memory: the Cause line says
//     which memory ran out, the container's limit or the machine's, from the
//     machine reading the evidence quotes. Every OOMKilled path (the
//     executor's start failure, the exit while starting, the exit after
//     READY) arrives with the bare Cause line.
//   - Such a container is not an engine crash: it has its own code, so the
//     report says "Not enough RAM", not a defect.
//   - An out-of-memory kill Docker's OOMKilled flag does not show is found
//     on every path an engine's end can take (its log, its exit, its health
//     check): the container's control group counted an out-of-memory kill,
//     or an engine process ended without an error of its own while the
//     machine's memory was exhausted (outOfMemoryKill).
//
// Classifying twice changes nothing.
func (r *ReplicaReconciler) classifyFailure(
	tracked *trackedReplica, code, message string, failureContext map[string]string, machine machineMemoryReading,
) (string, string, map[string]string) {
	code, message, failureContext = r.explainedByEngineLog(tracked, code, message, failureContext)
	if outOfMemoryKillCodes[code] && !hasOutOfMemoryCause(message) {
		failureContext = r.withEngineLogEvidence(tracked, failureContext)
		if cause, killed := r.outOfMemoryKill(tracked, failureContext, machine); killed {
			message = withReplacedCause(message, cause)
		}
	}
	r.mu.Lock()
	limitBytes, limitKnown := containerMemoryLimit(tracked.spec, failureContext["container_name"])
	r.mu.Unlock()
	message = withOOMKilledFacts(message, limitBytes, limitKnown, machine)
	if outOfMemoryKillCodes[code] && hasOutOfMemoryCause(message) {
		code = hostOutOfMemoryCode
	}
	return code, message, failureContext
}

// outOfMemoryKillCodes are the failures an engine killed for lack of host
// memory arrives as: its container exited or did not start, its log declared
// the failure (the engine core's death made the API server print a
// traceback), or it stopped answering its health check (a killed worker
// left the engine hung).
var outOfMemoryKillCodes = map[string]bool{
	containerExitedCode:                 true,
	containers.ContainerStartFailedCode: true,
	engineLogDeclaredFailureCode:        true,
	observationHealthCheckTimeoutCode:   true,
}

// outOfMemoryKill is the Cause line of an out-of-memory kill Docker's
// OOMKilled flag does not show, when the evidence holds one:
//
//   - the control group of one of the replica's containers counted an
//     out-of-memory kill (memory.events oom_kill): the kernel killed a
//     process inside a container that may still run;
//   - the engine's log shows a process of the engine ended without an error
//     of its own, and the machine's memory is exhausted (machineMemoryExhausted):
//     a userspace killer such as earlyoom stopped it, which leaves no trace in
//     Docker's state or the control group.
//
// Nothing is guessed from memory alone: a replica that failed for another
// reason while the machine was short of memory keeps its own cause.
func (r *ReplicaReconciler) outOfMemoryKill(
	tracked *trackedReplica, failureContext map[string]string, machine machineMemoryReading,
) (string, bool) {
	r.mu.Lock()
	roots := maps.Clone(tracked.containerProcessIDs)
	r.mu.Unlock()
	for _, name := range slices.Sorted(maps.Keys(roots)) {
		if roots[name] <= 0 {
			continue
		}
		sample, err := hostMemoryReads.containerMemory(roots[name])
		if err == nil && sample.OOMKills != nil && *sample.OOMKills > 0 {
			return cgroupOOMKillCause, true
		}
	}
	if failureContext[knownerrors.EngineErrorLine] == "" &&
		engineProcessEndedLine.MatchString(failureContext[knownerrors.LogOutput]) {
		if _, exhausted := machineMemoryExhausted(machine); exhausted {
			return killedWhileMemoryExhaustedCause, true
		}
	}
	return "", false
}

// withReplacedCause puts cause on the message's Cause line: it replaces the
// line's text when the message has one, else it adds the line after the
// headline.
func withReplacedCause(message, cause string) string {
	index := strings.Index(message, "\nCause: ")
	if index < 0 {
		return withCauseLine(message, cause)
	}
	start := index + len("\nCause: ")
	end := strings.IndexByte(message[start:], '\n')
	if end < 0 {
		return message[:start] + cause
	}
	return message[:start] + cause + message[start+end:]
}

// failClassifiedReplica fails one replica whose failure classifyFailure
// already decided, with the machine reading it used. An empty
// existingReportID writes a report with the evidence the code names, read
// now, while the failure's GPUs, containers and neighbours are as they
// were: the report alone must hold the cause. A failure that names an
// earlier report (a repeat in a restart streak) reads no evidence, because
// no report is written for it, and counts one more occurrence on that report.
func (r *ReplicaReconciler) failClassifiedReplica(
	tracked *trackedReplica, code, message string, failureContext map[string]string,
	machine machineMemoryReading, existingReportID string,
) {
	// The deployment's console log stream ends with the failure it observed
	// — nil-safe for every failure that never had one (a spec refused
	// before the containers started, a demotion after a deployment that
	// already finished).
	r.finishReplicaConsoleLog(
		tracked, platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_FAILED)
	if existingReportID == "" {
		failureContext = withEvidence(failureContext, r.failureEvidenceWithMachine(tracked, code, failureContext, machine))
	}
	r.mu.Lock()
	replicaID := tracked.spec.InferenceServiceReplicaID
	recorder := r.recordErrorReport
	recordOccurrence := r.recordErrorReportOccurrence
	r.mu.Unlock()
	redacted := redactSensitiveText(message)
	errorContext := map[string]string{"inference_service_replica_id": replicaID}
	// Every context value is redacted like the message: a container's log
	// output rides the context, and a credential printed into a log must not
	// reach the status, the event, or the error report.
	for key, value := range failureContext {
		errorContext[key] = redactSensitiveText(value)
	}
	errorReportID := existingReportID
	switch {
	case errorReportID != "" && recordOccurrence != nil:
		// The repeat counts on the report it names: its occurrence count
		// and last occurrence move, so support sees how often it happened.
		recordOccurrence(errorReportID)
	case errorReportID == "" && recorder != nil:
		// The report's own context is a snapshot the recorder's writer
		// keeps for its background work, so the reconciler hands it a
		// clone and never touches the map it passed again: a map two
		// goroutines touch is a race, not a shortcut.
		errorReportID = recorder(code, redacted, !nonRetryableCodes[code], maps.Clone(errorContext))
	}
	// The report this failure wrote rides the failure's own error detail,
	// so the status an operator reads names the report minted for exactly
	// that failure — never the report of a different one.
	if errorReportID != "" {
		errorContext[errorReportIDContextKey] = errorReportID
	}
	r.mu.Lock()
	tracked.err = &replicaError{
		Code:      code,
		Message:   redacted,
		Retryable: !nonRetryableCodes[code],
		Context:   errorContext,
	}
	r.mu.Unlock()
	// A store failure here must not hide the replica's own failure: the
	// phase is set regardless, and the reason is logged in full.
	if err := r.setPhase(context.Background(), tracked, phaseFailed, "Failed: "+redacted, errorReportID); err != nil {
		r.logError("could not mark the replica failed",
			"replica_id", replicaID, "error", err.Error())
	}
	r.logError("the replica failed", "replica_id", replicaID, "code", code, "reason", redacted)
}

// recordCancelled emits the cancelled-by-newer-revision event. The event's
// per-replica fields are snapshotted under the reconciler mutex, exactly as
// recordPhaseChanged does.
func (r *ReplicaReconciler) recordCancelled(tracked *trackedReplica) {
	r.mu.Lock()
	sink := r.recordEventSink
	revision := r.revision
	replicaID := tracked.spec.InferenceServiceReplicaID
	serviceID := tracked.spec.InferenceServiceID
	fingerprint := tracked.spec.SpecFingerprint
	transitionID := tracked.transitionID
	r.mu.Unlock()
	event := ReplicaEvent{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        serviceID,
		DesiredStateRevision:      revision,
		SpecFingerprint:           fingerprint,
		TransitionID:              transitionID,
		OccurredAt:                time.Now().UTC(),
		Kind:                      eventKindCancelledByNewerRevision,
		Message:                   "Cancelled by a newer revision",
	}
	if err := sink(context.Background(), event); err != nil {
		r.logError("recording an inference service replica event failed",
			"replica_id", replicaID, "error", err.Error())
	}
}

// errorDetailOfReplicaError converts the reconciler's error to the event's
// error detail, carried whole.
func errorDetailOfReplicaError(err *replicaError) *ResourceErrorDetail {
	if err == nil {
		return nil
	}
	return &ResourceErrorDetail{
		Code:      err.Code,
		Message:   err.Message,
		Retryable: err.Retryable,
		Context:   err.Context,
	}
}

// ---------------------------------------------------------------------------
// The transition goroutine.

// startTransition creates the successor's transition context and launches
// the goroutine. The successor enters the tracked map before the goroutine
// starts, so every later scan — GPU holds, predecessor lookups, engine port
// allocation — already sees it. The transition outlives the reconcile call
// that started it.
func (r *ReplicaReconciler) startTransition(ctx context.Context, tracked *trackedReplica) {
	transitionCtx := context.WithoutCancel(ctx)
	transitionCtx, cancel := context.WithCancel(transitionCtx)
	tracked.transitionCancel = cancel
	tracked.transitionDone = make(chan struct{})
	r.trackedReplicas[tracked.spec.InferenceServiceReplicaID] = tracked
	go r.runTransition(transitionCtx, tracked)
}

// transitionInputs is the transition's locked snapshot of the tracked
// replica's revision-scoped fields. A later revision's diff may refresh the
// spec, the pinned references, and the revision in place (the unchanged
// rule) while this transition is still running, so the goroutine reads them
// once, under the reconciler mutex, and works from the snapshot.
type transitionInputs struct {
	spec     *ReplicaSpec
	pinned   map[string]string
	revision uint64
}

// transitionInputsOf takes the snapshot.
func (r *ReplicaReconciler) transitionInputsOf(tracked *trackedReplica) transitionInputs {
	r.mu.Lock()
	defer r.mu.Unlock()
	return transitionInputs{
		spec:     tracked.spec,
		pinned:   tracked.pinnedImageReferences,
		revision: tracked.desiredStateRevision,
	}
}

// runTransition drives one replica's phase machine to its end. Every
// failure it can see becomes a FAILED replica; a panic is recovered and
// fails the replica with the complete reason; the cancellation of a newer
// revision records the cancelled event. Nothing it does escapes as an
// unhandled error.
func (r *ReplicaReconciler) runTransition(ctx context.Context, tracked *trackedReplica) {
	// The done channel was created before this goroutine started; closing
	// the snapshot (not a later field read) keeps the teardown ordered
	// against a diff that nils the field after awaiting the close.
	done := tracked.transitionDone
	defer close(done)
	inputs := r.transitionInputsOf(tracked)
	spec := inputs.spec
	defer func() {
		if recovered := recover(); recovered != nil {
			r.failReplica(tracked, reconcilerErrorCode,
				fmt.Sprintf("Starting inference service replica %q crashed the node's own software (an unexpected panic: %v). "+
					"This is a defect in the node's software, not a configuration problem; an error report has been generated, "+
					"so contact support with the error report id if it repeats",
					spec.InferenceServiceReplicaID, recovered),
				nil)
		}
	}()

	// The transition locks are taken inside the transition, after the
	// dependency wait (transition.go's WAITING_FOR_GPUS step), and released
	// here, after the outcome is recorded: a successor waiting on the same
	// GPU starts only once this replica's FAILED or READY phase is written.
	locks := &transitionLockHold{}
	defer locks.release()

	containerSpecs := specContainers(spec)
	// The direct-process replica's own health check floors its MODEL_LOADING
	// limit; a container replica has none (nil).
	var engineHealthCheck *healthCheck
	if spec.DirectProcess != nil {
		engineHealthCheck = spec.DirectProcess.healthCheck
	}
	timer := newPhaseTimer(r.clock(), spec.InferenceServiceReplicaID, specEngine(spec), spec.GPUDrain, containerSpecs, engineHealthCheck)
	// An expired phase names what it was still waiting for: the status line
	// the transition last reported.
	timer.lastStatus = func() string {
		r.mu.Lock()
		defer r.mu.Unlock()
		return tracked.statusMessage
	}

	err := r.transition(ctx, tracked, inputs, timer, locks)
	if err == nil {
		// The deployment reached READY: its console log stream ends
		// succeeded, its terminal chunk carrying the outcome.
		r.finishReplicaConsoleLog(
			tracked, platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
		return
	}
	r.mu.Lock()
	transitionCancel := tracked.transitionCancel
	r.mu.Unlock()
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) && transitionCancel != nil {
		// A newer revision cancelled this transition: the deployment it was
		// observing could not finish — INTERRUPTED, not FAILED, and the log
		// file keeps every line written before the cancellation.
		r.finishReplicaConsoleLog(
			tracked, platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED)
		r.recordCancelled(tracked)
		return
	}
	r.failTransitionError(tracked, err)
}

// failTransitionError maps one transition failure to the replica's error.
func (r *ReplicaReconciler) failTransitionError(tracked *trackedReplica, err error) {
	var reconciliationErr *replicaReconciliationError
	if errors.As(err, &reconciliationErr) {
		r.failTransitionReplica(tracked, reconciliationErr.Code, reconciliationErr.Message, reconciliationErr.Context)
		return
	}
	var invalid *specInvalidError
	if errors.As(err, &invalid) {
		r.failReplica(tracked, invalid.Code, invalid.Message, nil)
		return
	}
	// The executor's own classification rides through: a Docker executor
	// failure carries a code the control plane keys operator guidance on
	// (image-pull-failed with its pinned reference, start-failed with the
	// last log output), and relabeling it as the reconciler's own
	// could-not-classify code once hid the specific reason behind the
	// generic one on every start and pull path — the executor's code is
	// preserved everywhere. A failure NOBODY classified keeps the
	// reconciler's code, which is exactly what that code means.
	var executorErr *containers.ExecutorError
	if errors.As(err, &executorErr) {
		code, message, failureContext := startFailureFromExecutor(executorErr, err.Error())
		r.failTransitionReplica(tracked, code, message, failureContext)
		return
	}
	r.failReplica(tracked, reconcilerErrorCode, err.Error(), nil)
}

// failTransitionReplica fails a replica whose start did not reach READY. An
// automatic start that fails stays in its streak: a repeat of a cause names
// that cause's report, a new cause writes its own report, and the message
// says when the node starts it again.
func (r *ReplicaReconciler) failTransitionReplica(tracked *trackedReplica, code, message string, failureContext map[string]string) {
	r.mu.Lock()
	automatic := tracked.automaticRestart != nil
	r.mu.Unlock()
	if automatic && r.failInStreak(tracked, code, message, failureContext) {
		return
	}
	r.failReplica(tracked, code, message, failureContext)
}

// transition is the phase sequence itself, for both execution paths. The
// two paths differ only mechanically: a direct-process
// replica never enters IMAGE_PULLING (it has no images), its engine-process
// launch occupies CONTAINER_STARTING (the contract's fixed name for "the
// workload is starting"), and its MODEL_LOADING ends when the engine's
// health probe passes — it has no log-phase markers, so MODEL_STARTING never
// happens on that path. Every other rule is one rule: the dependencies gate
// before anything is stopped, keeps-serving predecessors, the drain, phase
// limits, evidence-driven transitions, and the READY phase.
func (r *ReplicaReconciler) transition(ctx context.Context, tracked *trackedReplica, inputs transitionInputs, timer *phaseTimer, locks *transitionLockHold) error {
	spec := inputs.spec
	replicaID := spec.InferenceServiceReplicaID
	revision := inputs.revision
	containerSpecs := specContainers(spec)
	report := func(message string) {
		r.mu.Lock()
		tracked.statusMessage = message
		r.mu.Unlock()
	}

	// An automatic start records itself first: the replica's history shows
	// FAILED to PENDING with why and which start of its streak this is.
	r.mu.Lock()
	automaticRestart := tracked.automaticRestart
	r.mu.Unlock()
	if automaticRestart != nil {
		if err := r.setPhase(ctx, tracked, phasePending, automaticRestart.message, automaticRestart.errorReportID); err != nil {
			return err
		}
	}

	// DEPENDENCIES_LOADING: the artifact loops own the work; this phase
	// waits. Direct-process specs carry model_weight_directories too, so the
	// same gate serves both paths.
	if err := r.setPhase(ctx, tracked, phaseDependenciesLoading, "", ""); err != nil {
		return err
	}
	timer.Enter(phaseDependenciesLoading)
	if spec.DeploymentPlan != nil && spec.Containers == nil {
		resolved, pinned, err := r.awaitDeploymentPlan(ctx, spec, inputs.pinned, revision, report, timer.Check)
		if err != nil {
			return err
		}
		r.mu.Lock()
		tracked.spec = resolved
		tracked.pinnedImageReferences = pinned
		r.mu.Unlock()
		spec, inputs.spec, inputs.pinned = resolved, resolved, pinned
		containerSpecs = specContainers(spec)
		timer.containers = containerSpecs
		timer.setEngine(specEngine(spec))
	}
	if source := r.artifactReadinessSeam(); source != nil {
		// The wait's verdict rides the phase: BLOCKED while every unready
		// dependency is FAILED (nothing the node does on its own moves any
		// of them), back to DEPENDENCIES_LOADING the moment one starts
		// transferring again. The verdict changes only when the underlying
		// facts change, so the phase transition fires on the change, never
		// per poll.
		// The replica links the error report of the download or pull it
		// waits for, so its card leads to the report that holds the cause;
		// a report that appears while the phase stays is a change too.
		waitPhase := phaseDependenciesLoading
		waitReportID := ""
		reportDependencies := func(status dependencyStatus) error {
			phase := phaseDependenciesLoading
			if status.Blocked {
				phase = phaseDependenciesBlocked
			}
			if phase != waitPhase || status.ErrorReportID != waitReportID {
				phaseChanged := phase != waitPhase
				waitPhase, waitReportID = phase, status.ErrorReportID
				if err := r.setPhase(ctx, tracked, phase, status.StatusMessage, status.ErrorReportID); err != nil {
					return err
				}
				if phaseChanged {
					timer.Enter(phase)
				}
			} else {
				report(status.StatusMessage)
			}
			return nil
		}
		if err := waitForDependencies(ctx, spec, source, r.clock(), r.transitionPollInterval(), reportDependencies, timer.Check); err != nil {
			return err
		}
	} else {
		r.logWarn("no artifact-readiness source is wired; assuming the replica's dependencies are satisfied",
			"replica_id", replicaID)
	}

	// IMAGE_PULLING: container replicas only. Docker never pulls on its own:
	// POST /containers/create for an absent image answers 404. Inspect before
	// stopping anything, so a missing image never takes down the replica that
	// is still serving. A direct-process workload has no images (its
	// workload executor's MissingImages is empty), so it skips the phase
	// entirely and its launch step occupies CONTAINER_STARTING instead.
	if spec.Containers != nil {
		missing, missingErr := r.workloadExecutorOf(tracked).MissingImages(ctx, inputs.pinned)
		if missingErr != nil {
			// The daemon could not be asked which images it holds: a
			// failure with its own complete reason, never "every image
			// missing" and a pull loop that hides it.
			return missingErr
		}
		if len(missing) > 0 {
			if err := r.setPhase(ctx, tracked, phaseImagePulling, "", ""); err != nil {
				return err
			}
			timer.Enter(phaseImagePulling)
			for _, pinnedReference := range missing {
				if err := timer.Check(); err != nil {
					return err
				}
				if err := r.workloadExecutorOf(tracked).PullMissingImage(ctx, pinnedReference, report); err != nil {
					return err
				}
			}
		}
	}

	// WAITING_FOR_GPUS: the GPUs (and the exclusive resource group) are
	// taken only now, once everything the replica needs is on the node, so
	// replicas that share a GPU prepare in parallel and only their starts
	// are serialized. A replica that gets every key at once never reports
	// the phase. Everything after this point -- the GPU resolution, the
	// predecessor's stop, the drain, the start -- runs under the keys,
	// exactly as one transition at a time per GPU requires.
	release, err := r.acquireTransitionLocks(ctx, replicaID, transitionLockKeys(spec),
		func(key, holderReplicaID string) error {
			if err := r.setPhase(ctx, tracked, phaseWaitingForGPUs, waitingForGPUsMessage(key, holderReplicaID), ""); err != nil {
				return err
			}
			timer.Enter(phaseWaitingForGPUs)
			return nil
		})
	if err != nil {
		return err
	}
	locks.hold(release)

	// Resolve the requested GPUs against what holds them. The allocation
	// decision is recorded in the audit ledger as it is made — which
	// devices this replica's ask resolved to, attributed to the revision
	// that asked. A record that cannot be written fails the transition
	// loudly; the next revision retries.
	devices, err := r.resolvedGPUDevices(ctx, spec)
	if err != nil {
		return err
	}
	r.mu.Lock()
	tracked.gpuDevices = devices
	auditRecorder := r.auditRecorder
	r.mu.Unlock()
	if auditRecorder != nil {
		if err := auditRecorder.RecordGpuAllocated(ctx, revision, replicaID, spec.GPU.GPUUUIDs); err != nil {
			return err
		}
	}

	// STOPPING_PREDECESSOR: only after the dependencies are ready.
	predecessors, previouslyHeld := r.predecessorsOf(tracked)
	// The predecessors' processes are named before they are stopped: a
	// process that keeps GPU memory after its container stopped is named in
	// the drain timeout's evidence as the previous replica's.
	var processOwners map[int]string
	var processOwnerFailures []string
	if len(predecessors) > 0 && len(spec.GPU.GPUUUIDs) > 0 {
		processOwners, processOwnerFailures = r.gpuProcessOwners(ctx, predecessors, "the previous replica")
	}
	if len(predecessors) > 0 {
		if err := r.setPhase(ctx, tracked, phaseStoppingPredecessor, "", ""); err != nil {
			return err
		}
		timer.Enter(phaseStoppingPredecessor)
		bound := r.phaseBound(ctx, timer)
		stopTimeoutSeconds := r.predecessorStopTimeoutSeconds(timer)
		for _, predecessor := range predecessors {
			if err := timer.Check(); err != nil {
				return err
			}
			report("Stopping the previous replica " + predecessor.spec.InferenceServiceReplicaID)
			for _, gpuUUID := range predecessor.spec.GPU.GPUUUIDs {
				previouslyHeld[gpuUUID] = true
			}
			if predecessor == tracked {
				// A replacement of the same replica is its own predecessor:
				// stop and remove the materialization the previous
				// fingerprint left behind — the container runtime, or the
				// engine-process workload — keeping the row.
				if err := r.releaseRuntime(ctx, tracked, bound, stopTimeoutSeconds); err != nil {
					return err
				}
			} else {
				if err := r.removeReplica(ctx, predecessor, "replaced by a successor", ReplicaReleaseReplaced, bound, stopTimeoutSeconds); err != nil {
					return err
				}
			}
		}
	}

	// DRAINING_VRAM: only the GPUs a predecessor of this replica released
	// are waited on, until they are free of what the predecessor held — the
	// survivors' share spared by the per-PID rule. A GPU no predecessor held
	// is not waited on: memory another replica or process holds there is
	// its own, and the engine sizes itself to what it finds.
	if len(spec.GPU.GPUUUIDs) > 0 {
		if err := r.setPhase(ctx, tracked, phaseDrainingVRAM, "", ""); err != nil {
			return err
		}
		timer.Enter(phaseDrainingVRAM)
		if spec.GPUDrain == nil {
			return &replicaReconciliationError{
				Code: gpuDrainPolicyMissingCode,
				Message: fmt.Sprintf("Inference service replica %q asks for GPUs without a drain policy. "+
					"The node's spec validation refuses such a replica, so reaching this point is a "+
					"defect in the node, not a configuration problem; an error report was generated; "+
					"contact support with the error report id if it repeats",
					replicaID),
				Context: map[string]string{"inference_service_replica_id": replicaID},
			}
		}
		r.mu.Lock()
		coTenants := r.coTenantsLocked(tracked, previouslyHeld)
		r.mu.Unlock()
		owners, coTenantFailures := r.gpuProcessOwners(ctx, coTenants, "replica")
		for processID, owner := range processOwners {
			owners[processID] = owner
		}
		if err := drainGPUs(ctx, drainInputs{
			InferenceServiceReplicaID: replicaID,
			GPUUUIDs:                  spec.GPU.GPUUUIDs,
			Policy:                    *spec.GPUDrain,
			PreviouslyHeld:            previouslyHeld,
			SurvivorProcessIDs:        r.survivorProcessIDs(ctx, tracked, previouslyHeld),
			ProcessOwners:             owners,
			ProcessOwnerFailures:      append(slices.Clone(processOwnerFailures), coTenantFailures...),
			Sampler:                   r.gpuMemorySampler(),
			ProcessSampler:            r.gpuProcessSampler(),
			Clock:                     r.clock(),
			ReportStatus:              report,
			LogWarn:                   r.logWarn,
		}); err != nil {
			return err
		}
		// The drain decision completed — every requested GPU stayed at or
		// below the policy's threshold — and the decision is recorded like
		// the allocation it completes.
		r.mu.Lock()
		auditRecorder := r.auditRecorder
		r.mu.Unlock()
		if auditRecorder != nil {
			if err := auditRecorder.RecordGpuDrained(ctx, revision, replicaID,
				spec.GPU.GPUUUIDs, int64(spec.GPUDrain.MaximumUsedVRAMBytes)); err != nil { //nolint:gosec // a VRAM byte budget from desired state; no GPU approaches int64 bytes
				return err
			}
		}
	}

	// CONTAINER_STARTING: the workload start — the network and containers for
	// a container replica, the engine-process launch for a direct-process
	// replica. The timestamp is sampled before the workload exists, not after
	// it is running — Docker's since is a wall-clock moment, and an engine
	// that prints its first lines while start is still waiting would put them
	// before a timestamp taken afterwards.
	if err := r.setPhase(ctx, tracked, phaseContainerStarting, "", ""); err != nil {
		return err
	}
	timer.Enter(phaseContainerStarting)
	var engineWorkload *directProcessExecutorAdapter
	if spec.DirectProcess != nil {
		// Build the engine-process workload executor: the provider the
		// engine's contract name resolves to, a fresh engine executor from
		// the factory seam, and the port this transition allocated.
		engineWorkload, err = r.newDirectProcessWorkload(spec, tracked)
		if err != nil {
			return err
		}
		r.mu.Lock()
		tracked.directProcess = engineWorkload
		r.mu.Unlock()
	}
	startedAtUnixNanoseconds := r.clock().Now().UnixNano()
	// The deployment's console log stream starts with the containers: the
	// status carries the id from here on, and the follower (started once the
	// runtime exists) reads from the timestamp above — sampled before the
	// containers exist, so an engine that prints its first lines while start
	// is still waiting is still caught.
	if spec.DirectProcess == nil {
		r.startDeploymentConsoleLog(tracked)
	}
	// The model weight directories stay at their paths while the workload
	// starts: a container's bind mount and an engine process both resolve
	// the path here, and an update of the weights waits for the start
	// instead of replacing a directory under it. The time is taken under
	// the hold: a directory replaced after it is one this replica never
	// saw, which is what lets the update's cleanup remove the previous one.
	releaseModelWeightDirectories := r.holdModelWeightDirectories()
	modelWeightsResolvedAt := r.clock().Now()
	runtime, err := boundedCall(ctx, timer, func(ctx context.Context) (*ContainerRuntime, error) {
		return r.workloadExecutorOf(tracked).Start(ctx, spec, revision)
	})
	releaseModelWeightDirectories()
	if err != nil {
		return err
	}
	r.mu.Lock()
	tracked.runtime = runtime
	tracked.modelWeightsResolvedAt = &modelWeightsResolvedAt
	r.mu.Unlock()
	if err := r.persistRuntime(ctx, tracked, inputs, runtime); err != nil {
		return err
	}
	if spec.DirectProcess == nil {
		r.startDeploymentConsoleLogFollower(tracked, runtime, startedAtUnixNanoseconds)
	}

	// MODEL_LOADING: what ends the phase is evidence about the workload. A
	// container replica waits for its log-phase markers — an advance match
	// moves it to MODEL_STARTING, a failure match or a container exit fails
	// it at once — and then (only when some container declares an advance marker, in
	// MODEL_STARTING) its health probes, which fail it the same way when a
	// container exits; a direct-process replica has no markers, so the phase
	// ends when the engine's health probe passes on its assigned port and
	// MODEL_STARTING never happens on that path.
	if err := r.setPhase(ctx, tracked, phaseModelLoading, "", ""); err != nil {
		return err
	}
	timer.Enter(phaseModelLoading)
	if spec.DirectProcess != nil {
		if err := waitUntilEngineHealthy(ctx, engineWorkload.executor, spec.DirectProcess.healthCheck,
			engineWorkload.port, r.healthProbeSeam(), r.clock(), report, replicaID, timer.Check); err != nil {
			return err
		}
	} else {
		// Where each container's next log read starts: the first covers
		// everything since the containers were created; every later one starts
		// at the moment its own previous read began, so a line written during a
		// read is still seen.
		logSinceByContainer := map[string]int64{}
		readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
			var record *containerRecordBoundary
			for index := range runtime.Containers {
				if runtime.Containers[index].ContainerName == containerName {
					record = &runtime.Containers[index]
					break
				}
			}
			if record == nil {
				held := make([]string, 0, len(runtime.Containers))
				for _, container := range runtime.Containers {
					held = append(held, container.ContainerName)
				}
				return nil, &replicaReconciliationError{
					Code: reconcilerErrorCode,
					Message: fmt.Sprintf(
						"Inference service replica %q has no container named %q in its runtime, which holds %v",
						replicaID, containerName, held),
					Context: map[string]string{
						"inference_service_replica_id": replicaID,
						"container_name":               containerName,
					},
				}
			}
			sinceUnixNanoseconds := startedAtUnixNanoseconds
			if remembered, ok := logSinceByContainer[containerName]; ok {
				sinceUnixNanoseconds = remembered
			}
			readStartedAtUnixNanoseconds := r.clock().Now().UnixNano()
			lines, err := r.workloadExecutorOf(tracked).ReadContainerLogs(ctx, record.ContainerID, sinceUnixNanoseconds)
			if err != nil {
				return nil, err
			}
			logSinceByContainer[containerName] = readStartedAtUnixNanoseconds
			return lines, nil
		}
		// The exit quote's read: the container's whole output since the
		// transition started it, never resuming where readLogs stopped, so a
		// quote never comes back empty because an earlier poll already took
		// the engine's last lines.
		readLogsSinceStart := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
			for index := range runtime.Containers {
				if runtime.Containers[index].ContainerName == containerName {
					return r.workloadExecutorOf(tracked).ReadContainerLogs(
						ctx, runtime.Containers[index].ContainerID, startedAtUnixNanoseconds)
				}
			}
			return readLogs(ctx, containerName)
		}
		// The liveness evidence the marker wait and the health probes read
		// every poll: Docker's own state for every container of the runtime.
		inspectContainers := func(ctx context.Context) ([]ContainerStatusObservation, error) {
			return r.workloadExecutorOf(tracked).Inspect(ctx, runtime)
		}
		portAllocations, err := r.workloadExecutorOf(tracked).InspectPortAllocations(ctx, runtime)
		if err != nil {
			return err
		}
		r.mu.Lock()
		tracked.portAllocationsByContainer = portAllocations
		r.mu.Unlock()
		if err := waitForLogPhaseMarkers(ctx, replicaID, containerSpecs, readLogs, inspectContainers,
			r.clock(), r.transitionPollInterval(), report, timer.Check); err != nil {
			return withWholeLogEvidence(ctx, err, replicaID, readLogsSinceStart)
		}
		if len(containersWithAdvanceMarkers(containerSpecs)) > 0 {
			if err := r.setPhase(ctx, tracked, phaseModelStarting, "", ""); err != nil {
				return err
			}
			timer.Enter(phaseModelStarting)
		}
		health, err := waitUntilHealthy(ctx, containerSpecs, portAllocations, r.healthProbeSeam(),
			inspectContainers, readLogsSinceStart, r.clock(), report, replicaID, timer.Check)
		if err != nil {
			return err
		}
		r.mu.Lock()
		tracked.containerHealth = health
		tracked.statusMessage = ""
		r.mu.Unlock()
	}
	return r.setPhase(ctx, tracked, PhaseReady, "", "")
}

// workloadExecutorOf returns the workload executor that drives this replica:
// the Docker executor for a container replica, the replica's own
// engine-process adapter for a direct-process replica (its own, because one
// engines.Executor owns one process). The adapter is present from the
// moment the transition builds it at CONTAINER_STARTING, from the
// inheritance a self-replacement receives, or from restart adoption — each
// of which needs the handle to stop the engine it names.
func (r *ReplicaReconciler) workloadExecutorOf(tracked *trackedReplica) ContainerRuntimeExecutor {
	if tracked.directProcess != nil {
		return tracked.directProcess
	}
	return r.containerExecutorSeam()
}

// newDirectProcessWorkload builds the engine-process workload executor for
// one direct-process replica's CONTAINER_STARTING step: the provider the
// engine's contract name resolves to, a fresh engine executor from the
// factory seam, and the port this transition allocated. The provider lookup
// and the factory are node-local (no I/O), so building the workload never
// blocks.
func (r *ReplicaReconciler) newDirectProcessWorkload(spec *ReplicaSpec, tracked *trackedReplica) (*directProcessExecutorAdapter, error) {
	replicaID := spec.InferenceServiceReplicaID
	provider, err := engines.ProviderForEngine(spec.DirectProcess.Engine)
	if err != nil {
		return nil, &replicaReconciliationError{
			Code:    engineNotSupportedCode,
			Message: err.Error(),
			Context: map[string]string{
				"inference_service_replica_id": replicaID,
				"engine":                       spec.DirectProcess.Engine,
			},
		}
	}
	executor := r.executorFactory()(provider, r.logger)
	port := r.allocatePort(tracked)
	return newDirectProcessExecutorAdapter(executor, replicaID, spec.DirectProcess.Engine, port, r.modelWeightsRoot, r.logger), nil
}

// resolvedGPUDevices samples the hardware and resolves the spec's GPUs
// against this inference node's GPU inventory. The spec comes from the
// transition's locked snapshot.
func (r *ReplicaReconciler) resolvedGPUDevices(ctx context.Context, spec *ReplicaSpec) ([]computeDeviceForGPU, error) {
	sample := r.hardwareSampleSeam()
	if sample == nil {
		if len(spec.GPU.GPUUUIDs) == 0 {
			return nil, nil
		}
		return nil, &replicaReconciliationError{
			Code: reconcilerErrorCode,
			Message: fmt.Sprintf(
				"Inference service replica %q asks for GPUs, but this node's software started without its GPU inventory "+
					"(no hardware sample source was wired at startup), so the node cannot resolve them. This is a defect in the "+
					"node's software, not a configuration problem; an error report has been generated, so contact support with "+
					"the error report id if it repeats",
				spec.InferenceServiceReplicaID),
			Context: map[string]string{"inference_service_replica_id": spec.InferenceServiceReplicaID},
		}
	}
	devices, _, err := sample(ctx)
	if err != nil {
		return nil, err
	}
	return resolveGPUDevices(spec.InferenceServiceReplicaID, spec.GPU.GPUUUIDs, computeDevicesForGPU(devices))
}

// survivorProcessIDs lists the process ids of the tracked replicas that
// stay on the GPUs this transition drains — the co-tenants whose share the
// drain's per-PID rule spares. A co-tenant's processes are its whole host
// process tree, the same join keys the GPU attribution uses
// (attributionProcessIDsLocked): a container's init process is rarely what
// holds GPU memory (vLLM's engine core is its child), so sparing the init
// alone counts the co-tenant's own memory as not yet freed and the drain
// waits out its timeout. A co-tenant that cannot be inspected is left out of
// the survivor set, which can only make the drain wait longer, never less.
func (r *ReplicaReconciler) survivorProcessIDs(ctx context.Context, tracked *trackedReplica, releasedGPUs map[string]bool) map[int]bool {
	r.mu.Lock()
	coTenants := r.coTenantsLocked(tracked, releasedGPUs)
	survivors := map[int]bool{}
	for _, coTenant := range coTenants {
		for processID := range r.attributionProcessIDsLocked(ctx, coTenant) {
			survivors[processID] = true
		}
	}
	r.mu.Unlock()
	return survivors
}

// coTenantsLocked is the tracked replicas that stay on any of the released
// GPUs: not this replica, not one of its predecessors, and holding a
// runtime. Callers hold r.mu.
func (r *ReplicaReconciler) coTenantsLocked(tracked *trackedReplica, releasedGPUs map[string]bool) []*trackedReplica {
	var coTenants []*trackedReplica
	for _, candidate := range r.trackedReplicas {
		if candidate == tracked ||
			tracked.predecessorIDs[candidate.spec.InferenceServiceReplicaID] ||
			candidate.runtime == nil {
			continue
		}
		sharesReleasedGPU := false
		for _, gpuUUID := range candidate.spec.GPU.GPUUUIDs {
			if releasedGPUs[gpuUUID] {
				sharesReleasedGPU = true
				break
			}
		}
		if sharesReleasedGPU {
			coTenants = append(coTenants, candidate)
		}
	}
	return coTenants
}

// gpuProcessOwners names, by process id, what each process of the replicas
// belongs to: "container engine of the previous replica rep-1", "the engine
// process of replica rep-2". role says how the replica relates to the one
// that drains ("the previous replica", "replica"). The drain timeout's
// gpu_memory_holders evidence reads it, so support sees whose memory stayed.
// A replica that cannot be inspected names none of its processes: the
// returned failures say which and why, and the drain timeout's
// gpu_memory_holders evidence carries them beside the processes it could
// not attribute. Docker is asked after the reconciler mutex is released, so
// a slow daemon never holds up an observation or another transition.
func (r *ReplicaReconciler) gpuProcessOwners(ctx context.Context, replicas []*trackedReplica, role string) (owners map[int]string, failures []string) {
	type containerReplica struct {
		replicaID string
		runtime   *ContainerRuntime
	}
	owners = map[int]string{}
	var inspected []containerReplica
	r.mu.Lock()
	executor := r.containerExecutor
	for _, replica := range replicas {
		replicaID := replica.spec.InferenceServiceReplicaID
		if isDirectProcessReplica(replica) {
			for processID := range r.directProcessIDsOf(replica) {
				owners[processID] = fmt.Sprintf("the engine process of %s %s", role, replicaID)
			}
			continue
		}
		if executor == nil || replica.runtime == nil {
			continue
		}
		inspected = append(inspected, containerReplica{replicaID: replicaID, runtime: replica.runtime})
	}
	r.mu.Unlock()
	for _, replica := range inspected {
		replicaID := replica.replicaID
		statuses, err := executor.Inspect(ctx, replica.runtime)
		if err != nil {
			failures = append(failures, fmt.Sprintf(
				"the containers of %s %s could not be inspected, so their processes are not named: %s",
				role, replicaID, err.Error()))
			r.logError("could not inspect the replica's containers to name the processes on its GPUs",
				"replica_id", replicaID, "error", err.Error())
			continue
		}
		for _, status := range statuses {
			owner := fmt.Sprintf("container %s of %s %s", status.Name, role, replicaID)
			if status.Pid > 0 {
				owners[status.Pid] = owner
			}
			for _, processID := range status.HostProcessTree {
				if processID > 0 {
					owners[processID] = owner
				}
			}
		}
	}
	return owners, failures
}

// computeDevicesForGPU converts the hardware registry's devices to the GPU
// resolution's input shape.
func computeDevicesForGPU(devices []domain.ComputeDevice) []computeDeviceForGPU {
	result := make([]computeDeviceForGPU, 0, len(devices))
	for _, device := range devices {
		gpu := computeDeviceForGPU{
			ComputeDeviceID:  device.ComputeDeviceID,
			ProviderDeviceID: "",
		}
		if device.ProviderDeviceID != nil {
			gpu.ProviderDeviceID = *device.ProviderDeviceID
		}
		result = append(result, gpu)
	}
	return result
}

// predecessorsOf returns the replicas this transition must stop, self first
// when it is replacing its own materialization, plus the set of GPU UUIDs
// they held.
func (r *ReplicaReconciler) predecessorsOf(tracked *trackedReplica) ([]*trackedReplica, map[string]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	previouslyHeld := map[string]bool{}
	var predecessors []*trackedReplica
	if tracked.runtime != nil {
		// A replacement of the same replica is its own predecessor.
		predecessors = append(predecessors, tracked)
		for _, gpuUUID := range tracked.spec.GPU.GPUUUIDs {
			previouslyHeld[gpuUUID] = true
		}
	}
	ids := make([]string, 0, len(tracked.predecessorIDs))
	for replicaID := range tracked.predecessorIDs {
		ids = append(ids, replicaID)
	}
	sort.Strings(ids)
	for _, replicaID := range ids {
		if candidate, ok := r.trackedReplicas[replicaID]; ok && candidate != tracked {
			predecessors = append(predecessors, candidate)
		}
	}
	return predecessors, previouslyHeld
}

// predecessorStopTimeoutSeconds is the Docker stop grace period a
// predecessor gets, shortened to fit its phase: the node's own, unless the
// phase's limit is tighter, in which case it shrinks to leave room for the
// kill and the two DELETEs. It never grows past the node's own.
func (r *ReplicaReconciler) predecessorStopTimeoutSeconds(timer *phaseTimer) int {
	limit := timer.limitSeconds()
	if limit == nil {
		return int(r.stopTimeoutSecondsValue())
	}
	shrunk := int(*limit - predecessorRemovalAllowanceSeconds)
	if shrunk < 1 {
		shrunk = 1
	}
	if float64(shrunk) > r.stopTimeoutSecondsValue() {
		return int(r.stopTimeoutSecondsValue())
	}
	return shrunk
}

// phaseBound bounds one executor call by the current phase's remaining time.
// Only executor calls belong inside the bound: the limits bound work that
// leaves this process, and a phase persisted halfway is worse than a phase
// that took a moment longer.
type phaseBound func(ctx context.Context, work func(ctx context.Context) error) error

func (r *ReplicaReconciler) phaseBound(ctx context.Context, timer *phaseTimer) phaseBound {
	return func(ctx context.Context, work func(ctx context.Context) error) error {
		_, err := boundedCall(ctx, timer, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, work(ctx)
		})
		return err
	}
}

// boundedCall runs one executor call under the phase's remaining time; on
// expiry the timer's own reason is raised, so an operator reads the limit
// rather than a bare cancellation.
func boundedCall[T any](ctx context.Context, timer *phaseTimer, work func(ctx context.Context) (T, error)) (T, error) {
	limit := timer.limitSeconds()
	if limit == nil {
		return work(ctx)
	}
	remaining := *limit - timer.elapsedSeconds()
	if remaining <= 0 {
		var zero T
		if err := timer.Check(); err != nil {
			return zero, err
		}
		return zero, timer.phaseLimitExpiredError(timer.elapsedSeconds(), *limit)
	}
	boundedCtx, cancel := context.WithTimeout(ctx, time.Duration(remaining*float64(time.Second)))
	defer cancel()
	result, err := work(boundedCtx)
	if err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) && boundedCtx.Err() != nil && ctx.Err() == nil {
		// The bound expired, not the caller's context: the timer's own
		// complete reason is raised — never the bare "context deadline
		// exceeded" the executor's error once carried, which named no
		// phase, no limit, and no next step.
		var zero T
		if timerErr := timer.Check(); timerErr != nil {
			return zero, timerErr
		}
		return zero, timer.phaseLimitExpiredError(timer.elapsedSeconds(), *limit)
	}
	return result, err
}

// ---------------------------------------------------------------------------
// Persistence of the runtime.

// persistRuntime writes the runtime handles. A container replica's network
// and ports go through the runtime setter, one row per container; a
// direct-process replica's engine process id is written onto the row itself
// — it is what restart adoption re-attaches by — alongside the one port
// allocation carrying the engine's assigned port.
func (r *ReplicaReconciler) persistRuntime(ctx context.Context, tracked *trackedReplica, inputs transitionInputs, runtime *ContainerRuntime) error {
	if r.store == nil {
		return nil
	}
	spec := inputs.spec
	replicaID := spec.InferenceServiceReplicaID
	// A direct-process runtime has no network; nil keeps the column NULL
	// rather than an empty string.
	var networkID *string
	if runtime.NetworkID != "" {
		networkID = &runtime.NetworkID
	}
	ports := make([]state.PortAllocation, 0, len(runtime.PortAllocations))
	for _, allocation := range runtime.PortAllocations {
		ports = append(ports, state.PortAllocation{
			ContainerPort: allocation.ContainerPort,
			HostPort:      allocation.HostPort,
			HostAddress:   allocation.HostAddress,
			Protocol:      allocation.Protocol,
			Exposure:      allocation.Exposure,
		})
	}
	if tracked.directProcess != nil {
		r.mu.Lock()
		phase := tracked.phase
		r.mu.Unlock()
		row := state.InferenceServiceReplicaRow{
			InferenceServiceReplicaID: replicaID,
			InferenceServiceID:        spec.InferenceServiceID,
			SpecFingerprint:           spec.SpecFingerprint,
			DesiredStateRevision:      int64(inputs.revision), //nolint:gosec // a monotonic desired-state revision; fits int64
			GPUUUIDs:                  spec.GPU.GPUUUIDs,
			Phase:                     phase,
			EnginePID:                 tracked.directProcess.EnginePID(),
			EngineStartTicks:          tracked.directProcess.EngineStartTicks(),
			CreatedAt:                 time.Now().UTC(),
			UpdatedAt:                 time.Now().UTC(),
		}
		if err := r.store.UpsertInferenceServiceReplica(ctx, row, nil); err != nil {
			return fmt.Errorf("could not persist the replica's engine process id: %w", err)
		}
	}
	if err := r.store.SetInferenceServiceReplicaRuntime(ctx, replicaID, networkID, ports); err != nil {
		return fmt.Errorf("could not persist the replica's runtime: %w", err)
	}
	for _, container := range runtime.Containers {
		if err := r.store.UpsertInferenceServiceReplicaContainer(ctx, replicaID,
			container.ContainerName, container.ContainerID, container.StartOrder); err != nil {
			return fmt.Errorf("could not persist the replica's container row: %w", err)
		}
	}
	return nil
}

// forgetRuntime drops the handle and the persisted rows of a runtime the
// workload executor no longer holds — the container runtime, or the
// engine-process workload. Rows a concurrent removal already deleted are not
// an error: the replica is leaving anyway.
func (r *ReplicaReconciler) forgetRuntime(ctx context.Context, tracked *trackedReplica, runtime *ContainerRuntime) {
	r.mu.Lock()
	tracked.runtime = nil
	tracked.portAllocationsByContainer = nil
	tracked.directProcess = nil
	tracked.modelWeightsResolvedAt = nil
	r.mu.Unlock()
	if r.store == nil {
		return
	}
	replicaID := tracked.spec.InferenceServiceReplicaID
	for _, container := range runtime.Containers {
		if err := r.store.DeleteInferenceServiceReplicaContainer(ctx, replicaID, container.ContainerName); err != nil {
			r.logError("could not delete the replica's container row",
				"replica_id", replicaID, "container_name", container.ContainerName, "error", err.Error())
		}
	}
	if err := r.store.SetInferenceServiceReplicaRuntime(ctx, replicaID, nil, nil); err != nil {
		var gone *state.UnknownInferenceServiceReplicaError
		if errors.As(err, &gone) {
			return
		}
		r.logError("could not clear the replica's runtime",
			"replica_id", replicaID, "error", err.Error())
	}
}

// ---------------------------------------------------------------------------
// Release and removal.

// releaseRuntime stops and removes this replica's own materialization — the
// containers and network, or the engine process — keeping its row. The
// handle is cleared only once the workload executor has actually removed
// everything: a caller that lost the handle could never retry or even name
// what it leaked.
func (r *ReplicaReconciler) releaseRuntime(ctx context.Context, tracked *trackedReplica, bound phaseBound, stopTimeoutSeconds int) error {
	runtime := tracked.runtime
	if runtime == nil {
		return nil
	}
	if bound == nil {
		bound = func(ctx context.Context, work func(ctx context.Context) error) error {
			return work(ctx)
		}
	}
	workload := r.workloadExecutorOf(tracked)
	if err := bound(ctx, func(ctx context.Context) error {
		return workload.Stop(ctx, runtime, float64(stopTimeoutSeconds))
	}); err != nil {
		return err
	}
	if err := bound(ctx, func(ctx context.Context) error {
		return workload.Remove(ctx, runtime)
	}); err != nil {
		return err
	}
	r.forgetRuntime(ctx, tracked, runtime)
	return nil
}

// removeReplica stops, removes, and forgets one replica; its row and its
// containers disappear. Two callers can want the same replica gone at once —
// a successor's transition stopping its predecessor, and a revision that
// dropped that predecessor outright — so the whole removal runs under one
// lock per replica identity.
func (r *ReplicaReconciler) removeReplica(
	ctx context.Context,
	tracked *trackedReplica,
	reason string,
	why ReplicaReleaseReason,
	bound phaseBound,
	stopTimeoutSeconds int,
) error {
	r.mu.Lock()
	replicaID := tracked.spec.InferenceServiceReplicaID
	r.mu.Unlock()
	lock := r.removalLock(replicaID)
	lock.Lock()
	defer lock.Unlock()
	r.mu.Lock()
	current, stillTracked := r.trackedReplicas[replicaID]
	r.mu.Unlock()
	if !stillTracked || current != tracked {
		// Another caller finished (or replaced) exactly this replica while
		// we waited for the lock.
		return nil
	}
	r.cancelTransition(tracked)
	if err := r.setPhase(ctx, tracked, phaseStopping, "Stopping: "+reason, ""); err != nil {
		return err
	}
	// Out of the API gateway's routes, its running requests finished, then
	// the stop (removal_drain.go).
	r.drainBeforeRelease(ctx, tracked, reason)
	r.mu.Lock()
	beforeRelease := r.beforeRelease
	r.mu.Unlock()
	if beforeRelease != nil {
		beforeRelease(replicaID, why)
	}
	if err := r.releaseRuntime(ctx, tracked, bound, stopTimeoutSeconds); err != nil {
		// A cancelled context is a rollback, not this replica's failure:
		// a newer revision withdrew the successor transition whose
		// removal this is, and the predecessor being stopped did nothing
		// wrong — failing it once wrote a spurious terminal FAILED and an
		// error report beside the successor's own INTERRUPTED record, two
		// contradictory stories about one rollback. The row and the
		// runtime handle both stay for the next revision's retry, exactly
		// as a stop failure's do.
		if ctx.Err() != nil {
			r.logInfo("the removal of a replica was cancelled mid-stop; the next apply decides it again",
				"replica_id", replicaID, "removal", reason)
			return nil
		}
		// The row and the runtime handle both stay, so the next revision
		// retries the removal with the workload handles still in hand; the
		// reason is on the replica and in the log, never discarded.
		code, failureContext := executorFailureOf(err)
		r.failReplica(tracked, code, err.Error(), failureContext)
		return nil
	}
	if err := r.setPhase(ctx, tracked, phaseStopped, "Stopped", ""); err != nil {
		return err
	}
	// Gone: a replica that comes back under this id is advertised again.
	r.forgetDrain(replicaID)
	if r.store != nil {
		if err := r.store.DeleteInferenceServiceReplica(ctx, replicaID); err != nil {
			r.logError("could not delete the replica's row",
				"replica_id", replicaID, "error", err.Error())
		}
	}
	r.mu.Lock()
	deploymentPlans := r.deploymentPlans
	r.mu.Unlock()
	if deploymentPlans != nil {
		// The env files hold the replica's secret values; a removed replica
		// keeps none of them on disk.
		if err := deploymentPlans.RemoveEnvFiles(replicaID); err != nil {
			r.logError("could not remove the replica's env files",
				"replica_id", replicaID, "error", err.Error())
		}
	}
	// The final deletes re-verify under the mutex that this is still the
	// tracked entry: the release above performed seconds of unlocked
	// Docker work, and a concurrent Reconcile that re-added the replica in
	// that window has its own successor entry, row, and lock keys here —
	// deleting unconditionally once destroyed all three while the
	// successor's transition goroutine kept running, leaving it invisible
	// to observation, to future diffs, and to GPU admission.
	r.mu.Lock()
	if current, stillTracked := r.trackedReplicas[replicaID]; !stillTracked || current != tracked {
		// A concurrent pass re-added (or replaced) this replica while the
		// removal was stopping it: the removal's own teardown finished, so
		// nothing of the OLD entry leaks — the successor's entry is what
		// the maps must keep.
		r.mu.Unlock()
		return nil
	}
	delete(r.trackedReplicas, replicaID)
	delete(r.removalLocks, replicaID)
	delete(r.transitionLocks, "replica:"+replicaID)
	r.mu.Unlock()
	return nil
}

// executorFailureOf extracts the executor's own error, whose Code and
// Context ride the replica's failure; a reconciliation error from the
// direct-process workload executor passes through the same way; anything
// else is the Docker boundary's docker-call-failed code.
func executorFailureOf(err error) (code string, failureContext map[string]string) {
	var executorErr *containers.ExecutorError
	if errors.As(err, &executorErr) {
		return executorErr.Code, executorErr.Context
	}
	var reconciliationErr *replicaReconciliationError
	if errors.As(err, &reconciliationErr) {
		return reconciliationErr.Code, reconciliationErr.Context
	}
	return "inference-service-replica-docker-call-failed", nil
}

// cancelTransition takes this replica's transition away and waits for it.
// A transition cancelled inside a teardown finishes removing what it stopped
// before the cancellation reaches it.
func (r *ReplicaReconciler) cancelTransition(tracked *trackedReplica) {
	r.mu.Lock()
	cancel := tracked.transitionCancel
	done := tracked.transitionDone
	r.mu.Unlock()
	if cancel == nil || done == nil {
		return
	}
	cancel()
	<-done
	r.mu.Lock()
	if tracked.transitionDone == done {
		tracked.transitionCancel = nil
		tracked.transitionDone = nil
	}
	r.mu.Unlock()
}

// WaitForTransitions joins the transitions present when called, including
// their console-log finalization. It does not wait for later transitions.
// A deadline is an error naming the outstanding replica, never success.
func (r *ReplicaReconciler) WaitForTransitions(ctx context.Context) error {
	type pendingTransition struct {
		replicaID string
		done      <-chan struct{}
	}
	r.mu.Lock()
	var pending []pendingTransition
	for id, tracked := range r.trackedReplicas {
		if tracked.transitionDone != nil {
			pending = append(pending, pendingTransition{id, tracked.transitionDone})
		}
	}
	r.mu.Unlock()
	slices.SortFunc(pending, func(left, right pendingTransition) int { return cmp.Compare(left.replicaID, right.replicaID) })
	for _, transition := range pending {
		// Completed work wins over an already-cancelled wait context.
		select {
		case <-transition.done:
			continue
		default:
		}
		select {
		case <-transition.done:
		case <-ctx.Done():
			return fmt.Errorf("waiting for inference service replica %s to finish its transition: %w", transition.replicaID, ctx.Err())
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Seam accessors.

// clock is the clock every waiting step of the replica loop reads. It is
// the system clock, stated once here: the port's injectable-clock seam was
// never wired by anything (no caller, no test) and died with the setters —
// the phase timer keeps the replicaClock interface for its own tests.
func (r *ReplicaReconciler) clock() replicaClock {
	return systemReplicaClock{}
}

// containerExecutorSeam is the Docker workload executor, read under the
// reconciler mutex (frozen at construction; the mutex keeps the read
// discipline uniform across the seams).
func (r *ReplicaReconciler) containerExecutorSeam() ContainerRuntimeExecutor {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.containerExecutor
}

// executorFactory is the engine executor factory seam, read under the
// reconciler mutex (frozen at construction).
func (r *ReplicaReconciler) executorFactory() func(provider engines.EngineProvider, logger *slog.Logger) engineExecutor {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.newExecutor
}

func (r *ReplicaReconciler) artifactReadinessSeam() ArtifactReadinessSource {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.artifactReadiness
}

func (r *ReplicaReconciler) hardwareSampleSeam() HardwareSample {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hardwareSample
}

func (r *ReplicaReconciler) healthProbeSeam() HealthProbe {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.healthProbe == nil {
		return NewHostHealthProbe()
	}
	return r.healthProbe
}

func (r *ReplicaReconciler) gpuMemorySampler() gpuMemorySampler {
	if sample := r.hardwareSampleSeam(); sample != nil {
		return gpuMemorySamplerFromSample(sample)
	}
	return func(ctx context.Context) (map[string]int64, error) {
		return nil, &replicaReconciliationError{
			Code: "inference-service-replica-gpu-memory-sample-failed",
			Message: "this node's software started without its GPU inventory (no hardware sample source was wired at startup), " +
				"so it cannot sample GPU memory. This is a defect in the node's software, not a configuration problem; " +
				"an error report has been generated, so contact support with the error report id if it repeats",
		}
	}
}

// gpuProcessSampler is the per-PID GPU table seam, read under the
// reconciler mutex; nil selects the whole-GPU drain rule and 0-attribution
// statuses — nothing is attributed, which the fields report as unknown.
func (r *ReplicaReconciler) gpuProcessSampler() GPUProcessSampler {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gpuProcessSample
}

func (r *ReplicaReconciler) transitionPollInterval() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.transitionPollIntervalSeconds <= 0 {
		return 2.0
	}
	return r.transitionPollIntervalSeconds
}

func (r *ReplicaReconciler) stopTimeoutSecondsValue() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopTimeoutSeconds <= 0 {
		return 30.0
	}
	return r.stopTimeoutSeconds
}

func (r *ReplicaReconciler) logInfo(message string, keys ...any) {
	if r.logger != nil {
		r.logger.Info(message, keys...)
	}
}

func (r *ReplicaReconciler) logWarn(message string, keys ...any) {
	if r.logger != nil {
		r.logger.Warn(message, keys...)
	}
}

func (r *ReplicaReconciler) logError(message string, keys ...any) {
	if r.logger != nil {
		r.logger.Error(message, keys...)
	}
}

// overlaps reports whether two replicas contend for the same GPUs or
// exclusive resource group. Contention alone does not make a predecessor:
// a replica that stays in the revision contends and keeps its GPUs.
func overlaps(successorSpec *ReplicaSpec, candidateSpec *ReplicaSpec) bool {
	if successorSpec.InferenceServiceReplicaID == candidateSpec.InferenceServiceReplicaID {
		return false
	}
	for _, gpuUUID := range successorSpec.GPU.GPUUUIDs {
		for _, candidateUUID := range candidateSpec.GPU.GPUUUIDs {
			if gpuUUID == candidateUUID {
				return true
			}
		}
	}
	group := successorSpec.ExclusiveResourceGroup
	return group != "" && group == candidateSpec.ExclusiveResourceGroup
}
