package reconciliation

import (
	"sort"
	"time"
)

// ReplicaHealthCheckDuration is how long the last health check of one
// running replica's container took. A check that passes but slowly is the
// early sign of an engine stuck behind a busy scheduler or a hung worker:
// on engines whose health endpoint runs a one-token generation (SGLang), it
// measures the path a real request takes.
type ReplicaHealthCheckDuration struct {
	InferenceServiceID        string
	InferenceServiceReplicaID string
	RoutingModelID            string
	ContainerName             string
	Duration                  time.Duration
}

// HealthCheckDurations returns the last health check duration of every
// running replica's probed container, sorted by replica and container so an
// exposition built from it is byte-stable. A container not probed since the
// replica became ready is absent, never a zero.
func (r *ReplicaReconciler) HealthCheckDurations() []ReplicaHealthCheckDuration {
	return readTelemetry(r, r.healthCheckDurationsLocked,
		func(reads *replicaTelemetryReads) []ReplicaHealthCheckDuration { return reads.healthCheckDurations })
}

// healthCheckDurationsLocked builds the list. The caller holds the mutex.
func (r *ReplicaReconciler) healthCheckDurationsLocked() []ReplicaHealthCheckDuration {
	var durations []ReplicaHealthCheckDuration
	for _, tracked := range r.trackedReplicas {
		if tracked.phase != PhaseReady {
			continue
		}
		for containerName, duration := range tracked.lastProbeDuration {
			durations = append(durations, ReplicaHealthCheckDuration{
				InferenceServiceID:        tracked.spec.InferenceServiceID,
				InferenceServiceReplicaID: tracked.spec.InferenceServiceReplicaID,
				RoutingModelID:            tracked.spec.RoutingModelID,
				ContainerName:             containerName,
				Duration:                  duration,
			})
		}
	}
	sort.Slice(durations, func(i, j int) bool {
		if durations[i].InferenceServiceReplicaID != durations[j].InferenceServiceReplicaID {
			return durations[i].InferenceServiceReplicaID < durations[j].InferenceServiceReplicaID
		}
		return durations[i].ContainerName < durations[j].ContainerName
	})
	return durations
}
