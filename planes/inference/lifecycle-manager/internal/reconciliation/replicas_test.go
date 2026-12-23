package reconciliation

import (
	"context"
	"errors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/discovery"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"google.golang.org/protobuf/types/known/durationpb"
)

// fakeEngineExecutor simulates one engine process for the reconciler tests.
type fakeEngineExecutor struct {
	mu          sync.Mutex
	running     bool
	exitCode    *int
	launchPort  uint32
	launchArgs  []string
	launchModel string
	launchEnv   map[string]string
	launchGPUs  []string
	// launchError, when set, is the error Launch answers with: the launch
	// that fails after the process exists (or at its discovery).
	launchError error
	stopped     bool
	// stopError, when set, is the error Stop answers with: the engine
	// that cannot be stopped.
	stopError error
	// stopGrace, when a Stop call arrives, records the grace it was
	// asked for: the operator's stop-grace setting must reach the engine
	// stop the way it reaches the container stop.
	stopGrace *float64
	// stopGate, when set, is the door Stop waits behind: close it (or
	// cancel through stopContext) to let the stop finish. stopEntered
	// closes the moment Stop is parked, so a test can reorder the world
	// while the stop is in flight.
	stopGate    chan struct{}
	stopEntered chan struct{}
}

func (f *fakeEngineExecutor) Launch(ctx context.Context, args []string, port uint32, model string, env map[string]string, gpus []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = true
	f.launchPort = port
	f.launchArgs = args
	f.launchModel = model
	f.launchEnv = env
	f.launchGPUs = gpus
	f.exitCode = nil
	return f.launchError
}

func (f *fakeEngineExecutor) launchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.launchArgs)
}

func (f *fakeEngineExecutor) Running() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

func (f *fakeEngineExecutor) ExitCode() *int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exitCode
}

func (f *fakeEngineExecutor) Stderr() string { return "" }

// FollowOutput answers as an adopted engine does: this fake captures no
// output. The follow's own tests drive a capturing fake.
func (f *fakeEngineExecutor) RecentOutput() ([]engines.OutputLine, error) {
	return nil, engines.ErrOutputNotCaptured
}

func (f *fakeEngineExecutor) FollowOutput(int) ([]string, *engines.OutputSubscription, error) {
	return nil, nil, engines.ErrOutputNotCaptured
}

func (f *fakeEngineExecutor) CommandLine() string { return "fake-engine" }
func (f *fakeEngineExecutor) StartTicks() int64   { return 0 }

func (f *fakeEngineExecutor) PID() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return 12345
}

func (f *fakeEngineExecutor) Stop(ctx context.Context, timeoutSeconds float64) error {
	f.mu.Lock()
	gate, entered := f.stopGate, f.stopEntered
	grace := timeoutSeconds
	f.stopGrace = &grace
	f.mu.Unlock()
	if entered != nil {
		select {
		case <-entered:
		default:
			close(entered)
		}
	}
	if gate != nil {
		<-gate
	}
	// The context bounds the wait, the real executor's own rule: a
	// cancelled stop returns the cancellation before the escalation.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopError != nil {
		return f.stopError
	}
	f.running = false
	f.stopped = true
	code := 0
	f.exitCode = &code
	return nil
}

// crash marks the engine as dead (for the failure observation test).
func (f *fakeEngineExecutor) crash(exitCode int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = false
	f.exitCode = &exitCode
}

// launchRecord is one fake engine's launch parameters, read under its lock.
type launchRecord struct {
	port  uint32
	args  []string
	model string
	env   map[string]string
	gpus  []string
}

func (f *fakeEngineExecutor) launch() launchRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return launchRecord{port: f.launchPort, args: f.launchArgs, model: f.launchModel, env: f.launchEnv, gpus: f.launchGPUs}
}

func (f *fakeEngineExecutor) wasStopped() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopped
}

// fastDirectProcessSpec is the shared direct-process spec with a health
// check whose wait is fast enough for a unit test: a 50 ms interval, no
// start period, three retries. The spec keeps the GPU request (the machine
// resolves it against the wired hardware sample); tests that want the
// no-drain launch strip it with withoutGPUs.
func fastDirectProcessSpec(engine platformv1.InferenceEngine) *platformv1.InferenceServiceReplicaSpec {
	spec := directProcessSpec(engine)
	health := spec.GetDirectProcess().HealthCheck
	health.Interval = durationpb.New(50 * time.Millisecond)
	health.Timeout = durationpb.New(1 * time.Second)
	health.StartPeriod = durationpb.New(0)
	health.Retries = 3
	return spec
}

// withoutGPUs strips the GPU request, so the transition skips GPU resolution
// and DRAINING_VRAM and records exactly DEPENDENCIES_LOADING →
// CONTAINER_STARTING → MODEL_LOADING → READY.
func withoutGPUs(spec *platformv1.InferenceServiceReplicaSpec) *platformv1.InferenceServiceReplicaSpec {
	spec.Gpu.DeviceIds = nil
	return spec
}

