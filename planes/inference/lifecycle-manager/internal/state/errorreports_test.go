// The error-report row operations: round trips on a fresh store, the nine
// methods' behaviors, and the committed fixture a node must continue after
// an upgrade: a database an earlier release of the lifecycle manager wrote
// with its own store methods (insert_error_report,
// record_error_report_occurrence, update_error_report_package,
// mark_error_report_evicted) and dumped, so every stored spelling in it is
// the earlier release's own.
package state_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// deliverErrorReportEventsAbove runs one delivery connection over the
// outbox — the production surface the management stream wires — and
// returns the events it sent above the cursor once the expected count has
// arrived; the connection is then cancelled (DeliverEvents never ends on
// its own).
func deliverErrorReportEventsAbove(t *testing.T, outbox *nodeevents.Outbox, expected int) []*platformv1.NodeEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	sent := make([]*platformv1.NodeEvent, 0, expected)
	done := make(chan struct{})
	delivered := make(chan struct{})
	go func() {
		defer close(done)
		outbox.DeliverEvents(ctx, nodeevents.Cursors{}, func(_ context.Context, event *platformv1.NodeEvent) error {
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, event)
			if len(sent) == expected {
				close(delivered)
			}
			return nil
		}, nodeevents.DeliveryHooks{RetryDelay: 10 * time.Millisecond})
	}()
	select {
	case <-delivered:
	case <-time.After(30 * time.Second):
		cancel()
		<-done
		t.Fatalf("the delivery connection sent %d events, want %d", len(sent), expected)
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	return sent
}

const testInferenceNodeID = "3f2b8c1e-6d4a-4f7b-9c2e-8e1d5a7b9c3f"

func openInitializedStore(t *testing.T) *state.Store {
	t.Helper()
	databasePath := filepath.Join(t.TempDir(), "inference-node.sqlite")
	store, err := state.Open(databasePath)
	if err != nil {
		t.Fatalf("state.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), testInferenceNodeID, nil); err != nil {
		t.Fatalf("store.Initialize(): %v", err)
	}
	return store
}

func insertedReport() errorreports.Report {
	occurredAt := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	return errorreports.Report{
		ErrorReportID:   errorreports.NewErrorReportID(),
		OccurredAt:      occurredAt,
		InferenceNodeID: testInferenceNodeID,
		Domain:          errorreports.DomainInferenceServices,
		Operation:       "reconcile inference service replica",
		Error: errorreports.ErrorDetail{
			Code:      "container-exited",
			Message:   "Container vllm exited with code 1",
			Retryable: true,
			Context:   map[string]string{"inference_service_replica_id": "r-1"},
		},
		ExceptionClassName: "docker.errors.APIError",
		SourceFile:         "lifecycle_manager/reconciliation/inference_service_replicas.py",
		SourceFunction:     "_transition",
		SourceLine:         812,
		InvolvedObjectIDs:  map[string]string{"inference_service_replica_id": "r-1"},
		CorrelationID:      "",
		PackageSizeBytes:   0,
		PackageFiles: []errorreports.PackageFile{{
			Path:        "containers/vllm.log",
			ByteSize:    2048,
			Description: "Last 5000 lines of container vllm",
		}},
		EventSequence:      11,
		OccurrenceCount:    1,
		PackageState:       errorreports.PackageStatePending,
		PackageStateReason: "",
	}
}

func TestInsertAndGetErrorReportRoundTripsEveryField(t *testing.T) {
	store := openInitializedStore(t)
	ctx := context.Background()
	report := insertedReport()
	coalescingKey := errorreports.CoalescingKey(
		report.Domain, report.Operation, report.Error.Code, report.ExceptionClassName,
		report.SourceFile, report.SourceLine, report.InvolvedObjectIDs,
	)
	if err := store.InsertErrorReport(ctx, report, coalescingKey, "/packages/"+report.ErrorReportID); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}

	record, err := store.GetErrorReport(ctx, report.ErrorReportID)
	if err != nil {
		t.Fatalf("GetErrorReport(): %v", err)
	}
	if record == nil {
		t.Fatal("GetErrorReport() = nil for a row that was just inserted")
	}
	// The row does not persist the node's id; the read-back carries none.
	want := report
	want.InferenceNodeID = ""
	if !record.Report.OccurredAt.Equal(want.OccurredAt) {
		t.Fatalf("occurred_at = %v, want %v", record.Report.OccurredAt, want.OccurredAt)
	}
	// A report that never repeated reads back its first occurrence as the
	// last, which is what the insert stored.
	if !record.Report.LastOccurredAt.Equal(want.OccurredAt) {
		t.Fatalf("last_occurred_at = %v, want the stored occurred-at %v",
			record.Report.LastOccurredAt, want.OccurredAt)
	}
	if !reflect.DeepEqual(record.Report.Error, want.Error) {
		t.Fatalf("error detail = %+v, want %+v", record.Report.Error, want.Error)
	}
	if !reflect.DeepEqual(record.Report.PackageFiles, want.PackageFiles) {
		t.Fatalf("package files = %+v, want %+v", record.Report.PackageFiles, want.PackageFiles)
	}
	if record.CoalescingKey != coalescingKey {
		t.Fatalf("coalescing key = %q, want %q", record.CoalescingKey, coalescingKey)
	}
	if record.PackagePath != "/packages/"+report.ErrorReportID {
		t.Fatalf("package path = %q", record.PackagePath)
	}
	if diff := fieldsDifferring(record.Report, want); diff != "" {
		t.Fatalf("the round trip changed fields: %s", diff)
	}
}

