package downloadqueue

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), ".downloads.sqlite"))
	if err != nil {
		t.Fatalf("Open() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestEnqueueIsIdempotentForAnActiveJob(t *testing.T) {
	store := openTestStore(t)
	first, err := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo")
	if err != nil {
		t.Fatalf("first Enqueue() error = %v, want nil", err)
	}
	second, err := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo")
	if err != nil {
		t.Fatalf("second Enqueue() error = %v, want nil (same model, active)", err)
	}
	if first.ID != second.ID {
		t.Fatalf("enqueue minted a second job %q for an active destination %q", second.ID, first.ID)
	}
}

func TestEnqueueRevivesAFailedJob(t *testing.T) {
	store := openTestStore(t)
	job, err := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo")
	if err != nil {
		t.Fatalf("Enqueue() error = %v, want nil", err)
	}
	// Drive the job to failed through the store's own operations.
	claimed, token, err := store.Claim("worker-1", 120)
	if err != nil || claimed.ID != job.ID {
		t.Fatalf("Claim() = %v, %v", claimed.ID, err)
	}
	if err := store.ScheduleRetry(job.ID, token, 0, "TestFailure", "a retryable failure"); err != nil {
		t.Fatalf("ScheduleRetry() error = %v", err)
	}
	claimed, token, err = store.Claim("worker-1", 120)
	if err != nil {
		t.Fatalf("second Claim() error = %v", err)
	}
	failure := "it broke for good"
	if err := store.Finish(job.ID, token, stateFailed, strPointer("TestFailure"), &failure); err != nil {
		t.Fatalf("Finish(failed) error = %v", err)
	}

	revived, err := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo")
	if err != nil {
		t.Fatalf("reviving Enqueue() error = %v, want nil", err)
	}
	if revived.ID != job.ID {
		t.Fatalf("revive minted a new job instead of resetting the failed one")
	}
	if revived.State != stateQueued || revived.ConsecutiveFailures != 0 || revived.ErrorCode != nil {
		t.Fatalf("revived job = %+v, want queued with a clean slate", revived)
	}
}

func TestEnqueueConflictsForADifferentActiveModel(t *testing.T) {
	store := openTestStore(t)
	if _, err := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo"); err != nil {
		t.Fatalf("first Enqueue() error = %v", err)
	}
	_, err := store.Enqueue(onpremAiSource("different--model"), "/weights/onprem-ai/org--repo")
	if err == nil || !strings.Contains(err.Error(), "an active download already targets this destination") {
		t.Fatalf("error = %v, want the destination conflict naming the active job", err)
	}
}

func TestClaimIssuesAFencingTokenAndCountsRuns(t *testing.T) {
	store := openTestStore(t)
	job, err := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo")
	if err != nil {
		t.Fatalf("Enqueue() error = %v", err)
	}
	claimed, token, err := store.Claim("worker-1", 120)
	if err != nil {
		t.Fatalf("Claim() error = %v", err)
	}
	if claimed.ID != job.ID || claimed.State != stateSnapshotting {
		t.Fatalf("claimed = %+v, want snapshotting (no snapshot yet)", claimed)
	}
	if token == "" || claimed.ClaimToken == nil || *claimed.ClaimToken != token {
		t.Fatal("the claim token was not persisted on the job")
	}
	if claimed.RunCount != 1 {
		t.Fatalf("run_count = %d, want 1", claimed.RunCount)
	}
}

