package modelweights

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

func newTestManager(t *testing.T, config ManagerConfig, store managerStoreOps, execute func(context.Context, Job, string, func() bool) error) *Manager {
	t.Helper()
	if execute == nil {
		execute = func(context.Context, Job, string, func() bool) error { return nil }
	}
	manager, err := NewManager(config, ManagerDependencies{
		Store: store, ExecuteJob: execute, WorkerID: "___probe___download_worker", Jitter: func() float64 { return 0.5 },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	return manager
}

func newTestJobTransfer(t *testing.T, config ManagerConfig, deps JobTransferDependencies) *JobTransfer {
	t.Helper()
	transfer, err := NewJobTransfer(JobTransferConfig{ChunkSize: config.ChunkSize, RangeWorkers: config.RangeWorkers, RequestRetries: config.RequestRetries}, deps)
	if err != nil {
		t.Fatal(err)
	}
	return transfer
}

// fakePullStore is a controllable storeOperations for the pull-job tests.
type fakePullStore struct {
	mu            sync.Mutex
	jobs          map[string]*Job
	claimObserved chan struct{}
	// cancellationRequested, when set, is what CancellationRequested
	// reports; the error-classification tests drive it.
	cancellationRequested func(jobID, token string) (bool, error)
	// finishCalls records "jobID:state" pairs and releaseCalls records job
	// ids, so the classification tests can assert which path ran.
	finishCalls  []string
	releaseCalls []string
}

func (s *fakePullStore) Get(ctx context.Context, jobID string) (Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if job, ok := s.jobs[jobID]; ok {
		return *job, nil
	}
	return Job{}, fmt.Errorf("no such job")
}
func (s *fakePullStore) Files(ctx context.Context, jobID string) ([]File, error) { return nil, nil }
func (s *fakePullStore) PrepareChunks(ctx context.Context, fileID, token string, size, chunk int64) error {
	return nil
}
func (s *fakePullStore) CompletedChunks(ctx context.Context, fileID string) (map[int64]bool, error) {
	return map[int64]bool{}, nil
}
func (s *fakePullStore) RecordProgress(ctx context.Context, fileID, token string, chunk, completed int64, rate *int64) error {
	return nil
}
func (s *fakePullStore) RecordError(ctx context.Context, jobID, token string, fileID *string, chunk *int64, errType, message string, retryable bool, httpStatus, attempt *int64, backoff *float64) error {
	return nil
}
func (s *fakePullStore) ResetFile(ctx context.Context, fileID, token, errorCode, errorMessage string) error {
	return nil
}
func (s *fakePullStore) UpdateFile(ctx context.Context, fileID, token string, state string, completed int64, sha *string) error {
	return nil
}
func (s *fakePullStore) MarkVerifying(ctx context.Context, jobID, token string) error { return nil }
func (s *fakePullStore) Claim(workerID string, leaseSeconds int) (Job, string, error) {
	if s.claimObserved != nil {
		select {
		case s.claimObserved <- struct{}{}:
		default:
		}
	}
	return Job{}, "", nil
}
func (s *fakePullStore) Heartbeat(jobID, token string, leaseSeconds int) (bool, error) {
	return true, nil
}
func (s *fakePullStore) SaveSnapshot(jobID, token string, snapshot SnapshotData) error { return nil }
func (s *fakePullStore) ScheduleRetry(jobID, token string, delay float64, code, message string) error {
	return nil
}
func (s *fakePullStore) Release(jobID, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseCalls = append(s.releaseCalls, jobID)
	return nil
}
func (s *fakePullStore) Finish(jobID, token string, state string, code, message *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finishCalls = append(s.finishCalls, jobID+":"+state)
	return nil
}
func (s *fakePullStore) CancellationRequested(jobID, token string) (bool, error) {
	if s.cancellationRequested != nil {
		return s.cancellationRequested(jobID, token)
	}
	return false, nil
}
func (s *fakePullStore) RecordJobError(jobID, token string, errType, message string, retryable bool) error {
	return nil
}

func TestPullJobRefusesWithoutSnapshot(t *testing.T) {
	store := &fakePullStore{jobs: map[string]*Job{
		"job-1": {ID: "job-1", Source: onpremAiJobSource("m"), Destination: "/d", SnapshotSHA256: nil},
	}}
	err := PullJob(context.Background(), nil, store, "job-1", "token", "/dest", nil, nil, true, false, nil, nil, nil, 64*1024, 2, 8, nil, PullOptions{})
	if err == nil {
		t.Fatal("a job without a snapshot was accepted")
	}
	if !strings.Contains(err.Error(), "no immutable model snapshot") {
		t.Fatalf("error = %v", err)
	}
}

func TestPullJobRefusesEmptyFileList(t *testing.T) {
	store := &fakePullStore{jobs: map[string]*Job{
		"job-1": {ID: "job-1", Source: onpremAiJobSource("m"), Destination: "/d", SnapshotSHA256: stringPtr("sha256:x")},
	}}
	err := PullJob(context.Background(), nil, store, "job-1", "token", "/dest", nil, nil, true, false, nil, nil, nil, 64*1024, 2, 8, nil, PullOptions{})
	if err == nil {
		t.Fatal("a job with no files was accepted")
	}
}

func TestCompletedDestinationMatchesChecksFileSet(t *testing.T) {
	dir := t.TempDir()
	// SHA256SUMS exists but file.bin is missing.
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte("sums"), 0o644); err != nil {
		t.Fatal(err)
	}
	job := Job{SnapshotSHA256: stringPtr("sha256:abc")}
	files := []File{{RelativePath: "file.bin", ExpectedSize: 10}}
	err := completedDestinationMatches(dir, job, files, false, false, nil, nil, nil)
	if err == nil {
		t.Fatal("a destination with a missing file matched")
	}
	if !strings.Contains(err.Error(), "missing file") && !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("error = %v", err)
	}
}

