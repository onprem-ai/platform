package reconciliation

import (
	"testing"
	"time"
)

func TestHealthCheckDurationsReportsReadyReplicasOnlySorted(t *testing.T) {
	reconciler := &ReplicaReconciler{trackedReplicas: map[string]*trackedReplica{
		"replica-b": {
			spec:              &ReplicaSpec{InferenceServiceID: "svc", InferenceServiceReplicaID: "replica-b", RoutingModelID: "m"},
			phase:             PhaseReady,
			lastProbeDuration: map[string]time.Duration{"inference": 2 * time.Second},
		},
		"replica-a": {
			spec:              &ReplicaSpec{InferenceServiceID: "svc", InferenceServiceReplicaID: "replica-a", RoutingModelID: "m"},
			phase:             PhaseReady,
			lastProbeDuration: map[string]time.Duration{"inference": time.Second},
		},
		"replica-starting": {
			spec:              &ReplicaSpec{InferenceServiceID: "svc", InferenceServiceReplicaID: "replica-starting"},
			phase:             "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING",
			lastProbeDuration: map[string]time.Duration{"inference": time.Minute},
		},
	}}

	durations := reconciler.HealthCheckDurations()

	if len(durations) != 2 {
		t.Fatalf("durations = %+v, want the two ready replicas only", durations)
	}
	if durations[0].InferenceServiceReplicaID != "replica-a" || durations[0].Duration != time.Second {
		t.Fatalf("first = %+v, want replica-a at 1s", durations[0])
	}
	if durations[1].InferenceServiceReplicaID != "replica-b" {
		t.Fatalf("second = %+v, want replica-b", durations[1])
	}
}
