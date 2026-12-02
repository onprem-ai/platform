package reconciliation

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// recordingDrain records what the reconciler asked of the drain, and in
// which order relative to the engine stop.
type recordingDrain struct {
	mu             sync.Mutex
	drained        []string
	graces         []time.Duration
	runningAtDrain []bool
	forgotten      []string
	executor       *fakeEngineExecutor
	outcome        ReplicaDrainOutcome
}

func (d *recordingDrain) Drain(_ context.Context, replicaID string, grace time.Duration, progress func(int)) (ReplicaDrainOutcome, error) {
	running := d.executor.Running()
	d.mu.Lock()
	d.drained = append(d.drained, replicaID)
	d.graces = append(d.graces, grace)
	d.runningAtDrain = append(d.runningAtDrain, running)
	d.mu.Unlock()
	progress(2)
	return d.outcome, nil
}

func (d *recordingDrain) Forget(replicaID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forgotten = append(d.forgotten, replicaID)
}

// TestARemovedReplicaIsDrainedBeforeItsEngineStops: the removal takes the
// replica out of the routes and waits for its requests while the engine
// still runs, with the grace the desired state names, and forgets the
// withdrawal once the replica is gone.
func TestARemovedReplicaIsDrainedBeforeItsEngineStops(t *testing.T) {
	reconciler, executor, probe := newDirectProcessReconciler(true)
	flipProbe(probe, true, "GET http://127.0.0.1:19317/health returned HTTP 200")
	drain := &recordingDrain{executor: executor, outcome: ReplicaDrainOutcome{
		Summary: "the API gateway acknowledged that it no longer routes requests to it; the 2 request(s) running on it finished",
	}}
	reconciler.SetReplicaRequestDrain(drain)

	spec := fastDirectProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	_ = reconciler.Reconcile(context.Background(), desiredStateWithReplica(1, spec))
	testwait.Eventually(t, executor.Running, "the engine launch")

	removal := desiredStateWithReplica(2)
	removal.ReplicaRemovalRequestGrace = durationpb.New(45 * time.Second)
	_ = reconciler.Reconcile(context.Background(), removal)

	drain.mu.Lock()
	defer drain.mu.Unlock()
	replicaID := spec.GetInferenceServiceReplicaId()
	if len(drain.drained) != 1 || drain.drained[0] != replicaID {
		t.Fatalf("drained = %v, want the removed replica once", drain.drained)
	}
	if !drain.runningAtDrain[0] {
		t.Fatal("the engine was already stopped when the drain ran; the drain must come first")
	}
	if drain.graces[0] != 45*time.Second {
		t.Fatalf("grace = %v, want the desired state's 45s", drain.graces[0])
	}
	if executor.Running() || !executor.wasStopped() {
		t.Fatal("the engine was not stopped after the drain")
	}
	if len(drain.forgotten) != 1 || drain.forgotten[0] != replicaID {
		t.Fatalf("forgotten = %v, want the removed replica once it is gone", drain.forgotten)
	}
}

func TestTheRemovalGraceIsTheDesiredStatesBoundedOrTheDefault(t *testing.T) {
	cases := []struct {
		named *durationpb.Duration
		want  time.Duration
	}{
		{nil, DefaultReplicaRemovalRequestGrace},
		{durationpb.New(0), 0},
		{durationpb.New(90 * time.Second), 90 * time.Second},
		{durationpb.New(2 * time.Hour), MaximumReplicaRemovalRequestGrace},
		{durationpb.New(-time.Second), 0},
	}
	for _, c := range cases {
		got := removalRequestGraceFrom(&platformv1.DesiredState{ReplicaRemovalRequestGrace: c.named})
		if got != c.want {
			t.Errorf("grace from %v = %v, want %v", c.named, got, c.want)
		}
	}
}

func TestTheStoppingStatusSaysWhatTheStopWaitsFor(t *testing.T) {
	reconciler, _, _ := newDirectProcessReconciler(false)
	tracked := &trackedReplica{spec: &ReplicaSpec{InferenceServiceReplicaID: "replica-1"}}
	var messages []string
	reconciler.SetReplicaRequestDrain(&progressDrain{report: func() {
		reconciler.mu.Lock()
		messages = append(messages, tracked.statusMessage)
		reconciler.mu.Unlock()
	}})
	reconciler.drainBeforeRelease(context.Background(), tracked, "no longer desired")
	if len(messages) == 0 || !strings.Contains(messages[0], "Waiting for 3 running request(s) to finish, at most 30 seconds") {
		t.Fatalf("status messages = %q", messages)
	}
	if !strings.HasPrefix(tracked.statusMessage, "Stopping: no longer desired. Before the stop, the API gateway") {
		t.Fatalf("final status = %q", tracked.statusMessage)
	}
}

type progressDrain struct{ report func() }

func (d *progressDrain) Drain(_ context.Context, _ string, _ time.Duration, progress func(int)) (ReplicaDrainOutcome, error) {
	progress(3)
	d.report()
	return ReplicaDrainOutcome{Summary: "the API gateway acknowledged that it no longer routes requests to it; the 3 request(s) running on it finished"}, nil
}

func (d *progressDrain) Forget(string) {}
