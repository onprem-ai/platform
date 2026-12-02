// The eviction port's tests over a
// real SQLite store: oldest-first until under the cap, the resend with state
// and reason, under-cap deletes nothing, undeletable reported not silently
// kept, no package path means no candidate, and an outside-directory path
// refused.
//
// This file is an external test package because it exercises eviction
// against the real *state.Store, which imports this package for the row
// models; the toolchain refuses that import from an internal test variant.
package errorreports_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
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

const evictionInferenceNodeID = "f1ff3c16-cd5b-460d-8816-e3cb9a15a18b"

// recordingLogHandler captures the messages the free eviction functions
// log through the process's default logger.
type recordingLogHandler struct {
	mu       sync.Mutex
	messages []string
}

func (h *recordingLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingLogHandler) Handle(_ context.Context, record slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.messages = append(h.messages, record.Message)
	return nil
}

func (h *recordingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingLogHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordingLogHandler) text() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.messages, "\n")
}

// captureDefaultLog replaces the process's default logger for one test and
// returns the recorder reading everything logged through it.
func captureDefaultLog(t *testing.T) *recordingLogHandler {
	t.Helper()
	recorder := &recordingLogHandler{}
	previous := slog.Default()
	slog.SetDefault(slog.New(recorder))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return recorder
}

