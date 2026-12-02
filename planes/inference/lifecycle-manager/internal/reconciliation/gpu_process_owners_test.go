package reconciliation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// gatedInspectExecutor is a container executor whose Inspect parks until
// the test closes gate, after signalling entered (capacity one, never
// blocking).
type gatedInspectExecutor struct {
	*fakeContainerExecutor
	entered chan struct{}
	gate    chan struct{}
}

func (e *gatedInspectExecutor) Inspect(ctx context.Context, runtime *ContainerRuntime) ([]ContainerStatusObservation, error) {
	select {
	case e.entered <- struct{}{}:
	default:
	}
	select {
	case <-e.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return e.fakeContainerExecutor.Inspect(ctx, runtime)
}

// Naming the processes on a replica's GPUs asks Docker about each replica,
// which can take as long as Docker does: the reconciler's mutex is not held
// meanwhile, so an observation of the node goes on.
func TestNamingTheGPUProcessesDoesNotHoldTheReconcilerWhileDockerAnswers(t *testing.T) {
	executor := &gatedInspectExecutor{
		fakeContainerExecutor: &fakeContainerExecutor{},
		entered:               make(chan struct{}, 1),
		gate:                  make(chan struct{}),
	}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		ModelWeightsRoot:  func() string { return "/mw" },
		ContainerExecutor: executor,
	})
	predecessor := newTrackedReplica(&ReplicaSpec{InferenceServiceReplicaID: "previous"}, 1, nil)
	predecessor.runtime = &ContainerRuntime{Containers: []containerRecordBoundary{{ContainerName: "engine", ContainerID: "container-1"}}}

	named := make(chan map[int]string, 1)
	go func() {
		owners, _ := reconciler.gpuProcessOwners(context.Background(), []*trackedReplica{predecessor}, "the previous replica")
		named <- owners
	}()
	t.Cleanup(func() {
		select {
		case <-executor.gate:
		default:
			close(executor.gate)
		}
	})
	<-executor.entered

	if !reconciler.mu.TryLock() {
		t.Fatal("the reconciler's mutex is held while Docker is asked about the replica's containers")
	}
	reconciler.mu.Unlock()
	reconciler.Observe()

	close(executor.gate)
	<-named
}

// failingInspectExecutor is a container executor Docker cannot answer for.
type failingInspectExecutor struct {
	*fakeContainerExecutor
}

func (e *failingInspectExecutor) Inspect(context.Context, *ContainerRuntime) ([]ContainerStatusObservation, error) {
	return nil, errors.New("___probe___ Docker answered 500: the daemon is restarting")
}

// A replica whose containers cannot be inspected names none of its
// processes, and the drain timeout's gpu_memory_holders says why, so the
// report does not leave support guessing whose memory a process held.
func TestADrainTimeoutSaysWhichReplicasProcessesCouldNotBeNamed(t *testing.T) {
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		ModelWeightsRoot:  func() string { return "/mw" },
		ContainerExecutor: &failingInspectExecutor{fakeContainerExecutor: &fakeContainerExecutor{}},
	})
	predecessor := newTrackedReplica(&ReplicaSpec{InferenceServiceReplicaID: "previous"}, 1, nil)
	predecessor.runtime = &ContainerRuntime{Containers: []containerRecordBoundary{{ContainerName: "engine", ContainerID: "container-1"}}}
	owners, failures := reconciler.gpuProcessOwners(context.Background(), []*trackedReplica{predecessor}, "the previous replica")
	want := "the containers of the previous replica previous could not be inspected, so their processes are not named: " +
		"___probe___ Docker answered 500: the daemon is restarting"
	if len(owners) != 0 || len(failures) != 1 || failures[0] != want {
		t.Fatalf("owners = %v, failures = %q, want none named and the failure %q", owners, failures, want)
	}

	held := uint64(30) * uint64(gib)
	processSampler := func(context.Context) (map[string][]GPUProcessUsage, error) {
		return map[string][]GPUProcessUsage{"GPU-abc": {{ProcessID: 4242, UsedMemoryBytes: &held}}}, nil
	}
	inputs := drainTestInputs(map[string]bool{"GPU-abc": true},
		wholeGPUSampler(map[string]int64{"GPU-abc": 31 * gib}), processSampler, nil, &scriptedReplicaClock{}, nil)
	inputs.ProcessOwners = owners
	inputs.ProcessOwnerFailures = failures
	var expired *replicaReconciliationError
	if !errors.As(drainGPUs(context.Background(), inputs), &expired) || expired.Code != drainTimeoutCode {
		t.Fatalf("error = %+v, want the drain timeout", expired)
	}
	if got := expired.Context[knownerrors.GPUMemoryHolders]; !strings.HasSuffix(got, "\n"+want) {
		t.Fatalf("gpu_memory_holders = %q, want it to end with %q", got, want)
	}
}
