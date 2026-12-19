// The composition-root tests: the wiring constructed exactly the way
// main.go's runNode constructs it — rings installed over the node's own
// sink, the writer bound over the durable rows and the outbox with the
// collector launcher as its one collector start, the startup bookkeeping,
// the replica failure recorder, the telemetry ring feed, the attachment to
// a real management client, and the shutdown order — asserting each of
// those behaviors end to end.
//
// No control plane is deployed: the delivery tests run the real management
// client against the in-process fake control plane, and the transfer tests
// run it against a scripted management service and a real in-process
// ByteStream server on one address — the address the connection dialled is
// the address the transfer client uploads to, which is the point.
package main

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	bytestream "github.com/onprem-ai/platform/contracts/gen/go/google/bytestream"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/telemetry"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testedge"
)

// wiringTestSettings loads the node configuration the way runNode does,
// over a temporary data directory.
func wiringTestSettings(t *testing.T) config.Settings {
	t.Helper()
	dataDirectory := t.TempDir()
	t.Setenv("INFERENCE_NODE_DATA_DIRECTORY", dataDirectory)
	t.Setenv("INFERENCE_NODE_DATABASE_PATH", filepath.Join(dataDirectory, "inference-node.sqlite"))
	t.Setenv("BOOTSTRAP_CONTROL_PLANE_ADDRESSES", "127.0.0.1:1")
	settings, err := config.Load(os.Getenv)
	if err != nil {
		t.Fatalf("loading the test configuration: %v", err)
	}
	return settings
}

// wiredNode is the composition the way main.go builds it, without the
// pieces the error-report wiring does not touch (hardware, vmagent,
// reconcilers other than the recorder binding).
type wiredNode struct {
	wiring          *errorReportWiring
	store           *state.Store
	outbox          *nodeevents.Outbox
	inferenceNodeID string
	settings        config.Settings
}

// newWiredNode builds the composition: the rings installed over the node's
// own sink, the store and outbox, bindState (the writer, the launcher, the
// transfer client, the command handler), and the process writer installed.
// The teardown runs the composition's own shutdown and restores whatever
// logger the process had — the ring install is process-wide, so every test
// must undo it.
func newWiredNode(t *testing.T) *wiredNode {
	t.Helper()
	settings := wiringTestSettings(t)
	previousLogger := slog.Default()

	rings, logger, sink := installErrorReportRings()
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	ctx := context.Background()
	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		t.Fatalf("opening the node's database: %v", err)
	}
	inferenceNodeID, err := store.Initialize(ctx, "", settings.BootstrapControlPlaneAddresses)
	if err != nil {
		t.Fatalf("initializing the node's identity: %v", err)
	}
	// The node's membership from the fakes' shared test root: every
	// connection the composition opens is mutual TLS.
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authority.NodeIdentity(settings.InferenceNodeDataDirectory, inferenceNodeID); err != nil {
		t.Fatalf("writing the node identity: %v", err)
	}
	outbox := nodeevents.New(store, inferenceNodeID, logger)
	wiring := newErrorReportWiring(settings, logger, sink, rings)
	// The audit recorder over the same store the bookkeeping's unclean-
	// shutdown detection records through (nil would skip the row).
	wiring.bindState(store, outbox, inferenceNodeID, audit.NewRecorder(store),
		deploymentplans.NewStore(settings.InferenceNodeDataDirectory))
	t.Cleanup(func() {
		wiring.shutdown()
		_ = store.Close()
	})
	if errorreports.ErrorReportWriter() == nil {
		t.Fatal("bindState did not install the writer process-wide")
	}
	return &wiredNode{
		wiring:          wiring,
		store:           store,
		outbox:          outbox,
		inferenceNodeID: inferenceNodeID,
		settings:        settings,
	}
}

