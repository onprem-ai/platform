// A download's error report carries the failure's evidence and the job's
// progress, and a streak whose cause changes shows the newer cause in a
// report of its own that names the first: the writer cannot change a
// report it wrote, and inside its 60-second window a second report would
// only count as a repeat.
package modelweights

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// evidenceQueue is the real queue with the manager's memory of each
// download's newest failure, the pair the production Queue owns.
type evidenceQueue struct {
	*realQueueAdapter
	manager *Manager
}

func (q *evidenceQueue) FailureEvidence(jobID string) (DownloadFailureEvidence, bool) {
	return q.manager.FailureEvidence(jobID)
}

func newEvidenceStreakFixture(t *testing.T) *streakFixture {
	t.Helper()
	fixture := newStreakFixture(t)
	fixture.reconciler.SetQueue(&evidenceQueue{
		realQueueAdapter: &realQueueAdapter{store: fixture.store, root: fixture.reconciler.location.Root()},
		manager:          fixture.manager,
	})
	return fixture
}

// refusedWith503 is a storage refusal as the chunk download raises it,
// with its evidence.
func refusedWith503() error {
	return WithFailureEvidence(&transferError{
		Message: "storage temporarily returned HTTP 503: ___probe___bucket is rebalancing", Retryable: true, HTTPStatus: 503,
	}, map[string]string{
		knownerrors.DownloadSource:       "https://storage.example/___probe___bucket/weights/model.bin",
		knownerrors.DownloadHTTPResponse: "HTTP 503 Service Unavailable: ___probe___bucket is rebalancing",
		knownerrors.ProxyInUse:           "none: the request to storage.example goes direct, no proxy is configured for it",
	})
}

// connectionReset is a failure of another cause.
func connectionReset() error {
	return WithFailureEvidence(&transferError{
		Message: "the request to storage.example failed: read: connection reset by peer", Retryable: true,
	}, map[string]string{
		knownerrors.DownloadSource: "https://storage.example/___probe___bucket/weights/model.bin",
		knownerrors.ProxyInUse:     "http://[REDACTED]@proxy.example:3128",
	})
}

func TestAStreaksReportCarriesTheFailuresEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newEvidenceStreakFixture(t)
		fixture.failOnce(t, refusedWith503())
		fixture.transferError(t)

		reports := fixture.reports.all()
		if len(reports) != 1 {
			t.Fatalf("reports = %d, want the streak's one", len(reports))
		}
		report := reports[0]
		for key, want := range map[string]string{
			knownerrors.DownloadSource:       "https://storage.example/___probe___bucket/weights/model.bin",
			knownerrors.DownloadHTTPResponse: "HTTP 503 Service Unavailable: ___probe___bucket is rebalancing",
			knownerrors.ProxyInUse:           "none: the request to storage.example goes direct, no proxy is configured for it",
			knownerrors.DownloadProgress:     "0 bytes done, the file list was not resolved yet",
		} {
			if got := report.context[key]; got != want {
				t.Errorf("the report's %s = %q, want %q", key, got, want)
			}
		}
		if _, set := report.context[knownerrors.LatestCause]; set {
			t.Errorf("the streak's first report names a latest cause: %v", report.context)
		}
		// The operator message stays short: what failed, then its cause.
		if !strings.HasPrefix(report.message, "Download of weights from the model storage failed; the inference node retries it on its own.\nCause: storage temporarily returned HTTP 503") {
			t.Errorf("the report's message = %q, want what failed and its cause", report.message)
		}
	})
}

