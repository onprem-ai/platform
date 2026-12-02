// The one conversion of an error report to the management contract. It
// lives beside the models rather than on them because converting redacts, and redacting means
// importing internal/redaction, which domain.go must not do. Everything that
// leaves this process — the outbox message and manifest.json alike — goes
// through here, so there is one place where the caps and the redaction are
// applied and one place to check that they are.

package errorreports

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// PayloadKindErrorReport names the NodeEvent.payload branch an error report
// travels on: the payload_kind column of the node_events table. It is the
// same value, and the same name, as nodeevents.PayloadKindErrorReport; it is
// spelled here as well because nodeevents imports internal/state, which
// imports this package for the row models, so importing nodeevents back from
// here would close a cycle the Go compiler refuses. A test in this package
// keeps the two constants in step.
const PayloadKindErrorReport = "error-report"

// Outbox is the durable event stream an error report is appended to. It is
// satisfied by *nodeevents.Outbox unchanged; the seam is an interface for the
// same import-cycle reason as PayloadKindErrorReport above, and so a test can
// record what was appended without a database.
type Outbox interface {
	// Append durably appends one node event and returns its event_sequence.
	Append(
		ctx context.Context,
		nodeEvent *platformv1.NodeEvent,
		payloadKind string,
		occurredAt time.Time,
	) (int64, error)
}

// packageStateToProtobuf is the contract enum value of a node package state.
// UNSPECIFIED is never produced for a state this node actually holds: the
// node always knows which of the four states its own package is in, and the
// empty (unset) state resolves to Pending, the default state of a fresh
// error report. A state outside the four is a defect no writer of this
// package can produce — the store's CHECK constraint refuses it on insert —
// and maps to UNSPECIFIED rather than being guessed into a real one; this
// function has no error return to raise through, so the out-of-vocabulary
// state surfaces as UNSPECIFIED at the contract boundary.
func packageStateToProtobuf(state PackageState) platformv1.ErrorReportPackageState {
	switch state {
	case "", PackageStatePending:
		return platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_PENDING
	case PackageStateAvailable:
		return platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_AVAILABLE
	case PackageStatePartial:
		return platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_PARTIAL
	case PackageStateEvicted:
		return platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_EVICTED
	default:
		return platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_UNSPECIFIED
	}
}

// errorReportToProtobuf is the contract message, redacted and capped at every
// boundary (docs/architecture/error-reports.md, "Redaction and access"): error.message and package_state_reason redacted
// and capped at redaction.ErrorMessageLimitBytes, error.context and involved_object_ids
// through the mapping redactor, last_occurred_at falling back to
// occurred_at, and package_files appended in order.
func errorReportToProtobuf(report Report) *platformv1.ErrorReport {
	lastOccurredAt := report.LastOccurredAt
	if lastOccurredAt.IsZero() {
		lastOccurredAt = report.OccurredAt
	}
	message := &platformv1.ErrorReport{
		ErrorReportId:   report.ErrorReportID,
		OccurredAt:      timestamppb.New(report.OccurredAt),
		Plane:           platformv1.ErrorReportPlane_ERROR_REPORT_PLANE_INFERENCE_NODE,
		InferenceNodeId: report.InferenceNodeID,
		Domain:          report.Domain,
		Operation:       report.Operation,
		Error: &platformv1.ErrorDetail{
			Code:      report.Error.Code,
			Message:   redaction.RedactSensitiveText(report.Error.Message, redaction.ErrorMessageLimitBytes),
			Retryable: report.Error.Retryable,
			Context:   redaction.RedactSensitiveMapping(report.Error.Context),
		},
		ExceptionClassName: report.ExceptionClassName,
		SourceFile:         report.SourceFile,
		SourceFunction:     report.SourceFunction,
		SourceLine:         uint32(report.SourceLine), //nolint:gosec // a source line number is positive and far below uint32 range
		InvolvedObjectIds:  redaction.RedactSensitiveMapping(report.InvolvedObjectIDs),
		CorrelationId:      report.CorrelationID,
		PackageSizeBytes:   uint64(report.PackageSizeBytes), //nolint:gosec // non-negative byte size from the node store; fits int64
		EventSequence:      uint64(report.EventSequence),    //nolint:gosec // non-negative monotonic sequence from the node store; fits int64
		OccurrenceCount:    uint32(report.OccurrenceCount),  //nolint:gosec // a coalescing counter is small and non-negative
		LastOccurredAt:     timestamppb.New(lastOccurredAt),
		PackageState:       packageStateToProtobuf(report.PackageState),
		PackageStateReason: redaction.RedactSensitiveText(
			report.PackageStateReason, redaction.ErrorMessageLimitBytes,
		),
	}
	message.PackageFiles = make(
		[]*platformv1.ErrorReportPackageFile, 0, len(report.PackageFiles),
	)
	for _, packageFile := range report.PackageFiles {
		message.PackageFiles = append(message.PackageFiles, &platformv1.ErrorReportPackageFile{
			Path:        packageFile.Path,
			ByteSize:    uint64(packageFile.ByteSize), //nolint:gosec // non-negative byte size measured off the node disk; fits int64
			Description: packageFile.Description,
		})
	}
	return message
}

