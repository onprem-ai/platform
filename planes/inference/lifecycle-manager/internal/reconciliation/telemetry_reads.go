package reconciliation

import (
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// replicaTelemetryReads is what the node's metrics exposition and its
// telemetry sample read of the replicas, as the last status observation
// left it. The values are never changed after they are published, so
// every reader may share them.
type replicaTelemetryReads struct {
	gpuAttribution       ReplicaGPUAttribution
	gpuUsage             []*platformv1.ReplicaGpuUsage
	healthCheckDurations []ReplicaHealthCheckDuration
	containerProcesses   []ReplicaContainerProcess
	engineAddresses      []ReplicaEngineAddress
}

// publishTelemetryReadsLocked publishes the telemetry reads of one status
// observation, built from its own GPU attribution join. The caller holds
// the mutex.
func (r *ReplicaReconciler) publishTelemetryReadsLocked(join gpuAttributionJoin) {
	r.telemetryReads.Store(&replicaTelemetryReads{
		gpuAttribution:       replicaGPUAttributionOf(r.trackedReplicas, join),
		gpuUsage:             r.replicaGPUUsageLocked(join),
		healthCheckDurations: r.healthCheckDurationsLocked(),
		containerProcesses:   r.containerProcessesLocked(),
		engineAddresses:      r.engineAddressesLocked(),
	})
}

// readTelemetry answers one telemetry read without ever waiting for the
// reconciler mutex. With the mutex free it reads the current state through
// fresh; with the mutex taken it answers what the last status observation
// published (the zero value before the first one).
//
// A status observation holds the mutex while it inspects every replica's
// containers and waits for their health checks, which takes seconds on a
// node whose engines answer their health check slowly. The metrics
// exposition has two seconds to answer its scrape (telemetry.ScrapeInterval);
// a read that waited for the mutex lost every sample of every metric family
// while such replicas ran. So these reads never wait: values one
// observation old are a sample, a late answer is none.
//
// sync.Mutex.TryLock is rare for a reason: most uses hide a design that
// should not share the lock at all. Here it is the semantics wanted: read
// fresh when that costs no wait, and read the published values otherwise.
// A sync.RWMutex does not give that, because a read lock waits behind the
// observation's write lock all the same.
func readTelemetry[T any](r *ReplicaReconciler, fresh func() T, published func(*replicaTelemetryReads) T) T {
	if r.mu.TryLock() {
		defer r.mu.Unlock()
		return fresh()
	}
	if reads := r.telemetryReads.Load(); reads != nil {
		return published(reads)
	}
	var none T
	return none
}