func desiredStateWithReplica(revision uint64, replicas ...*platformv1.InferenceServiceReplicaSpec) *platformv1.DesiredState {
	return &platformv1.DesiredState{
		DesiredStateRevision: revision,
		// The spec mounts onprem-ai/model-a; the pinned-references
		// cross-check refuses a replica whose weights are not desired in
		// the same revision, so the fixture desires them.
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		InferenceServiceReplicas: replicas,
	}
}

// newDirectProcessReconciler builds a reconciler with the fake engine
// executor, a scripted host-side probe, and (when withGPUs) the hardware
// sample the GPU resolution and the drain read. It returns the reconciler,
// the executor, and the probe.
func newDirectProcessReconciler(withGPUs bool) (*ReplicaReconciler, *fakeEngineExecutor, *fakeHealthProbe) {
	executor := &fakeEngineExecutor{}
	probe := scriptedProbe(false, "GET http://127.0.0.1:19317/health failed")
	reconcilerDeps := ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/data/model-weights" },
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			return executor
		},
		HealthProbe:                   probe,
		TransitionPollIntervalSeconds: 0.01,
	}
	if withGPUs {
		reconcilerDeps.HardwareSample = readyHardwareSample(100)
	}
	reconciler := NewReplicaReconciler(reconcilerDeps)
	return reconciler, executor, probe
}

func TestReconcilerLaunchesADirectProcessReplica(t *testing.T) {
	reconciler, executor, _ := newDirectProcessReconciler(true)

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	if err := reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	// The transition launches the engine asynchronously: the launch is the
	// CONTAINER_STARTING step.
	testwait.Eventually(t, executor.Running, "the engine launch")
	launch := executor.launch()
	if launch.port == 0 {
		t.Fatal("the engine was launched without a port")
	}
	if !strings.Contains(launch.model, "onprem-ai/model-a") {
		t.Fatalf("model path = %q, want the resolved weight directory", launch.model)
	}
	if len(launch.args) != 4 {
		t.Fatalf("args = %v", launch.args)
	}
	if launch.env["VLLM_USE_V1"] != "1" {
		t.Fatalf("environment = %v", launch.env)
	}
	if len(launch.gpus) != 1 || launch.gpus[0] != "GPU-abc" {
		t.Fatalf("gpus = %v", launch.gpus)
	}

	// The outcome is clean.
	outcomes := reconciler.lastOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error != nil {
		t.Fatalf("outcomes = %+v, want one clean launch", outcomes)
	}
}

func TestReconcilerObservesLoadingThenReady(t *testing.T) {
	reconciler, executor, probe := newDirectProcessReconciler(true)

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))

	// Before the health probe passes the replica sits in MODEL_LOADING —
	// there are no log-phase markers on this path, so MODEL_STARTING never
	// happens — waiting on the engine's health check.
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseModelLoading &&
			strings.Contains(statuses[0].StatusMessage, "Waiting for health checks")
	}, "the replica to wait in MODEL_LOADING")
	statuses := reconciler.Observe()
	if statuses[0].ProgressPercent != 60 {
		t.Fatalf("progress = %d, want 60 for MODEL_LOADING", statuses[0].ProgressPercent)
	}

	// The engine's health check starts answering: READY, no progress and no
	// status line (the phase says it), and the status carries the assigned port.
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")
	statuses = reconciler.Observe()
	if statuses[0].ProgressPercent != 0 {
		t.Fatalf("progress = %d, want 0 (a running model reports no progress)", statuses[0].ProgressPercent)
	}
	if statuses[0].StatusMessage != "" {
		t.Fatalf("message = %q, want no line (the phase says Running)", statuses[0].StatusMessage)
	}
	if statuses[0].Port == 0 {
		t.Fatal("the status carries no port")
	}
	if !executor.Running() {
		t.Fatal("the engine is not running")
	}
}

func TestReconcilerObservesACrashedEngineAsFailed(t *testing.T) {
	reconciler, executor, _ := newDirectProcessReconciler(true)

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, executor.Running, "the engine launch")

	// The engine crashes while its health check is awaited: the wait sees
	// the dead process and fails the replica with the exit code in the
	// reason, the complete evidence instead of a health-check timeout.
	executor.crash(137)
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseFailed && statuses[0].Error != nil
	}, "the replica to fail with the engine's exit code")
	statuses := reconciler.Observe()
	if !strings.Contains(statuses[0].StatusMessage, "Failed: ") {
		t.Fatalf("message = %q, want the Failed: prefix", statuses[0].StatusMessage)
	}
	if !strings.Contains(statuses[0].StatusMessage, "137") {
		t.Fatalf("message = %q, want the exit code", statuses[0].StatusMessage)
	}
	if statuses[0].Error == nil || statuses[0].Error.Code != engineExitedCode {
		t.Fatalf("error = %+v, want the engine-exited code", statuses[0].Error)
	}
	if statuses[0].ProgressPercent != 0 {
		t.Fatalf("progress = %d, want 0 for FAILED", statuses[0].ProgressPercent)
	}
}