func fieldsDifferring(got, want errorreports.Report) string {
	var differences []string
	if got.ErrorReportID != want.ErrorReportID {
		differences = append(differences, "error_report_id")
	}
	if got.Domain != want.Domain {
		differences = append(differences, "domain")
	}
	if got.Operation != want.Operation {
		differences = append(differences, "operation")
	}
	if got.ExceptionClassName != want.ExceptionClassName {
		differences = append(differences, "exception_class_name")
	}
	if got.SourceFile != want.SourceFile || got.SourceFunction != want.SourceFunction || got.SourceLine != want.SourceLine {
		differences = append(differences, "source location")
	}
	if !reflect.DeepEqual(got.InvolvedObjectIDs, want.InvolvedObjectIDs) {
		differences = append(differences, "involved_object_ids")
	}
	if got.CorrelationID != want.CorrelationID {
		differences = append(differences, "correlation_id")
	}
	if got.PackageSizeBytes != want.PackageSizeBytes {
		differences = append(differences, "package_size_bytes")
	}
	if got.EventSequence != want.EventSequence {
		differences = append(differences, "event_sequence")
	}
	if got.OccurrenceCount != want.OccurrenceCount {
		differences = append(differences, "occurrence_count")
	}
	if got.PackageState != want.PackageState {
		differences = append(differences, "package_state")
	}
	if got.PackageStateReason != want.PackageStateReason {
		differences = append(differences, "package_state_reason")
	}
	return strings.Join(differences, ", ")
}

func TestInsertErrorReportNormalizesZeroValuesToTheStoredDefaults(t *testing.T) {
	store := openInitializedStore(t)
	ctx := context.Background()
	// An offset timestamp is stored as UTC, the one spelling the table
	// compares as text; an unset package state stores PENDING; nil mappings
	// and file lists store {} and [], never null.
	occurredAt := time.Date(2026, 9, 6, 14, 0, 0, 0, time.FixedZone("test", 2*60*60))
	report := insertedReport()
	report.ErrorReportID = errorreports.NewErrorReportID()
	report.OccurredAt = occurredAt
	report.LastOccurredAt = time.Time{}
	report.Error.Context = nil
	report.InvolvedObjectIDs = nil
	report.PackageFiles = nil
	report.PackageState = ""
	if err := store.InsertErrorReport(ctx, report, "k", ""); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	record, err := store.GetErrorReport(ctx, report.ErrorReportID)
	if err != nil || record == nil {
		t.Fatalf("GetErrorReport() = %v, %v", record, err)
	}
	if got := record.Report.OccurredAt.UTC().Format("2006-01-02T15:04:05.000000-07:00"); got != "2026-09-06T12:00:00.000000+00:00" {
		t.Fatalf("occurred_at stored as %q, want the UTC spelling", got)
	}
	if record.Report.PackageState != errorreports.PackageStatePending {
		t.Fatalf("package state = %q, want PENDING for the unset state", record.Report.PackageState)
	}
	if record.Report.Error.Context == nil || len(record.Report.Error.Context) != 0 {
		t.Fatalf("context = %#v, want an empty mapping, not nil", record.Report.Error.Context)
	}
	if record.Report.InvolvedObjectIDs == nil || len(record.Report.InvolvedObjectIDs) != 0 {
		t.Fatalf("involved ids = %#v, want an empty mapping, not nil", record.Report.InvolvedObjectIDs)
	}
	if record.Report.PackageFiles == nil || len(record.Report.PackageFiles) != 0 {
		t.Fatalf("package files = %#v, want an empty list, not nil", record.Report.PackageFiles)
	}
}

func TestInsertErrorReportRefusesTheZeroTime(t *testing.T) {
	store := openInitializedStore(t)
	report := insertedReport()
	report.OccurredAt = time.Time{}
	err := store.InsertErrorReport(context.Background(), report, "k", "")
	if err == nil || !strings.Contains(err.Error(), "occurred_at") {
		t.Fatalf("zero occurred_at error = %v, want the refusal naming occurred_at", err)
	}
}

func TestInsertErrorReportRefusesAnUnknownPackageState(t *testing.T) {
	store := openInitializedStore(t)
	report := insertedReport()
	report.PackageState = errorreports.PackageState("RETRIEVING")
	err := store.InsertErrorReport(context.Background(), report, "k", "")
	if err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Fatalf("unknown package state error = %v, want the table's CHECK constraint refusal", err)
	}
}

func TestGetErrorReportAbsentReturnsNilNil(t *testing.T) {
	store := openInitializedStore(t)
	record, err := store.GetErrorReport(context.Background(), "01999999-9999-7999-8999-999999999999")
	if err != nil {
		t.Fatalf("GetErrorReport() on an absent row: %v", err)
	}
	if record != nil {
		t.Fatalf("GetErrorReport() = %v for an absent row, want nil", record)
	}
}

