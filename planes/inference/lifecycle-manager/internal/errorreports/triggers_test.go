// Trigger 1's tests: the wrapper records and
// re-raises, a cancellation passes with no report, a deadline exceeded is
// reported, everything is inert with no writer installed, a failing writer
// never breaks the wrapped code, the secret in an exception message is
// redacted before it is stored, installing does not replace an installed
// writer, and RecordReconciliationFailure carries the reconciler's own error
// verbatim.
package errorreports

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// hostileMessageError is an error whose message cannot be built — the
// writer cannot fail by contract, so the failure this guard exists for is
// building the message out of a misbehaving error.
type hostileMessageError struct{}

func (*hostileMessageError) Error() string { panic("the writer itself broke") }

// installTestWriter installs a writer over the fake store for the duration
// of one test and clears it after, so no test leaks a writer into the next.
func installTestWriter(t *testing.T) *seedTestWriter {
	t.Helper()
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	SetErrorReportWriter(fixture.writer, false)
	t.Cleanup(func() { SetErrorReportWriter(nil, false) })
	return fixture
}

func TestTheWrapperRecordsTheReportAndReRaises(t *testing.T) {
	fixture := installTestWriter(t)
	original := errors.New("the original reason")

	returned := CaptureUnexpectedException(context.Background(), Site{
		Domain:            DomainInferenceNodes,
		Operation:         "node connection to the control plane: desired_state",
		InvolvedObjectIDs: map[string]string{"desired_state_revision": "7"},
	}, func(context.Context) error { return original })

	if returned != original { //nolint:errorlint // the test asserts the exact error instance is returned, not an equal-or-wrapped one
		t.Fatalf("the wrapper returned %v, want the original error unchanged", returned)
	}
	fixture.writer.Drain(context.Background(), 0)
	records, err := fixture.store.ListErrorReports(context.Background(), 0)
	if err != nil || len(records) != 1 {
		t.Fatalf("rows = %d, %v; want 1", len(records), err)
	}
	report := records[0].Report
	if report.Error.Code != CodeUnexpectedException {
		t.Fatalf("error.code = %q, want unexpected-exception", report.Error.Code)
	}
	if !strings.Contains(report.Error.Message, "the original reason") {
		t.Fatalf("error.message = %q, want the error's own words", report.Error.Message)
	}
	if report.ExceptionClassName != "errors.errorString" {
		t.Fatalf("exception_class_name = %q", report.ExceptionClassName)
	}
	if report.Operation != "node connection to the control plane: desired_state" {
		t.Fatalf("operation = %q", report.Operation)
	}
	if report.InvolvedObjectIDs["desired_state_revision"] != "7" {
		t.Fatalf("involved_object_ids = %v", report.InvolvedObjectIDs)
	}
	if report.Domain != DomainInferenceNodes {
		t.Fatalf("domain = %q", report.Domain)
	}
}

func TestTheWrapperLetsACancellationThroughWithoutAReport(t *testing.T) {
	// A cancelled loop is a shutdown, not a failure — including an error
	// that wraps the cancellation.
	fixture := installTestWriter(t)
	cancelled := context.Canceled
	wrapped := fmtWrappedCanceled()

	returned := CaptureUnexpectedException(context.Background(), Site{
		Domain:    DomainInferenceNodes,
		Operation: "node connection to the control plane: read",
	}, func(context.Context) error { return wrapped })

	if !errors.Is(returned, cancelled) {
		t.Fatalf("the wrapper returned %v, want the cancellation unchanged", returned)
	}
	fixture.writer.Drain(context.Background(), 0)
	records, err := fixture.store.ListErrorReports(context.Background(), 0)
	if err != nil || len(records) != 0 {
		t.Fatalf("rows = %d, %v; want none (a cancellation is not a failure)", len(records), err)
	}
}

// fmtWrappedCanceled wraps context.Canceled the way the management stream's
// stream-end error does: the wrapper must see through the wrapping.
func fmtWrappedCanceled() error {
	return fmt.Errorf("the node connection to the control plane ended: %w", context.Canceled)
}

