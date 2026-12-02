// Stage 1, the seed: bounded, in-memory work plus a few small file writes,
// a few milliseconds, inside the lifecycle manager process (docs/architecture/error-reports.md, "Capture in two stages").
//
//   - mint the UUIDv7 and build the error report metadata;
//   - render the goroutine stack captured at record time, redacted, capped
//     at 1 MiB, led by the exception class and message (Go has no traceback
//     objects and no stack locals; the rest of the package carries the
//     evidence the locals would);
//   - copy the three in-process rings, which live here and nowhere else;
//   - write manifest.json (partial), stack_trace.txt, log_tail.txt,
//     metrics_history.prom and the ring-sourced part of timeline.json, and
//     insert the row with package_state = PENDING;
//   - append the report to the durable outbox;
//   - launch stage 2.
//
// **The caller waits for none of that.** recordErrorReport mints the id,
// performs the one step whose answer the caller needs — the coalescing
// lookup, a single read that decides which id it is handed — and schedules
// everything else as a background goroutine. The callers are a
// reconciliation loop, the management stream's read loop, an HTTP handler
// and a CLI command (error-reports.md, "Triggers on the inference node"); making any of them wait for a file write, a
// row insert and a collector child that bounds itself at a minute would be a
// failure holding up the node (error-reports.md, "Design rules"). Drain waits for
// what is outstanding, which is what a test needs before it asserts and what
// a shutting-down process needs before its loop closes.
//
// **Every step is wrapped so that it can never raise into the caller**, and
// each step is wrapped on its own rather than the whole sequence together: a
// blocked package directory must not also cost the row, the outbox event and
// the collector, because a row with no files still tells an operator what
// failed and where. A step that fails is logged with its complete reason and
// the next step runs. The id is minted first and returned unconditionally,
// because the caller may already have put it in a response or on an event.
//
// manifest.json lists the files that actually landed, so a package never
// advertises contents it does not have.

package errorreports

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// coalescingWindowSeconds is the window inside which a repeat increments the
// count instead of writing a second report (error-reports.md, "Coalescing").
const coalescingWindowSeconds = 60

// stackTraceLimitBytes is the whole stack trace file's cap (error-reports.md, "Capture in two stages").
const stackTraceLimitBytes = 1024 * 1024

// ShutdownDrainTimeout is how long a process on its way out waits for the
// error reports still being written: long enough for the seed's own writes
// many times over — the collector child is a separate process and finishes
// its package whether or not this one is still here to watch.
const ShutdownDrainTimeout = 10 * time.Second

// InterruptedCollectionReason is what an error report's package state says
// when the node stopped between the seed and the collector. Spelled once,
// because the sweep writes it and a test reads it back.
const InterruptedCollectionReason = "the inference node stopped before its collector could run"

// manifestFileName is the manifest's name inside the package directory.
const manifestFileName = "manifest.json"

// seedFileDescriptions is the frozen file-description vocabulary, verbatim:
// these strings reach the operator on the control plane's detail page, so
// the same words describe the same files. The one deliberate difference is
// the stack trace description: Go frames carry no locals, and a description
// must never advertise contents the file cannot contain.
var seedFileDescriptions = map[string]string{
	"stack_trace.txt": "Full stack trace of the failing goroutine, redacted",
	"log_tail.txt": "This inference node's log lines of the fifteen minutes before " +
		"the failure, at most 5000, redacted",
	"metrics_history.prom": "Fifteen minutes of this inference node's own telemetry in " +
		"Prometheus text exposition with millisecond timestamps",
	"timeline.json": "Everything that happened on this inference node in the fifteen " +
		"minutes before the failure, in time order",
}

// Store is the durable state the writer reads and writes: the nine row
// operations of the error-reports section,
// implemented by *state.errorReportStore (internal/state/errorreports.go).
type errorReportStore interface {
	// InsertErrorReport writes one new error report row.
	InsertErrorReport(ctx context.Context, report Report, coalescingKey, packagePath string) error
	// UpdateErrorReportPackage records what a package became and hands back
	// the whole row; nil when no row carries the id.
	UpdateErrorReportPackage(
		ctx context.Context,
		errorReportID string,
		packageState PackageState,
		packageStateReason string,
		packageSizeBytes int64,
		packageFiles []PackageFile,
	) (*LocalRecord, error)
	// FindCoalescableErrorReport returns the newest row for the coalescing
	// key no older than the bound; nil when no row is coalescable.
	FindCoalescableErrorReport(ctx context.Context, coalescingKey string, notOlderThan time.Time) (*LocalRecord, error)
	// RecordErrorReportOccurrence counts one coalesced repeat and hands back
	// the updated row; nil when no row carries the id. A detail replaces
	// the report's message and context with the streak's; nil keeps them.
	RecordErrorReportOccurrence(
		ctx context.Context, errorReportID string, occurredAt time.Time, detail *OccurrenceDetail,
	) (*LocalRecord, error)
	// GetErrorReport returns one row; nil when no row carries the id.
	GetErrorReport(ctx context.Context, errorReportID string) (*LocalRecord, error)
	// ListErrorReports returns the rows newest first.
	ListErrorReports(ctx context.Context, limit int) ([]LocalRecord, error)
	// ListErrorReportsAwaitingCollection returns the rows whose collector
	// never reported back.
	ListErrorReportsAwaitingCollection(ctx context.Context) ([]LocalRecord, error)
	// ListErrorReportsForEviction returns the rows holding bytes on this
	// node, oldest first.
	ListErrorReportsForEviction(ctx context.Context) ([]LocalRecord, error)
	// MarkErrorReportEvicted records that a package is gone and hands back
	// the row to resend.
	MarkErrorReportEvicted(ctx context.Context, errorReportID string, reason string) (*LocalRecord, error)
}

// settingsSource answers where this node's error report packages go and how
// many bytes it may keep. It takes a context because the answer comes from
// the desired state in force — never from the database.
type settingsSource func(ctx context.Context) (ResolvedSettings, error)

// collectorLauncher starts the collector child for one error report. The
// writer guards the call; the launcher itself awaits the child under the
// collector concurrency slots, so this is the one place a collector is
// started and the writer never spawns a second goroutine for it.
type collectorLauncher func(ctx context.Context, errorReportID string) error

