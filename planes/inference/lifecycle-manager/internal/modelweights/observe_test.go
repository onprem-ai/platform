package modelweights

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestObserveReportsTrackedDirectoriesAndDiskSizes(t *testing.T) {
	reconciler, _, root := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)

	// Reconcile one weight; simulate its download completing by writing the
	// directory to disk and setting the job state.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1,
		onpremWeightSpec("downloaded-model"),
	)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	downloadedDir := filepath.Join(root, "onprem-ai", "downloaded-model")
	if err := os.MkdirAll(downloadedDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(downloadedDir, "weights.bin"), make([]byte, 4064), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	// Every finished pull writes SHA256SUMS after its files (32 bytes here,
	// so the directory holds 4096 bytes).
	if err := os.WriteFile(filepath.Join(downloadedDir, "SHA256SUMS"), make([]byte, 32), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	queue.jobs[0].State = "completed"

	Observation := reconciler.Observe()
	if len(Observation.Directories) != 1 {
		t.Fatalf("directories = %d, want 1 tracked", len(Observation.Directories))
	}
	directory := Observation.Directories[0]
	if directory.ResourceID != "downloaded-model" || directory.Provider != "onprem-ai" {
		t.Fatalf("directory = %+v, want the tracked weight", directory)
	}
	if directory.Phase != ResourcePhaseReady {
		t.Fatalf("phase = %q, want READY for a completed job with the directory on disk", directory.Phase)
	}
	if directory.SizeBytes != 4096 {
		t.Fatalf("size = %d, want 4096 (the file we wrote)", directory.SizeBytes)
	}
	if directory.Error != nil {
		t.Fatalf("error = %+v, want nil for a completed weight", directory.Error)
	}
}

// Two directories holding the same file as hard links each count it in their
// size, and neither counts it as unshared: removing one frees only its own
// files. The blob store's name for a file does not make it shared.
func TestObserveReportsTheUnsharedBytesOfHardLinkedDirectories(t *testing.T) {
	reconciler, _, root := newTestReconciler(t)
	first := filepath.Join(root, "first-model")
	second := filepath.Join(root, "second-model")
	blobs := filepath.Join(root, blobDirectoryName, "sha256", "aa")
	for _, directory := range []string{first, second, blobs} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
	}
	write := func(path string, size int) {
		t.Helper()
		if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}
	link := func(existing, name string) {
		t.Helper()
		if err := os.Link(existing, name); err != nil {
			t.Skipf("hard links are not available here: %v", err)
		}
	}
	write(filepath.Join(first, "shared.bin"), 1000)
	link(filepath.Join(first, "shared.bin"), filepath.Join(second, "shared.bin"))
	link(filepath.Join(first, "shared.bin"), filepath.Join(blobs, "shared"))
	write(filepath.Join(first, "own.bin"), 300)
	link(filepath.Join(first, "own.bin"), filepath.Join(blobs, "own"))
	write(filepath.Join(second, "own.bin"), 50)

	sizes := map[string][2]int64{}
	for _, directory := range reconciler.Observe().Directories {
		sizes[directory.DirectoryName] = [2]int64{directory.SizeBytes, directory.UnsharedSizeBytes}
	}
	if got, want := sizes["first-model"], [2]int64{1300, 300}; got != want {
		t.Fatalf("first-model size, unshared = %v, want %v", got, want)
	}
	if got, want := sizes["second-model"], [2]int64{1050, 50}; got != want {
		t.Fatalf("second-model size, unshared = %v, want %v", got, want)
	}
}

