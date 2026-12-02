// What turns a failure on this inference node into an error report: the
// three triggers (docs/architecture/error-reports.md, "Triggers on the inference node"). This file carries the first — unexpected
// exceptions — with one wrapper around the management stream loop, each
// reconciliation loop, the node's HTTP handlers and every CLI command.
// Trigger 2 (a replica, download or image pull ending FAILED) enters through
// RecordReconciliationFailure and is called from the reconcilers themselves;
// trigger 3 (an unclean shutdown) lives in start_marker.go.
//
// The writer is reachable through a process-wide accessor rather than
// threaded through five constructors: a reconciler that already has eight
// collaborators does not need a ninth, and no writer at all — a CLI command
// that runs before one exists — makes every wrapper inert without changing
// the wrapped code's behaviour.

package errorreports

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// The process's error report writer. Behind an RWMutex because the
// management stream's read loop, reconciliation loops and HTTP handlers all
// read it concurrently while exactly two installers exist.
var (
	installedWriterMu sync.RWMutex
	installedWriter   *Writer
)

// SetErrorReportWriter installs (or removes) the process's error report
// writer.
//
// replace=false — the default — is a no-op when a writer is already
// installed: a test installs its fake first and then exercises production
// code that would otherwise install a real one underneath it, and the CLI
// builds its writer lazily, only once a command has already failed, so it
// must leave a writer that was already there alone — and it clears only a
// writer it installed itself, so ownership is symmetric. replace=true is
// for the one caller that genuinely means "take over" and must say why in a
// comment. Passing nil always clears, so teardown is unambiguous.
func SetErrorReportWriter(writer *Writer, replace bool) {
	installedWriterMu.Lock()
	defer installedWriterMu.Unlock()
	if writer == nil {
		installedWriter = nil
		return
	}
	if installedWriter != nil && !replace {
		return
	}
	installedWriter = writer
}

// ErrorReportWriter returns the process's error report writer, or nil when
// none is installed — which is what makes every wrapper below inert rather
// than broken.
func ErrorReportWriter() *Writer {
	installedWriterMu.RLock()
	defer installedWriterMu.RUnlock()
	return installedWriter
}

// BuildErrorReportWriter is the one constructor the node's main and the CLI
// share: both install the writer it returns with SetErrorReportWriter(writer,
// false).
//
// The collector launcher is bound here and nowhere else: the writer guards
// the call, and there is no second helper and no second place a collector
// can be started. A WriterDependencies.Collector passed in is kept (tests
// and the composition root inject it this way), and a writer built without
// one logs the complete reason on every report instead of a package
// silently never completing.
func BuildErrorReportWriter(deps WriterDependencies) *Writer {
	return newWriter(deps)
}

// Site names where the failure happened, for the report's domain and
// operation and the ids that decide coalescing.
type Site struct {
	Domain    string
	Operation string
	// InvolvedObjectIDs are the ids of the platform objects the failure
	// involves, keyed by their id name; nil means none.
	InvolvedObjectIDs map[string]string
}

// UnexpectedExceptionMessage is the error's own words, redacted and capped
// at redaction.ErrorMessageLimitBytes — one place, so the error report row, the node's
// 500 body and the CLI's stderr line all say the same thing about the same
// failure. Never a class name alone: an operator
// reading the row must see the actionable reason (CLAUDE.md error
// transparency).
func UnexpectedExceptionMessage(err error) string {
	return redaction.RedactSensitiveText(
		fmt.Sprintf("%s: %v", ExceptionClassName(err), err),
		redaction.ErrorMessageLimitBytes,
	)
}

// ExceptionClassName is "%T" with the leading pointer marker trimmed — the
// same spelling the error report row carries: the package-qualified type.
func ExceptionClassName(err error) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", err), "*")
}

// RecordUnexpectedException writes one "unexpected-exception" error report;
// the empty string when no writer is installed. The message keeps the
// error's own words in full — redacted and capped, never a class name alone
// — and the report's exception is the error itself, so the stack is the
// goroutine's own, captured where the failure was handled
//
// A writer failure is logged in full and the empty string is returned:
// capture is never a second failure, and the original failure is unaffected.
// The Go writer cannot fail by contract, so the failure this guards is the
// message-building itself — an error whose Error() misbehaves — guarded
// the same way here, because the message is built inside the
// call.
func RecordUnexpectedException(ctx context.Context, err error, site Site) string {
	writer := ErrorReportWriter()
	if writer == nil {
		return ""
	}
	recorded := false
	defer func() {
		if recorded {
			return
		}
		if recovered := recover(); recovered != nil {
			typeName, detail := panicReason(recovered)
			slog.Error(fmt.Sprintf(
				"Could not record an error report for %s during '%s' (%s): %s; the "+
					"original failure is unaffected",
				site.Domain, site.Operation, typeName, detail,
			))
		}
	}()
	id := writer.RecordErrorReport(ctx, recordRequest{
		Domain:            site.Domain,
		Operation:         site.Operation,
		Error:             ErrorDetail{Code: CodeUnexpectedException, Message: UnexpectedExceptionMessage(err), Retryable: true, Context: map[string]string{}},
		Exception:         err,
		InvolvedObjectIDs: site.InvolvedObjectIDs,
	})
	recorded = true
	return id
}