func TestListErrorReportsIsNewestFirstAndLimited(t *testing.T) {
	store := openInitializedStore(t)
	ctx := context.Background()
	var ids []string
	for range 3 {
		report := insertedReport()
		ids = append(ids, report.ErrorReportID)
		if err := store.InsertErrorReport(ctx, report, "k", ""); err != nil {
			t.Fatalf("InsertErrorReport(): %v", err)
		}
	}
	records, err := store.ListErrorReports(ctx, 0)
	if err != nil {
		t.Fatalf("ListErrorReports(): %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("ListErrorReports() = %d rows, want 3", len(records))
	}
	// UUIDv7 ids order by mint time, so newest first is id-descending.
	if records[0].Report.ErrorReportID != ids[2] || records[2].Report.ErrorReportID != ids[0] {
		t.Fatalf("listing order = %v, want newest first %v", recordIDs(records), ids)
	}
	limited, err := store.ListErrorReports(ctx, 2)
	if err != nil || len(limited) != 2 {
		t.Fatalf("ListErrorReports(2) = %d rows, %v; want 2", len(limited), err)
	}
}

func recordIDs(records []errorreports.LocalRecord) []string {
	ids := make([]string, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.Report.ErrorReportID)
	}
	return ids
}

func TestFindCoalescableErrorReport(t *testing.T) {
	store := openInitializedStore(t)
	ctx := context.Background()
	base := insertedReport()
	key := errorreports.CoalescingKey(
		base.Domain, base.Operation, base.Error.Code, base.ExceptionClassName,
		base.SourceFile, base.SourceLine, base.InvolvedObjectIDs,
	)
	first := base
	first.ErrorReportID = errorreports.NewErrorReportID()
	first.OccurredAt = time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	first.LastOccurredAt = first.OccurredAt
	if err := store.InsertErrorReport(ctx, first, key, ""); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	// A second row of the same shape after the window closed: the same key,
	// a later last occurrence, so the newest-row rule is decided within one
	// key.
	second := base
	second.ErrorReportID = errorreports.NewErrorReportID()
	second.OccurredAt = time.Date(2026, 9, 6, 12, 0, 40, 0, time.UTC)
	second.LastOccurredAt = second.OccurredAt
	if err := store.InsertErrorReport(ctx, second, key, ""); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}

	// Within the window of the newest row's last occurrence, the newest row
	// is the coalescable one, and a bound in a non-UTC offset is normalized
	// before it is compared as text.
	found, err := store.FindCoalescableErrorReport(ctx, key, time.Date(2026, 9, 6, 13, 59, 30, 0, time.FixedZone("test", 2*60*60)))
	if err != nil {
		t.Fatalf("FindCoalescableErrorReport(): %v", err)
	}
	if found == nil || found.Report.ErrorReportID != second.ErrorReportID {
		t.Fatalf("FindCoalescableErrorReport() = %v, want the newest row of the key", found)
	}
	// A bound after the newest occurrence finds nothing.
	absent, err := store.FindCoalescableErrorReport(ctx, key, time.Date(2026, 9, 6, 12, 0, 41, 0, time.UTC))
	if err != nil {
		t.Fatalf("FindCoalescableErrorReport(): %v", err)
	}
	if absent != nil {
		t.Fatalf("FindCoalescableErrorReport() = %v past the window, want nil", absent)
	}
	// A zero bound is refused with the field named, the refusal of a naive
	// datetime.
	if _, err := store.FindCoalescableErrorReport(ctx, key, time.Time{}); err == nil ||
		!strings.Contains(err.Error(), "not_older_than") {
		t.Fatalf("zero bound error = %v, want the refusal naming not_older_than", err)
	}
}

func TestRecordErrorReportOccurrenceCountsAndMovesTheLastOccurrence(t *testing.T) {
	store := openInitializedStore(t)
	ctx := context.Background()
	report := insertedReport()
	if err := store.InsertErrorReport(ctx, report, "k", ""); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	repeatAt := time.Date(2026, 9, 6, 12, 0, 30, 500000000, time.UTC)
	updated, err := store.RecordErrorReportOccurrence(ctx, report.ErrorReportID, repeatAt, nil)
	if err != nil {
		t.Fatalf("RecordErrorReportOccurrence(): %v", err)
	}
	if updated == nil || updated.Report.OccurrenceCount != 2 {
		t.Fatalf("occurrence count = %v, want 2", updated)
	}
	if !updated.Report.LastOccurredAt.Equal(repeatAt) {
		t.Fatalf("last_occurred_at = %v, want %v", updated.Report.LastOccurredAt, repeatAt)
	}
	if updated.Report.OccurredAt.Equal(updated.Report.LastOccurredAt) {
		t.Fatal("the repeat did not move last_occurred_at")
	}
	// An absent id is a nil row, not an error.
	absent, err := store.RecordErrorReportOccurrence(ctx, "01999999-9999-7999-8999-999999999999", repeatAt, nil)
	if err != nil || absent != nil {
		t.Fatalf("RecordErrorReportOccurrence() on an absent row = %v, %v; want nil, nil", absent, err)
	}
	if updated.Report.Error.Message != report.Error.Message {
		t.Fatalf("a repeat without detail changed the message to %q", updated.Report.Error.Message)
	}

	// A repeat with detail counts the same way and replaces the message and
	// the context with the ones that tell every occurrence.
	detailed, err := store.RecordErrorReportOccurrence(ctx, report.ErrorReportID, repeatAt.Add(time.Minute),
		&errorreports.OccurrenceDetail{Message: "The machine restarted 3 times in a row.", Context: map[string]string{"k": "v"}})
	if err != nil || detailed == nil || detailed.Report.OccurrenceCount != 3 ||
		detailed.Report.Error.Message != "The machine restarted 3 times in a row." ||
		len(detailed.Report.Error.Context) != 1 || detailed.Report.Error.Context["k"] != "v" {
		t.Fatalf("RecordErrorReportOccurrence() with detail = %+v, %v", detailed, err)
	}
}

