// The GPU wait: a transition prepares (deployment plan, model weights,
// images) without its GPUs, and asks for them only once everything it needs
// is on the node. Replicas that share a GPU therefore prepare in parallel;
// only their starts are serialized, and a replica whose GPU another start
// holds reports WAITING_FOR_GPUS, naming the GPU and the holder. A newer
// revision cancels a waiting transition like any other.
package reconciliation

import (
	"context"
	"strings"
	"sync"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// readinessByDirectory is an artifact readiness source the test moves one
// model weight directory at a time, the way the download loops do. Every
// poll is counted per directory, so the test can see which replica's
// dependency wait is running.
type readinessByDirectory struct {
	mu     sync.Mutex
	phases map[string]string
	polls  int
}

func (s *readinessByDirectory) readiness(context.Context) (ArtifactReadiness, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.polls++
	directories := make(map[string]string, len(s.phases))
	for directory, phase := range s.phases {
		directories[directory] = phase
	}
	return ArtifactReadiness{
		ModelWeightDirectories: directories,
		ModelImages:            map[string]string{containerTestModelImageID: resourcePhaseReady},
	}, nil
}

func (s *readinessByDirectory) set(directory, phase string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.phases[directory] = phase
}

// sharedGPUSpec is one container replica on GPU-abc whose plan mounts its
// own model weight directory, so each replica waits on its own download.
func sharedGPUSpec(replicaID, weightDirectory string) *platformv1.InferenceServiceReplicaSpec {
	spec := gpuSpec()
	spec.InferenceServiceReplicaId = replicaID
	spec.ModelWeightDirectories = []string{weightDirectory}
	spec.Execution = heldTestPlan("services:"+
		testEngineService(containerTestModelImageID+"@"+containerTestImageDigest,
			testHealthcheck(8080)+testGPUReservation("GPU-abc"))+`
volumes:
  model:
    x-ai-deploy:
      weights: model
      model_weight_directory: `+weightDirectory+`
`, nil)
	return spec
}

func sharedGPUDesiredState(revision uint64, specs ...*platformv1.InferenceServiceReplicaSpec) *platformv1.DesiredState {
	state := recoveryDesiredState(revision, specs...)
	state.ModelWeights = []*platformv1.ModelWeightSpec{desiredTestWeight("weights-first"), desiredTestWeight("weights-second")}
	return state
}

func statusOf(reconciler *ReplicaReconciler, replicaID string) (StatusObservation, bool) {
	for _, status := range reconciler.Observe() {
		if status.InferenceServiceReplicaID == replicaID {
			return status, true
		}
	}
	return StatusObservation{}, false
}

func phasesOf(sink *capturingEventSink, replicaID string) []string {
	var phases []string
	for _, event := range sink.eventsOf(replicaID) {
		if event.Kind == eventKindPhaseChanged && event.PhaseTo != nil {
			phases = append(phases, *event.PhaseTo)
		}
	}
	return phases
}

func newSharedGPUReconciler(executor *fakeContainerExecutor, source *readinessByDirectory, sink *capturingEventSink) *ReplicaReconciler {
	return NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   scriptedProbe(true, "200 OK"),
		ArtifactReadiness:             source.readiness,
		RecordEventSink:               sink.record,
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                (&mutableHardwareSample{}).sample,
	})
}

