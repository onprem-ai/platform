// The inference-service-replica reconciler: desired state → validated specs
// → one tracked map → one diff → one transition engine driving every replica
// to READY (or FAILED), for both execution paths — a container replica's
// workload is the Docker executor's, a direct-process replica's workload is
// its engine process. Removals run before additions; a changed fingerprint
// is a replacement whose successor stops the old materialization inside
// STOPPING_PREDECESSOR, only after the dependencies are ready (prepare
// before stopping); a removed replica a transitioning successor needs as a
// predecessor keeps serving until the successor stops it.

package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/consolelog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"golang.org/x/sync/semaphore"
)

// replicaOutcome is one spec's reconciliation result.
type replicaOutcome struct {
	InferenceServiceReplicaID string
	Error                     *replicaError
}

// replicaError is the complete reason for one replica's failure: Code is
// stable, Message complete and sanitized, Context the identifiers an
// operator needs, always seeded with the replica id.
type replicaError struct {
	Code      string
	Message   string
	Retryable bool
	Context   map[string]string
}

// engineExecutor is the seam the engine-process workload runs on (implemented
// by engines.Executor; an interface for tests): one executor owns one engine
// process for one replica. The direct-process workload executor
// (directProcessExecutorAdapter) wraps it into the same workload seam the
// Docker adapter serves. Health is probed through the host-side HealthProbe
// seam (probes.go), never through the engine executor: the executor knows
// nothing about health probes.
type engineExecutor interface {
	Launch(ctx context.Context, specArgs []string, port uint32, modelWeightPath string, environment map[string]string, gpuUUIDs []string) error
	Running() bool
	ExitCode() *int
	Stderr() string
	// FollowOutput is the engine's captured output for a console log
	// follow; ErrOutputNotCaptured for an adopted engine.
	FollowOutput(historyLineCount int) ([]string, *engines.OutputSubscription, error)
	RecentOutput() ([]engines.OutputLine, error)
	CommandLine() string
	PID() int
	// StartTicks is the engine process's start identity, persisted with the
	// pid; 0 when unknown.
	StartTicks() int64
	// Stop terminates the engine process with the caller's stop grace (the
	// operator's stop-grace setting, the same knob the container path
	// obeys; non-positive keeps the executor's own default) and under the
	// caller's context, which bounds the wait and cancels before the
	// SIGKILL escalation.
	Stop(ctx context.Context, timeoutSeconds float64) error
}

// ReplicaStateStore is the persistence seam the reconciler writes through.
// The row and port types come from internal/state: one shape for one
// concept, and state.Store implements this interface directly — no adapter.
type ReplicaStateStore interface {
	UpsertInferenceServiceReplica(ctx context.Context, row state.InferenceServiceReplicaRow, portAllocations []state.PortAllocation) error
	UpdateInferenceServiceReplicaPhase(ctx context.Context, replicaID, phase string) error
	DeleteInferenceServiceReplica(ctx context.Context, replicaID string) error
	ListInferenceServiceReplicas(ctx context.Context) ([]state.InferenceServiceReplicaRow, error)
	// SetInferenceServiceReplicaRuntime writes the runtime handles (network
	// id, port allocations); releasing passes nil.
	SetInferenceServiceReplicaRuntime(ctx context.Context, replicaID string, networkID *string, portAllocations []state.PortAllocation) error
	// The container rows of one replica's runtime.
	UpsertInferenceServiceReplicaContainer(ctx context.Context, replicaID, containerName, containerID string, startOrder int) error
	DeleteInferenceServiceReplicaContainer(ctx context.Context, replicaID, containerName string) error
	ListInferenceServiceReplicaContainers(ctx context.Context, replicaID string) ([]state.InferenceServiceReplicaContainerRow, error)
}

// ReplicaReconcilerDependencies is everything the replica reconciler is
// constructed with: the collaborators and the optional seams as fields with
// documented defaults. What is deliberately NOT here is anything that
// changes while the node runs — the reconciler has no setters, because once
// it serves there is nothing to re-wire; the one live input (the pinned
// image references) never enters this struct at all, because the container
// executor reads the image reconciler's own current map at every launch.
//
// Construction is therefore one literal in the composition root and one
// literal per test, with every default applied in one place instead of
// remembered per call site: no caller ever has to invoke optionals in a
// working order against a default-constructed value.
type ReplicaReconcilerDependencies struct {
	// The cached file set directory the engine workloads read from, read at
	// every launch: an operator can move it while the node runs
	// (modelweights.Location.Root is the production value).
	ModelWeightsRoot func() string
	// Optional: holds every model weight directory at its path while a
	// workload starts and resolves it (modelweights.Location's
	// HoldDirectories is the production value), so a model weight update
	// never replaces a directory under a starting engine. The returned
	// function releases the hold. Nil holds nothing (the CLI, bare tests).
	HoldModelWeightDirectories func() (release func())
	// The logger; nil means no logging (slog's discard handler) — the
	// deliberate choice of the CLI and the bare tests.
	Logger *slog.Logger
	// The persistence seam; state.Store implements it directly. Nil keeps
	// replica records unpersisted — the CLI and bare tests again; the
	// composition root always wires the real store.
	Store ReplicaStateStore

	// Optional: the Docker workload executor. Nil on a direct-process node —
	// container specs then report not-available with the direct-process
	// node reason.
	ContainerExecutor ContainerRuntimeExecutor
	// Optional: the audit-ledger recorder for the decisions recorded beyond
	// a phase transition (one transition's GPU allocation, a completed
	// drain, a restart adoption). Nil records none. It must be present
	// before Initialize — the adoption sweep writes its node.adopted rows as
	// it adopts — and construction, which precedes Initialize by
	// definition, is the one place to hand it over.
	AuditRecorder *audit.Recorder
	// Optional: the host-side health probe; nil means the production
	// HTTP/TCP probe.
	HealthProbe HealthProbe
	// Optional: the hardware sample the GPU resolution and the VRAM drain
	// read; nil makes a replica that asks for a GPU fail with the complete
	// reason instead of guessing.
	HardwareSample HardwareSample
	// Optional: the per-PID GPU table the attribution join and the drain's
	// survivor-sparing rule read. Nil attributes nothing: the statuses
	// carry the fields' unknown convention and the drain falls back to the
	// whole-GPU reading.
	GPUProcessSampler GPUProcessSampler
	// Optional: the artifact-readiness source (the model-weights and
	// model-images observations). Nil skips the dependencies gate and says
	// so — the composition always wires one.
	ArtifactReadiness ArtifactReadinessSource
	// Optional: the durable event sink (the node's outbox); nil keeps the
	// discarding sink, so the CLI and bare tests build a reconciler without
	// one.
	RecordEventSink func(ctx context.Context, event ReplicaEvent) error
	// Optional: the audit-ledger dual-write seam — one replica phase
	// transition, one outbox event, one ledger row, one transaction; a
	// failure is returned whole and fails the transition loudly. Nil keeps
	// the store-then-event path.
	PhaseTransitionRecorder func(ctx context.Context, transition PhaseTransition) error
	// Optional: records that a replica using these cached filesets
	// ("<provider>/<cache key>") and model images was released at usedAt,
	// so an operator sees what has not been used for long. Nil records
	// nothing (the CLI, bare tests).
	RecordLastUsed func(ctx context.Context, cachedFilesets []string, modelImageIDs []string, usedAt time.Time) error
	// Optional: the error-report writer hook. Nil means a failure carries no
	// error report id on its events, which is what an event without an
	// error report carries on the wire.
	ErrorReportRecorder func(code, message string, retryable bool, errorContext map[string]string) string
	// Optional: counts one more occurrence of an error report already
	// written (its occurrence count and last occurrence move, and it is
	// resent), for a failure that names an earlier report instead of
	// writing one: a repeat in a restart streak, often minutes or hours
	// after the report, past the error report writer's own coalescing.
	// Nil counts nothing.
	ErrorReportOccurrenceRecorder func(errorReportID string)
	// Optional: the engine executor factory; nil builds the production
	// engines.Executor, one per replica. Tests inject a fake here.
	NewExecutor func(provider engines.EngineProvider, logger *slog.Logger) engineExecutor
	// Optional: the console log send seam (the management client's
	// SendConsoleLogChunk). With it and ConsoleLogDirectory below, a
	// container replica's deployment carries a console log stream; nil
	// builds no producer, which is the CLI's and the bare tests' shape.
	ConsoleLogSend consolelog.Send
	// Optional: the directory the deployment console log files are written
	// under (the console log archive's source and the local CLI's copy);
	// nil means no deployment console log streams.
	ConsoleLogDirectory string
	// The inference node's own id, for the console log chunks it emits.
	// Empty when no console log seam is wired.
	InferenceNodeID string
	// Optional: the deployment plans this node holds. Nil fails every
	// deployment plan replica with the complete reason — the composition
	// always wires the store the file transfers fetch into.
	DeploymentPlans *deploymentplans.Store
	// Optional: the replicas the start found stopped after repeated
	// machine restarts (errorreports.ReportUncleanShutdownIfMarked), each
	// for the spec it was decided for (machine_restart_stop.go). Nil stops
	// none.
	MachineRestartStops []errorreports.MachineRestartStop
	// Optional: the phase-wait poll cadence in seconds; zero or negative
	// means 2.0.
	TransitionPollIntervalSeconds float64
	// Optional: the Docker stop grace period the node gives its own
	// replicas and shortens for predecessors; zero or negative means 30.0.
	StopTimeoutSeconds float64
}