func TestUpdateErrorReportPackageHandsBackTheWholeRow(t *testing.T) {
	store := openInitializedStore(t)
	ctx := context.Background()
	report := insertedReport()
	if err := store.InsertErrorReport(ctx, report, "k", "/packages/"+report.ErrorReportID); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	updated, err := store.UpdateErrorReportPackage(
		ctx, report.ErrorReportID, errorreports.PackageStateAvailable, "", 4096,
		[]errorreports.PackageFile{{Path: "manifest.json", ByteSize: 4096, Description: "The error report itself, as protobuf JSON"}},
	)
	if err != nil {
		t.Fatalf("UpdateErrorReportPackage(): %v", err)
	}
	if updated == nil ||
		updated.Report.PackageState != errorreports.PackageStateAvailable ||
		updated.Report.PackageSizeBytes != 4096 ||
		len(updated.Report.PackageFiles) != 1 ||
		updated.Report.PackageFiles[0].Path != "manifest.json" {
		t.Fatalf("the updated row = %+v", updated)
	}
	absent, err := store.UpdateErrorReportPackage(
		ctx, "01999999-9999-7999-8999-999999999999", errorreports.PackageStateAvailable, "", 0, nil,
	)
	if err != nil || absent != nil {
		t.Fatalf("UpdateErrorReportPackage() on an absent row = %v, %v; want nil, nil", absent, err)
	}
}

func TestMarkErrorReportEvictedZeroesTheSizeAndTheFiles(t *testing.T) {
	store := openInitializedStore(t)
	ctx := context.Background()
	report := insertedReport()
	if err := store.InsertErrorReport(ctx, report, "k", "/packages/"+report.ErrorReportID); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	reason := "The error report package was deleted on this inference node."
	updated, err := store.MarkErrorReportEvicted(ctx, report.ErrorReportID, reason)
	if err != nil {
		t.Fatalf("MarkErrorReportEvicted(): %v", err)
	}
	if updated == nil ||
		updated.Report.PackageState != errorreports.PackageStateEvicted ||
		updated.Report.PackageStateReason != reason ||
		updated.Report.PackageSizeBytes != 0 ||
		len(updated.Report.PackageFiles) != 0 {
		t.Fatalf("the evicted row = %+v", updated)
	}
	absent, err := store.MarkErrorReportEvicted(ctx, "01999999-9999-7999-8999-999999999999", reason)
	if err != nil || absent != nil {
		t.Fatalf("MarkErrorReportEvicted() on an absent row = %v, %v; want nil, nil", absent, err)
	}
}

func TestListErrorReportsAwaitingCollectionReturnsOnlyPendingRows(t *testing.T) {
	store := openInitializedStore(t)
	ctx := context.Background()
	pending := insertedReport()
	if err := store.InsertErrorReport(ctx, pending, "k", ""); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	available := insertedReport()
	if err := store.InsertErrorReport(ctx, available, "k", ""); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	if _, err := store.UpdateErrorReportPackage(ctx, available.ErrorReportID, errorreports.PackageStateAvailable, "", 1, nil); err != nil {
		t.Fatalf("UpdateErrorReportPackage(): %v", err)
	}
	records, err := store.ListErrorReportsAwaitingCollection(ctx)
	if err != nil {
		t.Fatalf("ListErrorReportsAwaitingCollection(): %v", err)
	}
	if len(records) != 1 || records[0].Report.ErrorReportID != pending.ErrorReportID {
		t.Fatalf("awaiting collection = %v, want only the pending row %s", recordIDs(records), pending.ErrorReportID)
	}
}

func TestListErrorReportsForEvictionReturnsOnlyRowsHoldingBytes(t *testing.T) {
	store := openInitializedStore(t)
	ctx := context.Background()
	available := insertedReport()
	if err := store.InsertErrorReport(ctx, available, "k", "/packages/"+available.ErrorReportID); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	if _, err := store.UpdateErrorReportPackage(ctx, available.ErrorReportID, errorreports.PackageStateAvailable, "", 4096, nil); err != nil {
		t.Fatalf("UpdateErrorReportPackage(): %v", err)
	}
	partial := insertedReport()
	if err := store.InsertErrorReport(ctx, partial, "k", "/packages/"+partial.ErrorReportID); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	if _, err := store.UpdateErrorReportPackage(ctx, partial.ErrorReportID, errorreports.PackageStatePartial, "stage 1 could not resolve a directory", 0, nil); err != nil {
		t.Fatalf("UpdateErrorReportPackage(): %v", err)
	}
	pending := insertedReport() // PENDING: not a candidate
	if err := store.InsertErrorReport(ctx, pending, "k", "/packages/"+pending.ErrorReportID); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	evicted := insertedReport() // EVICTED: the bytes are already gone
	if err := store.InsertErrorReport(ctx, evicted, "k", "/packages/"+evicted.ErrorReportID); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	if _, err := store.MarkErrorReportEvicted(ctx, evicted.ErrorReportID, "gone"); err != nil {
		t.Fatalf("MarkErrorReportEvicted(): %v", err)
	}
	noPath := insertedReport() // empty package path: holds no bytes anywhere
	if err := store.InsertErrorReport(ctx, noPath, "k", ""); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	if _, err := store.UpdateErrorReportPackage(ctx, noPath.ErrorReportID, errorreports.PackageStatePartial, "no directory", 0, nil); err != nil {
		t.Fatalf("UpdateErrorReportPackage(): %v", err)
	}

	records, err := store.ListErrorReportsForEviction(ctx)
	if err != nil {
		t.Fatalf("ListErrorReportsForEviction(): %v", err)
	}
	got := map[string]bool{}
	for _, record := range records {
		got[record.Report.ErrorReportID] = true
	}
	want := map[string]bool{available.ErrorReportID: true, partial.ErrorReportID: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("eviction candidates = %v, want only the bytes-holding rows %v", got, want)
	}
}