func TestTheWrapperLetsABareContextCancellationThrough(t *testing.T) {
	fixture := installTestWriter(t)
	returned := CaptureUnexpectedException(context.Background(), Site{
		Domain:    DomainInferenceNodes,
		Operation: "node connection to the control plane: read",
	}, func(ctx context.Context) error {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled.Err()
	})
	if !errors.Is(returned, context.Canceled) {
		t.Fatalf("the wrapper returned %v, want the bare cancellation", returned)
	}
	fixture.writer.Drain(context.Background(), 0)
	if records, _ := fixture.store.ListErrorReports(context.Background(), 0); len(records) != 0 {
		t.Fatalf("rows = %d, want none", len(records))
	}
}

func TestADeadlineExceededIsReported(t *testing.T) {
	// A deadline exceeded is recorded as a failure; only a cancellation
	// passes.
	fixture := installTestWriter(t)

	returned := CaptureUnexpectedException(context.Background(), Site{
		Domain:    DomainInferenceNodes,
		Operation: "node connection to the control plane: snapshot",
	}, func(context.Context) error { return context.DeadlineExceeded })

	if !errors.Is(returned, context.DeadlineExceeded) {
		t.Fatalf("the wrapper returned %v, want the deadline error unchanged", returned)
	}
	fixture.writer.Drain(context.Background(), 0)
	records, _ := fixture.store.ListErrorReports(context.Background(), 0)
	if len(records) != 1 {
		t.Fatalf("rows = %d, want 1 (a deadline exceeded is a failure)", len(records))
	}
	if !strings.Contains(records[0].Report.Error.Message, "context deadline exceeded") {
		t.Fatalf("error.message = %q", records[0].Report.Error.Message)
	}
}

func TestTheWrapperIsInertWhenNoWriterIsInstalled(t *testing.T) {
	// A CLI command running before the writer exists must still behave
	// normally.
	SetErrorReportWriter(nil, false)
	original := errors.New("still raised")

	returned := CaptureUnexpectedException(context.Background(), Site{
		Domain:    DomainInferenceNodes,
		Operation: "onprem-ai-node doctor",
	}, func(context.Context) error { return original })

	if returned != original { //nolint:errorlint // the test asserts the exact error instance is returned, not an equal-or-wrapped one
		t.Fatalf("the wrapper returned %v, want the original error", returned)
	}
	if id := RecordUnexpectedException(context.Background(), original, Site{
		Domain: DomainInferenceNodes, Operation: "onprem-ai-node doctor",
	}); id != "" {
		t.Fatalf("RecordUnexpectedException returned %q with no writer installed", id)
	}
}

func TestRecordUnexpectedExceptionReturnsTheIdForACaughtException(t *testing.T) {
	// The reconciliation loops already catch, log and continue; they call
	// this.
	fixture := installTestWriter(t)
	raised := errors.New("Docker socket vanished")

	errorReportID := RecordUnexpectedException(context.Background(), raised, Site{
		Domain:    DomainModelImages,
		Operation: "reconcile model images",
	})

	if errorReportID == "" {
		t.Fatal("no id came back for a caught exception")
	}
	fixture.writer.Drain(context.Background(), 0)
	row := fixture.store.row(errorReportID)
	if row.Report.Domain != DomainModelImages {
		t.Fatalf("the row's domain = %q, want model-images", row.Report.Domain)
	}
	if row.Report.Error.Retryable != true {
		t.Fatalf("error.retryable = %v, want true", row.Report.Error.Retryable)
	}
}

func TestAFailingWriterNeverBreaksTheWrappedCode(t *testing.T) {
	// The message is built inside the call, so an error whose own message
	// misbehaves is the writer failure this guard exists for; the wrapped
	// code's failure is unaffected either way.
	SetErrorReportWriter(nil, false)
	defer SetErrorReportWriter(nil, false)
	original := &hostileMessageError{}

	returned := CaptureUnexpectedException(context.Background(), Site{
		Domain:    DomainInferenceNodes,
		Operation: "node connection to the control plane: read",
	}, func(context.Context) error { return original })

	if returned != error(original) { //nolint:errorlint // the test asserts the exact error instance is returned, not an equal-or-wrapped one
		t.Fatalf("the wrapper returned %v, want the original failure unchanged", returned)
	}
	if recovered := func() (recovered any) {
		defer func() { recovered = recover() }()
		RecordUnexpectedException(context.Background(), original, Site{
			Domain: DomainInferenceNodes, Operation: "reconcile model images",
		})
		return
	}(); recovered != nil {
		t.Fatalf("RecordUnexpectedException raised %v into its caller", recovered)
	}
}

