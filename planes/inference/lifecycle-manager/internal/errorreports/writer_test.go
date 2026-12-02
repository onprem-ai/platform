// Stage 1, the seed's tests: bounded, guarded, and never a second
// failure. Everything here runs inside the lifecycle manager process, so
// every step is wrapped: a seed failure is logged with its complete reason
// and the caller continues with its original error untouched.
//
// The store and outbox are fakes in this file — the row operations and the
// durable append are state's and nodeevents' own tested behavior; what these
// tests pin is the seed's behavior over them, including every seam failing
// one at a time, through the seams' own failure knobs.
package errorreports

import (
	"cmp"
	"context"
	"errors"
	"github.com/google/uuid"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// fakeSeedStore is the store seam over maps: every method can be made to
// fail or vanish its answer, one store method at a time.
type fakeSeedStore struct {
	mu   sync.Mutex
	rows map[string]LocalRecord

	insertError      error
	occurrenceError  error
	occurrenceNil    bool
	awaitingOverride []LocalRecord
}

func newFakeSeedStore() *fakeSeedStore {
	return &fakeSeedStore{rows: map[string]LocalRecord{}}
}

func (s *fakeSeedStore) InsertErrorReport(
	_ context.Context, report Report, coalescingKey, packagePath string,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.insertError != nil {
		return s.insertError
	}
	stored := report
	stored.PackageFiles = append([]PackageFile(nil), report.PackageFiles...)
	s.rows[report.ErrorReportID] = LocalRecord{
		Report:        stored,
		CoalescingKey: coalescingKey,
		PackagePath:   packagePath,
	}
	return nil
}

func (s *fakeSeedStore) UpdateErrorReportPackage(
	_ context.Context, errorReportID string,
	packageState PackageState, packageStateReason string,
	packageSizeBytes int64, packageFiles []PackageFile,
) (*LocalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[errorReportID]
	if !ok {
		return nil, nil
	}
	row.Report.PackageState = packageState
	row.Report.PackageStateReason = packageStateReason
	row.Report.PackageSizeBytes = packageSizeBytes
	row.Report.PackageFiles = append([]PackageFile(nil), packageFiles...)
	s.rows[errorReportID] = row
	copyRow := row
	return &copyRow, nil
}

func (s *fakeSeedStore) FindCoalescableErrorReport(
	_ context.Context, coalescingKey string, notOlderThan time.Time,
) (*LocalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var newest *LocalRecord
	for _, row := range s.rows {
		if row.CoalescingKey != coalescingKey {
			continue
		}
		if row.LastOccurredAt().Before(notOlderThan) {
			continue
		}
		if newest == nil || row.LastOccurredAt().After(newest.LastOccurredAt()) {
			copyRow := row
			newest = &copyRow
		}
	}
	return newest, nil
}

func (s *fakeSeedStore) RecordErrorReportOccurrence(
	_ context.Context, errorReportID string, occurredAt time.Time, detail *OccurrenceDetail,
) (*LocalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.occurrenceError != nil {
		return nil, s.occurrenceError
	}
	if s.occurrenceNil {
		return nil, nil
	}
	row, ok := s.rows[errorReportID]
	if !ok {
		return nil, nil
	}
	row.Report.OccurrenceCount++
	if occurredAt.After(row.Report.LastOccurredAt) {
		row.Report.LastOccurredAt = occurredAt
	}
	if detail != nil {
		row.Report.Error.Message = detail.Message
		row.Report.Error.Context = detail.Context
	}
	s.rows[errorReportID] = row
	copyRow := row
	return &copyRow, nil
}

func (s *fakeSeedStore) GetErrorReport(
	_ context.Context, errorReportID string,
) (*LocalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[errorReportID]
	if !ok {
		return nil, nil
	}
	copyRow := row
	return &copyRow, nil
}

func (s *fakeSeedStore) ListErrorReports(
	_ context.Context, limit int,
) ([]LocalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.rows))
	for id := range s.rows {
		ids = append(ids, id)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	records := make([]LocalRecord, 0, len(ids))
	for _, id := range ids {
		records = append(records, s.rows[id])
	}
	return records, nil
}

func (s *fakeSeedStore) ListErrorReportsAwaitingCollection(
	_ context.Context,
) ([]LocalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.awaitingOverride != nil {
		return s.awaitingOverride, nil
	}
	records := []LocalRecord{}
	for _, row := range s.rows {
		if row.PackageState() == PackageStatePending {
			records = append(records, row)
		}
	}
	slices.SortFunc(records, func(left, right LocalRecord) int {
		return cmp.Compare(left.Report.ErrorReportID, right.Report.ErrorReportID)
	})
	return records, nil
}

func (s *fakeSeedStore) ListErrorReportsForEviction(
	_ context.Context,
) ([]LocalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	records := []LocalRecord{}
	for _, row := range s.rows {
		if (row.PackageState() == PackageStateAvailable || row.PackageState() == PackageStatePartial) &&
			row.PackagePath != "" {
			records = append(records, row)
		}
	}
	slices.SortFunc(records, func(left, right LocalRecord) int {
		return cmp.Compare(left.Report.ErrorReportID, right.Report.ErrorReportID)
	})
	return records, nil
}

func (s *fakeSeedStore) MarkErrorReportEvicted(
	_ context.Context, errorReportID string, reason string,
) (*LocalRecord, error) {
	return s.UpdateErrorReportPackage(
		context.Background(), errorReportID, PackageStateEvicted, reason, 0, nil,
	)
}

func (s *fakeSeedStore) LoadInferenceNodeID(_ context.Context) (string, error) {
	return inferenceNodeID, nil
}

func (s *fakeSeedStore) row(id string) LocalRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[id]
}

func (s *fakeSeedStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows)
}

// recordingEventOutbox records every appended node event, with the sequence
// the real outbox would hand back.
type recordingEventOutbox struct {
	mu       sync.Mutex
	events   []*platformv1.NodeEvent
	kinds    []string
	sequence int64
	err      error
}