func TestObserveReportsUntrackedDirectoriesAsReadyWithNoProvider(t *testing.T) {
	reconciler, _, root := newTestReconciler(t)

	// A directory that sits at the top level, not under a provider: reported
	// with no provider, ready, never touched.
	untrackedDir := filepath.Join(root, "someones-model")
	if err := os.MkdirAll(untrackedDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(untrackedDir, "file.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	Observation := reconciler.Observe()
	var untracked *directoryObservation
	for i := range Observation.Directories {
		if Observation.Directories[i].ResourceID == "" {
			untracked = &Observation.Directories[i]
		}
	}
	if untracked == nil {
		t.Fatal("the untracked directory was not observed, want it reported ready")
	}
	if untracked.Provider != "" {
		t.Fatalf("provider = %q, want empty (a top-level non-provider directory)", untracked.Provider)
	}
	if untracked.Phase != ResourcePhaseReady {
		t.Fatalf("phase = %q, want READY", untracked.Phase)
	}
	if untracked.SizeBytes != 100 {
		t.Fatalf("size = %d, want 100", untracked.SizeBytes)
	}
}

func TestObserveExcludesHiddenEntriesFromTheDiskScan(t *testing.T) {
	reconciler, _, root := newTestReconciler(t)

	// A staging directory (hidden) and the queue database (hidden) must not
	// appear as model weights.
	if err := os.MkdirAll(filepath.Join(root, ".downloads.sqlite"), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".some-job.partial"), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	Observation := reconciler.Observe()
	for _, directory := range Observation.Directories {
		if directory.DirectoryName == ".downloads.sqlite" || directory.DirectoryName == ".some-job.partial" {
			t.Fatalf("hidden entry %q was reported as a model weight", directory.DirectoryName)
		}
	}
}

func TestObserveReportsTransfersWithTheExactStatusMessages(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)

	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("model"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	cases := map[string]string{
		"queued":       "Queued",
		"snapshotting": "Resolving file list",
		"downloading":  "Downloading",
		"verifying":    "Verifying checksums",
		"completed":    "Downloaded",
		"cancelled":    "Cancelled",
	}
	var Observation Observation
	for state, wantMessage := range cases {
		queue.jobs[0].State = state
		Observation = reconciler.Observe()
		if len(Observation.Transfers) != 1 {
			t.Fatalf("transfers = %d for state %q, want 1", len(Observation.Transfers), state)
		}
		if Observation.Transfers[0].StatusMessage != wantMessage {
			t.Fatalf("status for %q = %q, want %q", state, Observation.Transfers[0].StatusMessage, wantMessage)
		}
	}

	// A failed job's status message names the error.
	errorMessage := "the disk filled up"
	queue.jobs[0].State = "failed"
	queue.jobs[0].ErrorMessage = &errorMessage
	Observation = reconciler.Observe()
	if Observation.Transfers[0].StatusMessage != "Failed: the disk filled up" {
		t.Fatalf("status = %q, want 'Failed: the disk filled up'", Observation.Transfers[0].StatusMessage)
	}
	if Observation.Transfers[0].Error == nil || Observation.Transfers[0].Error.Retryable {
		t.Fatalf("error = %+v, want non-retryable for a failed job", Observation.Transfers[0].Error)
	}

	// A retry_wait job reports retryable.
	queue.jobs[0].State = "retry_wait"
	Observation = reconciler.Observe()
	if Observation.Transfers[0].Error == nil || !Observation.Transfers[0].Error.Retryable {
		t.Fatalf("error = %+v, want retryable for a retry_wait job", Observation.Transfers[0].Error)
	}
}

func TestObserveReportsTheStorageInventory(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)

	Observation := reconciler.Observe()
	if Observation.Storage.Kind != storageKindModelWeights {
		t.Fatalf("kind = %q, want the model-weights storage kind", Observation.Storage.Kind)
	}
	if Observation.Storage.storageID != storageID {
		t.Fatalf("storage_id = %q, want model-weights", Observation.Storage.storageID)
	}
	if !Observation.Storage.Writable {
		t.Fatal("writable = false, want true (a temp directory is writable)")
	}
	if Observation.Storage.CapacityBytes <= 0 {
		t.Fatalf("capacity = %d, want a positive number from statfs", Observation.Storage.CapacityBytes)
	}
	if Observation.Storage.Error != nil {
		t.Fatalf("error = %+v, want nil for a healthy directory", Observation.Storage.Error)
	}
}

func TestObserveReportsResourceResultsForWeightsWithErrors(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()

	// A desired weight with no queue: the outcome is the queue-unavailable
	// error, and the resource result must reflect it.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("wanted"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	Observation := reconciler.Observe()
	if len(Observation.ResourceResults) != 1 {
		t.Fatalf("resource results = %d, want 1", len(Observation.ResourceResults))
	}
	result := Observation.ResourceResults[0]
	if result.ResourceID != "wanted" || result.Phase != resourcePhaseFailed {
		t.Fatalf("result = %+v, want FAILED for a weight with a queue-unavailable outcome", result)
	}
	if result.Error == nil || result.Error.Code != ReasonDownloadQueueUnavailable {
		t.Fatalf("error = %+v, want the queue-unavailable code", result.Error)
	}
}

// A download that ended failed reaches the error-report recorder once per
// job — never once per poll — and a job that left "failed" and failed again
// is a new terminal failure worth its own report.
func TestObserveRecordsOneErrorReportPerTerminalDownloadFailure(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)

	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	type recorded struct {
		code, message string
		context       map[string]string
	}
	var reports []recorded
	reconciler.SetErrorReportRecorder(func(code, message string, retryable bool, errorContext map[string]string) string {
		reports = append(reports, recorded{code: code, message: message, context: errorContext})
		return "report-1"
	})

	// The download ends failed with a complete reason.
	firstReason := "HTTP 503 from model storage"
	queue.jobs[0].State = "failed"
	queue.jobs[0].ErrorMessage = &firstReason
	reconciler.Observe()
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want one for the terminal failure", len(reports))
	}
	if reports[0].message != firstReason {
		t.Fatalf("message = %q, want the complete reason", reports[0].message)
	}
	if reports[0].context["model_weight_directory"] != "onprem-ai/weights" || reports[0].context["provider"] != "onprem-ai" {
		t.Fatalf("context = %v, want the model weight identities", reports[0].context)
	}

	// The next polls keep seeing the failed job: no second report.
	reconciler.Observe()
	reconciler.Observe()
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want the failure reported once, not once per poll", len(reports))
	}

	// A job without an error message is marked reported but has nothing
	// actionable to carry.
	queue.jobs[0].ErrorMessage = nil
	reconciler.Observe()
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want no report for a failure without a reason", len(reports))
	}

	// The first report's id is on the job's row: the failure names it.
	if queue.jobs[0].ErrorReportID == nil || *queue.jobs[0].ErrorReportID != "report-1" {
		t.Fatalf("the failed job's row names report %v, want report-1", queue.jobs[0].ErrorReportID)
	}

	// The job leaves "failed" (a retry, which clears the row's report the
	// way the store's Retry does) and fails again: a new terminal failure,
	// reported again.
	queue.jobs[0].State = "retry_wait"
	queue.jobs[0].ErrorReportID = nil
	reconciler.Observe()
	secondReason := "HTTP 503 from model storage, again"
	queue.jobs[0].State = "failed"
	queue.jobs[0].ErrorMessage = &secondReason
	reconciler.Observe()
	if len(reports) != 2 {
		t.Fatalf("reports = %d, want a second report for the new terminal failure", len(reports))
	}
	if reports[1].message != secondReason {
		t.Fatalf("message = %q, want the new reason", reports[1].message)
	}
}

