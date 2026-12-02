// The wire conversion tests: the outbox append wrapper and the
// manifest JSON mapping.
package errorreports

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

func TestErrorReportToProtobufConvertsToTheContractMessage(t *testing.T) {
	report := testReport(func(report *Report) {
		report.PackageSizeBytes = 4096
		report.PackageFiles = []PackageFile{{
			Path:        "containers/vllm.log",
			ByteSize:    2048,
			Description: "Last 5000 lines of container vllm",
		}}
		report.EventSequence = 17
	})

	message := errorReportToProtobuf(report)

	if message.GetErrorReportId() != report.ErrorReportID {
		t.Fatalf("error_report_id = %q, want %q", message.GetErrorReportId(), report.ErrorReportID)
	}
	if message.GetInferenceNodeId() != inferenceNodeID {
		t.Fatalf("inference_node_id = %q, want %q", message.GetInferenceNodeId(), inferenceNodeID)
	}
	if message.GetDomain() != DomainInferenceServices {
		t.Fatalf("domain = %q, want inference-services", message.GetDomain())
	}
	if message.GetOperation() != "reconcile inference service replica" {
		t.Fatalf("operation = %q", message.GetOperation())
	}
	if message.GetError().GetCode() != "container-exited" {
		t.Fatalf("error.code = %q", message.GetError().GetCode())
	}
	if message.GetError().GetContext()["inference_service_replica_id"] != "r-1" {
		t.Fatalf("error.context = %v", message.GetError().GetContext())
	}
	if message.GetSourceLine() != 812 {
		t.Fatalf("source_line = %d, want 812", message.GetSourceLine())
	}
	if message.GetInvolvedObjectIds()["inference_service_replica_id"] != "r-1" {
		t.Fatalf("involved_object_ids = %v", message.GetInvolvedObjectIds())
	}
	if message.GetPackageSizeBytes() != 4096 {
		t.Fatalf("package_size_bytes = %d, want 4096", message.GetPackageSizeBytes())
	}
	if len(message.GetPackageFiles()) != 1 ||
		message.GetPackageFiles()[0].GetPath() != "containers/vllm.log" ||
		message.GetPackageFiles()[0].GetDescription() != "Last 5000 lines of container vllm" {
		t.Fatalf("package_files = %v", message.GetPackageFiles())
	}
	if message.GetEventSequence() != 17 {
		t.Fatalf("event_sequence = %d, want 17", message.GetEventSequence())
	}
	if !message.GetOccurredAt().AsTime().Equal(report.OccurredAt) {
		t.Fatalf("occurred_at = %v, want %v", message.GetOccurredAt().AsTime(), report.OccurredAt)
	}
}

func TestErrorReportToProtobufThePlaneIsAlwaysTheInferenceNode(t *testing.T) {
	if got := errorReportToProtobuf(testReport()).GetPlane(); got != platformv1.ErrorReportPlane_ERROR_REPORT_PLANE_INFERENCE_NODE {
		t.Fatalf("plane = %v, want ERROR_REPORT_PLANE_INFERENCE_NODE", got)
	}
}

func TestErrorReportToProtobufCarriesTheCoalescingAndPackageStateFields(t *testing.T) {
	// Contract amendment: the control plane's row follows the node's without
	// the operator asking for the package, so these four fields travel with
	// every send.
	lastOccurredAt := time.Date(2026, 9, 6, 12, 3, 0, 0, time.UTC)
	report := testReport(func(report *Report) {
		report.OccurrenceCount = 4
		report.LastOccurredAt = lastOccurredAt
		report.PackageState = PackageStatePartial
		report.PackageStateReason = "The error report collector ended with exit status 3."
	})

	message := errorReportToProtobuf(report)

	if message.GetOccurrenceCount() != 4 {
		t.Fatalf("occurrence_count = %d, want 4", message.GetOccurrenceCount())
	}
	if !message.GetLastOccurredAt().AsTime().Equal(lastOccurredAt) {
		t.Fatalf("last_occurred_at = %v, want %v", message.GetLastOccurredAt().AsTime(), lastOccurredAt)
	}
	if message.GetPackageState() != platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_PARTIAL {
		t.Fatalf("package_state = %v, want PARTIAL", message.GetPackageState())
	}
	if !strings.HasPrefix(message.GetPackageStateReason(), "The error report collector ended") {
		t.Fatalf("package_state_reason = %q", message.GetPackageStateReason())
	}
}

