package modelweights

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
)

// int64Ptr is the test shorthand for the queue's optional columns.
func int64Ptr(value int64) *int64 { return &value }

// An active download's durable job row — completed_bytes, total_bytes,
// bytes_per_second, last_progress_at, started_at — must reach the transfer
// Observation and survive the protobuf mapping whole — the control plane's
// inventory renders nothing when they are dropped. The real durable store
// stands in for the queue so the row shape is the production one.
func TestTransferObservationCarriesAnActiveJobRowProgressThroughProtobuf(t *testing.T) {
	root := t.TempDir()
	store, err := downloadqueue.Open(filepath.Join(root, ".downloads.sqlite"))
	if err != nil {
		t.Fatalf("downloadqueue.Open() error = %v", err)
	}
	defer func() { _ = store.Close() }() // nothing actionable remains at test teardown

	destination := filepath.Join(root, "onprem-ai", "model")
	if _, err := store.Enqueue(onpremAiQueueSource("model"), destination); err != nil {
		t.Fatalf("Enqueue() error = %v", err)
	}
	claimed, token, err := store.Claim("worker-1", 30)
	if err != nil {
		t.Fatalf("Claim() error = %v", err)
	}
	if claimed.ID == "" {
		t.Fatal("Claim() returned no job")
	}
	if err := store.SaveSnapshot(claimed.ID, token, downloadqueue.ModelSnapshot{
		Repository:     "model",
		Files:          []downloadqueue.SnapshotFile{{ObjectPath: "objects/a", RelativePath: "a.bin", Size: 3000}, {ObjectPath: "objects/b", RelativePath: "b.bin", Size: 1000}},
		TotalBytes:     4000,
		SnapshotSHA256: "sha256:snapshot",
	}); err != nil {
		t.Fatalf("SaveSnapshot() error = %v", err)
	}
	files, err := store.Files(claimed.ID)
	if err != nil {
		t.Fatalf("Files() error = %v", err)
	}
	if err := store.RecordProgress(files[0].ID, token, 0, 2000, int64Ptr(500)); err != nil {
		t.Fatalf("RecordProgress() error = %v", err)
	}

	// The production boundary conversion, exactly as Queue.List performs it.
	jobs, err := store.List(10)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d, want the one download job", len(jobs))
	}
	job := jobToBoundary(jobs[0])
	if job.State != jobStateDownloading {
		t.Fatalf("job state = %q, want downloading", job.State)
	}

	Observation := transferObservation(job, "model", root)
	if Observation.Phase != transferPhaseDownloading {
		t.Fatalf("phase = %q, want DOWNLOADING", Observation.Phase)
	}
	if Observation.CompletedBytes != 2000 || Observation.TotalBytes != 4000 {
		t.Fatalf("bytes = %d/%d, want 2000/4000 from the job row", Observation.CompletedBytes, Observation.TotalBytes)
	}
	if Observation.ProgressPercent != 50 {
		t.Fatalf("percent = %d, want 50", Observation.ProgressPercent)
	}
	if Observation.BytesPerSecond != 500 {
		t.Fatalf("bytes_per_second = %d, want 500 from the job row", Observation.BytesPerSecond)
	}
	if Observation.StatusMessage != "Downloading 0 of 2 files" {
		t.Fatalf("status message = %q, want the file-counting line", Observation.StatusMessage)
	}
	if Observation.UpdatedAt.IsZero() {
		t.Fatal("updated_at is zero, want the job's last_progress_at")
	}
	if Observation.StartedAt == nil {
		t.Fatal("started_at is unset, want the job's started_at (the claim set it)")
	}
	if !Observation.UpdatedAt.After(Observation.StartedAt.Add(-time.Second)) {
		t.Fatalf("updated_at %v should be at or after started_at %v", Observation.UpdatedAt, *Observation.StartedAt)
	}

	message, err := ToProtobufTransferProgress(Observation)
	if err != nil {
		t.Fatalf("ToProtobufTransferProgress() error = %v", err)
	}
	if message.GetCompletedBytes() != 2000 || message.GetTotalBytes() != 4000 ||
		message.GetProgressPercent() != 50 || message.GetBytesPerSecond() != 500 {
		t.Fatalf("wire progress = %d/%d %d%% %d B/s, want the job row's numbers whole",
			message.GetCompletedBytes(), message.GetTotalBytes(), message.GetProgressPercent(), message.GetBytesPerSecond())
	}
	if message.GetUpdatedAt() == nil || message.GetUpdatedAt().AsTime().IsZero() {
		t.Fatal("wire updated_at is unset, want the job's progress timestamp")
	}
	if message.GetStartedAt() == nil || !message.GetStartedAt().AsTime().Equal(*Observation.StartedAt) {
		t.Fatalf("wire started_at = %v, want the job's started_at", message.GetStartedAt())
	}
	if message.GetStatusMessage() != "Downloading 0 of 2 files" {
		t.Fatalf("wire status message = %q", message.GetStatusMessage())
	}
}