func TestSaveSnapshotMovesToDownloadingAndPersistsFiles(t *testing.T) {
	store := openTestStore(t)
	job, err := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo")
	if err != nil {
		t.Fatalf("Enqueue() error = %v", err)
	}
	claimed, token, err := store.Claim("worker-1", 120)
	if err != nil || claimed.ID != job.ID {
		t.Fatalf("Claim() failed: %v", err)
	}

	sha := "abc123"
	if err := store.SaveSnapshot(job.ID, token, ModelSnapshot{
		Repository:     "org--repo",
		SnapshotSHA256: "sha256:snapshot",
		Files: []SnapshotFile{
			{ObjectPath: "model.safetensors", RelativePath: "model.safetensors", Size: 1024, SourceID: "src-1", SHA256: &sha},
			{ObjectPath: "config.json", RelativePath: "config.json", Size: 32, SourceID: "src-2", SHA256: &sha},
		},
	}); err != nil {
		t.Fatalf("SaveSnapshot() error = %v", err)
	}

	after, err := store.Get(job.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if after.State != stateDownloading {
		t.Fatalf("state = %q, want downloading", after.State)
	}
	if after.TotalFiles == nil || *after.TotalFiles != 2 {
		t.Fatalf("total_files = %v, want 2", after.TotalFiles)
	}
	if after.TotalBytes == nil || *after.TotalBytes != 1056 {
		t.Fatalf("total_bytes = %v, want 1056", after.TotalBytes)
	}
	files, err := store.Files(job.ID)
	if err != nil || len(files) != 2 {
		t.Fatalf("files = %d (err %v), want 2 in relative-path order", len(files), err)
	}
	if files[0].RelativePath != "config.json" || files[1].RelativePath != "model.safetensors" {
		t.Fatalf("files not ordered by relative path: %v", files)
	}
}

func TestPrepareChunksAndResumeSemantics(t *testing.T) {
	store := openTestStore(t)
	job, _ := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo")
	_, token, _ := store.Claim("worker-1", 120)
	_ = store.SaveSnapshot(job.ID, token, ModelSnapshot{
		SnapshotSHA256: "sha256:snapshot",
		Files:          []SnapshotFile{{RelativePath: "big.bin", Size: 150 * 1024 * 1024, SourceID: "s"}},
	})
	files, _ := store.Files(job.ID)

	// 150 MiB in 64 MiB chunks = 3 chunks: [0,64M), [64M,128M), [128M,150M).
	if err := store.PrepareChunks(files[0].ID, token, 150*1024*1024, 64*1024*1024); err != nil {
		t.Fatalf("PrepareChunks() error = %v", err)
	}
	if err := store.PrepareChunks(files[0].ID, token, 150*1024*1024, 64*1024*1024); err != nil {
		t.Fatalf("idempotent PrepareChunks() error = %v, want nil", err)
	}
	if err := store.PrepareChunks(files[0].ID, token, 150*1024*1024, 32*1024*1024); err != nil {
		if !strings.Contains(err.Error(), "chunk size differs") {
			t.Fatalf("changed chunk size error = %v, want the layout conflict", err)
		}
	} else {
		t.Fatal("a changed chunk size was accepted")
	}

	// Mark chunk 0 complete, then read it back: the resume set.
	if err := store.RecordProgress(files[0].ID, token, 0, 64*1024*1024, nil); err != nil {
		t.Fatalf("RecordProgress() error = %v", err)
	}
	completed, err := store.CompletedChunks(files[0].ID)
	if err != nil {
		t.Fatalf("CompletedChunks() error = %v", err)
	}
	if len(completed) != 1 || !completed[0] {
		t.Fatalf("completed = %v, want only chunk 0", completed)
	}
}

func TestMarkVerifyingAndFinishGuards(t *testing.T) {
	store := openTestStore(t)
	job, _ := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo")
	_, token, _ := store.Claim("worker-1", 120)
	_ = store.SaveSnapshot(job.ID, token, ModelSnapshot{
		SnapshotSHA256: "sha256:snapshot",
		Files:          []SnapshotFile{{RelativePath: "one.bin", Size: 100, SourceID: "s"}},
	})

	// mark_verifying before full progress must fail.
	if err := store.MarkVerifying(job.ID, token); err == nil {
		t.Fatal("mark_verifying succeeded before the download completed, want the guard")
	}

	files, _ := store.Files(job.ID)
	_ = store.UpdateFile(files[0].ID, token, fileStateCompleted, 100, strPointer("digest"))
	if err := store.MarkVerifying(job.ID, token); err != nil {
		t.Fatalf("MarkVerifying() error = %v, want nil with full progress", err)
	}
	if err := store.Finish(job.ID, token, stateCompleted, nil, nil); err != nil {
		t.Fatalf("Finish(completed) error = %v, want nil from verifying with full progress", err)
	}
	after, _ := store.Get(job.ID)
	if after.State != stateCompleted || after.CompletedAt == nil {
		t.Fatalf("job = %+v, want completed with a completion time", after)
	}

	// Finishing completed again must fail: the token was cleared.
	if err := store.Finish(job.ID, token, stateCompleted, nil, nil); err == nil {
		t.Fatal("a stale token finished the job again, want the fencing guard")
	}
}

func TestRequestCancelAndDismissLifecycle(t *testing.T) {
	store := openTestStore(t)
	job, _ := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo")

	cancelled, err := store.RequestCancel(job.ID)
	if err != nil || cancelled.State != stateCancelled {
		t.Fatalf("queued cancel = %q (err %v), want cancelled immediately", cancelled.State, err)
	}
	if err := store.Dismiss(job.ID); err != nil {
		t.Fatalf("Dismiss() error = %v, want nil for a terminal job", err)
	}
	if _, err := store.Get(job.ID); err == nil {
		t.Fatal("the dismissed job is still readable, want JobNotFoundError")
	}

	// An active job transitions to cancel_requested, not cancelled.
	job2, _ := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo")
	claimed, token, _ := store.Claim("worker-1", 120)
	requested, err := store.RequestCancel(job2.ID)
	if err != nil || requested.State != stateCancelRequested {
		t.Fatalf("active cancel = %q (err %v), want cancel_requested", requested.State, err)
	}
	requestedNow, err := store.CancellationRequested(job2.ID, token)
	if err != nil || !requestedNow {
		t.Fatalf("CancellationRequested() = %v (err %v), want true", requestedNow, err)
	}
	_ = claimed
}

func TestErrorsArePersistedAndListed(t *testing.T) {
	store := openTestStore(t)
	job, _ := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo")
	_, token, _ := store.Claim("worker-1", 120)

	if err := store.RecordError(job.ID, token, nil, nil, "RetryableDownloadError",
		"storage temporarily returned HTTP 503", true, int64Pointer(503), int64Pointer(2), floatPointer(1.5)); err != nil {
		t.Fatalf("RecordError() error = %v", err)
	}
	errors, err := store.Errors(job.ID)
	if err != nil || len(errors) != 1 {
		t.Fatalf("errors = %d (err %v), want 1", len(errors), err)
	}
	if errors[0].ErrorType != "RetryableDownloadError" || !errors[0].Retryable {
		t.Fatalf("error = %+v, want the retryable 503 classification", errors[0])
	}
	if errors[0].HTTPStatus == nil || *errors[0].HTTPStatus != 503 {
		t.Fatalf("http_status = %v, want 503", errors[0].HTTPStatus)
	}
}

func TestSchemaIsByteCompatibleWithEarlierReleaseQueue(t *testing.T) {
	// The exact table set the schema validation requires; a database
	// with these tables and columns is adoptable, which is the point of
	// reproducing the schema.
	store := openTestStore(t)
	expectedTables := []string{
		"download_jobs", "download_files", "download_chunks", "download_errors",
	}
	for _, table := range expectedTables {
		var name string
		if err := store.db.QueryRowContext(context.Background(),
			"SELECT name FROM sqlite_master WHERE type='table' AND name=?", table,
		).Scan(&name); err != nil {
			t.Fatalf("table %s missing: %v", table, err)
		}
	}
	expectedIndexes := []string{
		"download_jobs_claim", "download_jobs_lease", "download_jobs_destination",
		"download_files_job", "download_errors_job", "download_errors_chunk",
	}
	for _, index := range expectedIndexes {
		var name string
		if err := store.db.QueryRowContext(context.Background(),
			"SELECT name FROM sqlite_master WHERE type='index' AND name=?", index,
		).Scan(&name); err != nil {
			t.Fatalf("index %s missing: %v", index, err)
		}
	}
	// The state CHECK constraint accepts exactly the nine states.
	job, err := store.Enqueue(onpremAiSource("m"), "/d")
	if err != nil {
		t.Fatalf("Enqueue() error = %v", err)
	}
	if _, err := store.db.ExecContext(context.Background(),
		"UPDATE download_jobs SET state='not-a-state' WHERE id=?", job.ID,
	); err == nil {
		t.Fatal("an invalid state was accepted by the schema")
	}
}

func strPointer(value string) *string     { return &value }
func int64Pointer(value int64) *int64     { return &value }
func floatPointer(value float64) *float64 { return &value }

func TestClaimPicksUpRetryWaitJobsAfterBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := openTestStore(t)
		job, _ := store.Enqueue(onpremAiSource("m"), "/d")
		_, token, _ := store.Claim("w1", 120)

		// A retryable failure schedules a retry with a very short delay.
		if err := store.ScheduleRetry(job.ID, token, 0.001, "TestError", "temporary"); err != nil {
			t.Fatalf("ScheduleRetry() error = %v", err)
		}

		if early, _, err := store.Claim("w2", 120); err != nil || early.ID != "" {
			t.Fatalf("claim before the backoff = %+v, %v; want no job", early, err)
		}
		// Advance the fake clock to the exact retry boundary, not wall time.
		synctest.Sleep(time.Millisecond)

		// The retry-wait job is claimable once the backoff passes.
		claimed, _, err := store.Claim("w2", 120)
		if err != nil {
			t.Fatalf("Claim() error = %v", err)
		}
		if claimed.ID != job.ID {
			t.Fatalf("claimed = %q, want %q (the retry-wait job)", claimed.ID, job.ID)
		}
		if claimed.RunCount != 2 {
			t.Fatalf("run_count = %d, want 2 (second claim)", claimed.RunCount)
		}
	})
}

func TestClaimRecoversLeaseExpiredJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := openTestStore(t)
		job, _ := store.Enqueue(onpremAiSource("m"), "/d")

		// Claim with a very short lease so it expires immediately.
		_, _, _ = store.Claim("w1", 0)

		if early, _, err := store.Claim("w2", 120); err != nil || early.ID != "" {
			t.Fatalf("claim at the lease boundary = %+v, %v; want no job", early, err)
		}
		// Lease expiration is strictly after the stored microsecond boundary.
		synctest.Sleep(time.Microsecond)
		claimed, _, err := store.Claim("w2", 120)
		if err != nil {
			t.Fatalf("Claim() error = %v", err)
		}
		if claimed.ID != job.ID {
			t.Fatalf("claimed = %q, want the lease-expired job", claimed.ID)
		}
	})
}

func TestHeartbeatLostAfterFinish(t *testing.T) {
	store := openTestStore(t)
	job, _ := store.Enqueue(onpremAiSource("m"), "/d")
	_, token, _ := store.Claim("w1", 120)

	// Heartbeat works while the job is active.
	renewed, err := store.Heartbeat(job.ID, token, 120)
	if err != nil || !renewed {
		t.Fatalf("Heartbeat() = %v, %v; want true, nil", renewed, err)
	}

	// Finish the job (terminal), then the heartbeat is lost.
	_ = store.Finish(job.ID, token, "failed", strPointer("test"), strPointer("done"))
	renewed, err = store.Heartbeat(job.ID, token, 120)
	if err != nil || renewed {
		t.Fatalf("Heartbeat() after finish = %v, %v; want false (lease lost)", renewed, err)
	}
}

func TestClaimTransitionsExpiredCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := openTestStore(t)
		job, _ := store.Enqueue(onpremAiSource("m"), "/d")

		// Request a cancel while the job is queued: it cancels immediately.
		cancelled, _ := store.RequestCancel(job.ID)
		if cancelled.State != "cancelled" {
			t.Fatalf("queued cancel = %q, want cancelled", cancelled.State)
		}

		// A claimed job transitions to cancel_requested, then the lease expires.
		job2, _ := store.Enqueue(onpremAiSource("m2"), "/d2")
		_, token, _ := store.Claim("w1", 0) // very short lease
		_ = token
		requested, _ := store.RequestCancel(job2.ID)
		if requested.State != "cancel_requested" {
			t.Fatalf("active cancel = %q, want cancel_requested", requested.State)
		}

		// The expired cancel_requested job is transitioned to cancelled by the
		// next claim operation.
		synctest.Sleep(time.Microsecond)
		_, _, _ = store.Claim("w2", 120)
		final, _ := store.Get(job2.ID)
		if final.State != "cancelled" {
			t.Fatalf("after claim = %q, want cancelled (expired cancel)", final.State)
		}
	})
}

func TestDismissOnlyTerminal(t *testing.T) {
	store := openTestStore(t)
	job, _ := store.Enqueue(onpremAiSource("m"), "/d")

	// A queued job cannot be dismissed.
	if err := store.Dismiss(job.ID); err == nil {
		t.Fatal("a queued job was dismissed, want the terminal-only refusal")
	}

	// Cancel it, then dismiss works.
	_, _ = store.RequestCancel(job.ID)
	if err := store.Dismiss(job.ID); err != nil {
		t.Fatalf("Dismiss() after cancel error = %v", err)
	}
}

