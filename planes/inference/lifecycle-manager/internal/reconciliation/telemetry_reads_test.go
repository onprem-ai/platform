package reconciliation

import (
	"context"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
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

// The defect this guards: a status observation waited for a replica's
// health check with the reconciler mutex held, and the metrics exposition
// waited for the same mutex past its scrape's limit, so every metric family
// of the node stopped arriving while such a replica ran. Here the health
// check does not answer until the test lets it, and the reads must answer
// meanwhile, with what the observation before published.
func TestTelemetryReadsAnswerWhileAStatusObservationWaitsForAHealthCheck(t *testing.T) {
	executor := &fakeContainerExecutor{}
	probe := scriptedProbe(true, "200 OK")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   probe,
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                attributionHardwareSample(12*1024*1024*1024, 1024*1024*1024),
		GPUProcessSampler:             (&mutableProcessSample{}).sample,
	})
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(1, stackingSpec("first-replica"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")
	// One observation of the READY replica, so its values are published.
	reconciler.Observe()
	before := reconciler.ContainerProcesses()
	if len(before) == 0 {
		t.Fatalf("ContainerProcesses() = none after an observation of a READY replica")
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	probe.mu.Lock()
	probe.answer = func(probeCall) (bool, string) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return true, "200 OK"
	}
	probe.mu.Unlock()
	observed := make(chan struct{})
	go func() {
		defer close(observed)
		reconciler.Observe()
	}()
	<-entered // the observation now holds the mutex and waits for the health check

	during := reconciler.ContainerProcesses()
	if len(during) != len(before) || during[0] != before[0] {
		t.Fatalf("ContainerProcesses() while a health check is awaited = %+v, want the published %+v", during, before)
	}
	_ = reconciler.HealthCheckDurations()
	_ = reconciler.GetReplicaGPUAttribution()
	_ = reconciler.ReplicaGPUUsage()

	close(release)
	<-observed
}