// ReplicaReconciler turns DesiredState.inference_service_replicas into
// running workloads through the one phase machine.
type ReplicaReconciler struct {
	modelWeightsRoot           func() string
	holdModelWeightDirectories func() (release func())
	logger                     *slog.Logger
	// demotionDrained is the demotions' join: nil while nothing is
	// pending (drained), a channel while demotions are queued, closed
	// when the pending count returns to zero. WaitForDemotions receives
	// from it, so a caller can await the FAILED row, the error report,
	// and the event actually landing instead of polling the observation
	// for them. Guarded by mu, with demotionsPending the count that arms
	// and closes it.
	demotionDrained  chan struct{}
	demotionsPending int
	// The engine executor factory: one executor per replica (the
	// direct-process workload is per-replica, because one engines.Executor
	// owns one process).
	newExecutor func(provider engines.EngineProvider, logger *slog.Logger) engineExecutor
	// The optional Docker workload executor: when set, container replicas run
	// through it; when nil, container specs report not-available.
	containerExecutor ContainerRuntimeExecutor
	// The state store every replica record is persisted through (wired at
	// construction; nil keeps records unpersisted).
	store ReplicaStateStore

	// The deployment console log seams: the send function (the management
	// client's own non-blocking offer), the directory the log files are
	// written under, and this node's id for the chunks. All three together
	// switch the feature on; any nil or empty one leaves deployments
	// unobserved, which is the CLI's and the bare tests' shape.
	consoleLogSend      consolelog.Send
	consoleLogDirectory string
	inferenceNodeID     string
	recordLastUsed      func(ctx context.Context, cachedFilesets []string, modelImageIDs []string, usedAt time.Time) error

	// hold is the node's maintenance as the replicas see it: what the
	// diff may start, and whether every replica is stopped. The desired
	// state is never changed by it. Guarded by mu.
	hold MaintenanceHold
	// heldReplicaIDs are the desired replicas the maintenance keeps off the
	// node, as the last diff found them. Guarded by mu.
	heldReplicaIDs map[string]bool

	// beforeRelease runs before a replica's workload is released: a replica
	// job ends its container, which sits on the replica's network, so the
	// network can be removed. Nil runs nothing.
	// Guarded by mu.
	beforeRelease func(inferenceServiceReplicaID string, why ReplicaReleaseReason)

	// drainRequests takes a removed replica out of the API gateway's routes
	// and waits for the requests it is answering, before its workload is
	// released; afterRelease ends that withdrawal once the replica is gone.
	// Nil drains nothing (the CLI, the bare tests). Guarded by mu.
	drainRequests ReplicaRequestDrain
	// removalRequestGrace is how long a removed replica's running requests
	// may take to finish: the desired state's
	// replica_removal_request_grace, else
	// DefaultReplicaRemovalRequestGrace. Guarded by mu.
	removalRequestGrace time.Duration

	// The transition seams: the durable event sink, the artifact-readiness
	// source, the hardware sample, the per-PID GPU table the attribution
	// join reads, the host-side health probe, and the error-report
	// recorder hook.
	recordEventSink               replicaEventSink
	artifactReadiness             ArtifactReadinessSource
	deploymentPlans               *deploymentplans.Store
	hardwareSample                HardwareSample
	gpuProcessSample              GPUProcessSampler
	healthProbe                   HealthProbe
	recordErrorReport             func(code, message string, retryable bool, context map[string]string) string
	recordErrorReportOccurrence   func(errorReportID string)
	transitionPollIntervalSeconds float64
	stopTimeoutSeconds            float64
	// The audit-ledger seams (docs/architecture/audit-log.md, "The inference node's audit log"): the phase-
	// transition recorder is the dual-write seam — one replica phase
	// transition, one outbox event, one ledger row, one transaction —
	// wired by the composition over the state store and the outbox; nil
	// keeps the store-then-event path (tests, CLI). The audit recorder
	// records the GPU allocation and drain decisions and the restart
	// adoptions; nil means the reconciler records none.
	phaseTransitionRecorder phaseTransitionRecorder
	auditRecorder           *audit.Recorder

	// applyMu serializes every application of a desired state: a revision
	// from the control plane, the replay at start, and an automatic restart
	// (automatic_restart.go), so a restart never races a revision that
	// removes the replica or moves its GPUs. Taken before mu, never under it.
	applyMu sync.Mutex

	mu sync.Mutex
	// telemetryReads is what the last status observation published for the
	// metrics exposition and the telemetry sample, which never wait for mu
	// (telemetry_reads.go). Not guarded by mu.
	telemetryReads atomic.Pointer[replicaTelemetryReads]
	// desiredState is the desired state in force: the newest one applied.
	// An automatic restart applies it again.
	desiredState *platformv1.DesiredState
	// restartStreaks are the replicas that stopped serving after they were
	// READY, keyed by id (automatic_restart.go).
	restartStreaks map[string]*restartStreak
	// machineRestartStops are the replicas the inference node does not
	// start after repeated machine restarts, keyed by id
	// (machine_restart_stop.go).
	machineRestartStops map[string]errorreports.MachineRestartStop
	// Every replica this node tracks, keyed by id — container replicas and
	// direct-process replicas alike, each driven by the one transition
	// engine.
	trackedReplicas map[string]*trackedReplica
	// The per-replica failures of the current revision for replicas never
	// tracked (invalid spec, duplicate id, artifact not desired).
	specErrors map[string]*replicaError
	// Transitions that share a GPU or an exclusive resource group are
	// serialized on one lock per resource (a weight-one semaphore, so a
	// waiting transition can be cancelled); removals on one lock per
	// replica identity. transitionLockHolders names the replica holding
	// each transition lock, for the waiting replica's status message.
	transitionLocks       map[string]*semaphore.Weighted
	transitionLockHolders map[string]string
	removalLocks          map[string]*sync.Mutex
	// The last GPU memory sample, reused when one read fails so a single
	// hiccup does not empty a snapshot. The last per-PID GPU table is
	// reused the same way, so a failing attribution read does not zero
	// every replica's share.
	lastGPUMemorySample  map[string]int64
	lastGPUProcessSample map[string][]GPUProcessUsage
	outcomes             []replicaOutcome
	revision             uint64
}