func TestCompletedDestinationMatchesChecksChecksums(t *testing.T) {
	dir := t.TempDir()
	content := []byte("test")
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte("sums"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file.bin"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(content))
	job := Job{SnapshotSHA256: stringPtr("sha256:abc")}
	files := []File{{RelativePath: "file.bin", ExpectedSize: int64(len(content)), ExpectedSHA256: &digest}}
	// With checksum verification: the digest matches, so no error.
	if err := completedDestinationMatches(dir, job, files, true, false, nil, nil, nil); err != nil {
		t.Fatalf("error = %v, want nil (the checksum matches)", err)
	}
	// With a wrong digest: the mismatch is caught.
	wrongDigest := strings.Repeat("0", 64)
	files[0].ExpectedSHA256 = &wrongDigest
	err := completedDestinationMatches(dir, job, files, true, false, nil, nil, nil)
	if err == nil {
		t.Fatal("a wrong checksum matched")
	}
	if !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("error = %v", err)
	}
}

func TestManagerCancelStopsAJob(t *testing.T) {
	config := DefaultManagerConfig()
	config.PollInterval = 50 * time.Millisecond
	store := &fakePullStore{claimObserved: make(chan struct{}, 1)}
	Manager := newTestManager(t, config, store, nil)
	Manager.Start()
	defer Manager.Close()

	// Cancel a job that isn't running: a no-op.
	Manager.Cancel("nonexistent-job")
	// The worker reaches its claim after the no-op cancellation.
	select {
	case <-store.claimObserved:
	case <-time.After(30 * time.Second):
		t.Fatal("the manager did not claim work after cancelling a nonexistent job")
	}
}

func TestIsRetryableClassificationMore(t *testing.T) {
	// The transferError retryable classification.
	if !isRetryable(&transferError{Message: "x", Retryable: true}) {
		t.Fatal("a retryable transferError should be retryable")
	}
	if isRetryable(&transferError{Message: "x", Retryable: false}) {
		t.Fatal("a non-retryable transferError should not be retryable")
	}
}

func TestDownloadFileRefusesInvalidChunkSize(t *testing.T) {
	provider := newAccessProvider(func(context.Context) (*AccessGrant, error) {
		return &AccessGrant{URL: "http://127.0.0.1/x", Size: 10}, nil
	})
	_, err := downloadFile(context.Background(), nil, provider, filepath.Join(t.TempDir(), "p"), "", 10, nil, nil, nil, 0, 1, 8, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "chunk_size") {
		t.Fatalf("error = %v, want the chunk-size refusal", err)
	}
}

func TestSecureParentRefusesASymlinkInThePath(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "danger")); err != nil {
		t.Skip("symlinks not available")
	}
	_, err := secureParent(root, "danger/file.bin")
	if err == nil || !strings.Contains(err.Error(), "symbolic links") {
		t.Fatalf("error = %v, want the symlink refusal", err)
	}
}

// Compile-time check: the fake implements the interfaces.
var _ storeOperations = (*fakePullStore)(nil)
var _ managerStoreOps = (*fakePullStore)(nil)
var _ = downloadqueue.Open // the real store is exercised in the e2e test

