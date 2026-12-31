// The clock, the one reconciliation error, and the phase time limits: the
// defaults table, the per-engine table, the DRAINING_VRAM→gpu_drain.timeout
// rule, the MODEL_STARTING floor at the health-check budget, and the phaseTimer
// with the exact expiry message. A phase-time limit only fails a phase, never
// advances one.

package reconciliation

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// phaseTimeLimitExceededCode is the time-limit reason code.
const phaseTimeLimitExceededCode = "inference-service-replica-phase-time-limit-exceeded"

// replicaReconciliationError is the one error every step of the replica loop
// returns when it refuses to go on: GPU allocation, VRAM drain, health
// probes, log-phase markers, and phase time limits all fail the same way -- a
// stable code, the complete sanitized reason, and bounded context. One type
// keeps the caller's error handling honest: the code, not the type, says
// what happened.
type replicaReconciliationError struct {
	Code    string
	Message string
	Context map[string]string
}

// Error returns the whole reason, never only the code.
func (e *replicaReconciliationError) Error() string { return e.Message }

// replicaClock is the clock every waiting step of the replica loop reads:
// dependency polling, VRAM drain, health probes, log-phase markers, and phase
// time limits all take one, so unit tests advance time by hand and never
// sleep. Sleeps happen through this interface and nowhere else in the
// replica loop.
type replicaClock interface {
	// Monotonic returns seconds on a monotonic scale; only differences are
	// meaningful.
	Monotonic() float64
	// Now returns wall-clock time for timestamps that reach the control plane.
	Now() time.Time
	// Sleep waits for the duration, or fails when the context is cancelled.
	Sleep(ctx context.Context, d time.Duration) error
}

// systemReplicaClock is the production clock.
type systemReplicaClock struct{}

// systemReplicaClockEpoch is when this process's monotonic scale starts.
var systemReplicaClockEpoch = time.Now()

// Monotonic returns seconds since the process started.
func (systemReplicaClock) Monotonic() float64 {
	return time.Since(systemReplicaClockEpoch).Seconds()
}

// Now returns the wall-clock time, timezone-aware.
func (systemReplicaClock) Now() time.Time { return time.Now().UTC() }

// Sleep waits for the duration or fails when the context is cancelled.
func (systemReplicaClock) Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// secondsDuration converts float seconds to a Duration.
func secondsDuration(seconds float64) time.Duration {
	return time.Duration(seconds * float64(time.Second))
}

// defaultPhaseTimeLimitSeconds is the exact defaults table, pinned by tests.
// None (nil) is deliberate for DEPENDENCIES_LOADING, DEPENDENCIES_BLOCKED, and
// IMAGE_PULLING: downloads and image pulls can take hours and report their own
// progress, so bounding them here would fail work that is going fine; and a
// blocked wait resolves only by an operator's or the control plane's action,
// so a limit would fail the replica for waiting on someone else.
// WAITING_FOR_GPUS is unbounded too: it lasts exactly as long as the
// transition that holds the GPUs, and that transition is bounded by its own
// phase limits; a limit here would fail this replica for another one's slow
// start.
var defaultPhaseTimeLimitSeconds = map[string]*float64{
	phaseDependenciesLoading: nil,
	phaseDependenciesBlocked: nil,
	phaseImagePulling:        nil,
	phaseWaitingForGPUs:      nil,
	phaseStoppingPredecessor: float64PtrValue(30.0),
	phaseContainerStarting:   float64PtrValue(120.0),
	phaseModelLoading:        float64PtrValue(1800.0),
	phaseModelStarting:       float64PtrValue(600.0),
}

// enginePhaseTimeLimitSeconds are the phase time limits, per engine, that
// differ from the node defaults, keyed the way engineLogPhaseMarkers is: the
// deployment plan's runtime.engine, lower-cased. A phase an engine's entry
// does not name keeps the default; a present nil makes the phase unbounded.
//
// Every engine uses the node defaults: the model loads measured for the
// catalog's engines finish in seconds to a few minutes, well inside them.
// An engine earns an entry here only with a measured load or start that
// the defaults cut short, never an estimate. Read-only at run time: a
// replica's timer holds its engine's entry, so nothing swaps the table
// under a running transition.
var enginePhaseTimeLimitSeconds = map[string]map[string]*float64{}