// WriterDependencies is everything the writer is constructed from. The
// struct can hold a nil collaborator, and the writer
// answers an unwired seam with a logged reason for exactly that step rather
// than a panic — the same guarantee every other step failure has.
type WriterDependencies struct {
	Store errorReportStore
	// Settings resolves the package directory and cap.
	Settings settingsSource
	// Outbox is the durable event stream the report is appended to;
	// satisfied by *nodeevents.Outbox unchanged.
	Outbox Outbox
	// Rings are the three in-process rings the seed copies.
	Rings *Rings
	// InferenceNodeID is this node's own id, stamped onto every report the
	// writer sends; the rows do not persist it, so the writer is where it
	// lives.
	InferenceNodeID string
	// InferenceNodeRelease is this node's release. Every report's context
	// carries it as inference_node_release, so a report alone says which
	// release failed; empty leaves it out (a test's writer).
	InferenceNodeRelease string
	// Collector starts stage 2 for one error report.
	Collector collectorLauncher
	// ObservedStateRevision returns the desired state revision the node is
	// currently running, or 0 when it cannot be read — an event stamped 0
	// is worth far more than no event.
	ObservedStateRevision func() uint64
	// Clock is the time the report occurred at; nil means now, in UTC.
	// Injected so tests move time.
	Clock func() time.Time
	// Log is where the seed's own failures are logged; nil means the
	// process's default logger.
	Log *slog.Logger
}

// recordRequest is one error report to write: where the failure happened
// (the domain and operation name its area and its step), the failure itself,
// the exception when one was raised, and the ids of the platform objects the
// failure involves. Exception is nil for a reconciliation failure or an
// unclean shutdown — no exception was ever raised.
type recordRequest struct {
	Domain    string
	Operation string
	Error     ErrorDetail
	// Exception is nil when no exception was raised.
	Exception error
	// InvolvedObjectIDs are the ids of the platform objects the failure
	// involves, keyed by their id name; nil means none.
	InvolvedObjectIDs map[string]string
	// PreviousProcessLog is the log tail of an inference node process that
	// died, read by the start that reports its unclean shutdown: the seed
	// writes it as log_tail.txt, so the package holds exactly the lines the
	// report's message says it holds. Nil for every other report.
	PreviousProcessLog *previousProcessLog
	// StreakCoalescingKey, when set, is the coalescing key the report is
	// stored under in place of the one its shape gives, and the writer does
	// not look for a repeat to count it on: the caller already looked under
	// this key and decided that this failure starts a new streak (a machine
	// restart streak, machine_restart_streak.go). Empty for every other
	// report.
	StreakCoalescingKey string
}

// OccurrenceDetail is the message and context a counted repeat replaces a
// report's with: the ones that describe every occurrence so far.
type OccurrenceDetail struct {
	Message string
	Context map[string]string
}

// previousProcessLog is a dead inference node process's own log lines,
// redacted, with the package file description that names the process.
type previousProcessLog struct {
	text        string
	description string
}

// Writer is the inference node's one entry point for writing an error
// report: the control plane's record_error_report minus the three
// HTTP-only arguments — the node has no request to capture, no user and no
// client IP.
type Writer struct {
	store                 errorReportStore
	settings              settingsSource
	outbox                Outbox
	rings                 *Rings
	inferenceNodeID       string
	inferenceNodeRelease  string
	collector             collectorLauncher
	observedStateRevision func() uint64
	clock                 func() time.Time
	log                   *slog.Logger

	// mu guards writingByCoalescingKey.
	mu sync.Mutex
	// writingByCoalescingKey maps a coalescing key to the error report
	// being written for it right now, and the task writing it. The
	// coalescing lookup reads the store, and the row is inserted by a
	// background task; without this map two failures of one shape inside
	// one instant both miss the row that neither has written yet, and one
	// fault becomes two error reports and two packages.
	writingByCoalescingKey map[string]inFlightWriting

	// pendingMu guards pending.
	pendingMu sync.Mutex
	// pending tracks the background tasks, so the loop cannot lose a
	// half-written package and Drain can find what is still running.
	pending []*writerTask
}

// inFlightWriting is one error report still being written for a coalescing
// key; done closes when its writer task has finished.
type inFlightWriting struct {
	errorReportID string
	done          chan struct{}
}

// writerTask is one background task of the seed: the done channel a repeat
// can wait on, and the cancel function Drain uses to cut it short.
type writerTask struct {
	done   chan struct{}
	cancel context.CancelFunc
}

// newWriter builds the writer over its dependencies.
func newWriter(deps WriterDependencies) *Writer {
	clock := deps.Clock
	if clock == nil {
		// The default clock is UTC now, so the
		// report's occurred_at is UTC and stores and renders in one spelling.
		clock = func() time.Time { return time.Now().UTC() }
	}
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	return &Writer{
		store:                  deps.Store,
		settings:               deps.Settings,
		outbox:                 deps.Outbox,
		rings:                  deps.Rings,
		inferenceNodeID:        deps.InferenceNodeID,
		inferenceNodeRelease:   deps.InferenceNodeRelease,
		collector:              deps.Collector,
		observedStateRevision:  deps.ObservedStateRevision,
		clock:                  clock,
		log:                    log,
		writingByCoalescingKey: map[string]inFlightWriting{},
	}
}

// RecordErrorReport starts one error report and returns its id. Never
// fails, never blocks on anything but the coalescing lookup, and always
// returns an id — the caller may already have put it in a response or on an
// event, and a capture must never become a second failure.
//
// The only step in front of the caller is the coalescing lookup, because it
// decides which id this call is handed: a repeat inside the 60-second window
// returns the id of the report it coalesces onto, counted and resent in the
// background. The package files, the row, the outbox append and the
// collector child run in a background goroutine on the writer's own context:
// the caller is a loop that has just failed, and it must go on failing at
// its own pace (error-reports.md, "Design rules").
func (w *Writer) RecordErrorReport(ctx context.Context, request recordRequest) (errorReportID string) {
	errorReportID = NewErrorReportID()
	completed := false
	defer func() {
		if completed {
			return
		}
		// The outermost guard, for what is left: reading the clock and
		// building the metadata — anything a guarded step could not have
		// anticipated. A panic here is logged with its complete reason and
		// the minted id is still returned: the caller may already have put
		// it in a response or on an event, and a capture is never a second
		// failure.
		if recovered := recover(); recovered != nil {
			logPanicStepFailure(w.log, fmt.Sprintf(
				"record error report %s for %s during '%s'",
				errorReportID, request.Domain, request.Operation,
			), recovered)
		}
	}()
	id := w.record(ctx, errorReportID, request)
	completed = true
	return id
}