func TestDirectProcessReplicaRecordsTheEventSequence(t *testing.T) {
	executor := &fakeEngineExecutor{}
	probe := scriptedProbe(false, "GET http://127.0.0.1:19317/health failed")
	sink := &capturingEventSink{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/data/model-weights" },
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			return executor
		},
		HealthProbe:                   probe,
		RecordEventSink:               sink.record,
		TransitionPollIntervalSeconds: 0.01,
	})
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")

	// No GPUs: the sequence is exactly the decision's — no IMAGE_PULLING
	// (no images), no STOPPING_PREDECESSOR (nothing held the GPUs), no
	// DRAINING_VRAM (no GPUs), no MODEL_STARTING (no markers).
	spec := withoutGPUs(fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER))
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")

	events := sink.eventsOf("replica-1")
	want := []string{phaseDependenciesLoading, phaseContainerStarting, phaseModelLoading, PhaseReady}
	if len(events) != len(want) {
		t.Fatalf("events = %+v, want the four phase-changed events %+v", events, want)
	}
	for index, event := range events {
		if event.Kind != eventKindPhaseChanged {
			t.Fatalf("event %d kind = %q, want %q", index, event.Kind, eventKindPhaseChanged)
		}
		if event.PhaseTo == nil || *event.PhaseTo != want[index] {
			t.Fatalf("event %d phase_to = %v, want %q", index, event.PhaseTo, want[index])
		}
	}
	// PENDING never appears as an event phase_to: the row is written with
	// PENDING directly by the diff, and the first event carries it as its
	// phase_from.
	if events[0].PhaseFrom == nil || *events[0].PhaseFrom != phasePending {
		t.Fatalf("first event phase_from = %v, want PENDING", events[0].PhaseFrom)
	}
}

// A dependency wait where every unready dependency is FAILED moves the
// replica to DEPENDENCIES_BLOCKED -- the phase that says the wait is stuck,
// not working -- and back to DEPENDENCIES_LOADING the moment one dependency
// starts moving again. The blocked event's message carries the failed
// dependency's complete reason, so an operator reading the replica alone
// learns why nothing is downloading; and the phase moves on the verdict's
// change, never per poll, so a standing verdict emits no second event.
func TestADependencyWaitBlockedByFailedArtifactsSaysSoInThePhase(t *testing.T) {
	executor := &fakeEngineExecutor{}
	probe := scriptedProbe(false, "GET http://127.0.0.1:19317/health failed")
	holdMessage := "Model downloads are on hold: the control plane has model signature " +
		"verification turned on (MODEL_STORAGE_VERIFY_SIGNATURES), but the settings it " +
		"requires are not configured there"
	source := &scriptedReadinessSource{rounds: []ArtifactReadiness{
		{ // The only dependency is FAILED with its complete reason: blocked.
			ModelWeightDirectories: map[string]string{"onprem-ai/model-a": "RESOURCE_PHASE_FAILED"},
			ModelWeightMessages:    map[string]string{"onprem-ai/model-a": holdMessage},
		},
		{ // Still blocked on the next poll: no second event while the verdict stands.
			ModelWeightDirectories: map[string]string{"onprem-ai/model-a": "RESOURCE_PHASE_FAILED"},
			ModelWeightMessages:    map[string]string{"onprem-ai/model-a": holdMessage},
		},
		{ // The dependency moves again: back to DEPENDENCIES_LOADING.
			ModelWeightDirectories: map[string]string{"onprem-ai/model-a": "RESOURCE_PHASE_IN_PROGRESS"},
			ModelWeightMessages:    map[string]string{"onprem-ai/model-a": "downloading, 40%"},
		},
		{ // Ready: the wait ends and the transition proceeds.
			ModelWeightDirectories: map[string]string{"onprem-ai/model-a": "RESOURCE_PHASE_READY"},
		},
	}}
	sink := &capturingEventSink{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/data/model-weights" },
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			return executor
		},
		HealthProbe:                   probe,
		ArtifactReadiness:             source.readiness,
		RecordEventSink:               sink.record,
		TransitionPollIntervalSeconds: 0.01,
	})
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")

	spec := withoutGPUs(fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER))
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")

	events := sink.eventsOf("replica-1")
	want := []string{
		phaseDependenciesLoading,
		phaseDependenciesBlocked,
		phaseDependenciesLoading,
		phaseContainerStarting,
		phaseModelLoading,
		PhaseReady,
	}
	if len(events) != len(want) {
		t.Fatalf("events = %+v, want the six phase-changed events %+v", events, want)
	}
	for index, event := range events {
		if event.Kind != eventKindPhaseChanged {
			t.Fatalf("event %d kind = %q, want %q", index, event.Kind, eventKindPhaseChanged)
		}
		if event.PhaseTo == nil || *event.PhaseTo != want[index] {
			t.Fatalf("event %d phase_to = %v, want %q", index, event.PhaseTo, want[index])
		}
	}
	// The blocked event carries the waiting line with the failed
	// dependency's complete reason, so the event alone tells the operator
	// why nothing is downloading.
	blockedEvent := events[1]
	if !strings.Contains(blockedEvent.Message, "Waiting for model weights: 0 of 1 ready") ||
		!strings.Contains(blockedEvent.Message, holdMessage) {
		t.Fatalf("blocked event message = %q, want the waiting line with the hold reason", blockedEvent.Message)
	}
}

