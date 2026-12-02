package reconciliation

import (
	"context"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

func TestMaintenanceStopsEveryReplicaKeepsItDesiredAndStartsItAgain(t *testing.T) {
	reconciler, executor, probe := newDirectProcessReconciler(true)
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")
	var released []ReplicaReleaseReason
	reconciler.SetBeforeReplicaRelease(func(_ string, why ReplicaReleaseReason) { released = append(released, why) })

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	replicaID := spec.GetInferenceServiceReplicaId()
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, executor.Running, "the engine launch")

	if err := setHold(reconciler, MaintenanceHoldStopped); err != nil {
		t.Fatal(err)
	}
	if executor.Running() {
		t.Fatal("the engine still runs in maintenance")
	}
	if len(released) != 1 || released[0] != ReplicaReleaseMaintenance {
		t.Fatalf("release reasons = %v, want one maintenance release", released)
	}
	observed := reconciler.Observe()
	if len(observed) != 1 || observed[0].InferenceServiceReplicaID != replicaID ||
		observed[0].Phase != phaseStopped || observed[0].StatusMessage != maintenanceStatusMessage {
		t.Fatalf("observed in maintenance = %+v, want the replica STOPPED for maintenance", observed)
	}

	// A revision sent during maintenance starts nothing.
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(2, spec))
	if executor.Running() {
		t.Fatal("a revision sent during maintenance started the engine")
	}

	if err := setHold(reconciler, MaintenanceHoldNone); err != nil {
		t.Fatal(err)
	}
	testwait.Eventually(t, executor.Running, "the engine start after maintenance")
}

func TestEnteringMaintenanceKeepsRunningReplicasAndStartsNoNewOne(t *testing.T) {
	reconciler, executor, probe := newDirectProcessReconciler(true)
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")
	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	if err := setHold(reconciler, MaintenanceHoldNoNewWork); err != nil {
		t.Fatal(err)
	}
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	if executor.Running() {
		t.Fatal("a replica started while the node enters maintenance")
	}
	observed := reconciler.Observe()
	if len(observed) != 1 || observed[0].Phase != phaseStopped {
		t.Fatalf("observed = %+v, want the new replica held STOPPED", observed)
	}
	if err := setHold(reconciler, MaintenanceHoldNone); err != nil {
		t.Fatal(err)
	}
	testwait.Eventually(t, executor.Running, "the engine start once the node accepts work")
}

// setHold records the hold and applies it, as the maintenance controller does.
func setHold(reconciler *ReplicaReconciler, hold MaintenanceHold) error {
	reconciler.HoldForMaintenance(hold)
	return reconciler.ApplyMaintenanceHold(context.Background())
}
