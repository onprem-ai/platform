// A download that fails and retries on its own writes one error report for
// its whole streak of failures, repeats coalesced into it; its id is on the
// download's row and on every error the node shows for the download. The
// streak ends with progress or with the download's finish; a download that
// then fails for good gets its own report.
package modelweights

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
)

// recordedReport is one call of the report function.
type recordedReport struct {
	errorReportID string
	code          string
	message       string
	retryable     bool
	context       map[string]string
}

// reportRecorder is the node's one report function, recorded: it mints a
// fresh id per call, the way the writer does for a new failure.
type reportRecorder struct {
	mu      sync.Mutex
	reports []recordedReport
}

func (r *reportRecorder) record(code, message string, retryable bool, errorContext map[string]string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := "___probe___report-" + string(rune('a'+len(r.reports)))
	r.reports = append(r.reports, recordedReport{errorReportID: id, code: code, message: message, retryable: retryable, context: errorContext})
	return id
}

func (r *reportRecorder) all() []recordedReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedReport(nil), r.reports...)
}

// streakFixture is one tracked model weight over the real download queue,
// with the manager's settlement driven by hand: each round claims the job
// and settles it with the given failure, the way one worker round does.
type streakFixture struct {
	reconciler *Reconciler
	store      *downloadqueue.Store
	manager    *Manager
	reports    *reportRecorder
	jobID      string
}