// InferenceNodeReleaseContextKey names the context entry that carries the
// release of the inference node that wrote the report.
const InferenceNodeReleaseContextKey = "inference_node_release"

// withInferenceNodeRelease is the context with the node's release added: a
// copy, so the caller's map is never written. A context that already names a
// release keeps it; an empty release adds nothing.
func withInferenceNodeRelease(errorContext map[string]string, release string) map[string]string {
	if release == "" {
		return errorContext
	}
	if _, named := errorContext[InferenceNodeReleaseContextKey]; named {
		return errorContext
	}
	withRelease := make(map[string]string, len(errorContext)+1)
	for key, value := range errorContext {
		withRelease[key] = value
	}
	withRelease[InferenceNodeReleaseContextKey] = release
	return withRelease
}

// record is the synchronous front: everything the caller waits for, and
// everything that must happen before the error object is let go.
func (w *Writer) record(ctx context.Context, errorReportID string, request recordRequest) string {
	occurredAt := w.clock()
	request.Error.Context = withInferenceNodeRelease(request.Error.Context, w.inferenceNodeRelease)
	// A snapshot of the caller's mapping, so a caller that reuses or mutates
	// its map after this point cannot change a report already being built.
	objectIDs := make(map[string]string, len(request.InvolvedObjectIDs))
	for key, value := range request.InvolvedObjectIDs {
		objectIDs[key] = value
	}

	// The stack is captured and rendered here, in front of the caller
	// Bounded, in-memory work on the frames that exist
	// right now. Keeping the error object instead would pin it — and every
	// frame and value its traceback reaches — for as long
	// as the background work runs, which includes waiting for a collector
	// child. There is no stack to capture when no exception was raised, so
	// the location is empty and the file is present and empty.
	var stack []byte
	location := sourceLocation{}
	exceptionClassName := ""
	if request.Exception != nil {
		exceptionClassName = ExceptionClassName(request.Exception)
		stack = captureGoroutineStack()
		location = innermostOwnFrame(stack)
	}
	stackTrace, stackRendered := w.renderStackTrace(errorReportID, request.Exception, stack)

	key := CoalescingKey(
		request.Domain, request.Operation, request.Error.Code, exceptionClassName,
		location.SourceFile, location.SourceLine, objectIDs,
	)
	if request.StreakCoalescingKey != "" {
		key = request.StreakCoalescingKey
	}

	// The coalescing critical section: one mutex covers the in-flight map
	// check, the store read, and the map registration, so two failures of
	// one shape in one instant cannot both miss, and the caller still waits
	// only for this
	// decision.
	w.mu.Lock()
	if writing, ok := w.writingByCoalescingKey[key]; ok {
		w.mu.Unlock()
		id := writing.errorReportID
		w.runTask(newWriterTask(), fmt.Sprintf(
			"count and resend the repeat of error report %s, which this inference "+
				"node is still writing", id,
		), func(taskCtx context.Context) {
			w.coalesceOnceWritten(taskCtx, id, writing.done, occurredAt)
		})
		return id
	}
	var existing *LocalRecord
	var lookupErr error
	if request.StreakCoalescingKey == "" {
		existing, lookupErr = w.findCoalescable(ctx, key, occurredAt)
	}
	cancelled := lookupErr != nil && errors.Is(lookupErr, context.Canceled)
	var task *writerTask
	if existing == nil && !cancelled {
		// This call becomes the writer for the key: registered before the
		// lock opens, so a same-shape failure arriving in the next instant
		// finds it here rather than both writing one report each.
		task = &writerTask{done: make(chan struct{})}
		w.writingByCoalescingKey[key] = inFlightWriting{
			errorReportID: errorReportID,
			done:          task.done,
		}
	}
	w.mu.Unlock()
	if cancelled {
		// A cancelled context is shutdown, not failure: the id is returned
		// with no work, which is what the never-fail contract above
		// promises the caller.
		return errorReportID
	}
	if lookupErr != nil {
		// The guard's fallback is "no coalescable row", so the report is
		// still written: an operator sees the new failure rather than
		// nothing at all.
		logStepFailure(w.log, fmt.Sprintf(
			"look for an earlier error report to coalesce %s into", errorReportID,
		), lookupErr)
	}
	if existing != nil {
		id := existing.Report.ErrorReportID
		w.runTask(newWriterTask(), fmt.Sprintf(
			"count and resend the repeat of error report %s", id,
		), func(taskCtx context.Context) {
			w.coalesce(taskCtx, existing, occurredAt)
		})
		return id
	}
	seed := reportSeed{
		errorReportID:      errorReportID,
		occurredAt:         occurredAt,
		domain:             request.Domain,
		operation:          request.Operation,
		err:                request.Error,
		stackTrace:         stackTrace,
		stackRendered:      stackRendered,
		objectIDs:          objectIDs,
		location:           location,
		exceptionClassName: exceptionClassName,
		coalescingKey:      key,
		previousProcessLog: request.PreviousProcessLog,
	}
	w.runTask(task, fmt.Sprintf(
		"write the error report package and row for %s", errorReportID,
	), func(taskCtx context.Context) {
		// The in-flight entry is dropped when this task finishes, so the
		// next failure of the same shape goes back to the durable row
		// rather than to a task that has ended.
		defer w.forgetWriting(key, task)
		w.complete(taskCtx, seed)
	})
	return errorReportID
}

// reportSeed carries everything the background work needs. The exception
// itself is not in it: the stack was rendered to text in front of the
// caller, so the error object is released before the collector can run.
type reportSeed struct {
	errorReportID      string
	occurredAt         time.Time
	domain             string
	operation          string
	err                ErrorDetail
	stackTrace         string
	stackRendered      bool
	objectIDs          map[string]string
	location           sourceLocation
	exceptionClassName string
	coalescingKey      string
	previousProcessLog *previousProcessLog
}

// findCoalescable reads the durable row for the key, the one store read the
// caller waits for. The error is returned bare: the guard that logs it
// already carries the step's name, and wrapping it here would say the same
// thing twice in one line.
func (w *Writer) findCoalescable(ctx context.Context, key string, occurredAt time.Time) (*LocalRecord, error) {
	if w.store == nil {
		return nil, seamFailure("error report store")
	}
	return w.store.FindCoalescableErrorReport(
		ctx, key, occurredAt.Add(-coalescingWindowSeconds*time.Second),
	)
}