func TestReadyDirectProcessReplicaIsDemotedWhenTheEngineExits(t *testing.T) {
	reconciler, executor, probe := newDirectProcessReconciler(true)
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")

	// The engine dies after READY: the engine-exited demotion fails the
	// replica with the exit code in the reason, mirroring the container-exit
	// demotion.
	executor.crash(137)
	statuses := reconciler.Observe()
	if len(statuses) != 1 || statuses[0].Phase != phaseFailed {
		t.Fatalf("statuses = %+v, want the FAILED demotion", statuses)
	}
	if !strings.Contains(statuses[0].StatusMessage, "Failed: the engine exited with code 137") {
		t.Fatalf("message = %q, want the exit code in the reason", statuses[0].StatusMessage)
	}
	// The demotion is applied outside the observer's lock: the error lands
	// on the replica right after.
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Error != nil && statuses[0].Error.Code == engineExitedCode
	}, "the engine-exited failure to land")
}

func TestReadyDirectProcessReplicaIsDemotedAfterConsecutiveProbeFailures(t *testing.T) {
	reconciler, _, probe := newDirectProcessReconciler(true)
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")

	// The engine keeps running but stops answering its health check: the
	// probe overlay demotes after the health check's three retries, the same
	// streak rule the container overlay applies.
	flipProbe(probe, false, "GET http://127.0.0.1:19317/health failed")
	for observation := 1; observation <= 3; observation++ {
		statuses := reconciler.Observe()
		if observation < 3 {
			if statuses[0].Phase != PhaseReady {
				t.Fatalf("observation %d phase = %q, want READY (the streak has not reached the retries)", observation, statuses[0].Phase)
			}
			continue
		}
		if statuses[0].Phase != phaseFailed {
			t.Fatalf("observation %d phase = %q, want the FAILED demotion", observation, statuses[0].Phase)
		}
		if !strings.Contains(statuses[0].StatusMessage, "failed 3 health checks in a row") {
			t.Fatalf("message = %q, want the streak in the reason", statuses[0].StatusMessage)
		}
		if !strings.Contains(statuses[0].StatusMessage, "health failed") {
			t.Fatalf("message = %q, want the last probe detail", statuses[0].StatusMessage)
		}
	}
}

func TestReconcilerRemovesAReplicaTheRevisionDrops(t *testing.T) {
	reconciler, executor, probe := newDirectProcessReconciler(true)
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, executor.Running, "the engine launch")

	// Revision 2 drops the replica: the engine stops.
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(2))
	if executor.Running() {
		t.Fatal("the engine is still running after removal")
	}
	if !executor.wasStopped() {
		t.Fatal("the engine was not stopped cleanly")
	}
	if len(reconciler.Observe()) != 0 {
		t.Fatal("the removed replica is still observed")
	}
}

// TestTheOperatorsStopGraceReachesTheEngineStop pins the defect this
// change fixes: the direct-process adapter's Stop ignored the seam's stop
// grace entirely, so an operator's stop-grace setting had an effect on the
// container path and none on the engine-process path — the same knob,
// silently different behavior per execution mode. The grace now reaches
// the engine stop, the container path's counterpart.
func TestTheOperatorsStopGraceReachesTheEngineStop(t *testing.T) {
	executor := &fakeEngineExecutor{}
	adapter := newDirectProcessExecutorAdapter(executor, "replica-grace", "llama-server", 19317, func() string { return "/mw" }, nil)

	if err := adapter.Stop(context.Background(), &ContainerRuntime{}, 37.5); err != nil {
		t.Fatalf("the adapter's Stop failed: %v", err)
	}
	executor.mu.Lock()
	grace := executor.stopGrace
	executor.mu.Unlock()
	if grace == nil || *grace != 37.5 {
		t.Fatalf("the engine stop's grace = %v, want the operator's 37.5 reaching the engine process the way it reaches a container", grace)
	}
}

