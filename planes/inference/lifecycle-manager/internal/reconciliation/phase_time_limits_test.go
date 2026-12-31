package reconciliation

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// scriptedReplicaClock advances time only when the code under test sleeps,
// so tests script time by hand and never really sleep.
type scriptedReplicaClock struct {
	monotonic float64
	sleeps    []float64
	now       time.Time
}

func (c *scriptedReplicaClock) Monotonic() float64 { return c.monotonic }

func (c *scriptedReplicaClock) Now() time.Time { return c.now }

func (c *scriptedReplicaClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.sleeps = append(c.sleeps, d.Seconds())
	c.monotonic += d.Seconds()
	return nil
}

func TestPhaseTimeLimitDefaults(t *testing.T) {
	// The exact defaults.
	if defaultPhaseTimeLimitSeconds[phaseDependenciesLoading] != nil {
		t.Fatal("DEPENDENCIES_LOADING should be unbounded (downloads take hours)")
	}
	if defaultPhaseTimeLimitSeconds[phaseDependenciesBlocked] != nil {
		t.Fatal("DEPENDENCIES_BLOCKED should be unbounded (a hold resolves only by an operator's or the control plane's action)")
	}
	if defaultPhaseTimeLimitSeconds[phaseImagePulling] != nil {
		t.Fatal("IMAGE_PULLING should be unbounded (pulls take hours)")
	}
	if _, listed := defaultPhaseTimeLimitSeconds[phaseWaitingForGPUs]; !listed || defaultPhaseTimeLimitSeconds[phaseWaitingForGPUs] != nil {
		t.Fatal("WAITING_FOR_GPUS should be listed and unbounded (it lasts as long as the bounded transition holding the GPUs)")
	}
	if phaseTimeLimitSeconds(phaseWaitingForGPUs, nil, nil, nil, nil) != nil {
		t.Fatal("WAITING_FOR_GPUS resolved to a limit; a waiting replica must not fail for another replica's slow start")
	}
	if got := *defaultPhaseTimeLimitSeconds[phaseStoppingPredecessor]; got != 30.0 {
		t.Fatalf("STOPPING_PREDECESSOR = %f, want 30", got)
	}
	if got := *defaultPhaseTimeLimitSeconds[phaseContainerStarting]; got != 120.0 {
		t.Fatalf("CONTAINER_STARTING = %f, want 120", got)
	}
	if got := *defaultPhaseTimeLimitSeconds[phaseModelLoading]; got != 1800.0 {
		t.Fatalf("MODEL_LOADING = %f, want 1800", got)
	}
	if got := *defaultPhaseTimeLimitSeconds[phaseModelStarting]; got != 600.0 {
		t.Fatalf("MODEL_STARTING = %f, want 600", got)
	}
}

func TestPhaseTimeLimitDrainingUsesGpuDrainTimeout(t *testing.T) {
	drain := &gpuDrainPolicy{TimeoutSeconds: 45}
	if got := *phaseTimeLimitSeconds(phaseDrainingVRAM, nil, drain, nil, nil); got != 45 {
		t.Fatalf("DRAINING_VRAM = %f, want the drain timeout 45", got)
	}
	// No policy: unbounded.
	if got := phaseTimeLimitSeconds(phaseDrainingVRAM, nil, nil, nil, nil); got != nil {
		t.Fatalf("DRAINING_VRAM without a policy = %v, want nil", got)
	}
}

// TestEveryEngineUsesTheNodeDefaults pins the table as it stands: no
// engine has a measured load or start the defaults cut short, so every
// engine — the container engines, a direct-process replica's empty one,
// and an engine the table has never heard of — resolves to the defaults.
func TestEveryEngineUsesTheNodeDefaults(t *testing.T) {
	if len(enginePhaseTimeLimitSeconds) != 0 {
		t.Fatalf("enginePhaseTimeLimitSeconds = %v, want empty until an engine's measured timings earn it an entry", enginePhaseTimeLimitSeconds)
	}
	for _, engine := range []string{"vllm", "sglang", "", "___probe___engine"} {
		engineLimits := enginePhaseTimeLimits(enginePhaseTimeLimitSeconds, engine)
		for phase, want := range defaultPhaseTimeLimitSeconds {
			got := phaseTimeLimitSecondsFor(engineLimits, phase)
			if (got == nil) != (want == nil) || (got != nil && *got != *want) {
				t.Fatalf("engine %q phase %s = %v, want the default %v", engine, phase, got, want)
			}
		}
	}
}