// NewReplicaReconciler creates the reconciler from its dependencies. Every
// optional field's default is applied here, once, so a caller that sets
// nothing optional gets the documented behavior and never a nil seam read;
// a caller that sets nothing at all gets the CLI shape (no persistence, no
// logging), which is a deliberate choice the field comments name.
func NewReplicaReconciler(deps ReplicaReconcilerDependencies) *ReplicaReconciler {
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	newExecutor := deps.NewExecutor
	if newExecutor == nil {
		newExecutor = func(provider engines.EngineProvider, logger *slog.Logger) engineExecutor {
			return engines.NewExecutor(engines.DefaultExecutorConfig(), provider, logger)
		}
	}
	recordEventSink := deps.RecordEventSink
	if recordEventSink == nil {
		recordEventSink = discardReplicaEvent
	}
	healthProbe := deps.HealthProbe
	if healthProbe == nil {
		healthProbe = NewHostHealthProbe()
	}
	pollIntervalSeconds := deps.TransitionPollIntervalSeconds
	if pollIntervalSeconds <= 0 {
		pollIntervalSeconds = 2.0
	}
	stopTimeoutSeconds := deps.StopTimeoutSeconds
	if stopTimeoutSeconds <= 0 {
		stopTimeoutSeconds = 30.0
	}
	return &ReplicaReconciler{
		modelWeightsRoot:              modelWeightsRootOrUnset(deps.ModelWeightsRoot),
		holdModelWeightDirectories:    holdNothingOrUnset(deps.HoldModelWeightDirectories),
		logger:                        logger,
		newExecutor:                   newExecutor,
		containerExecutor:             deps.ContainerExecutor,
		store:                         deps.Store,
		consoleLogSend:                deps.ConsoleLogSend,
		consoleLogDirectory:           deps.ConsoleLogDirectory,
		recordLastUsed:                deps.RecordLastUsed,
		inferenceNodeID:               deps.InferenceNodeID,
		recordEventSink:               recordEventSink,
		artifactReadiness:             deps.ArtifactReadiness,
		deploymentPlans:               deps.DeploymentPlans,
		hardwareSample:                deps.HardwareSample,
		gpuProcessSample:              deps.GPUProcessSampler,
		healthProbe:                   healthProbe,
		recordErrorReport:             deps.ErrorReportRecorder,
		recordErrorReportOccurrence:   deps.ErrorReportOccurrenceRecorder,
		transitionPollIntervalSeconds: pollIntervalSeconds,
		stopTimeoutSeconds:            stopTimeoutSeconds,
		removalRequestGrace:           DefaultReplicaRemovalRequestGrace,
		phaseTransitionRecorder:       deps.PhaseTransitionRecorder,
		auditRecorder:                 deps.AuditRecorder,
		trackedReplicas:               map[string]*trackedReplica{},
		specErrors:                    map[string]*replicaError{},
		transitionLocks:               map[string]*semaphore.Weighted{},
		transitionLockHolders:         map[string]string{},
		removalLocks:                  map[string]*sync.Mutex{},
		restartStreaks:                map[string]*restartStreak{},
		machineRestartStops:           machineRestartStopsByReplicaID(deps.MachineRestartStops),
	}
}

// AdoptEngineExecutor is the seam the reconciler uses to create an executor
// that can adopt a running process (engines.Executor implements it).
type AdoptEngineExecutor interface {
	engineExecutor
	// Adopt re-attaches to a running engine process by PID and the start
	// identity its row persisted beside it. A pid whose current identity
	// differs from the persisted one — the kernel reused it after the old
	// engine died — is refused, and the sweep fails the replica with the
	// reason; persisted zero means existence only.
	Adopt(pid int, expectedStartTicks int64, commandLine string) error
}

// Initialize adopts what a previous lifecycle manager left running, before
// the first connection. The container sweep lists the
// containers and networks carrying this node's ownership label and matches
// them against the replica rows: a replica whose row is READY and still
// running under its persisted fingerprint is registered exactly as the diff
// would register one this process started itself — same identity, same
// fingerprint, same phase, the runtime rebuilt from the persisted rows — so
// the first reconcile treats it through the ordinary diff: unchanged, it
// stays READY without a restart; replaced, the normal predecessor path
// stops it before starting its successor; no longer desired, it is stopped
// and removed like any other tracked replica. Everything else the sweep did
// not keep — including a row left mid-transition, which nothing here could
// drive to READY — is already stopped and removed before this returns, and
// the replayed desired state starts it again. The direct-process sweep then
// adopts rows that carry an engine process id: a live process is
// re-attached as the replica's workload runtime handle and tracked in the
// same map, a dead one is tracked FAILED with the complete reason (the next
// revision retries it).
func (r *ReplicaReconciler) Initialize(ctx context.Context) error {
	r.mu.Lock()
	store := r.store
	r.mu.Unlock()
	if store == nil {
		return nil
	}
	// The container adoption sweep, only on a node with a container
	// runtime: a direct-process node owns
	// no labeled containers or networks. The listings and the row deletions
	// do I/O and run outside the reconciler mutex.
	if executor := r.containerExecutorSeam(); executor != nil {
		runtimes, err := r.adoptOwnedRuntime(ctx, executor, store)
		if err != nil {
			return err
		}
		if err := r.registerAdoptedReplicas(ctx, store, runtimes); err != nil {
			return err
		}
	}
	// The rows are listed and the processes probed outside the reconciler
	// mutex: both do I/O, and no goroutine may hold r.mu across a blocking
	// call.
	rows, err := store.ListInferenceServiceReplicas(ctx)
	if err != nil {
		return fmt.Errorf("could not list the persisted replicas for adoption: %w", err)
	}
	for _, row := range rows {
		if row.EnginePID == 0 {
			// No engine process recorded (a container replica or an old
			// row): leave it for the next reconcile to handle.
			continue
		}
		// Create the engine executor handle and adopt the PID. The provider
		// is never consulted on this handle: an adopted replica is observed
		// and stopped through it, never launched, and a restart goes through
		// the ordinary diff with the real spec and its real engine.
		provider, registered := engines.AnyRegisteredProvider()
		if !registered {
			continue
		}
		executor := r.executorFactory()(provider, r.logger)
		adopter, canAdopt := executor.(AdoptEngineExecutor)
		if !canAdopt {
			continue
		}
		if err := adopter.Adopt(row.EnginePID, row.EngineStartTicks, "adopted-engine"); err != nil {
			// The process is dead, or the pid names a different process
			// than the engine this row recorded (the kernel reused it after
			// the engine died): the replica is FAILED with the complete
			// reason and stays tracked, so the observation reports it and
			// a newer revision retries.
			r.trackAdoptedReplica(ctx, store, row, executor, false, err)
			if auditErr := r.recordAdoption(ctx, row, false, err); auditErr != nil {
				return auditErr
			}
			r.logger.Info("a persisted replica's engine did not survive the restart",
				"replica_id", row.InferenceServiceReplicaID, "pid", row.EnginePID, "reason", err.Error())
			continue
		}
		r.trackAdoptedReplica(ctx, store, row, executor, true, nil)
		if auditErr := r.recordAdoption(ctx, row, true, nil); auditErr != nil {
			return auditErr
		}
		r.logger.Info("adopted a replica's engine after the restart",
			"replica_id", row.InferenceServiceReplicaID, "pid", row.EnginePID)
	}
	return nil
}

// recordAdoption records one engine-process restart adoption in the audit
// ledger — the node's own decision, attributed to the adoption code, with
// the complete reason when the engine did not survive. A record that cannot
// be written fails the adoption sweep loudly: the same database the rows
// were listed from is the one the ledger writes to, and a failure either
// way is a failure an operator must see.
func (r *ReplicaReconciler) recordAdoption(ctx context.Context, row state.InferenceServiceReplicaRow, alive bool, adoptErr error) error {
	r.mu.Lock()
	recorder := r.auditRecorder
	r.mu.Unlock()
	if recorder == nil {
		return nil
	}
	reason := ""
	if adoptErr != nil {
		reason = adoptErr.Error()
	}
	return recorder.RecordNodeAdopted(ctx, row.InferenceServiceReplicaID, 0, row.Phase, row.EnginePID, alive, reason)
}

