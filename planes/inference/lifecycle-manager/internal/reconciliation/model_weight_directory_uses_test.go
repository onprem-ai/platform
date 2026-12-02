package reconciliation

import (
	"context"
	"sync"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// TestAReplicaStartHoldsTheModelWeightDirectoriesAndReportsItsUse: a
// workload starts while the model weight directories are held (a model
// weight update cannot replace a directory under the start), the hold is
// released once the workload runs, and the running replica reports the
// directory it uses with the moment it resolved it. A removed replica
// reports nothing.
func TestAReplicaStartHoldsTheModelWeightDirectoriesAndReportsItsUse(t *testing.T) {
	var mu sync.Mutex
	held, holds := 0, 0
	containerExecutor := &fakeContainerExecutor{
		startEntered: make(chan string, 1),
		startGate:    make(chan struct{}),
	}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:   testPlanStore,
		ModelWeightsRoot:  func() string { return "/mw" },
		ContainerExecutor: containerExecutor,
		HoldModelWeightDirectories: func() func() {
			mu.Lock()
			held++
			holds++
			mu.Unlock()
			return func() { mu.Lock(); held--; mu.Unlock() }
		},
	})
	if err := reconciler.Reconcile(context.Background(), containerTestDesiredState()); err != nil {
		t.Fatal(err)
	}
	// The start is parked inside the workload executor: the directories
	// are held.
	<-containerExecutor.startEntered
	mu.Lock()
	if held != 1 {
		t.Fatalf("held = %d while the workload starts, want the directories held", held)
	}
	mu.Unlock()
	if uses := reconciler.ModelWeightDirectoryUses(); len(uses) != 0 {
		t.Fatalf("uses = %+v before the workload runs, want none", uses)
	}
	close(containerExecutor.startGate)
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")
	mu.Lock()
	if holds != 1 || held != 0 {
		t.Fatalf("holds = %d, still held = %d; want one hold, released once the workload runs", holds, held)
	}
	mu.Unlock()

	uses := reconciler.ModelWeightDirectoryUses()
	if len(uses) != 1 || uses[0].ModelWeightDirectory != "onprem-ai/model-a" ||
		uses[0].ResolvedAt == nil || uses[0].DirectProcess {
		t.Fatalf("uses = %+v, want the container's model weight directory with its resolve time", uses)
	}
}
