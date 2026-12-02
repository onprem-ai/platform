// The GPU stacking tests: two replicas the desired state places on one GPU,
// each holding it by UUID, with per-replica attribution — driven through
// the wired reconciler. The admission, the attribution join, and the
// residual are pinned here end to end; the resolution-level cases live in
// gpu_allocation_test.go and the drain's survivor-sparing rule in
// drain_test.go.
package reconciliation

import (
	"context"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"sync"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// mutableHardwareSample is a hardware sample whose used bytes the test
// moves as replicas come and go, the way a real card's memory does.
type mutableHardwareSample struct {
	mu   sync.Mutex
	used uint64
}

func (s *mutableHardwareSample) sample(ctx context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
	s.mu.Lock()
	used := s.used
	s.mu.Unlock()
	return gpuHardwareSampleWithCapacity(96*1024*1024*1024, used)(ctx)
}

func (s *mutableHardwareSample) setUsed(bytes uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used = bytes
}

// mutableProcessSample is the per-PID GPU table the test fills as
// replicas start holding contexts, the way NVML's tables do.
type mutableProcessSample struct {
	mu        sync.Mutex
	processes map[string][]GPUProcessUsage
}

func (s *mutableProcessSample) sample(ctx context.Context) (map[string][]GPUProcessUsage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	processes := make(map[string][]GPUProcessUsage, len(s.processes))
	for gpuUUID, entries := range s.processes {
		processes[gpuUUID] = append([]GPUProcessUsage(nil), entries...)
	}
	return processes, nil
}

func (s *mutableProcessSample) set(gpuUUID string, entries []GPUProcessUsage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.processes == nil {
		s.processes = map[string][]GPUProcessUsage{}
	}
	s.processes[gpuUUID] = entries
}

// stackingSpec is one replica of the stacking scenario: a GPU container
// replica on GPU-abc, named as given.
func stackingSpec(replicaID string) *platformv1.InferenceServiceReplicaSpec {
	spec := gpuSpec()
	spec.InferenceServiceReplicaId = replicaID
	return spec
}

// TestGPUStackingOperatorScenario is the operator's exact scenario, wired:
// a 96 GiB GPU with a replica RUNNING (its attributed used ~7 GiB), a
// second replica on the same GPU is ADMITTED — the node admits by GPU UUID
// and never measures a share — and both serve, each status carrying its
// OWN attributed used VRAM and utilization, with the residual — the
// whole-GPU used minus the sum attributed — reported per card as the
// memory other processes hold.
func TestGPUStackingOperatorScenario(t *testing.T) {
	const gib = uint64(1024 * 1024 * 1024)
	hardware := &mutableHardwareSample{}
	processes := &mutableProcessSample{}
	executor := &fakeContainerExecutor{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   scriptedProbe(true, "200 OK"),
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                hardware.sample,
		GPUProcessSampler:             processes.sample,
	})

	// Revision 1: the first replica on the empty 96 GiB card reaches READY.
	first := stackingSpec("first-replica")
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(1, first)); err != nil {
		t.Fatalf("Reconcile() (first) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the first replica to reach READY")

	// The card now carries the first replica's ~7 GiB, attributed to its
	// own container's host process tree in the per-PID table — the init
	// process's 1 GiB beside the engine core child's 6 GiB — beside a
	// foreign process holding 2 GiB.
	hardware.setUsed(9 * gib)
	firstPID := executor.pidOfContainerIndex(1)
	firstCorePID := firstPID + 500 // the engine core the container's init spawned
	executor.setHostProcessTree("container-1", []int{firstPID, firstCorePID})
	processes.set("GPU-abc", []GPUProcessUsage{
		{
			ProcessID:                         firstPID,
			UsedMemoryBytes:                   usedBytesOf(int64(1 * gib)),
			SMUtilizationPercent:              utilizationOf(11),
			MemoryBandwidthUtilizationPercent: utilizationOf(4),
			EncoderUtilizationPercent:         utilizationOf(0),
			DecoderUtilizationPercent:         utilizationOf(0),
		},
		{
			ProcessID:                         firstCorePID,
			UsedMemoryBytes:                   usedBytesOf(int64(6 * gib)),
			SMUtilizationPercent:              utilizationOf(20),
			MemoryBandwidthUtilizationPercent: utilizationOf(8),
		},
		{
			ProcessID:       4242, // a process this inference node did not start
			UsedMemoryBytes: usedBytesOf(int64(2 * gib)),
		},
	})

	// Revision 2: the second replica asks for the same GPU. Nothing
	// refuses a GPU another replica holds, so both replicas serve.
	second := stackingSpec("second-replica")
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(2, first, second)); err != nil {
		t.Fatalf("Reconcile() (second) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		if len(statuses) != 2 {
			return false
		}
		for _, status := range statuses {
			if status.Phase != PhaseReady {
				return false
			}
		}
		return true
	}, "both replicas to share the GPU and reach READY")
	if got := executor.startedCount(); got != 2 {
		t.Fatalf("the replicas started %d workloads, want two serving", got)
	}

	// The card carries both replicas' shares beside the foreign process:
	// the first replica's split across its container's process tree (the
	// init's 1 GiB + the engine core's 6 GiB), the second's held by its
	// own single process — an image that spawned nothing beyond the init.
	secondPID := executor.pidOfContainerIndex(2)
	// The second replica's image spawned nothing beyond its init: the
	// walk's honest tree is the root alone.
	executor.setHostProcessTree("container-2", []int{secondPID})
	entries := []GPUProcessUsage{
		{
			ProcessID:                         firstPID,
			UsedMemoryBytes:                   usedBytesOf(int64(1 * gib)),
			SMUtilizationPercent:              utilizationOf(11),
			MemoryBandwidthUtilizationPercent: utilizationOf(4),
		},
		{
			ProcessID:                         firstCorePID,
			UsedMemoryBytes:                   usedBytesOf(int64(6 * gib)),
			SMUtilizationPercent:              utilizationOf(20),
			MemoryBandwidthUtilizationPercent: utilizationOf(8),
		},
		{
			ProcessID:                         secondPID,
			UsedMemoryBytes:                   usedBytesOf(int64(3 * gib)),
			SMUtilizationPercent:              utilizationOf(47),
			MemoryBandwidthUtilizationPercent: utilizationOf(23),
			EncoderUtilizationPercent:         utilizationOf(5),
			DecoderUtilizationPercent:         utilizationOf(2),
		},
		{
			ProcessID:       4242,
			UsedMemoryBytes: usedBytesOf(int64(2 * gib)),
		},
	}
	processes.set("GPU-abc", entries)
	hardware.setUsed(12 * gib)

	// The attribution join: each replica's status carries ITS OWN used VRAM
	// — the whole-GPU sample no longer stands in for it, and the first
	// replica's is the sum over its whole process tree — and the residual
	// (12 GiB whole − 10 GiB attributed) is reported per card.
	observation := reconciler.ObserveDetailed()
	byID := map[string]StatusObservation{}
	for _, status := range observation.Replicas {
		byID[status.InferenceServiceReplicaID] = status
	}
	if len(byID) != 2 {
		t.Fatalf("statuses = %d, want both replicas", len(byID))
	}
	firstAllocation := byID["first-replica"].GPUAllocations[0]
	if firstAllocation.VRAMUsedBytes != 7*gib {
		t.Fatalf("the first replica's attributed used = %d, want %d", firstAllocation.VRAMUsedBytes, 7*gib)
	}
	if firstAllocation.VRAMUsedByOtherProcessesBytes != 2*gib {
		t.Fatalf("the first replica's residual = %d, want the 2 GiB beyond both replicas", firstAllocation.VRAMUsedByOtherProcessesBytes)
	}
	secondAllocation := byID["second-replica"].GPUAllocations[0]
	if secondAllocation.VRAMUsedBytes != 3*gib {
		t.Fatalf("the second replica's attributed used = %d, want %d", secondAllocation.VRAMUsedBytes, 3*gib)
	}
	if secondAllocation.VRAMUsedByOtherProcessesBytes != 2*gib {
		t.Fatalf("the second replica's residual = %d, want the 2 GiB beyond both replicas", secondAllocation.VRAMUsedByOtherProcessesBytes)
	}

	// The utilization samples ride the wire: each replica's own process's
	// SM and memory-bandwidth shares, and the second's encode/decode.
	message, err := ToProtobufReplicaStatus(byID["second-replica"])
	if err != nil {
		t.Fatalf("ToProtobufReplicaStatus() error = %v", err)
	}
	allocation := message.GetGpuAllocations()[0]
	if allocation.GetSmUtilizationPercent() != 47 {
		t.Fatalf("sm utilization = %v, want the second replica's own 47", allocation.GetSmUtilizationPercent())
	}
	if allocation.GetMemoryBandwidthUtilizationPercent() != 23 {
		t.Fatalf("memory bandwidth utilization = %v, want 23", allocation.GetMemoryBandwidthUtilizationPercent())
	}
	if allocation.GetEncoderUtilizationPercent() != 5 || allocation.GetDecoderUtilizationPercent() != 2 {
		t.Fatalf("encoder/decoder utilization = %v/%v, want 5/2",
			allocation.GetEncoderUtilizationPercent(), allocation.GetDecoderUtilizationPercent())
	}
	if allocation.GetVramUsedBytes() != 3*gib || allocation.GetVramUsedByOtherProcessesBytes() != 2*gib {
		t.Fatalf("the wire allocation = %+v, want the attributed 3 GiB and the 2 GiB residual", allocation)
	}
	firstMessage, err := ToProtobufReplicaStatus(byID["first-replica"])
	if err != nil {
		t.Fatalf("ToProtobufReplicaStatus() error = %v", err)
	}
	firstWire := firstMessage.GetGpuAllocations()[0]
	if firstWire.GetSmUtilizationPercent() != 31 || firstWire.GetMemoryBandwidthUtilizationPercent() != 12 {
		t.Fatalf("the first replica's wire utilization = %v/%v, want 31/12",
			firstWire.GetSmUtilizationPercent(), firstWire.GetMemoryBandwidthUtilizationPercent())
	}
	if firstWire.GetEncoderUtilizationPercent() != 0 || firstWire.GetDecoderUtilizationPercent() != 0 {
		t.Fatalf("the first replica's wire encoder/decoder = %v/%v, want none sampled",
			firstWire.GetEncoderUtilizationPercent(), firstWire.GetDecoderUtilizationPercent())
	}
}