func (o *recordingEventOutbox) Append(
	_ context.Context, nodeEvent *platformv1.NodeEvent, payloadKind string, _ time.Time,
) (int64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return 0, o.err
	}
	o.sequence++
	o.events = append(o.events, nodeEvent)
	o.kinds = append(o.kinds, payloadKind)
	return o.sequence, nil
}

func (o *recordingEventOutbox) errorReports() []*platformv1.ErrorReport {
	o.mu.Lock()
	defer o.mu.Unlock()
	reports := make([]*platformv1.ErrorReport, 0, len(o.events))
	for _, event := range o.events {
		reports = append(reports, event.GetErrorReport())
	}
	return reports
}

// recordingCollectorLauncher stands in for stage 2: it can fail, and it can
// block until released.
type recordingCollectorLauncher struct {
	mu          sync.Mutex
	launched    []string
	err         error
	block       chan struct{}
	unblockOnce sync.Once
}

// unblock releases a held launch; a launcher that never blocked is unchanged.
func (l *recordingCollectorLauncher) unblock() {
	l.mu.Lock()
	block := l.block
	l.mu.Unlock()
	if block != nil {
		l.unblockOnce.Do(func() { close(block) })
	}
}

func (l *recordingCollectorLauncher) Launch(ctx context.Context, errorReportID string) error {
	l.mu.Lock()
	l.launched = append(l.launched, errorReportID)
	err, block := l.err, l.block
	l.mu.Unlock()
	if block != nil {
		// The real launcher awaits its child on the context; a blocked test
		// launcher must let go the same way, or a Drain deadline could never
		// cancel it.
		select {
		case <-block:
		case <-ctx.Done():
		}
	}
	return err
}

func (l *recordingCollectorLauncher) launches() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.launched...)
}

// recordingLog captures everything a writer logs, so the guard's reasons can
// be asserted in full.
type recordingLog struct {
	mu       sync.Mutex
	messages []string
}

func (l *recordingLog) Enabled(context.Context, slog.Level) bool { return true }

func (l *recordingLog) Handle(_ context.Context, record slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.messages = append(l.messages, record.Message)
	return nil
}

func (l *recordingLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *recordingLog) WithGroup(string) slog.Handler      { return l }

func (l *recordingLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.messages, "\n")
}

// seedTestWriter is the writer fixture: every knob a test might move, with
// a working default, so a test names only what it is about.
type seedTestWriter struct {
	writer   *Writer
	store    *fakeSeedStore
	outbox   *recordingEventOutbox
	launcher *recordingCollectorLauncher
	log      *recordingLog
	// dataDirectory is where the resolved settings point the packages.
	dataDirectory string
}

type seedWriterOptions struct {
	// packageDirectory overrides where packages go; a path that is a file
	// blocks the package writes.
	packageDirectory string
	// settingsError makes the settings source fail.
	settingsError error
	// collectorError makes the launcher fail.
	collectorError error
	// collectorBlock holds every collector launch until closed.
	collectorBlock chan struct{}
	// clock moves time; the default is a fixed instant.
	clock func() time.Time
	// rings replaces the bundle.
	rings *Rings
	// store replaces the store, so two writers can share one.
	store errorReportStore
	// outbox replaces the outbox, so two writers can share one.
	outbox Outbox
	// settings replaces the settings source entirely.
	settings settingsSource
	// unwireOutbox leaves the outbox seam unset.
	unwireOutbox bool
	// unwireCollector leaves the collector seam unset.
	unwireCollector bool
}

func newSeedTestWriter(t *testing.T, options seedWriterOptions) *seedTestWriter {
	t.Helper()
	dataDirectory := t.TempDir()
	fixture := &seedTestWriter{
		store:         newFakeSeedStore(),
		outbox:        &recordingEventOutbox{},
		launcher:      &recordingCollectorLauncher{err: options.collectorError, block: options.collectorBlock},
		log:           &recordingLog{},
		dataDirectory: dataDirectory,
	}
	packageDirectory := options.packageDirectory
	if packageDirectory == "" {
		packageDirectory = filepath.Join(dataDirectory, "error-reports")
	}
	// Whatever the test asserts, its background tasks are cancelled and
	// joined before the temporary directory goes away; a held collector is
	// released so the join cannot wait on it.
	t.Cleanup(func() {
		fixture.launcher.unblock()
		fixture.writer.Drain(context.Background(), 0)
	})
	settings := options.settings
	if settings == nil {
		resolved := ResolvedSettings{
			PackageDirectory: packageDirectory,
			PackageCapBytes:  DefaultPackageCapBytes,
		}
		settingsError := options.settingsError
		settings = func(context.Context) (ResolvedSettings, error) {
			if settingsError != nil {
				return ResolvedSettings{}, settingsError
			}
			return resolved, nil
		}
	}
	clock := options.clock
	if clock == nil {
		now := time.Now().UTC()
		clock = func() time.Time { return now }
	}
	rings := options.rings
	if rings == nil {
		rings = NewRings()
	}
	store := options.store
	if store == nil {
		store = fixture.store
	}
	outbox := options.outbox
	if outbox == nil && !options.unwireOutbox {
		outbox = fixture.outbox
	}
	var collector collectorLauncher
	if !options.unwireCollector {
		collector = fixture.launcher.Launch
	}
	fixture.writer = newWriter(WriterDependencies{
		Store:                 store,
		Settings:              settings,
		Outbox:                outbox,
		Rings:                 rings,
		InferenceNodeID:       inferenceNodeID,
		Collector:             collector,
		ObservedStateRevision: func() uint64 { return 7 },
		Clock:                 clock,
		Log:                   slog.New(fixture.log),
	})
	return fixture
}

func seedErrorDetail() ErrorDetail {
	return ErrorDetail{
		Code: "container-exited", Message: "Docker refused the call", Retryable: true,
		Context: map[string]string{},
	}
}

func recordSeed(t *testing.T, writer *Writer) string {
	t.Helper()
	return writer.RecordErrorReport(context.Background(), recordRequest{
		Domain:            DomainInferenceServices,
		Operation:         "reconcile inference service replica",
		Error:             seedErrorDetail(),
		InvolvedObjectIDs: map[string]string{"inference_service_replica_id": "r-1"},
	})
}