// TestAnUnknownJobStateRecordsItsDefectErrorReportOnce: a job whose state
// the observation cannot classify is a defect in this node's software (the
// queue's states are a closed set), so it must reach the error-report
// recorder — once per job, not once per poll — and the resource result and
// the report carry the same defect wording.
func TestAnUnknownJobStateRecordsItsDefectErrorReportOnce(t *testing.T) {
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler, _, _ := newTestReconciler(t)
	reconciler.SetQueue(queue)
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	type recorded struct {
		code, message string
		context       map[string]string
	}
	var reports []recorded
	reconciler.SetErrorReportRecorder(func(code, message string, retryable bool, errorContext map[string]string) string {
		reports = append(reports, recorded{code: code, message: message, context: errorContext})
		return "report-unknown-state"
	})

	queue.jobs[0].State = "impossible"
	reconciler.Observe()
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want one defect report for the unclassifiable job", len(reports))
	}
	wantMessage := unknownJobStateMessage("impossible")
	if reports[0].code != reasonDownloadFailed {
		t.Fatalf("code = %q, want %q", reports[0].code, reasonDownloadFailed)
	}
	if reports[0].message != wantMessage {
		t.Fatalf("message = %q, want the defect wording %q", reports[0].message, wantMessage)
	}
	if reports[0].context["job_state"] != "impossible" || reports[0].context["job_id"] == "" {
		t.Fatalf("context = %v, want the job's id and impossible state", reports[0].context)
	}

	// The second observation of the same unclassifiable job reports nothing
	// new: once per job, not once per poll.
	reconciler.Observe()
	if len(reports) != 1 {
		t.Fatalf("reports after the second observation = %d, want still one (once per job)", len(reports))
	}

	// The resource result carries the same defect wording the report does.
	observation := reconciler.Observe()
	found := false
	for _, result := range observation.ResourceResults {
		if result.Error != nil && strings.Contains(result.Error.Message, "impossible state") {
			found = true
			if result.Error.Message != wantMessage {
				t.Fatalf("resource message = %q, want the same defect wording as the report", result.Error.Message)
			}
		}
	}
	if !found {
		t.Fatalf("no resource result carries the unknown-state defect wording: %+v", observation.ResourceResults)
	}
}
