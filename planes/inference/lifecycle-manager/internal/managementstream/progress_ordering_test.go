package managementstream

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

type gatedWorkloadObserver struct {
	entered chan struct{}
	answers chan WorkloadObservation
}

func (o *gatedWorkloadObserver) ObserveWorkloads(ctx context.Context) (WorkloadObservation, error) {
	select {
	case o.entered <- struct{}{}:
	case <-ctx.Done():
		return WorkloadObservation{}, ctx.Err()
	}
	select {
	case observation := <-o.answers:
		return observation, nil
	case <-ctx.Done():
		return WorkloadObservation{}, ctx.Err()
	}
}

func TestAnObservationCannotApplyARevisionThatArrivedWhileItWasRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(progressTestSettings("___probe___node"), nil, nil, nil)
		observer := &gatedWorkloadObserver{entered: make(chan struct{}, 1), answers: make(chan WorkloadObservation)}
		client.SetWorkloadObserver(observer)
		client.beginReconciling(1)
		outbound := make(chan *platformv1.InferenceNodeMessage, 16)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go client.sendObservedProgress(ctx, outbound, nil)
		<-observer.entered
		client.beginReconciling(2)
		observer.answers <- WorkloadObservation{} // revision 1's ready observation
		synctest.Wait()
		if len(outbound) != 0 || client.desiredStateRevision.Load() != 0 {
			t.Fatal("a stale observation applied the new revision")
		}
		synctest.Sleep(client.progressInterval())
		<-observer.entered
		observer.answers <- WorkloadObservation{} // revision 2's own observation
		synctest.Wait()
		if len(outbound) != 1 || client.desiredStateRevision.Load() != 2 {
			t.Fatalf("fresh observation produced %d messages and applied %d, want one result for revision 2", len(outbound), client.desiredStateRevision.Load())
		}
	})
}

func TestConcurrentProgressDecisionsEmitAppliedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(progressTestSettings("___probe___node"), nil, nil, nil)
		client.beginReconciling(5)
		outbound := make(chan *platformv1.InferenceNodeMessage, 16)
		for range 2 {
			go client.reportDesiredStateProgress(t.Context(), outbound, 5, WorkloadObservation{})
		}
		synctest.Wait()
		if len(outbound) != 1 {
			t.Fatalf("concurrent decisions emitted %d APPLIED results, want one", len(outbound))
		}
		client.appliedDesiredStateRevision(4)
		if got := client.desiredStateRevision.Load(); got != 5 {
			t.Fatalf("an older completion moved the applied revision back to %d", got)
		}
	})
}

// TestARevisionIsReportedReconcilingBeforeItIsReportedApplied: while the
// RECONCILING result's observation is slow, a progress tick that sees every
// resource READY must not report APPLIED first (#114). The observation for
// the result is held by the gate across several progress intervals; every
// tick in between sees an all-READY node. The order the control plane reads
// is ACCEPTED, RECONCILING, APPLIED.
func TestARevisionIsReportedReconcilingBeforeItIsReportedApplied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(progressTestSettings("___probe___node"), &memoryDesiredStateStore{}, nil, nil)
		observer := &firstCallGatedObserver{release: make(chan struct{}), entered: make(chan struct{})}
		client.SetWorkloadObserver(observer)
		outbound := make(chan *platformv1.InferenceNodeMessage, 64)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		handled := make(chan error, 1)
		go func() {
			handled <- client.handleDesiredState(ctx, &platformv1.DesiredState{
				InferenceNodeId:      "___probe___node",
				DesiredStateRevision: 1,
			}, &connectionState{outbound: outbound})
		}()
		<-observer.entered // handleDesiredState's own observation is held from here
		go client.sendObservedProgress(ctx, outbound, nil)
		// Several progress intervals pass with the observation held; every
		// tick observes an all-READY node.
		synctest.Sleep(5 * client.progressInterval())
		close(observer.release)
		if err := <-handled; err != nil {
			t.Fatalf("handleDesiredState() = %v", err)
		}
		synctest.Sleep(2 * client.progressInterval())
		synctest.Wait()
		cancel()

		var states []platformv1.ApplyState
		for len(outbound) > 0 {
			message := <-outbound
			if result := message.GetDesiredStateResult(); result != nil && result.GetDesiredStateRevision() == 1 {
				states = append(states, result.GetState())
			}
		}
		want := []platformv1.ApplyState{
			platformv1.ApplyState_APPLY_STATE_ACCEPTED,
			platformv1.ApplyState_APPLY_STATE_RECONCILING,
			platformv1.ApplyState_APPLY_STATE_APPLIED,
		}
		if len(states) != len(want) {
			t.Fatalf("revision 1 results = %v, want %v", states, want)
		}
		for index := range want {
			if states[index] != want[index] {
				t.Fatalf("revision 1 results = %v, want %v", states, want)
			}
		}
	})
}

// firstCallGatedObserver holds its first observation until release closes
// (the desired-state handler's own observation); every other call answers
// at once with an all-READY node, as the progress loop's ticks see it.
type firstCallGatedObserver struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (o *firstCallGatedObserver) ObserveWorkloads(ctx context.Context) (WorkloadObservation, error) {
	first := false
	o.once.Do(func() { first = true })
	if !first {
		return WorkloadObservation{}, nil
	}
	close(o.entered)
	select {
	case <-o.release:
		return WorkloadObservation{}, nil
	case <-ctx.Done():
		return WorkloadObservation{}, ctx.Err()
	}
}

// memoryDesiredStateStore accepts every desired state: the handler's
// persistence step, in memory, so the test runs inside a synctest bubble.
type memoryDesiredStateStore struct{ Store }

func (memoryDesiredStateStore) StoreDesiredState(context.Context, *platformv1.DesiredState, bool) (bool, error) {
	return true, nil
}
