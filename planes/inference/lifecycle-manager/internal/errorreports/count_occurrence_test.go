package errorreports

import (
	"context"
	"testing"
	"time"
)

// A repeat whose report the caller already names (a restart streak naming its
// cause's report) counts on that report, however long after it was written:
// the writer's own coalescing window does not apply.
func TestARepeatNamedByItsReportIDCountsOnThatReport(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	fixture := newSeedTestWriter(t, seedWriterOptions{clock: func() time.Time { return now }})
	SetErrorReportWriter(fixture.writer, false)
	t.Cleanup(func() { SetErrorReportWriter(nil, false) })

	errorReportID := RecordReconciliationFailure(context.Background(), ReconciliationFailure{
		Domain:    DomainInferenceServices,
		Operation: "reconcile inference service replica",
		Error:     ErrorDetail{Code: "inference-service-replica-container-exited", Message: "___probe___ exited"},
	})
	fixture.writer.Drain(context.Background(), 0)

	// Far outside the writer's 60-second window.
	for range 2 {
		now = now.Add(10 * time.Minute)
		CountErrorReportOccurrence(errorReportID)
	}
	fixture.writer.Drain(context.Background(), 0)

	if fixture.store.count() != 1 {
		t.Fatalf("rows = %d, want the one report", fixture.store.count())
	}
	row := fixture.store.row(errorReportID)
	if row.Report.OccurrenceCount != 3 {
		t.Fatalf("occurrence_count = %d, want 3", row.Report.OccurrenceCount)
	}
	if !row.Report.LastOccurredAt.Equal(now) {
		t.Fatalf("last_occurred_at = %v, want %v", row.Report.LastOccurredAt, now)
	}
}

// An empty id or no writer counts nothing and never fails the caller.
func TestCountingWithoutAWriterOrAnIDDoesNothing(t *testing.T) {
	SetErrorReportWriter(nil, false)
	CountErrorReportOccurrence("___probe___-report")
	CountErrorReportOccurrence("")
}