func TestTheSecretInAnExceptionMessageIsRedactedBeforeItIsStored(t *testing.T) {
	// The reason survives in full; the credential inside it does not
	// (CLAUDE.md error transparency).
	fixture := installTestWriter(t)

	// The returned error is the seeded one; the stored row is the assertion
	// below.
	_ = CaptureUnexpectedException(context.Background(), Site{
		Domain:    DomainInferenceNodes,
		Operation: "node connection to the control plane: read",
	}, func(context.Context) error {
		return errors.New("refused with license_key='super-secret-value'")
	})
	fixture.writer.Drain(context.Background(), 0)

	records, _ := fixture.store.ListErrorReports(context.Background(), 0)
	if len(records) != 1 {
		t.Fatalf("rows = %d, want 1", len(records))
	}
	message := records[0].Report.Error.Message
	if !strings.Contains(message, "refused with") {
		t.Fatalf("the reason was not kept in full: %q", message)
	}
	if strings.Contains(message, "super-secret-value") {
		t.Fatalf("the secret reached the row: %q", message)
	}
}

func TestInstallingAWriterDoesNotReplaceOneThatIsAlreadyThere(t *testing.T) {
	// replace=false is what lets a test's fake survive the production wiring,
	// and the CLI's writer and the node's writer coexist under `onprem-ai-node
	// run`; passing nil always clears, so teardown is unambiguous.
	SetErrorReportWriter(nil, false)
	defer SetErrorReportWriter(nil, false)
	first := newWriter(WriterDependencies{})
	second := newWriter(WriterDependencies{})

	SetErrorReportWriter(first, false)
	SetErrorReportWriter(second, false)
	if ErrorReportWriter() != first {
		t.Fatal("an install displaced a writer that was already installed")
	}

	SetErrorReportWriter(second, true) // the one caller that means "take over"
	if ErrorReportWriter() != second {
		t.Fatal("replace=true did not take over")
	}

	SetErrorReportWriter(nil, false)
	if ErrorReportWriter() != nil {
		t.Fatal("passing nil did not clear the installed writer")
	}
}

func TestRecordReconciliationFailureCarriesTheReconcilersOwnError(t *testing.T) {
	// Trigger 2's entry point (docs/architecture/error-reports.md, "Triggers on the inference node"): the reconciler's ErrorDetail is the
	// error report's error, so the observed status, the event and the report
	// agree — no summary is invented.
	fixture := installTestWriter(t)
	detail := ErrorDetail{
		Code:      "container-exited",
		Message:   "exit 1",
		Retryable: true,
		Context:   map[string]string{"exit_code": "1"},
	}

	errorReportID := RecordReconciliationFailure(context.Background(), ReconciliationFailure{
		Domain:            DomainInferenceServices,
		Operation:         "reconcile inference service replica",
		Error:             detail,
		InvolvedObjectIDs: map[string]string{"inference_service_replica_id": "r-1"},
	})

	if errorReportID == "" {
		t.Fatal("no id came back for a reconciliation failure")
	}
	fixture.writer.Drain(context.Background(), 0)
	row := fixture.store.row(errorReportID)
	if row.Report.Domain != DomainInferenceServices {
		t.Fatalf("domain = %q", row.Report.Domain)
	}
	if row.Report.Operation != "reconcile inference service replica" {
		t.Fatalf("operation = %q", row.Report.Operation)
	}
	if row.Report.Error.Code != detail.Code ||
		row.Report.Error.Message != detail.Message ||
		row.Report.Error.Retryable != detail.Retryable ||
		row.Report.Error.Context["exit_code"] != "1" {
		t.Fatalf("the report's error = %+v, want the reconciler's own %+v",
			row.Report.Error, detail)
	}
	if row.Report.ExceptionClassName != "" {
		t.Fatalf("exception_class_name = %q, want empty (no exception was raised)",
			row.Report.ExceptionClassName)
	}
	if row.Report.InvolvedObjectIDs["inference_service_replica_id"] != "r-1" {
		t.Fatalf("involved_object_ids = %v", row.Report.InvolvedObjectIDs)
	}
}