// enginePhaseTimeLimits is one engine's entry in a per-engine table, nil
// for an engine without one. An empty engine — a direct-process replica,
// or a plan whose marker names none — has no entry and gets the defaults.
func enginePhaseTimeLimits(table map[string]map[string]*float64, engine string) map[string]*float64 {
	return table[strings.ToLower(engine)]
}

// phaseTimeLimitSecondsFor is one phase's limit under an engine's entry,
// before the floors: the entry's own limit (a present nil is unbounded),
// else the node default.
func phaseTimeLimitSecondsFor(engineLimits map[string]*float64, phase string) *float64 {
	if limit, ok := engineLimits[phase]; ok {
		return limit
	}
	return defaultPhaseTimeLimitSeconds[phase]
}

// phaseTimeLimitSeconds resolves the limit for one phase: the engine's own
// limit (engineLimits, its entry in enginePhaseTimeLimitSeconds), else the
// node default. DRAINING_VRAM's limit is the drain
// policy's timeout. MODEL_LOADING and MODEL_STARTING are floored at the
// containers' own health check budget (healthCheckBudgetSeconds, probes.go):
// an engine's own start deadline sets that budget (engineStartDeadlines), so a
// start the engine allows is not cut by the node's clock. The direct-process
// MODEL_LOADING — which holds the engine's health wait, because that path
// has no log-phase markers and never enters MODEL_STARTING — is floored at the
// engine's own budget (engineHealthCheckBudgetSeconds, probes.go): a limit
// shorter than the probe's declared start period plus its retries would fail
// the replica on a clock and hide why the probe was failing. Any other phase
// is unbounded (nil).
func phaseTimeLimitSeconds(
	phase string,
	engineLimits map[string]*float64,
	gpuDrain *gpuDrainPolicy,
	containers []ContainerSpec,
	engineHealthCheck *healthCheck,
) *float64 {
	switch phase {
	case phaseDrainingVRAM:
		if gpuDrain == nil {
			return nil
		}
		return &gpuDrain.TimeoutSeconds
	case phaseDependenciesLoading, phaseDependenciesBlocked, phaseImagePulling, phaseWaitingForGPUs, phaseStoppingPredecessor, phaseContainerStarting:
		return phaseTimeLimitSecondsFor(engineLimits, phase)
	case phaseModelLoading:
		limit := phaseTimeLimitSecondsFor(engineLimits, phase)
		if limit == nil {
			return nil
		}
		budget := healthCheckBudgetSeconds(containers)
		if engineHealthCheck != nil {
			budget = engineHealthCheckBudgetSeconds(engineHealthCheck)
		}
		if budget > *limit {
			return &budget
		}
		return limit
	case phaseModelStarting:
		limit := phaseTimeLimitSecondsFor(engineLimits, phase)
		if limit == nil {
			return nil
		}
		if budget := healthCheckBudgetSeconds(containers); budget > *limit {
			return &budget
		}
		return limit
	default:
		// UNSPECIFIED, PENDING, READY, STOPPING, STOPPED, FAILED: unbounded.
		return nil
	}
}

// phaseTimer is the clock of one replica transition: Enter restarts it,
// Check fails the phase.
type phaseTimer struct {
	clock             replicaClock
	replicaID         string
	engineLimits      map[string]*float64
	gpuDrain          *gpuDrainPolicy
	containers        []ContainerSpec
	engineHealthCheck *healthCheck
	phase             string
	enteredAt         float64
	// lastStatus is the replica's status line now: what the phase was
	// waiting for when its limit expired. Nil reports none.
	lastStatus func() string
}