// complete is everything the caller does not wait for: the package, the
// row, the outbox event and the collector child, in this order, every step
// guarded on its own.
func (w *Writer) complete(ctx context.Context, seed reportSeed) {
	// a. resolve where the package goes.
	settings, cancelled := runStep(ctx, w.log, fmt.Sprintf(
		"resolve where the error report package for %s goes", seed.errorReportID,
	), func(ctx context.Context) (ResolvedSettings, error) {
		if w.settings == nil {
			return ResolvedSettings{}, seamFailure("error report settings source")
		}
		return w.settings(ctx)
	}, ResolvedSettings{})
	if cancelled != nil {
		return
	}
	// A resolved package directory is never empty, so an empty one means the
	// step failed and was logged: the row is written with no package path,
	// which is what makes it PARTIAL-by-inspection later.
	packageDirectory := ""
	if settings.PackageDirectory != "" {
		packageDirectory = filepath.Join(settings.PackageDirectory, seed.errorReportID)
	}
	// b. build the report.
	report := Report{
		ErrorReportID:      seed.errorReportID,
		OccurredAt:         seed.occurredAt,
		InferenceNodeID:    w.inferenceNodeID,
		Domain:             seed.domain,
		Operation:          seed.operation,
		Error:              seed.err,
		ExceptionClassName: seed.exceptionClassName,
		SourceFile:         seed.location.SourceFile,
		SourceFunction:     seed.location.SourceFunction,
		SourceLine:         seed.location.SourceLine,
		InvolvedObjectIDs:  seed.objectIDs,
		OccurrenceCount:    1,
		LastOccurredAt:     seed.occurredAt,
		PackageState:       PackageStatePending,
		PackageStateReason: "",
	}
	// c. the seed files and manifest.json.
	report, cancelled = w.writePackage(ctx, report, seed, packageDirectory)
	if cancelled != nil {
		return
	}
	// d. insert the row — an empty path when the settings step failed.
	if cancelled := runVoidStep(ctx, w.log, fmt.Sprintf(
		"insert the error report row for %s", seed.errorReportID,
	), func(ctx context.Context) error {
		if w.store == nil {
			return seamFailure("error report store")
		}
		return w.store.InsertErrorReport(ctx, report, seed.coalescingKey, packageDirectory)
	}); cancelled != nil {
		return
	}
	// e. append the outbox event — send 1 of up to 4: the seed exists, the
	// collector is about to run, and the control plane's row already carries
	// everything an operator needs to read the failure.
	if cancelled := w.appendReport(ctx, fmt.Sprintf(
		"append error report %s to this inference node's event outbox", seed.errorReportID,
	), report); cancelled != nil {
		return
	}
	// f. launch the collector.
	if cancelled := runVoidStep(ctx, w.log, fmt.Sprintf(
		"start the error report collector for %s", seed.errorReportID,
	), func(ctx context.Context) error {
		if w.collector == nil {
			// Visible interim state, not a silent gap: the collector port
			// binds its launcher through BuildErrorReportWriter, and until
			// it does, the package stays at its seed files with the reason
			// in the log and the row PENDING.
			return fmt.Errorf(
				"no collector launcher is bound to this error report writer; " +
					"BuildErrorReportWriter binds the collector port's launcher, and " +
					"until then the package stays at its seed files and the row stays PENDING",
			)
		}
		return w.collector(ctx, seed.errorReportID)
	}); cancelled != nil {
		return
	}
}

// writePackage writes the seed files and manifest.json, and returns the
// report naming what landed: package_files and package_size_bytes are the
// files that actually exist, so the manifest never advertises contents the
// package does not have. A settings step that failed means there is no
// package at all — no directory, no files, no manifest — and the row is
// inserted with an empty path. The returned error is non-nil only for a
// cancelled context.
func (w *Writer) writePackage(
	ctx context.Context, report Report, seed reportSeed, packageDirectory string,
) (Report, error) {
	if packageDirectory == "" {
		return report, nil
	}
	files := w.renderSeedFiles(report, seed)
	step := fmt.Sprintf(
		"write the error report package files for %s into %s",
		report.ErrorReportID, packageDirectory,
	)
	written, failures, err := writeSeedFiles(packageDirectory, files)
	if err != nil {
		// Only the directory creation failure costs all of the files, and
		// the guard logs it once here; the per-file failures below are the
		// ones the writes themselves reported.
		logStepFailure(w.log, step, err)
		written = nil
	}
	for _, failure := range failures {
		w.log.Error(fmt.Sprintf(
			"Error report stage 1 could not write %s for error report %s (%T): %v",
			failure.name, report.ErrorReportID, failure.err, failure.err,
		))
	}
	var sizeBytes int64
	for _, file := range written {
		sizeBytes += file.ByteSize
	}
	report.PackageFiles = written
	report.PackageSizeBytes = sizeBytes
	// manifest.json is written in the same guarded step as the conversion,
	// so a report that cannot be converted costs the manifest and nothing
	// else.
	if cancelled := runVoidStep(ctx, w.log, fmt.Sprintf(
		"write manifest.json for error report %s", report.ErrorReportID,
	), func(ctx context.Context) error {
		encoded, err := marshalManifestJSON(report)
		if err != nil {
			return err
		}
		if err := os.WriteFile( //nolint:gosec // 0644, the operator-readable package file mode
			filepath.Join(packageDirectory, manifestFileName), encoded, 0o644,
		); err != nil {
			return fmt.Errorf(
				"could not write manifest.json into %s: %w", packageDirectory, err,
			)
		}
		return nil
	}); cancelled != nil {
		return report, cancelled
	}
	return report, nil
}

// reportsAnEarlierProcesssDeath says whether a code reports the death of the
// inference node process before this one, found at this process's start.
func reportsAnEarlierProcesssDeath(code string) bool {
	return code == CodeUncleanShutdown || code == CodeInferenceNodeRestartedOutOfMemory
}

