package reconciliation

import "sort"

// ReplicaContainerProcess names one running replica's container and its own
// process, for the per-container resource series.
type ReplicaContainerProcess struct {
	InferenceServiceID        string
	InferenceServiceReplicaID string
	RoutingModelID            string
	ContainerName             string
	ProcessID                 int
}

// ContainerProcesses returns every tracked replica's containers that run a
// process, as the last observation's inspect named them, sorted by replica
// and container so an exposition built from it is byte-stable. A container
// not observed yet, or not running, is absent.
func (r *ReplicaReconciler) ContainerProcesses() []ReplicaContainerProcess {
	return readTelemetry(r, r.containerProcessesLocked,
		func(reads *replicaTelemetryReads) []ReplicaContainerProcess { return reads.containerProcesses })
}

// containerProcessesLocked builds the list. The caller holds the mutex.
func (r *ReplicaReconciler) containerProcessesLocked() []ReplicaContainerProcess {
	var processes []ReplicaContainerProcess
	for _, tracked := range r.trackedReplicas {
		for containerName, processID := range tracked.containerProcessIDs {
			if processID <= 0 {
				continue
			}
			processes = append(processes, ReplicaContainerProcess{
				InferenceServiceID:        tracked.spec.InferenceServiceID,
				InferenceServiceReplicaID: tracked.spec.InferenceServiceReplicaID,
				RoutingModelID:            tracked.spec.RoutingModelID,
				ContainerName:             containerName,
				ProcessID:                 processID,
			})
		}
	}
	sort.Slice(processes, func(i, j int) bool {
		if processes[i].InferenceServiceReplicaID != processes[j].InferenceServiceReplicaID {
			return processes[i].InferenceServiceReplicaID < processes[j].InferenceServiceReplicaID
		}
		return processes[i].ContainerName < processes[j].ContainerName
	})
	return processes
}