// trackAdoptedReplica inserts one adopted replica into the tracked map: the
// stand-in spec from the row, the adopted process handle as its
// engine-process workload, the runtime handle recovered from the row's port
// allocations (so a replacement stops the process inside
// STOPPING_PREDECESSOR and a removal stops it in the ordinary release
// path), the port the engine still listens on, and the row's phase — READY
// for a replica that was serving, the launch phase for one whose transition
// was interrupted, or FAILED with the complete reason when the process did
// not survive.
func (r *ReplicaReconciler) trackAdoptedReplica(
	ctx context.Context,
	store ReplicaStateStore,
	row state.InferenceServiceReplicaRow,
	executor engineExecutor,
	alive bool,
	adoptErr error,
) {
	spec := &ReplicaSpec{
		InferenceServiceReplicaID: row.InferenceServiceReplicaID,
		InferenceServiceID:        row.InferenceServiceID,
		SpecFingerprint:           row.SpecFingerprint,
		GPU:                       gpuRequest{GPUUUIDs: row.GPUUUIDs},
	}
	port := adoptedEnginePort(row.PortAllocations)
	runtime := &ContainerRuntime{}
	for _, allocation := range row.PortAllocations {
		runtime.PortAllocations = append(runtime.PortAllocations, PortAllocationBoundary{
			ContainerPort: allocation.ContainerPort,
			HostPort:      allocation.HostPort,
			HostAddress:   allocation.HostAddress,
			Protocol:      allocation.Protocol,
			Exposure:      allocation.Exposure,
		})
	}
	tracked := newTrackedReplica(spec, uint64(row.DesiredStateRevision), nil) //nolint:gosec // a non-negative monotonic revision from the SQLite row
	tracked.runtime = runtime
	tracked.directProcess = newDirectProcessExecutorAdapter(executor, row.InferenceServiceReplicaID, "", port, r.modelWeightsRoot, r.logger)
	tracked.port = port
	if alive {
		tracked.phase = row.Phase
	} else {
		tracked.phase = phaseFailed
		message := redactSensitiveText(fmt.Sprintf(
			"the engine process %d did not survive the restart of the inference node's software: %s",
			row.EnginePID, adoptErr.Error()))
		errorContext := map[string]string{
			"inference_service_replica_id":       row.InferenceServiceReplicaID,
			"inference_service_id":               row.InferenceServiceID,
			"engine_pid":                         fmt.Sprintf("%d", row.EnginePID),
			"phase_before_node_software_restart": row.Phase,
		}
		// The engine died while the node's software was down: nothing else
		// sees this failure, so it writes its report here. The automatic
		// restart's streak below starts from it, so a later failure with
		// the same cause names it and a different cause writes its own.
		r.mu.Lock()
		recorder := r.recordErrorReport
		r.mu.Unlock()
		if recorder != nil {
			if errorReportID := recorder(engineExitedCode, message, true, maps.Clone(errorContext)); errorReportID != "" {
				errorContext[errorReportIDContextKey] = errorReportID
			}
		}
		tracked.err = &replicaError{
			Code:      engineExitedCode,
			Message:   message,
			Retryable: true,
			Context:   errorContext,
		}
		r.logError("an adopted replica's engine did not survive the restart of the node's software",
			"replica_id", row.InferenceServiceReplicaID, "code", engineExitedCode, "reason", message,
			"error_report_id", errorContext[errorReportIDContextKey])
		if err := store.UpdateInferenceServiceReplicaPhase(ctx, row.InferenceServiceReplicaID, phaseFailed); err != nil {
			r.logger.Error("could not persist the adopted replica's failure",
				"replica_id", row.InferenceServiceReplicaID, "error", err.Error())
		}
	}
	r.mu.Lock()
	r.trackedReplicas[row.InferenceServiceReplicaID] = tracked
	if !alive && row.Phase == PhaseReady {
		// It was serving when the node's software stopped: the node's own
		// watch starts it again, also while the control plane cannot be
		// reached (automatic_restart.go).
		streak := &restartStreak{}
		streak.rememberReport(streakCause(tracked.err.Code, tracked.err.Message),
			tracked.err.Context[errorReportIDContextKey])
		r.restartStreaks[row.InferenceServiceReplicaID] = streak
	}
	r.mu.Unlock()
}

// adoptedEnginePort recovers the engine's assigned port from the row's port
// allocations: the runtime persisted the health check's declared port as the
// container port and the assigned port as the host port on the node's
// loopback. 0 when the row carries none (the replica never reached
// CONTAINER_STARTING's persistence); the engine then answers no probe until
// the diff refreshes the real spec and the replica is re-launched.
func adoptedEnginePort(allocations []state.PortAllocation) uint32 {
	for _, allocation := range allocations {
		if allocation.HostPort != 0 {
			return uint32(allocation.HostPort) //nolint:gosec // port numbers are bounded to 16 bits by the socket APIs that produced them
		}
	}
	return 0
}

// persistPendingReplicaRow writes the replica's row as PENDING for the spec
// a revision brought: a replica the revision starts, and one it records
// without starting (stopped after machine restarts). A row that cannot be
// written is logged; the replica is still tracked in memory.
func (r *ReplicaReconciler) persistPendingReplicaRow(ctx context.Context, spec *ReplicaSpec, revision uint64) {
	if r.store == nil {
		return
	}
	now := time.Now().UTC()
	row := state.InferenceServiceReplicaRow{
		InferenceServiceReplicaID: spec.InferenceServiceReplicaID,
		InferenceServiceID:        spec.InferenceServiceID,
		SpecFingerprint:           spec.SpecFingerprint,
		DesiredStateRevision:      int64(revision), //nolint:gosec // a monotonic desired-state revision; fits int64
		GPUUUIDs:                  spec.GPU.GPUUUIDs,
		Phase:                     phasePending,
		CreatedAt:                 now,
		UpdatedAt:                 now,
	}
	if err := r.store.UpsertInferenceServiceReplica(ctx, row, nil); err != nil {
		r.logger.Error("could not persist the replica row",
			"replica_id", spec.InferenceServiceReplicaID, "error", err.Error())
	}
}

// Reconcile applies one desired state's replicas through the one diff.
func (r *ReplicaReconciler) Reconcile(ctx context.Context, desiredState *platformv1.DesiredState) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	return r.apply(ctx, desiredState, false)
}

