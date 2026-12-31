package modelimages

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
)

func pausedSpecProto(reference string, paused bool) ImageSpecProto {
	spec := validSpecProto(reference)
	spec.Paused = paused
	return spec
}

// An operator's pause stops a running pull at once: it waits, reported
// paused with the progress it made, takes no pull slot, and a newer
// revision without the pause pulls it to the end.
func TestAnOperatorPauseStopsAPullUntilANewerRevisionResumesIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newFakeImageDockerClient()
		pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
		client.pullEvents[pinned] = []pullEvent{
			{Status: "Downloading", LayerID: "l1", Current: 1, Total: 10},
			{Status: "Download complete", LayerID: "l1"},
		}
		client.pullSizes[pinned] = 10
		client.pullGate = make(chan struct{})
		reconciler := NewReconciler(client, nil, nil)
		defer reconciler.Close()
		if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{pausedSpecProto("vllm/vllm-openai:v1", false)}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // the stream entered and waits for its first event

		if err := reconciler.Reconcile(context.Background(), 2, []ImageSpecProto{pausedSpecProto("vllm/vllm-openai:v1", true)}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		observation := reconciler.ObserveDetailed(context.Background())
		if len(observation.Transfers) != 1 {
			t.Fatalf("transfers while paused = %+v, want one", observation.Transfers)
		}
		paused := observation.Transfers[0]
		if paused.Phase != TransferPhasePaused || paused.StatusMessage != PausedMessage || paused.BytesPerSecond != 0 {
			t.Fatalf("transfer while paused = %+v, want paused with no throughput", paused)
		}
		if len(reconciler.pullSlots) != 0 {
			t.Fatalf("pull slots taken while paused = %d, want none", len(reconciler.pullSlots))
		}
		if client.pulledCount() != 1 {
			t.Fatalf("pulls while paused = %d, want the one stopped stream only", client.pulledCount())
		}

		client.pullGate = nil
		if err := reconciler.Reconcile(context.Background(), 3, []ImageSpecProto{pausedSpecProto("vllm/vllm-openai:v1", false)}); err != nil {
			t.Fatal(err)
		}
		waitSettled(t, reconciler, "vllm/vllm-openai:v1")
		if image := reconciler.ObserveDetailed(context.Background()).ModelImages[0]; image.Phase != resourcePhaseReady {
			t.Fatalf("after the resume: %q, want READY", image.Phase)
		}
		if client.pulledCount() != 2 {
			t.Fatalf("pulls = %d, want the stopped one and the one after the resume", client.pulledCount())
		}
	})
}

// An image the control plane lists paused from the start is never pulled
// while it stays paused.
func TestAnImageListedPausedIsNotPulled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newFakeImageDockerClient()
		reconciler := NewReconciler(client, nil, nil)
		defer reconciler.Close()
		if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{pausedSpecProto("vllm/vllm-openai:v1", true)}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if client.pulledCount() != 0 {
			t.Fatalf("pulls of a paused image = %d, want none", client.pulledCount())
		}
		transfers := reconciler.ObserveDetailed(context.Background()).Transfers
		if len(transfers) != 1 || transfers[0].Phase != TransferPhasePaused {
			t.Fatalf("transfers = %+v, want one paused", transfers)
		}
	})
}