// TestAnEngineEntryResolvesByTheMarkerEngineName: an engine's own limit
// replaces the default for the phases it names — matched the way the
// log-phase markers match, by the marker's runtime.engine lower-cased —
// and every phase it does not name keeps the default. Another engine is
// untouched.
func TestAnEngineEntryResolvesByTheMarkerEngineName(t *testing.T) {
	table := map[string]map[string]*float64{
		"vllm": {phaseModelLoading: float64PtrValue(3600), phaseImagePulling: float64PtrValue(900), phaseStoppingPredecessor: nil},
	}
	vllm := enginePhaseTimeLimits(table, "vLLM")
	if got := *phaseTimeLimitSeconds(phaseModelLoading, vllm, nil, nil, nil); got != 3600 {
		t.Fatalf("vLLM MODEL_LOADING = %f, want the engine's 3600", got)
	}
	if got := *phaseTimeLimitSeconds(phaseImagePulling, vllm, nil, nil, nil); got != 900 {
		t.Fatalf("vLLM IMAGE_PULLING = %f, want the engine's 900 in place of the unbounded default", got)
	}
	if got := phaseTimeLimitSeconds(phaseStoppingPredecessor, vllm, nil, nil, nil); got != nil {
		t.Fatalf("vLLM STOPPING_PREDECESSOR = %v, want unbounded (the entry's present nil)", *got)
	}
	if got := *phaseTimeLimitSeconds(phaseModelStarting, vllm, nil, nil, nil); got != 600 {
		t.Fatalf("vllm MODEL_STARTING = %f, want the default 600 (the entry does not name it)", got)
	}
	for _, engine := range []string{"sglang", ""} {
		if got := *phaseTimeLimitSeconds(phaseModelLoading, enginePhaseTimeLimits(table, engine), nil, nil, nil); got != 1800 {
			t.Fatalf("engine %q MODEL_LOADING = %f, want the default 1800", engine, got)
		}
	}
}

// TestAPlanCarriesItsMarkerEngineToThePhaseTimer: the engine a plan's
// marker names rides the container execution, which is what the phase
// timer and the container start timeout key their limits by.
func TestAPlanCarriesItsMarkerEngineToThePhaseTimer(t *testing.T) {
	execution, err := containersFromDeploymentPlan(t.Context(), planTestSpec(), []byte(planTestCompose), planTestMarker)
	if err != nil {
		t.Fatalf("containersFromDeploymentPlan() error = %v", err)
	}
	spec := planTestSpec()
	spec.Containers = execution
	if got := specEngine(spec); got != "vllm" {
		t.Fatalf("specEngine() = %q, want the marker's vllm", got)
	}
	if got := specEngine(planTestSpec()); got != "" {
		t.Fatalf("specEngine() before the plan is read = %q, want empty (the node defaults)", got)
	}
}

func TestPhaseTimeLimitUnboundedPhases(t *testing.T) {
	for _, phase := range []string{
		PhaseUnspecified, phasePending, PhaseReady, phaseStopping, phaseStopped, phaseFailed,
	} {
		if got := phaseTimeLimitSeconds(phase, nil, nil, nil, nil); got != nil {
			t.Fatalf("%s = %v, want nil (unbounded)", phase, got)
		}
	}
}

func TestModelStartingFlooredAtHealthCheckBudget(t *testing.T) {
	containers := []ContainerSpec{
		{Name: "engine", healthCheck: &healthCheck{
			StartPeriodSeconds: 30, Retries: 3, IntervalSeconds: 5, TimeoutSeconds: 2,
		}},
	}
	// The budget is start period + retries * (interval + timeout) with the
	// effective values: 30 + 3 * (5 + 2) = 51.
	budget := healthCheckBudgetSeconds(containers)
	if budget != 51 {
		t.Fatalf("budget = %f, want 51 (30 + 3*(5+2))", budget)
	}
	// The default MODEL_STARTING limit is 600s: the budget 51 does not lower it.
	if got := *phaseTimeLimitSeconds(phaseModelStarting, nil, nil, containers, nil); got != 600 {
		t.Fatalf("limit = %f, want 600 (the budget 51 does not lower it)", got)
	}
	// A shorter engine limit (20s) is floored at the budget (51s): a limit
	// shorter than the probe's budget would fail the replica on a clock.
	short := map[string]*float64{phaseModelStarting: float64PtrValue(20)}
	if got := *phaseTimeLimitSeconds(phaseModelStarting, short, nil, containers, nil); got != 51 {
		t.Fatalf("limit = %f, want 51 (floored at the health check budget)", got)
	}
}

