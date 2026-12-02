package modelweights

import (
	"context"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
)

func TestStoreAdapterDelegatesEveryOperation(t *testing.T) {
	queueStore, err := downloadqueue.Open(filepath.Join(t.TempDir(), ".downloads.sqlite"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = queueStore.Close() })

	adapter := NewStoreAdapter(queueStore)
	ctx := context.Background()

	// Enqueue through the raw store, then exercise every adapter operation.
	Job, err := queueStore.Enqueue(onpremAiQueueSource("model"), "/dest")
	if err != nil {
		t.Fatalf("Enqueue() error = %v", err)
	}
	jobID := Job.ID

	// Claim through the adapter.
	job, token, err := adapter.Claim("test-worker", 120)
	if err != nil {
		t.Fatalf("Claim() error = %v", err)
	}
	if job.ID != jobID {
		t.Fatalf("claimed = %q, want %q", job.ID, jobID)
	}
	if token == "" {
		t.Fatal("Claim() returned an empty token")
	}

	// Heartbeat.
	renewed, err := adapter.Heartbeat(jobID, token, 120)
	if err != nil || !renewed {
		t.Fatalf("Heartbeat() = %v, %v", renewed, err)
	}

	// CancellationRequested (false: no cancel was requested).
	requested, err := adapter.CancellationRequested(jobID, token)
	if err != nil || requested {
		t.Fatalf("CancellationRequested() = %v, %v", requested, err)
	}

	// Get through the adapter.
	fetched, err := adapter.Get(ctx, jobID)
	if err != nil || fetched.ID != jobID {
		t.Fatalf("Get() = %+v, %v", fetched, err)
	}

	// SaveSnapshot through the adapter.
	sha := "abc123"
	snapshot := SnapshotData{
		Repository:     "model",
		SnapshotSHA256: "sha256:snap",
		Files: []SnapshotFile{{
			ObjectPath: "file.bin", RelativePath: "file.bin",
			Size: 100, SourceID: "src", SHA256: &sha,
		}},
	}
	if err := adapter.SaveSnapshot(jobID, token, snapshot); err != nil {
		t.Fatalf("SaveSnapshot() error = %v", err)
	}

	// Files through the adapter.
	files, err := adapter.Files(ctx, jobID)
	if err != nil {
		t.Fatalf("Files() error = %v", err)
	}
	if len(files) != 1 || files[0].RelativePath != "file.bin" {
		t.Fatalf("files = %+v, want one file.bin", files)
	}

	// PrepareChunks + CompletedChunks.
	if err := adapter.PrepareChunks(ctx, files[0].ID, token, 100, 64); err != nil {
		t.Fatalf("PrepareChunks() error = %v", err)
	}
	completed, err := adapter.CompletedChunks(ctx, files[0].ID)
	if err != nil {
		t.Fatalf("CompletedChunks() error = %v", err)
	}
	if len(completed) != 0 {
		t.Fatalf("completed = %d, want 0 fresh", len(completed))
	}

	// RecordProgress.
	if err := adapter.RecordProgress(ctx, files[0].ID, token, 0, 64, nil); err != nil {
		t.Fatalf("RecordProgress() error = %v", err)
	}

	// RecordError with redaction (the URL must be redacted before persisting).
	if err := adapter.RecordError(ctx, jobID, token, &files[0].ID, nil,
		"TestError", "failed from https://signed.example.com/path", true, nil, nil, nil); err != nil {
		t.Fatalf("RecordError() error = %v", err)
	}

	// UpdateFile.
	if err := adapter.UpdateFile(ctx, files[0].ID, token, "completed", 100, &sha); err != nil {
		t.Fatalf("UpdateFile() error = %v", err)
	}

	// MarkVerifying.
	if err := adapter.MarkVerifying(ctx, jobID, token); err != nil {
		t.Fatalf("MarkVerifying() error = %v", err)
	}

	// RecordJobError.
	if err := adapter.RecordJobError(jobID, token, "TestError", "job-level failure", false); err != nil {
		t.Fatalf("RecordJobError() error = %v", err)
	}

	// Finish.
	completedState := "completed"
	message := "done"
	if err := adapter.Finish(jobID, token, "completed", &completedState, &message); err != nil {
		t.Fatalf("Finish() error = %v", err)
	}

	// List through the embedded store.
	jobs, err := queueStore.List(10)
	if err != nil || len(jobs) != 1 || jobs[0].State != "completed" {
		t.Fatalf("List() = %+v (err %v), want the completed job", jobs, err)
	}
}

func TestStoreAdapterScheduleRetryAndRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queueStore, err := downloadqueue.Open(filepath.Join(t.TempDir(), ".downloads.sqlite"))
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}
		t.Cleanup(func() { _ = queueStore.Close() })
		adapter := NewStoreAdapter(queueStore)

		// Enqueue and claim.
		Job, _ := queueStore.Enqueue(onpremAiQueueSource("m"), "/d")
		_, token, _ := adapter.Claim("w", 120)

		// ScheduleRetry: the job goes to retry_wait with the backoff.
		if err := adapter.ScheduleRetry(Job.ID, token, 0.001, "TestError", "temporary"); err != nil {
			t.Fatalf("ScheduleRetry() error = %v", err)
		}
		job, _ := adapter.Get(context.Background(), Job.ID)
		if job.State != "retry_wait" {
			t.Fatalf("state after ScheduleRetry = %q, want retry_wait", job.State)
		}

		// Cross the retry boundary using virtual time.
		synctest.Sleep(time.Millisecond)
		_, token2, _ := adapter.Claim("w2", 120)
		if err := adapter.Release(Job.ID, token2); err != nil {
			t.Fatalf("Release() error = %v", err)
		}
		job, _ = adapter.Get(context.Background(), Job.ID)
		if job.State != "queued" {
			t.Fatalf("state after Release = %q, want queued", job.State)
		}
	})
}

func TestStoreAdapterResetFile(t *testing.T) {
	queueStore, err := downloadqueue.Open(filepath.Join(t.TempDir(), ".downloads.sqlite"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = queueStore.Close() })
	adapter := NewStoreAdapter(queueStore)

	// Enqueue, claim, and save a snapshot to create file rows.
	Job, _ := queueStore.Enqueue(onpremAiQueueSource("m"), "/d")
	_, token, _ := adapter.Claim("w", 120)
	sha := "abc"
	snapshot := SnapshotData{
		Repository: "m", SnapshotSHA256: "sha256:x",
		Files: []SnapshotFile{{ObjectPath: "f.bin", RelativePath: "f.bin", Size: 10, SourceID: "s", SHA256: &sha}},
	}
	_ = adapter.SaveSnapshot(Job.ID, token, snapshot)
	files, _ := adapter.Files(context.Background(), Job.ID)

	// Mark the file completed, then reset it with integrity_failure=true:
	// the file goes to failed (the integrity counter was incremented).
	_ = adapter.UpdateFile(context.Background(), files[0].ID, token, "completed", 10, &sha)
	if err := adapter.ResetFile(context.Background(), files[0].ID, token,
		"checksum_mismatch", "Final SHA-256 verification failed"); err != nil {
		t.Fatalf("ResetFile(integrity) error = %v", err)
	}
	files, _ = adapter.Files(context.Background(), Job.ID)
	if files[0].State != "failed" {
		t.Fatalf("state after integrity reset = %q, want failed", files[0].State)
	}
}