// TestReplicasSharingAGPUPrepareInParallelAndStartInTurn: the first
// replica holds GPU-abc inside its start while the second, on the same GPU,
// still downloads in DEPENDENCIES_LOADING. Once its download is done, the
// second reports WAITING_FOR_GPUS naming the GPU and the holder, and starts
// only after the first reached READY.
func TestReplicasSharingAGPUPrepareInParallelAndStartInTurn(t *testing.T) {
	executor := &fakeContainerExecutor{startGate: make(chan struct{}), startEntered: make(chan string, 1)}
	source := &readinessByDirectory{phases: map[string]string{
		"onprem-ai/weights-first":  resourcePhaseReady,
		"onprem-ai/weights-second": "RESOURCE_PHASE_IN_PROGRESS",
	}}
	sink := &capturingEventSink{}
	reconciler := newSharedGPUReconciler(executor, source, sink)

	first := sharedGPUSpec("first-replica", "onprem-ai/weights-first")
	second := sharedGPUSpec("second-replica", "onprem-ai/weights-second")
	if err := reconciler.Reconcile(context.Background(), sharedGPUDesiredState(1, first, second)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	// The first replica holds GPU-abc inside its start.
	if entered := <-executor.startEntered; entered != "first-replica" {
		t.Fatalf("the start that took GPU-abc first = %q, want first-replica", entered)
	}
	// The second replica is downloading at the same time: the GPU held by
	// another start does not stop its preparation. (Before this change it
	// sat in PENDING behind the first replica's lock.)
	testwait.Eventually(t, func() bool {
		status, _ := statusOf(reconciler, "second-replica")
		return status.Phase == phaseDependenciesLoading
	}, "the second replica to prepare while the first holds GPU-abc")

	// Its download finishes: now it waits for the GPU, and says for which
	// one and behind whom.
	source.set("onprem-ai/weights-second", resourcePhaseReady)
	testwait.Eventually(t, func() bool {
		status, _ := statusOf(reconciler, "second-replica")
		return status.Phase == phaseWaitingForGPUs
	}, "the second replica to wait for GPU-abc")
	status, _ := statusOf(reconciler, "second-replica")
	if want := "Waiting for GPU GPU-abc: inference service replica first-replica is starting on it"; status.StatusMessage != want {
		t.Fatalf("the waiting replica's status line = %q, want %q", status.StatusMessage, want)
	}
	if status.ProgressPercent != 28 {
		t.Fatalf("the waiting replica's progress = %d, want 28", status.ProgressPercent)
	}
	if got := executor.startedCount(); got != 0 {
		t.Fatalf("workloads started while the first start is parked = %d, want 0", got)
	}

	// The first start completes; the first replica becomes READY and only
	// then the second one starts.
	close(executor.startGate)
	if err := reconciler.WaitForTransitions(context.Background()); err != nil {
		t.Fatalf("WaitForTransitions() error = %v", err)
	}
	for _, replicaID := range []string{"first-replica", "second-replica"} {
		if status, _ := statusOf(reconciler, replicaID); status.Phase != PhaseReady {
			t.Fatalf("%s ended in %s, want READY", replicaID, status.Phase)
		}
	}
	firstPhases := phasesOf(sink, "first-replica")
	for _, phase := range firstPhases {
		if phase == phaseWaitingForGPUs {
			t.Fatalf("the first replica got its GPU at once yet reported WAITING_FOR_GPUS: %v", firstPhases)
		}
	}
	secondPhases := strings.Join(phasesOf(sink, "second-replica"), " ")
	if !strings.Contains(secondPhases, phaseDependenciesLoading+" "+phaseWaitingForGPUs) {
		t.Fatalf("the second replica's phases = %s, want DEPENDENCIES_LOADING then WAITING_FOR_GPUS", secondPhases)
	}
}

// TestANewerRevisionCancelsATransitionWaitingForItsGPUs: a transition
// waiting for a GPU another start holds is cancelled by a revision that
// drops it, without waiting for the holder; the holder's start is not
// disturbed.
func TestANewerRevisionCancelsATransitionWaitingForItsGPUs(t *testing.T) {
	executor := &fakeContainerExecutor{startGate: make(chan struct{}), startEntered: make(chan string, 1)}
	source := &readinessByDirectory{phases: map[string]string{
		"onprem-ai/weights-first":  resourcePhaseReady,
		"onprem-ai/weights-second": resourcePhaseReady,
	}}
	sink := &capturingEventSink{}
	reconciler := newSharedGPUReconciler(executor, source, sink)

	first := sharedGPUSpec("first-replica", "onprem-ai/weights-first")
	if err := reconciler.Reconcile(context.Background(), sharedGPUDesiredState(1, first)); err != nil {
		t.Fatalf("Reconcile() (first) error = %v", err)
	}
	<-executor.startEntered // the first replica holds GPU-abc inside its start

	second := sharedGPUSpec("second-replica", "onprem-ai/weights-second")
	if err := reconciler.Reconcile(context.Background(), sharedGPUDesiredState(2, first, second)); err != nil {
		t.Fatalf("Reconcile() (second) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		status, _ := statusOf(reconciler, "second-replica")
		return status.Phase == phaseWaitingForGPUs
	}, "the second replica to wait for GPU-abc")

	// Revision 3 drops the waiting replica. Reconcile cancels its
	// transition and joins it: it returns while the first start is still
	// parked, which only a cancellable wait allows.
	if err := reconciler.Reconcile(context.Background(), sharedGPUDesiredState(3, first)); err != nil {
		t.Fatalf("Reconcile() (drop) error = %v", err)
	}
	if _, tracked := statusOf(reconciler, "second-replica"); tracked {
		t.Fatal("the dropped replica is still tracked after its waiting transition was cancelled")
	}
	if got := executor.startedCount(); got != 0 {
		t.Fatalf("workloads started while the first start is parked = %d, want 0", got)
	}

	close(executor.startGate)
	if err := reconciler.WaitForTransitions(context.Background()); err != nil {
		t.Fatalf("WaitForTransitions() error = %v", err)
	}
	if status, _ := statusOf(reconciler, "first-replica"); status.Phase != PhaseReady {
		t.Fatalf("the first replica ended in %s, want READY: the cancelled waiter must not disturb the holder", status.Phase)
	}
	if got := executor.startedCount(); got != 1 {
		t.Fatalf("workloads started = %d, want the first replica's only", got)
	}
}

// TestAcquireTransitionLocksTakesFreeKeysWithoutWaiting pins the lock
// primitive: free keys are taken at once and onWait is never called; a key
// held by another transition calls onWait once with its holder; a cancelled
// wait gives back every key it took.
func TestAcquireTransitionLocksTakesFreeKeysWithoutWaiting(t *testing.T) {
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{})
	keys := []string{"gpu:GPU-a", "gpu:GPU-b"}
	release, err := reconciler.acquireTransitionLocks(context.Background(), "holder", keys,
		func(string, string) error {
			t.Fatal("onWait was called for keys nobody holds")
			return nil
		})
	if err != nil {
		t.Fatalf("acquireTransitionLocks() error = %v", err)
	}

	// A second transition wants GPU-b and GPU-c: it takes neither while the
	// holder has GPU-b, names the holder, and gives up on cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	waits := make(chan [2]string, 1)
	done := make(chan error, 1)
	go func() {
		_, err := reconciler.acquireTransitionLocks(ctx, "waiter", []string{"gpu:GPU-b", "gpu:GPU-c"},
			func(key, holder string) error {
				waits <- [2]string{key, holder}
				return nil
			})
		done <- err
	}()
	if wait := <-waits; wait != [2]string{"gpu:GPU-b", "holder"} {
		t.Fatalf("onWait = %v, want GPU-b held by holder", wait)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled wait returned no error")
	}

	// Every key the cancelled waiter might have taken is free again, and
	// the holder's release frees its own.
	release()
	again, err := reconciler.acquireTransitionLocks(context.Background(), "next", []string{"gpu:GPU-a", "gpu:GPU-b", "gpu:GPU-c"},
		func(key, holder string) error {
			t.Fatalf("onWait(%s, %s) after every holder released", key, holder)
			return nil
		})
	if err != nil {
		t.Fatalf("acquireTransitionLocks() after release error = %v", err)
	}
	again()
	reconciler.mu.Lock()
	defer reconciler.mu.Unlock()
	if len(reconciler.transitionLockHolders) != 0 {
		t.Fatalf("holders left after every release: %v", reconciler.transitionLockHolders)
	}
}

func TestWaitingForGPUsMessageNamesWhatTheReplicaWaitsFor(t *testing.T) {
	cases := map[[2]string]string{
		{"gpu:GPU-abc", "replica-1"}: "Waiting for GPU GPU-abc: inference service replica replica-1 is starting on it",
		{"gpu:GPU-abc", ""}:          "Waiting for GPU GPU-abc: another replica is starting on it",
		{"group:pool-a", "x"}:        "Waiting for the exclusive resource group pool-a: another replica is starting in it",
	}
	for input, want := range cases {
		if got := waitingForGPUsMessage(input[0], input[1]); got != want {
			t.Errorf("waitingForGPUsMessage(%q, %q) = %q, want %q", input[0], input[1], got, want)
		}
	}
}