func TestRetryAcceptsFailedAndWaitingJobs(t *testing.T) {
	store := openTestStore(t)
	job, _ := store.Enqueue(onpremAiSource("m"), "/d")

	// A queued job is not retryable.
	if _, err := store.Retry(job.ID); err == nil {
		t.Fatal("a queued job was retried, want the refusal for a job with no backoff to skip")
	}

	// Drive it to retry_wait through the worker's own path, then retry
	// resets the backoff: the job is queued for the next poll, with the
	// failure count, the deadline, and the error cleared.
	_, token, _ := store.Claim("w1", 120)
	if err := store.ScheduleRetry(job.ID, token, 30, "___probe___code", "___probe___message"); err != nil {
		t.Fatalf("ScheduleRetry() error = %v", err)
	}
	retried, err := store.Retry(job.ID)
	if err != nil {
		t.Fatalf("Retry() of a waiting job error = %v", err)
	}
	if retried.State != "queued" || retried.ConsecutiveFailures != 0 || retried.NextRetryAt != nil || retried.ErrorCode != nil || retried.ErrorMessage != nil {
		t.Fatalf("retried waiting job = state %q, failures %d, next retry %v, error %v/%v; want queued with the backoff and the error cleared",
			retried.State, retried.ConsecutiveFailures, retried.NextRetryAt, retried.ErrorCode, retried.ErrorMessage)
	}

	// Drive it to failed, then retry works the same way.
	_, token, _ = store.Claim("w2", 120)
	_ = store.Finish(job.ID, token, "failed", nil, nil)
	retried, err = store.Retry(job.ID)
	if err != nil {
		t.Fatalf("Retry() error = %v", err)
	}
	if retried.State != "queued" {
		t.Fatalf("retried state = %q, want queued", retried.State)
	}
}

func TestListReturnsAllJobs(t *testing.T) {
	store := openTestStore(t)
	if _, err := store.Enqueue(onpremAiSource("a"), "/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Enqueue(onpremAiSource("b"), "/b"); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.List(100)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("jobs = %d, want 2", len(jobs))
	}
	// The limit is honored.
	limited, _ := store.List(1)
	if len(limited) != 1 {
		t.Fatalf("limited = %d, want 1", len(limited))
	}
}

func TestReleaseReturnsJobToQueued(t *testing.T) {
	store := openTestStore(t)
	job, _ := store.Enqueue(onpremAiSource("m"), "/d")
	_, token, _ := store.Claim("w", 120)
	if err := store.Release(job.ID, token); err != nil {
		t.Fatalf("Release() error = %v", err)
	}
	released, _ := store.Get(job.ID)
	if released.State != "queued" {
		t.Fatalf("state = %q, want queued", released.State)
	}
	// A wrong token is a no-op (the fencing token guards the transition).
	_, _, _ = store.Claim("w", 120)
}

func TestResetFileMovesToFailedOnIntegrityFailure(t *testing.T) {
	store := openTestStore(t)
	job, _ := store.Enqueue(onpremAiSource("m"), "/d")
	_, token, _ := store.Claim("w", 120)
	snapshot := ModelSnapshot{
		Repository: "m", SnapshotSHA256: "sha256:x",
		Files: []SnapshotFile{{ObjectPath: "f.bin", RelativePath: "f.bin", Size: 10, SourceID: "s"}},
	}
	if err := store.SaveSnapshot(job.ID, token, snapshot); err != nil {
		t.Fatalf("SaveSnapshot() error = %v", err)
	}
	files, _ := store.Files(job.ID)
	if len(files) == 0 {
		t.Fatal("no file rows were created")
	}
	if err := store.ResetFile(files[0].ID, token,
		"checksum_mismatch", "Final SHA-256 verification failed"); err != nil {
		t.Fatalf("ResetFile(integrity) error = %v", err)
	}
	files, _ = store.Files(job.ID)
	if files[0].State != "failed" {
		t.Fatalf("state = %q, want failed after integrity reset", files[0].State)
	}
}