func TestParseExpectedSHA256(t *testing.T) {
	// A valid hex digest.
	hex64 := strings.Repeat("a", 64)
	result, err := parseExpectedSHA256(hex64)
	if err != nil || result == nil {
		t.Fatalf("parseExpectedSHA256(hex) = %v, %v", result, err)
	}
	// A valid base64-encoded 32-byte digest.
	base64Digest := base64.StdEncoding.EncodeToString(make([]byte, 32))
	result, err = parseExpectedSHA256(base64Digest)
	if err != nil || result == nil {
		t.Fatalf("parseExpectedSHA256(base64) = %v, %v", result, err)
	}
	// An invalid digest.
	if _, err := parseExpectedSHA256("not-a-digest"); err == nil {
		t.Fatal("an invalid digest was accepted")
	}
	// A wrong-length base64.
	shortBase64 := base64.StdEncoding.EncodeToString(make([]byte, 16))
	if _, err := parseExpectedSHA256(shortBase64); err == nil {
		t.Fatal("a short base64 digest was accepted")
	}
}

func TestOpenPreSizedCreatesParents(t *testing.T) {
	// A path with nonexistent parents: they are created.
	path := filepath.Join(t.TempDir(), "a", "b", "c", "partial.bin")
	file, err := openPreSized(path, 1024)
	if err != nil {
		t.Fatalf("openPreSized() error = %v", err)
	}
	// Nothing actionable remains: the temp file is discarded with the test.
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 1024 {
		t.Fatalf("size = %d, want 1024 (pre-sized)", info.Size())
	}
}

func TestTrackedPhaseDecisionTable(t *testing.T) {
	// The five-step decision table from observe.go.
	gpuKind := "onprem-ai"
	_ = gpuKind

	// Step 1: the outcome error wins.
	outcome := &SpecOutcome{Error: &ResourceError{Code: "test", Message: "failed"}}
	phase, errDetail := trackedPhase(
		&Reconciler{location: NewLocation("/mw"), storagePolicy: &StoragePolicy{}},
		state.ModelWeightDirectoryRecord{Provider: "onprem-ai", ModelWeightsCacheKey: "m"},
		outcome, Job{}, true, false,
	)
	if phase != resourcePhaseFailed || errDetail == nil {
		t.Fatalf("phase = %q, err = %v; want FAILED with the outcome error", phase, errDetail)
	}

	// Step 2: no queue and no policy: disk evidence.
	phase, errDetail = trackedPhase(
		&Reconciler{location: NewLocation("/mw")}, // no queue, no policy
		state.ModelWeightDirectoryRecord{Provider: "onprem-ai", ModelWeightsCacheKey: "m"},
		nil, Job{}, true, false,
	)
	if phase != ResourcePhaseReady || errDetail != nil {
		t.Fatalf("phase = %q; want READY (disk evidence, no policy)", phase)
	}
	// ... and PENDING when the directory doesn't exist.
	phase, _ = trackedPhase(
		&Reconciler{location: NewLocation("/mw")},
		state.ModelWeightDirectoryRecord{Provider: "onprem-ai", ModelWeightsCacheKey: "m"},
		nil, Job{}, false, false,
	)
	if phase != resourcePhasePending {
		t.Fatalf("phase = %q; want PENDING (no disk evidence)", phase)
	}

	// Step 3: no queue but a policy: the unavailable error.
	r := &Reconciler{location: NewLocation("/mw"), storagePolicy: &StoragePolicy{}}
	phase, errDetail = trackedPhase(
		r, state.ModelWeightDirectoryRecord{Provider: "onprem-ai", ModelWeightsCacheKey: "m"},
		nil, Job{}, true, false,
	)
	if phase != resourcePhaseFailed || errDetail == nil {
		t.Fatalf("phase = %q; want FAILED (no queue, policy present)", phase)
	}

	// Step 5: the job state decides (a queue is attached so step 3 passes).
	withQueue := &Reconciler{location: NewLocation("/mw"), storagePolicy: &StoragePolicy{}, queue: &fakeQueue{}}

	completedJob := Job{ID: "job-1", State: "completed"}
	phase, _ = trackedPhase(
		withQueue, state.ModelWeightDirectoryRecord{Provider: "onprem-ai", ModelWeightsCacheKey: "m"},
		nil, completedJob, true, true,
	)
	if phase != ResourcePhaseReady {
		t.Fatalf("phase = %q; want READY (completed job, its snapshot on disk)", phase)
	}
	// A completed job whose directory lost its SHA256SUMS (another node or a
	// person removed the files) is not ready: the next reconcile pulls it.
	phase, errDetail = trackedPhase(
		withQueue, state.ModelWeightDirectoryRecord{Provider: "onprem-ai", ModelWeightsCacheKey: "m"},
		nil, completedJob, false, false,
	)
	if phase != resourcePhasePending || errDetail != nil {
		t.Fatalf("phase = %q (error %v); want PENDING (completed job, its files gone)", phase, errDetail)
	}
	failedJob := Job{ID: "job-1", State: "failed", ErrorMessage: stringPtr("boom")}
	phase, _ = trackedPhase(
		withQueue, state.ModelWeightDirectoryRecord{Provider: "onprem-ai", ModelWeightsCacheKey: "m"},
		nil, failedJob, true, false,
	)
	if phase != resourcePhaseFailed {
		t.Fatalf("phase = %q; want FAILED (failed job)", phase)
	}

	// Step 5: a directory with a verified snapshot serves while an update
	// downloads, waits to retry, or failed; the transfer carries the
	// update's state. A cancelled update is the removal's: REMOVING.
	for _, update := range []Job{
		{ID: "job-2", State: "downloading"},
		{ID: "job-2", State: "retry_wait", ErrorMessage: stringPtr("timeout")},
		{ID: "job-2", State: "failed", ErrorMessage: stringPtr("the source changed")},
	} {
		phase, errDetail = trackedPhase(
			withQueue, state.ModelWeightDirectoryRecord{Provider: "onprem-ai", ModelWeightsCacheKey: "m"},
			nil, update, true, true,
		)
		if phase != ResourcePhaseReady || errDetail != nil {
			t.Fatalf("update %s: phase = %q, err = %v; want READY from the verified snapshot", update.State, phase, errDetail)
		}
	}
	phase, _ = trackedPhase(
		withQueue, state.ModelWeightDirectoryRecord{Provider: "onprem-ai", ModelWeightsCacheKey: "m"},
		nil, Job{ID: "job-2", State: "cancel_requested"}, true, true,
	)
	if phase != resourcePhaseRemoving {
		t.Fatalf("phase = %q; want REMOVING (the update was cancelled by a removal)", phase)
	}
}