// TestACancelledEngineStopCutsTheWaitNotTheEscalation pin's the context's
// half: a stop cancelled mid-grace once ran the full SIGTERM-to-SIGKILL
// escalation regardless (the seam's context reached the adapter and went
// no further). The engine executor's wait observes the context now: the
// SIGTERM stands, the SIGKILL never runs, and the cancellation is
// returned for the caller to classify — the removal's cancelled-context
// guard treats it as a rollback and retries later with the handle still
// in hand.
func TestACancelledEngineStopCutsTheWaitNotTheEscalation(t *testing.T) {
	executor := &fakeEngineExecutor{}
	adapter := newDirectProcessExecutorAdapter(executor, "replica-cancel", "llama-server", 19317, func() string { return "/mw" }, nil)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	err := adapter.Stop(cancelled, &ContainerRuntime{}, 5)
	if err == nil {
		t.Fatal("a cancelled engine stop returned nil; the cancellation must be returned for the caller to classify")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled stop's error = %v, want the context cancellation", err)
	}
}

// TestADiscoveryRefusalsEvidenceReachesTheLaunchFailuresContext pins the
// evidence ride: a launch that fails at its discovery carries what the
// node probed and what came back into the failure's context, so the error
// report an operator reads beside the refusal names the probes that
// explain it, never the refusal alone.
func TestADiscoveryRefusalsEvidenceReachesTheLaunchFailuresContext(t *testing.T) {
	executor := &fakeEngineExecutor{launchError: &discovery.RefusedError{
		Refusal: errors.New("could not find the llama-server engine: the llama-server command is not on PATH"),
		Evidence: []probeevidence.Evidence{
			{Probe: "locate llama-server on this machine's PATH", Output: "", Error: "not found"},
		},
	}}
	adapter := newDirectProcessExecutorAdapter(executor, "replica-evidence", "llama-server", 19317, func() string { return "/mw" }, nil)
	spec := &ReplicaSpec{
		InferenceServiceReplicaID: "replica-evidence",
		InferenceServiceID:        "service-1",
		DirectProcess:             &directProcessExecution{Engine: "INFERENCE_ENGINE_LLAMA_SERVER"},
	}

	_, err := adapter.Start(context.Background(), spec, 1)
	var reconciliationErr *replicaReconciliationError
	if !errors.As(err, &reconciliationErr) {
		t.Fatalf("the adapter's Start error = %v, want the launch failure it wraps", err)
	}
	wantContext := map[string]string{
		"inference_service_replica_id": "replica-evidence",
		"engine":                       "INFERENCE_ENGINE_LLAMA_SERVER",
		"port":                         "19317",
		"probe_evidence_1":             "locate llama-server on this machine's PATH:  (error: not found)",
	}
	for key, value := range wantContext {
		if reconciliationErr.Context[key] != value {
			t.Errorf("the launch failure's context[%q] = %q, want %q", key, reconciliationErr.Context[key], value)
		}
	}
	if len(reconciliationErr.Context) != len(wantContext) {
		t.Errorf("the launch failure's context = %v, want exactly %q", reconciliationErr.Context, wantContext)
	}
}

// TestACancelledRemovalLeavesThePredecessorUnfailed pins the defect this
// change fixes: a newer revision cancelling a successor transition mid-stop
// once terminally FAILED the predecessor being stopped — a spurious error
// report beside the successor's own INTERRUPTED record, two contradictory
// stories about one rollback. The cancelled removal now leaves the
// predecessor's row and handles for the next revision's retry, unfailed.
func TestACancelledRemovalLeavesThePredecessorUnfailed(t *testing.T) {
	executor := &fakeEngineExecutor{stopError: errors.New("could not stop the engine")}
	probe := scriptedProbe(false, "GET http://127.0.0.1:19317/health failed")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/data/model-weights" },
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			return executor
		},
		HealthProbe:                   probe,
		HardwareSample:                readyHardwareSample(100),
		TransitionPollIntervalSeconds: 0.01,
	})
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")
	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, executor.Running, "the first engine launch")

	// The tracked replica, stopped through a context a newer revision has
	// already cancelled: the rollback shape.
	reconciler.mu.Lock()
	tracked := reconciler.trackedReplicas[spec.InferenceServiceReplicaId]
	reconciler.mu.Unlock()
	if tracked == nil || tracked.runtime == nil {
		t.Fatal("the launched replica has no runtime to stop")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	if err := reconciler.removeReplica(cancelled, tracked, "replaced by a successor", ReplicaReleaseReplaced, nil, 1); err != nil {
		t.Fatalf("removeReplica() = %v, want nil (a cancelled removal is a rollback, not an error)", err)
	}
	reconciler.mu.Lock()
	phase, failure := tracked.phase, tracked.err
	_, stillTracked := reconciler.trackedReplicas[spec.InferenceServiceReplicaId]
	reconciler.mu.Unlock()
	if phase == phaseFailed || failure != nil {
		t.Fatalf("the predecessor's phase/err = %q/%+v after a cancelled removal; a rollback must not fail the replica it was stopping", phase, failure)
	}
	if !stillTracked {
		t.Fatal("the cancelled removal deleted the tracked entry; the row and handle must stay for the next revision's retry")
	}
}

