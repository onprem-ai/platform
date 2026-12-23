// The replica output sources: what one tracked replica runs, as a console
// log follow reads it (docs/proposals/console-log-follow.md). The follow
// names a replica; the reconciler is the one place that knows whether the
// replica runs containers or an engine process, and which ones.

package reconciliation

import (
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
)

// EngineOutputSourceName is the output source a direct-process replica's
// engine lines carry: the contract's name for "the one engine process".
const EngineOutputSourceName = "engine"

// EngineOutputFollower is a direct-process engine's captured output
// (implemented by engines.Executor): the newest lines, then every later one
// (FollowOutput), or the captured lines alone (RecentOutput). Both answer
// engines.ErrOutputNotCaptured for an engine adopted after a restart of the
// inference node's service.
type EngineOutputFollower interface {
	FollowOutput(historyLineCount int) ([]string, *engines.OutputSubscription, error)
	RecentOutput() ([]engines.OutputLine, error)
}

// ReplicaContainerOutput is one container a container replica runs: the
// deploy profile's name for it (the output source) and the container
// engine's id (what is followed).
type ReplicaContainerOutput struct {
	ContainerName string
	ContainerID   string
}

// ReplicaOutputSources is what one replica runs right now. Tracked false:
// this node does not track the replica. Otherwise exactly one of
// Containers and Engine is set when something runs, and neither when the
// replica has no running workload (before its start, after its stop).
type ReplicaOutputSources struct {
	Tracked    bool
	Containers []ReplicaContainerOutput
	Engine     EngineOutputFollower
}

// ReplicaOutputSources answers what the replica runs, read under the
// reconciler mutex so the answer is one consistent moment: the containers of
// a container replica's current runtime, or the engine of a direct-process
// replica whose process is running. The answer is a snapshot; a follow that
// outlives it learns the workload ended from the source itself (the
// container's log ends, the engine's output closes).
func (r *ReplicaReconciler) ReplicaOutputSources(inferenceServiceReplicaID string) ReplicaOutputSources {
	r.mu.Lock()
	defer r.mu.Unlock()
	tracked, ok := r.trackedReplicas[inferenceServiceReplicaID]
	if !ok {
		return ReplicaOutputSources{}
	}
	sources := ReplicaOutputSources{Tracked: true}
	if tracked.directProcess != nil {
		if tracked.directProcess.executor.Running() {
			sources.Engine = tracked.directProcess.executor
		}
		return sources
	}
	if tracked.runtime != nil {
		for _, container := range tracked.runtime.Containers {
			sources.Containers = append(sources.Containers, ReplicaContainerOutput{
				ContainerName: container.ContainerName,
				ContainerID:   container.ContainerID,
			})
		}
	}
	return sources
}