// ReconciliationFailure is one resource that ended FAILED: trigger 2 of the
// three (error-reports.md, "Triggers on the inference node"), called from the reconciler that observed the failure.
//
// The reconciler's own ErrorDetail is the error report's error — carried
// whole, no summary invented — so the observed status, the event and the
// error report all carry the same one. This package takes
// errorreports.ErrorDetail rather than the reconciler's
// reconciliation.ResourceErrorDetail because internal/reconciliation imports
// this package for these triggers and the import must not close a cycle;
// the fields are identical and the reconciler's call site does the
// four-field copy (spec §4.2).
type ReconciliationFailure struct {
	Domain    string
	Operation string
	Error     ErrorDetail
	// InvolvedObjectIDs are the ids of the platform objects the failure
	// involves, keyed by their id name.
	InvolvedObjectIDs map[string]string
}

// CountErrorReportOccurrence counts one more occurrence on an error report
// the caller already holds the id of; nothing happens when no writer is
// installed or the id is empty.
func CountErrorReportOccurrence(errorReportID string) {
	writer := ErrorReportWriter()
	if writer == nil || errorReportID == "" {
		return
	}
	writer.CountErrorReportOccurrence(errorReportID)
}

// RecordReconciliationFailure writes the report for a resource that ended
// FAILED. Returns the empty string when no writer is installed — exactly
// what an event without an error report carries on the wire — and the same
// on a writer failure, logged in full: the reconciler's own failure handling
// is unaffected.
func RecordReconciliationFailure(ctx context.Context, failure ReconciliationFailure) string {
	writer := ErrorReportWriter()
	if writer == nil {
		return ""
	}
	recorded := false
	defer func() {
		if recorded {
			return
		}
		if recovered := recover(); recovered != nil {
			typeName, detail := panicReason(recovered)
			slog.Error(fmt.Sprintf(
				"Could not record an error report for the failed %s '%s' (%s): %s; the "+
					"reconciler's own failure handling is unaffected",
				failure.Domain, failure.Operation, typeName, detail,
			))
		}
	}()
	id := writer.RecordErrorReport(ctx, recordRequest{
		Domain:            failure.Domain,
		Operation:         failure.Operation,
		Error:             failure.Error,
		Exception:         nil,
		InvolvedObjectIDs: failure.InvolvedObjectIDs,
	})
	recorded = true
	return id
}

// CaptureUnexpectedException runs work, records one "unexpected-exception"
// report for a returned error, and returns that error unchanged — the
// exception still propagates and still ends what it ended; only a report is
// added.
//
// A cancellation is a shutdown, not a failure, and passes straight through
// unreported — exactly errors.Is(err, context.Canceled), including errors
// that wrap it, like the management stream's stream-end error. A deadline
// exceeded IS reported and recorded, and only a cancellation passes.
func CaptureUnexpectedException(
	ctx context.Context, site Site, work func(ctx context.Context) error,
) error {
	err := work(ctx)
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	RecordUnexpectedException(ctx, err, site)
	return err
}

// GpuHardwareFailure is one device health event of the failure class — the
// DCGM health monitoring's XID errors, row-remap failures, uncorrectable
// ECC and uncorrectable row remapping. The event is an operator-actionable
// hardware fault, not a defect in this node's software: the message is the
// operator-facing text with the next step (save the package, service or
// replace the card), and the package is what the operator attaches to a
// hardware case.
type GpuHardwareFailure struct {
	// GPUUUID is the GPU the event is about.
	GPUUUID string
	// EventKind is the health event's kind ("xid-error", ...), the same
	// vocabulary the audit ledger's row carries.
	EventKind string
	// Message is the complete operator-facing message with the next step.
	Message string
	// Context carries the event's own facts (metric family, value, the
	// device's index and model).
	Context map[string]string
}