// TestAReplicaReAddedMidRemovalSurvivesTheRemovalsDeletes pins the defect
// this change fixes: removeReplica's final map deletes ran unconditionally,
// so a concurrent Reconcile that re-added the replica during the removal's
// unlocked Docker work had its successor entry, row, and lock keys
// destroyed while its transition goroutine kept running — invisible to
// observation, to future diffs, and to GPU admission. The deletes
// re-verify under the mutex that the entry is still the one they removed.
func TestAReplicaReAddedMidRemovalSurvivesTheRemovalsDeletes(t *testing.T) {
	executor := &fakeEngineExecutor{
		stopGate:    make(chan struct{}),
		stopEntered: make(chan struct{}),
	}
	probe := scriptedProbe(false, "GET http://127.0.0.1:19317/health failed")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/data/model-weights" },
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			return executor
		},
		HealthProbe:                   probe,
		HardwareSample:                readyHardwareSample(100),
		TransitionPollIntervalSeconds: 0.01,
	})
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")
	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	replicaID := spec.InferenceServiceReplicaId
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, executor.Running, "the first engine launch")
	reconciler.mu.Lock()
	original := reconciler.trackedReplicas[replicaID]
	reconciler.mu.Unlock()
	if original == nil || original.runtime == nil {
		t.Fatal("the launched replica has no runtime to stop")
	}

	// The removal runs with the stop parked behind the gate; while it is
	// parked, a concurrent pass re-adds the replica (a successor entry in
	// the tracked map, the shape Reconcile's replace path builds).
	removalDone := make(chan error, 1)
	go func() {
		removalDone <- reconciler.removeReplica(context.Background(), original, "replaced by a successor", ReplicaReleaseReplaced, nil, 30)
	}()
	<-executor.stopEntered // the removal is now inside its unlocked stop
	successor := *original
	successor.transitionID = "successor-attempt"
	reconciler.mu.Lock()
	reconciler.trackedReplicas[replicaID] = &successor
	reconciler.mu.Unlock()
	close(executor.stopGate)
	if err := <-removalDone; err != nil {
		t.Fatalf("removeReplica() = %v, want nil", err)
	}

	// The successor entry survived: the re-verified deletes saw that the
	// tracked entry is no longer the one they were removing.
	reconciler.mu.Lock()
	current, stillTracked := reconciler.trackedReplicas[replicaID]
	_, hasRemovalLock := reconciler.removalLocks[replicaID]
	// The transition lock key is whatever the spec's resources own (this
	// fixture's GPU, not the bare replica identity): the invariant is that
	// the removal deletes NO key while a successor entry is live.
	transitionKeysBefore := make([]string, 0, len(reconciler.transitionLocks))
	for key := range reconciler.transitionLocks {
		transitionKeysBefore = append(transitionKeysBefore, key)
	}
	reconciler.mu.Unlock()
	sort.Strings(transitionKeysBefore)
	if len(transitionKeysBefore) == 0 {
		t.Fatal("the fixture produced no transition lock keys to protect; the test needs a spec whose transition ran")
	}
	if !stillTracked || current != &successor {
		t.Fatalf("the re-added successor entry = %+v (stillTracked=%v); the removal's deletes must not destroy it", current, stillTracked)
	}
	if !hasRemovalLock {
		t.Fatal("the re-added successor lost its removal lock to the removal's deletes; every later removal of it would race")
	}
	for _, key := range transitionKeysBefore {
		reconciler.mu.Lock()
		_, kept := reconciler.transitionLocks[key]
		reconciler.mu.Unlock()
		if !kept {
			t.Fatalf("the transition lock key %q was deleted under a live successor entry; every later transition of it would race", key)
		}
	}
}

func TestReconcilerReplacesOnFingerprintChange(t *testing.T) {
	executor1 := &fakeEngineExecutor{}
	current := executor1
	probe := scriptedProbe(false, "GET http://127.0.0.1:19317/health failed")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/data/model-weights" },
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			return current
		},
		HealthProbe:                   probe,
		HardwareSample:                readyHardwareSample(100),
		TransitionPollIntervalSeconds: 0.01,
	})
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, executor1.Running, "the first engine launch")

	// The fingerprint changes (a different arg): the successor stops the old
	// engine inside STOPPING_PREDECESSOR — after the dependencies, keeping
	// the row — and then launches the new one.
	changed := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	changed.GetDirectProcess().Args = []string{"--model", "model-b", "--port", "8080"}
	executor2 := &fakeEngineExecutor{}
	current = executor2
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(2, changed))

	testwait.Eventually(t, func() bool {
		return !executor1.Running() && executor2.Running()
	}, "the old engine to stop and the new one to launch")
	if !executor1.wasStopped() {
		t.Fatal("the old engine was not stopped, leaked")
	}
}

