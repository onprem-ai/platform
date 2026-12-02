package state_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

func TestModelWeightDirectoryRoundTrip(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	if _, err := store.Initialize(ctx, "", nil); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	jobID := "job-1"
	if err := store.UpsertModelWeightDirectory(ctx, "onprem-ai", "org--repo", "CONTENT_KIND_MODEL_WEIGHTS", &jobID, 7, nil); err != nil {
		t.Fatalf("UpsertModelWeightDirectory() error = %v", err)
	}
	if err := store.UpsertModelWeightDirectory(ctx, "onprem-ai", "another--model", "CONTENT_KIND_MODEL_WEIGHTS", nil, 7, nil); err != nil {
		t.Fatalf("UpsertModelWeightDirectory() error = %v", err)
	}

	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil {
		t.Fatalf("ListModelWeightDirectories() error = %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2", len(records))
	}
	// Ordered by provider then model weights cache key.
	if records[0].ModelWeightsCacheKey != "another--model" || records[1].ModelWeightsCacheKey != "org--repo" {
		t.Fatalf("order = %v, %v", records[0].ModelWeightsCacheKey, records[1].ModelWeightsCacheKey)
	}
	if records[1].DownloadJobID == nil || *records[1].DownloadJobID != "job-1" {
		t.Fatalf("download_job_id = %v, want job-1", records[1].DownloadJobID)
	}
	if records[1].DesiredStateRevision != 7 {
		t.Fatalf("revision = %d, want 7", records[1].DesiredStateRevision)
	}
	if records[0].CreatedAt.IsZero() || time.Since(records[0].CreatedAt) > time.Minute {
		t.Fatalf("created_at = %v, want a fresh timestamp", records[0].CreatedAt)
	}

	// An upsert refreshes the job id and revision without minting a new row.
	newJobID := "job-2"
	if err := store.UpsertModelWeightDirectory(ctx, "onprem-ai", "org--repo", "CONTENT_KIND_MODEL_WEIGHTS", &newJobID, 9, nil); err != nil {
		t.Fatalf("refreshing UpsertModelWeightDirectory() error = %v", err)
	}
	records, err = store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 2 {
		t.Fatalf("records = %d (err %v), want 2 after the refresh", len(records), err)
	}
	if records[1].DownloadJobID == nil || *records[1].DownloadJobID != "job-2" {
		t.Fatalf("download_job_id = %v, want job-2 after the refresh", records[1].DownloadJobID)
	}
	if records[1].DesiredStateRevision != 9 {
		t.Fatalf("revision = %d, want 9 after the refresh", records[1].DesiredStateRevision)
	}

	if err := store.DeleteModelWeightDirectory(ctx, "onprem-ai", "org--repo", nil); err != nil {
		t.Fatalf("DeleteModelWeightDirectory() error = %v", err)
	}
	records, err = store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %d (err %v), want 1 after the delete", len(records), err)
	}
}
