package reconciliation

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestAReleasedReplicaStampsWhatItUsed: forgetting a replica's runtime
// records the cached filesets it mounted and the model images it ran, once,
// with the release time; a replica whose spec names none records nothing.
func TestAReleasedReplicaStampsWhatItUsed(t *testing.T) {
	var calls [][]string
	var stampedAt time.Time
	reconciler := &ReplicaReconciler{
		recordLastUsed: func(_ context.Context, cachedFilesets []string, modelImageIDs []string, usedAt time.Time) error {
			calls = append(calls, append(slices.Clone(cachedFilesets), modelImageIDs...))
			stampedAt = usedAt
			return nil
		},
	}
	spec := &ReplicaSpec{
		InferenceServiceReplicaID: "replica-1",
		ModelWeightDirectories:    []string{"onprem-ai/model-a"},
		Containers: &containerExecution{Containers: []ContainerSpec{
			{Name: "engine", ModelImageID: "image-1", ModelWeightMounts: []ModelWeightMount{{ModelWeightDirectory: "onprem-ai/draft-b"}}},
		}},
	}
	before := time.Now()
	reconciler.forgetRuntime(context.Background(), &trackedReplica{spec: spec, runtime: &ContainerRuntime{}}, &ContainerRuntime{})
	if len(calls) != 1 || !slices.Equal(calls[0], []string{"onprem-ai/draft-b", "onprem-ai/model-a", "image-1"}) {
		t.Fatalf("recorded uses = %v, want the two filesets and the image once", calls)
	}
	if stampedAt.Before(before) {
		t.Fatalf("stamped at %s, before the release at %s", stampedAt, before)
	}

	reconciler.forgetRuntime(context.Background(), &trackedReplica{spec: &ReplicaSpec{InferenceServiceReplicaID: "adopted"}, runtime: &ContainerRuntime{}}, &ContainerRuntime{})
	if len(calls) != 1 {
		t.Fatalf("a replica naming nothing recorded %v", calls[1:])
	}
}