func newStreakFixture(t *testing.T) *streakFixture {
	t.Helper()
	reconciler, _, root := newTestReconciler(t)
	store, err := downloadqueue.Open(filepath.Join(root, QueueDatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	reconciler.SetQueue(&realQueueAdapter{store: store, root: root})
	reports := &reportRecorder{}
	reconciler.SetErrorReportRecorder(reports.record)
	if err := reconciler.Reconcile(context.Background(), desiredStateWithWeights(1, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	jobs, err := store.List(10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs after the reconcile = %v (%v), want the one download", jobs, err)
	}
	return &streakFixture{
		reconciler: reconciler,
		store:      store,
		manager:    newTestManager(t, DefaultManagerConfig(), NewStoreAdapter(store), nil),
		reports:    reports,
		jobID:      jobs[0].ID,
	}
}

// claim claims the download. A job waiting out its backoff is claimable
// once the backoff passed: the test runs in virtual time (synctest), and
// one minute -- the backoff's maximum -- passes it.
func (f *streakFixture) claim(t *testing.T) (downloadqueue.DownloadJob, string) {
	t.Helper()
	if f.job(t).State == JobStateRetryWait {
		time.Sleep(time.Minute)
	}
	claimed, token, err := f.store.Claim("___probe___worker", 120)
	if err != nil || claimed.ID != f.jobID {
		t.Fatalf("claim = %+v (%v), want the download", claimed, err)
	}
	return claimed, token
}

// failOnce claims the download and settles the claim with failure, the
// way one worker round does.
func (f *streakFixture) failOnce(t *testing.T, failure error) downloadqueue.DownloadJob {
	t.Helper()
	claimed, token := f.claim(t)
	if err := f.manager.settleJob(jobToBoundary(claimed), token, failure, false); err != nil {
		t.Fatalf("settleJob() error = %v", err)
	}
	return f.job(t)
}

func (f *streakFixture) job(t *testing.T) downloadqueue.DownloadJob {
	t.Helper()
	job, err := f.store.Get(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

// transferError is the download's error as the observation shows it.
func (f *streakFixture) transferError(t *testing.T) *ResourceError {
	t.Helper()
	for _, transfer := range f.reconciler.Observe().Transfers {
		if transfer.TransferID == f.jobID {
			return transfer.Error
		}
	}
	t.Fatal("the observation shows no transfer for the download")
	return nil
}

func TestARetryingDownloadWritesOneReportForItsStreak(t *testing.T) {
	synctest.Test(t, testARetryingDownloadWritesOneReportForItsStreak)
}

func testARetryingDownloadWritesOneReportForItsStreak(t *testing.T) {
	fixture := newStreakFixture(t)

	// The first failure of the streak: one expected report, retryable,
	// naming the download, in operator words.
	if waiting := fixture.failOnce(t, retryableTransferFailure()); waiting.State != JobStateRetryWait {
		t.Fatalf("state after the first failure = %s, want retry_wait", waiting.State)
	}
	shown := fixture.transferError(t)
	reports := fixture.reports.all()
	if len(reports) != 1 {
		t.Fatalf("reports after the first failure = %d, want the streak's one", len(reports))
	}
	streak := reports[0]
	if !streak.retryable || streak.code != reasonDownloadFailed {
		t.Fatalf("the streak's report = %+v, want a retryable %s", streak, reasonDownloadFailed)
	}
	if streak.context["download_job_id"] != fixture.jobID || streak.context["model_weight_directory"] != "onprem-ai/weights" {
		t.Fatalf("the streak's report context = %v, want the download and its model weight", streak.context)
	}
	for _, want := range []string{"Download of weights from the model storage", "retries it on its own",
		"\nCause: ", "connection reset by peer"} {
		if !strings.Contains(streak.message, want) {
			t.Errorf("the streak's message %q does not say %q", streak.message, want)
		}
	}
	for _, internal := range []string{"transferError", "*modelweights", "retry_wait", "download queue", "___probe___secret"} {
		if strings.Contains(streak.message, internal) {
			t.Errorf("the streak's message carries %q: %q", internal, streak.message)
		}
	}
	// The poll that wrote the report already shows its id, and the row
	// names it for every later poll.
	if shown == nil || shown.Context[errorReportIDContextKey] != streak.errorReportID {
		t.Fatalf("the shown error = %+v, want it to name the streak's report %s", shown, streak.errorReportID)
	}
	if row := fixture.job(t); row.ErrorReportID == nil || *row.ErrorReportID != streak.errorReportID {
		t.Fatalf("the row names report %v, want %s", row.ErrorReportID, streak.errorReportID)
	}

	// The streak goes on: more failures, more polls, no second report; the
	// shown error keeps naming the streak's.
	for range 3 {
		fixture.failOnce(t, retryableTransferFailure())
		shown = fixture.transferError(t)
	}
	if got := len(fixture.reports.all()); got != 1 {
		t.Fatalf("reports after the streak went on = %d, want the one report", got)
	}
	if shown == nil || shown.Context[errorReportIDContextKey] != streak.errorReportID {
		t.Fatalf("the shown error = %+v, want it to keep naming %s", shown, streak.errorReportID)
	}
	if row := fixture.job(t); row.ErrorReportID == nil || *row.ErrorReportID != streak.errorReportID {
		t.Fatalf("the row names report %v across the streak, want %s", row.ErrorReportID, streak.errorReportID)
	}

	// A restart of the node forgets every in-memory memory: the row's
	// report still names the streak, so nothing more is written.
	fixture.reconciler.reportedDownloadFailures = map[string]string{}
	fixture.transferError(t)
	if got := len(fixture.reports.all()); got != 1 {
		t.Fatalf("reports after the memory was lost = %d, want the row's one report", got)
	}
}

func TestATerminalFailureAfterAStreakGetsItsOwnReport(t *testing.T) {
	synctest.Test(t, testATerminalFailureAfterAStreakGetsItsOwnReport)
}

func testATerminalFailureAfterAStreakGetsItsOwnReport(t *testing.T) {
	fixture := newStreakFixture(t)
	fixture.failOnce(t, retryableTransferFailure())
	fixture.transferError(t)

	// The download now fails in a way retrying cannot change.
	failed := fixture.failOnce(t, &transferError{Message: "the model storage refused the file: HTTP 403", Retryable: false})
	if failed.State != jobStateFailed {
		t.Fatalf("state = %s, want failed", failed.State)
	}
	shown := fixture.transferError(t)
	reports := fixture.reports.all()
	if len(reports) != 2 {
		t.Fatalf("reports = %d, want the streak's and the terminal failure's", len(reports))
	}
	terminal := reports[1]
	if terminal.retryable || !strings.Contains(terminal.message, "failed.\nCause: the model storage refused the file: HTTP 403") {
		t.Fatalf("the terminal report = %+v, want a final failure naming its cause", terminal)
	}
	if shown == nil || shown.Context[errorReportIDContextKey] != terminal.errorReportID {
		t.Fatalf("the shown error = %+v, want it to name the terminal report %s", shown, terminal.errorReportID)
	}
}

func TestProgressEndsTheStreak(t *testing.T) {
	synctest.Test(t, testProgressEndsTheStreak)
}

func testProgressEndsTheStreak(t *testing.T) {
	fixture := newStreakFixture(t)
	fixture.failOnce(t, retryableTransferFailure())
	fixture.transferError(t)

	// The next attempt downloads a chunk before it fails again: the
	// progress ends the streak and clears its report from the row, and the
	// new failure is the first of a new streak, with its own report.
	claimed, token := fixture.claim(t)
	if err := fixture.store.SaveSnapshot(fixture.jobID, token, downloadqueue.ModelSnapshot{
		SnapshotSHA256: "___probe___snapshot",
		Files:          []downloadqueue.SnapshotFile{{RelativePath: "model.bin", Size: 128, SourceID: "___probe___source"}},
	}); err != nil {
		t.Fatal(err)
	}
	files, err := fixture.store.Files(fixture.jobID)
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %v (%v), want the snapshot's one", files, err)
	}
	if err := fixture.store.PrepareChunks(files[0].ID, token, 128, 64); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.RecordProgress(files[0].ID, token, 0, 64, nil); err != nil {
		t.Fatal(err)
	}
	if progressed := fixture.job(t); progressed.ErrorReportID != nil || progressed.ConsecutiveFailures != 0 {
		t.Fatalf("after progress the row names report %v with %d failures, want neither",
			progressed.ErrorReportID, progressed.ConsecutiveFailures)
	}
	if err := fixture.manager.settleJob(jobToBoundary(claimed), token, retryableTransferFailure(), false); err != nil {
		t.Fatal(err)
	}
	shown := fixture.transferError(t)
	reports := fixture.reports.all()
	if len(reports) != 2 {
		t.Fatalf("reports = %d, want a new report for the new streak", len(reports))
	}
	if shown == nil || shown.Context[errorReportIDContextKey] != reports[1].errorReportID {
		t.Fatalf("the shown error = %+v, want it to name the new streak's report %s", shown, reports[1].errorReportID)
	}
}