// renderSeedFiles renders the four seed files in memory — bounded work, no
// I/O. Each file is rendered on its own, so one that cannot be rendered
// costs exactly that file, which is then absent from the package and from
// manifest.json, never present and empty. In Go the renderers are pure
// functions over in-memory rings, so the failures that guard against are the
// unwired ones: a rings bundle that was never attached to this writer costs
// its three files with the reason logged, not the row.
//
// The report of an earlier process's death (an unclean shutdown, an
// out-of-memory restart) is the one exception to "four seed files": this
// process never ran alongside the one that died, so its log ring holds none
// of that process's lines. Writing an empty log_tail.txt here would read as
// "nothing was logged" instead of "the rings are gone". Its log_tail.txt is
// the dead process's own lines from the journal, when the start that reports
// it read them (the report's context says why when it did not); without them
// the file is absent.
func (w *Writer) renderSeedFiles(report Report, seed reportSeed) []seedFile {
	files := []seedFile{}
	if seed.stackRendered {
		files = append(files, seedFile{
			name:        "stack_trace.txt",
			content:     seed.stackTrace,
			description: seedFileDescriptions["stack_trace.txt"],
		})
	}
	if reportsAnEarlierProcesssDeath(report.Error.Code) && seed.previousProcessLog != nil {
		files = append(files, seedFile{
			name:        "log_tail.txt",
			content:     seed.previousProcessLog.text,
			description: seed.previousProcessLog.description,
		})
	}
	if !reportsAnEarlierProcesssDeath(report.Error.Code) {
		if w.rings == nil || w.rings.Log == nil {
			w.log.Error(fmt.Sprintf(
				"Error report stage 1 could not render log_tail.txt for error report "+
					"%s (the log ring is not wired to this writer): the file is absent "+
					"from the package and from manifest.json",
				report.ErrorReportID,
			))
		} else {
			files = append(files, seedFile{
				name:        "log_tail.txt",
				content:     strings.Join(w.rings.Log.Lines(CaptureWindowSeconds), "\n") + "\n",
				description: seedFileDescriptions["log_tail.txt"],
			})
		}
	}
	if w.rings == nil || w.rings.Telemetry == nil {
		w.log.Error(fmt.Sprintf(
			"Error report stage 1 could not render metrics_history.prom for error "+
				"report %s (the telemetry ring is not wired to this writer): the file "+
				"is absent from the package and from manifest.json",
			report.ErrorReportID,
		))
	} else {
		files = append(files, seedFile{
			name:        "metrics_history.prom",
			content:     renderMetricsHistory(w.rings.Telemetry.Samples(CaptureWindowSeconds)),
			description: seedFileDescriptions["metrics_history.prom"],
		})
	}
	if w.rings == nil || w.rings.Connection == nil {
		w.log.Error(fmt.Sprintf(
			"Error report stage 1 could not render timeline.json for error report "+
				"%s (the connection ring is not wired to this writer): the file is "+
				"absent from the package and from manifest.json",
			report.ErrorReportID,
		))
	} else {
		timeline, err := w.renderTimeline(report, w.rings.Connection.Entries(CaptureWindowSeconds))
		if err != nil {
			w.log.Error(fmt.Sprintf(
				"Error report stage 1 could not render timeline.json for error report "+
					"%s (%T): %v",
				report.ErrorReportID, err, err,
			))
		} else {
			files = append(files, seedFile{
				name:        "timeline.json",
				content:     timeline,
				description: seedFileDescriptions["timeline.json"],
			})
		}
	}
	return files
}

// timelineJSON is the shape of timeline.json the seed writes: the pinned
// keys in the pinned order and two-space indent. Complete is false here
// and stage 2 sets it to true once
// it has added the reconciliation events, the desired state revisions and
// the Docker daemon events, so a reader can tell a partial timeline from a
// whole one.
type timelineJSON struct {
	WindowSeconds int                 `json:"window_seconds"`
	OccurredAt    string              `json:"occurred_at"`
	Complete      bool                `json:"complete"`
	Entries       []timelineEntryJSON `json:"entries"`
}

// timelineEntryJSON is one entry of timeline.json: when, from where, and
// what happened, in one sentence.
type timelineEntryJSON struct {
	OccurredAt string `json:"occurred_at"`
	Source     string `json:"source"`
	Summary    string `json:"summary"`
}

func (w *Writer) renderTimeline(report Report, entries []TimelineEntry) (string, error) {
	renderedEntries := make([]timelineEntryJSON, 0, len(entries))
	for _, entry := range entries {
		renderedEntries = append(renderedEntries, timelineEntryJSON{
			OccurredAt: timestampISOFormat(entry.OccurredAt),
			Source:     entry.Source,
			Summary:    entry.Summary,
		})
	}
	encoded, err := json.MarshalIndent(timelineJSON{
		WindowSeconds: CaptureWindowSeconds,
		OccurredAt:    timestampISOFormat(report.OccurredAt),
		Complete:      false,
		Entries:       renderedEntries,
	}, "", "  ")
	if err != nil {
		return "", fmt.Errorf(
			"could not render the timeline of error report %s: %w",
			report.ErrorReportID, err,
		)
	}
	return string(encoded), nil
}

// seedFile is one file rendered in memory, with the description the manifest
// carries for it.
type seedFile struct {
	name        string
	content     string
	description string
}

// seedFileWriteFailure is one file whose write failed; the caller logs it in
// full, with the file and the error both named.
type seedFileWriteFailure struct {
	name string
	err  error
}

// writeSeedFiles creates the package directory and writes the files into it.
// Each file is written in its own guard and its failure is handed back
// rather than raised, so one unwritable file does not cost the ones after
// it; only a directory that cannot be created costs all of them, because
// with no directory there is nothing to write at all.
func writeSeedFiles(
	packageDirectory string, files []seedFile,
) ([]PackageFile, []seedFileWriteFailure, error) {
	if err := os.MkdirAll(packageDirectory, 0o755); err != nil { //nolint:gosec // 0755, the operator-readable package tree
		return nil, nil, fmt.Errorf(
			"could not create the error report package directory %s: %w",
			packageDirectory, err,
		)
	}
	written := []PackageFile{}
	failures := []seedFileWriteFailure{}
	for _, file := range files {
		path := filepath.Join(packageDirectory, file.name)
		if err := os.WriteFile(path, []byte(file.content), 0o644); err != nil { //nolint:gosec // 0644, the operator-readable package file mode
			failures = append(failures, seedFileWriteFailure{name: file.name, err: err})
			continue
		}
		// The size is read back off the disk with a stat of the file just
		// written, and a stat failure counts as that file's write failure:
		// the manifest must not carry a size nobody verified.
		information, err := os.Stat(path)
		if err != nil {
			failures = append(failures, seedFileWriteFailure{name: file.name, err: err})
			continue
		}
		written = append(written, PackageFile{
			Path:        file.name,
			ByteSize:    information.Size(),
			Description: file.description,
		})
	}
	return written, failures, nil
}