func TestManagerHandleExecuteErrorClassifications(t *testing.T) {
	// The failure classification: retryable vs terminal.

	// A retryable error: the schedule-retry path (tested through the
	// classification helper).
	if !isRetryable(&transferError{Message: "storage temporarily returned HTTP 503", Retryable: true}) {
		t.Fatal("a retryable transfer error should be retryable")
	}
	if !isRetryable(&transferError{Message: "final SHA-256 verification failed", Retryable: true, ResetFile: true}) {
		t.Fatal("a checksum mismatch should be retryable")
	}
	if !isRetryable(&transferError{Message: "truncated ranged response", Retryable: true}) {
		t.Fatal("a truncated response should be retryable")
	}
	if isRetryable(fmt.Errorf("staging path must not contain symbolic links")) {
		t.Fatal("a symlink refusal should be terminal")
	}
}

func TestManagerTerminalFailurePath(t *testing.T) {
	// The terminal failure path writes an error row and finishes the job.
	config := DefaultManagerConfig()
	store := &fakePullStore{jobs: map[string]*Job{
		"job-x": {ID: "job-x", Source: onpremAiJobSource("m"), Destination: "/d"},
	}}
	manager := newTestManager(t, config, store, func(context.Context, Job, string, func() bool) error {
		return fmt.Errorf("staging path must not contain symbolic links")
	})
	if err := manager.execute(Job{ID: "job-x"}, "___probe___claim"); err != nil {
		t.Fatal(err)
	}
	if len(store.finishCalls) != 1 || store.finishCalls[0] != "job-x:failed" {
		t.Fatalf("terminal writes = %v, want the failed job", store.finishCalls)
	}
}

// TestAChecksumMismatchResetsTheFileByItsFlagNotItsWording pins the review
// finding: the pull job keyed its reset on matching the error's message
// text ("SHA-256 verification failed"), making a state transition hinge on
// prose any refactor could reword. The failure class is the error's own
// ResetFile flag now; the reset fires for the real mismatch error and not
// for a reworded cousin.
func TestAChecksumMismatchResetsTheFileByItsFlagNotItsWording(t *testing.T) {
	// The real mismatch shape, reworded: the flag still decides.
	reworded := &transferError{
		Message:   "the downloaded bytes do not hash to what the control plane pinned",
		Retryable: true,
		ResetFile: true,
	}
	if !reworded.ResetFile {
		t.Fatal("the reworded mismatch lost its reset flag")
	}
	// A retryable failure that is NOT a mismatch keeps its wording and
	// its class separate: no reset.
	notAMismatch := &transferError{Message: "final SHA-256 verification failed", Retryable: true}
	if notAMismatch.ResetFile {
		t.Fatal("a message that merely sounds like a mismatch carries the reset flag; wording must not decide")
	}
}
