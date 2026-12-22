// The metrics path's read seam over the per-replica GPU attribution join
// (gpu_attribution.go): the snapshot the node's Prometheus exposition
// renders its per-replica GPU series from. The join is the one the status
// observation runs — one implementation, two consumers — and this file
// only reads it: no reconciliation behavior lives here, and nothing the
// status path does changes.

package reconciliation

import (
	"context"
	"sort"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// ReplicaGPUProcessShare is one tracked replica's attributed share of one
// GPU through one of its processes: the used bytes and utilization samples
// the per-PID table attributed to that process alone. The status path sums
// a replica's shares into its GpuAllocation; the metrics path labels each
// share with its own process id, so one share is exactly one term of the
// replica's attributed total. A table entry that would not say how much
// memory the process holds contributes zero, the join's own convention.
type ReplicaGPUProcessShare struct {
	InferenceServiceReplicaID string
	InferenceServiceID        string
	// RoutingModelID is the model name clients send, the replica's
	// service's: the label every per-replica series carries, so the
	// history is queryable by model across redeploys.
	RoutingModelID string
	GPUUUID        string
	ProcessID      int
	// GPUInstanceID and ComputeInstanceID name the MIG instance the share
	// was attributed through. MIG partitions do not exist yet, so both are
	// always empty today: the exposition carries the labels from day one,
	// and correlating a share with its MIG instance is free when MIG lands.
	GPUInstanceID                     string
	ComputeInstanceID                 string
	UsedMemoryBytes                   uint64
	SMUtilizationPercent              float64
	MemoryBandwidthUtilizationPercent float64
	EncoderUtilizationPercent         float64
	DecoderUtilizationPercent         float64
}

// GPUOtherProcessesMemory is one GPU's residual: the whole-GPU sampled used
// bytes minus the sum attributed to this node's replicas — the memory other
// processes hold, foreign or not-yet-released. It is the per-card shape of
// the contract's vram_used_by_other_processes_bytes.
type GPUOtherProcessesMemory struct {
	GPUUUID string
	// VRAMUsedByOtherProcessesBytes is the residual; 0 when the attributed
	// sum covers the card, because no other-process memory is provable —
	// the same convention the status path reports.
	VRAMUsedByOtherProcessesBytes uint64
}

// ReplicaGPUAttribution is the snapshot the metrics path reads: one process
// share for every (tracked replica, GPU, process) the attribution join
// resolved, and one residual for every GPU the per-PID table sampled whose
// whole-GPU used memory was measured. A replica whose processes the tables
// did not name carries no share — the exposition emits nothing for it
// rather than zeros that lie — and a card without a whole-GPU sample or
// without a per-PID table carries no residual, for the same reason.
type ReplicaGPUAttribution struct {
	ProcessShares []ReplicaGPUProcessShare
	// OtherProcessesMemory carries one entry per sampled and measured GPU,
	// including a card no replica holds: its whole used memory is other
	// processes'.
	OtherProcessesMemory []GPUOtherProcessesMemory
}

// GetReplicaGPUAttribution snapshots the per-replica GPU attribution for
// the node's metrics exposition: the status observation's join
// (joinGPUAttribution) over fresh samples, joined on the process ids the
// last status observation found, at the granularity the exposition labels
// by process id. A sampler that fails reuses its last sample, so one failed
// read empties no exposition. It never waits for the reconciler mutex
// (readTelemetry): while a status observation holds it, the answer is that
// observation's own join.
func (r *ReplicaReconciler) GetReplicaGPUAttribution() ReplicaGPUAttribution {
	return readTelemetry(r,
		func() ReplicaGPUAttribution {
			return replicaGPUAttributionOf(r.trackedReplicas, r.joinGPUAttributionLocked(context.Background()))
		},
		func(reads *replicaTelemetryReads) ReplicaGPUAttribution { return reads.gpuAttribution })
}

// joinGPUAttributionLocked joins every tracked replica against fresh
// samples on the process ids the last status observation found
// (trackedReplica.gpuAttributionProcessIDs), so the telemetry sample and the
// metrics exposition ask Docker nothing: the status observation, every few
// seconds, is the one place that inspects. The caller holds the mutex.
func (r *ReplicaReconciler) joinGPUAttributionLocked(ctx context.Context) gpuAttributionJoin {
	processIDsByReplica := make(map[string]map[int]bool, len(r.trackedReplicas))
	for replicaID, tracked := range r.trackedReplicas {
		processIDsByReplica[replicaID] = tracked.gpuAttributionProcessIDs
	}
	return joinGPUAttribution(r.trackedReplicas, processIDsByReplica,
		r.sampledGPUMemoryLocked(ctx), r.sampledGPUProcessesLocked(ctx))
}

// replicaGPUAttributionOf is the join at the exposition's granularity: one
// share per (replica, GPU, process) the per-PID table named — a replica
// process the table did not name holds nothing provable on the card, and
// the exposition emits nothing for it rather than zeros that lie — and one
// residual per GPU the table sampled and the whole-GPU sample measured.
func replicaGPUAttributionOf(tracked map[string]*trackedReplica, join gpuAttributionJoin) ReplicaGPUAttribution {
	ids := make([]string, 0, len(tracked))
	for replicaID := range tracked {
		ids = append(ids, replicaID)
	}
	sort.Strings(ids)

	snapshot := ReplicaGPUAttribution{}
	for _, replicaID := range ids {
		replica := tracked[replicaID]
		processIDs := replica.gpuAttributionProcessIDs
		for _, gpuUUID := range replica.spec.GPU.GPUUUIDs {
			processes := join.gpuProcesses[gpuUUID]
			named := make([]int, 0, len(processIDs))
			for processID := range processIDs {
				for _, process := range processes {
					if process.ProcessID == processID {
						named = append(named, processID)
						break
					}
				}
			}
			sort.Ints(named)
			for _, processID := range named {
				share := attributeGPUMemory(processes, map[int]bool{processID: true})
				snapshot.ProcessShares = append(snapshot.ProcessShares, ReplicaGPUProcessShare{
					InferenceServiceReplicaID:         replica.spec.InferenceServiceReplicaID,
					InferenceServiceID:                replica.spec.InferenceServiceID,
					RoutingModelID:                    replica.spec.RoutingModelID,
					GPUUUID:                           gpuUUID,
					ProcessID:                         processID,
					UsedMemoryBytes:                   share.UsedBytes,
					SMUtilizationPercent:              share.SMUtilizationPercent,
					MemoryBandwidthUtilizationPercent: share.MemoryBandwidthUtilizationPercent,
					EncoderUtilizationPercent:         share.EncoderUtilizationPercent,
					DecoderUtilizationPercent:         share.DecoderUtilizationPercent,
				})
			}
		}
	}

	// The residual per card, over every GPU the per-PID table sampled and
	// the whole-GPU sample measured: the whole used bytes minus the join's
	// total attributed to this node's replicas. A card the table said
	// nothing about carries none — its whole-GPU reading could be this
	// node's own replicas' — and a card without a whole-GPU sample carries
	// none either, because no residual is provable for it.
	gpuUUIDs := make([]string, 0, len(join.gpuProcesses))
	for gpuUUID := range join.gpuProcesses {
		gpuUUIDs = append(gpuUUIDs, gpuUUID)
	}
	sort.Strings(gpuUUIDs)
	for _, gpuUUID := range gpuUUIDs {
		whole := measuredBytes(join.gpuMemory, gpuUUID)
		if whole == nil {
			continue
		}
		snapshot.OtherProcessesMemory = append(snapshot.OtherProcessesMemory, GPUOtherProcessesMemory{
			GPUUUID:                       gpuUUID,
			VRAMUsedByOtherProcessesBytes: residualOtherProcessesBytes(whole, join.totalsByGPU[gpuUUID]),
		})
	}
	return snapshot
}

// attributionProcessIDsLocked inspects one replica now for its join keys:
// a direct-process replica's engine process tree, a container replica's
// containers' full host process trees. The drain needs them at the moment
// it waits for a GPU to empty, so it cannot use the last observation's; the
// telemetry sample and the metrics exposition do. An inspect that fails is
// logged in full and yields no keys. The caller holds the mutex, so the
// executor field is read directly.
func (r *ReplicaReconciler) attributionProcessIDsLocked(ctx context.Context, tracked *trackedReplica) map[int]bool {
	if isDirectProcessReplica(tracked) {
		return r.directProcessIDsOf(tracked)
	}
	if r.containerExecutor == nil || tracked.runtime == nil {
		return nil
	}
	statuses, err := r.containerExecutor.Inspect(ctx, tracked.runtime)
	if err != nil {
		r.logger.Error("could not inspect the replica's containers for the GPU attribution",
			"replica_id", tracked.spec.InferenceServiceReplicaID, "error", err.Error())
		return nil
	}
	processIDs := map[int]bool{}
	for _, container := range statuses {
		if container.Pid > 0 {
			processIDs[container.Pid] = true
		}
		for _, processID := range container.HostProcessTree {
			if processID > 0 {
				processIDs[processID] = true
			}
		}
	}
	return processIDs
}

// ReplicaGPUUsage is every tracked replica's GPU allocation lines for one
// telemetry sample: the lines its status carries, from the same join over
// fresh samples, so the control plane keeps a short history of them beside
// the GPUs' own. A replica allocated no GPU is absent; the order is by
// replica id. It never waits for the reconciler mutex (readTelemetry). The
// lines are shared with other readers and must not be changed.
func (r *ReplicaReconciler) ReplicaGPUUsage() []*platformv1.ReplicaGpuUsage {
	return readTelemetry(r,
		func() []*platformv1.ReplicaGpuUsage {
			return r.replicaGPUUsageLocked(r.joinGPUAttributionLocked(context.Background()))
		},
		func(reads *replicaTelemetryReads) []*platformv1.ReplicaGpuUsage { return reads.gpuUsage })
}

// replicaGPUUsageLocked builds the GPU allocation lines from one join. The
// caller holds the mutex.
func (r *ReplicaReconciler) replicaGPUUsageLocked(join gpuAttributionJoin) []*platformv1.ReplicaGpuUsage {
	ids := make([]string, 0, len(r.trackedReplicas))
	for replicaID, tracked := range r.trackedReplicas {
		if len(tracked.spec.GPU.GPUUUIDs) > 0 {
			ids = append(ids, replicaID)
		}
	}
	sort.Strings(ids)
	lines := make([]*platformv1.ReplicaGpuUsage, 0, len(ids))
	for _, replicaID := range ids {
		line := &platformv1.ReplicaGpuUsage{InferenceServiceReplicaId: replicaID}
		for _, allocation := range join.allocationsOf(r.trackedReplicas[replicaID]) {
			line.GpuAllocations = append(line.GpuAllocations, toProtobufGpuAllocation(allocation))
		}
		lines = append(lines, line)
	}
	return lines
}
