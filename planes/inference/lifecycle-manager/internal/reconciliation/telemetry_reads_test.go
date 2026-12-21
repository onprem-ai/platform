package reconciliation

import (
	"testing"
	"time"
)

func telemetryReadsReconciler() *ReplicaReconciler {
	return &ReplicaReconciler{trackedReplicas: map[string]*trackedReplica{
		"___probe___replica": {
			spec: &ReplicaSpec{
				InferenceServiceID: "___probe___service", InferenceServiceReplicaID: "___probe___replica",
				RoutingModelID: "___probe___model",
			},
			phase:               PhaseReady,
			lastProbeDuration:   map[string]time.Duration{"inference": time.Second},
			containerProcessIDs: map[string]int{"inference": 4242},
		},
	}}
}

// A status observation holds the reconciler mutex while it waits for the
// replicas' health checks. The metrics exposition must still answer its
// scrape in time, so its reads answer what the last observation published
// and never wait for the mutex. A read that waited would block this test.
func TestTelemetryReadsAnswerThePublishedValuesWhileTheMutexIsHeld(t *testing.T) {
	reconciler := telemetryReadsReconciler()
	reconciler.mu.Lock()
	reconciler.publishTelemetryReadsLocked(gpuAttributionJoin{})
	// What changes under the mutex after the observation published is not
	// read: the reads answer the observation's values.
	reconciler.trackedReplicas["___probe___replica"].lastProbeDuration["inference"] = time.Minute
	reconciler.trackedReplicas["___probe___replica"].containerProcessIDs["inference"] = 1
	defer reconciler.mu.Unlock()

	durations := reconciler.HealthCheckDurations()
	if len(durations) != 1 || durations[0].Duration != time.Second ||
		durations[0].InferenceServiceReplicaID != "___probe___replica" {
		t.Fatalf("HealthCheckDurations() = %+v, want the published 1s of the replica", durations)
	}
	processes := reconciler.ContainerProcesses()
	if len(processes) != 1 || processes[0].ProcessID != 4242 || processes[0].ContainerName != "inference" {
		t.Fatalf("ContainerProcesses() = %+v, want the published process 4242", processes)
	}
	if attribution := reconciler.GetReplicaGPUAttribution(); len(attribution.ProcessShares) != 0 {
		t.Fatalf("GetReplicaGPUAttribution() = %+v, want the published join without shares", attribution)
	}
	if usage := reconciler.ReplicaGPUUsage(); len(usage) != 0 {
		t.Fatalf("ReplicaGPUUsage() = %+v, want none for a replica without a GPU", usage)
	}
}

func TestTelemetryReadsAnswerNothingBeforeTheFirstObservationWhileTheMutexIsHeld(t *testing.T) {
	reconciler := telemetryReadsReconciler()
	reconciler.mu.Lock()
	defer reconciler.mu.Unlock()

	if durations := reconciler.HealthCheckDurations(); durations != nil {
		t.Fatalf("HealthCheckDurations() = %+v, want none before an observation published", durations)
	}
	if processes := reconciler.ContainerProcesses(); processes != nil {
		t.Fatalf("ContainerProcesses() = %+v, want none before an observation published", processes)
	}
	if attribution := reconciler.GetReplicaGPUAttribution(); len(attribution.ProcessShares) != 0 || len(attribution.OtherProcessesMemory) != 0 {
		t.Fatalf("GetReplicaGPUAttribution() = %+v, want none before an observation published", attribution)
	}
}

func TestTelemetryReadsAreCurrentWhileTheMutexIsFree(t *testing.T) {
	reconciler := telemetryReadsReconciler()
	reconciler.mu.Lock()
	reconciler.publishTelemetryReadsLocked(gpuAttributionJoin{})
	reconciler.trackedReplicas["___probe___replica"].lastProbeDuration["inference"] = 3 * time.Second
	reconciler.mu.Unlock()

	durations := reconciler.HealthCheckDurations()
	if len(durations) != 1 || durations[0].Duration != 3*time.Second {
		t.Fatalf("HealthCheckDurations() = %+v, want the current 3s, not the published 1s", durations)
	}
}
