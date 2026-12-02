package downloadqueue

import (
	"testing"
)

// A retrying job's row names its streak's report; the attach lands only
// while the job is in a failure, the streak's own retries keep it, and an
// operator's retry clears it.
func TestAttachErrorReportFollowsTheJobsFailure(t *testing.T) {
	store := openTestStore(t)
	job, err := store.Enqueue(onpremAiSource("___probe___model"), "/weights/onprem-ai/___probe___model")
	if err != nil {
		t.Fatal(err)
	}

	// A job in no failure takes no report.
	if attached, err := store.AttachErrorReport(job.ID, "___probe___report-early"); err != nil || attached {
		t.Fatalf("attach to a queued job = %v (%v), want not attached", attached, err)
	}

	_, token, err := store.Claim("___probe___worker", 120)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ScheduleRetry(job.ID, token, 0, "download-failed", "the connection was reset"); err != nil {
		t.Fatal(err)
	}
	if attached, err := store.AttachErrorReport(job.ID, "___probe___report-streak"); err != nil || !attached {
		t.Fatalf("attach to a retrying job = %v (%v), want attached", attached, err)
	}

	// The streak's next claim keeps the report.
	_, token, err = store.Claim("___probe___worker", 120)
	if err != nil {
		t.Fatal(err)
	}
	if claimed, _ := store.Get(job.ID); claimed.ErrorReportID == nil || *claimed.ErrorReportID != "___probe___report-streak" {
		t.Fatalf("the claimed retry names report %v, want the streak's", claimed.ErrorReportID)
	}

	// A finish ends the failure the report named.
	code, message := "download-failed", "the storage refused the file"
	if err := store.Finish(job.ID, token, stateFailed, &code, &message); err != nil {
		t.Fatal(err)
	}
	if failed, _ := store.Get(job.ID); failed.ErrorReportID != nil {
		t.Fatalf("the failed job still names the streak's report %v", *failed.ErrorReportID)
	}
	if attached, err := store.AttachErrorReport(job.ID, "___probe___report-terminal"); err != nil || !attached {
		t.Fatalf("attach to a failed job = %v (%v), want attached", attached, err)
	}

	// An operator's retry clears it.
	if _, err := store.Retry(job.ID); err != nil {
		t.Fatal(err)
	}
	if retried, _ := store.Get(job.ID); retried.ErrorReportID != nil {
		t.Fatalf("the retried job still names report %v", *retried.ErrorReportID)
	}

	if _, err := store.AttachErrorReport(job.ID, ""); err == nil {
		t.Fatal("an empty error report id was accepted")
	}
}

// A database another release created before the columns gains them on
// open, with no report for its existing jobs, and its huggingface_files