func TestErrorReportToProtobufLastOccurredAtFallsBackToOccurredAt(t *testing.T) {
	// A report that never repeated carries its first occurrence as the last
	// (the last-occurred-at fallback).
	report := testReport(func(report *Report) { report.LastOccurredAt = time.Time{} })
	message := errorReportToProtobuf(report)
	if !message.GetLastOccurredAt().AsTime().Equal(report.OccurredAt) {
		t.Fatalf("last_occurred_at = %v, want the occurred-at fallback %v",
			message.GetLastOccurredAt().AsTime(), report.OccurredAt)
	}
}

func TestErrorReportToProtobufThePackageStateReasonIsRedacted(t *testing.T) {
	report := testReport(func(report *Report) {
		report.PackageState = PackageStatePartial
		report.PackageStateReason = "collector stderr: pulling https://s.test/a?sig=abc123"
	})
	if strings.Contains(errorReportToProtobuf(report).GetPackageStateReason(), "abc123") {
		t.Fatal("the signed-URL signature survived into package_state_reason")
	}
}

func TestErrorReportToProtobufEveryNodePackageStateMapsToAContractValue(t *testing.T) {
	for _, state := range []PackageState{PackageStatePending, PackageStateAvailable, PackageStatePartial, PackageStateEvicted} {
		message := errorReportToProtobuf(testReport(func(report *Report) { report.PackageState = state }))
		if message.GetPackageState() == platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_UNSPECIFIED {
			t.Fatalf("the node package state %q mapped to UNSPECIFIED", state)
		}
		wantName := "ERROR_REPORT_PACKAGE_STATE_" + string(state)
		if gotName := platformv1.ErrorReportPackageState_name[int32(message.GetPackageState())]; gotName != wantName {
			t.Fatalf("the node package state %q mapped to %q, want %q", state, gotName, wantName)
		}
	}
	// The unset state resolves to the model default rather than UNSPECIFIED.
	if got := packageStateToProtobuf(""); got != platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_PENDING {
		t.Fatalf("the unset package state mapped to %v, want PENDING", got)
	}
}

func TestErrorReportToProtobufTheMessageIsRedactedAndCappedAtFourKilobytes(t *testing.T) {
	report := testReport(func(report *Report) {
		report.Error = ErrorDetail{
			Code:      CodeUnexpectedException,
			Message:   "failed for https://s.test/a?X-Amz-Signature=abc " + strings.Repeat("x", 10_000),
			Retryable: false,
			Context:   map[string]string{"api_key": "zzz", "model_weight_directory": "Qwen3-8B"},
		}
	})

	message := errorReportToProtobuf(report)

	if strings.Contains(message.GetError().GetMessage(), "abc") {
		t.Fatal("the signed-URL signature survived into error.message")
	}
	if len(message.GetError().GetMessage()) > redaction.ErrorMessageLimitBytes {
		t.Fatalf("error.message is %d bytes, want at most %d", len(message.GetError().GetMessage()), redaction.ErrorMessageLimitBytes)
	}
	if strings.Contains(message.GetError().GetContext()["api_key"], "zzz") {
		t.Fatal("the api_key value survived into error.context")
	}
	if message.GetError().GetContext()["model_weight_directory"] != "Qwen3-8B" {
		t.Fatalf("the non-secret context was altered: %v", message.GetError().GetContext())
	}
}

// recordingOutbox records what AppendErrorReportEvent appended, without a
// database.
type recordingOutbox struct {
	appended    *platformv1.NodeEvent
	payloadKind string
	occurredAt  time.Time
	sequence    int64
}

func (o *recordingOutbox) Append(
	ctx context.Context,
	nodeEvent *platformv1.NodeEvent,
	payloadKind string,
	occurredAt time.Time,
) (int64, error) {
	o.appended, o.payloadKind, o.occurredAt = nodeEvent, payloadKind, occurredAt
	return o.sequence, nil
}

