package reconciliation

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestWaitingForCompletedTransitionsReturnsWithoutAdvancingTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewReplicaReconciler(ReplicaReconcilerDependencies{})
		done := make(chan struct{})
		close(done)
		r.trackedReplicas["___probe___replica"] = &trackedReplica{transitionDone: done}
		started := time.Now()
		if err := r.WaitForTransitions(t.Context()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed != 0 {
			t.Fatalf("completed transition waited %s", elapsed)
		}
	})
}

func TestTransitionWaitReportsItsDeadlineAndOutstandingReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewReplicaReconciler(ReplicaReconcilerDependencies{})
		r.trackedReplicas["___probe___replica"] = &trackedReplica{transitionDone: make(chan struct{})}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := r.WaitForTransitions(ctx)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "___probe___replica") {
			t.Fatalf("wait result = %v, want the timeout and replica", err)
		}
	})
}

func TestCancellingATransitionDoesNotHideItBeforeItFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewReplicaReconciler(ReplicaReconcilerDependencies{})
		cancelled, done := make(chan struct{}), make(chan struct{})
		tracked := &trackedReplica{transitionCancel: func() { close(cancelled) }, transitionDone: done}
		r.trackedReplicas["___probe___replica"] = tracked
		joined := make(chan struct{})
		go func() { r.cancelTransition(tracked); close(joined) }()
		<-cancelled
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := r.WaitForTransitions(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("unfinished cancellation was hidden: %v", err)
		}
		close(done)
		<-joined
		if err := r.WaitForTransitions(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}