// TestGPUStackingAdmissionIgnoresTheModeField: the spec's GPU mode gates
// nothing at admission — a FULL-stamped ask and an unset one resolve
// identically; only MIG is refused, by the spec validation.
func TestGPUStackingAdmissionIgnoresTheModeField(t *testing.T) {
	full := stackingSpec("full-replica")
	full.GetGpu().Mode = platformv1.GpuMode_GPU_MODE_FULL
	unset := stackingSpec("unset-replica")
	unset.GetGpu().Mode = platformv1.GpuMode_GPU_MODE_UNSPECIFIED
	for _, spec := range []*platformv1.InferenceServiceReplicaSpec{full, unset} {
		replica, err := replicaSpecFromProtobuf(spec)
		if err != nil {
			t.Fatalf("mode %s: replicaSpecFromProtobuf() error = %v", spec.GetGpu().GetMode(), err)
		}
		devices, err := resolveGPUDevices(replica.InferenceServiceReplicaID, replica.GPU.GPUUUIDs, gpuDevices())
		if err != nil || len(devices) != 1 {
			t.Fatalf("mode %s: devices = %v, err = %v; want admission independent of the mode",
				spec.GetGpu().GetMode(), devices, err)
		}
	}
}

// pidOfContainerIndex returns the process id the fake executor assigned to
// the n-th started container, 1-based (container-1 → 1001).
func (f *fakeContainerExecutor) pidOfContainerIndex(index int) int {
	return 1000 + index
}

