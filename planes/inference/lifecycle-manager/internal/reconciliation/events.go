// The replica event: one thing that happened to a replica, and its contract
// counterpart. The domain type holds no protobuf enum or timestamp of its
// own, so the reconciler stays testable without one.

package reconciliation

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// The event kinds the node emits. The Protobuf contract names the
// canonical kinds; the node emits exactly these two -- every other failure
// (a Docker call, a time limit, a probe) surfaces as a phase-changed event
// into FAILED plus the error report.
const (
	eventKindPhaseChanged             = "phase-changed"
	eventKindCancelledByNewerRevision = "cancelled-by-newer-revision"
)

// ResourceErrorDetail is the observed counterpart of the contract's
// ErrorDetail: the complete, sanitized reason for one failure, carried whole
// on the event rather than reduced to its code.
type ResourceErrorDetail struct {
	Code      string
	Message   string
	Retryable bool
	Context   map[string]string
}

// errorReportIDContextKey is the error detail context key the id of the
// error report a failure wrote rides under. The observed status and the
// FAILED event both carry the failure's complete error detail, and the id
// rides it — written by the same failure handling that minted the report —
// so a reader of either, the servers page above all, can name the exact
// report written for the failure shown beside it, never the report of a
// different failure.
const errorReportIDContextKey = "error_report_id"

// ReplicaEvent is one thing that happened to a replica.
// ToProtobufReplicaEvent turns it into the contract message the node's
// durable event outbox appends and replays.
type ReplicaEvent struct {
	InferenceServiceReplicaID string
	InferenceServiceID        string
	DesiredStateRevision      uint64
	SpecFingerprint           string
	// One id per transition attempt; every record about the attempt carries it.
	TransitionID string
	OccurredAt   time.Time
	Kind         string
	// Phase names (INFERENCE_SERVICE_REPLICA_PHASE_*), or nil when the event
	// carries no phase change.
	PhaseFrom *string
	PhaseTo   *string
	// The replica's own error, carried whole rather than reduced to its code:
	// the observed status, this event and the error report all say the same
	// thing about one failure. Only a FAILED replica carries one.
	Error *ResourceErrorDetail
	// The error report this node wrote for the failure, when it wrote one;
	// empty otherwise.
	ErrorReportID string
	Message       string
}

// replicaEventSink records one event. A sink failure is logged in full
// ("Recording an inference service replica event failed (%s): %s") and never
// fails the replica; the durable outbox is the production sink and
// discardReplicaEvent the default.
type replicaEventSink func(ctx context.Context, event ReplicaEvent) error

// discardReplicaEvent is the default sink; the outbox replaces it.
func discardReplicaEvent(context.Context, ReplicaEvent) error { return nil }

// ToProtobufReplicaEvent is one replica event as the contract carries it.
// event_sequence is assigned by the durable outbox, not here.
//
// Phases resolve by their contract names through the generated value map:
// the domain carries contract names as strings, so a typo fails loudly
// (a panic naming the bad phase) rather than silently mapping to 0.
func ToProtobufReplicaEvent(event ReplicaEvent) *platformv1.InferenceServiceReplicaEvent {
	message := &platformv1.InferenceServiceReplicaEvent{
		EventId:                   uuid.NewString(),
		InferenceServiceReplicaId: event.InferenceServiceReplicaID,
		InferenceServiceId:        event.InferenceServiceID,
		DesiredStateRevision:      event.DesiredStateRevision,
		SpecFingerprint:           event.SpecFingerprint,
		TransitionId:              event.TransitionID,
		OccurredAt:                timestamppb.New(event.OccurredAt),
		Kind:                      event.Kind,
		ErrorReportId:             event.ErrorReportID,
	}
	if event.PhaseFrom != nil {
		message.PhaseFrom = replicaPhaseByName(*event.PhaseFrom)
	}
	if event.PhaseTo != nil {
		message.PhaseTo = replicaPhaseByName(*event.PhaseTo)
	}
	if event.Error != nil {
		// error.context is not copied into the event's own context map:
		// ErrorDetail already carries it, the control plane stores both
		// columns from this one message, and duplicating it would put the
		// same map in two places that can then disagree.
		message.Error = &platformv1.ErrorDetail{
			Code:      event.Error.Code,
			Message:   event.Error.Message,
			Retryable: event.Error.Retryable,
			Context:   event.Error.Context,
		}
	}
	return message
}

// replicaPhaseByName resolves a phase by its contract name.
func replicaPhaseByName(name string) platformv1.InferenceServiceReplicaPhase {
	value, ok := platformv1.InferenceServiceReplicaPhase_value[name]
	if !ok {
		panic(fmt.Sprintf("unknown inference service replica phase name %q; the domain carries contract names as strings", name))
	}
	return platformv1.InferenceServiceReplicaPhase(value)
}