// apply is Reconcile's diff; the caller holds applyMu. startDue is true only
// for the node's own watch (automatic_restart.go): then a replica whose
// automatic start is due is started again. A revision the control plane
// sends, or sends again after a reconnect, never starts one: the watch alone
// decides when.
func (r *ReplicaReconciler) apply(ctx context.Context, desiredState *platformv1.DesiredState, startDue bool) error {
	incomingRevision := desiredState.GetDesiredStateRevision()
	protoSpecs := desiredState.GetInferenceServiceReplicas()

	// The stale-revision guard, here and not only in the management
	// client: the client refuses an older revision before it ever calls,
	// but the startup replay and any future caller bypass it, and a
	// revision older than the newest this reconciler has applied would
	// resurrect dropped replicas and un-drop removed ones — the desired
	// state running backwards. A same-number revision is NOT refused: the
	// management stream redelivers the current revision after a reconnect,
	// and its reconcile is idempotent.
	r.mu.Lock()
	appliedRevision := r.revision
	r.mu.Unlock()
	if incomingRevision < appliedRevision {
		return nil // superseded: the newer revision is already applied
	}
	// The grace of every removal from this revision on, before any removal
	// below runs.
	r.mu.Lock()
	r.removalRequestGrace = removalRequestGraceFrom(desiredState)
	r.mu.Unlock()

	// 1. Validate every spec; collect the valid ones with their pinned
	// image references. A per-replica failure is never a revision abort.
	outcomes := make([]replicaOutcome, 0, len(protoSpecs))
	specErrors := map[string]*replicaError{}
	// The refusals of the revision applied before, each with the error
	// report it wrote: the same refusal again names that report.
	r.mu.Lock()
	previousSpecErrors := r.specErrors
	r.mu.Unlock()
	recordFailure := func(replicaID, inferenceServiceID string, err *replicaError) {
		// A replica listed twice is refused twice in this revision: the
		// second names the first's report.
		previous := specErrors[replicaID]
		if previous == nil {
			previous = previousSpecErrors[replicaID]
		}
		r.reportRefusal(replicaID, inferenceServiceID, err, previous)
		specErrors[replicaID] = err
		outcomes = append(outcomes, replicaOutcome{InferenceServiceReplicaID: replicaID, Error: err})
	}
	occurrences := map[string]int{}
	for _, protoSpec := range protoSpecs {
		occurrences[protoSpec.GetInferenceServiceReplicaId()]++
	}
	var valid []validatedSpec
	desiredIDs := map[string]bool{}
	for index, protoSpec := range protoSpecs {
		replicaID := protoSpec.GetInferenceServiceReplicaId()
		if replicaID == "" {
			replicaID = fmt.Sprintf("inference-service-replica-%d", index)
		}
		if occurrences[protoSpec.GetInferenceServiceReplicaId()] > 1 {
			recordFailure(replicaID, protoSpec.GetInferenceServiceId(), &replicaError{
				Code: specInvalidCode,
				Message: fmt.Sprintf(
					"inference_service_replica_id %q appears %d times in desired state revision %d; a replica identity is listed exactly once",
					replicaID, occurrences[protoSpec.GetInferenceServiceReplicaId()], incomingRevision),
				Retryable: false,
				Context:   map[string]string{"inference_service_replica_id": replicaID},
			})
			continue
		}
		spec, err := replicaSpecFromProtobuf(protoSpec)
		if err != nil {
			code := specInvalidCode
			var invalid *specInvalidError
			if errors.As(err, &invalid) {
				code = invalid.Code
			}
			recordFailure(replicaID, protoSpec.GetInferenceServiceId(), &replicaError{
				Code:      code,
				Message:   err.Error(),
				Retryable: false,
				Context:   map[string]string{"inference_service_replica_id": replicaID},
			})
			continue
		}
		// Container replicas need the container executor; a node without it
		// runs direct-process execution (the Docker probe did not reach the
		// container class, or EXECUTION_CLASS=direct-process is pinned) and
		// refuses every container spec with the direct-process node reason.
		if spec.DirectProcess == nil && r.containerExecutorSeam() == nil {
			recordFailure(spec.InferenceServiceReplicaID, spec.InferenceServiceID, &replicaError{
				Code:      directProcessNotSupportedCode,
				Message:   directProcessNodeMessage,
				Retryable: false,
				Context:   map[string]string{"inference_service_replica_id": spec.InferenceServiceReplicaID},
			})
			continue
		}
		// The pinned-references cross-check: every weight directory and
		// container image the replica uses must be desired in this revision.
		pinned, err := pinnedImageReferences(spec, desiredState)
		if err != nil {
			code := specInvalidCode
			var invalid *specInvalidError
			if errors.As(err, &invalid) {
				code = invalid.Code
			}
			recordFailure(spec.InferenceServiceReplicaID, spec.InferenceServiceID, &replicaError{
				Code:      code,
				Message:   err.Error(),
				Retryable: false,
				Context:   map[string]string{"inference_service_replica_id": spec.InferenceServiceReplicaID},
			})
			continue
		}
		// A deployment plan this node already holds is read now, so a replica
		// the revision leaves unchanged keeps its containers and a refused
		// plan fails before anything is stopped. A plan still being fetched
		// is read by the transition, once it is here.
		if spec.DeploymentPlan != nil {
			resolved, resolvedPinned, waiting, err := r.resolveDeploymentPlan(ctx, spec, pinned, incomingRevision)
			if err != nil {
				// Each failure keeps its own code and context: a plan the
				// subset refuses is not retried, a plan the data directory
				// cannot give back is.
				failure := &replicaError{
					Code:      reconcilerErrorCode,
					Message:   err.Error(),
					Retryable: true,
					Context:   map[string]string{"inference_service_replica_id": spec.InferenceServiceReplicaID},
				}
				var invalid *specInvalidError
				var reconciliationErr *replicaReconciliationError
				switch {
				case errors.As(err, &invalid):
					failure.Code, failure.Retryable = invalid.Code, false
				case errors.As(err, &reconciliationErr):
					failure.Code, failure.Context = reconciliationErr.Code, reconciliationErr.Context
					failure.Retryable = !nonRetryableCodes[failure.Code]
				}
				recordFailure(spec.InferenceServiceReplicaID, spec.InferenceServiceID, failure)
				continue
			}
			if waiting == "" {
				spec, pinned = resolved, resolvedPinned
			}
		}
		valid = append(valid, validatedSpec{spec: spec, pinned: pinned})
		desiredIDs[spec.InferenceServiceReplicaID] = true
	}

	// The node's maintenance: in maintenance every replica leaves the node
	// and none starts; entering it, nothing starts. The held replicas stay
	// desired and are reported STOPPED (heldReplicaStatuses).
	r.mu.Lock()
	hold := r.hold
	r.mu.Unlock()
	heldIDs := map[string]bool{}
	if hold == MaintenanceHoldStopped {
		for replicaID := range desiredIDs {
			heldIDs[replicaID] = true
		}
		desiredIDs = map[string]bool{}
		valid = nil
	}

	// 2. The diff: compute the sets under the lock, then cancel and remove
	// outside it (a transition's teardown needs the mutex, and awaiting it
	// while holding the mutex would deadlock).
	r.mu.Lock()
	replacedIDs := map[string]bool{}
	for replicaID, tracked := range r.trackedReplicas {
		if !desiredIDs[replicaID] || hold == MaintenanceHoldNoNewWork {
			// Entering maintenance, a changed spec waits: the replica keeps
			// serving as it is, and the change applies after maintenance.
			continue
		}
		if entry := validSpecByID(valid, replicaID); entry != nil && tracked.spec.SpecFingerprint != entry.spec.SpecFingerprint {
			replacedIDs[replicaID] = true
		}
	}
	removedIDs := make([]string, 0, len(r.trackedReplicas))
	for replicaID := range r.trackedReplicas {
		if !desiredIDs[replicaID] {
			removedIDs = append(removedIDs, replicaID)
		}
	}
	sort.Strings(removedIDs)
	// The replicas this revision takes off the node, snapshotted before any
	// is removed: the successor loop still asks which GPUs they held.
	leaving := map[string]*trackedReplica{}
	for _, replicaID := range append(append([]string(nil), removedIDs...), sortedKeysOf(replacedIDs)...) {
		if tracked, ok := r.trackedReplicas[replicaID]; ok {
			leaving[replicaID] = tracked
		}
	}
	// Which desired replicas actually run a transition this revision: only
	// they can claim a leaving replica as a predecessor and stop it
	// themselves; an unchanged replica runs nothing.
	transitioning := map[string]*validatedSpec{}
	// The replicas this pass starts again on the node's own account
	// (automatic_restart.go): FAILED after they were READY, still in this
	// desired state with the same spec, and their next start due.
	automaticStarts := map[string]*automaticRestartStart{}
	// The replicas this pass does not start after repeated machine restarts
	// (machine_restart_stop.go).
	stoppedAfterMachineRestarts := map[string]errorreports.MachineRestartStop{}
	now := r.clock().Now()
	for index := range valid {
		entry := &valid[index]
		replicaID := entry.spec.InferenceServiceReplicaID
		tracked, trackedExists := r.trackedReplicas[replicaID]
		if hold == MaintenanceHoldNoNewWork {
			// Entering maintenance: nothing starts, restarts or is
			// replaced; a replica not running yet is held.
			if !trackedExists {
				heldIDs[replicaID] = true
			}
			continue
		}
		if stop, stopped := r.machineRestartStopLocked(entry.spec); stopped {
			if !trackedExists {
				stoppedAfterMachineRestarts[replicaID] = stop
			}
			continue
		}
		if !trackedExists {
			transitioning[replicaID] = &validatedSpec{spec: entry.spec, pinned: entry.pinned}
			continue
		}
		if replacedIDs[replicaID] {
			transitioning[replicaID] = &validatedSpec{spec: entry.spec, pinned: entry.pinned}
			// A new spec is a new replica's story: its automatic starts
			// count from zero.
			delete(r.restartStreaks, replicaID)
		} else if r.retriesAfterFailure(tracked, incomingRevision) {
			// A newer revision retries a FAILED replica at once (Retry is a
			// newer revision). A streak it is in stays: the count of
			// automatic starts and the streak's one error report go on, so
			// an unrelated change elsewhere on the node does not reset them.
			transitioning[replicaID] = &validatedSpec{spec: entry.spec, pinned: entry.pinned}
			if r.restartStreaks[replicaID] != nil {
				automaticStarts[replicaID] = &automaticRestartStart{
					message:       "Starting again, because the control plane sent a newer desired state",
					errorReportID: r.restartStreaks[replicaID].errorReportID,
				}
			}
		} else if !startDue {
			continue
		} else if start := r.takeAutomaticRestartLocked(tracked, now); start != nil {
			transitioning[replicaID] = &validatedSpec{spec: entry.spec, pinned: entry.pinned}
			automaticStarts[replicaID] = start
		}
	}
	// A removed replica that a transitioning replica needs as a predecessor
	// keeps serving until the successor's prerequisites are ready.
	successorNeeds := map[string]bool{}
	for replicaID := range transitioning {
		entry := validSpecByID(valid, replicaID)
		if entry == nil {
			continue
		}
		for _, removedID := range removedIDs {
			if candidate, ok := r.trackedReplicas[removedID]; ok && overlaps(entry.spec, candidate.spec) {
				successorNeeds[removedID] = true
			}
		}
	}
	var toCancel []*trackedReplica
	for _, replicaID := range append(append([]string(nil), removedIDs...), sortedKeysOf(replacedIDs)...) {
		if tracked, ok := r.trackedReplicas[replicaID]; ok {
			toCancel = append(toCancel, tracked)
		}
	}
	var toRemove []*trackedReplica
	for _, replicaID := range removedIDs {
		if successorNeeds[replicaID] {
			continue
		}
		if tracked, ok := r.trackedReplicas[replicaID]; ok {
			toRemove = append(toRemove, tracked)
		}
	}
	r.mu.Unlock()

	// Cancel the obsolete transitions and await their teardown: a transition
	// left running would otherwise reach the removal for the very
	// predecessor the loop below is about to remove.
	for _, tracked := range toCancel {
		r.cancelTransition(tracked)
	}
	// The removals run side by side: each replica drains its own requests and
	// stops its own containers under its own removal lock, so the node's
	// maintenance (which removes every replica at once) takes as long as the
	// slowest replica, not their sum. Every result is kept (a failure is
	// logged and the others go on), which is a gather, not errgroup's
	// first-error cancellation.
	var removals sync.WaitGroup
	for _, tracked := range toRemove {
		reason, why := "no longer desired", ReplicaReleaseNoLongerDesired
		if heldIDs[tracked.spec.InferenceServiceReplicaID] {
			reason, why = "the inference node enters maintenance", ReplicaReleaseMaintenance
		}
		removals.Add(1)
		go func() {
			defer removals.Done()
			if err := r.removeReplica(ctx, tracked, reason, why, nil, int(r.stopTimeoutSecondsValue())); err != nil {
				r.logger.Error("could not remove a replica",
					"replica_id", tracked.spec.InferenceServiceReplicaID, "error", err.Error())
			}
		}()
	}
	removals.Wait()

	// 3. The successors and the unchanged rule. Entering maintenance,
	// nothing starts: a replica that would start is held, as one in
	// maintenance is.
	var stoppedNow []stoppedReplicaWithStop
	r.mu.Lock()
	r.heldReplicaIDs = heldIDs
	for index := range valid {
		entry := &valid[index]
		replicaID := entry.spec.InferenceServiceReplicaID
		tracked, trackedExists := r.trackedReplicas[replicaID]
		if stop, stopped := stoppedAfterMachineRestarts[replicaID]; stopped {
			// Tracked without a transition, so the observation reports it
			// and a newer revision with the same spec finds it here; its
			// FAILED phase is recorded once the lock is open.
			stoppedReplica := newTrackedReplica(entry.spec, incomingRevision, entry.pinned)
			r.trackedReplicas[replicaID] = stoppedReplica
			stoppedNow = append(stoppedNow, stoppedReplicaWithStop{tracked: stoppedReplica, stop: stop})
			r.persistPendingReplicaRow(ctx, entry.spec, incomingRevision)
			outcomes = append(outcomes, replicaOutcome{InferenceServiceReplicaID: replicaID})
			continue
		}
		if _, runsTransition := transitioning[replicaID]; !runsTransition {
			// Unchanged: the same revision received twice, or a revision
			// that did not touch this replica. The spec is refreshed in
			// place so a replica adopted from its row alone picks up the
			// exact spec this revision computed.
			if trackedExists && hold == MaintenanceHoldNoNewWork &&
				tracked.spec.SpecFingerprint != entry.spec.SpecFingerprint {
				// Entering maintenance, a changed spec is not taken in
				// place: the running replica keeps its own, and the
				// change starts as a replacement after maintenance.
				continue
			}
			if trackedExists {
				// A plan the transition read while this revision could
				// not (it was still being fetched) keeps the containers
				// the transition read: the fingerprint says it is the
				// same plan.
				keepsReadPlan := entry.spec.DeploymentPlan != nil && entry.spec.Containers == nil && tracked.spec.Containers != nil
				if !keepsReadPlan {
					tracked.spec = entry.spec
					tracked.pinnedImageReferences = entry.pinned
				}
				tracked.desiredStateRevision = incomingRevision
			}
			continue
		}
		if trackedExists {
			// A successor replaces the tracked entry; its transition was
			// cancelled above.
			tracked.transitionCancel = nil
			tracked.transitionDone = nil
		}
		successor := newTrackedReplica(entry.spec, incomingRevision, entry.pinned)
		for leavingID, leavingReplica := range leaving {
			if leavingID != replicaID && overlaps(entry.spec, leavingReplica.spec) {
				successor.predecessorIDs[leavingID] = true
			}
		}
		if trackedExists {
			// A self-replacement inherits the old materialization to stop
			// inside STOPPING_PREDECESSOR: the container runtime, or the
			// engine-process workload with its live engine.
			successor.runtime = tracked.runtime
			successor.gpuDevices = tracked.gpuDevices
			successor.directProcess = tracked.directProcess
			// A READY record being replaced keeps serving on its runtime
			// until the successor stops it in STOPPING_PREDECESSOR: the
			// route stays until then (a restart is an outage only while
			// the engine restarts). A FAILED or still-starting record
			// was not serving, and its successor keeps no route.
			successor.previousRuntimeServing = tracked.phase == PhaseReady && tracked.runtime != nil
			if start := automaticStarts[replicaID]; start != nil {
				// The automatic start begins from the FAILED record, so the
				// replica's history shows FAILED to PENDING with the reason.
				successor.automaticRestart = start
				successor.phase = tracked.phase
				successor.err = tracked.err
			}
		}
		r.persistPendingReplicaRow(ctx, entry.spec, incomingRevision)
		r.startTransition(ctx, successor)
		outcomes = append(outcomes, replicaOutcome{InferenceServiceReplicaID: replicaID})
	}
	r.outcomes = outcomes
	r.specErrors = specErrors
	if incomingRevision > r.revision {
		r.revision = incomingRevision
	}
	r.desiredState = desiredState
	r.mu.Unlock()
	for _, stopped := range stoppedNow {
		r.failStoppedAfterMachineRestarts(ctx, stopped.tracked, stopped.stop)
	}
	return nil
}

