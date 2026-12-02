// The metrics path's read seam over the attribution join, driven through
// the wired reconciler the way the stacking scenario drives the status
// path: two replicas sharing one card — one attributed through its
// container's whole host process tree (its init process plus the engine
// core child it spawned), one through its single process — the residual
// per card, nothing for a replica whose processes the table stopped
// naming, and no residual for a card the per-PID table did not sample.
// The join itself is pinned by the status tests; this file pins that the
// snapshot the exposition reads is the same join's output, at the
// process-id granularity the exposition labels by.
package reconciliation

import (
	"context"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// attributionHardwareSample is a two-card hardware sample: the card the
// replicas share, and a second card the per-PID table will say nothing
// about, so the snapshot's unsampled-card rule has a case to pin.
func attributionHardwareSample(usedABC, usedDEF uint64) func(context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
	capacityBytes := uint64(96 * 1024 * 1024 * 1024)
	kind := domain.ComputeDeviceKindGPU
	vendor := "nvidia"
	providerABC := "GPU-abc"
	providerDEF := "GPU-def"
	return func(ctx context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
		return []domain.ComputeDevice{
			{
				ComputeDeviceID:  "GPU-abc",
				Kind:             &kind,
				Vendor:           &vendor,
				ProviderDeviceID: &providerABC,
				Memory:           &domain.ComputeDeviceMemory{CapacityBytes: &capacityBytes},
			},
			{
				ComputeDeviceID:  "GPU-def",
				Kind:             &kind,
				Vendor:           &vendor,
				ProviderDeviceID: &providerDEF,
				Memory:           &domain.ComputeDeviceMemory{CapacityBytes: &capacityBytes},
			},
		}, []domain.ComputeDeviceTelemetry{
			{ComputeDeviceID: "GPU-abc", MemoryUsedBytes: &usedABC},
			{ComputeDeviceID: "GPU-def", MemoryUsedBytes: &usedDEF},
		}, nil
	}
}

// TestGetReplicaGPUAttributionSnapshotsTheJoinPerProcess is the operator's
// stacking scenario read through the metrics seam: both replicas' shares —
// each labeled by one of its container's own processes (the first
// replica's two: its init process and the engine core child it spawned),
// carrying its own attributed bytes and utilization samples, the unsampled
// encoder/decoder carrying 0 (the fields' unknown convention) and the MIG
// instance ids empty — beside the per-card residual the whole-GPU sample
// carries beyond both replicas' attributed sum. The second card, measured
// but never sampled by the per-PID table, carries no residual: nothing
// about its split is provable.
func TestGetReplicaGPUAttributionSnapshotsTheJoinPerProcess(t *testing.T) {
	const gib = uint64(1024 * 1024 * 1024)
	processes := &mutableProcessSample{}
	executor := &fakeContainerExecutor{}
	// The whole-GPU sample counts everything the card carries: 12 GiB
	// against the replicas' attributed 10 GiB, leaving the foreign 2 GiB.
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   scriptedProbe(true, "200 OK"),
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                attributionHardwareSample(12*gib, 1*gib),
		GPUProcessSampler:             processes.sample,
	})

	first := stackingSpec("first-replica")
	second := stackingSpec("second-replica")
	second.InferenceServiceId = "svc-b"
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(1, first)); err != nil {
		t.Fatalf("Reconcile() (first) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the first replica to reach READY")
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

	// The card carries both replicas' shares beside a foreign process, and
	// the whole-GPU sample counts all of it. The first replica's container
	// spawned an engine core child, so its 7 GiB is split across its
	// process tree; the second's image spawned nothing, so its tree is the
	// root alone.
	firstPID := executor.pidOfContainerIndex(1)
	firstCorePID := firstPID + 500 // the engine core the container's init spawned
	executor.setHostProcessTree("container-1", []int{firstPID, firstCorePID})
	secondPID := executor.pidOfContainerIndex(2)
	executor.setHostProcessTree("container-2", []int{secondPID})
	processes.set("GPU-abc", []GPUProcessUsage{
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
			ProcessID:       4242, // a process this inference node did not start
			UsedMemoryBytes: usedBytesOf(int64(2 * gib)),
		},
	})

	// The metrics exposition joins on the process ids the last status
	// observation found, never inspecting the containers itself: before an
	// observation sees the engine core child, only the init processes the
	// first observation found are joined.
	inspectsBefore := executor.inspectCalls()
	stale := reconciler.GetReplicaGPUAttribution()
	if executor.inspectCalls() != inspectsBefore {
		t.Fatalf("the metrics snapshot inspected the containers itself (%d inspects); it joins on the status observation's",
			executor.inspectCalls()-inspectsBefore)
	}
	for _, share := range stale.ProcessShares {
		if share.ProcessID == firstCorePID {
			t.Fatalf("the snapshot joined the engine core before any observation found it: %+v", stale.ProcessShares)
		}
	}
	reconciler.ObserveDetailed()

	snapshot := reconciler.GetReplicaGPUAttribution()
	if len(snapshot.ProcessShares) != 3 {
		t.Fatalf("process shares = %+v, want one per (replica, process): two for the first replica's tree, one for the second",
			snapshot.ProcessShares)
	}
	firstShare := snapshot.ProcessShares[0]
	if firstShare.InferenceServiceReplicaID != "first-replica" || firstShare.InferenceServiceID != "svc" ||
		firstShare.GPUUUID != "GPU-abc" || firstShare.ProcessID != firstPID {
		t.Fatalf("the first share's identity = %+v, want the first replica's init process on GPU-abc", firstShare)
	}
	if firstShare.UsedMemoryBytes != 1*gib || firstShare.SMUtilizationPercent != 11 ||
		firstShare.MemoryBandwidthUtilizationPercent != 4 {
		t.Fatalf("the first share's attributed sample = %+v, want the 1 GiB/11/4 its init process holds", firstShare)
	}
	if firstShare.EncoderUtilizationPercent != 0 || firstShare.DecoderUtilizationPercent != 0 {
		t.Fatalf("the first share's unsampled encoder/decoder = %v/%v, want the fields' 0 convention",
			firstShare.EncoderUtilizationPercent, firstShare.DecoderUtilizationPercent)
	}
	if firstShare.GPUInstanceID != "" || firstShare.ComputeInstanceID != "" {
		t.Fatalf("the first share's MIG instance ids = %q/%q, want empty until MIG exists",
			firstShare.GPUInstanceID, firstShare.ComputeInstanceID)
	}
	firstCoreShare := snapshot.ProcessShares[1]
	if firstCoreShare.InferenceServiceReplicaID != "first-replica" || firstCoreShare.ProcessID != firstCorePID {
		t.Fatalf("the engine core share's identity = %+v, want the first replica's engine core child", firstCoreShare)
	}
	if firstCoreShare.UsedMemoryBytes != 6*gib || firstCoreShare.SMUtilizationPercent != 20 ||
		firstCoreShare.MemoryBandwidthUtilizationPercent != 8 {
		t.Fatalf("the engine core share's attributed sample = %+v, want the 6 GiB/20/8 it holds", firstCoreShare)
	}
	secondShare := snapshot.ProcessShares[2]
	if secondShare.InferenceServiceReplicaID != "second-replica" || secondShare.InferenceServiceID != "svc-b" ||
		secondShare.ProcessID != secondPID {
		t.Fatalf("the second share's identity = %+v, want the second replica's own process", secondShare)
	}
	if secondShare.UsedMemoryBytes != 3*gib || secondShare.SMUtilizationPercent != 47 ||
		secondShare.MemoryBandwidthUtilizationPercent != 23 ||
		secondShare.EncoderUtilizationPercent != 5 || secondShare.DecoderUtilizationPercent != 2 {
		t.Fatalf("the second share's attributed sample = %+v, want the 3 GiB/47/23/5/2 its process holds", secondShare)
	}
	// The residual per card: 12 GiB whole − 10 GiB attributed = the foreign
	// 2 GiB on the sampled card, and no entry for the unsampled second card.
	if len(snapshot.OtherProcessesMemory) != 1 {
		t.Fatalf("other-processes memory = %+v, want the sampled card only", snapshot.OtherProcessesMemory)
	}
	if snapshot.OtherProcessesMemory[0].GPUUUID != "GPU-abc" ||
		snapshot.OtherProcessesMemory[0].VRAMUsedByOtherProcessesBytes != 2*gib {
		t.Fatalf("the sampled card's residual = %+v, want the foreign 2 GiB on GPU-abc", snapshot.OtherProcessesMemory[0])
	}

	// The status path and the metrics path read one join: each replica's
	// attributed total is the sum of its shares, and the status's residual
	// is the snapshot's.
	observation := reconciler.ObserveDetailed()
	byID := map[string]StatusObservation{}
	for _, status := range observation.Replicas {
		byID[status.InferenceServiceReplicaID] = status
	}
	if byID["first-replica"].GPUAllocations[0].VRAMUsedBytes != firstShare.UsedMemoryBytes+firstCoreShare.UsedMemoryBytes ||
		byID["second-replica"].GPUAllocations[0].VRAMUsedBytes != secondShare.UsedMemoryBytes {
		t.Fatalf("the status path's attributed totals disagree with the snapshot's shares: %+v / %+v",
			byID["first-replica"].GPUAllocations[0], byID["second-replica"].GPUAllocations[0])
	}
	if byID["first-replica"].GPUAllocations[0].VRAMUsedByOtherProcessesBytes !=
		snapshot.OtherProcessesMemory[0].VRAMUsedByOtherProcessesBytes {
		t.Fatalf("the status path's residual = %d, want the snapshot's %d",
			byID["first-replica"].GPUAllocations[0].VRAMUsedByOtherProcessesBytes,
			snapshot.OtherProcessesMemory[0].VRAMUsedByOtherProcessesBytes)
	}

	// The second replica's process leaves the table — its engine released
	// its context: no share for it (never zeros that lie), the first
	// replica's tree keeps both its shares, and the residual absorbs what
	// the table no longer attributes to this node's replicas.
	processes.set("GPU-abc", []GPUProcessUsage{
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
	})
	snapshot = reconciler.GetReplicaGPUAttribution()
	if len(snapshot.ProcessShares) != 2 ||
		snapshot.ProcessShares[0].ProcessID != firstPID || snapshot.ProcessShares[1].ProcessID != firstCorePID {
		t.Fatalf("process shares after the release = %+v, want only the first replica's tree", snapshot.ProcessShares)
	}
	if snapshot.OtherProcessesMemory[0].VRAMUsedByOtherProcessesBytes != 5*gib {
		t.Fatalf("the residual after the release = %d, want the 5 GiB beyond the first replica's attributed 7 GiB",
			snapshot.OtherProcessesMemory[0].VRAMUsedByOtherProcessesBytes)
	}
}