func TestDirectProcessModelLoadingIsFlooredAtTheEngineHealthBudget(t *testing.T) {
	// A direct-process replica holds its health wait in MODEL_LOADING (it
	// has no log-phase markers, so MODEL_STARTING never happens), so that
	// phase's limit is floored at the engine's own health check budget —
	// the same rule the container path applies to MODEL_STARTING.
	engineHealth := &healthCheck{StartPeriodSeconds: 30, Retries: 3, IntervalSeconds: 5, TimeoutSeconds: 2}
	if budget := engineHealthCheckBudgetSeconds(engineHealth); budget != 51 {
		t.Fatalf("budget = %f, want 51 (30 + 3*(5+2))", budget)
	}
	// The default MODEL_LOADING limit is 1800s: the budget 51 does not lower it.
	if got := *phaseTimeLimitSeconds(phaseModelLoading, nil, nil, nil, engineHealth); got != 1800 {
		t.Fatalf("limit = %f, want 1800 (the budget 51 does not lower it)", got)
	}
	// A shorter engine limit (20s) is floored at the budget (51s).
	short := map[string]*float64{phaseModelLoading: float64PtrValue(20)}
	if got := *phaseTimeLimitSeconds(phaseModelLoading, short, nil, nil, engineHealth); got != 51 {
		t.Fatalf("limit = %f, want 51 (floored at the engine health budget)", got)
	}
	// A container replica's MODEL_LOADING is untouched by the engine floor.
	if got := *phaseTimeLimitSeconds(phaseModelLoading, short, nil, nil, nil); got != 20 {
		t.Fatalf("limit = %f, want 20 (no engine health check, no floor)", got)
	}
	// No health check at all contributes no budget.
	if got := engineHealthCheckBudgetSeconds(nil); got != 0 {
		t.Fatalf("budget = %f, want 0", got)
	}
}

func TestPhaseTimerCheckFailsOnExpiry(t *testing.T) {
	clock := &scriptedReplicaClock{}
	timer := newPhaseTimer(clock, "replica-1", "", nil, nil, nil)
	timer.engineLimits = map[string]*float64{phaseModelStarting: float64PtrValue(5)}
	if timer.Phase() != "" {
		t.Fatalf("phase before Enter = %q, want empty", timer.Phase())
	}
	timer.Enter(phaseModelStarting)
	// Within the limit: no error.
	if err := timer.Check(); err != nil {
		t.Fatalf("Check() = %v, want nil within the limit", err)
	}
	// Advance past the limit.
	clock.monotonic = 5.1
	err := timer.Check()
	if err == nil {
		t.Fatal("Check() passed after the limit expired")
	}
	var expired *replicaReconciliationError
	ok := errors.As(err, &expired)
	if !ok || expired.Code != phaseTimeLimitExceededCode {
		t.Fatalf("error = %+v, want a *replicaReconciliationError with the phase-time-limit code", err)
	}
	if !strings.Contains(expired.Message, "stayed in INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING") {
		t.Fatalf("message = %q, want the phase named", expired.Message)
	}
	if !strings.Contains(expired.Message, "past its 5s limit") {
		t.Fatalf("message = %q, want the limit", expired.Message)
	}
	if !strings.Contains(expired.Message, "nothing was rolled back") {
		t.Fatalf("message = %q, want the no-rollback clause", expired.Message)
	}
	if expired.Context["inference_service_replica_id"] != "replica-1" {
		t.Fatalf("context = %v, want the replica id", expired.Context)
	}
	if expired.Context["phase"] != phaseModelStarting {
		t.Fatalf("context = %v, want the phase", expired.Context)
	}
	if expired.Context["elapsed_seconds"] != "5.1" {
		t.Fatalf("context = %v, want elapsed_seconds 5.1", expired.Context)
	}
	if expired.Context["limit_seconds"] != "5.0" {
		t.Fatalf("context = %v, want limit_seconds 5.0", expired.Context)
	}
}

func TestPhaseTimerUnboundedNeverFails(t *testing.T) {
	// DEPENDENCIES_LOADING is unbounded: the timer never fails it.
	timer := newPhaseTimer(&scriptedReplicaClock{}, "r", "", nil, nil, nil)
	timer.Enter(phaseDependenciesLoading)
	if got := timer.limitSeconds(); got != nil {
		t.Fatalf("limit = %v, want nil", got)
	}
	if err := timer.Check(); err != nil {
		t.Fatalf("Check() = %v, want nil (unbounded)", err)
	}
}