func TestLoadInferenceNodeIDReadsAndNothingElse(t *testing.T) {
	store := openInitializedStore(t)
	loaded, err := store.LoadInferenceNodeID(context.Background())
	if err != nil {
		t.Fatalf("LoadInferenceNodeID(): %v", err)
	}
	if loaded != testInferenceNodeID {
		t.Fatalf("LoadInferenceNodeID() = %q, want the initialized %q", loaded, testInferenceNodeID)
	}

	// A database with the table but no identity row reads as absent, so
	// the collector child can say so in its own words.
	identityAbsentPath := filepath.Join(t.TempDir(), "inference-node.sqlite")
	raw, err := sql.Open("sqlite", "file:"+identityAbsentPath)
	if err != nil {
		t.Fatalf("opening a raw database: %v", err)
	}
	if _, err := raw.ExecContext(context.Background(), `CREATE TABLE inference_node_identity (
		singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
		inference_node_id TEXT NOT NULL UNIQUE
	)`); err != nil {
		t.Fatalf("creating the identity table: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("closing the raw database: %v", err)
	}
	identityAbsent, err := state.Open(identityAbsentPath)
	if err != nil {
		t.Fatalf("state.Open(): %v", err)
	}
	defer func() { _ = identityAbsent.Close() }()
	absent, err := identityAbsent.LoadInferenceNodeID(context.Background())
	if err != nil {
		t.Fatalf("LoadInferenceNodeID() with no identity row: %v", err)
	}
	if absent != "" {
		t.Fatalf("LoadInferenceNodeID() = %q with no identity row, want empty", absent)
	}

	// A malformed identity row is refused with the row and the value named,
	// the way a strict UUID parse refuses it.
	malformedPath := filepath.Join(t.TempDir(), "inference-node.sqlite")
	rawMalformed, err := sql.Open("sqlite", "file:"+malformedPath)
	if err != nil {
		t.Fatalf("opening a raw database: %v", err)
	}
	if _, err := rawMalformed.ExecContext(context.Background(), `CREATE TABLE inference_node_identity (
		singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
		inference_node_id TEXT NOT NULL UNIQUE
	)`); err != nil {
		t.Fatalf("creating the identity table: %v", err)
	}
	if _, err := rawMalformed.ExecContext(context.Background(),
		"INSERT INTO inference_node_identity (singleton_key, inference_node_id) VALUES (1, 'not-a-uuid')",
	); err != nil {
		t.Fatalf("inserting a malformed identity: %v", err)
	}
	if err := rawMalformed.Close(); err != nil {
		t.Fatalf("closing the raw database: %v", err)
	}
	malformed, err := state.Open(malformedPath)
	if err != nil {
		t.Fatalf("state.Open(): %v", err)
	}
	defer func() { _ = malformed.Close() }()
	if _, err := malformed.LoadInferenceNodeID(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "not-a-uuid") {
		t.Fatalf("malformed identity error = %v, want the refusal naming the stored value", err)
	}
}

// The fixture: identity plus four error report rows, produced by an earlier
// release's own store methods (see the file comment). The committed dump is
// the pin; restore it from git history if it is corrupted.
const (
	fixtureInferenceNodeID = "5e4d3c2b-1a0f-4b9e-8c7d-6f5e4d3c2b1a"
	fixtureReportA         = "01a08b0e-b2c2-7414-a2c3-d9272e35c7b8" // PENDING, counted to 3
	fixtureReportB         = "01a08b0e-b2c3-79d9-bffa-16898c2191a3" // AVAILABLE
	fixtureReportC         = "01a08b0e-b2c4-78e6-bc14-5df5e09fbbeb" // EVICTED
	fixtureReportD         = "01a08b0e-b2c5-7ae2-87a3-9b089d061e3d" // PENDING, empty package path
	fixtureCoalescingKeyA  = "2ead0752c4608350bc2e2b92f3e8dbcc165da73013d23fffa8e57826c21c558e"
)

const earlierReleaseErrorReportsFixture = `BEGIN TRANSACTION;
CREATE TABLE error_reports (
                    error_report_id TEXT PRIMARY KEY,
                    occurred_at TEXT NOT NULL,
                    last_occurred_at TEXT NOT NULL,
                    occurrence_count INTEGER NOT NULL,
                    domain TEXT NOT NULL,
                    operation TEXT NOT NULL,
                    error_code TEXT NOT NULL,
                    error_message TEXT NOT NULL,
                    error_retryable INTEGER NOT NULL CHECK (error_retryable IN (0, 1)),
                    error_context TEXT NOT NULL,
                    exception_class_name TEXT NOT NULL,
                    source_file TEXT NOT NULL,
                    source_function TEXT NOT NULL,
                    source_line INTEGER NOT NULL,
                    involved_object_ids TEXT NOT NULL,
                    correlation_id TEXT NOT NULL,
                    coalescing_key TEXT NOT NULL,
                    package_state TEXT NOT NULL CHECK (
                        package_state IN ('PENDING', 'AVAILABLE', 'PARTIAL', 'EVICTED')
                    ),
                    package_state_reason TEXT NOT NULL,
                    package_path TEXT NOT NULL,
                    package_size_bytes INTEGER NOT NULL,
                    package_files TEXT NOT NULL,
                    event_sequence INTEGER NOT NULL
                );
INSERT INTO "error_reports" VALUES('01a08b0e-b2c2-7414-a2c3-d9272e35c7b8','2026-09-06T12:00:00.000000+00:00','2026-09-06T12:00:30.500000+00:00',3,'inference-services','reconcile inference service replica','container-exited','Container vllm exited with code 1',1,'{"inference_service_replica_id": "replica-fixture-1"}','docker.errors.APIError','lifecycle_manager/reconciliation/inference_service_replicas.py','_transition',812,'{"inference_service_replica_id": "replica-fixture-1", "inference_service_id": "svc-fixture-1"}','','2ead0752c4608350bc2e2b92f3e8dbcc165da73013d23fffa8e57826c21c558e','PENDING','','/var/lib/onprem-ai/error-reports/01a08b0e-b2c2-7414-a2c3-d9272e35c7b8',0,'[{"path": "containers/vllm.log", "byte_size": 2048, "description": "Last 5000 lines of container vllm"}, {"path": "manifest.json", "byte_size": 512, "description": "The error report itself, as protobuf JSON"}]',11);
INSERT INTO "error_reports" VALUES('01a08b0e-b2c3-79d9-bffa-16898c2191a3','2026-09-06T12:05:30.250000+00:00','2026-09-06T12:05:30.250000+00:00',1,'model-weights','reconcile model weight download','model-weight-download-failed','Download failed (httpx.ConnectError): connection refused',1,'{"model_weight_directory": "Qwen3-8B"}','','lifecycle_manager/reconciliation/model_weights.py','_download',560,'{"model_weight_directory": "Qwen3-8B"}','','0000000000000000000000000000000000000000000000000000000000000000','AVAILABLE','','/var/lib/onprem-ai/error-reports/01a08b0e-b2c3-79d9-bffa-16898c2191a3',4096,'[{"path": "manifest.json", "byte_size": 4096, "description": "The error report itself, as protobuf JSON"}]',0);
INSERT INTO "error_reports" VALUES('01a08b0e-b2c4-78e6-bc14-5df5e09fbbeb','2026-09-06T11:00:00.999999+00:00','2026-09-06T11:00:00.999999+00:00',1,'model-images','reconcile model image pull','model-image-pull-failed','Pull failed: manifest unknown',0,'{"model_image_id": "img-fixture-1"}','','lifecycle_manager/reconciliation/model_images.py','_pull',530,'{"model_image_id": "img-fixture-1"}','','1111111111111111111111111111111111111111111111111111111111111111','EVICTED','The error report package was deleted on this inference node because its total error report package size exceeded the cap of 2147483648 bytes. The error report itself is unchanged.','/var/lib/onprem-ai/error-reports/01a08b0e-b2c4-78e6-bc14-5df5e09fbbeb',0,'[]',0);
INSERT INTO "error_reports" VALUES('01a08b0e-b2c5-7ae2-87a3-9b089d061e3d','2026-09-06T12:30:00.123456+00:00','2026-09-06T12:30:00.123456+00:00',1,'inference-nodes','inference node process start','unclean-shutdown','This inference node did not shut down cleanly.',0,'{}','','lifecycle_manager/error_reports/start_marker.py','report_unclean_shutdown_if_marked',0,'{}','','2222222222222222222222222222222222222222222222222222222222222222','PENDING','','',0,'[]',0);
CREATE TABLE inference_node_identity (
                    singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
                    inference_node_id TEXT NOT NULL UNIQUE
                );
INSERT INTO "inference_node_identity" VALUES(1,'5e4d3c2b-1a0f-4b9e-8c7d-6f5e4d3c2b1a');
CREATE INDEX error_reports_coalescing_key_idx
                    ON error_reports (coalescing_key, last_occurred_at);
COMMIT;`

// materializeErrorReportsFixture replays the fixture dump into a fresh
// database file and returns its path.
func materializeErrorReportsFixture(t *testing.T) string {
	t.Helper()
	databasePath := filepath.Join(t.TempDir(), "inference-node.sqlite")
	db, err := sql.Open("sqlite", "file:"+databasePath)
	if err != nil {
		t.Fatalf("opening a fresh database for the fixture: %v", err)
	}
	// Nothing actionable remains: the fixture database is discarded with the test.
	defer func() { _ = db.Close() }()
	statement := ""
	executed := 0
	for _, line := range strings.Split(earlierReleaseErrorReportsFixture, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if statement != "" {
			statement += "\n"
		}
		statement += line
		if strings.HasSuffix(strings.TrimSpace(line), ";") {
			if _, err := db.ExecContext(context.Background(), statement); err != nil {
				t.Fatalf("replaying the fixture statement %q: %v", statement, err)
			}
			executed++
			statement = ""
		}
	}
	if statement != "" {
		t.Fatalf("the fixture dump ends with an incomplete statement: %q", statement)
	}
	if executed < 8 {
		t.Fatalf("the fixture dump replayed only %d statements", executed)
	}
	return databasePath
}

// TestGoContinuesEarlierReleaseErrorReports is the field-upgrade
// compatibility test: a database written by an earlier release's own store
// methods reads back field for field, the coalescing key the earlier
// release computed matches the one this node computes for the same inputs,
// and this node's writes on those rows continue them rather than replacing
// them.
func TestGoContinuesEarlierReleaseErrorReports(t *testing.T) {
	databasePath := materializeErrorReportsFixture(t)
	store, err := state.Open(databasePath)
	if err != nil {
		t.Fatalf("state.Open() on the earlier-release database: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	identity, err := store.LoadInferenceNodeID(ctx)
	if err != nil || identity != fixtureInferenceNodeID {
		t.Fatalf("LoadInferenceNodeID() = %q, %v; want the earlier-release identity", identity, err)
	}

	record, err := store.GetErrorReport(ctx, fixtureReportA)
	if err != nil {
		t.Fatalf("GetErrorReport() on an earlier-release row: %v", err)
	}
	if record == nil {
		t.Fatal("GetErrorReport() = nil for the earlier-release report A")
	}
	report := record.Report
	if report.OccurredAt.UTC().Format("2006-01-02T15:04:05.000000-07:00") != "2026-09-06T12:00:00.000000+00:00" {
		t.Fatalf("occurred_at = %v", report.OccurredAt)
	}
	if report.LastOccurredAt.UTC().Format("2006-01-02T15:04:05.000000-07:00") != "2026-09-06T12:00:30.500000+00:00" {
		t.Fatalf("last_occurred_at = %v, want the two recorded repeats' newest", report.LastOccurredAt)
	}
	if report.OccurrenceCount != 3 {
		t.Fatalf("occurrence count = %d, want the two recorded repeats over the first", report.OccurrenceCount)
	}
	if report.Error.Code != "container-exited" || !report.Error.Retryable ||
		report.Error.Message != "Container vllm exited with code 1" {
		t.Fatalf("error detail = %+v", report.Error)
	}
	if !reflect.DeepEqual(report.Error.Context, map[string]string{"inference_service_replica_id": "replica-fixture-1"}) {
		t.Fatalf("error context = %#v", report.Error.Context)
	}
	if !reflect.DeepEqual(report.InvolvedObjectIDs, map[string]string{
		"inference_service_replica_id": "replica-fixture-1",
		"inference_service_id":         "svc-fixture-1",
	}) {
		t.Fatalf("involved ids = %#v", report.InvolvedObjectIDs)
	}
	if !reflect.DeepEqual(report.PackageFiles, []errorreports.PackageFile{
		{Path: "containers/vllm.log", ByteSize: 2048, Description: "Last 5000 lines of container vllm"},
		{Path: "manifest.json", ByteSize: 512, Description: "The error report itself, as protobuf JSON"},
	}) {
		t.Fatalf("package files = %#v", report.PackageFiles)
	}
	if report.EventSequence != 11 || report.PackageState != errorreports.PackageStatePending {
		t.Fatalf("event sequence / package state = %d / %q", report.EventSequence, report.PackageState)
	}
	if record.PackagePath != "/var/lib/onprem-ai/error-reports/"+fixtureReportA {
		t.Fatalf("package path = %q", record.PackagePath)
	}

	// The coalescing key the earlier release computed for these inputs is the
	// one this node computes: the cross-release digest the whole coalescing
	// rule stands on.
	computedKey := errorreports.CoalescingKey(
		"inference-services",
		"reconcile inference service replica",
		"container-exited",
		"docker.errors.APIError",
		"lifecycle_manager/reconciliation/inference_service_replicas.py",
		812,
		map[string]string{"inference_service_replica_id": "replica-fixture-1", "inference_service_id": "svc-fixture-1"},
	)
	if computedKey != fixtureCoalescingKeyA {
		t.Fatalf("the computed coalescing key %q != the earlier-release row's %q", computedKey, fixtureCoalescingKeyA)
	}
	if record.CoalescingKey != fixtureCoalescingKeyA {
		t.Fatalf("the row's coalescing key = %q, want the fixture's", record.CoalescingKey)
	}

	// The coalescable lookup over earlier-release rows finds report A inside
	// its window, using this node's own key computation and a UTC-normalized
	// bound.
	found, err := store.FindCoalescableErrorReport(
		ctx, computedKey, time.Date(2026, 9, 6, 13, 59, 30, 500000000, time.FixedZone("test", 2*60*60)),
	)
	if err != nil || found == nil || found.Report.ErrorReportID != fixtureReportA {
		t.Fatalf("FindCoalescableErrorReport() = %v, %v; want the earlier-release report A", found, err)
	}

	// Newest first: the ids are UUIDv7, so the listing is id-descending.
	listed, err := store.ListErrorReports(ctx, 0)
	if err != nil {
		t.Fatalf("ListErrorReports(): %v", err)
	}
	wantOrder := []string{fixtureReportD, fixtureReportC, fixtureReportB, fixtureReportA}
	if !reflect.DeepEqual(recordIDs(listed), wantOrder) {
		t.Fatalf("listing order = %v, want newest first %v", recordIDs(listed), wantOrder)
	}

	// Only the PENDING rows await collection, oldest first.
	awaiting, err := store.ListErrorReportsAwaitingCollection(ctx)
	if err != nil {
		t.Fatalf("ListErrorReportsAwaitingCollection(): %v", err)
	}
	if !reflect.DeepEqual(recordIDs(awaiting), []string{fixtureReportA, fixtureReportD}) {
		t.Fatalf("awaiting collection = %v, want the PENDING rows A and D", recordIDs(awaiting))
	}

	// Only the bytes-holding row is an eviction candidate: B is AVAILABLE with
	// a package path; A is PENDING, C is EVICTED, D holds no path.
	candidates, err := store.ListErrorReportsForEviction(ctx)
	if err != nil {
		t.Fatalf("ListErrorReportsForEviction(): %v", err)
	}
	if !reflect.DeepEqual(recordIDs(candidates), []string{fixtureReportB}) {
		t.Fatalf("eviction candidates = %v, want only B", recordIDs(candidates))
	}

	// The EVICTED row the earlier release wrote reads back with its reason, zero size
	// and empty file list.
	evicted, err := store.GetErrorReport(ctx, fixtureReportC)
	if err != nil || evicted == nil {
		t.Fatalf("GetErrorReport(C) = %v, %v", evicted, err)
	}
	if evicted.Report.PackageState != errorreports.PackageStateEvicted ||
		evicted.Report.PackageSizeBytes != 0 || len(evicted.Report.PackageFiles) != 0 ||
		!strings.HasPrefix(evicted.Report.PackageStateReason,
			"The error report package was deleted on this inference node because") {
		t.Fatalf("the evicted row = %+v", evicted.Report)
	}

	// This node continues the earlier-release rows: a counted repeat, a package state
	// change, and an eviction, each handing back the row to resend.
	counted, err := store.RecordErrorReportOccurrence(
		ctx, fixtureReportA, time.Date(2026, 9, 6, 12, 1, 0, 0, time.UTC), nil,
	)
	if err != nil || counted == nil || counted.Report.OccurrenceCount != 4 {
		t.Fatalf("RecordErrorReportOccurrence() on an earlier-release row = %v, %v", counted, err)
	}
	madeAvailable, err := store.UpdateErrorReportPackage(
		ctx, fixtureReportD, errorreports.PackageStateAvailable, "", 128,
		[]errorreports.PackageFile{{Path: "manifest.json", ByteSize: 128, Description: "The error report itself, as protobuf JSON"}},
	)
	if err != nil || madeAvailable == nil ||
		madeAvailable.Report.PackageState != errorreports.PackageStateAvailable ||
		madeAvailable.Report.PackageSizeBytes != 128 {
		t.Fatalf("UpdateErrorReportPackage() on an earlier-release row = %v, %v", madeAvailable, err)
	}
	evictedByGo, err := store.MarkErrorReportEvicted(ctx, fixtureReportB, "evicted by the Go test")
	if err != nil || evictedByGo == nil ||
		evictedByGo.Report.PackageState != errorreports.PackageStateEvicted ||
		evictedByGo.Report.PackageSizeBytes != 0 {
		t.Fatalf("MarkErrorReportEvicted() on an earlier-release row = %v, %v", evictedByGo, err)
	}
}

// TestAppendErrorReportEventPayloadKindStaysInStepWithNodeEvents keeps the
// deliberately duplicated payload-kind constant in errorreports in step with
// the one nodeevents owns; see errorreports.PayloadKindErrorReport for why it
// is spelled twice. The test lives here because an in-package test in
// errorreports cannot import nodeevents (nodeevents imports this package,
// which imports errorreports), and this external test package imports all
// three without a cycle.
func TestAppendErrorReportEventPayloadKindStaysInStepWithNodeEvents(t *testing.T) {
	if errorreports.PayloadKindErrorReport != nodeevents.PayloadKindErrorReport {
		t.Fatalf(
			"errorreports' payload kind %q and nodeevents' %q have drifted; they name one concept",
			errorreports.PayloadKindErrorReport, nodeevents.PayloadKindErrorReport,
		)
	}
}

// TestAppendErrorReportEventThroughTheRealOutbox appends an error report
// through the wrapper onto the real outbox over this store, and reads it back
// through the outbox's own replay: the payload branch, the stamped sequence,
// and the append-only resend rule.
func TestAppendErrorReportEventThroughTheRealOutbox(t *testing.T) {
	store := openInitializedStore(t)
	ctx := context.Background()
	outbox := nodeevents.New(store, testInferenceNodeID, nil)
	report := insertedReport()

	first, err := errorreports.AppendErrorReportEvent(ctx, outbox, report, 9)
	if err != nil {
		t.Fatalf("AppendErrorReportEvent(): %v", err)
	}
	if first != 1 {
		t.Fatalf("the first append took sequence %d, want 1", first)
	}
	// A resend of the same report id is a new row with a new sequence.
	second, err := errorreports.AppendErrorReportEvent(ctx, outbox, report, 9)
	if err != nil {
		t.Fatalf("AppendErrorReportEvent() resend: %v", err)
	}
	if second != 2 {
		t.Fatalf("the resend took sequence %d, want 2", second)
	}
	events := deliverErrorReportEventsAbove(t, outbox, 2)
	if len(events) != 2 {
		t.Fatalf("the outbox holds %d events, want the two appends", len(events))
	}
	for index, event := range events {
		message := event.GetErrorReport()
		if message == nil {
			t.Fatalf("event %d is not on the error-report branch: %v", index, event.GetPayload())
		}
		if message.GetEventSequence() != uint64(index+1) {
			t.Fatalf("event %d carries sequence %d, want %d", index, message.GetEventSequence(), index+1)
		}
		if message.GetErrorReportId() != report.ErrorReportID {
			t.Fatalf("event %d is the wrong report: %s", index, message.GetErrorReportId())
		}
		if message.GetInferenceNodeId() != testInferenceNodeID {
			t.Fatalf("event %d carries inference node id %q", index, message.GetInferenceNodeId())
		}
		if event.GetObservedStateRevision() != 9 {
			t.Fatalf("event %d carries observed revision %d, want 9", index, event.GetObservedStateRevision())
		}
		if _, err := uuid.Parse(event.GetEventId()); err != nil {
			t.Fatalf("event %d has a malformed event id %q: %v", index, event.GetEventId(), err)
		}
	}
}