// TestReplicaGPUUsageCarriesTheStatusLinesPerReplica pins the telemetry
// sample's replica lines against the same stacking scenario: one line per
// replica holding a GPU, keyed by its replica id, each GPU's line the one
// its status carries (its own summed share, the card's residual).
func TestReplicaGPUUsageCarriesTheStatusLinesPerReplica(t *testing.T) {
	const gib = uint64(1024 * 1024 * 1024)
	processes := &mutableProcessSample{}
	executor := &fakeContainerExecutor{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   scriptedProbe(true, "200 OK"),
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                attributionHardwareSample(12*gib, 1*gib),
		GPUProcessSampler:             processes.sample,
	})
	first := stackingSpec("first-replica")
	second := stackingSpec("second-replica")
	second.InferenceServiceId = "svc-b"
	// One after the other, so container 1 is the first replica's and
	// container 2 the second's.
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(1, first)); err != nil {
		t.Fatalf("Reconcile() (first) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the first replica to reach READY")
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(2, first, second)); err != nil {
		t.Fatalf("Reconcile() (second) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 2 && statuses[0].Phase == PhaseReady && statuses[1].Phase == PhaseReady
	}, "both replicas to reach READY")
	firstPID := executor.pidOfContainerIndex(1)
	executor.setHostProcessTree("container-1", []int{firstPID})
	secondPID := executor.pidOfContainerIndex(2)
	executor.setHostProcessTree("container-2", []int{secondPID})
	processes.set("GPU-abc", []GPUProcessUsage{
		{ProcessID: firstPID, UsedMemoryBytes: usedBytesOf(int64(7 * gib)),
			SMUtilizationPercent: utilizationOf(31), MemoryBandwidthUtilizationPercent: utilizationOf(12)},
		{ProcessID: secondPID, UsedMemoryBytes: usedBytesOf(int64(3 * gib)),
			SMUtilizationPercent: utilizationOf(47), MemoryBandwidthUtilizationPercent: utilizationOf(23)},
	})
	// The status observation finds each replica's processes; the telemetry
	// sample joins on them without asking Docker again.
	statusLines := map[string]float64{}
	for _, status := range reconciler.ObserveDetailed().Replicas {
		statusLines[status.InferenceServiceReplicaID] = status.GPUAllocations[0].SMUtilizationPercent
	}
	inspectsBefore := executor.inspectCalls()

	lines := reconciler.ReplicaGPUUsage()

	if executor.inspectCalls() != inspectsBefore {
		t.Fatalf("the telemetry sample inspected the containers itself (%d inspects)", executor.inspectCalls()-inspectsBefore)
	}

	if len(lines) != 2 {
		t.Fatalf("lines = %d, want one per replica holding a GPU", len(lines))
	}
	byReplica := map[string]float64{}
	for _, line := range lines {
		if len(line.GetGpuAllocations()) != 1 || line.GetGpuAllocations()[0].GetGpuUuid() != "GPU-abc" {
			t.Fatalf("replica %s lines = %+v, want its one GPU", line.GetInferenceServiceReplicaId(), line.GetGpuAllocations())
		}
		allocation := line.GetGpuAllocations()[0]
		byReplica[line.GetInferenceServiceReplicaId()] = allocation.GetSmUtilizationPercent()
		if allocation.GetVramUsedByOtherProcessesBytes() != 2*gib {
			t.Errorf("replica %s residual = %d, want the card's 2 GiB beyond both shares",
				line.GetInferenceServiceReplicaId(), allocation.GetVramUsedByOtherProcessesBytes())
		}
	}
	if byReplica["first-replica"] != 31 || byReplica["second-replica"] != 47 {
		t.Fatalf("SM per replica = %v, want each replica's own share", byReplica)
	}
	// The same join as the status: the same numbers.
	for replicaID, sm := range statusLines {
		if byReplica[replicaID] != sm {
			t.Fatalf("telemetry SM for %s = %v, the status says %v", replicaID, byReplica[replicaID], sm)
		}
	}
}
