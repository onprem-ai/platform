// The per-replica GPU attribution join: which of a GPU's processes belong
// to which replica, so each replica's status carries ITS OWN used VRAM and
// utilization and the card's residual — the whole-GPU used minus the sum
// attributed to this node's replicas — is reported honestly as the memory
// other processes hold. This is the foundation the operator named for the
// later soft limits: per-replica used-VRAM and utilization visibility.
//
// The join is by process id. A container replica's processes are its
// containers' full host process trees: Docker's inspect names each
// container's own process (State.Pid, the root), and the host walk
// (internal/containers.HostProcessTree) collects every descendant that
// process spawned — the engine core, workers, grandchildren — because the
// VRAM holder is usually a child of the init process, not the init itself.
// A direct-process replica's processes are its engine process's own tree,
// the same walk from the engine process id. The other side is the hardware
// provider's per-PID table — NVML's three tables (compute, MPS compute,
// graphics) with the per-process utilization sample attached — keyed by
// GPU UUID.

package reconciliation

import "context"

// GPUProcessUsage is one process one GPU's per-PID tables reported: the
// device memory it holds (nil when the table would not say how much) and
// its utilization sample (nil when this round carries none for it — a
// process with no activity in the sample window has no sample, which is a
// different fact from a zero one). A process holding contexts in several
// tables appears once per table, so a PID may occur several times with its
// memory split across the entries.
type GPUProcessUsage struct {
	ProcessID                         int
	UsedMemoryBytes                   *uint64
	SMUtilizationPercent              *float64
	MemoryBandwidthUtilizationPercent *float64
	EncoderUtilizationPercent         *float64
	DecoderUtilizationPercent         *float64
}

// GPUProcessSampler samples every GPU's per-PID table, keyed by GPU UUID.
// A GPU the sampler said nothing about is absent from the returned map, so
// "sampled and nobody holds it" (an empty slice) stays distinguishable from
// "not sampled". A provider with no per-PID table at all answers with an
// empty map — nothing can be attributed, which the status reports as 0, the
// field's unknown convention — rather than an error.
type GPUProcessSampler func(ctx context.Context) (map[string][]GPUProcessUsage, error)

// attributedGPUMemory is one replica's share of one GPU: the used bytes
// summed over its processes' table entries, and the utilization sample
// summed over its distinct processes and capped at 100 — the whole-GPU
// utilization is the union over all processes, so a replica's share is the
// union over its own.
type attributedGPUMemory struct {
	UsedBytes                         uint64
	SMUtilizationPercent              float64
	MemoryBandwidthUtilizationPercent float64
	EncoderUtilizationPercent         float64
	DecoderUtilizationPercent         float64
}

// attributeGPUMemory joins one GPU's per-PID table against one replica's
// process ids. Processes absent from the table contribute nothing — an
// engine that has not opened its context yet holds nothing — and nil used
// bytes on an entry contribute zero, the provider's notes carrying the gap
// on the paths that can ask.
func attributeGPUMemory(processes []GPUProcessUsage, processIDs map[int]bool) attributedGPUMemory {
	var attributed attributedGPUMemory
	utilizationByPID := make(map[int]GPUProcessUsage, len(processes))
	for _, process := range processes {
		if !processIDs[process.ProcessID] {
			continue
		}
		if process.UsedMemoryBytes != nil {
			attributed.UsedBytes += *process.UsedMemoryBytes
		}
		if _, seen := utilizationByPID[process.ProcessID]; !seen {
			utilizationByPID[process.ProcessID] = process
		}
	}
	for _, process := range utilizationByPID {
		if process.SMUtilizationPercent != nil {
			attributed.SMUtilizationPercent += *process.SMUtilizationPercent
		}
		if process.MemoryBandwidthUtilizationPercent != nil {
			attributed.MemoryBandwidthUtilizationPercent += *process.MemoryBandwidthUtilizationPercent
		}
		if process.EncoderUtilizationPercent != nil {
			attributed.EncoderUtilizationPercent += *process.EncoderUtilizationPercent
		}
		if process.DecoderUtilizationPercent != nil {
			attributed.DecoderUtilizationPercent += *process.DecoderUtilizationPercent
		}
	}
	attributed.SMUtilizationPercent = capUtilizationPercent(attributed.SMUtilizationPercent)
	attributed.MemoryBandwidthUtilizationPercent = capUtilizationPercent(attributed.MemoryBandwidthUtilizationPercent)
	attributed.EncoderUtilizationPercent = capUtilizationPercent(attributed.EncoderUtilizationPercent)
	attributed.DecoderUtilizationPercent = capUtilizationPercent(attributed.DecoderUtilizationPercent)
	return attributed
}