func openEvictionStore(t *testing.T) *state.Store {
	t.Helper()
	databasePath := filepath.Join(t.TempDir(), "inference-node.sqlite")
	store, err := state.Open(databasePath)
	if err != nil {
		t.Fatalf("state.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), evictionInferenceNodeID, nil); err != nil {
		t.Fatalf("store.Initialize(): %v", err)
	}
	return store
}

// seedPackageRow writes one AVAILABLE row with a real package directory
// under packageDirectory, the way a seed followed by a collector leaves it.
func seedPackageRow(
	t *testing.T, store *state.Store, packageDirectory string, sizeBytes int64, packageState errorreports.PackageState,
) string {
	t.Helper()
	errorReportID := errorreports.NewErrorReportID()
	packagePath := filepath.Join(packageDirectory, errorReportID)
	if err := os.MkdirAll(packagePath, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", packagePath, err)
	}
	if err := os.WriteFile(filepath.Join(packagePath, "filler.bin"),
		make([]byte, sizeBytes), 0o644); err != nil {
		t.Fatalf("writing the filler: %v", err)
	}
	occurredAt := time.Now().UTC()
	report := errorreports.Report{
		ErrorReportID:   errorReportID,
		OccurredAt:      occurredAt,
		InferenceNodeID: evictionInferenceNodeID,
		Domain:          errorreports.DomainInferenceServices,
		Operation:       "reconcile inference service replica",
		Error: errorreports.ErrorDetail{
			Code: "container-exited", Message: "exit 1", Retryable: true, Context: map[string]string{},
		},
		InvolvedObjectIDs: map[string]string{"inference_service_replica_id": "r-1"},
		OccurrenceCount:   1,
		LastOccurredAt:    occurredAt,
		PackageState:      errorreports.PackageStatePending,
	}
	if err := store.InsertErrorReport(context.Background(), report,
		errorreports.CoalescingKey(
			report.Domain, report.Operation, report.Error.Code, report.ExceptionClassName,
			report.SourceFile, report.SourceLine, report.InvolvedObjectIDs,
		), packagePath); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	if _, err := store.UpdateErrorReportPackage(context.Background(), errorReportID,
		packageState, "", sizeBytes, nil); err != nil {
		t.Fatalf("UpdateErrorReportPackage(): %v", err)
	}
	return errorReportID
}

func TestUnevictablePackagePathReasonAppliesTheFourRules(t *testing.T) {
	packageDirectory := "/data/error-reports"
	anID := "0192f0d0-0000-7000-8000-000000000001"
	cases := []struct {
		name        string
		packagePath string
		directory   string
		wantRefusal string
	}{
		{
			name:        "no package path at all",
			packagePath: "",
			wantRefusal: "this inference node never resolved an error report package path for it",
		},
		{
			name:        "a relative path",
			packagePath: "error-reports/" + anID,
			wantRefusal: "its error report package path 'error-reports/" + anID + "' is not absolute",
		},
		{
			name:        "a last component that is not an error report id",
			packagePath: packageDirectory + "/not-a-uuid",
			wantRefusal: "the last component of its error report package path '" + packageDirectory + "/not-a-uuid' is not an error report id (",
		},
		{
			name:        "a nested subdirectory of the package directory",
			packagePath: packageDirectory + "/a/" + anID,
			wantRefusal: "does not lie in this inference node's error report package directory",
		},
		{
			name:        "another directory on this host",
			packagePath: "/elsewhere/" + anID,
			directory:   packageDirectory,
			wantRefusal: "does not lie in this inference node's error report package directory '" + packageDirectory + "'",
		},
		{
			name:        "a traversal that resolves into the package directory",
			packagePath: packageDirectory + "/" + anID + "/../" + anID,
			wantRefusal: "does not lie in this inference node's error report package directory",
		},
		{
			name:        "a package directory with a trailing slash",
			packagePath: packageDirectory + "/" + anID,
			directory:   packageDirectory + "/",
			wantRefusal: "",
		},
		{
			name:        "the package directory itself",
			packagePath: packageDirectory,
			wantRefusal: "is not an error report id (",
		},
	}
	for _, testCase := range cases {
		directory := testCase.directory
		if directory == "" {
			directory = packageDirectory
		}
		refusal := errorreports.UnevictablePackagePathReason(testCase.packagePath, directory)
		if testCase.wantRefusal == "" {
			if refusal != "" {
				t.Errorf("%s: refusal = %q, want none", testCase.name, refusal)
			}
			continue
		}
		if !strings.Contains(refusal, testCase.wantRefusal) {
			t.Errorf("%s: refusal = %q, want it to contain %q", testCase.name, refusal, testCase.wantRefusal)
		}
	}
}

func TestEvictionDeletesTheOldestPackagesUntilTheTotalIsUnderTheCap(t *testing.T) {
	store := openEvictionStore(t)
	packageDirectory := filepath.Join(t.TempDir(), "error-reports")
	if err := os.MkdirAll(packageDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for index := 0; index < 4; index++ {
		ids = append(ids, seedPackageRow(t, store, packageDirectory, 1000, errorreports.PackageStateAvailable))
	}

	evicted, err := errorreports.EvictErrorReportPackages(
		context.Background(), store, nil, packageDirectory, 2500, 0,
	)
	if err != nil {
		t.Fatalf("EvictErrorReportPackages(): %v", err)
	}

	if strings.Join(evicted, ",") != strings.Join(ids[:2], ",") {
		t.Fatalf("evicted = %v, want the two oldest %v", evicted, ids[:2])
	}
	for _, errorReportID := range ids[:2] {
		row, err := store.GetErrorReport(context.Background(), errorReportID)
		if err != nil || row == nil {
			t.Fatalf("GetErrorReport(%s): %v, %v", errorReportID, row, err)
		}
		if row.PackageState() != errorreports.PackageStateEvicted {
			t.Fatalf("the evicted row's state = %q, want EVICTED", row.PackageState())
		}
		if !strings.Contains(row.PackageStateReason(), "cap of 2500 bytes") {
			t.Fatalf("the evicted row's reason = %q, want the cap reason", row.PackageStateReason())
		}
		if !strings.Contains(row.PackageStateReason(), "The error report itself is unchanged.") {
			t.Fatalf("the evicted row's reason = %q, want the exact sentence's tail", row.PackageStateReason())
		}
		if _, err := os.Stat(filepath.Join(packageDirectory, errorReportID)); !os.IsNotExist(err) {
			t.Fatalf("the evicted package directory of %s is still there", errorReportID)
		}
	}
	for _, errorReportID := range ids[2:] {
		row, err := store.GetErrorReport(context.Background(), errorReportID)
		if err != nil || row == nil {
			t.Fatalf("GetErrorReport(%s): %v, %v", errorReportID, row, err)
		}
		if row.PackageState() != errorreports.PackageStateAvailable {
			t.Fatalf("the kept row's state = %q, want AVAILABLE", row.PackageState())
		}
	}
}

func TestAnEvictedErrorReportIsResentWithItsStateAndReason(t *testing.T) {
	// Send 4 of up to 4: the control plane learns the package is gone before
	// an operator asks for it, rather than by a failed retrieval.
	store := openEvictionStore(t)
	outbox := nodeevents.New(store, evictionInferenceNodeID, nil)
	packageDirectory := filepath.Join(t.TempDir(), "error-reports")
	errorReportID := seedPackageRow(t, store, packageDirectory, 5000, errorreports.PackageStateAvailable)

	evicted, err := errorreports.EvictErrorReportPackages(
		context.Background(), store, outbox, packageDirectory, 10, 7,
	)
	if err != nil {
		t.Fatalf("EvictErrorReportPackages(): %v", err)
	}
	if len(evicted) != 1 || evicted[0] != errorReportID {
		t.Fatalf("evicted = %v, want [%s]", evicted, errorReportID)
	}

	// The resent event is read back through one delivery connection — the
	// production surface the management stream wires — which is cancelled
	// once the expected event has been put on the wire.
	delivered := make(chan *platformv1.NodeEvent, 1)
	deliveryDone := make(chan struct{})
	deliveryCtx, cancelDelivery := context.WithCancel(context.Background())
	defer cancelDelivery()
	go func() {
		defer close(deliveryDone)
		outbox.DeliverEvents(deliveryCtx, nodeevents.Cursors{}, func(_ context.Context, event *platformv1.NodeEvent) error {
			select {
			case delivered <- event:
			default:
			}
			return nil
		}, nodeevents.DeliveryHooks{RetryDelay: 10 * time.Millisecond})
	}()
	var events []*platformv1.NodeEvent
	select {
	case event := <-delivered:
		events = append(events, event)
	case <-time.After(5 * time.Second):
		t.Fatal("the delivery connection sent no event, want the resend")
	}
	cancelDelivery()
	<-deliveryDone
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1 (the resend)", len(events))
	}
	message := events[0].GetErrorReport()
	if message.GetErrorReportId() != errorReportID {
		t.Fatalf("the resent error report = %q, want %q", message.GetErrorReportId(), errorReportID)
	}
	if message.GetPackageState() != platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_EVICTED {
		t.Fatalf("the resent package state = %v, want EVICTED", message.GetPackageState())
	}
	if !strings.Contains(message.GetPackageStateReason(), "cap") {
		t.Fatalf("the resent reason = %q, want the cap reason", message.GetPackageStateReason())
	}
	if message.GetPackageSizeBytes() != 0 {
		t.Fatalf("the resent size = %d, want 0 (the bytes are gone)", message.GetPackageSizeBytes())
	}
	if len(message.GetPackageFiles()) != 0 {
		t.Fatalf("the resent package files = %v, want none", message.GetPackageFiles())
	}
	if message.GetInferenceNodeId() != evictionInferenceNodeID {
		t.Fatalf("the resend carries inference_node_id %q, want %q (the row does not persist it)",
			message.GetInferenceNodeId(), evictionInferenceNodeID)
	}
}

func TestEvictionUnderTheCapDeletesNothing(t *testing.T) {
	store := openEvictionStore(t)
	packageDirectory := filepath.Join(t.TempDir(), "error-reports")
	errorReportID := seedPackageRow(t, store, packageDirectory, 10, errorreports.PackageStateAvailable)

	evicted, err := errorreports.EvictErrorReportPackages(
		context.Background(), store, nil, packageDirectory,
		errorreports.DefaultPackageCapBytes, 0,
	)
	if err != nil {
		t.Fatalf("EvictErrorReportPackages(): %v", err)
	}
	if len(evicted) != 0 {
		t.Fatalf("evicted = %v, want nothing (under the cap)", evicted)
	}
	if _, err := os.Stat(filepath.Join(packageDirectory, errorReportID)); err != nil {
		t.Fatalf("the package was deleted under the cap: %v", err)
	}
}

func TestAPackageDirectoryThatCannotBeDeletedIsReportedNotSilentlyKept(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root deletes a read-only directory, so the deletion would not fail")
	}
	recorder := captureDefaultLog(t)
	store := openEvictionStore(t)
	packageDirectory := filepath.Join(t.TempDir(), "error-reports")
	errorReportID := seedPackageRow(t, store, packageDirectory, 5000, errorreports.PackageStateAvailable)
	// A read-only package directory: the recursive delete cannot unlink what
	// is inside it.
	if err := os.Chmod(filepath.Join(packageDirectory, errorReportID), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(packageDirectory, errorReportID), 0o700)
	})

	evicted, err := errorreports.EvictErrorReportPackages(
		context.Background(), store, nil, packageDirectory, 10, 0,
	)
	if err != nil {
		t.Fatalf("EvictErrorReportPackages(): %v", err)
	}

	if len(evicted) != 0 {
		t.Fatalf("evicted = %v, want nothing (the deletion failed)", evicted)
	}
	if !strings.Contains(recorder.text(), "Could not delete the error report package of "+errorReportID) {
		t.Fatalf("the deletion failure was not logged in full:\n%s", recorder.text())
	}
	if !strings.Contains(recorder.text(), "it still counts against the cap") {
		t.Fatalf("the log does not say the package still counts:\n%s", recorder.text())
	}
	row, err := store.GetErrorReport(context.Background(), errorReportID)
	if err != nil || row == nil {
		t.Fatalf("GetErrorReport(): %v, %v", row, err)
	}
	if row.PackageState() != errorreports.PackageStateAvailable {
		t.Fatalf("the undeleted row's state = %q, want AVAILABLE (left as it was)", row.PackageState())
	}
}

