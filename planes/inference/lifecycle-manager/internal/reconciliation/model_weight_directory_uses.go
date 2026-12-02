// The model weight directories the running replicas use: the answer a model
// weight update's cleanup reads before it removes a replaced directory.

package reconciliation

import "time"

// ModelWeightDirectoryUse is one running replica's use of one model weight
// directory (`<provider>/<model weights cache key>`): when its workload resolved the
// directory's path (nil for a runtime this process adopted and did not
// start, whose start it cannot date), and whether the workload is an
// engine process on the host rather than a container.
type ModelWeightDirectoryUse struct {
	InferenceServiceReplicaID string
	ModelWeightDirectory      string
	ResolvedAt                *time.Time
	DirectProcess             bool
}

// ModelWeightDirectoryUses lists every model weight directory a replica
// with a runtime uses. An adopted replica's stand-in spec names no
// directory until the first reconcile replaces it with the real spec; until
// then the adopted replica is listed with an empty directory, which every
// directory counts as in use, so nothing it may hold is removed.
func (r *ReplicaReconciler) ModelWeightDirectoryUses() []ModelWeightDirectoryUse {
	r.mu.Lock()
	defer r.mu.Unlock()
	var uses []ModelWeightDirectoryUse
	for replicaID, tracked := range r.trackedReplicas {
		if tracked.runtime == nil && tracked.directProcess == nil {
			continue
		}
		var resolvedAt *time.Time
		if tracked.modelWeightsResolvedAt != nil {
			at := *tracked.modelWeightsResolvedAt
			resolvedAt = &at
		}
		directories := referencedWeightDirectories(tracked.spec)
		if len(directories) == 0 && tracked.modelWeightsResolvedAt == nil {
			uses = append(uses, ModelWeightDirectoryUse{
				InferenceServiceReplicaID: replicaID,
				DirectProcess:             tracked.spec.DirectProcess != nil,
			})
			continue
		}
		for _, directory := range directories {
			uses = append(uses, ModelWeightDirectoryUse{
				InferenceServiceReplicaID: replicaID,
				ModelWeightDirectory:      directory,
				ResolvedAt:                resolvedAt,
				DirectProcess:             tracked.spec.DirectProcess != nil,
			})
		}
	}
	return uses
}