func TestAStreakWhoseCauseChangesWritesOneReportForTheNewCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newEvidenceStreakFixture(t)
		fixture.failOnce(t, refusedWith503())
		fixture.transferError(t)
		first := fixture.reports.all()[0]

		// Another cause, inside the writer's coalescing window after the
		// first report (the retry is claimed one minute later): the new
		// report waits, so the cause is not folded into the first as a
		// repeat.
		fixture.failOnce(t, connectionReset())
		shown := fixture.transferError(t)
		if got := len(fixture.reports.all()); got != 1 {
			t.Fatalf("reports inside the window = %d, want still one", got)
		}
		if shown == nil || shown.Context[errorReportIDContextKey] != first.errorReportID {
			t.Fatalf("the shown error = %+v, want it to name the first report until the new one exists", shown)
		}

		// Past the window, the next look writes the new cause's report,
		// naming the first; the row and the shown error name it.
		time.Sleep(streakCauseReportInterval)
		shown = fixture.transferError(t)
		reports := fixture.reports.all()
		if len(reports) != 2 {
			t.Fatalf("reports after the window = %d, want the first and the new cause's", len(reports))
		}
		changed := reports[1]
		if !changed.retryable || changed.code != reasonDownloadFailed {
			t.Errorf("the new cause's report = %+v, want a retryable %s", changed, reasonDownloadFailed)
		}
		if got := changed.context[knownerrors.LatestCause]; got != "the request to storage.example failed: read: connection reset by peer" {
			t.Errorf("latest_cause = %q, want the new cause", got)
		}
		if got := changed.context[previousErrorReportIDContextKey]; got != first.errorReportID {
			t.Errorf("previous_error_report_id = %q, want the first report %s", got, first.errorReportID)
		}
		if got := changed.context[knownerrors.ProxyInUse]; got != "http://[REDACTED]@proxy.example:3128" {
			t.Errorf("proxy_in_use = %q, want the new failure's own", got)
		}
		if _, stale := changed.context[knownerrors.DownloadHTTPResponse]; stale {
			t.Errorf("the new cause's report carries the first failure's HTTP answer: %v", changed.context)
		}
		if !strings.Contains(changed.message, "connection reset by peer") {
			t.Errorf("the new cause's message = %q, want the new cause", changed.message)
		}
		if shown == nil || shown.Context[errorReportIDContextKey] != changed.errorReportID {
			t.Fatalf("the shown error = %+v, want it to name the new report %s", shown, changed.errorReportID)
		}
		if row := fixture.job(t); row.ErrorReportID == nil || *row.ErrorReportID != changed.errorReportID {
			t.Fatalf("the row names report %v, want the new report %s", row.ErrorReportID, changed.errorReportID)
		}

		// Looking again, and the same cause again, long past the window,
		// write nothing more.
		time.Sleep(streakCauseReportInterval)
		fixture.transferError(t)
		for range 3 {
			fixture.failOnce(t, connectionReset())
			fixture.transferError(t)
		}
		if got := len(fixture.reports.all()); got != 2 {
			t.Fatalf("reports after the new cause repeated = %d, want two", got)
		}
	})
}

func TestATerminalFailureAfterAStreakNamesItsNewerCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newEvidenceStreakFixture(t)
		fixture.failOnce(t, refusedWith503())
		fixture.transferError(t)

		refused := WithFailureEvidence(&transferError{Message: "storage returned HTTP 403: the access grant expired", HTTPStatus: 403},
			map[string]string{knownerrors.DownloadHTTPResponse: "HTTP 403 Forbidden: the access grant expired"})
		fixture.failOnce(t, refused)
		fixture.transferError(t)

		reports := fixture.reports.all()
		if len(reports) != 2 {
			t.Fatalf("reports = %d, want the streak's and the terminal failure's", len(reports))
		}
		terminal := reports[1]
		if terminal.retryable {
			t.Errorf("the terminal report is retryable: %+v", terminal)
		}
		if got := terminal.context[knownerrors.LatestCause]; got != "storage returned HTTP 403: the access grant expired" {
			t.Errorf("latest_cause = %q, want the terminal failure's cause", got)
		}
		if got := terminal.context[knownerrors.DownloadHTTPResponse]; got != "HTTP 403 Forbidden: the access grant expired" {
			t.Errorf("download_http_response = %q, want the terminal failure's answer", got)
		}
	})
}

func TestAReportWithoutTheManagersMemoryCarriesTheRowsFacts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The plain queue (no memory of the failure, as after a restart):
		// the report has the job's progress and no evidence it did not see.
		fixture := newStreakFixture(t)
		fixture.failOnce(t, refusedWith503())
		fixture.transferError(t)
		report := fixture.reports.all()[0]
		if got := report.context[knownerrors.DownloadProgress]; got == "" {
			t.Errorf("the report has no download_progress: %v", report.context)
		}
		for _, key := range []string{knownerrors.DownloadSource, knownerrors.DownloadHTTPResponse, knownerrors.ProxyInUse} {
			if value, set := report.context[key]; set {
				t.Errorf("the report carries %s = %q without the failure's evidence", key, value)
			}
		}
	})
}