func TestEvictionDeletesNothingForARowWithNoPackagePath(t *testing.T) {
	// A PARTIAL row whose package_path is empty must never reach the
	// recursive delete: an unguarded one would delete the working directory
	// of whichever process ran eviction. The sentinel is what that would
	// cost.
	recorder := captureDefaultLog(t)
	store := openEvictionStore(t)
	workingDirectory := filepath.Join(t.TempDir(), "working-directory")
	if err := os.MkdirAll(workingDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(workingDirectory, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("do not delete me"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A row with no package path: what a seed writes when its settings step
	// failed.
	occurredAt := time.Now().UTC()
	report := errorreports.Report{
		ErrorReportID:   errorreports.NewErrorReportID(),
		OccurredAt:      occurredAt,
		LastOccurredAt:  occurredAt,
		Domain:          errorreports.DomainInferenceServices,
		Operation:       "reconcile inference service replica",
		Error:           errorreports.ErrorDetail{Code: "container-exited", Message: "exit 1", Retryable: true},
		OccurrenceCount: 1,
		PackageState:    errorreports.PackageStatePartial,
	}
	if err := store.InsertErrorReport(context.Background(), report, "coalescing-key", ""); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	if _, err := store.UpdateErrorReportPackage(context.Background(), report.ErrorReportID,
		errorreports.PackageStatePartial, "the collector never ran", 5000, nil); err != nil {
		t.Fatalf("UpdateErrorReportPackage(): %v", err)
	}
	row, err := store.GetErrorReport(context.Background(), report.ErrorReportID)
	if err != nil || row == nil || row.PackagePath != "" {
		t.Fatalf("the row's package path = %q, %v, %v", row.PackagePath, row, err)
	}

	// The working directory is the process's, exactly the directory an
	// unguarded `Path("")` would delete.
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workingDirectory); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })

	evicted, err := errorreports.EvictErrorReportPackages(
		context.Background(), store, nil, filepath.Join(t.TempDir(), "error-reports"), 10, 0,
	)
	if err != nil {
		t.Fatalf("EvictErrorReportPackages(): %v", err)
	}

	if len(evicted) != 0 {
		t.Fatalf("evicted = %v, want nothing", evicted)
	}
	if text, err := os.ReadFile(sentinel); err != nil || string(text) != "do not delete me" {
		t.Fatalf("the sentinel was deleted: %v, %q", err, text)
	}
	if _, err := os.Stat(workingDirectory); err != nil {
		t.Fatalf("the working directory was deleted: %v", err)
	}
	// The store's own candidate filter is what keeps the row out; the log
	// has nothing to refuse because the row was never a candidate.
	if strings.Contains(recorder.text(), "was not deleted because") {
		t.Fatalf("an empty-path row reached the refusal path:\n%s", recorder.text())
	}
}

