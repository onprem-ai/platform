// A replica that replaces itself (a restart: same id, new spec) keeps
// serving on the runtime it replaces while it prepares, and the inference
// API tunnel keeps routing to it until the replacement stops that runtime.
package reconciliation

import (
	"context"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestARestartedReplicaKeepsServingUntilItStopsItsPredecessor: the READY
// replica restarts and its weights are not on the node yet. While they
// download, its status says it is preparing and that the replaced runtime
// still serves; once the download is done the replacement stops the old
// runtime, and the status stops saying so before the new containers start.
func TestARestartedReplicaKeepsServingUntilItStopsItsPredecessor(t *testing.T) {
	executor := &fakeContainerExecutor{}
	source := &readinessByDirectory{phases: map[string]string{"onprem-ai/weights-first": resourcePhaseReady}}
	sink := &capturingEventSink{}
	reconciler := newSharedGPUReconciler(executor, source, sink)

	spec := sharedGPUSpec("restarted-replica", "onprem-ai/weights-first")
	if err := reconciler.Reconcile(context.Background(), sharedGPUDesiredState(1, spec)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if err := reconciler.WaitForTransitions(context.Background()); err != nil {
		t.Fatalf("WaitForTransitions() error = %v", err)
	}
	if status, _ := statusOf(reconciler, "restarted-replica"); status.Phase != PhaseReady || status.PreviousRuntimeServing {
		t.Fatalf("the first deploy = %s (previous runtime serving %v), want READY on its own runtime", status.Phase, status.PreviousRuntimeServing)
	}

	// The restart: a new spec under the same id, whose weights are now
	// downloading again (the shape of a restart onto weights the node does
	// not hold).
	source.set("onprem-ai/weights-first", "RESOURCE_PHASE_IN_PROGRESS")
	executor.mu.Lock()
	executor.startGate = make(chan struct{})
	executor.startEntered = make(chan string, 1)
	executor.mu.Unlock()
	restarted := sharedGPUSpec("restarted-replica", "onprem-ai/weights-first")
	restarted.RestartedAt = timestamppb.Now()
	if err := reconciler.Reconcile(context.Background(), sharedGPUDesiredState(2, restarted)); err != nil {
		t.Fatalf("Reconcile() (restart) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		status, _ := statusOf(reconciler, "restarted-replica")
		return status.Phase == phaseDependenciesLoading
	}, "the restarted replica to prepare")
	status, _ := statusOf(reconciler, "restarted-replica")
	if !status.PreviousRuntimeServing {
		t.Fatal("the restarted replica's replaced runtime still runs, but its status does not say it serves")
	}
	if routes := routesOf(reconciler); len(routes) != 1 || routes[0] != "restarted-replica" {
		t.Fatalf("routes while the restart prepares = %v, want the replaced runtime routed", routes)
	}
	if got := executor.stoppedCount(); got != 0 {
		t.Fatalf("containers stopped while the restart prepares = %d, want 0", got)
	}

	// The download is done: the replacement stops the old runtime and
	// parks in its own start. The route is gone by then.
	source.set("onprem-ai/weights-first", resourcePhaseReady)
	<-executor.startEntered
	status, _ = statusOf(reconciler, "restarted-replica")
	if status.PreviousRuntimeServing {
		t.Fatalf("the replacement is in %s with the old runtime stopped, but its status still says it serves", status.Phase)
	}
	if routes := routesOf(reconciler); len(routes) != 0 {
		t.Fatalf("routes while the replacement starts = %v, want none", routes)
	}
	close(executor.startGate)
	if err := reconciler.WaitForTransitions(context.Background()); err != nil {
		t.Fatalf("WaitForTransitions() error = %v", err)
	}
	if status, _ := statusOf(reconciler, "restarted-replica"); status.Phase != PhaseReady || status.PreviousRuntimeServing {
		t.Fatalf("after the restart = %s (previous runtime serving %v), want READY on its new runtime", status.Phase, status.PreviousRuntimeServing)
	}
}

// TestARetryOfAFailedReplicaKeepsNoRoute: a FAILED replica's runtime is not
// serving, so the replacement a newer revision starts for it is not routed
// while it prepares.
func TestARetryOfAFailedReplicaKeepsNoRoute(t *testing.T) {
	executor := &fakeContainerExecutor{}
	source := &readinessByDirectory{phases: map[string]string{"onprem-ai/weights-first": resourcePhaseReady}}
	sink := &capturingEventSink{}
	reconciler := newSharedGPUReconciler(executor, source, sink)

	spec := sharedGPUSpec("failed-replica", "onprem-ai/weights-first")
	if err := reconciler.Reconcile(context.Background(), sharedGPUDesiredState(1, spec)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if err := reconciler.WaitForTransitions(context.Background()); err != nil {
		t.Fatalf("WaitForTransitions() error = %v", err)
	}
	// The running replica fails (its health is out of the test's scope;
	// the phase is what the rule reads).
	reconciler.mu.Lock()
	reconciler.trackedReplicas["failed-replica"].phase = phaseFailed
	reconciler.mu.Unlock()

	source.set("onprem-ai/weights-first", "RESOURCE_PHASE_IN_PROGRESS")
	retried := sharedGPUSpec("failed-replica", "onprem-ai/weights-first")
	retried.RestartedAt = timestamppb.Now()
	if err := reconciler.Reconcile(context.Background(), sharedGPUDesiredState(2, retried)); err != nil {
		t.Fatalf("Reconcile() (retry) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		status, _ := statusOf(reconciler, "failed-replica")
		return status.Phase == phaseDependenciesLoading
	}, "the retried replica to prepare")
	if status, _ := statusOf(reconciler, "failed-replica"); status.PreviousRuntimeServing {
		t.Fatal("a retry of a FAILED replica claims its replaced runtime still serves")
	}
	if routes := routesOf(reconciler); len(routes) != 0 {
		t.Fatalf("routes while a retry of a FAILED replica prepares = %v, want none", routes)
	}
	source.set("onprem-ai/weights-first", resourcePhaseReady)
	if err := reconciler.WaitForTransitions(context.Background()); err != nil {
		t.Fatalf("WaitForTransitions() error = %v", err)
	}
}

// routesOf is what the inference API tunnel would advertise from the
// reconciler's observation right now, the same projection the composition
// root feeds it.
func routesOf(reconciler *ReplicaReconciler) []string {
	var routed []string
	for _, status := range reconciler.Observe() {
		if status.Phase != PhaseReady && !status.PreviousRuntimeServing {
			continue
		}
		for _, allocation := range status.PortAllocations {
			if allocation.Exposure == platformv1.IngressExposure_INGRESS_EXPOSURE_GATEWAY.String() {
				routed = append(routed, status.InferenceServiceReplicaID)
				break
			}
		}
	}
	return routed
}