// testFailureError is an error type a weak reference could watch: the
// test proves the seed does not pin the caller's exception while
// the collector runs, and the proof is that the stack was
// rendered to text before the launch, which is what the package file holds.
type testFailureError struct{ message string }

func (e *testFailureError) Error() string { return e.message }

func TestItWritesTheSeedFilesAndThePendingRow(t *testing.T) {
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	errorReportID := fixture.writer.RecordErrorReport(context.Background(), recordRequest{
		Domain:            DomainInferenceServices,
		Operation:         "reconcile inference service replica",
		Error:             seedErrorDetail(),
		Exception:         errors.New("boom"),
		InvolvedObjectIDs: map[string]string{"inference_service_replica_id": "r-1"},
	})
	fixture.writer.Drain(context.Background(), 0)

	packagePath := filepath.Join(fixture.dataDirectory, "error-reports", errorReportID)
	entries, err := os.ReadDir(packagePath)
	if err != nil {
		t.Fatalf("reading the package: %v", err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "log_tail.txt,manifest.json,metrics_history.prom,stack_trace.txt,timeline.json" {
		t.Fatalf("the package holds %v", names)
	}
	row := fixture.store.row(errorReportID)
	if row.PackageState() != PackageStatePending {
		t.Fatalf("the row's package state = %q, want PENDING", row.PackageState())
	}
	if row.Report.Domain != DomainInferenceServices {
		t.Fatalf("the row's domain = %q", row.Report.Domain)
	}
	if row.Report.ExceptionClassName != "errors.errorString" {
		t.Fatalf("the row's exception class = %q, want the error's own type", row.Report.ExceptionClassName)
	}
	if row.Report.InvolvedObjectIDs["inference_service_replica_id"] != "r-1" {
		t.Fatalf("the row's involved ids = %v", row.Report.InvolvedObjectIDs)
	}
	if row.PackagePath != packagePath {
		t.Fatalf("the row's package path = %q, want %q", row.PackagePath, packagePath)
	}
	if launches := fixture.launcher.launches(); len(launches) != 1 || launches[0] != errorReportID {
		t.Fatalf("the collector launches = %v", launches)
	}
}

func TestTheManifestIsTheErrorReportAsProtobufJSON(t *testing.T) {
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	errorReportID := fixture.writer.RecordErrorReport(context.Background(), recordRequest{
		Domain:    DomainModelWeights,
		Operation: "reconcile model weight download",
		Error: ErrorDetail{
			Code: "model-weight-download-failed", Message: "Docker refused the call",
			Retryable: true, Context: map[string]string{},
		},
		InvolvedObjectIDs: map[string]string{"model_weight_directory": "Qwen3-8B"},
	})
	fixture.writer.Drain(context.Background(), 0)

	manifestText, err := os.ReadFile(filepath.Join(
		fixture.dataDirectory, "error-reports", errorReportID, "manifest.json",
	))
	if err != nil {
		t.Fatalf("reading the manifest: %v", err)
	}
	if !strings.Contains(string(manifestText), `"errorReportId": "`+errorReportID+`"`) &&
		!strings.Contains(string(manifestText), `"errorReportId":  "`+errorReportID+`"`) {
		t.Fatalf("the manifest does not name the error report:\n%s", manifestText)
	}
	if !strings.Contains(string(manifestText), "ERROR_REPORT_PLANE_INFERENCE_NODE") {
		t.Fatalf("the manifest's plane is wrong:\n%s", manifestText)
	}
	if !strings.Contains(string(manifestText), inferenceNodeID) {
		t.Fatalf("the manifest does not name this inference node:\n%s", manifestText)
	}
	// The package files are listed in the order they were written, each with
	// the description the control plane's detail page shows.
	for _, name := range []string{"stack_trace.txt", "log_tail.txt", "metrics_history.prom", "timeline.json"} {
		if !strings.Contains(string(manifestText), `"path": "`+name+`"`) &&
			!strings.Contains(string(manifestText), `"path":  "`+name+`"`) {
			t.Fatalf("the manifest does not list %s:\n%s", name, manifestText)
		}
	}
	manifest := fixture.store.row(errorReportID).Report
	if len(manifest.PackageFiles) != 4 {
		t.Fatalf("the manifest lists %d files, want 4", len(manifest.PackageFiles))
	}
	for _, file := range manifest.PackageFiles {
		if file.Description == "" {
			t.Fatalf("the manifest lists %s with no description", file.Path)
		}
		if file.Path == "stack_trace.txt" {
			// No exception was raised, so the stack
			// file is present and empty: byte size zero is its honest size.
			continue
		}
		if file.ByteSize == 0 {
			t.Fatalf("the manifest lists %s with no size", file.Path)
		}
	}
}

func TestTheReportIsAppendedToTheOutboxWithASequence(t *testing.T) {
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	errorReportID := recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	reports := fixture.outbox.errorReports()
	if len(reports) != 1 {
		t.Fatalf("appended error reports = %d, want 1", len(reports))
	}
	message := reports[0]
	if message.GetErrorReportId() != errorReportID {
		t.Fatalf("the appended report = %q, want %q", message.GetErrorReportId(), errorReportID)
	}
	// Send 1 of up to 4: the seed is written, the collector has not finished.
	if message.GetPackageState() != platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_PENDING {
		t.Fatalf("the appended package state = %v, want PENDING", message.GetPackageState())
	}
	if message.GetPackageStateReason() != "" {
		t.Fatalf("the appended package state reason = %q, want empty", message.GetPackageStateReason())
	}
	if message.GetOccurrenceCount() != 1 {
		t.Fatalf("the appended occurrence count = %d, want 1", message.GetOccurrenceCount())
	}
	if message.GetLastOccurredAt() == nil {
		t.Fatal("the appended report carries no last_occurred_at")
	}
	if message.GetInferenceNodeId() != inferenceNodeID {
		t.Fatalf("the appended report's node id = %q, want %q (the writer stamps it)",
			message.GetInferenceNodeId(), inferenceNodeID)
	}
	if fixture.outbox.kinds[0] != PayloadKindErrorReport {
		t.Fatalf("the append's payload kind = %q", fixture.outbox.kinds[0])
	}
}

func TestABlockedPackageDirectoryStillReturnsAnId(t *testing.T) {
	// Only the package directory is blocked: a file where the error report
	// packages should go. The row, the event and the collector do not depend
	// on the files.
	dataDirectory := t.TempDir()
	blocked := filepath.Join(dataDirectory, "error-reports")
	if err := os.WriteFile(blocked, []byte("a file where the packages should go"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture := newSeedTestWriter(t, seedWriterOptions{packageDirectory: blocked})

	errorReportID := recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	if parsed, err := uuid.Parse(errorReportID); err != nil || parsed.Version() != 7 {
		t.Fatalf("the id %s is not a UUIDv7: %v", errorReportID, err)
	}
	logged := fixture.log.text()
	if !strings.Contains(logged, "Error report stage 1 failed a step") {
		t.Fatalf("the blocked directory was not logged:\n%s", logged)
	}
	if !strings.Contains(logged, "could not write the error report package files") {
		t.Fatalf("the step's own name is missing from the reason:\n%s", logged)
	}
	row := fixture.store.row(errorReportID)
	if row.Report.ErrorReportID == "" {
		t.Fatal("the row was not written")
	}
	if len(row.Report.PackageFiles) != 0 || row.Report.PackageSizeBytes != 0 {
		t.Fatalf("the row names files that never landed: %v", row.Report.PackageFiles)
	}
	if len(fixture.outbox.errorReports()) != 1 {
		t.Fatalf("appended reports = %d, want 1 (the event does not need the files)",
			len(fixture.outbox.errorReports()))
	}
	if launches := fixture.launcher.launches(); len(launches) != 1 {
		t.Fatalf("the collector launches = %v, want the one report", launches)
	}
}

func TestAFailingRowInsertIsLoggedInFullAndSwallowed(t *testing.T) {
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	fixture.store.insertError = errors.New("the local database is locked")

	errorReportID := recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	if errorReportID == "" {
		t.Fatal("the caller got no id")
	}
	if !strings.Contains(fixture.log.text(), "the local database is locked") {
		t.Fatalf("the insert failure was not logged in full:\n%s", fixture.log.text())
	}
	if !strings.Contains(fixture.log.text(), "could not insert the error report row") {
		t.Fatalf("the step's own name is missing:\n%s", fixture.log.text())
	}
	if len(fixture.outbox.errorReports()) != 1 {
		t.Fatalf("appended reports = %d, want 1 (the event does not need the row)",
			len(fixture.outbox.errorReports()))
	}
}

func TestACollectorThatCannotStartLeavesTheRowPending(t *testing.T) {
	fixture := newSeedTestWriter(t, seedWriterOptions{
		collectorError: os.ErrClosed, // "file already closed": the launcher's own words
	})

	errorReportID := recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	row := fixture.store.row(errorReportID)
	if row.PackageState() != PackageStatePending {
		t.Fatalf("the row's state = %q, want PENDING (the collector failed, not the seed)",
			row.PackageState())
	}
	if !strings.Contains(fixture.log.text(), "file already closed") {
		t.Fatalf("the launcher failure was not logged in full:\n%s", fixture.log.text())
	}
}

func TestAPanickingClockStillReturnsAnId(t *testing.T) {
	// The outermost guard: something the writer cannot even read the clock
	// through. The minted id still comes back — a capture is never a second
	// failure — and the panic's complete reason is in the log.
	fixture := newSeedTestWriter(t, seedWriterOptions{
		clock: func() time.Time { panic("the clock refused to be read") },
	})

	errorReportID := recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	if parsed, err := uuid.Parse(errorReportID); err != nil || parsed.Version() != 7 {
		t.Fatalf("the id %s is not a UUIDv7: %v", errorReportID, err)
	}
	if !strings.Contains(fixture.log.text(), "the clock refused to be read") {
		t.Fatalf("the panic's reason was not logged:\n%s", fixture.log.text())
	}
	if !strings.Contains(fixture.log.text(), "record error report") {
		t.Fatalf("the outermost guard's step name is missing:\n%s", fixture.log.text())
	}
}

func TestTheExceptionIsReleasedBeforeTheCollectorFinishes(t *testing.T) {
	// The stack must be captured and rendered to text in front of the
	// caller, before any background work: the error object — and everything
	// its traceback reaches — would otherwise be pinned for
	// as long as a collector child runs. The proof is the package
	// file: it holds the caller's own frames, not the background task's.
	release := make(chan struct{})
	fixture := newSeedTestWriter(t, seedWriterOptions{collectorBlock: release})
	raised := &testFailureError{message: "the replica died"}
	errorReportID := fixture.writer.RecordErrorReport(context.Background(), recordRequest{
		Domain:            DomainInferenceServices,
		Operation:         "reconcile inference service replica",
		Error:             seedErrorDetail(),
		Exception:         raised,
		InvolvedObjectIDs: map[string]string{"inference_service_replica_id": "r-1"},
	})
	// The collector launch blocks the background task, so everything before
	// it — the stack render included — has finished by the time it starts.
	deadline := time.After(10 * time.Second)
	for len(fixture.launcher.launches()) == 0 {
		select {
		case <-deadline:
			t.Fatal("the collector was never launched")
		case <-time.After(time.Millisecond):
		}
	}
	trace, err := os.ReadFile(filepath.Join(
		fixture.dataDirectory, "error-reports", errorReportID, "stack_trace.txt",
	))
	if err != nil {
		t.Fatalf("reading the stack trace: %v", err)
	}
	text := string(trace)
	if !strings.HasPrefix(text, "errorreports.testFailureError: the replica died") {
		t.Fatalf("the trace does not open with the exception class and message:\n%s", text[:200])
	}
	if !strings.Contains(text, "TestTheExceptionIsReleasedBeforeTheCollectorFinishes") {
		t.Fatalf("the trace was not captured in front of the caller (the caller's frame is missing):\n%s", text[:400])
	}
	fixture.launcher.unblock()
	fixture.writer.Drain(context.Background(), 0)
}

func TestASettingsSourceThatFailsIsCaughtAndCostsOnlyTheFiles(t *testing.T) {
	// The settings step's failure costs the package files and nothing else:
	// the row is written with an empty path, the outbox event is appended,
	// and the collector is launched.
	fixture := newSeedTestWriter(t, seedWriterOptions{
		settingsError: errors.New("this inference node has no desired state yet"),
	})

	errorReportID := recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	if !strings.Contains(fixture.log.text(), "this inference node has no desired state yet") {
		t.Fatalf("the settings failure was not logged in full:\n%s", fixture.log.text())
	}
	if !strings.Contains(fixture.log.text(), "could not resolve where the error report package") {
		t.Fatalf("the settings step's name is missing:\n%s", fixture.log.text())
	}
	row := fixture.store.row(errorReportID)
	if row.PackagePath != "" {
		t.Fatalf("the row's package path = %q, want empty (no directory was resolved)", row.PackagePath)
	}
	if _, err := os.Stat(filepath.Join(fixture.dataDirectory, "error-reports")); !os.IsNotExist(err) {
		t.Fatalf("a package directory appeared anyway: %v", err)
	}
	if len(fixture.outbox.errorReports()) != 1 {
		t.Fatalf("appended reports = %d, want 1", len(fixture.outbox.errorReports()))
	}
	if launches := fixture.launcher.launches(); len(launches) != 1 {
		t.Fatalf("the collector launches = %v, want the one report", launches)
	}
}

func TestASecretInAStepFailureNeverReachesTheLog(t *testing.T) {
	// The guard redacts a step's failure exactly like the collector's guard
	// does: the reason survives in full, a secret inside it does not.
	fixture := newSeedTestWriter(t, seedWriterOptions{
		settingsError: errors.New("could not reach the license server: token=sk-live-supersecret"),
	})

	recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	logged := fixture.log.text()
	if !strings.Contains(logged, "could not reach the license server") {
		t.Fatalf("the reason was not kept in full:\n%s", logged)
	}
	if !strings.Contains(logged, "token=[REDACTED]") {
		t.Fatalf("the secret was not redacted:\n%s", logged)
	}
	if strings.Contains(logged, "sk-live-supersecret") {
		t.Fatalf("the secret reached the log:\n%s", logged)
	}
}

func TestOneUnwritableSeedFileDoesNotCostTheOtherThree(t *testing.T) {
	// The manifest lists what landed, so a package never advertises a file
	// it lacks: one file whose write fails costs exactly that file.
	packageDirectory := t.TempDir()
	if err := os.MkdirAll(filepath.Join(packageDirectory, "timeline.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := []seedFile{
		{name: "stack_trace.txt", content: "boom\n\nframes", description: "d"},
		{name: "log_tail.txt", content: "a line\n", description: "d"},
		{name: "metrics_history.prom", content: "# TYPE x gauge\n", description: "d"},
		{name: "timeline.json", content: "{}", description: "d"},
	}

	written, failures, err := writeSeedFiles(packageDirectory, files)

	if err != nil {
		t.Fatalf("writeSeedFiles(): %v (only a directory failure is its error)", err)
	}
	if len(written) != 3 {
		t.Fatalf("written = %d files, want 3", len(written))
	}
	if len(failures) != 1 || failures[0].name != "timeline.json" {
		t.Fatalf("failures = %v, want timeline.json only", failures)
	}
	if failures[0].err == nil || !strings.Contains(failures[0].err.Error(), "timeline.json") {
		t.Fatalf("the failure does not name the file: %v", failures[0].err)
	}
	for _, name := range []string{"stack_trace.txt", "log_tail.txt", "metrics_history.prom"} {
		if _, err := os.Stat(filepath.Join(packageDirectory, name)); err != nil {
			t.Fatalf("%s did not land: %v", name, err)
		}
	}
}

func TestTheSeedCopiesTheRings(t *testing.T) {
	// The rings live in this process and nowhere else, so the seed copies
	// them: the log tail, the metrics history and the timeline entries all
	// come from the same fifteen-minute window.
	rings := NewRings()
	handler := rings.Log.WrapHandler(nil)
	// Seeding the ring under test; its handler cannot fail here.
	_ = handler.Handle(context.Background(), slog.NewRecord(
		time.Now(), slog.LevelError, "a line the package must hold", 0,
	))
	rings.Telemetry.Record(&platformv1.NodeTelemetry{
		InferenceNodeId: inferenceNodeID,
		Host:            &platformv1.HostTelemetry{CpuUtilizationPercent: 3.5},
	}, time.Now().UTC())
	rings.Connection.RecordMessage("sent", "telemetry", 1)
	fixture := newSeedTestWriter(t, seedWriterOptions{rings: rings})

	errorReportID := recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	packagePath := filepath.Join(fixture.dataDirectory, "error-reports", errorReportID)
	logTail, err := os.ReadFile(filepath.Join(packagePath, "log_tail.txt"))
	if err != nil || !strings.Contains(string(logTail), "a line the package must hold") {
		t.Fatalf("log_tail.txt = %q, %v", logTail, err)
	}
	metrics, err := os.ReadFile(filepath.Join(packagePath, "metrics_history.prom"))
	if err != nil || !strings.Contains(string(metrics), "onprem_ai_inference_node_cpu_utilization_percent") {
		t.Fatalf("metrics_history.prom = %q, %v", metrics, err)
	}
	timeline, err := os.ReadFile(filepath.Join(packagePath, "timeline.json"))
	if err != nil {
		t.Fatalf("reading timeline.json: %v", err)
	}
	if !strings.Contains(string(timeline), `"source": "node connection to the control plane"`) &&
		!strings.Contains(string(timeline), `"source":  "node connection to the control plane"`) {
		t.Fatalf("the timeline does not carry the connection entries:\n%s", timeline)
	}
	if !strings.Contains(string(timeline), `"complete": false`) &&
		!strings.Contains(string(timeline), `"complete":  false`) {
		t.Fatalf("the seed's timeline is not marked incomplete:\n%s", timeline)
	}
	if !strings.Contains(string(timeline), `"window_seconds": 900`) &&
		!strings.Contains(string(timeline), `"window_seconds":  900`) {
		t.Fatalf("the timeline does not carry the window:\n%s", timeline)
	}
	if !strings.Contains(string(timeline), "sent telemetry (1 bytes)") {
		t.Fatalf("the timeline does not summarize the message:\n%s", timeline)
	}
}

func TestAnUncleanShutdownReportGetsNoLogTailFromTheSeed(t *testing.T) {
	// This process's rings hold none of the dead process's lines, and an
	// empty log_tail.txt would read as "nothing was logged"; stage 2 writes
	// the real one from the journal instead.
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	errorReportID := fixture.writer.RecordErrorReport(context.Background(), recordRequest{
		Domain:    DomainInferenceNodes,
		Operation: "inference node process start",
		Error: ErrorDetail{
			Code: CodeUncleanShutdown, Message: "the previous run left its start marker behind",
			Retryable: false, Context: map[string]string{},
		},
		InvolvedObjectIDs: map[string]string{},
	})
	fixture.writer.Drain(context.Background(), 0)

	packagePath := filepath.Join(fixture.dataDirectory, "error-reports", errorReportID)
	if _, err := os.Stat(filepath.Join(packagePath, "log_tail.txt")); !os.IsNotExist(err) {
		t.Fatalf("the seed wrote a log_tail.txt for an unclean-shutdown report: %v", err)
	}
	manifest := fixture.store.row(errorReportID).Report
	for _, file := range manifest.PackageFiles {
		if file.Path == "log_tail.txt" {
			t.Fatalf("the manifest lists log_tail.txt for an unclean-shutdown report: %v", manifest.PackageFiles)
		}
	}
	if len(manifest.PackageFiles) != 3 {
		t.Fatalf("the manifest lists %v, want the three files without the log tail", manifest.PackageFiles)
	}
}

func TestARepeatInsideTheWindowIsCoalescedOntoTheSameErrorReport(t *testing.T) {
	// Spec 7.2: the second occurrence counts and resends; it writes no
	// second package.
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	record := func() string {
		id := recordSeed(t, fixture.writer)
		fixture.writer.Drain(context.Background(), 0)
		return id
	}

	first := record()
	second := record()

	if second != first {
		t.Fatalf("the repeat minted a second id: %q then %q", first, second)
	}
	row := fixture.store.row(first)
	if row.Report.OccurrenceCount != 2 {
		t.Fatalf("occurrence count = %d, want 2", row.Report.OccurrenceCount)
	}
	entries, err := os.ReadDir(filepath.Join(fixture.dataDirectory, "error-reports"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("the packages on disk = %v, %v; want the one", entries, err)
	}
	// Send 2 of up to 4: the same error report, a new event.
	reports := fixture.outbox.errorReports()
	if len(reports) != 2 {
		t.Fatalf("appended reports = %d, want 2", len(reports))
	}
	if reports[0].GetOccurrenceCount() != 1 || reports[1].GetOccurrenceCount() != 2 {
		t.Fatalf("the occurrence counts = %d, %d; want 1 then 2",
			reports[0].GetOccurrenceCount(), reports[1].GetOccurrenceCount())
	}
	if launches := fixture.launcher.launches(); len(launches) != 1 {
		t.Fatalf("the collector launches = %v, want one (no second package)", launches)
	}
	if !strings.Contains(fixture.log.text(), "no new error report package was written") {
		t.Fatalf("the coalesced repeat was not logged:\n%s", fixture.log.text())
	}
}

func TestARepeatOutsideTheWindowWritesASecondReport(t *testing.T) {
	now := time.Now().UTC()
	fixture := newSeedTestWriter(t, seedWriterOptions{
		clock: func() time.Time { return now },
	})
	first := recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	// Sixty-one seconds later, the window has closed.
	fixture2 := fixtureWithClock(t, fixture, now.Add(61*time.Second))
	second := recordSeed(t, fixture2.writer)
	fixture2.writer.Drain(context.Background(), 0)

	if second == first {
		t.Fatalf("a repeat outside the 60-second window coalesced onto %q", first)
	}
	if fixture.store.count() != 2 {
		t.Fatalf("rows = %d, want 2", fixture.store.count())
	}
}

// fixtureWithClock rebuilds the same writer over the same store with a moved
// clock, the injected-clock pattern.
func fixtureWithClock(t *testing.T, fixture *seedTestWriter, moved time.Time) *seedTestWriter {
	t.Helper()
	return newSeedTestWriter(t, seedWriterOptions{
		clock:  func() time.Time { return moved },
		store:  fixture.store,
		outbox: fixture.outbox,
		rings:  NewRings(),
	})
}

func TestTwoIdenticalFailuresInOneInstantWriteOneErrorReport(t *testing.T) {
	// The coalescing lookup reads the store, and the row is inserted by a
	// background task. Two failures of the same shape in one instant must
	// both find the same answer — the in-flight map under one critical
	// section — or one fault becomes two reports and two packages.
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	results := make([]string, 2)
	var waitGroup sync.WaitGroup
	for index := range results {
		waitGroup.Add(1)
		go func(index int) {
			defer waitGroup.Done()
			results[index] = recordSeed(t, fixture.writer)
		}(index)
	}
	waitGroup.Wait()
	fixture.writer.Drain(context.Background(), 0)

	if results[0] != results[1] {
		t.Fatalf("the two identical failures got %q and %q, want one id", results[0], results[1])
	}
	if fixture.store.count() != 1 {
		t.Fatalf("rows = %d, want 1", fixture.store.count())
	}
	if row := fixture.store.row(results[0]); row.Report.OccurrenceCount != 2 {
		t.Fatalf("occurrence count = %d, want 2 (the repeat was counted)", row.Report.OccurrenceCount)
	}
	entries, err := os.ReadDir(filepath.Join(fixture.dataDirectory, "error-reports"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("the packages on disk = %v, %v; want the one", entries, err)
	}
}

func TestARepeatWhileTheReportIsStillBeingWrittenIsCountedOnceWritten(t *testing.T) {
	// The writer task is held open inside its settings step, so the second
	// failure of the same shape arrives while the first report's row does
	// not exist yet: the in-flight map hands it the same id, and the
	// wait-then-count task counts the repeat once the row is there.
	dataDirectory := t.TempDir()
	release := make(chan struct{})
	settingsReleased := make(chan struct{})
	held := false
	now := time.Now().UTC()
	fixture := newSeedTestWriter(t, seedWriterOptions{
		settings: func(ctx context.Context) (ResolvedSettings, error) {
			if !held {
				held = true
				close(settingsReleased)
				select {
				case <-release:
				case <-ctx.Done():
					return ResolvedSettings{}, ctx.Err()
				}
			}
			return ResolvedSettings{
				PackageDirectory: filepath.Join(dataDirectory, "error-reports"),
				PackageCapBytes:  DefaultPackageCapBytes,
			}, nil
		},
		clock: func() time.Time { return now },
	})
	first := recordSeed(t, fixture.writer)
	<-settingsReleased

	second := recordSeed(t, fixture.writer)
	if second != first {
		t.Fatalf("the in-flight repeat minted a second id: %q then %q", first, second)
	}
	close(release)
	fixture.writer.Drain(context.Background(), 0)

	row := fixture.store.row(first)
	if row.Report.OccurrenceCount != 2 {
		t.Fatalf("occurrence count = %d, want 2 (counted once the row existed)", row.Report.OccurrenceCount)
	}
	if fixture.store.count() != 1 {
		t.Fatalf("rows = %d, want 1", fixture.store.count())
	}
	if launches := fixture.launcher.launches(); len(launches) != 1 {
		t.Fatalf("the collector launches = %v, want one", launches)
	}
}

func TestARepeatWhoseCountCannotBeWrittenIsReportedOnce(t *testing.T) {
	// A step that already logged its reason must not also be reported as a
	// vanished row: two error lines for one failure send an operator looking
	// for a second cause that is not there.
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	recordSeed(t, fixture.writer) // seeds the row the repeat will coalesce onto
	fixture.writer.Drain(context.Background(), 0)
	fixture.store.occurrenceError = errors.New("the local database is locked")

	recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	logged := fixture.log.text()
	if !strings.Contains(logged, "the local database is locked") {
		t.Fatalf("the count failure was not logged in full:\n%s", logged)
	}
	if strings.Contains(logged, "could not be updated on this inference node") {
		t.Fatalf("the failed step was also reported as a vanished row:\n%s", logged)
	}
}

func TestARepeatWhoseRowVanishedIsReportedAsAVanishedRow(t *testing.T) {
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	recordSeed(t, fixture.writer) // seeds the row the repeat will coalesce onto
	fixture.writer.Drain(context.Background(), 0)
	fixture.store.occurrenceNil = true

	recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	if !strings.Contains(fixture.log.text(), "occurred again but its row could not be updated") {
		t.Fatalf("the vanished row was not reported as one:\n%s", fixture.log.text())
	}
	if strings.Contains(fixture.log.text(), "failed a step") {
		t.Fatalf("a step was reported as failed when the step ran and answered nothing:\n%s",
			fixture.log.text())
	}
}

func TestTheStackTraceIsRedactedAndCappedAtOneMebibyte(t *testing.T) {
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	exception := errors.New("refused with license_key='abcd-1234'")

	// An ASCII trace over the cap: the redactor itself caps it at a million
	// code points, and because the bytes then sit at or under the byte cap,
	// the redacted text is returned as is — the cap's mark is the
	// redactor's "...", not the byte-truncation marker.
	asciiStack := append(
		[]byte("goroutine 1 [running]:\n"),
		[]byte(strings.Repeat(
			"example.com/pkg.(*Type).Method()\n\t/example.com/pkg/file.go:1\n", 20000))...,
	)
	rendered, ok := fixture.writer.renderStackTrace("report-1", exception, asciiStack)
	if !ok {
		t.Fatal("the render failed; nothing here can fail it")
	}
	if len(rendered) > stackTraceLimitBytes {
		t.Fatalf("the ASCII trace is %d bytes, want at most %d", len(rendered), stackTraceLimitBytes)
	}
	if !strings.HasPrefix(rendered, "errors.errorString: refused with license_key=") {
		t.Fatalf("the trace does not open with the exception class and message:\n%s", rendered[:120])
	}
	if strings.Contains(rendered, "abcd-1234") {
		t.Fatal("the secret survived into the stack trace")
	}
	if !strings.HasSuffix(rendered, "...") {
		t.Fatalf("the over-cap ASCII trace does not carry the redactor's cap:\n%q", rendered[len(rendered)-40:])
	}

	// A trace whose bytes outrun its code points: the redactor's rune cap
	// leaves the byte count over the limit, and the byte cut fires — with
	// the truncation marker named, and the cut at a rune boundary so no half
	// character is left behind.
	multibyteStack := append(
		[]byte("goroutine 1 [running]:\n"),
		[]byte(strings.Repeat("frame éééééééééé\n", 100000))...,
	)
	rendered, ok = fixture.writer.renderStackTrace("report-1", exception, multibyteStack)
	if !ok {
		t.Fatal("the render failed; nothing here can fail it")
	}
	if len(rendered) > stackTraceLimitBytes+64 {
		t.Fatalf("the multibyte trace is %d bytes, want the cut plus the marker", len(rendered))
	}
	if !strings.HasPrefix(rendered, "errors.errorString: refused with license_key=") {
		t.Fatalf("the truncated trace lost its header:\n%s", rendered[:120])
	}
	if !strings.HasSuffix(rendered, "\n... stack trace truncated at 1 MiB\n") {
		t.Fatalf("the byte-capped trace does not end with the truncation marker:\n%q",
			rendered[len(rendered)-60:])
	}
	if !utf8.ValidString(rendered) {
		t.Fatal("the byte cut left half a character behind")
	}

	// A trace under the cap is kept whole, marker and cap absent.
	small, ok := fixture.writer.renderStackTrace("report-1", exception,
		[]byte("goroutine 1 [running]:\nmain()\n\t/main.go:10\n"))
	if !ok || strings.Contains(small, "truncated") || strings.Contains(small, "...") {
		t.Fatalf("a small trace was altered: %q", small)
	}
	// No exception: present and empty, the no-exception report.
	empty, ok := fixture.writer.renderStackTrace("report-1", nil, nil)
	if !ok || empty != "" {
		t.Fatalf("the no-exception trace = %q, %v; want present and empty", empty, ok)
	}
}

func TestErrorReportsLeftPendingByAStoppedNodeBecomePartial(t *testing.T) {
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	errorReportID := recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)
	if row := fixture.store.row(errorReportID); row.PackageState() != PackageStatePending {
		t.Fatalf("the row's state = %q, want PENDING before the sweep", row.PackageState())
	}

	swept, err := MarkInterruptedErrorReportsPartial(
		context.Background(), fixture.store, fixture.outbox, 7,
	)
	if err != nil {
		t.Fatalf("MarkInterruptedErrorReportsPartial(): %v", err)
	}

	if len(swept) != 1 || swept[0] != errorReportID {
		t.Fatalf("swept = %v, want [%s]", swept, errorReportID)
	}
	row := fixture.store.row(errorReportID)
	if row.PackageState() != PackageStatePartial {
		t.Fatalf("the row's state = %q, want PARTIAL", row.PackageState())
	}
	if row.PackageStateReason() != InterruptedCollectionReason {
		t.Fatalf("the row's reason = %q, want %q", row.PackageStateReason(), InterruptedCollectionReason)
	}
	reports := fixture.outbox.errorReports()
	last := reports[len(reports)-1]
	if last.GetErrorReportId() != errorReportID {
		t.Fatalf("the sweep resent %q, want %q", last.GetErrorReportId(), errorReportID)
	}
	if last.GetPackageState() != platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_PARTIAL {
		t.Fatalf("the resent state = %v, want PARTIAL", last.GetPackageState())
	}
	if last.GetInferenceNodeId() != inferenceNodeID {
		t.Fatalf("the resent report's node id = %q", last.GetInferenceNodeId())
	}

	// A second start finds nothing left to sweep.
	again, err := MarkInterruptedErrorReportsPartial(
		context.Background(), fixture.store, fixture.outbox, 0,
	)
	if err != nil || len(again) != 0 {
		t.Fatalf("the second sweep = %v, %v; want nothing", again, err)
	}
}

func TestDrainCancelsWhatIsStillRunningAtTheDeadlineAndLogsTheCount(t *testing.T) {
	release := make(chan struct{})
	fixture := newSeedTestWriter(t, seedWriterOptions{collectorBlock: release})
	recordSeed(t, fixture.writer)

	fixture.writer.Drain(context.Background(), 50*time.Millisecond)

	if !strings.Contains(fixture.log.text(), "1 error report(s) were still being written after 0.05 seconds") {
		t.Fatalf("the drain did not log the cancelled count:\n%s", fixture.log.text())
	}
	if !strings.Contains(fixture.log.text(), "each package stays as far as it got") {
		t.Fatalf("the drain's log lost the consequence:\n%s", fixture.log.text())
	}
	// The task was cancelled: its collector call is gone, and releasing the
	// block lets the goroutine finish and the drain return.
	fixture.launcher.unblock()
	fixture.writer.Drain(context.Background(), 0)
	// A repeat after the drain goes back to the durable row: the in-flight
	// entry was dropped when the cancelled task finished.
}

func TestDrainWaitsForAllOutstandingReports(t *testing.T) {
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	recordSeed(t, fixture.writer)
	recordSeed(t, fixture.writer)

	fixture.writer.Drain(context.Background(), 0)

	if fixture.store.count() != 1 {
		t.Fatalf("rows = %d, want 1 (drain waited for the writes)", fixture.store.count())
	}
	if row := fixture.store.row(firstRowID(fixture.store)); row.Report.OccurrenceCount != 2 {
		t.Fatalf("occurrence count = %d, want 2", row.Report.OccurrenceCount)
	}
}

// firstRowID returns the only row's id in a one-row store.
func firstRowID(store *fakeSeedStore) string {
	records, err := store.ListErrorReports(context.Background(), 0)
	if err != nil || len(records) == 0 {
		return ""
	}
	return records[0].Report.ErrorReportID
}

func TestTheWriterWithoutAnOutboxLogsTheReasonForEachSend(t *testing.T) {
	fixture := newSeedTestWriter(t, seedWriterOptions{unwireOutbox: true})
	errorReportID := recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	if fixture.store.row(errorReportID).Report.ErrorReportID == "" {
		t.Fatal("the row was not written")
	}
	if !strings.Contains(fixture.log.text(), "the event outbox is not wired to this error report writer") {
		t.Fatalf("the unwired outbox was not named in the log:\n%s", fixture.log.text())
	}
}

func TestTheWriterWithoutACollectorLogsTheReasonAndLeavesTheRowPending(t *testing.T) {
	fixture := newSeedTestWriter(t, seedWriterOptions{unwireCollector: true})
	errorReportID := recordSeed(t, fixture.writer)
	fixture.writer.Drain(context.Background(), 0)

	row := fixture.store.row(errorReportID)
	if row.PackageState() != PackageStatePending {
		t.Fatalf("the row's state = %q, want PENDING", row.PackageState())
	}
	if !strings.Contains(fixture.log.text(), "no collector launcher is bound to this error report writer") {
		t.Fatalf("the unwired collector was not named in the log:\n%s", fixture.log.text())
	}
	if !strings.Contains(fixture.log.text(), "the row stays PENDING") {
		t.Fatalf("the log lost the consequence:\n%s", fixture.log.text())
	}
}