// GpuHealthMonitoringFailure is the GPU health monitoring failing to start
// on a node that should run it: the exporter container could not be pulled,
// created, or it started and exited, and the node's GPUs are unwatched until
// it is fixed and the node restarted. The message is the complete
// operator-facing reason with the next step; the package is what the operator
// attaches to the case, and it carries the exporter's own log when the
// exporter stated its error.
type GpuHealthMonitoringFailure struct {
	// Message is the complete operator-facing message with the next step.
	Message string
	// Context carries the failure's own facts (the pinned exporter image).
	Context map[string]string
}

// RecordGpuHealthMonitoringFailure writes one
// "gpu-health-monitoring-failed" error report; the empty string when no
// writer is installed. A writer failure is logged in full and the empty
// string is returned, exactly like the other triggers: capture is never a
// second failure, and the node still reports the failure in its snapshot.
func RecordGpuHealthMonitoringFailure(ctx context.Context, failure GpuHealthMonitoringFailure) string {
	writer := ErrorReportWriter()
	if writer == nil {
		return ""
	}
	recorded := false
	defer func() {
		if recorded {
			return
		}
		if recovered := recover(); recovered != nil {
			typeName, detail := panicReason(recovered)
			slog.Error(fmt.Sprintf(
				"Could not record an error report for the GPU health monitoring start failure (%s): %s; the "+
					"node still reports the failure in its snapshot",
				typeName, detail,
			))
		}
	}()
	id := writer.RecordErrorReport(ctx, recordRequest{
		Domain:    DomainInferenceNodes,
		Operation: "dcgm-health-monitoring-start",
		Error: ErrorDetail{
			Code:      CodeGpuHealthMonitoringFailed,
			Message:   failure.Message,
			Retryable: true,
			Context:   failure.Context,
		},
		Exception:         nil,
		InvolvedObjectIDs: map[string]string{},
	})
	recorded = true
	return id
}

// RecordGpuHardwareFailure writes one "gpu-hardware-failure" error report;
// the empty string when no writer is installed. A writer failure is logged
// in full and the empty string is returned, exactly like the other
// triggers: capture is never a second failure, and the hardware event is
// still recorded in the audit ledger by the caller that saw it.
func RecordGpuHardwareFailure(ctx context.Context, failure GpuHardwareFailure) string {
	writer := ErrorReportWriter()
	if writer == nil {
		return ""
	}
	recorded := false
	defer func() {
		if recorded {
			return
		}
		if recovered := recover(); recovered != nil {
			typeName, detail := panicReason(recovered)
			slog.Error(fmt.Sprintf(
				"Could not record an error report for the GPU health event '%s' on %s (%s): %s; the "+
					"audit log's row for the same event is unaffected",
				failure.EventKind, failure.GPUUUID, typeName, detail,
			))
		}
	}()
	id := writer.RecordErrorReport(ctx, recordRequest{
		Domain:    DomainInferenceNodes,
		Operation: "dcgm-health-scan",
		Error: ErrorDetail{
			Code:      CodeGpuHardwareFailure,
			Message:   failure.Message,
			Retryable: true,
			Context:   failure.Context,
		},
		Exception:         nil,
		InvolvedObjectIDs: map[string]string{"gpu_uuid": failure.GPUUUID},
	})
	recorded = true
	return id
}

// DirectoryNotWritable is one directory this node writes and cannot: found
// by the start-up check or by a write that failed. The message is the
// complete operator-facing reason with the next step (the path, the cause,
// the fix); the context carries the facts it was built from.
type DirectoryNotWritable struct {
	Path    string
	Message string
	Context map[string]string
}

// RecordDirectoryNotWritable writes one expected-class
// "inference-node-directory-not-writable" error report naming the
// directory; the empty string when no writer is installed. The same
// directory failing again coalesces into the same report. A writer failure
// is logged in full and the empty string is returned, exactly like the
// other triggers.
func RecordDirectoryNotWritable(ctx context.Context, failure DirectoryNotWritable) string {
	writer := ErrorReportWriter()
	if writer == nil {
		return ""
	}
	recorded := false
	defer func() {
		if recorded {
			return
		}
		if recovered := recover(); recovered != nil {
			typeName, detail := panicReason(recovered)
			slog.Error(fmt.Sprintf(
				"Could not record an error report for the directory %s this node cannot write (%s): %s; the "+
					"node still reports it as the reason a software update cannot run",
				failure.Path, typeName, detail,
			))
		}
	}()
	id := writer.RecordErrorReport(ctx, recordRequest{
		Domain:    DomainInferenceNodes,
		Operation: "directory write check",
		Error: ErrorDetail{
			Code:      CodeDirectoryNotWritable,
			Message:   failure.Message,
			Retryable: true,
			Context:   failure.Context,
		},
		Exception:         nil,
		InvolvedObjectIDs: map[string]string{"directory": failure.Path},
	})
	recorded = true
	return id
}