func TestEvictionRefusesAPackagePathOutsideThePackageDirectory(t *testing.T) {
	// A row pointing somewhere else on this host is reported, never deleted.
	recorder := captureDefaultLog(t)
	store := openEvictionStore(t)
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A row whose package_path names the elsewhere directory: inserted by
	// hand, because no seed of this node would write it.
	occurredAt := time.Now().UTC()
	foreignID := uuid.NewString()
	foreignPath := filepath.Join(elsewhere, foreignID)
	if err := os.MkdirAll(foreignPath, 0o755); err != nil {
		t.Fatal(err)
	}
	report := errorreports.Report{
		ErrorReportID:   foreignID,
		OccurredAt:      occurredAt,
		LastOccurredAt:  occurredAt,
		Domain:          errorreports.DomainInferenceServices,
		Operation:       "reconcile inference service replica",
		Error:           errorreports.ErrorDetail{Code: "container-exited", Message: "exit 1", Retryable: true},
		OccurrenceCount: 1,
		PackageState:    errorreports.PackageStateAvailable,
	}
	if err := store.InsertErrorReport(context.Background(), report, "coalescing-key", foreignPath); err != nil {
		t.Fatalf("InsertErrorReport(): %v", err)
	}
	if _, err := store.UpdateErrorReportPackage(context.Background(), foreignID,
		errorreports.PackageStateAvailable, "", 5000, nil); err != nil {
		t.Fatalf("UpdateErrorReportPackage(): %v", err)
	}

	evicted, err := errorreports.EvictErrorReportPackages(
		context.Background(), store, nil, filepath.Join(t.TempDir(), "error-reports"), 10, 0,
	)
	if err != nil {
		t.Fatalf("EvictErrorReportPackages(): %v", err)
	}

	if len(evicted) != 0 {
		t.Fatalf("evicted = %v, want nothing (the path is not ours to delete)", evicted)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "keep.txt")); err != nil {
		t.Fatalf("the outside-directory content was deleted: %v", err)
	}
	if !strings.Contains(recorder.text(), "error report package path") {
		t.Fatalf("the refusal was not logged with its reason:\n%s", recorder.text())
	}
	if !strings.Contains(recorder.text(), "it still counts against the cap") {
		t.Fatalf("the log does not say the row still counts:\n%s", recorder.text())
	}
}
