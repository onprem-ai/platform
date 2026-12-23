package reconciliation

import (
	"testing"
	"time"
)

// planHealthCheck is the health check every container of a deployment plan gets.
func planHealthCheck() *healthCheck {
	return &healthCheck{
		Kind: "http", Path: "/health", Port: 8080,
		IntervalSeconds:    planHealthCheckIntervalSeconds,
		TimeoutSeconds:     planHealthCheckTimeoutSeconds,
		StartPeriodSeconds: planHealthCheckStartPeriodSeconds,
		StartPeriodRetries: planHealthCheckStartPeriodRetries,
		Retries:            planHealthCheckRetries,
	}
}

func readyTestReplica() *trackedReplica {
	return &trackedReplica{
		spec: &ReplicaSpec{
			InferenceServiceReplicaID: "replica",
			Containers: &containerExecution{
				Containers: []ContainerSpec{{Name: "inference", healthCheck: planHealthCheck()}},
			},
		},
		consecutiveProbeFailures: map[string]int{},
	}
}

func observedContainer(state, health string, age time.Duration) []ContainerStatusObservation {
	startedAt := time.Now().Add(-age)
	return []ContainerStatusObservation{{
		Name: "inference", State: state, Health: health, StartedAt: &startedAt,
		StatusMessage: "context deadline exceeded",
	}}
}

// failedChecksUntilDemotion is how many failed checks in a row it takes to
// demote a READY replica whose container started age ago.
func failedChecksUntilDemotion(t *testing.T, state string, age time.Duration) int {
	t.Helper()
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{})
	tracked := readyTestReplica()
	for check := 1; check <= 50; check++ {
		if reconciler.failWhenNoLongerServing(tracked, observedContainer(state, containerHealthUnhealthy, age)) != nil {
			return check
		}
	}
	t.Fatal("50 failed checks in a row did not demote the replica")
	return 0
}

func TestAReadyReplicaToleratesMoreFailedChecksInsideItsStartPeriod(t *testing.T) {
	for _, test := range []struct {
		name  string
		state string
		age   time.Duration
		want  int
	}{
		{"just ready", ContainerStateRunning, 5 * time.Minute, 12},
		{"end of the start period", ContainerStateRunning, 19 * time.Minute, 12},
		{"after the start period", ContainerStateRunning, 21 * time.Minute, 6},
		{"kept restarting by Docker", ContainerStateRestarting, time.Second, 6},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := failedChecksUntilDemotion(t, test.state, test.age); got != test.want {
				t.Fatalf("demoted after %d failed checks, want %d", got, test.want)
			}
		})
	}
}

// An SGLang engine answered its first check, then went silent for 17 seconds
// while it built its GPU graphs on the first client requests. Three failed
// checks in a row stopped it, and every restart met the same stall.
func TestAReadyReplicaSurvivesAStallOnItsFirstRequests(t *testing.T) {
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{})
	tracked := readyTestReplica()
	for stall := 0; stall < 2; stall++ {
		for check := 1; check < planHealthCheckStartPeriodRetries; check++ {
			observed := observedContainer(ContainerStateRunning, containerHealthUnhealthy, 6*time.Minute)
			if demotion := reconciler.failWhenNoLongerServing(tracked, observed); demotion != nil {
				t.Fatalf("stall %d: demoted at failed check %d: %s", stall, check, demotion.message)
			}
		}
		// A passed check starts the count over.
		healthy := observedContainer(ContainerStateRunning, containerHealthHealthy, 6*time.Minute)
		if demotion := reconciler.failWhenNoLongerServing(tracked, healthy); demotion != nil {
			t.Fatalf("demoted on a passed check: %s", demotion.message)
		}
	}
}

func TestAnExitInsideTheStartPeriodFailsAtOnce(t *testing.T) {
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{})
	observed := observedContainer(containerStateExited, containerHealthUnhealthy, 6*time.Minute)
	demotion := reconciler.failWhenNoLongerServing(readyTestReplica(), observed)
	if demotion == nil || demotion.code != containerExitedCode {
		t.Fatalf("demotion = %+v, want the container-exited failure at once", demotion)
	}
}