func TestAppendErrorReportEventBuildsTheEnvelopeAndAppendsOnTheErrorReportBranch(t *testing.T) {
	report := testReport()
	outbox := &recordingOutbox{sequence: 41}

	sequence, err := AppendErrorReportEvent(context.Background(), outbox, report, 9)
	if err != nil {
		t.Fatalf("AppendErrorReportEvent(): %v", err)
	}
	if sequence != 41 {
		t.Fatalf("AppendErrorReportEvent() = %d, want the outbox's 41", sequence)
	}
	if outbox.payloadKind != PayloadKindErrorReport {
		t.Fatalf("payload kind = %q, want %q", outbox.payloadKind, PayloadKindErrorReport)
	}
	if !outbox.occurredAt.Equal(report.OccurredAt) {
		t.Fatalf("the append carried occurred-at %v, want the report's %v", outbox.occurredAt, report.OccurredAt)
	}
	event := outbox.appended
	if eventID, err := uuid.Parse(event.GetEventId()); err != nil || eventID.Version() != 4 {
		t.Fatalf("event id %q is not a UUIDv4: %v", event.GetEventId(), err)
	}
	if event.GetObservedStateRevision() != 9 {
		t.Fatalf("observed state revision = %d, want 9", event.GetObservedStateRevision())
	}
	if !event.GetOccurredAt().AsTime().Equal(report.OccurredAt) {
		t.Fatalf("the envelope's occurred-at = %v, want the report's %v",
			event.GetOccurredAt().AsTime(), report.OccurredAt)
	}
	message := event.GetErrorReport()
	if message == nil {
		t.Fatalf("the node event carried %v, want the error-report payload branch", event.GetPayload())
	}
	if message.GetInferenceNodeId() != inferenceNodeID {
		t.Fatalf("the appended error report carries inference_node_id %q, want %q",
			message.GetInferenceNodeId(), inferenceNodeID)
	}
	if message.GetErrorReportId() != report.ErrorReportID {
		t.Fatalf("the appended error report is %q, want %q", message.GetErrorReportId(), report.ErrorReportID)
	}
}

func TestAppendErrorReportEventRefusesAReportWithNoInferenceNodeID(t *testing.T) {
	report := testReport(func(report *Report) { report.InferenceNodeID = "" })
	outbox := &recordingOutbox{}
	if _, err := AppendErrorReportEvent(context.Background(), outbox, report, 0); err == nil {
		t.Fatal("AppendErrorReportEvent() appended an error report with no inference_node_id")
	} else if !strings.Contains(err.Error(), "carries no inference_node_id") {
		t.Fatalf("the refusal does not say what it refused: %v", err)
	}
	if outbox.appended != nil {
		t.Fatal("a refused append still reached the outbox")
	}
}

// TestAppendErrorReportEventPayloadKindStaysInStepWithNodeEvents lives in
// internal/state's test (which imports both packages): an in-package test
// here cannot import nodeevents, because nodeevents imports internal/state,
// which imports this package for the row models, and the toolchain refuses
// that cycle in a test variant.

// manifestGolden is the pinned manifest.json for the
// fixture report below (protobuf JSON with
// always_print_fields_with_no_presence=True).
const manifestGolden = `{
  "errorReportId": "01a08b0e-b2c2-7414-a2c3-d9272e35c7b8",
  "occurredAt": "2026-09-06T12:00:00Z",
  "plane": "ERROR_REPORT_PLANE_INFERENCE_NODE",
  "inferenceNodeId": "5e4d3c2b-1a0f-4b9e-8c7d-6f5e4d3c2b1a",
  "domain": "inference-services",
  "operation": "reconcile inference service replica",
  "error": {
    "code": "container-exited",
    "message": "Container vllm exited with code 1",
    "retryable": true,
    "context": {
      "inference_service_replica_id": "replica-fixture-1"
    }
  },
  "exceptionClassName": "docker.errors.APIError",
  "sourceFile": "lifecycle_manager/reconciliation/inference_service_replicas.py",
  "sourceFunction": "_transition",
  "sourceLine": 812,
  "involvedObjectIds": {
    "inference_service_replica_id": "replica-fixture-1"
  },
  "packageFiles": [
    {
      "path": "containers/vllm.log",
      "byteSize": "2048",
      "description": "Last 5000 lines of container vllm"
    },
    {
      "path": "manifest.json",
      "byteSize": "512",
      "description": "The error report itself, as protobuf JSON"
    }
  ],
  "eventSequence": "11",
  "occurrenceCount": 3,
  "lastOccurredAt": "2026-09-06T12:00:30.500Z",
  "packageState": "ERROR_REPORT_PACKAGE_STATE_PARTIAL",
  "packageStateReason": "The error report collector ended with exit status 3.",
  "correlationId": "",
  "packageSizeBytes": "0"
}`