// stoppedReplicaWithStop is a replica this pass tracks without starting it,
// with the stop that keeps it from starting.
type stoppedReplicaWithStop struct {
	tracked *trackedReplica
	stop    errorreports.MachineRestartStop
}

// reportRefusal writes the error report of a replica the desired state's
// apply refused before it was tracked (a spec this node cannot run, a
// duplicate id, a weight or image the revision does not desire, a deployment
// plan it cannot read): the transition's failReplica never sees such a
// replica, and without a report the refusal reaches only the desired state
// result. The refusal's message is redacted, its context names the replica
// and its service, and the report's id rides the refusal's context, so the
// status names it.
//
// The same refusal (same replica, same code) in the next revision names the
// report the previous one wrote: the control plane resends the desired state
// on every change anywhere on the node and after every reconnect, and the
// writer coalesces repeats only inside 60 seconds. The message is not part of
// the key, because several refusals name the revision they came in. A
// refusal with another code writes a report of its own, and a replica no
// longer refused starts over.
func (r *ReplicaReconciler) reportRefusal(replicaID, inferenceServiceID string, failure, previous *replicaError) {
	failure.Message = redactSensitiveText(failure.Message)
	// The failure's context is detached from the map its creator may still
	// hold before it gains the ids, and the recorder's writer gets a map it
	// alone owns for its background work.
	refusalContext := make(map[string]string, len(failure.Context)+3)
	for key, value := range failure.Context {
		refusalContext[key] = redactSensitiveText(value)
	}
	refusalContext["inference_service_replica_id"] = replicaID
	if inferenceServiceID != "" {
		refusalContext["inference_service_id"] = inferenceServiceID
	}
	failure.Context = refusalContext
	if _, written := refusalContext[errorReportIDContextKey]; written {
		return
	}
	errorReportID := ""
	if previous != nil && previous.Code == failure.Code {
		errorReportID = previous.Context[errorReportIDContextKey]
	}
	if errorReportID == "" {
		r.mu.Lock()
		recorder := r.recordErrorReport
		r.mu.Unlock()
		if recorder == nil {
			return
		}
		errorReportID = recorder(failure.Code, failure.Message, failure.Retryable, maps.Clone(refusalContext))
		r.logError("the desired state's replica was refused",
			"replica_id", replicaID, "code", failure.Code, "reason", failure.Message,
			"error_report_id", errorReportID)
	}
	if errorReportID != "" {
		refusalContext[errorReportIDContextKey] = errorReportID
	}
}