// newPhaseTimer creates the timer for one replica. A nil clock is the
// production clock. engine is the deployment plan's runtime.engine, empty
// until the plan is read and for a direct-process replica; setEngine
// updates it once the plan is read. engineHealthCheck is the
// direct-process replica's health check (nil for container replicas); it
// floors the MODEL_LOADING limit at the engine's own health-check budget.
func newPhaseTimer(clock replicaClock, replicaID string, engine string, gpuDrain *gpuDrainPolicy, containers []ContainerSpec, engineHealthCheck *healthCheck) *phaseTimer {
	if clock == nil {
		clock = systemReplicaClock{}
	}
	return &phaseTimer{
		clock:             clock,
		replicaID:         replicaID,
		engineLimits:      enginePhaseTimeLimits(enginePhaseTimeLimitSeconds, engine),
		gpuDrain:          gpuDrain,
		containers:        containers,
		engineHealthCheck: engineHealthCheck,
		enteredAt:         clock.Monotonic(),
	}
}

// setEngine resolves the limits for the engine the deployment plan names,
// once the plan is read.
func (t *phaseTimer) setEngine(engine string) {
	t.engineLimits = enginePhaseTimeLimits(enginePhaseTimeLimitSeconds, engine)
}

// Enter records the phase and restarts the clock.
func (t *phaseTimer) Enter(phase string) {
	t.phase = phase
	t.enteredAt = t.clock.Monotonic()
}

// Phase is the phase this timer is in, for a caller reporting where time was
// spent; empty before the first Enter.
func (t *phaseTimer) Phase() string { return t.phase }

// elapsedSeconds returns the time since Enter.
func (t *phaseTimer) elapsedSeconds() float64 {
	return t.clock.Monotonic() - t.enteredAt
}

// limitSeconds returns the limit of the phase it is in (nil when unbounded
// or before the first Enter).
func (t *phaseTimer) limitSeconds() *float64 {
	if t.phase == "" {
		return nil
	}
	return phaseTimeLimitSeconds(t.phase, t.engineLimits, t.gpuDrain, t.containers, t.engineHealthCheck)
}

// Check fails the phase when the elapsed time exceeds the limit, with the
// exact message phaseLimitExpiredError builds. The error is a
// *replicaReconciliationError carrying the phase, the elapsed time, and the
// limit in its context, so the failure path can pass the whole reason
// through.
func (t *phaseTimer) Check() error {
	if t.phase == "" {
		return nil
	}
	limit := t.limitSeconds()
	if limit == nil {
		return nil
	}
	elapsed := t.elapsedSeconds()
	if elapsed <= *limit {
		return nil
	}
	return t.phaseLimitExpiredError(elapsed, *limit)
}

// phaseLimitExpiredError is THE phase-limit message, built once: the
// timer's own check, the pre-flight refusal, and a bounded call's expiry
// all raise it, so the wording can never diverge between the sites that
// mean the same failure (a hand-duplicated variant once said "at its
// limit" where the timer said "past its limit"). Its Cause line is what the
// phase was still waiting for: the replica's last status line, also carried
// whole as last_status.
func (t *phaseTimer) phaseLimitExpiredError(elapsed, limit float64) *replicaReconciliationError {
	statusMessage := ""
	if t.lastStatus != nil {
		statusMessage = t.lastStatus()
	}
	cause := "no progress was reported in this phase"
	if statusMessage != "" {
		cause = "still at: " + cutToCharacters(redactSensitiveText(statusMessage), reportedLogLineMaxCharacters)
	}
	return &replicaReconciliationError{
		Code: phaseTimeLimitExceededCode,
		Message: fmt.Sprintf(
			"Inference service replica %q stayed in %s for %.0fs, past its %.0fs limit. "+
				"The previous replica, if any, stayed stopped and nothing was rolled back.\nCause: %s",
			t.replicaID, t.phase, elapsed, limit, cause),
		Context: map[string]string{
			"inference_service_replica_id": t.replicaID,
			"phase":                        t.phase,
			"elapsed_seconds":              fmt.Sprintf("%.1f", elapsed),
			"limit_seconds":                fmt.Sprintf("%.1f", limit),
			knownerrors.LastStatus:         lastStatusEvidence(t.phase, statusMessage),
		},
	}
}

func float64PtrValue(v float64) *float64 { return &v }