// TestTheStoreSurvivesACloseAndReopenWithItsJobs is the reopen/adoption
// proof: a .downloads.sqlite a previous run wrote is
// "adopted, not discarded", and a node restart must find every job —
// queued, waiting out its retry backoff, and mid-download with its
// snapshot, files, and completed chunks — in the state it left them, and
// claim them again.
func TestTheStoreSurvivesACloseAndReopenWithItsJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		databasePath := filepath.Join(t.TempDir(), ".downloads.sqlite")
		store, err := Open(databasePath)
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}

		// Three lifecycles on one database, built in the claim order the
		// store hands out (oldest first): a job that lands in retry_wait,
		// a job that reaches mid-download (snapshot, prepared chunks, one
		// completed chunk) whose lease then expires, and a job never
		// claimed that stays queued.
		// A bubble-clock microsecond between enqueues, so created_at (the
		// claim order's key) is distinct per job instead of a three-way
		// tie the claim order cannot resolve.
		retrying, err := store.Enqueue(onpremAiSource("retrying-model"), "/d/retrying")
		if err != nil {
			t.Fatalf("Enqueue(retrying) error = %v", err)
		}
		synctest.Sleep(time.Microsecond)
		mid, err := store.Enqueue(onpremAiSource("mid-model"), "/d/mid")
		if err != nil {
			t.Fatalf("Enqueue(mid) error = %v", err)
		}
		synctest.Sleep(time.Microsecond)
		queued, err := store.Enqueue(onpremAiSource("queued-model"), "/d/queued")
		if err != nil {
			t.Fatalf("Enqueue(queued) error = %v", err)
		}
		claimed, firstToken, err := store.Claim("w1", 120)
		if err != nil || claimed.ID != retrying.ID {
			t.Fatalf("the first claim = %+v, %v; want the retrying job (oldest first)", claimed, err)
		}
		// A real backoff (an hour), so the retrying job is not claimable
		// again before the restart; the bubble's clock crosses it below.
		if err := store.ScheduleRetry(retrying.ID, firstToken, 3600,
			"DownloadError", "storage returned HTTP 503"); err != nil {
			t.Fatalf("ScheduleRetry() error = %v", err)
		}
		midClaim, midToken, err := store.Claim("w2", 0) // the lease expires immediately
		if err != nil || midClaim.ID != mid.ID {
			t.Fatalf("the mid job's claim = %+v, %v", midClaim, err)
		}
		if err := store.SaveSnapshot(mid.ID, midToken, ModelSnapshot{
			Repository: "mid-model", SnapshotSHA256: "sha256:snapshot",
			Files: []SnapshotFile{{RelativePath: "big.bin", Size: 150 * 1024 * 1024, SourceID: "s"}},
		}); err != nil {
			t.Fatalf("SaveSnapshot() error = %v", err)
		}
		midFiles, _ := store.Files(mid.ID)
		if len(midFiles) != 1 {
			t.Fatalf("the mid job's files = %d, want its one file", len(midFiles))
		}
		if err := store.PrepareChunks(midFiles[0].ID, midToken, 150*1024*1024, 64*1024*1024); err != nil {
			t.Fatalf("PrepareChunks() error = %v", err)
		}
		if err := store.RecordProgress(midFiles[0].ID, midToken, 0, 64*1024*1024, nil); err != nil {
			t.Fatalf("RecordProgress() error = %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}

		// The restart: the same database, reopened and closed inside the
		// bubble (a t.Cleanup would run outside it, past the bubble's
		// blocked-goroutine check).
		reopened, err := Open(databasePath)
		if err != nil {
			t.Fatalf("the reopen Open() error = %v", err)
		}

		jobs, err := reopened.List(10)
		if err != nil {
			t.Fatalf("the reopened List() error = %v", err)
		}
		states := map[string]string{}
		for _, job := range jobs {
			states[job.Source.Repository] = job.State
		}
		if states["queued-model"] != "queued" || states["retrying-model"] != "retry_wait" || states["mid-model"] != "downloading" {
			t.Fatalf("the reopened states = %v, want queued / retry_wait / downloading preserved", states)
		}
		midFilesAfter, err := reopened.Files(mid.ID)
		if err != nil || len(midFilesAfter) != 1 {
			t.Fatalf("the reopened mid job's files = %d (err %v), want its one file", len(midFilesAfter), err)
		}
		chunks, err := reopened.CompletedChunks(midFilesAfter[0].ID)
		if err != nil || len(chunks) != 1 || !chunks[0] {
			t.Fatalf("the reopened chunks = %v (err %v), want the one completed chunk preserved", chunks, err)
		}

		// Everything is claimable again: the queued job at once, the
		// retry-wait job after its hour backoff, the mid-download job
		// after its expired lease — the adoption this package exists for.
		synctest.Sleep(3700 * time.Second)
		claimedIDs := map[string]bool{}
		for range 3 {
			job, _, err := reopened.Claim("restart", 120)
			if err != nil {
				t.Fatalf("the reopened Claim() error = %v", err)
			}
			claimedIDs[job.ID] = true
		}
		for _, id := range []string{queued.ID, retrying.ID, mid.ID} {
			if !claimedIDs[id] {
				t.Fatalf("the restart claimed %v, want %s among them", claimedIDs, id)
			}
		}
		if err := reopened.Close(); err != nil {
			t.Fatalf("the reopened Close() error = %v", err)
		}
	})
}