func TestReconcilerAllocatesDistinctPorts(t *testing.T) {
	reconciler, _, probe := newDirectProcessReconciler(false)
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")

	specA := withoutGPUs(fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER))
	specA.InferenceServiceReplicaId = "replica-a"
	specB := withoutGPUs(fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER))
	specB.InferenceServiceReplicaId = "replica-b"

	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, specA, specB))

	// Two replicas: two distinct ports, recorded under the reconciler mutex
	// so two concurrent launches can never pick the same one.
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 2 &&
			statuses[0].Port != 0 && statuses[1].Port != 0 &&
			statuses[0].Phase == PhaseReady && statuses[1].Phase == PhaseReady
	}, "both replicas to launch with ports")
	statuses := reconciler.Observe()
	if statuses[0].Port == statuses[1].Port {
		t.Fatalf("both replicas got port %d", statuses[0].Port)
	}
}

func TestReconcilerDoesNotRetryAFailedReplicaOnTheSameRevision(t *testing.T) {
	executor := &fakeEngineExecutor{}
	current := executor
	launches := 0
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/data/model-weights" },
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			launches++
			return current
		},
		HealthProbe:                   scriptedProbe(false, "GET http://127.0.0.1:19317/health failed"),
		HardwareSample:                readyHardwareSample(100),
		TransitionPollIntervalSeconds: 0.01,
	})

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(5, spec))
	testwait.Eventually(t, executor.Running, "the engine launch")

	// The engine crashes and the failure lands on the replica.
	executor.crash(137)
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseFailed && statuses[0].Error != nil
	}, "the replica to fail")

	// The SAME revision arrives again: the failure is NOT retried — no
	// transition starts, so the factory is never even asked for an executor.
	askedBeforeTheSameRevision := launches
	current = &fakeEngineExecutor{}
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(5, spec))
	if launches != askedBeforeTheSameRevision {
		t.Fatalf("the same revision started %d transitions for a FAILED replica; want none", launches-askedBeforeTheSameRevision)
	}
	if current.Running() {
		t.Fatal("the same revision retried a FAILED replica; want no retry")
	}

	// A NEWER revision retries the failure.
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(6, spec))
	testwait.Eventually(t, current.Running, "a newer revision to retry the FAILED replica")
}

func TestReconcilerDoesNotRestartAReadyReplica(t *testing.T) {
	executor := &fakeEngineExecutor{}
	current := executor
	launches := 0
	probe := scriptedProbe(false, "GET http://127.0.0.1:19317/health failed")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/data/model-weights" },
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			launches++
			return current
		},
		HealthProbe:                   probe,
		HardwareSample:                readyHardwareSample(100),
		TransitionPollIntervalSeconds: 0.01,
	})
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")

	// The same revision arrives again: the READY replica is not restarted —
	// no transition starts, so the factory is never asked for an executor.
	askedBeforeTheSameRevision := launches
	current = &fakeEngineExecutor{}
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	if launches != askedBeforeTheSameRevision {
		t.Fatalf("the same revision started %d transitions for a READY replica; want none", launches-askedBeforeTheSameRevision)
	}
	if current.Running() {
		t.Fatal("the same revision restarted a READY replica; want no restart")
	}
	// The original executor is still the one running.
	if !executor.Running() {
		t.Fatal("the original executor was stopped by a no-op reconcile")
	}
}

// recordingStateStore captures the persistence calls for verification.
type recordingStateStore struct {
	upserts       []string
	enginePIDs    []int
	updates       map[string]string
	deletes       []string
	runtimeWrites []string
}

func newRecordingStateStore() *recordingStateStore {
	return &recordingStateStore{updates: map[string]string{}}
}

func (s *recordingStateStore) UpsertInferenceServiceReplica(ctx context.Context, row state.InferenceServiceReplicaRow, ports []state.PortAllocation) error {
	s.upserts = append(s.upserts, row.InferenceServiceReplicaID+":"+row.Phase)
	s.enginePIDs = append(s.enginePIDs, row.EnginePID)
	return nil
}
func (s *recordingStateStore) UpdateInferenceServiceReplicaPhase(ctx context.Context, replicaID, phase string) error {
	s.updates[replicaID] = phase
	return nil
}
func (s *recordingStateStore) DeleteInferenceServiceReplica(ctx context.Context, replicaID string) error {
	s.deletes = append(s.deletes, replicaID)
	return nil
}
func (s *recordingStateStore) ListInferenceServiceReplicas(ctx context.Context) ([]state.InferenceServiceReplicaRow, error) {
	return nil, nil
}
func (s *recordingStateStore) SetInferenceServiceReplicaRuntime(ctx context.Context, replicaID string, networkID *string, portAllocations []state.PortAllocation) error {
	s.runtimeWrites = append(s.runtimeWrites, replicaID)
	return nil
}
func (s *recordingStateStore) UpsertInferenceServiceReplicaContainer(ctx context.Context, replicaID, containerName, containerID string, startOrder int) error {
	return nil
}
func (s *recordingStateStore) DeleteInferenceServiceReplicaContainer(ctx context.Context, replicaID, containerName string) error {
	return nil
}
func (s *recordingStateStore) ListInferenceServiceReplicaContainers(ctx context.Context, replicaID string) ([]state.InferenceServiceReplicaContainerRow, error) {
	return nil, nil
}