func validSpecByID(valid []validatedSpec, replicaID string) *validatedSpec {
	for index := range valid {
		if valid[index].spec.InferenceServiceReplicaID == replicaID {
			return &valid[index]
		}
	}
	return nil
}

// validatedSpec is one validated spec with its pinned image references.
type validatedSpec struct {
	spec   *ReplicaSpec
	pinned map[string]string
}

func sortedKeysOf(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// retriesAfterFailure reports whether an unchanged spec must still be tried
// again: a FAILED replica is retried by a newer revision and by nothing
// else — re-sending the revision that failed changes nothing about the node.
func (r *ReplicaReconciler) retriesAfterFailure(tracked *trackedReplica, revision uint64) bool {
	return tracked.phase == phaseFailed && revision > tracked.desiredStateRevision
}

// allocatePort picks the next port for one direct-process replica's engine
// and records it on the tracked replica inside the same critical section,
// so two transitions launching at the same moment can never pick the same
// port: the scan and the record are one operation under the reconciler
// mutex. Port allocation starts at 19317 (the diagnostics port is 19316;
// the engine ports follow it). The port a replaced engine held is free by
// the time this runs — STOPPING_PREDECESSOR stopped that process before
// CONTAINER_STARTING began, and a stop that failed failed the transition
// before it ever got here.
func (r *ReplicaReconciler) allocatePort(tracked *trackedReplica) uint32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	highest := uint32(19316)
	for _, candidate := range r.trackedReplicas {
		if candidate.port > highest {
			highest = candidate.port
		}
	}
	tracked.port = highest + 1
	return tracked.port
}

// lastOutcomes returns the last reconcile pass's per-replica results.
func (r *ReplicaReconciler) lastOutcomes() []replicaOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]replicaOutcome(nil), r.outcomes...)
}

// Observe produces the current status of every tracked replica — one walk
// over the one tracked map, both execution paths.
func (r *ReplicaReconciler) Observe() []StatusObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.observeDetailedLocked(context.Background()).Replicas
}

// armDemotion records one queued demotion, arming the join's channel if
// this is the first pending one. The caller holds the reconciler mutex.
func (r *ReplicaReconciler) armDemotion() {
	r.demotionsPending++
	if r.demotionDrained == nil {
		r.demotionDrained = make(chan struct{})
	}
}

// completeDemotion records one applied demotion, closing the join's
// channel when nothing is pending anymore.
func (r *ReplicaReconciler) completeDemotion() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.demotionsPending--
	if r.demotionsPending <= 0 && r.demotionDrained != nil {
		close(r.demotionDrained)
		r.demotionDrained = nil
	}
}

// WaitForDemotions awaits every demotion the last observation queued:
// the FAILED row, the error report, and the event have landed when it
// returns. A caller that acted on the observed phase once polled the
// observation for the application to arrive; the join replaces the poll
// with the completion the reconciler owns.
func (r *ReplicaReconciler) WaitForDemotions(ctx context.Context) error {
	r.mu.Lock()
	drained := r.demotionDrained
	r.mu.Unlock()
	if drained == nil {
		return nil // nothing pending: every demotion has landed
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for the queued demotions to land: %w", ctx.Err())
	}
}

// replicaDemotion is one READY replica's demotion, applied after the
// observation releases the reconciler mutex.
type replicaDemotion struct {
	tracked        *trackedReplica
	code, message  string
	failureContext map[string]string
}

// queueDemotion records one demotion on its tracked replica and queues it
// exactly once: the goroutine that applies it runs after the mutex
// releases, and an overlapping observation once re-derived the same
// terminal failure and queued it again — duplicate FAILED rows and events
// for one fact. The flag is cleared when the application lands, so a
// LATER demotion (a second, distinct failure after a re-ready) still
// queues.
func (r *ReplicaReconciler) queueDemotion(demotions *[]*replicaDemotion, tracked *trackedReplica, demotion *replicaDemotion) {
	if tracked.demotionQueued {
		return
	}
	tracked.demotionQueued = true
	*demotions = append(*demotions, demotion)
}

// transitionFinished reports whether the tracked replica's transition has
// ended (none was started, or the goroutine closed its done channel).
func transitionFinished(tracked *trackedReplica) bool {
	if tracked.transitionDone == nil {
		return true
	}
	select {
	case <-tracked.transitionDone:
		return true
	default:
		return false
	}
}

