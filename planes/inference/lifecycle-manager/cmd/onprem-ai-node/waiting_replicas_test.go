package main

import (
	"reflect"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

// A download's or a pull's report names the replicas that wait for it, and
// when they belong to one inference service, its ids are involved ids of
// the report, so the control plane pins the deployed profile to it.
func TestADownloadReportNamesTheReplicasThatWaitForIt(t *testing.T) {
	failureContext := map[string]string{"model_weight_directory": "onprem-ai/___probe___weights"}

	t.Run("one replica", func(t *testing.T) {
		involved := map[string]string{"model_weight_directory": "onprem-ai/___probe___weights"}
		withReplicas := withWaitingReplicas(failureContext, involved, []reconciliation.WaitingReplica{{
			InferenceServiceReplicaID: "___probe___service-a-0", InferenceServiceID: "___probe___service-a",
			Phase: "INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED",
		}})
		if got, want := withReplicas[knownerrors.WaitingReplicas],
			"___probe___service-a-0 (inference service ___probe___service-a, DEPENDENCIES_BLOCKED)"; got != want {
			t.Errorf("waiting_replicas = %q, want %q", got, want)
		}
		if want := map[string]string{
			"model_weight_directory":       "onprem-ai/___probe___weights",
			"inference_service_id":         "___probe___service-a",
			"inference_service_replica_id": "___probe___service-a-0",
		}; !reflect.DeepEqual(involved, want) {
			t.Errorf("involved ids = %v, want %v", involved, want)
		}
		if _, changed := failureContext[knownerrors.WaitingReplicas]; changed {
			t.Error("the caller's context was changed")
		}
	})

	t.Run("two replicas of one service", func(t *testing.T) {
		involved := map[string]string{}
		withReplicas := withWaitingReplicas(failureContext, involved, []reconciliation.WaitingReplica{
			{InferenceServiceReplicaID: "___probe___service-a-0", InferenceServiceID: "___probe___service-a", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING"},
			{InferenceServiceReplicaID: "___probe___service-a-1", InferenceServiceID: "___probe___service-a", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_PENDING"},
		})
		if got, want := withReplicas[knownerrors.WaitingReplicas],
			"___probe___service-a-0 (inference service ___probe___service-a, DEPENDENCIES_LOADING); "+
				"___probe___service-a-1 (inference service ___probe___service-a, PENDING)"; got != want {
			t.Errorf("waiting_replicas = %q, want %q", got, want)
		}
		if want := map[string]string{"inference_service_id": "___probe___service-a"}; !reflect.DeepEqual(involved, want) {
			t.Errorf("involved ids = %v, want the service alone %v", involved, want)
		}
	})

	t.Run("two services", func(t *testing.T) {
		involved := map[string]string{}
		withWaitingReplicas(failureContext, involved, []reconciliation.WaitingReplica{
			{InferenceServiceReplicaID: "___probe___service-a-0", InferenceServiceID: "___probe___service-a"},
			{InferenceServiceReplicaID: "___probe___service-b-0", InferenceServiceID: "___probe___service-b"},
		})
		if len(involved) != 0 {
			t.Errorf("involved ids = %v, want none for two services", involved)
		}
	})

	t.Run("no replica", func(t *testing.T) {
		involved := map[string]string{}
		withReplicas := withWaitingReplicas(failureContext, involved, nil)
		if got := withReplicas[knownerrors.WaitingReplicas]; got != "none: no inference service replica on this inference node needs it" {
			t.Errorf("waiting_replicas = %q, want that none needs it", got)
		}
		if len(involved) != 0 {
			t.Errorf("involved ids = %v, want none", involved)
		}
	})
}

// The replica reconciler is the waiting-replica source the composition
// root binds.
var _ waitingReplicaSource = (*reconciliation.ReplicaReconciler)(nil)