// coalesce counts a repeat of an existing error report and resends it (send
// 2 of up to 4): the same error report, an incremented occurrence_count and
// a moved last_occurred_at, under a new event_sequence, so the control
// plane's row follows this node's. No new package is written.
func (w *Writer) coalesce(ctx context.Context, existing *LocalRecord, occurredAt time.Time) {
	w.countRepeat(ctx, existing.Report.ErrorReportID, func(store errorReportStore) (*LocalRecord, error) {
		return store.RecordErrorReportOccurrence(ctx, existing.Report.ErrorReportID, occurredAt, nil)
	})
}

// coalesceWithDetail counts a repeat of an existing error report whose
// message and context describe every occurrence so far (a streak of machine
// restarts), replaces them with the given ones and resends the report, the
// way coalesce does. No new package is written.
func (w *Writer) coalesceWithDetail(
	ctx context.Context, errorReportID string, occurredAt time.Time,
	errorMessage string, errorContext map[string]string,
) {
	errorContext = withInferenceNodeRelease(errorContext, w.inferenceNodeRelease)
	w.countRepeat(ctx, errorReportID, func(store errorReportStore) (*LocalRecord, error) {
		return store.RecordErrorReportOccurrence(ctx, errorReportID, occurredAt, &OccurrenceDetail{
			Message: errorMessage, Context: errorContext,
		})
	})
}

// countRepeat runs one counting step on the store and resends the row it
// hands back.
func (w *Writer) countRepeat(
	ctx context.Context, errorReportID string,
	count func(store errorReportStore) (*LocalRecord, error),
) {
	// The step's failure and its zero answer are told apart: a step that
	// already logged its complete reason must not
	// also be reported as a vanished row — two error lines for one failure
	// send an operator looking for a second cause that is not there.
	updated, err := func() (*LocalRecord, error) {
		if w.store == nil {
			return nil, seamFailure("error report store")
		}
		return count(w.store)
	}()
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		logStepFailure(w.log, fmt.Sprintf(
			"count a repeat occurrence of error report %s", errorReportID,
		), err)
		return
	}
	if updated == nil {
		w.log.Error(fmt.Sprintf(
			"Error report %s occurred again but its row could not be updated on this "+
				"inference node, so the repeat was neither counted nor resent",
			errorReportID,
		))
		return
	}
	report := updated.Report
	report.InferenceNodeID = w.inferenceNodeID
	if cancelled := w.appendReport(ctx, fmt.Sprintf(
		"append the repeat of error report %s to this inference node's event outbox",
		errorReportID,
	), report); cancelled != nil {
		return
	}
	w.log.Info(fmt.Sprintf(
		"Error report %s occurred again (%d times); no new error report package was written",
		errorReportID, updated.Report.OccurrenceCount,
	))
}

// CountErrorReportOccurrence counts one more occurrence on the error report
// with this id and resends it, for a caller that already knows which report a
// repeat belongs to (a restart streak naming its cause's report) and so needs
// no coalescing key or window. It never fails the caller: the work runs as a
// writer task, and a step that fails is logged with its complete reason.
func (w *Writer) CountErrorReportOccurrence(errorReportID string) {
	occurredAt := w.clock()
	w.mu.Lock()
	var writingDone chan struct{}
	for _, writing := range w.writingByCoalescingKey {
		if writing.errorReportID == errorReportID {
			writingDone = writing.done
			break
		}
	}
	w.mu.Unlock()
	if writingDone != nil {
		w.runTask(newWriterTask(), fmt.Sprintf(
			"count and resend the repeat of error report %s, which this inference "+
				"node is still writing", errorReportID,
		), func(taskCtx context.Context) {
			w.coalesceOnceWritten(taskCtx, errorReportID, writingDone, occurredAt)
		})
		return
	}
	alreadyWritten := make(chan struct{})
	close(alreadyWritten)
	w.runTask(newWriterTask(), fmt.Sprintf(
		"count and resend a repeat of error report %s", errorReportID,
	), func(taskCtx context.Context) {
		w.coalesceOnceWritten(taskCtx, errorReportID, alreadyWritten, occurredAt)
	})
}

// coalesceOnceWritten counts a repeat of an error report whose row is still
// being written. The repeat is real and must be counted, but counting
// updates a row that does not exist yet, so this waits for the writer task
// first — only to know it is over; its failure is already logged in full by
// its own guard — and then reads the row back and counts it.
func (w *Writer) coalesceOnceWritten(
	ctx context.Context, errorReportID string, writingDone chan struct{}, occurredAt time.Time,
) {
	<-writingDone
	existing, err := func() (*LocalRecord, error) {
		if w.store == nil {
			return nil, seamFailure("error report store")
		}
		return w.store.GetErrorReport(ctx, errorReportID)
	}()
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		logStepFailure(w.log, fmt.Sprintf(
			"read the error report %s this inference node just wrote, to count a repeat of it",
			errorReportID,
		), err)
		return
	}
	if existing == nil {
		w.log.Error(fmt.Sprintf(
			"Error report %s occurred again while it was still being written, and its "+
				"row is not there afterwards, so the repeat was neither counted nor resent",
			errorReportID,
		))
		return
	}
	w.coalesce(ctx, existing, occurredAt)
}

// appendReport appends one send of the error report to the outbox, guarded.
// The returned error is non-nil only for a cancelled context.
func (w *Writer) appendReport(ctx context.Context, step string, report Report) error {
	return runVoidStep(ctx, w.log, step, func(ctx context.Context) error {
		if w.outbox == nil {
			return seamFailure("event outbox")
		}
		_, err := AppendErrorReportEvent(ctx, w.outbox, report, w.observedRevisionValue())
		return err
	})
}