// ContainerRuntimeExecutor is the workload runtime executor seam: the one
// interface the transition engine and the observation half drive a replica's
// workload through, whichever way the workload starts. There are two
// implementations — the Docker lifecycle over containers.Executor
// (ContainerExecutorAdapter) and the supervised engine process over
// engines.Executor (directProcessExecutorAdapter) — and there are not two
// reconciliation designs behind them, only one phase machine.
//
// The name keeps the contract's own word: the contract fixes
// CONTAINER_STARTING as the name of the "the workload is starting" phase for
// both paths, and this seam is the executor half of that same vocabulary, so
// a replica's launch step and the executor that performs it stay one concept
// under one name. A rename to a workload-first spelling would be the more
// literal name for two implementations, but the GPU-host e2e harness names
// this type and sits outside this package, and the no-alias rule forbids
// leaving two names for one seam — so the name stays, documented here.
type ContainerRuntimeExecutor interface {
	// Start creates the workload — the network and containers for a
	// container replica, the engine process for a direct-process replica —
	// and returns the runtime carrying its port allocations.
	Start(ctx context.Context, spec *ReplicaSpec, revision uint64) (*ContainerRuntime, error)
	// Stop stops the workload with the given grace period before the
	// runtime kills it (the engine executor applies its own bounded
	// SIGTERM→SIGKILL escalation).
	Stop(ctx context.Context, runtime *ContainerRuntime, timeoutSeconds float64) error
	// Remove tears down the workload (the containers and network; a process
	// owns nothing beyond its own handle).
	Remove(ctx context.Context, runtime *ContainerRuntime) error
	// Inspect returns the workload's state in the contract's container-state
	// names (the engine process's alive/exited state for a direct-process
	// replica); health is left UNSPECIFIED, because the host-side probe
	// belongs to the reconciler.
	Inspect(ctx context.Context, runtime *ContainerRuntime) ([]ContainerStatusObservation, error)
	// MissingImages returns the pinned references the daemon does not hold,
	// checked before anything is stopped so a missing image never takes down
	// the replica that is still serving. Empty for a direct-process
	// workload, which is why that path never enters IMAGE_PULLING.
	MissingImages(ctx context.Context, pinnedReferences map[string]string) ([]string, error)
	// PullMissingImage pulls one pinned reference the daemon has lost,
	// reporting the same layer progress the model image loop reports, and
	// confirms the daemon holds the image afterwards.
	PullMissingImage(ctx context.Context, pinnedReference string, reportStatus func(string)) error
	// InspectPortAllocations returns the published loopback ports per
	// container name, read back from Docker: the health probe needs to know
	// which container each port belongs to.
	InspectPortAllocations(ctx context.Context, runtime *ContainerRuntime) (map[string][]PortAllocationBoundary, error)
	// ReadContainerLogs returns one container's log lines written at or
	// after the unix nanosecond, each tagged with the stream it arrived on,
	// truncated to the log window so an engine that logs without bound
	// cannot make the log-phase marker matcher hold an unbounded slice. The
	// cursor is sub-second so a follower's next read starts at the exact
	// moment its previous read began — a whole-second cursor would re-serve
	// every line written in the second a read started.
	ReadContainerLogs(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]containers.LogLine, error)
	// ReadContainerLogTail returns one container's newest lineCount log
	// lines, each tagged with the stream it arrived on, truncated to the log
	// window: the end of the log, however long the container ran, which is
	// what a failure's evidence quotes.
	ReadContainerLogTail(ctx context.Context, containerID string, lineCount int) ([]containers.LogLine, error)
	// ContainerEvents returns the container runtime's own events for one
	// container in a closed window, also after the container was removed.
	ContainerEvents(ctx context.Context, containerID string, since, until time.Time) ([]containers.RuntimeEvent, error)
	// ListOwnedContainers returns every container (running or not) carrying
	// this inference node's ownership label.
	ListOwnedContainers(ctx context.Context) ([]containers.OwnedContainer, error)
	// ListOwnedNetworks returns every network carrying this inference node's
	// ownership label.
	ListOwnedNetworks(ctx context.Context) ([]containers.OwnedNetwork, error)
}

// ContainerRuntime is the running materialization (the boundary type): the
// network and containers a container replica started, or the one port
// allocation carrying a direct-process replica's engine port.
type ContainerRuntime struct {
	NetworkID       string
	Containers      []containerRecordBoundary
	PortAllocations []PortAllocationBoundary
}

// containerRecordBoundary is one observed container record at the
// engine-boundary shape the reconciler consumes.
type containerRecordBoundary struct {
	ContainerName string
	ContainerID   string
	StartOrder    int
}

// PortAllocationBoundary is one published port allocation at the
// engine-boundary shape the reconciler consumes.
type PortAllocationBoundary struct {
	ContainerPort int
	HostPort      int
	HostAddress   string
	Protocol      string
	Exposure      string
}

// ContainerStatusObservation — the canonical type lives in observation.go
// beside the other observation shapes.

// modelWeightsRootOrUnset keeps an unset root the zero value it always was
// (the bare tests that never launch an engine leave it unset).
// holdNothingOrUnset is the directory hold, or one that holds nothing when
// none is wired.
func holdNothingOrUnset(hold func() (release func())) func() (release func()) {
	if hold == nil {
		return func() (release func()) { return func() {} }
	}
	return hold
}

func modelWeightsRootOrUnset(root func() string) func() string {
	if root == nil {
		return func() string { return "" }
	}
	return root
}

// MaintenanceHold is what the node's maintenance allows the replicas.
type MaintenanceHold int

const (
	// MaintenanceHoldNone means the node accepts work.
	MaintenanceHoldNone MaintenanceHold = iota
	// MaintenanceHoldNoNewWork means the node is entering maintenance. Running
	// replicas keep serving; nothing starts, restarts or is replaced.
	MaintenanceHoldNoNewWork
	// MaintenanceHoldStopped means the node is in maintenance. Every replica is
	// stopped and reported STOPPED, and stays desired.
	MaintenanceHoldStopped
)

// maintenanceStatusMessage is the status of a desired replica the node holds
// stopped or does not start for its maintenance.
const maintenanceStatusMessage = "Stopped for the inference node's maintenance; it starts again when maintenance ends"

// HoldForMaintenance records the node's maintenance hold at once, without
// applying it: the caller orders its holds (the maintenance controller sets
// them under its own lock), and the last one set is the one every apply uses.
func (r *ReplicaReconciler) HoldForMaintenance(hold MaintenanceHold) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hold = hold
}

// ApplyMaintenanceHold applies the hold in force to the replicas and returns
// once it is applied: Stopped, once every replica is stopped; None, once the
// desired replicas' starts are under way. Two applies run one after the
// other, and each uses the hold in force when it begins, so the last hold set
// is the last one applied whatever order the callers reach this in.
func (r *ReplicaReconciler) ApplyMaintenanceHold(ctx context.Context) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	r.mu.Lock()
	desiredState := r.desiredState
	r.mu.Unlock()
	if desiredState == nil {
		return nil
	}
	if err := r.apply(ctx, desiredState, false); err != nil {
		return err
	}
	// A removal cut short by ctx returns quietly (the next apply retries it);
	// the caller that set the deadline (a machine shutdown) learns that the
	// stop did not finish.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("the replicas were not all stopped in time: %w", err)
	}
	return nil
}

// ReplicaReleaseReason says why a replica's workload is released, so what
// ends with it (its job) can say why.
type ReplicaReleaseReason string

// The reasons a replica is released.
const (
	// ReplicaReleaseNoLongerDesired: the desired state no longer lists it.
	ReplicaReleaseNoLongerDesired ReplicaReleaseReason = "no-longer-desired"
	// ReplicaReleaseReplaced: a successor replaces it.
	ReplicaReleaseReplaced ReplicaReleaseReason = "replaced"
	// ReplicaReleaseMaintenance: the node entered maintenance; the replica
	// stays desired and starts again when maintenance ends.
	ReplicaReleaseMaintenance ReplicaReleaseReason = "maintenance"
)

// SetBeforeReplicaRelease attaches a function that runs before a replica's
// workload is released (stopped and removed), with the replica's id and why,
// and returns before the release begins. A replica job ends its container
// here: it is attached to the replica's network, which cannot be removed
// while a container uses it.
func (r *ReplicaReconciler) SetBeforeReplicaRelease(beforeRelease func(inferenceServiceReplicaID string, why ReplicaReleaseReason)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.beforeRelease = beforeRelease
}

// SetReplicaRequestDrain attaches the drain every removal runs between
// STOPPING and the release of the workload: the inference API tunnel's, in
// production.
func (r *ReplicaReconciler) SetReplicaRequestDrain(drain ReplicaRequestDrain) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drainRequests = drain
}