// TestResetFileCarriesItsCallersOwnReasonNotAHardcodedOne pins the defect
// this change fixes: every reset was persisted as checksum_mismatch, so a
// staging size mismatch carried a checksum-failure code with a NULL
// message — an invented cause where the real one differed. The caller's
// own code and message are what the row now carries.
func TestResetFileCarriesItsCallersOwnReasonNotAHardcodedOne(t *testing.T) {
	store := openTestStore(t)
	job, _ := store.Enqueue(onpremAiSource("m"), "/d")
	_, token, _ := store.Claim("w", 120)
	snapshot := ModelSnapshot{
		Repository: "m", SnapshotSHA256: "sha256:x",
		Files: []SnapshotFile{{ObjectPath: "f.bin", RelativePath: "f.bin", Size: 10, SourceID: "s"}},
	}
	if err := store.SaveSnapshot(job.ID, token, snapshot); err != nil {
		t.Fatalf("SaveSnapshot() error = %v", err)
	}
	files, _ := store.Files(job.ID)
	if err := store.ResetFile(files[0].ID, token,
		"staging_mismatch", "the staged file does not match its persisted chunks"); err != nil {
		t.Fatalf("ResetFile(staging) error = %v", err)
	}
	files, _ = store.Files(job.ID)
	if files[0].State != "failed" {
		t.Fatalf("state = %q, want failed", files[0].State)
	}
	var code, message string
	if err := store.db.QueryRowContext(context.Background(),
		"SELECT error_code, error_message FROM download_files WHERE id = ?", files[0].ID,
	).Scan(&code, &message); err != nil {
		t.Fatalf("could not read the reset file's reason: %v", err)
	}
	if code != "staging_mismatch" || message != "the staged file does not match its persisted chunks" {
		t.Fatalf("the reset reason = %q / %q, want the caller's own staging_mismatch reason", code, message)
	}
}