// TestRestartingAReplicaSparesACoTenantsEngineChild is the operator's
// deploy that sat in "Freeing GPU memory" until it timed out: a replica on a
// GPU it shares with a co-tenant is restarted, so the transition drains the
// GPU it released. The co-tenant keeps running, and its memory is held by its
// engine core, a CHILD of its container's init (vLLM's EngineCore), not by
// the init itself. The drain must spare the co-tenant's whole process tree;
// sparing the init alone counts the child's memory as not yet freed and the
// drain never finishes.
func TestRestartingAReplicaSparesACoTenantsEngineChild(t *testing.T) {
	const gib = uint64(1024 * 1024 * 1024)
	hardware := &mutableHardwareSample{}
	processes := &mutableProcessSample{}
	executor := &fakeContainerExecutor{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   scriptedProbe(true, "200 OK"),
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                hardware.sample,
		GPUProcessSampler:             processes.sample,
	})

	// The co-tenant starts first, alone, so it is the executor's first
	// container: two replicas started together race for the container ids.
	coTenant := stackingSpec("co-tenant")
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(1, coTenant)); err != nil {
		t.Fatalf("Reconcile() (co-tenant) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the co-tenant to reach READY")
	restarted := stackingSpec("restarted-replica")
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(2, coTenant, restarted)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	bothReady := func() bool {
		statuses := reconciler.Observe()
		if len(statuses) != 2 {
			return false
		}
		for _, status := range statuses {
			if status.Phase != PhaseReady {
				return false
			}
		}
		return true
	}
	testwait.Eventually(t, bothReady, "both replicas to share the GPU and reach READY")

	// The co-tenant's 9 GiB sits in its engine core, a child of its init;
	// the replica about to be restarted holds nothing on the GPU.
	coTenantInitPID := executor.pidOfContainerIndex(1)
	coTenantEngineCorePID := coTenantInitPID + 500
	executor.setHostProcessTree("container-1", []int{coTenantInitPID, coTenantEngineCorePID})
	processes.set("GPU-abc", []GPUProcessUsage{
		{ProcessID: coTenantEngineCorePID, UsedMemoryBytes: usedBytesOf(int64(9 * gib))},
	})
	hardware.setUsed(9 * gib)

	// Restart the second replica: it is its own predecessor, so its GPU is
	// drained before it starts again.
	restartedAgain := stackingSpec("restarted-replica")
	restartedAgain.RestartedAt = timestamppb.Now()
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(3, coTenant, restartedAgain)); err != nil {
		t.Fatalf("Reconcile() (restart) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		return executor.startedCount() == 3 && bothReady()
	}, "the restarted replica to start again past the drain, sparing the co-tenant's engine core")
	for _, status := range reconciler.Observe() {
		if status.Error != nil {
			t.Fatalf("replica %s failed: %+v", status.InferenceServiceReplicaID, status.Error)
		}
	}
}