// writePackageOnDisk creates one error report's package directory with the
// files a completed package holds, and returns its path.
func writePackageOnDisk(t *testing.T, settings config.Settings, errorReportID string) string {
	t.Helper()
	packageDirectory := filepath.Join(settings.InferenceNodeDataDirectory, "error-reports", errorReportID)
	if err := os.MkdirAll(packageDirectory, 0o755); err != nil {
		t.Fatalf("creating the package directory: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(packageDirectory, "manifest.json"), []byte("{}"), 0o644); err != nil {
		t.Fatalf("writing the package's manifest: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(packageDirectory, "stack_trace.txt"), []byte("boom\n"), 0o644); err != nil {
		t.Fatalf("writing the package's stack trace: %v", err)
	}
	return packageDirectory
}

// insertErrorReportRow writes one error report row the way the seed does.
func insertErrorReportRow(
	t *testing.T,
	store *state.Store,
	errorReportID, packageDirectory string,
	packageState errorreports.PackageState,
) {
	t.Helper()
	report := errorreports.Report{
		ErrorReportID:   errorReportID,
		OccurredAt:      time.Now().UTC(),
		Domain:          errorreports.DomainInferenceServices,
		Operation:       "reconcile inference service replica",
		Error:           errorreports.ErrorDetail{Code: "container-exited", Message: "refused", Retryable: true},
		OccurrenceCount: 1,
		LastOccurredAt:  time.Now().UTC(),
		PackageState:    packageState,
	}
	if err := store.InsertErrorReport(context.Background(), report, "key-"+errorReportID, packageDirectory); err != nil {
		t.Fatalf("inserting the error report row: %v", err)
	}
}

// TestStartupBookkeepingRunsThePinnedOrder pins the startup bookkeeping
// order: the staged-transfer sweep, the interrupted-report sweep, the
// unclean-shutdown report of the previous process, and this run's start
// marker — in that order, every step guarded, the node's start never
// failing.
func TestStartupBookkeepingRunsThePinnedOrder(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()
	settings := node.settings

	// The previous run's leftovers: a staged transfer archive old enough
	// that no transfer can still own it, one report whose collector never
	// reported back, and a start marker from a process that died.
	staged := filepath.Join(settings.InferenceNodeDataDirectory, "error-reports", ".transfers", "file-transfer-old")
	if err := os.MkdirAll(staged, 0o755); err != nil {
		t.Fatalf("creating the staged transfer directory: %v", err)
	}
	stagedArchive := filepath.Join(staged, "package.zip")
	if err := os.WriteFile(stagedArchive, []byte("left over"), 0o644); err != nil {
		t.Fatalf("writing the staged archive: %v", err)
	}
	// Older than the 600-second fallback deadline, so the sweep owns it. The
	// sweep dates each entry in `.transfers` itself — the staging directory —
	// so the directory is what must look abandoned; the archive inside is
	// aged to the same past for the story it tells.
	staleTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stagedArchive, staleTime, staleTime); err != nil {
		t.Fatalf("aging the staged archive: %v", err)
	}
	if err := os.Chtimes(staged, staleTime, staleTime); err != nil {
		t.Fatalf("aging the staged transfer directory: %v", err)
	}
	// The previous run's leftovers: a staged transfer archive old enough
	// that no transfer can still own it, one report whose collector never
	// reported back, and a start marker from a process that died. The
	// interrupted report's id is a real UUIDv7 minted here, so it sorts by
	// mint time below everything this run writes after it — the ordering
	// `list` and this assertion both read.
	interruptedID := errorreports.NewErrorReportID()
	interruptedDirectory := writePackageOnDisk(t, settings, interruptedID)
	insertErrorReportRow(t, node.store, interruptedID, interruptedDirectory, errorreports.PackageStatePending)
	if err := errorreports.WriteStartMarker(
		settings.InferenceNodeDataDirectory, 4242, "boot-of-the-dead", "3.0.0-dead",
	); err != nil {
		t.Fatalf("writing the previous run's marker: %v", err)
	}

	node.wiring.startBookkeeping(ctx)

	// The staged archive is gone; the interrupted report is PARTIAL with
	// the interrupted-collection reason; the previous process's death is
	// one unclean-shutdown report; this run's marker names this process.
	if _, err := os.Stat(stagedArchive); !os.IsNotExist(err) {
		t.Fatalf("the staged archive is still there (stat error = %v), want it swept", err)
	}
	interrupted, err := node.store.GetErrorReport(ctx, interruptedID)
	if err != nil {
		t.Fatalf("reading the interrupted report back: %v", err)
	}
	if interrupted.PackageState() != errorreports.PackageStatePartial {
		t.Fatalf("the interrupted report's state = %q, want PARTIAL", interrupted.PackageState())
	}
	if interrupted.PackageStateReason() != errorreports.InterruptedCollectionReason {
		t.Fatalf("the interrupted report's reason = %q, want %q",
			interrupted.PackageStateReason(), errorreports.InterruptedCollectionReason)
	}
	rows, err := node.store.ListErrorReports(ctx, 10)
	if err != nil {
		t.Fatalf("listing the error reports: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("the rows after startup = %d, want 2 (the interrupted report and the unclean shutdown)", len(rows))
	}
	unclean := rows[0] // newest first: the unclean-shutdown report was written last
	if unclean.Report.Error.Code != errorreports.CodeUncleanShutdown {
		t.Fatalf("the newest report's code = %q, want unclean-shutdown", unclean.Report.Error.Code)
	}
	if unclean.Report.Domain != errorreports.DomainInferenceNodes {
		t.Fatalf("the unclean report's domain = %q, want inference-nodes", unclean.Report.Domain)
	}
	if unclean.Report.Error.Context["previous_process_id"] != "4242" {
		t.Fatalf("the unclean report's context = %v, want the dead process's pid", unclean.Report.Error.Context)
	}
	marker := errorreports.ReadStartMarker(settings.InferenceNodeDataDirectory)
	parsed, ok := marker.(*errorreports.StartMarker)
	if !ok {
		t.Fatalf("the start marker after startup = %T, want a fresh parsed marker", marker)
	}
	if parsed.PID != os.Getpid() {
		t.Fatalf("the fresh marker's pid = %d, want this process's %d", parsed.PID, os.Getpid())
	}
	// The interrupted report's PARTIAL state was resent on the outbox, so
	// the control plane's row follows this node's.
	events, err := node.store.ListNodeEventsAbove(ctx, nodeevents.PayloadKindErrorReport, 0)
	if err != nil {
		t.Fatalf("listing the outbox rows: %v", err)
	}
	sawPartialResend := false
	for _, row := range events {
		if row.PayloadKind != "error-report" {
			continue
		}
		nodeEvent := &platformv1.NodeEvent{}
		if err := proto.Unmarshal(row.Protobuf, nodeEvent); err != nil {
			t.Fatalf("decoding an outbox row: %v", err)
		}
		if nodeEvent.GetErrorReport().GetErrorReportId() != interruptedID {
			continue
		}
		if nodeEvent.GetErrorReport().GetPackageState() ==
			platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_PARTIAL {
			sawPartialResend = true
		}
	}
	if !sawPartialResend {
		t.Fatal("the interrupted report's PARTIAL state was not resent on the outbox")
	}
	// The detected unclean shutdown is one audit ledger record (the
	// node.unclean-shutdown-detected action of docs/architecture/audit-log.md): attributed to the detecting code, targeting
	// this node, naming the error report that carries the detail.
	auditRows, err := node.store.ListAuditRecords(ctx, audit.ListFilter{Action: audit.ActionNodeUncleanShutdownDetected})
	if err != nil {
		t.Fatalf("listing the audit records: %v", err)
	}
	if len(auditRows) != 1 {
		t.Fatalf("the unclean-shutdown audit records = %d, want 1", len(auditRows))
	}
	auditRecord := auditRows[0]
	if auditRecord.Trigger.Kind != audit.TriggerKindInternal ||
		auditRecord.Trigger.Function != audit.InternalUncleanShutdown {
		t.Fatalf("the detection's trigger = %+v, want the start-marker code's pointer", auditRecord.Trigger)
	}
	sawNodeTarget, sawReportTarget := false, false
	for _, target := range auditRecord.Targets {
		if target.Kind == audit.TargetKindInferenceNode {
			sawNodeTarget = true
		}
		if target.Kind == audit.TargetKindErrorReport && target.ID == unclean.Report.ErrorReportID {
			sawReportTarget = true
		}
	}
	if !sawNodeTarget || !sawReportTarget {
		t.Fatalf("the detection's targets = %v, want this node and the unclean-shutdown report", auditRecord.Targets)
	}
}

// TestAFailedStagedTransferSweepDoesNotSkipTheStartMarker pins the guard:
// a sweep that cannot even list the staged transfers is logged and the
// bookkeeping goes on — a package directory this service account cannot
// read must not cost the unclean-shutdown report or the marker.
func TestAFailedStagedTransferSweepDoesNotSkipTheStartMarker(t *testing.T) {
	node := newWiredNode(t)
	settings := node.settings
	// `.transfers` as a file: the sweep cannot list it, whatever the
	// account's permissions.
	transfersPath := filepath.Join(settings.InferenceNodeDataDirectory, "error-reports", ".transfers")
	if err := os.MkdirAll(filepath.Dir(transfersPath), 0o755); err != nil {
		t.Fatalf("creating the package directory: %v", err)
	}
	if err := os.WriteFile(transfersPath, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("blocking the staging directory: %v", err)
	}

	node.wiring.startBookkeeping(context.Background())

	if errorreports.ReadStartMarker(settings.InferenceNodeDataDirectory) == nil {
		t.Fatal("the start marker was not written after the staged-transfer sweep failed")
	}
}

// TestTheReplicaRecorderWritesOneReportNamingBothIdsAndCoalescesRepeats
// pins the wiring of the replica reconciler's failure seam: the
// reconciler's own failure detail is carried whole, the involved ids name
// the replica and its service, and the same failure repeating coalesces
// onto one report. That the FAILED event carries the returned id is the
// reconciler's own landed behavior (events_test.go pins it).
func TestTheReplicaRecorderWritesOneReportNamingBothIdsAndCoalescesRepeats(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()

	replicaID := "replica-1"
	serviceID := "service-1"
	if err := node.store.UpsertInferenceServiceReplica(ctx, state.InferenceServiceReplicaRow{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        serviceID,
		SpecFingerprint:           "fp",
		DesiredStateRevision:      7,
		Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING",
		CreatedAt:                 time.Now().UTC(),
		UpdatedAt:                 time.Now().UTC(),
	}, nil); err != nil {
		t.Fatalf("inserting the replica row: %v", err)
	}
	// Bind the recorder the way runNode binds it: through the reconciler's
	// construction literal, on a real reconciler. The assertions below
	// exercise the recorder itself.
	_ = reconciliation.NewReplicaReconciler(reconciliation.ReplicaReconcilerDependencies{
		ModelWeightsRoot:    func() string { return t.TempDir() },
		Logger:              node.wiring.logger,
		ErrorReportRecorder: node.wiring.replicaErrorReportRecorder(),
	})
	recorder := node.wiring.replicaErrorReportRecorder()

	failureContext := map[string]string{"inference_service_replica_id": replicaID}
	firstID := recorder("container-exited", "Container vllm exited with code 1", true, failureContext)
	if firstID == "" {
		t.Fatal("the recorder returned no error report id")
	}
	// Bind a second, genuinely different failure: a different replica
	// failing must be its own report — one replica crash-looping coalesces,
	// a daemon death failing several replicas gives several reports.
	secondReplica := "replica-2"
	if err := node.store.UpsertInferenceServiceReplica(ctx, state.InferenceServiceReplicaRow{
		InferenceServiceReplicaID: secondReplica,
		InferenceServiceID:        serviceID,
		SpecFingerprint:           "fp",
		DesiredStateRevision:      7,
		Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING",
		CreatedAt:                 time.Now().UTC(),
		UpdatedAt:                 time.Now().UTC(),
	}, nil); err != nil {
		t.Fatalf("inserting the second replica row: %v", err)
	}
	secondID := recorder("container-exited", "Container vllm exited with code 1", true,
		map[string]string{"inference_service_replica_id": secondReplica})
	node.wiring.writer.Drain(ctx, 0)

	rows, err := node.store.ListErrorReports(ctx, 10)
	if err != nil {
		t.Fatalf("listing the error reports: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("the rows = %d, want 2 (one per replica)", len(rows))
	}
	first := errorReportRowByID(t, rows, firstID)
	if first.Report.Domain != errorreports.DomainInferenceServices {
		t.Fatalf("the report's domain = %q, want inference-services", first.Report.Domain)
	}
	if first.Report.Operation != "reconcile inference service replica" {
		t.Fatalf("the report's operation = %q", first.Report.Operation)
	}
	if first.Report.Error.Code != "container-exited" ||
		first.Report.Error.Message != "Container vllm exited with code 1" ||
		!first.Report.Error.Retryable {
		t.Fatalf("the report's error = %+v, want the reconciler's own detail carried whole", first.Report.Error)
	}
	if first.Report.Error.Context["inference_service_replica_id"] != replicaID {
		t.Fatalf("the report's error context = %v, want the replica id", first.Report.Error.Context)
	}
	if first.Report.InvolvedObjectIDs["inference_service_replica_id"] != replicaID ||
		first.Report.InvolvedObjectIDs["inference_service_id"] != serviceID {
		t.Fatalf("the report's involved ids = %v, want the replica and its service", first.Report.InvolvedObjectIDs)
	}
	if first.Report.ExceptionClassName != "" {
		t.Fatalf("the report's exception class = %q, want empty (no exception was raised)", first.Report.ExceptionClassName)
	}
	if firstID == secondID {
		t.Fatal("two different replicas coalesced onto one report; only the same failure shape may")
	}

	// The same replica failing again coalesces: one report, counted.
	repeatID := recorder("container-exited", "Container vllm exited with code 1", true, failureContext)
	node.wiring.writer.Drain(ctx, 0)
	if repeatID != firstID {
		t.Fatalf("the repeat returned %q, want the coalesced report %q", repeatID, firstID)
	}
	rows, err = node.store.ListErrorReports(ctx, 10)
	if err != nil {
		t.Fatalf("listing the error reports after the repeat: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("the rows after the repeat = %d, want still 2 (the repeat coalesced)", len(rows))
	}
	if count := errorReportRowByID(t, rows, firstID).Report.OccurrenceCount; count != 2 {
		t.Fatalf("the coalesced report's occurrence count = %d, want 2", count)
	}
}

func errorReportRowByID(
	t *testing.T, rows []errorreports.LocalRecord, errorReportID string,
) errorreports.LocalRecord {
	t.Helper()
	for _, row := range rows {
		if row.Report.ErrorReportID == errorReportID {
			return row
		}
	}
	t.Fatalf("no error report row carries the id %s", errorReportID)
	return errorreports.LocalRecord{}
}

// TestTheWriterSettingsFollowTheDesiredStateInForce pins the settings
// source: the desired state in force decides where packages go, never the
// database, and a never-connected node still resolves the default.
func TestTheWriterSettingsFollowTheDesiredStateInForce(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()
	defaultDirectory := filepath.Join(node.settings.InferenceNodeDataDirectory, "error-reports")

	resolved, err := node.wiring.resolveSettings(ctx)
	if err != nil {
		t.Fatalf("resolving the settings with no desired state: %v", err)
	}
	if resolved.PackageDirectory != defaultDirectory {
		t.Fatalf("the default package directory = %q, want %q", resolved.PackageDirectory, defaultDirectory)
	}

	customDirectory := filepath.Join(node.settings.InferenceNodeDataDirectory, "elsewhere")
	node.wiring.setDesiredState(&platformv1.DesiredState{
		ErrorReports: &platformv1.ErrorReportSettings{
			PackageDirectory: customDirectory,
			PackageCapBytes:  1 << 20,
		},
	})
	resolved, err = node.wiring.resolveSettings(ctx)
	if err != nil {
		t.Fatalf("resolving the settings over the desired state: %v", err)
	}
	if resolved.PackageDirectory != customDirectory || resolved.PackageCapBytes != 1<<20 {
		t.Fatalf("the resolved settings = %+v, want the configured directory and cap", resolved)
	}

	// A relative configured directory is refused and logged, not resolved:
	// three processes read it and a relative path names a different
	// directory in each.
	node.wiring.setDesiredState(&platformv1.DesiredState{
		ErrorReports: &platformv1.ErrorReportSettings{PackageDirectory: "relative/path"},
	})
	resolved, err = node.wiring.resolveSettings(ctx)
	if err != nil {
		t.Fatalf("resolving the settings over a relative directory: %v", err)
	}
	if resolved.PackageDirectory != defaultDirectory {
		t.Fatalf("a relative configured directory resolved to %q, want the default", resolved.PackageDirectory)
	}
}

// TestTheTelemetryRingRecordsEverySampleBeforeItIsSent pins the telemetry
// feed: every telemetry message the node is about to send is recorded
// into the rings, so a package's metrics_history.prom holds the fifteen
// minutes before a failure.
func TestTheTelemetryRingRecordsEverySampleBeforeItIsSent(t *testing.T) {
	node := newWiredNode(t)
	metrics := telemetry.NewMetrics(node.inferenceNodeID)
	observer := node.wiring.telemetryObserver(metrics)

	observedAt := time.Now().UTC()
	sample := &platformv1.NodeTelemetry{
		InferenceNodeId:   node.inferenceNodeID,
		TelemetrySequence: 1,
		ObservedAt:        timestamppb.New(observedAt),
		Host: &platformv1.HostTelemetry{
			CpuUtilizationPercent: 12.5,
			MemoryTotalBytes:      1024,
			MemoryUsedBytes:       512,
		},
	}
	observer(sample)

	samples := node.wiring.rings.Telemetry.Samples(errorreports.CaptureWindowSeconds)
	if len(samples) != 1 {
		t.Fatalf("the telemetry ring holds %d samples, want 1", len(samples))
	}
	if samples[0].InferenceNodeID != node.inferenceNodeID ||
		samples[0].CPUUtilizationPercent != 12.5 || samples[0].MemoryTotalBytes != 1024 {
		t.Fatalf("the recorded sample = %+v, want the telemetry message's own fields", samples[0])
	}
	if !samples[0].ObservedAt.Equal(observedAt) {
		t.Fatalf("the recorded sample's observed_at = %v, want the message's %v",
			samples[0].ObservedAt, observedAt)
	}
}

// TestShutdownRunsThePinnedOrder pins the shutdown order: the writer's
// bounded drain, the start marker's removal, the process writer cleared,
// and the log ring uninstalled — in that order, on a shutdown path a test
// can drive deterministically.
func TestShutdownRunsThePinnedOrder(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()
	node.wiring.startBookkeeping(ctx)
	// One report still being written when the node stops: the drain is
	// what lets its row and its outbox event land.
	errorreports.RecordUnexpectedException(ctx, errors.New("the failure that stopped the node"),
		errorreports.Site{Domain: errorreports.DomainInferenceNodes, Operation: "node shutdown test"})

	node.wiring.shutdown()

	if errorreports.ErrorReportWriter() != nil {
		t.Fatal("the process writer is still installed after shutdown")
	}
	if errorreports.ReadStartMarker(node.settings.InferenceNodeDataDirectory) != nil {
		t.Fatal("the start marker survived shutdown; the next start would report an unclean shutdown that did not happen")
	}
	rows, err := node.store.ListErrorReports(ctx, 10)
	if err != nil {
		t.Fatalf("listing the error reports after shutdown: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("the rows after shutdown = %d, want the drained report", len(rows))
	}
	// The log ring is uninstalled: a line logged now lands on the sink the
	// node owns, not in the ring a future package would copy.
	slog.Default().Info("a line logged after the ring was uninstalled")
	for _, line := range node.wiring.rings.Log.Lines(errorreports.CaptureWindowSeconds) {
		if strings.Contains(line, "a line logged after the ring was uninstalled") {
			t.Fatal("a line logged after shutdown reached the uninstalled ring")
		}
	}
}

// TestReplayDeliversErrorReportsInOrderWhileDisconnected pins the outbox
// delivery through the composed client: error reports and replica events
// appended while no connection exists are delivered on the next connection,
// each stream in its own order, and a report appended while connected is
// delivered without waiting for a poll.
func TestReplayDeliversErrorReportsInOrderWhileDisconnected(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()
	fake, err := fakecontrolplane.Start("")
	if err != nil {
		t.Fatalf("starting the fake control plane: %v", err)
	}
	t.Cleanup(fake.Stop)
	// The node's endpoints point at the fake, the way a real node's do.
	if _, err := node.store.Initialize(ctx, "", []string{fake.Address()}); err != nil {
		t.Fatalf("re-pointing the endpoints at the fake: %v", err)
	}

	// While disconnected: one replica event, then one error report, on the
	// same durable outbox.
	replicaEvent := &platformv1.NodeEvent{
		EventId:               uuid.NewString(),
		ObservedStateRevision: 0,
		OccurredAt:            timestamppb.Now(),
		Payload: &platformv1.NodeEvent_InferenceServiceReplicaEvent{
			InferenceServiceReplicaEvent: &platformv1.InferenceServiceReplicaEvent{
				EventId:                   uuid.NewString(),
				InferenceServiceReplicaId: "replica-1",
				Kind:                      "phase-changed",
			},
		},
	}
	if _, err := node.outbox.Append(ctx, replicaEvent, nodeevents.PayloadKindReplicaEvent, time.Now().UTC()); err != nil {
		t.Fatalf("appending the replica event: %v", err)
	}
	recorder := node.wiring.replicaErrorReportRecorder()
	errorReportID := recorder("container-exited", "Container vllm exited with code 1", true,
		map[string]string{"inference_service_replica_id": "replica-1"})
	node.wiring.writer.Drain(ctx, 0)

	client := managementstream.New(managementstream.Settings{
		InferenceNodeID:         node.inferenceNodeID,
		DisplayName:             "wiring-test-node",
		BootID:                  "boot",
		Version:                 "3.1.0-test",
		ReconnectInitialSeconds: 0.02,
		ReconnectMaxSeconds:     0.1,
		SameEndpointRetryCount:  3,
		NodeIdentity:            nodeidentity.In(node.settings.InferenceNodeDataDirectory),
	}, node.store, node.outbox, node.wiring.logger)
	node.wiring.attachToClient(client, telemetry.NewMetrics(node.inferenceNodeID))
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	clientDone := make(chan error, 1)
	go func() { clientDone <- client.Run(runCtx) }()

	// The replica event and the error report (with its package-state
	// resend) travel on their own streams, each numbered from 1: the order
	// between two streams is not a guarantee, the order within each is.
	testwait.Eventually(t, func() bool {
		kinds := deliveredSequencesByKind(fake.ReceivedEvents())
		return len(kinds["inference_service_replica_event"]) >= 1 && len(kinds["error_report"]) >= 1
	}, "the replay to deliver the replica event and the error report")
	replayed := deliveredSequencesByKind(fake.ReceivedEvents())
	for kind, sequences := range replayed {
		if sequences[0] != 1 {
			t.Fatalf("the %s stream began at %d, want 1: %v", kind, sequences[0], replayed)
		}
		for index := 1; index < len(sequences); index++ {
			if sequences[index] <= sequences[index-1] {
				t.Fatalf("the %s stream delivered out of order: %v", kind, sequences)
			}
		}
	}
	reportsBefore := len(replayed["error_report"])

	// A report written while connected is delivered without polling: the
	// outbox's append signal wakes the delivery loop.
	secondID := recorder("container-exited", "Container vllm exited with code 1", true,
		map[string]string{"inference_service_replica_id": "replica-1"})
	if secondID != errorReportID {
		t.Fatalf("the repeat returned %q, want the coalesced %q", secondID, errorReportID)
	}
	node.wiring.writer.Drain(ctx, 0)
	testwait.Eventually(t, func() bool {
		return len(deliveredSequencesByKind(fake.ReceivedEvents())["error_report"]) > reportsBefore
	}, "the report written while connected to be delivered without polling")
}

// deliveredSequencesByKind groups the fake's received durable events by
// stream, in the order received.
func deliveredSequencesByKind(events []fakecontrolplane.RecordedEvent) map[string][]uint64 {
	grouped := map[string][]uint64{}
	for _, event := range events {
		grouped[event.PayloadKind] = append(grouped[event.PayloadKind], event.EventSequence)
	}
	return grouped
}

// scriptedManagementService is the management half of the combined server
// the transfer tests run against: it confirms the registration, plays a
// script of control-plane messages, records everything the node sends on
// the connection, and ends the stream once a condition the test names is
// true.
type scriptedManagementService struct {
	platformv1.UnimplementedInferenceManagementServiceServer
	mu       sync.Mutex
	script   []*platformv1.ControlPlaneMessage
	outbound []*platformv1.InferenceNodeMessage
	// outboundLatch is the gate-the-fake signal: one coalescing token per
	// message the service recorded, so a waiting test wakes on a message
	// actually landing instead of on a clock tick that hopes one did.
	outboundLatch chan struct{}
	// endOnce ends the stream when it returns true, polled bounded; nil
	// means the stream lives until the node ends it.
	endOnce func() bool
}

// latchOutbound records one wake token: called with the mutex held, right
// beside the append it announces.
func (s *scriptedManagementService) latchOutbound() {
	select {
	case s.outboundLatch <- struct{}{}:
	default:
	}
}

func (s *scriptedManagementService) Connect(
	stream platformv1.InferenceManagementService_ConnectServer,
) error {
	// The registration arrives first; the hello answers it.
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if err := stream.Send(&platformv1.ControlPlaneMessage{
		Payload: &platformv1.ControlPlaneMessage_Hello{
			Hello: &platformv1.ControlHello{
				InferenceNodeSessionId: "wiring-test-session",
				ControlPlaneVersion:    "4.4.0",
			},
		},
	}); err != nil {
		return err
	}
	s.mu.Lock()
	script := append([]*platformv1.ControlPlaneMessage(nil), s.script...)
	s.mu.Unlock()
	for _, message := range script {
		if err := stream.Send(message); err != nil {
			return err
		}
	}
	streamEnded := make(chan error, 1)
	go func() {
		for {
			message, err := stream.Recv()
			if err != nil {
				streamEnded <- err
				return
			}
			s.mu.Lock()
			s.latchOutbound()
			s.outbound = append(s.outbound, message)
			s.mu.Unlock()
		}
	}()
	if s.endOnce == nil {
		return <-streamEnded
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if s.endOnce() {
			return nil // the script ends the connection
		}
		select {
		case err := <-streamEnded:
			return err
		case <-time.After(5 * time.Millisecond):
		}
	}
	return nil
}

func (s *scriptedManagementService) completions() []*platformv1.FileTransferCompleted {
	s.mu.Lock()
	defer s.mu.Unlock()
	var completions []*platformv1.FileTransferCompleted
	for _, message := range s.outbound {
		if completed := message.GetFileTransferCompleted(); completed != nil {
			completions = append(completions, completed)
		}
	}
	return completions
}

// recordingByteStream is the ByteStream half of the combined server: it
// records every upload, and can hold a Write open so a test can end the
// connection — or stop the node — in the middle of one.
type recordingByteStream struct {
	bytestream.UnimplementedByteStreamServer
	mu               sync.Mutex
	uploads          map[string][]byte
	writeHold        time.Duration
	writesInProgress int
	inFlightSignal   chan struct{}
}

func newRecordingByteStream(writeHold time.Duration) *recordingByteStream {
	return &recordingByteStream{
		uploads:        map[string][]byte{},
		writeHold:      writeHold,
		inFlightSignal: make(chan struct{}),
	}
}

func (s *recordingByteStream) Write(stream bytestream.ByteStream_WriteServer) error {
	s.mu.Lock()
	s.writesInProgress++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.writesInProgress--
		s.mu.Unlock()
	}()
	if s.writeHold > 0 {
		// The hold is interruptible: a cancelled transfer ends the stream
		// context, and the handler returns without recording an upload.
		select {
		case <-time.After(s.writeHold):
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
	resourceName := ""
	var assembled []byte
	for {
		request, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if request.GetResourceName() != "" {
			resourceName = request.GetResourceName()
		}
		assembled = append(assembled, request.GetData()...)
	}
	s.mu.Lock()
	s.uploads[resourceName] = assembled
	s.mu.Unlock()
	return stream.SendAndClose(&bytestream.WriteResponse{CommittedSize: int64(len(assembled))})
}

func (s *recordingByteStream) QueryWriteStatus(
	context.Context, *bytestream.QueryWriteStatusRequest,
) (*bytestream.QueryWriteStatusResponse, error) {
	return &bytestream.QueryWriteStatusResponse{CommittedSize: 0}, nil
}

func (s *recordingByteStream) uploadBytes(resourceName string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	uploaded, ok := s.uploads[resourceName]
	return uploaded, ok
}

func (s *recordingByteStream) writesInFlight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writesInProgress
}

// combinedServer is one gRPC server carrying the scripted management
// service and the ByteStream service on one address — the address the
// node's connection dialled is the address its transfer client uploads to,
// which is the behavior under test.
type combinedServer struct {
	management *scriptedManagementService
	byteStream *recordingByteStream
	address    string
	server     *grpc.Server
	edge       *testedge.Edge
}

func startCombinedServer(t *testing.T, byteStream *recordingByteStream, endOnce func() bool) *combinedServer {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for the combined server: %v", err)
	}
	management := &scriptedManagementService{
		endOnce:       endOnce,
		outboundLatch: make(chan struct{}, 1),
	}
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	// The services behind the control-plane machine's inference port: plain
	// HTTP/2, both on one backend, and the test edge in front of it (the
	// edge proxy and the transport endpoint), so the address the node dials
	// is the edge's: what this test asserts is the address the transfers
	// dial.
	server := grpc.NewServer()
	platformv1.RegisterInferenceManagementServiceServer(server, management)
	bytestream.RegisterByteStreamServer(server, byteStream)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	serverCertificate, err := authority.ServerCertificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	endpointCertificate, err := authority.ServerCertificate(transport.TransportEndpointURI)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(authority.Certificate)
	edge, err := testedge.Start(testedge.Config{Certificate: serverCertificate,
		EndpointCertificate: endpointCertificate, ClientRoots: roots})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(edge.Close)
	edge.Route(testedge.PathManagement, listener.Addr().String(), true)
	edge.Route(testedge.PathByteStream, listener.Addr().String(), true)
	return &combinedServer{
		management: management,
		byteStream: byteStream,
		address:    edge.Address(),
		server:     server,
		edge:       edge,
	}
}

// runComposedClient starts the composed management client against the
// combined server's address, the way runNode runs it.
func runComposedClient(
	t *testing.T, node *wiredNode, address string,
) (client *managementstream.Client, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if _, err := node.store.Initialize(ctx, "", []string{address}); err != nil {
		t.Fatalf("pointing the endpoints at the combined server: %v", err)
	}
	client = managementstream.New(managementstream.Settings{
		InferenceNodeID:         node.inferenceNodeID,
		DisplayName:             "wiring-test-node",
		BootID:                  "boot",
		Version:                 "3.1.0-test",
		ReconnectInitialSeconds: 0.02,
		ReconnectMaxSeconds:     0.1,
		SameEndpointRetryCount:  3,
		NodeIdentity:            nodeidentity.In(node.settings.InferenceNodeDataDirectory),
	}, node.store, node.outbox, node.wiring.logger)
	node.wiring.attachToClient(client, telemetry.NewMetrics(node.inferenceNodeID))
	clientDone := make(chan error, 1)
	go func() { clientDone <- client.Run(ctx) }()
	return client, cancel, clientDone
}

func fileTransferRequestFor(
	node *wiredNode, errorReportID, fileTransferID string,
) *platformv1.ControlPlaneMessage {
	return &platformv1.ControlPlaneMessage{
		Payload: &platformv1.ControlPlaneMessage_FileTransferRequest{
			FileTransferRequest: &platformv1.FileTransferRequest{
				FileTransferId: fileTransferID,
				Direction:      platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE,
				ResourceName: fmt.Sprintf(
					"inference-nodes/%s/error-reports/%s/package.zip",
					node.inferenceNodeID, errorReportID),
			},
		},
	}
}

// TestARequestOnTheConnectionIsAnsweredWithThePackage pins the whole
// path: the control plane asks on the stream, the node uploads to the
// address that stream dialled, and the completion comes back on that
// connection's own outbound queue rather than the durable outbox.
func TestARequestOnTheConnectionIsAnsweredWithThePackage(t *testing.T) {
	node := newWiredNode(t)
	errorReportID := "0a1b2c3d-4e5f-7a8b-9c0d-1e2f3a4b5c10"
	packageDirectory := writePackageOnDisk(t, node.settings, errorReportID)
	insertErrorReportRow(t, node.store, errorReportID, packageDirectory, errorreports.PackageStateAvailable)

	byteStream := newRecordingByteStream(0)
	server := startCombinedServer(t, byteStream, nil)
	server.management.script = []*platformv1.ControlPlaneMessage{
		fileTransferRequestFor(node, errorReportID, "transfer-1"),
	}
	server.management.endOnce = func() bool { return len(server.management.completions()) >= 1 }

	_, _, _ = runComposedClient(t, node, server.address)

	testwait.Eventually(t, func() bool { return len(server.management.completions()) >= 1 },
		"the completion to come back on the connection")
	completion := server.management.completions()[0]
	if completion.GetFileTransferId() != "transfer-1" {
		t.Fatalf("the completion's transfer id = %q", completion.GetFileTransferId())
	}
	if completion.GetError() != nil {
		t.Fatalf("the completion carries an error: %s", completion.GetError().GetMessage())
	}
	if completion.GetByteSize() == 0 {
		t.Fatal("the completion's byte size = 0, want the package's")
	}
	if len(completion.GetSha256()) != 64 {
		t.Fatalf("the completion's sha256 = %q, want a digest", completion.GetSha256())
	}
	resourceName := fmt.Sprintf(
		"inference-nodes/%s/error-reports/%s/package.zip", node.inferenceNodeID, errorReportID)
	uploaded, ok := byteStream.uploadBytes(resourceName)
	if !ok {
		t.Fatalf("the control plane at %s received no upload of %s", server.address, resourceName)
	}
	if uint64(len(uploaded)) != completion.GetByteSize() {
		t.Fatalf("the upload = %d bytes, want the completion's %d", len(uploaded), completion.GetByteSize())
	}
}

// TestATransferStillRunningWhenTheConnectionEndsIsCancelled pins the
// cancellation: no completion is queued for it — the completion rides
// this connection and nothing else, and the control plane's deadline
// returns the row to available with the reason.
func TestATransferStillRunningWhenTheConnectionEndsIsCancelled(t *testing.T) {
	node := newWiredNode(t)
	errorReportID := "0a1b2c3d-4e5f-7a8b-9c0d-1e2f3a4b5c11"
	packageDirectory := writePackageOnDisk(t, node.settings, errorReportID)
	insertErrorReportRow(t, node.store, errorReportID, packageDirectory, errorreports.PackageStateAvailable)

	// The ByteStream server holds every Write for thirty seconds, so the
	// connection ends in the middle of the upload.
	byteStream := newRecordingByteStream(30 * time.Second)
	server := startCombinedServer(t, byteStream, nil)
	server.management.script = []*platformv1.ControlPlaneMessage{
		fileTransferRequestFor(node, errorReportID, "transfer-2"),
	}
	server.management.endOnce = func() bool { return byteStream.writesInFlight() > 0 }

	client, _, _ := runComposedClient(t, node, server.address)

	testwait.Eventually(t, func() bool { return byteStream.writesInFlight() > 0 },
		"the upload to be in flight when the connection ends")
	// The connection ended with the upload in flight: the transfer is
	// cancelled, nothing is completed, nothing is uploaded.
	testwait.Eventually(t, func() bool {
		return client.Status().Handshakes >= 2 // the reconnect cycle began
	}, "the connection to end and the reconnect cycle to begin")
	if completions := server.management.completions(); len(completions) != 0 {
		t.Fatalf("a cancelled transfer sent %d completion(s)", len(completions))
	}
	resourceName := fmt.Sprintf(
		"inference-nodes/%s/error-reports/%s/package.zip", node.inferenceNodeID, errorReportID)
	if _, ok := byteStream.uploadBytes(resourceName); ok {
		t.Fatal("a cancelled transfer completed its upload")
	}
	// The transfer client's in-flight map is empty again: the drain has
	// nothing left to wait for.
	if stillRunning := node.wiring.transferClient.Drain(context.Background(), 0); len(stillRunning) != 0 {
		t.Fatalf("the drain after the connection ended = %v, want nothing in flight", stillRunning)
	}
}

// TestStopLetsATransferFinishAndSendItsCompletion pins the ordered
// shutdown: it stops accepting and then drains while the stream is still
// up, so a package that finishes during the drain has a queue to answer
// on.
func TestStopLetsATransferFinishAndSendItsCompletion(t *testing.T) {
	node := newWiredNode(t)
	errorReportID := "0a1b2c3d-4e5f-7a8b-9c0d-1e2f3a4b5c12"
	packageDirectory := writePackageOnDisk(t, node.settings, errorReportID)
	insertErrorReportRow(t, node.store, errorReportID, packageDirectory, errorreports.PackageStateAvailable)

	// The upload takes a third of a second; the stream lives until the
	// node's stop ends it.
	byteStream := newRecordingByteStream(300 * time.Millisecond)
	server := startCombinedServer(t, byteStream, nil)
	server.management.script = []*platformv1.ControlPlaneMessage{
		fileTransferRequestFor(node, errorReportID, "transfer-3"),
	}
	server.management.endOnce = nil

	_, cancel, done := runComposedClient(t, node, server.address)
	testwait.Eventually(t, func() bool { return byteStream.writesInFlight() > 0 },
		"the inference node to begin writing the package")

	// The stopping signal: the client's ordered shutdown runs the drains
	// while the stream is still up, then ends the run.
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the client's run ended with an error: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the client's run did not end within 30 seconds of the stop")
	}
	// The completion of a transfer that finished during the drain goes out
	// on the stream the drain held open; the wait is bounded and its
	// failure message carries what actually happened.
	// The completion lands on the stream the drain held open — the wake is
	// the service's own outbound latch, so the fact is settled at each
	// wake; the deadline is the loud failure bound.
	completionDeadline := time.After(10 * time.Second)
	for len(server.management.completions()) < 1 {
		select {
		case <-server.management.outboundLatch:
		case <-completionDeadline:
			resourceName := fmt.Sprintf(
				"inference-nodes/%s/error-reports/%s/package.zip", node.inferenceNodeID, errorReportID)
			_, uploaded := byteStream.uploadBytes(resourceName)
			t.Fatalf("the transfer that finished during the drain did not send its completion: "+
				"uploaded=%t, still running=%v, writes in flight=%d",
				uploaded, node.wiring.transferClient.Drain(context.Background(), 0),
				byteStream.writesInFlight())
			return
		}
	}
	completion := server.management.completions()[0]
	if completion.GetError() != nil {
		t.Fatalf("the completion carries an error: %s", completion.GetError().GetMessage())
	}
	if completion.GetByteSize() == 0 {
		t.Fatal("the completion's byte size = 0, want the package's")
	}
}

// TestTheConnectionRingRecordsTheComposedConnection pins the rings' feed
// through the composed client: the connection events and a summary of
// every message both directions — payloads never recorded.
func TestTheConnectionRingRecordsTheComposedConnection(t *testing.T) {
	node := newWiredNode(t)
	errorReportID := "0a1b2c3d-4e5f-7a8b-9c0d-1e2f3a4b5c13"
	packageDirectory := writePackageOnDisk(t, node.settings, errorReportID)
	insertErrorReportRow(t, node.store, errorReportID, packageDirectory, errorreports.PackageStateAvailable)

	byteStream := newRecordingByteStream(0)
	server := startCombinedServer(t, byteStream, nil)
	server.management.script = []*platformv1.ControlPlaneMessage{
		fileTransferRequestFor(node, errorReportID, "transfer-4"),
	}
	server.management.endOnce = func() bool { return len(server.management.completions()) >= 1 }

	_, _, _ = runComposedClient(t, node, server.address)
	testwait.Eventually(t, func() bool { return len(server.management.completions()) >= 1 },
		"the transfer to complete")

	entries := node.wiring.rings.Connection.Entries(errorreports.CaptureWindowSeconds)
	var sawConnected, sawReceivedRequest, sawSentCompletion bool
	for _, entry := range entries {
		if strings.Contains(entry.Summary, "connected to "+server.address) {
			sawConnected = true
		}
		if strings.Contains(entry.Summary, "received file_transfer_request (") {
			sawReceivedRequest = true
		}
		if strings.Contains(entry.Summary, "sent file_transfer_completed (") {
			sawSentCompletion = true
		}
	}
	if !sawConnected || !sawReceivedRequest || !sawSentCompletion {
		var summaries []string
		for _, entry := range entries {
			summaries = append(summaries, entry.Summary)
		}
		t.Fatalf("the connection ring recorded %v, want the connect, the request and the completion", summaries)
	}
}

// runComposedClientAgainst starts the composed management client with the
// given control-plane endpoints, the way runComposedClient starts it with
// one.
func runComposedClientAgainst(
	t *testing.T, node *wiredNode, addresses ...string,
) (client *managementstream.Client, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if _, err := node.store.Initialize(ctx, "", addresses); err != nil {
		t.Fatalf("pointing the endpoints at the combined servers: %v", err)
	}
	client = managementstream.New(managementstream.Settings{
		InferenceNodeID:         node.inferenceNodeID,
		DisplayName:             "wiring-test-node",
		BootID:                  "boot",
		Version:                 "3.1.0-test",
		ReconnectInitialSeconds: 0.02,
		ReconnectMaxSeconds:     0.1,
		SameEndpointRetryCount:  3,
		NodeIdentity:            nodeidentity.In(node.settings.InferenceNodeDataDirectory),
	}, node.store, node.outbox, node.wiring.logger)
	node.wiring.attachToClient(client, telemetry.NewMetrics(node.inferenceNodeID))
	clientDone := make(chan error, 1)
	go func() { clientDone <- client.Run(ctx) }()
	return client, cancel, clientDone
}

// TestASecondConnectionSendsToTheAddressItDialled pins the failover rule:
// a node that failed over to another control-plane backend instance must
// upload to the instance
// holding its session — that is the instance that minted the transfer and
// staged the bytes. Whichever combined server the first connection landed
// on, the second connection's upload goes to the server that connection
// dialled, not to the dead one the first connection used.
func TestASecondConnectionSendsToTheAddressItDialled(t *testing.T) {
	node := newWiredNode(t)
	firstID := "0a1b2c3d-4e5f-7a8b-9c0d-1e2f3a4b5c14"
	secondID := "0a1b2c3d-4e5f-7a8b-9c0d-1e2f3a4b5c15"
	firstDir := writePackageOnDisk(t, node.settings, firstID)
	secondDir := writePackageOnDisk(t, node.settings, secondID)
	insertErrorReportRow(t, node.store, firstID, firstDir, errorreports.PackageStateAvailable)
	insertErrorReportRow(t, node.store, secondID, secondDir, errorreports.PackageStateAvailable)

	// Two combined servers, each asking for its own package on the
	// connection that reaches it, each ending its stream once the package
	// it asked for came back.
	first := startCombinedServer(t, newRecordingByteStream(0), nil)
	first.management.script = []*platformv1.ControlPlaneMessage{
		fileTransferRequestFor(node, firstID, "transfer-first"),
	}
	first.management.endOnce = func() bool { return len(first.management.completions()) >= 1 }
	second := startCombinedServer(t, newRecordingByteStream(0), nil)
	second.management.script = []*platformv1.ControlPlaneMessage{
		fileTransferRequestFor(node, secondID, "transfer-second"),
	}
	second.management.endOnce = func() bool { return len(second.management.completions()) >= 1 }

	_, cancel, _ := runComposedClientAgainst(t, node, first.address, second.address)
	defer cancel()

	// The first connection lands on one of the two servers and completes
	// its package there; that server then stops listening, so the node's
	// next connection cannot land on it again.
	firstToFinish, other := first, second
	testwait.Eventually(t, func() bool {
		return len(first.management.completions()) >= 1 || len(second.management.completions()) >= 1
	}, "the first connection to complete its transfer")
	if len(second.management.completions()) >= 1 && len(first.management.completions()) == 0 {
		firstToFinish, other = second, first
	}
	firstToFinish.edge.Close()
	firstToFinish.server.Stop()

	// The second connection dials the surviving server: its package is
	// uploaded there — the address that connection dialled — and the
	// completion for it comes back on that connection.
	testwait.Eventually(t, func() bool { return len(other.management.completions()) >= 1 },
		"the second connection to complete its transfer on the server it dialled")
	completion := other.management.completions()[0]
	if completion.GetError() != nil {
		t.Fatalf("the second connection's completion carries an error: %s",
			completion.GetError().GetMessage())
	}
	finishedResource := fmt.Sprintf(
		"inference-nodes/%s/error-reports/%s/package.zip", node.inferenceNodeID,
		map[*combinedServer]string{first: firstID, second: secondID}[firstToFinish])
	otherResource := fmt.Sprintf(
		"inference-nodes/%s/error-reports/%s/package.zip", node.inferenceNodeID,
		map[*combinedServer]string{first: firstID, second: secondID}[other])
	if _, ok := other.byteStream.uploadBytes(otherResource); !ok {
		t.Fatalf("the server at %s received no upload of %s; the transfer went somewhere else",
			other.address, otherResource)
	}
	if _, ok := other.byteStream.uploadBytes(finishedResource); ok {
		t.Fatalf("the server at %s received the upload of %s, which belongs to the dead server's transfer",
			other.address, finishedResource)
	}
	if _, ok := firstToFinish.byteStream.uploadBytes(otherResource); ok {
		t.Fatal("the second connection's package was uploaded to the first connection's server")
	}
}

// TestAMessageThisNodeCannotAcceptBecomesOneReportThroughTheBoundCapture
// pins the composition's capture binding: a control-plane message this
// node cannot accept ends the connection as
// before, and the failure becomes one "unexpected-exception" report whose
// operation names the connection and the payload — with the repeats a
// reconnecting control plane produces coalescing onto it.
func TestAMessageThisNodeCannotAcceptBecomesOneReportThroughTheBoundCapture(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()
	mismatched := &platformv1.ControlPlaneMessage{
		Payload: &platformv1.ControlPlaneMessage_DesiredState{
			DesiredState: &platformv1.DesiredState{
				InferenceNodeId:      "an-entirely-different-node",
				DesiredStateRevision: 9,
			},
		},
	}
	fake, err := fakecontrolplane.Start("",
		fakecontrolplane.WithMessagesAfterConfirmation(mismatched))
	if err != nil {
		t.Fatalf("starting the fake control plane: %v", err)
	}
	t.Cleanup(fake.Stop)
	if _, err := node.store.Initialize(ctx, "", []string{fake.Address()}); err != nil {
		t.Fatalf("re-pointing the endpoints at the fake: %v", err)
	}

	_, cancel, _ := runComposedClientAgainst(t, node, fake.Address())
	defer cancel()

	testwait.Eventually(t, func() bool {
		rows, listErr := node.store.ListErrorReports(ctx, 10)
		return listErr == nil && len(rows) >= 1
	}, "the unaccepted message to become one error report")
	node.wiring.writer.Drain(ctx, 0)

	rows, err := node.store.ListErrorReports(ctx, 10)
	if err != nil {
		t.Fatalf("listing the error reports: %v", err)
	}
	rows = withoutConnectionReports(rows)
	if len(rows) != 1 {
		t.Fatalf("the rows after the repeats = %d, want the one report the repeats coalesced onto", len(rows))
	}
	report := rows[0].Report
	if report.Domain != errorreports.DomainInferenceNodes {
		t.Fatalf("the report's domain = %q, want inference-nodes", report.Domain)
	}
	if report.Operation != "node connection to the control plane: desired_state" {
		t.Fatalf("the report's operation = %q, want the connection and the payload named", report.Operation)
	}
	if report.Error.Code != errorreports.CodeUnexpectedException {
		t.Fatalf("the report's code = %q, want unexpected-exception", report.Error.Code)
	}
	if !strings.Contains(report.Error.Message, "an-entirely-different-node") {
		t.Fatalf("the report's message = %q, want the handler's own reason carried whole", report.Error.Message)
	}
}

// withoutConnectionReports leaves out the reports of the node's connection
// to the control plane failing (one per streak of failures): a test's own
// setup may fail a first attempt, and that report is a fact of its own.
func withoutConnectionReports(rows []errorreports.LocalRecord) []errorreports.LocalRecord {
	var kept []errorreports.LocalRecord
	for _, row := range rows {
		if row.Report.Operation != "node connection to the control plane" {
			kept = append(kept, row)
		}
	}
	return kept
}

// wiringDesiredState builds one control-plane desired-state message for
// this node, the way the fake control plane's scripts do.
func wiringDesiredState(inferenceNodeID string, revision uint64) *platformv1.ControlPlaneMessage {
	// Every desired state the control plane builds carries its trusted
	// roots: the fakes' shared test root here.
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		panic(fmt.Sprintf("the fakes' shared test root: %v", err))
	}
	return &platformv1.ControlPlaneMessage{
		Payload: &platformv1.ControlPlaneMessage_DesiredState{
			DesiredState: &platformv1.DesiredState{
				InferenceNodeId:      inferenceNodeID,
				DesiredStateRevision: revision,
				Connections:          &platformv1.ConnectionSpec{TrustBundlePem: []string{authority.PEM}},
			},
		},
	}
}

// composedClientForWiring builds the composed management client the way
// runNode builds it — attachToClient bound, every seam wired — without
// running its connection: for the wirings whose failures are reported from
// this process rather than off the stream.
func composedClientForWiring(t *testing.T, node *wiredNode) *managementstream.Client {
	t.Helper()
	client := managementstream.New(managementstream.Settings{
		InferenceNodeID:         node.inferenceNodeID,
		DisplayName:             "wiring-test-node",
		BootID:                  "boot",
		Version:                 "3.1.0-test",
		ReconnectInitialSeconds: 0.02,
		ReconnectMaxSeconds:     0.1,
		SameEndpointRetryCount:  3,
		NodeIdentity:            nodeidentity.In(node.settings.InferenceNodeDataDirectory),
	}, node.store, node.outbox, node.wiring.logger)
	node.wiring.attachToClient(client, telemetry.NewMetrics(node.inferenceNodeID))
	return client
}

// TestARejectedDesiredStateBecomesOneDurableReportThroughTheBoundRecorder
// pins the composition's rejection wiring: a desired state this node
// refuses — here a revision older than the last accepted one, the refusal
// a reconnecting control plane can genuinely produce — is still answered
// REJECTED on the wire and becomes one durable error report through the
// recorder attachToClient binds: the same code and reason the result
// carries, naming this node and the refused revision, a handled failure
// that raised no exception.
func TestARejectedDesiredStateBecomesOneDurableReportThroughTheBoundRecorder(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()
	fake, err := fakecontrolplane.Start("",
		fakecontrolplane.WithMessagesAfterConfirmation(
			wiringDesiredState(node.inferenceNodeID, 5),
			wiringDesiredState(node.inferenceNodeID, 4),
		))
	if err != nil {
		t.Fatalf("starting the fake control plane: %v", err)
	}
	t.Cleanup(fake.Stop)
	if _, err := node.store.Initialize(ctx, "", []string{fake.Address()}); err != nil {
		t.Fatalf("re-pointing the endpoints at the fake: %v", err)
	}

	// Revision 5 is accepted and persisted; revision 4 is stale, so the
	// node refuses it after persistence.
	_, cancel, _ := runComposedClientAgainst(t, node, fake.Address())
	defer cancel()

	testwait.Eventually(t, func() bool {
		rows, listErr := node.store.ListErrorReports(ctx, 10)
		return listErr == nil && len(rows) >= 1
	}, "the rejected desired state to become one durable error report")
	node.wiring.writer.Drain(ctx, 0)

	rows, err := node.store.ListErrorReports(ctx, 10)
	if err != nil {
		t.Fatalf("listing the error reports: %v", err)
	}
	rows = withoutConnectionReports(rows)
	if len(rows) != 1 {
		t.Fatalf("the rows = %d, want the one rejection report", len(rows))
	}
	report := rows[0].Report
	if report.Domain != errorreports.DomainInferenceNodes {
		t.Fatalf("the report's domain = %q, want inference-nodes", report.Domain)
	}
	if report.Operation != "apply desired state" {
		t.Fatalf("the report's operation = %q, want %q", report.Operation, "apply desired state")
	}
	if report.Error.Code != "stale-desired-state-revision" {
		t.Fatalf("the report's code = %q, want stale-desired-state-revision", report.Error.Code)
	}
	if !strings.Contains(report.Error.Message, "older than the last accepted revision") {
		t.Fatalf("the report's message = %q, want the refusal's own reason", report.Error.Message)
	}
	if report.Error.Retryable {
		t.Fatal("the report says retryable, want false (the refusal's own detail)")
	}
	if report.ExceptionClassName != "" {
		t.Fatalf("the report's exception class = %q, want empty (a handled failure raised nothing)", report.ExceptionClassName)
	}
	if report.InvolvedObjectIDs["inference_node_id"] != node.inferenceNodeID ||
		report.InvolvedObjectIDs["desired_state_revision"] != "4" {
		t.Fatalf("the report's involved ids = %v, want this node and the refused revision", report.InvolvedObjectIDs)
	}
}

// TestAReplayFailureBecomesOneReportThroughTheBoundSiteRecorder pins the
// composition's replay wiring: the startup replay's failures — reported by
// the client with their whole sites, one for each of the client's four
// replay sites — become one unexpected-exception error report each
// through the site recorder attachToClient binds, each naming the
// revision it was replaying.
func TestAReplayFailureBecomesOneReportThroughTheBoundSiteRecorder(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()
	client := composedClientForWiring(t, node)

	client.ReportReplayFailure(ctx, managementstream.ReplayMetricsForwarding, 7,
		errors.New("this inference node's certificate could not be read: /var/lib/node-identity/credentials.pem"))
	// A workload reconciler's replay failure, a second replay site: its
	// own words survive into the report whole.
	client.ReportReplayFailure(ctx, managementstream.ReplayModelWeights, 7,
		errors.New("the persisted model weight directory vanished mid-replay: /srv/weights/qwen"))
	node.wiring.writer.Drain(ctx, 0)

	rows, err := node.store.ListErrorReports(ctx, 10)
	if err != nil {
		t.Fatalf("listing the error reports: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("the rows = %d, want one report per replay failure", len(rows))
	}
	byDomain := map[string]errorreports.Report{}
	for _, row := range rows {
		byDomain[row.Report.Domain] = row.Report
	}
	metrics := byDomain[errorreports.DomainInferenceNodes]
	if metrics.Operation != "replay persisted desired state revision 7" ||
		!strings.Contains(metrics.Error.Message, "certificate could not be read") {
		t.Fatalf("the metrics forwarding report = %+v, want the replay operation and the failure's own reason", metrics)
	}
	weights := byDomain[errorreports.DomainModelWeights]
	if weights.Operation != "replay persisted desired state revision 7" {
		t.Fatalf("the weights report's operation = %q, want the replay operation", weights.Operation)
	}
	if weights.Error.Code != errorreports.CodeUnexpectedException {
		t.Fatalf("the weights report's code = %q, want unexpected-exception", weights.Error.Code)
	}
	if !strings.Contains(weights.Error.Message, "vanished mid-replay") {
		t.Fatalf("the weights report's message = %q, want the failure's own words carried whole", weights.Error.Message)
	}
	if weights.InvolvedObjectIDs["desired_state_revision"] != "7" {
		t.Fatalf("the weights report's involved ids = %v, want the replayed revision", weights.InvolvedObjectIDs)
	}
}

// TestAFailingCommandBecomesOneReportThroughTheBoundCapture pins the
// composition's command wiring: a compute-device process command runs on
// its own goroutine outside the management stream's receive loop, so the
// capture attachToClient binds to the command handler is what turns a
// command defect into an error report — here the realistic path: the
// command's answer could not be delivered because the connection ended —
// with the operation in the operator's words (GPU, per the debug guides'
// wording mapping), while the failure is still logged in full.
func TestAFailingCommandBecomesOneReportThroughTheBoundCapture(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()
	composedClientForWiring(t, node)

	// The management stream ended while the command was running: the
	// command's work ends with the delivery failure, the defect path the
	// handler's own capture exists for.
	node.wiring.commandHandler.Attach(func(
		ctx context.Context, message *platformv1.InferenceNodeMessage,
	) error {
		return errors.New("the node's connection ended while the answer was being sent")
	})
	node.wiring.commandHandler.HandleInspection(&platformv1.ComputeDeviceProcessRequest{
		RequestId: "req-wire-1",
	})
	node.wiring.commandHandler.Drain(10 * time.Second)
	node.wiring.writer.Drain(ctx, 0)

	rows, err := node.store.ListErrorReports(ctx, 10)
	if err != nil {
		t.Fatalf("listing the error reports: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("the rows = %d, want the one report the failing command became", len(rows))
	}
	report := rows[0].Report
	if report.Domain != errorreports.DomainInferenceNodes {
		t.Fatalf("the report's domain = %q, want inference-nodes", report.Domain)
	}
	if report.Operation != "inspect this inference node's GPU processes" {
		t.Fatalf("the report's operation = %q, want the operator's words for the command", report.Operation)
	}
	if report.Error.Code != errorreports.CodeUnexpectedException {
		t.Fatalf("the report's code = %q, want unexpected-exception", report.Error.Code)
	}
	if !strings.Contains(report.Error.Message, "connection ended while the answer was being sent") {
		t.Fatalf("the report's message = %q, want the command's own failure carried whole", report.Error.Message)
	}
}

// TestTheAdoptionFailureRecorderWritesItsDefectReport: the restart-adoption
// sweep's failure is this node's own defect, so it must reach the
// error-report recorder with its complete reason — the same recording every
// other replica failure gets — instead of living only in the startup log.
func TestTheAdoptionFailureRecorderWritesItsDefectReport(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()

	reason := "could not list the containers this inference node owns for adoption: docker: connection refused"
	reportID := node.wiring.reportAdoptionFailure(ctx, errors.New(reason))
	if reportID == "" {
		t.Fatal("the recorder returned no error report id")
	}
	node.wiring.writer.Drain(ctx, 0)

	rows, err := node.store.ListErrorReports(ctx, 10)
	if err != nil {
		t.Fatalf("listing the error reports: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("the rows = %d, want 1 (the adoption defect)", len(rows))
	}
	report := errorReportRowByID(t, rows, reportID)
	if report.Report.Domain != errorreports.DomainInferenceNodes {
		t.Fatalf("the report's domain = %q, want inference-nodes", report.Report.Domain)
	}
	if report.Report.Operation != "adopt replicas after restart" {
		t.Fatalf("the report's operation = %q, want %q", report.Report.Operation, "adopt replicas after restart")
	}
	if !strings.Contains(report.Report.Error.Message, reason) {
		t.Fatalf("the report's message = %q, want the complete reason %q", report.Report.Error.Message, reason)
	}
}