// capUtilizationPercent bounds a summed share at 100: per-process
// utilization is the fraction of the sample period a process's kernels were
// active, so a replica's union over its processes cannot usefully read
// above the whole GPU.
func capUtilizationPercent(percent float64) float64 {
	if percent > 100 {
		return 100
	}
	if percent < 0 {
		return 0
	}
	return percent
}

// residualOtherProcessesBytes is one GPU's honest remainder: the whole-GPU
// sampled used bytes minus the sum attributed to this node's replicas —
// the memory other processes hold, foreign or not-yet-released. A negative
// difference (the per-PID tables accounting slightly differently from the
// device-level sample) reads as zero: no other-process memory is provable.
// sampledUsedBytes nil means no whole-GPU sample, so nothing is provable
// either.
func residualOtherProcessesBytes(sampledUsedBytes *int64, attributedBytes uint64) uint64 {
	if sampledUsedBytes == nil || *sampledUsedBytes < 0 {
		return 0
	}
	whole := uint64(*sampledUsedBytes)
	if whole <= attributedBytes {
		return 0
	}
	return whole - attributedBytes
}

// gpuAttributionJoin is one round of the join over every tracked replica:
// each replica's attributed share per GPU it holds, every GPU's attributed
// total over this node's replicas, and the samples they were joined
// against. Built once by joinGPUAttribution, read by every consumer — the
// replica statuses, the telemetry sample, the metrics exposition — so the
// shares, the totals and the residual are one computation, never three.
type gpuAttributionJoin struct {
	// sharesByReplica is replica id → GPU UUID → the replica's share.
	sharesByReplica map[string]map[string]attributedGPUMemory
	// totalsByGPU sums every replica's attributed bytes per GPU: the
	// residual subtracts it from the whole-GPU sample.
	totalsByGPU  map[string]uint64
	gpuMemory    map[string]int64
	gpuProcesses map[string][]GPUProcessUsage
}

// joinGPUAttribution joins every replica's process ids (replica id → its
// processes; nil when none are known) against one per-PID sample. A
// replica is joined on every GPU its spec allocates it, whether or not its
// processes appear there: a share of zero is the fields' unknown
// convention.
func joinGPUAttribution(
	tracked map[string]*trackedReplica,
	processIDsByReplica map[string]map[int]bool,
	gpuMemory map[string]int64,
	gpuProcesses map[string][]GPUProcessUsage,
) gpuAttributionJoin {
	join := gpuAttributionJoin{
		sharesByReplica: make(map[string]map[string]attributedGPUMemory, len(tracked)),
		totalsByGPU:     map[string]uint64{},
		gpuMemory:       gpuMemory,
		gpuProcesses:    gpuProcesses,
	}
	for replicaID, replica := range tracked {
		shares := make(map[string]attributedGPUMemory, len(replica.spec.GPU.GPUUUIDs))
		for _, gpuUUID := range replica.spec.GPU.GPUUUIDs {
			share := attributeGPUMemory(gpuProcesses[gpuUUID], processIDsByReplica[replicaID])
			shares[gpuUUID] = share
			join.totalsByGPU[gpuUUID] += share.UsedBytes
		}
		join.sharesByReplica[replicaID] = shares
	}
	return join
}

// allocationsOf is one replica's GPU allocation lines from the join: its
// share of each GPU beside the GPU's residual.
func (join gpuAttributionJoin) allocationsOf(replica *trackedReplica) []gpuAllocationObservation {
	return attributedGPUAllocations(replica, join.sharesByReplica[replica.spec.InferenceServiceReplicaID],
		join.gpuMemory, join.gpuProcesses, join.totalsByGPU)
}
