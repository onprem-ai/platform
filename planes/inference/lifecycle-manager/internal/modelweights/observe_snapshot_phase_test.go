package modelweights

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// The snapshot-phase observation regression test (a burn-in finding: a job
// sat 13+ minutes in `snapshotting` while the panel showed "waiting for
// the node"). It pins, over the REAL durable queue, the exact shape a
// snapshotting job reports — the job-state phase mapping, the status
// message, and the transfer observation — so the observation layer is
// provably not the blind window: a claimed job in
// the snapshot phase yields BOTH the live transfer the panel renders
// (TRANSFER_PHASE_DOWNLOADING, "Resolving file list") AND the tracked
// directory's RESOURCE_PHASE_IN_PROGRESS, with the transfer's resource id
// resolved through the tracked record (the panel's join key — an empty one
// is what renders as "Waiting for inference node").
func TestObserveReportsASnapshottingJobOverTheDurableQueue(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	queueStore, err := downloadqueue.Open(filepath.Join(root, ".downloads.sqlite"))
	if err != nil {
		t.Fatalf("queue Open() error = %v", err)
	}
	defer func() { _ = queueStore.Close() }()
	stateStore, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("state Open() error = %v", err)
	}
	defer func() { _ = stateStore.Close() }()
	if _, err := stateStore.Initialize(ctx, "", nil); err != nil {
		t.Fatalf("state Initialize() error = %v", err)
	}
	reconciler := NewReconciler(NewLocation(root), stateStore, nil)
	if err := reconciler.Initialize(ctx); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	queue := &realQueueAdapter{store: queueStore, root: root}
	reconciler.SetQueue(queue)

	// The tracked record the reconciler's addition path writes before the
	// job exists (reconcileAddition tracks first, so observe never reports
	// a transfer that names no model weight).
	if err := stateStore.UpsertModelWeightDirectory(ctx,
		"onprem-ai", "CohereLabs--cohere-transcribe", "CONTENT_KIND_MODEL_WEIGHTS", nil, 1, nil); err != nil {
		t.Fatalf("UpsertModelWeightDirectory() error = %v", err)
	}

	// Enqueue, then claim: the store's claim transitions the row to
	// `snapshotting` while the snapshot digest is unresolved — exactly the
	// live stalled phase.
	if _, err := queue.Enqueue(ctx,
		onpremAiJobSource("CohereLabs--cohere-transcribe"), "onprem-ai/CohereLabs--cohere-transcribe"); err != nil {
		t.Fatalf("Enqueue() error = %v", err)
	}
	claimed, _, err := queueStore.Claim("worker-1", 30)
	if err != nil {
		t.Fatalf("Claim() error = %v", err)
	}
	if claimed.State != JobStateSnapshotting {
		t.Fatalf("claimed state = %q, want %q", claimed.State, JobStateSnapshotting)
	}

	observation := reconciler.Observe()

	if len(observation.Transfers) != 1 {
		t.Fatalf("transfers = %d, want 1 for the snapshotting job", len(observation.Transfers))
	}
	transfer := observation.Transfers[0]
	if transfer.TransferID != claimed.ID {
		t.Fatalf("transfer id = %q, want the claimed job's %q", transfer.TransferID, claimed.ID)
	}
	if transfer.ResourceID != "CohereLabs--cohere-transcribe" {
		t.Fatalf("transfer resource id = %q, want the tracked record's model weights cache key (the panel's join key)", transfer.ResourceID)
	}
	if transfer.Phase != transferPhaseDownloading {
		t.Fatalf("transfer phase = %q, want %q (the snapshotting row)", transfer.Phase, transferPhaseDownloading)
	}
	if transfer.StatusMessage != "Resolving file list" {
		t.Fatalf("status message = %q, want the snapshotting row's %q", transfer.StatusMessage, "Resolving file list")
	}
	if transfer.CompletedBytes != 0 || transfer.TotalBytes != 0 || transfer.BytesPerSecond != 0 {
		t.Fatalf("transfer progress = %d/%d at %d B/s, want all zero before the file list resolves", transfer.CompletedBytes, transfer.TotalBytes, transfer.BytesPerSecond)
	}
	if transfer.StartedAt == nil {
		t.Fatal("transfer started_at is unset, want the claimed job's start (the panel orders transfers by their timestamps)")
	}
	if transfer.UpdatedAt.IsZero() {
		t.Fatal("transfer updated_at is unset, want the job row's progress timestamp")
	}

	if len(observation.Directories) != 1 {
		t.Fatalf("directories = %d, want the one tracked record", len(observation.Directories))
	}
	directory := observation.Directories[0]
	if directory.Phase != resourcePhaseInProgress {
		t.Fatalf("directory phase = %q, want %q (the snapshotting row)", directory.Phase, resourcePhaseInProgress)
	}
	if len(observation.ResourceResults) != 1 || observation.ResourceResults[0].Phase != resourcePhaseInProgress {
		t.Fatalf("resource results = %+v, want the IN_PROGRESS result the mapping carries", observation.ResourceResults)
	}
}