func TestPhaseTimerBeforeEnterNeverFails(t *testing.T) {
	timer := newPhaseTimer(&scriptedReplicaClock{}, "r", "", nil, nil, nil)
	if err := timer.Check(); err != nil {
		t.Fatalf("Check() before Enter = %v, want nil", err)
	}
}

func TestPhaseTimerEnterRestartsTheClock(t *testing.T) {
	clock := &scriptedReplicaClock{}
	timer := newPhaseTimer(clock, "r", "", nil, nil, nil)
	timer.engineLimits = map[string]*float64{phaseModelLoading: float64PtrValue(10)}
	clock.monotonic = 8
	timer.Enter(phaseModelLoading)
	clock.monotonic = 12
	// 4s in the new phase, not 12: Enter restarted the clock.
	if got := timer.elapsedSeconds(); got != 4 {
		t.Fatalf("elapsed = %f, want 4", got)
	}
	if err := timer.Check(); err != nil {
		t.Fatalf("Check() = %v, want nil (4s of a 10s limit)", err)
	}
}

func TestReplicaReconciliationErrorReturnsTheWholeReason(t *testing.T) {
	err := &replicaReconciliationError{
		Code:    "some-code",
		Message: "the complete reason",
		Context: map[string]string{"k": "v"},
	}
	if err.Error() != "the complete reason" {
		t.Fatalf("Error() = %q, want the message, never only the code", err.Error())
	}
}

func TestSystemReplicaClock(t *testing.T) {
	clock := systemReplicaClock{}
	first := clock.Monotonic()
	if err := clock.Sleep(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("Sleep() = %v, want nil", err)
	}
	if clock.Monotonic() <= first {
		t.Fatal("Monotonic() did not advance across a sleep")
	}
	if clock.Now().IsZero() {
		t.Fatal("Now() returned the zero time")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := clock.Sleep(cancelled, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("Sleep() on a cancelled context = %v, want context.Canceled", err)
	}
}

// An expired phase names what it was still waiting for: the Cause line and
// last_status carry the replica's last status line, and the message carries
// no generic advice.
func TestPhaseTimerExpiryNamesWhatThePhaseWaitedFor(t *testing.T) {
	clock := &scriptedReplicaClock{}
	timer := newPhaseTimer(clock, "replica-1", "", nil, nil, nil)
	timer.engineLimits = map[string]*float64{phaseModelLoading: float64PtrValue(5)}
	timer.lastStatus = func() string { return "Loading model weights: engine: loading" }
	timer.Enter(phaseModelLoading)
	clock.monotonic = 6
	var expired *replicaReconciliationError
	if !errors.As(timer.Check(), &expired) {
		t.Fatal("Check() passed after the limit expired")
	}
	if !strings.HasSuffix(expired.Message, "\nCause: still at: Loading model weights: engine: loading") {
		t.Fatalf("message = %q, want the last status as the cause", expired.Message)
	}
	assertNoGenericAdvice(t, expired.Message)
	if expired.Context[knownerrors.LastStatus] != phaseModelLoading+": Loading model weights: engine: loading" {
		t.Fatalf("last_status = %q", expired.Context[knownerrors.LastStatus])
	}

	timer.lastStatus = func() string { return "" }
	if !errors.As(timer.Check(), &expired) || !strings.HasSuffix(expired.Message, "\nCause: no progress was reported in this phase") {
		t.Fatalf("message = %q, want that the phase reported nothing", expired.Message)
	}
}

func TestContainerModelLoadingIsFlooredAtTheHealthCheckBudget(t *testing.T) {
	// An engine allowed an hour to start (VLLM_ENGINE_READY_TIMEOUT_S 3600) may
	// load its weights longer than the 1800 s default: the node's clock must
	// not cut a start the engine itself still allows.
	containers := []ContainerSpec{{Name: "engine", healthCheck: &healthCheck{
		StartPeriodSeconds: 3630, Retries: 6, IntervalSeconds: 10, TimeoutSeconds: 5,
	}}}
	// 3630 + 6 * (10 + 5) = 3720.
	if got := *phaseTimeLimitSeconds(phaseModelLoading, nil, nil, containers, nil); got != 3720 {
		t.Fatalf("limit = %f, want 3720 (floored at the health check budget)", got)
	}
	// A budget below the default leaves the default.
	containers[0].healthCheck.StartPeriodSeconds = 630
	if got := *phaseTimeLimitSeconds(phaseModelLoading, nil, nil, containers, nil); got != 1800 {
		t.Fatalf("limit = %f, want 1800 (the budget 720 does not lower it)", got)
	}
}