func TestReconcilerPersistsReplicaLifecycle(t *testing.T) {
	store := newRecordingStateStore()
	probe := scriptedProbe(false, "GET http://127.0.0.1:19317/health failed")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/data/model-weights" },
		Store:            store,
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			return &fakeEngineExecutor{}
		},
		HealthProbe:                   probe,
		HardwareSample:                readyHardwareSample(100),
		TransitionPollIntervalSeconds: 0.01,
	})
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))

	// The diff upserts the row PENDING (never an event), and the
	// CONTAINER_STARTING persistence writes the engine process id onto it —
	// the handle restart adoption re-attaches by.
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")
	if len(store.upserts) != 2 ||
		store.upserts[0] != "replica-1:"+phasePending ||
		store.upserts[1] != "replica-1:"+phaseContainerStarting {
		t.Fatalf("upserts = %v, want PENDING from the diff then CONTAINER_STARTING with the pid", store.upserts)
	}
	if store.enginePIDs[1] != 12345 {
		t.Fatalf("engine pids = %v, want the launched engine's pid on the second upsert", store.enginePIDs)
	}
	if store.updates["replica-1"] != PhaseReady {
		t.Fatalf("updates = %v, want READY", store.updates)
	}

	// Removal → delete.
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(2))
	if len(store.deletes) != 1 || store.deletes[0] != "replica-1" {
		t.Fatalf("deletes = %v, want replica-1", store.deletes)
	}
}

// capturingEventSink records every event the machine emits, for the
// event-sequence assertions.
type capturingEventSink struct {
	mu     sync.Mutex
	events []ReplicaEvent
}

func (s *capturingEventSink) record(ctx context.Context, event ReplicaEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return nil
}

func (s *capturingEventSink) eventsOf(replicaID string) []ReplicaEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []ReplicaEvent
	for _, event := range s.events {
		if event.InferenceServiceReplicaID == replicaID {
			result = append(result, event)
		}
	}
	return result
}

// TestReconcileRefusesARevisionOlderThanTheAppliedOne pins the review
// finding: the stale-revision guard lived only in the management client,
// so the startup replay (and any future caller) could apply an older
// revision on top of a newer one — resurrecting dropped replicas and
// un-dropping removed ones, the desired state running backwards. The
// guard is at Reconcile's own top now.
func TestReconcileRefusesARevisionOlderThanTheAppliedOne(t *testing.T) {
	executor := &fakeEngineExecutor{}
	probe := scriptedProbe(true, "200 OK")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/data/model-weights" },
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			return executor
		},
		HealthProbe:                   probe,
		HardwareSample:                readyHardwareSample(100),
		TransitionPollIntervalSeconds: 0.01,
	})
	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)

	// Revision 5 applies and reaches READY.
	if err := reconciler.Reconcile(context.Background(), desiredStateWithReplica(5, spec)); err != nil {
		t.Fatalf("Reconcile(5) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "revision 5 to reach READY")
	launchesAtReady := executor.launchCount()

	// Revision 3 — older — is refused whole: the replica list is untouched
	// (no resurrection of dropped work, no second transition), and no new
	// launch happens for a revision that was never applied.
	if err := reconciler.Reconcile(context.Background(), desiredStateWithReplica(3, spec)); err != nil {
		t.Fatalf("Reconcile(3) error = %v, want nil (a superseded revision is a no-op, not an error)", err)
	}
	if launches := executor.launchCount(); launches != launchesAtReady {
		t.Fatalf("the superseded revision launched %d engine(s) beyond the %d revision 5 made; an older revision must not act at all", launches-launchesAtReady, launchesAtReady)
	}
	// The same revision redelivering (a reconnect) is NOT refused, and a
	// same-fingerprint redelivery launches nothing new either.
	if err := reconciler.Reconcile(context.Background(), desiredStateWithReplica(5, spec)); err != nil {
		t.Fatalf("Reconcile(5) again error = %v, want nil (a redelivered current revision reconciles)", err)
	}
	if launches := executor.launchCount(); launches != launchesAtReady {
		t.Fatalf("the redelivered current revision launched %d engine(s) beyond the baseline; a same-fingerprint redelivery is a no-op", launches-launchesAtReady)
	}
}