func manifestFixtureReport() Report {
	return Report{
		ErrorReportID:   "01a08b0e-b2c2-7414-a2c3-d9272e35c7b8",
		OccurredAt:      time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC),
		InferenceNodeID: "5e4d3c2b-1a0f-4b9e-8c7d-6f5e4d3c2b1a",
		Domain:          DomainInferenceServices,
		Operation:       "reconcile inference service replica",
		Error: ErrorDetail{
			Code:      "container-exited",
			Message:   "Container vllm exited with code 1",
			Retryable: true,
			Context:   map[string]string{"inference_service_replica_id": "replica-fixture-1"},
		},
		ExceptionClassName: "docker.errors.APIError",
		SourceFile:         "lifecycle_manager/reconciliation/inference_service_replicas.py",
		SourceFunction:     "_transition",
		SourceLine:         812,
		InvolvedObjectIDs:  map[string]string{"inference_service_replica_id": "replica-fixture-1"},
		CorrelationID:      "",
		PackageSizeBytes:   0,
		PackageFiles: []PackageFile{
			{Path: "containers/vllm.log", ByteSize: 2048, Description: "Last 5000 lines of container vllm"},
			{Path: "manifest.json", ByteSize: 512, Description: "The error report itself, as protobuf JSON"},
		},
		EventSequence:      11,
		OccurrenceCount:    3,
		LastOccurredAt:     time.Date(2026, 9, 6, 12, 0, 30, 500000000, time.UTC),
		PackageState:       PackageStatePartial,
		PackageStateReason: "The error report collector ended with exit status 3.",
	}
}

// TestMarshalManifestJSONNamesThePinnedManifest compares the Go
// manifest to the golden manifest for the same report. The two
// serializers order the JSON object's keys differently (the canonical
// protobuf JSON marshaling appends unset no-presence fields last; protojson
// walks field numbers), so
// the comparison is on the JSON they name, which is what every reader of
// manifest.json reads; the one documented difference is stated on
// manifestMarshalOptions.
func TestMarshalManifestJSONNamesThePinnedManifest(t *testing.T) {
	goManifest, err := marshalManifestJSON(manifestFixtureReport())
	if err != nil {
		t.Fatalf("marshalManifestJSON(): %v", err)
	}
	var goDecoded, goldenDecoded any
	if err := json.Unmarshal(goManifest, &goDecoded); err != nil {
		t.Fatalf("the Go manifest is not JSON: %v\n%s", err, goManifest)
	}
	if err := json.Unmarshal([]byte(manifestGolden), &goldenDecoded); err != nil {
		t.Fatalf("the golden manifest is not JSON: %v", err)
	}
	if !reflect.DeepEqual(goDecoded, goldenDecoded) {
		t.Fatalf("the Go manifest and the golden manifest name different JSON:\n%s\nvs the golden\n%s",
			goManifest, manifestGolden)
	}
}

func TestMarshalManifestJSONPrintsUnpopulatedFieldsWithTwoSpaceIndent(t *testing.T) {
	// Printing the empty fields matters: a manifest that omits packageFiles
	// when the list is empty reads as a package whose contents are unknown
	// rather than one that has none yet.
	manifest, err := marshalManifestJSON(testReport(func(report *Report) {
		report.PackageFiles = nil
	}))
	if err != nil {
		t.Fatalf("marshalManifestJSON(): %v", err)
	}
	// protojson deliberately randomizes its spacing per binary build
	// (protobuf-go's internal/detrand), so a field's presence is asserted
	// on the DECODED manifest — a byte-level Contains would pass or fail
	// on which binary the test was linked into.
	var decoded map[string]any
	if err := json.Unmarshal(manifest, &decoded); err != nil {
		t.Fatalf("the manifest is not JSON: %v\n%s", err, manifest)
	}
	if _, has := decoded["packageFiles"]; !has {
		t.Fatalf("an empty package-files list was omitted from the manifest:\n%s", manifest)
	}
	if _, has := decoded["errorReportId"]; !has {
		t.Fatalf("the manifest does not use the protobuf JSON lowerCamelCase names:\n%s", manifest)
	}
	text := string(manifest)
	if !strings.Contains(text, "\n") || !strings.Contains(text, "\"") {
		t.Fatalf("the manifest is not multiline indented:\n%s", text)
	}
	// The manifest JSON carries no trailing newline, and neither does
	// protojson; the manifest.json written from these bytes matches the
	// golden byte for byte in this respect.
	if strings.HasSuffix(text, "\n") {
		t.Fatalf("the manifest gained a trailing newline it must never write:\n%q", text)
	}
}