// The progress mapping itself, pinned exactly: a completed job is a flat 100
// whatever the columns say, the percent is the floor of completed*100/total
// capped at 100, zero without a total, and bytes_per_second is reported only
// while downloading.
func TestTransferObservationProgressMappingIsPinned(t *testing.T) {
	startedAt := "2026-09-11T11:34:38.696972+00:00"
	lastProgressAt := "2026-09-11T11:48:04.982682+00:00"
	nextRetryAt := "2026-09-11T11:48:35.250000+00:00"
	cases := []struct {
		name             string
		job              Job
		wantPercent      uint32
		wantTotalBytes   int64
		wantSpeed        int64
		wantStartedSet   bool
		wantStatusLine   string
		wantNextRetrySet bool
	}{
		{
			name:        "downloading floors the percent",
			job:         Job{ID: "job-1", State: jobStateDownloading, CompletedBytes: 100, TotalBytes: int64Ptr(300), BytesPerSecond: int64Ptr(4096), LastProgressAt: lastProgressAt, StartedAt: &startedAt},
			wantPercent: 33, wantTotalBytes: 300, wantSpeed: 4096, wantStartedSet: true,
			wantStatusLine: "Downloading",
		},
		{
			name:        "downloading without a total reports zero percent",
			job:         Job{ID: "job-1", State: jobStateDownloading, CompletedBytes: 100, BytesPerSecond: int64Ptr(4096), LastProgressAt: lastProgressAt},
			wantPercent: 0, wantTotalBytes: 0, wantSpeed: 4096, wantStatusLine: "Downloading",
		},
		{
			name:        "completed is a flat 100 with no speed",
			job:         Job{ID: "job-1", State: jobStateCompleted, CompletedBytes: 300, TotalBytes: int64Ptr(300), BytesPerSecond: int64Ptr(4096), LastProgressAt: lastProgressAt, StartedAt: &startedAt},
			wantPercent: 100, wantTotalBytes: 300, wantSpeed: 0, wantStartedSet: true,
			wantStatusLine: "Downloaded",
		},
		{
			name:        "a speed outside downloading is zeroed",
			job:         Job{ID: "job-1", State: JobStateVerifying, CompletedBytes: 300, TotalBytes: int64Ptr(300), BytesPerSecond: int64Ptr(4096), LastProgressAt: lastProgressAt},
			wantPercent: 100, wantTotalBytes: 300, wantSpeed: 0, wantStatusLine: "Verifying checksums",
		},
		{
			name:        "retry_wait keeps its bytes but no speed and carries its next-retry deadline",
			job:         Job{ID: "job-1", State: JobStateRetryWait, CompletedBytes: 100, TotalBytes: int64Ptr(300), BytesPerSecond: int64Ptr(4096), LastProgressAt: lastProgressAt, NextRetryAt: &nextRetryAt},
			wantPercent: 33, wantTotalBytes: 300, wantSpeed: 0, wantStatusLine: "Waiting to retry: unknown error",
			wantNextRetrySet: true,
		},
		{
			name:        "queued before any snapshot has no total and no start",
			job:         Job{ID: "job-1", State: JobStateQueued, LastProgressAt: lastProgressAt},
			wantPercent: 0, wantTotalBytes: 0, wantSpeed: 0, wantStatusLine: "Queued",
		},
	}
	for _, testCase := range cases {
		Observation := transferObservation(testCase.job, "model", "/weights")
		if Observation.ProgressPercent != testCase.wantPercent {
			t.Errorf("%s: percent = %d, want %d", testCase.name, Observation.ProgressPercent, testCase.wantPercent)
		}
		if Observation.TotalBytes != testCase.wantTotalBytes {
			t.Errorf("%s: total = %d, want %d", testCase.name, Observation.TotalBytes, testCase.wantTotalBytes)
		}
		if Observation.BytesPerSecond != testCase.wantSpeed {
			t.Errorf("%s: bytes_per_second = %d, want %d", testCase.name, Observation.BytesPerSecond, testCase.wantSpeed)
		}
		if (Observation.StartedAt != nil) != testCase.wantStartedSet {
			t.Errorf("%s: started_at = %v, want set=%v", testCase.name, Observation.StartedAt, testCase.wantStartedSet)
		}
		if (Observation.NextRetryAt != nil) != testCase.wantNextRetrySet {
			t.Errorf("%s: next_retry_at = %v, want set=%v", testCase.name, Observation.NextRetryAt, testCase.wantNextRetrySet)
		}
		if Observation.StatusMessage != testCase.wantStatusLine {
			t.Errorf("%s: status = %q, want %q", testCase.name, Observation.StatusMessage, testCase.wantStatusLine)
		}
		if Observation.UpdatedAt.IsZero() {
			t.Errorf("%s: updated_at is zero, want the job's last_progress_at", testCase.name)
		}
	}

	// The waiting job's deadline rides as the exact parsed instant.
	waiting := transferObservation(Job{
		ID: "job-1", State: JobStateRetryWait, CompletedBytes: 100, TotalBytes: int64Ptr(300),
		LastProgressAt: lastProgressAt, NextRetryAt: &nextRetryAt,
	}, "model", "/weights")
	wantDeadline, err := time.Parse("2006-01-02T15:04:05.000000-07:00", nextRetryAt)
	if err != nil {
		t.Fatal(err)
	}
	if waiting.NextRetryAt == nil || !waiting.NextRetryAt.Equal(wantDeadline) {
		t.Fatalf("next_retry_at = %v, want %v", waiting.NextRetryAt, wantDeadline)
	}

	// A downloading job with a resolved file list counts its files.
	counting := transferObservation(Job{
		ID: "job-1", State: jobStateDownloading, CompletedFiles: 3, TotalFiles: int64Ptr(12),
		TotalBytes: int64Ptr(300), LastProgressAt: lastProgressAt,
	}, "model", "/weights")
	if counting.StatusMessage != "Downloading 3 of 12 files" {
		t.Fatalf("status = %q, want %q", counting.StatusMessage, "Downloading 3 of 12 files")
	}

	// An unparsable progress timestamp falls back to now, never to zero.
	fallback := transferObservation(Job{ID: "job-1", State: jobStateDownloading, LastProgressAt: "not-a-timestamp"}, "model", "/weights")
	if fallback.UpdatedAt.IsZero() || time.Since(fallback.UpdatedAt) > time.Minute {
		t.Fatalf("updated_at = %v, want the now fallback", fallback.UpdatedAt)
	}
	// An unparsable started_at stays unset rather than inventing a time.
	if fallback.StartedAt != nil {
		t.Fatalf("started_at = %v, want unset for an unparsable value", fallback.StartedAt)
	}
}