// observedRevisionValue is the desired state revision the node is currently
// running, or 0 when it cannot be read. The source is injected and therefore
// outside this package's control, so it is guarded like every other step: an
// event stamped with revision 0 is worth far more than no event.
func (w *Writer) observedRevisionValue() (revision uint64) {
	if w.observedStateRevision == nil {
		w.log.Error(
			"Error report stage 1 could not read this inference node's observed desired " +
				"state revision (the source is not wired to this error report writer): " +
				"an event stamped with revision 0 is worth more than no event",
		)
		return 0
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			typeName, detail := panicReason(recovered)
			w.log.Error(fmt.Sprintf(
				"Error report stage 1 could not read this inference node's observed "+
					"desired state revision (%s): %s",
				typeName, detail,
			))
			revision = 0
		}
	}()
	return w.observedStateRevision()
}

// renderStackTrace renders stack_trace.txt as text, guarded on its own: a
// trace that cannot be rendered costs that one file, which is then absent
// from the package and from manifest.json, rather than present and empty.
// The exception class and its message lead the file —
// before the frames — so a trace the 1 MiB cap truncates still opens with
// the reason it was written. The whole trace is redacted once, here.
//
// There is no stack to render when no exception was raised: the file is
// present and empty, and the goroutine stack
// takes its place wherever a failure did exist — Go has no traceback
// objects, so the bytes were captured at record time instead. Stack locals
// do not exist in Go, so no per-local rendering has a counterpart.
func (w *Writer) renderStackTrace(
	errorReportID string, exception error, stack []byte,
) (rendered string, ok bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			typeName, detail := panicReason(recovered)
			w.log.Error(fmt.Sprintf(
				"Error report stage 1 could not render stack_trace.txt for error report "+
					"%s (%s): %s",
				errorReportID, typeName, detail,
			))
			rendered, ok = "", false
		}
	}()
	if exception == nil {
		return "", true
	}
	header := fmt.Sprintf("%s: %v\n\n", ExceptionClassName(exception), exception)
	trace := redaction.RedactSensitiveText(header+string(stack), stackTraceLimitBytes)
	if len(trace) <= stackTraceLimitBytes {
		return trace, true
	}
	// The cap cuts the tail, so the reason stays at the head; the cut backs
	// up to a rune boundary rather than leaving half a character behind,
	// which is what decoding with errors ignored achieves.
	cut := stackTraceLimitBytes - 64
	for cut > 0 && !utf8.RuneStart(trace[cut]) {
		cut--
	}
	return trace[:cut] + "\n... stack trace truncated at 1 MiB\n", true
}

// captureGoroutineStack captures the current goroutine's stack: the Go
// counterpart of an exception's traceback, taken at record time, in front of
// the caller. The buffer is bounded by the render cap — a stack deeper than
// the cap is cut at capture, exactly as the render would cut it.
func captureGoroutineStack() []byte {
	buffer := make([]byte, 4096)
	for {
		written := runtime.Stack(buffer, false)
		if written < len(buffer) {
			return buffer[:written]
		}
		if len(buffer) >= stackTraceLimitBytes {
			return buffer
		}
		buffer = make([]byte, 2*len(buffer))
	}
}

// Drain waits for the error reports still being written. Never fails.
//
// A timeout of zero or less waits for all of them, which is what a test
// wants before it asserts on files, rows and outbox events. A positive
// timeout — what node shutdown and the CLI pass, ShutdownDrainTimeout —
// cancels what is still running at the deadline and logs the count, because
// a collector child is its own process and finishes its package regardless;
// each package stays as far as it got. The context can cut the wait short
// the same way the deadline does, which is the Go spelling of "this wait may
// not run forever": whatever is still running is cancelled and named, never
// abandoned silently.
func (w *Writer) Drain(ctx context.Context, timeout time.Duration) {
	w.pendingMu.Lock()
	remaining := append([]*writerTask(nil), w.pending...)
	w.pendingMu.Unlock()
	if len(remaining) == 0 {
		return
	}
	// The wait's bound is one deadline context over the caller's: the
	// timeout, when positive, and the caller's own cancellation end the
	// same select, so the deadline is never copied into a timer channel.
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	started := time.Now()
waitLoop:
	for len(remaining) > 0 {
		select {
		case <-remaining[0].done:
			remaining = remaining[1:]
		case <-waitCtx.Done():
			break waitLoop
		}
	}
	if len(remaining) == 0 {
		return
	}
	for _, task := range remaining {
		task.cancel()
	}
	waited := timeout
	if waited <= 0 {
		// The context, not a deadline, cut the wait short; the message still
		// names how long this process actually waited.
		waited = time.Since(started)
	}
	w.log.Error(fmt.Sprintf(
		"%d error report(s) were still being written after %s seconds and were "+
			"cancelled so this process could stop; each package stays as far as it got",
		len(remaining), stableFloatString(waited.Seconds()),
	))
	for _, task := range remaining {
		<-task.done
	}
}

// runTask starts one background task of the seed and hands back its tracker.
// Every step inside work is guarded on its own; this outer guard exists for
// what is left — a panic anywhere in the chain is logged with its complete
// reason and never takes the inference node down with it. The task runs on
// its own context, not the record call's: the caller already has its id and
// has gone on failing at its own pace, and a caller context that dies right
// afterwards (a client disconnect) must not cost the report. Drain is what
// cancels a task.
func (w *Writer) runTask(task *writerTask, step string, work func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	task.cancel = cancel
	w.pendingMu.Lock()
	w.pending = append(w.pending, task)
	w.pendingMu.Unlock()
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				logPanicStepFailure(w.log, step, recovered)
			}
			cancel()
			w.untrackTask(task)
			close(task.done)
		}()
		work(ctx)
	}()
}

func newWriterTask() *writerTask {
	return &writerTask{done: make(chan struct{})}
}

func (w *Writer) untrackTask(task *writerTask) {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()
	for index, candidate := range w.pending {
		if candidate == task {
			w.pending = append(w.pending[:index], w.pending[index+1:]...)
			return
		}
	}
}

// forgetWriting drops the in-flight entry once its writer task is done, so
// the next failure of the same shape goes back to the durable row rather
// than to a task that has ended. Only its own entry is dropped: a newer
// report for the same key may already have registered.
func (w *Writer) forgetWriting(key string, task *writerTask) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if writing, ok := w.writingByCoalescingKey[key]; ok && writing.done == task.done {
		delete(w.writingByCoalescingKey, key)
	}
}