// AppendErrorReportEvent durably appends one error report to the node's event
// outbox and returns its event_sequence, as a function over the outbox seam:
// convert, carry this inference node's id, build the NodeEvent envelope — a
// fresh uuid4 event id, the observed state revision, the report's
// occurred_at — and append on the error-report payload branch.
//
// A resend of the same error report id — a coalesced repeat, or a package
// state change — is a new row with a new event_sequence, never an edit of the
// old one: the stream is append-only, and the control plane's ingest is
// idempotent on error_report_id.
//
// The outbox seam exposes no node-id accessor, so the id is read off the
// report instead — every caller populates it (the seed builds it in; a
// collector child resending a row stamps the id it loaded, because the row
// does not persist it) — and a report that carries none is refused rather
// than sent as though it belonged to no node.
func AppendErrorReportEvent(
	ctx context.Context,
	outbox Outbox,
	report Report,
	observedRevision uint64,
) (int64, error) {
	if report.InferenceNodeID == "" {
		return 0, fmt.Errorf(
			"the error report %s carries no inference_node_id, so it cannot be appended to "+
				"this inference node's event outbox; set Report.InferenceNodeID before appending "+
				"(the error_reports row does not persist it, so a caller resending a row stamps "+
				"the id itself)",
			report.ErrorReportID,
		)
	}
	message := errorReportToProtobuf(report)
	nodeEvent := &platformv1.NodeEvent{
		EventId:               uuid.NewString(),
		ObservedStateRevision: observedRevision,
		OccurredAt:            timestamppb.New(report.OccurredAt),
		Payload:               &platformv1.NodeEvent_ErrorReport{ErrorReport: message},
	}
	return outbox.Append(ctx, nodeEvent, PayloadKindErrorReport, report.OccurredAt)
}

// manifestMarshalOptions is the one manifest.json serialization:
// lowerCamelCase names, defaults printed — an empty packageFiles reads as
// "none yet", not "unknown" — and a two-space indent.
//
// Protobuf-JSON serializers order the JSON object's keys differently from one
// implementation to the next: protojson emits every field in field-number
// order, while another serializer may append the unset no-presence fields
// after the set ones. The bytes differ; the JSON they name does not, and no
// reader of manifest.json in this platform may depend on key order — the
// manifest test compares the field names, not their order.
var manifestMarshalOptions = protojson.MarshalOptions{
	EmitUnpopulated: true,
	Multiline:       true,
}

// marshalManifestJSON renders the manifest.json content of an error report
// package: the converted message through the protobuf JSON mapping. The
// conversion and the marshaling live here so the manifest can never be
// written from a report that did not pass the redaction and caps above.
func marshalManifestJSON(report Report) ([]byte, error) {
	encoded, err := manifestMarshalOptions.Marshal(errorReportToProtobuf(report))
	if err != nil {
		return nil, fmt.Errorf(
			"could not render the manifest JSON of error report %s: %w", report.ErrorReportID, err,
		)
	}
	return encoded, nil
}
