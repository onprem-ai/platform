package reconciliation

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// stoppedReconciler builds a reconciler whose start stopped spec's replica
// after three machine restarts, and counts the engines it asks for.
func stoppedReconciler(
	t *testing.T, spec *platformv1.InferenceServiceReplicaSpec,
) (*ReplicaReconciler, *capturingEventSink, *int) {
	t.Helper()
	validated, err := replicaSpecFromProtobuf(spec)
	if err != nil {
		t.Fatal(err)
	}
	launches := 0
	sink := &capturingEventSink{}
	probe := scriptedProbe(true, "GET http://127.0.0.1:19317/health returned HTTP 200")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/data/model-weights" },
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			launches++
			return &fakeEngineExecutor{}
		},
		HealthProbe:                   probe,
		RecordEventSink:               sink.record,
		TransitionPollIntervalSeconds: 0.01,
		MachineRestartStops: []errorreports.MachineRestartStop{{
			ReplicaAtMachineRestart: errorreports.ReplicaAtMachineRestart{
				InferenceServiceReplicaID: spec.GetInferenceServiceReplicaId(),
				InferenceServiceID:        spec.GetInferenceServiceId(),
				SpecFingerprint:           validated.SpecFingerprint,
				Phase:                     phaseModelLoading,
			},
			MachineRestarts: 3,
			ErrorReportID:   "01a1e9c8-994f-7d2b-8328-3c895f72309c",
		}},
	})
	return reconciler, sink, &launches
}

func stoppedTestStatus(t *testing.T, reconciler *ReplicaReconciler, replicaID string) StatusObservation {
	t.Helper()
	for _, status := range reconciler.Observe() {
		if status.InferenceServiceReplicaID == replicaID {
			return status
		}
	}
	t.Fatalf("no status for %s", replicaID)
	return StatusObservation{}
}

func TestAReplicaStoppedAfterMachineRestartsIsFailedAndNotStarted(t *testing.T) {
	spec := withoutGPUs(fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER))
	other := withoutGPUs(fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER))
	other.InferenceServiceReplicaId = "replica-other"
	reconciler, sink, launches := stoppedReconciler(t, spec)

	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec, other))

	stopped := stoppedTestStatus(t, reconciler, spec.GetInferenceServiceReplicaId())
	if stopped.Phase != phaseFailed || stopped.Error == nil ||
		stopped.Error.Code != stoppedAfterMachineRestartsCode ||
		stopped.Error.Context[errorReportIDContextKey] != "01a1e9c8-994f-7d2b-8328-3c895f72309c" {
		t.Fatalf("status = %+v (error %+v)", stopped, stopped.Error)
	}
	if !strings.Contains(stopped.Error.Message, "restarted 3 times in a row") ||
		!strings.Contains(stopped.Error.Message, "loading the model (MODEL_LOADING)") ||
		!strings.Contains(stopped.Error.Message, "\nReport:  01a1e9c8-994f-7d2b-8328-3c895f72309c") {
		t.Fatalf("error.message = %q", stopped.Error.Message)
	}
	events := sink.eventsOf(spec.GetInferenceServiceReplicaId())
	if len(events) != 1 || *events[0].PhaseTo != phaseFailed ||
		events[0].ErrorReportID != "01a1e9c8-994f-7d2b-8328-3c895f72309c" {
		t.Fatalf("events = %+v, want one FAILED event naming the streak's report", events)
	}
	// The other replica on the node starts and serves.
	testwait.Eventually(t, func() bool {
		return stoppedTestStatus(t, reconciler, "replica-other").Phase == PhaseReady
	}, "the other replica to reach READY")
	if *launches != 1 {
		t.Fatalf("engines launched = %d, want 1 (the other replica only)", *launches)
	}
}

func TestANewerRevisionWithTheSameSpecKeepsTheReplicaStopped(t *testing.T) {
	spec := withoutGPUs(fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER))
	reconciler, _, launches := stoppedReconciler(t, spec)

	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	// A deploy elsewhere on the node, or a retry: a newer revision that
	// sends the same replica with the same spec.
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(2, spec))

	if *launches != 0 || stoppedTestStatus(t, reconciler, spec.GetInferenceServiceReplicaId()).Phase != phaseFailed {
		t.Fatalf("a newer revision started the stopped replica (%d launches)", *launches)
	}
}

func TestARestartOfTheStoppedReplicaStartsItAgain(t *testing.T) {
	spec := withoutGPUs(fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER))
	reconciler, _, launches := stoppedReconciler(t, spec)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))

	// The operator presses Restart: the control plane stamps restarted_at,
	// a new spec fingerprint.
	restarted := withoutGPUs(fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER))
	restarted.RestartedAt = timestamppb.Now()
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(2, restarted))

	testwait.Eventually(t, func() bool {
		return stoppedTestStatus(t, reconciler, spec.GetInferenceServiceReplicaId()).Phase == PhaseReady
	}, "the restarted replica to reach READY")
	if *launches != 1 {
		t.Fatalf("engines launched = %d, want 1", *launches)
	}
}

func TestTheStartingPhasesArePendingUpToModelStarting(t *testing.T) {
	for _, phase := range []string{
		phasePending, phaseDependenciesLoading, phaseDependenciesBlocked, phaseImagePulling, phaseWaitingForGPUs,
		phaseStoppingPredecessor, phaseDrainingVRAM, phaseContainerStarting, phaseModelLoading, phaseModelStarting,
	} {
		if !errorreports.IsStartingPhase(phase) {
			t.Fatalf("%s is not a starting phase", phase)
		}
	}
	for _, phase := range []string{PhaseReady, phaseFailed, phaseStopping, phaseStopped, PhaseUnspecified} {
		if errorreports.IsStartingPhase(phase) {
			t.Fatalf("%s is a starting phase", phase)
		}
	}
}