func TestRecordReconciliationFailureReportsNoIdWhenNothingIsInstalled(t *testing.T) {
	// An empty string is what an event without an error report carries on
	// the wire.
	SetErrorReportWriter(nil, false)
	defer SetErrorReportWriter(nil, false)

	id := RecordReconciliationFailure(context.Background(), ReconciliationFailure{
		Domain:    DomainModelImages,
		Operation: "reconcile model image pull",
		Error: ErrorDetail{
			Code: "pull-failed", Message: "registry refused", Retryable: true,
		},
		InvolvedObjectIDs: map[string]string{},
	})
	if id != "" {
		t.Fatalf("RecordReconciliationFailure returned %q with no writer installed", id)
	}
}

func TestTheUnexpectedExceptionMessageIsRedactedAndCapped(t *testing.T) {
	message := UnexpectedExceptionMessage(
		errors.New("refused with license_key='super-secret-value' " + strings.Repeat("x", 10_000)),
	)
	if !strings.Contains(message, "refused with") {
		t.Fatalf("the reason was not kept: %q", message[:80])
	}
	if strings.Contains(message, "super-secret-value") {
		t.Fatalf("the secret survived: %q", message[:80])
	}
	if len(message) > redaction.ErrorMessageLimitBytes {
		t.Fatalf("the message is %d bytes, want at most %d", len(message), redaction.ErrorMessageLimitBytes)
	}
	if !strings.HasPrefix(message, "errors.errorString: ") {
		t.Fatalf("the message does not carry the class name: %q", message[:80])
	}
}

func TestExceptionClassNameTrimsThePointerMarker(t *testing.T) {
	if got := ExceptionClassName(errors.New("boom")); got != "errors.errorString" {
		t.Fatalf("ExceptionClassName(errors.New) = %q", got)
	}
	pointer := &testFailureError{message: "boom"}
	if got := ExceptionClassName(pointer); got != "errorreports.testFailureError" {
		t.Fatalf("ExceptionClassName of a pointer error = %q, want the marker trimmed", got)
	}
}

func TestBuildErrorReportWriterKeepsAnInjectedCollector(t *testing.T) {
	// The one constructor the node's main and the CLI share: a collector
	// launcher a caller passed in is the one that runs (the collector port's
	// own launcher is bound here when it lands; a writer built without one
	// says so in the log, never silently).
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	writer := BuildErrorReportWriter(WriterDependencies{
		Store:                 fixture.store,
		Settings:              func(context.Context) (ResolvedSettings, error) { return ResolvedSettings{}, nil },
		Outbox:                fixture.outbox,
		Rings:                 NewRings(),
		InferenceNodeID:       inferenceNodeID,
		Collector:             fixture.launcher.Launch,
		ObservedStateRevision: func() uint64 { return 0 },
		Clock:                 func() time.Time { return time.Now().UTC() },
		Log:                   slog.New(slog.DiscardHandler),
	})

	errorReportID := writer.RecordErrorReport(context.Background(), recordRequest{
		Domain: DomainInferenceNodes, Operation: "onprem-ai-node run",
		Error: ErrorDetail{Code: "boot-failed", Message: "the data directory refused"},
	})
	writer.Drain(context.Background(), 0)

	if launches := fixture.launcher.launches(); len(launches) != 1 || launches[0] != errorReportID {
		t.Fatalf("the injected collector ran %v, want [%s]", launches, errorReportID)
	}
}

func TestTheProcessWideWriterIsSafeToReadFromManyGoroutines(t *testing.T) {
	SetErrorReportWriter(nil, false)
	defer SetErrorReportWriter(nil, false)
	first := newWriter(WriterDependencies{})
	SetErrorReportWriter(first, false)

	var waitGroup sync.WaitGroup
	for index := 0; index < 16; index++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			if ErrorReportWriter() != first {
				t.Error("a concurrent read saw a different writer")
			}
		}()
	}
	waitGroup.Wait()
}