// interruptedSweepStore is the store seam the interrupted-report sweep
// needs: the rows a stopped node left PENDING, the package-state update that
// closes them out, and the identity read that stamps this node's id onto
// each resend — the same stand-in for a constructor-bound
// outbox id as evictionStore documents. Satisfied by *state.errorReportStore unchanged.
type interruptedSweepStore interface {
	ListErrorReportsAwaitingCollection(ctx context.Context) ([]LocalRecord, error)
	UpdateErrorReportPackage(
		ctx context.Context,
		errorReportID string,
		packageState PackageState,
		packageStateReason string,
		packageSizeBytes int64,
		packageFiles []PackageFile,
	) (*LocalRecord, error)
	LoadInferenceNodeID(ctx context.Context) (string, error)
}

// MarkInterruptedErrorReportsPartial closes out the error reports a stopped
// node left PENDING, and returns their ids. A complete
// task cancelled by Drain's deadline while it waited on the collector, or a
// collector child that died with the node, leaves a row PENDING forever —
// the process that would have moved it is the one that did not finish, and
// the control plane's row says a package is on its way that never arrives.
// This runs at node start, before any new report is written, so only the
// previous run's rows are swept; each one is resent with its new state,
// exactly as every other package state change is.
//
// A collector child that outlived its parent and is still running writes
// AVAILABLE over this when it finishes, which is the right answer either
// way: the row ends up saying what the package actually is.
//
// A store or resend failure is returned to the caller: the node's start
// block wraps this whole step in its own guard, because capture bookkeeping
// never stops the node.
// The ids swept before the failure are handed back with the error, since
// each of those rows is already PARTIAL.
func MarkInterruptedErrorReportsPartial(
	ctx context.Context,
	store interruptedSweepStore,
	outbox Outbox,
	observedRevision uint64,
) ([]string, error) {
	if store == nil {
		return nil, fmt.Errorf(
			"the interrupted error report sweep was given no store, so it cannot list " +
				"the error reports a stopped inference node left PENDING",
		)
	}
	interrupted, err := store.ListErrorReportsAwaitingCollection(ctx)
	if err != nil {
		return nil, fmt.Errorf(
			"could not list the error reports a stopped inference node left PENDING: %w", err,
		)
	}
	var inferenceNodeID string
	if outbox != nil {
		inferenceNodeID, err = store.LoadInferenceNodeID(ctx)
		if err != nil {
			return nil, fmt.Errorf(
				"could not read this inference node's identity to stamp the resend of an "+
					"interrupted error report: %w", err,
			)
		}
	}
	swept := []string{}
	for _, row := range interrupted {
		errorReportID := row.Report.ErrorReportID
		updated, err := store.UpdateErrorReportPackage(
			ctx, errorReportID, PackageStatePartial, InterruptedCollectionReason,
			row.Report.PackageSizeBytes, row.Report.PackageFiles,
		)
		if err != nil {
			return swept, fmt.Errorf(
				"could not mark the interrupted error report %s PARTIAL on this "+
					"inference node: %w",
				errorReportID, err,
			)
		}
		swept = append(swept, errorReportID)
		if outbox != nil && updated != nil {
			report := updated.Report
			report.InferenceNodeID = inferenceNodeID
			if _, err := AppendErrorReportEvent(ctx, outbox, report, observedRevision); err != nil {
				return swept, fmt.Errorf(
					"could not resend the interrupted error report %s on this inference "+
						"node's event outbox: %w",
					errorReportID, err,
				)
			}
		}
	}
	if len(swept) > 0 {
		slog.Default().Warn(fmt.Sprintf(
			"%d error report package(s) on this inference node were left incomplete when "+
				"it stopped and are now marked PARTIAL: %s",
			len(swept), strings.Join(swept, ", "),
		))
	}
	return swept, nil
}

// runStep runs one step of the seed inside the guard: a step error is logged
// with its complete reason — redacted once, here, so a traceback cannot
// carry the unredacted message back into the log — and the fallback is
// returned; a cancelled context is shutdown, not failure, and is handed back
// so the caller stops the chain.
func runStep[T any](
	ctx context.Context,
	log *slog.Logger,
	step string,
	work func(context.Context) (T, error),
	fallback T,
) (T, error) {
	result, err := work(ctx)
	if err == nil {
		return result, nil
	}
	if errors.Is(err, context.Canceled) {
		return fallback, err
	}
	logStepFailure(log, step, err)
	return fallback, nil
}

// runVoidStep is runStep for a step with no result.
func runVoidStep(
	ctx context.Context, log *slog.Logger, step string, work func(context.Context) error,
) error {
	_, err := runStep(ctx, log, step, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, work(ctx)
	}, struct{}{})
	return err
}

// logStepFailure logs one step failure: the complete reason, the error's own
// words and its type, redacted. The reason is built exactly as the step
// guard builds it.
func logStepFailure(log *slog.Logger, step string, err error) {
	reason := redaction.RedactSensitiveText(
		fmt.Sprintf("Error report stage 1 could not %s (%T): %v", step, err, err),
		redaction.DefaultTextLimit,
	)
	log.Error("Error report stage 1 failed a step: " + reason)
}

// logPanicStepFailure is logStepFailure for a step that panicked: the panic
// value is named with its type and its message, never reduced to a class
// name, and the reason is redacted like every other.
func logPanicStepFailure(log *slog.Logger, step string, recovered any) {
	typeName, detail := panicReason(recovered)
	reason := redaction.RedactSensitiveText(
		fmt.Sprintf("Error report stage 1 could not %s (%s): %s", step, typeName, detail),
		redaction.DefaultTextLimit,
	)
	log.Error("Error report stage 1 failed a step: " + reason)
}

// panicReason names a recovered panic value the way a caught exception is
// named: the type and the message together, so the reason an
// operator reads is actionable rather than a class name alone.
func panicReason(recovered any) (typeName, detail string) {
	if err, ok := recovered.(error); ok {
		return ExceptionClassName(err), err.Error()
	}
	return fmt.Sprintf("%T", recovered), fmt.Sprintf("%v", recovered)
}

// seamFailure is the error a step reports when its collaborator was never
// wired into the writer. A missing collaborator would be refused before
// the writer existed; a Go struct can hold a nil, and an
// unwired seam must cost exactly its own step — never a panic into code that
// is already handling a failure.
func seamFailure(what string) error {
	return fmt.Errorf(
		"the %s is not wired to this error report writer, so this step cannot run", what,
	)
}