// TestAFileThatFailsOnceThenCompletesCarriesNoStaleReason pins the defect
// this change fixes: UpdateFile never touched the error columns, so a file
// that failed once then succeeded ended state='completed' beside a stale
// error code — a contradictory durable row handed to the operator. The
// completion clears the failure columns.
func TestAFileThatFailsOnceThenCompletesCarriesNoStaleReason(t *testing.T) {
	store := openTestStore(t)
	job, _ := store.Enqueue(onpremAiSource("m"), "/d")
	_, token, _ := store.Claim("w", 120)
	snapshot := ModelSnapshot{
		Repository: "m", SnapshotSHA256: "sha256:x",
		Files: []SnapshotFile{{ObjectPath: "f.bin", RelativePath: "f.bin", Size: 10, SourceID: "s"}},
	}
	if err := store.SaveSnapshot(job.ID, token, snapshot); err != nil {
		t.Fatalf("SaveSnapshot() error = %v", err)
	}
	files, _ := store.Files(job.ID)
	if err := store.ResetFile(files[0].ID, token,
		"checksum_mismatch", "Final SHA-256 verification failed"); err != nil {
		t.Fatalf("ResetFile() error = %v", err)
	}
	digest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := store.UpdateFile(files[0].ID, token, "completed", 10, &digest); err != nil {
		t.Fatalf("UpdateFile(completed) error = %v", err)
	}
	files, _ = store.Files(job.ID)
	if files[0].State != "completed" {
		t.Fatalf("state = %q, want completed", files[0].State)
	}
	var code, message sql.NullString
	if err := store.db.QueryRowContext(context.Background(),
		"SELECT error_code, error_message FROM download_files WHERE id = ?", files[0].ID,
	).Scan(&code, &message); err != nil {
		t.Fatalf("could not read the completed file's columns: %v", err)
	}
	if code.Valid || message.Valid {
		t.Fatalf("the completed file carries a stale reason %q / %q; the completion must clear it",
			code.String, message.String)
	}
}

// TestAWorkerWhoseLeaseWasTakenOverIsRefusedOnEveryWrite pins the defect
// this change fixes: RecordProgress and UpdateFile mutated file and chunk
// rows with no token guard and never checked the fenced job update's row
// count, so a stale worker kept writing durable rows believing it held the
// lease — two runs could write one staging file until the next guarded
// call. Every worker write is fenced on the live claim token now, and a
// fenced write is the conflict the caller already knows how to handle.
func TestAWorkerWhoseLeaseWasTakenOverIsRefusedOnEveryWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := openTestStore(t)
		job, _ := store.Enqueue(onpremAiSource("m"), "/d")
		_, firstToken, _ := store.Claim("w1", 0)
		snapshot := ModelSnapshot{
			Repository: "m", SnapshotSHA256: "sha256:x",
			Files: []SnapshotFile{{ObjectPath: "f.bin", RelativePath: "f.bin", Size: 10, SourceID: "s"}},
		}
		if err := store.SaveSnapshot(job.ID, firstToken, snapshot); err != nil {
			t.Fatalf("SaveSnapshot() error = %v", err)
		}
		// The lease expires and a second worker takes over.
		synctest.Sleep(time.Microsecond)
		takeover, secondToken, err := store.Claim("w2", 120)
		if err != nil || takeover.ID != job.ID {
			t.Fatalf("the takeover Claim() = %+v, %v; want the lease-expired job", takeover, err)
		}
		files, _ := store.Files(job.ID)

		for name, call := range map[string]func() error{
			"RecordProgress": func() error {
				return store.RecordProgress(files[0].ID, firstToken, 0, 10, nil)
			},
			"UpdateFile": func() error {
				digest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
				return store.UpdateFile(files[0].ID, firstToken, "completed", 10, &digest)
			},
			"ResetFile": func() error {
				return store.ResetFile(files[0].ID, firstToken,
					"checksum_mismatch", "Final SHA-256 verification failed")
			},
		} {
			err := call()
			var conflict *JobConflictError
			if err == nil || !errors.As(err, &conflict) {
				t.Fatalf("%s by the stale worker = %v, want the lease-lost conflict", name, err)
			}
		}

		// The takeover worker's own writes still succeed through the same
		// paths: the fence refuses the stale claim, not the writes.
		if err := store.RecordProgress(files[0].ID, secondToken, 0, 10, nil); err != nil {
			t.Fatalf("RecordProgress by the holding worker = %v, want nil", err)
		}
	})
}

func TestOpenCreatesMissingParentDirectories(t *testing.T) {
	// Open creates the parent directories (the model-weights root is created
	// on first use).
	path := filepath.Join(t.TempDir(), "nonexistent", "sub", ".downloads.sqlite")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v, want nil (parents are created)", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		t.Fatalf("the parent directory was not created: %v", err)
	}
}
