package reconciliation

import (
	"context"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

func TestToProtobufReplicaEventMapsEveryField(t *testing.T) {
	occurredAt := time.Date(2026, 9, 10, 12, 30, 5, 0, time.UTC)
	phaseFrom := phasePending
	phaseTo := phaseDependenciesLoading
	event := ReplicaEvent{
		InferenceServiceReplicaID: "replica-1",
		InferenceServiceID:        "service-1",
		DesiredStateRevision:      7,
		SpecFingerprint:           "fingerprint-1",
		TransitionID:              "transition-1",
		OccurredAt:                occurredAt,
		Kind:                      eventKindPhaseChanged,
		PhaseFrom:                 &phaseFrom,
		PhaseTo:                   &phaseTo,
		Error: &ResourceErrorDetail{
			Code:      "inference-service-replica-health-check-timeout",
			Message:   "the complete reason",
			Retryable: true,
			Context:   map[string]string{"container_name": "engine"},
		},
		ErrorReportID: "report-1",
		Message:       "Waiting for model weights",
	}
	message := ToProtobufReplicaEvent(event)

	if message.GetInferenceServiceReplicaId() != "replica-1" {
		t.Fatalf("replica id = %q", message.GetInferenceServiceReplicaId())
	}
	if message.GetInferenceServiceId() != "service-1" {
		t.Fatalf("inference service id = %q, want the replica's service", message.GetInferenceServiceId())
	}
	if message.GetDesiredStateRevision() != 7 {
		t.Fatalf("revision = %d", message.GetDesiredStateRevision())
	}
	if message.GetSpecFingerprint() != "fingerprint-1" || message.GetTransitionId() != "transition-1" {
		t.Fatalf("fingerprint = %q, transition = %q", message.GetSpecFingerprint(), message.GetTransitionId())
	}
	if !message.GetOccurredAt().AsTime().Equal(occurredAt) {
		t.Fatalf("occurred_at = %v, want %v", message.GetOccurredAt().AsTime(), occurredAt)
	}
	if message.GetKind() != "phase-changed" {
		t.Fatalf("kind = %q", message.GetKind())
	}
	if message.GetPhaseFrom() != platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_PENDING {
		t.Fatalf("phase_from = %v, want PENDING by name", message.GetPhaseFrom())
	}
	if message.GetPhaseTo() != platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING {
		t.Fatalf("phase_to = %v, want DEPENDENCIES_LOADING by name", message.GetPhaseTo())
	}
	if message.GetErrorReportId() != "report-1" {
		t.Fatalf("error_report_id = %q", message.GetErrorReportId())
	}
	// The error is copied whole, context included...
	if message.GetError().GetCode() != "inference-service-replica-health-check-timeout" ||
		message.GetError().GetMessage() != "the complete reason" || !message.GetError().GetRetryable() {
		t.Fatalf("error = %+v, want the whole detail", message.GetError())
	}
	if message.GetError().GetContext()["container_name"] != "engine" {
		t.Fatalf("error context = %v, want the context copied whole", message.GetError().GetContext())
	}
	// ...and deliberately NOT duplicated into the event's own context map:
	// two copies of one map can disagree.
	if len(message.GetContext()) != 0 {
		t.Fatalf("event context = %v, want empty (ErrorDetail already carries it)", message.GetContext())
	}
	// event_sequence is assigned by the durable outbox, never here.
	if message.GetEventSequence() != 0 {
		t.Fatalf("event_sequence = %d, want 0 (assigned by the outbox)", message.GetEventSequence())
	}
	if message.GetEventId() == "" || !isUUIDShaped(message.GetEventId()) {
		t.Fatalf("event_id = %q, want a fresh uuid", message.GetEventId())
	}
}

func TestToProtobufReplicaEventOmitsNilPhasesAndError(t *testing.T) {
	event := ReplicaEvent{
		InferenceServiceReplicaID: "replica-1",
		InferenceServiceID:        "service-1",
		DesiredStateRevision:      7,
		SpecFingerprint:           "fingerprint-1",
		TransitionID:              "transition-1",
		OccurredAt:                time.Date(2026, 9, 10, 12, 30, 5, 0, time.UTC),
		Kind:                      eventKindCancelledByNewerRevision,
		Message:                   "Cancelled by a newer revision",
	}
	message := ToProtobufReplicaEvent(event)
	if message.GetPhaseFrom() != platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED {
		t.Fatalf("phase_from = %v, want UNSPECIFIED (unset)", message.GetPhaseFrom())
	}
	if message.GetPhaseTo() != platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED {
		t.Fatalf("phase_to = %v, want UNSPECIFIED (unset)", message.GetPhaseTo())
	}
	if message.GetError() != nil {
		t.Fatalf("error = %+v, want nil", message.GetError())
	}
	if message.GetErrorReportId() != "" {
		t.Fatalf("error_report_id = %q, want empty", message.GetErrorReportId())
	}
}

func TestToProtobufReplicaEventGeneratesFreshEventIDs(t *testing.T) {
	event := ReplicaEvent{
		InferenceServiceReplicaID: "replica-1",
		DesiredStateRevision:      7,
		OccurredAt:                time.Now(),
		Kind:                      eventKindPhaseChanged,
	}
	first := ToProtobufReplicaEvent(event)
	second := ToProtobufReplicaEvent(event)
	if first.GetEventId() == "" || second.GetEventId() == "" {
		t.Fatal("event ids are empty")
	}
	if first.GetEventId() == second.GetEventId() {
		t.Fatalf("event ids collide: %q", first.GetEventId())
	}
}

func TestToProtobufReplicaEventFailsLoudlyOnAnUnknownPhaseName(t *testing.T) {
	// The domain carries contract names as strings; a typo must fail loudly
	// rather than silently map to 0.
	unknown := "INFERENCE_SERVICE_REPLICA_PHASE_NOT_A_PHASE"
	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("an unknown phase name did not fail loudly")
		}
		message, ok := recovered.(string)
		if !ok || !strings.Contains(message, "unknown inference service replica phase") {
			t.Fatalf("panic = %v, want the bad phase named", recovered)
		}
	}()
	ToProtobufReplicaEvent(ReplicaEvent{PhaseTo: &unknown, OccurredAt: time.Now()})
}

func TestReplicaEventKindsAreVerbatim(t *testing.T) {
	if eventKindPhaseChanged != "phase-changed" {
		t.Fatalf("phase-changed kind = %q", eventKindPhaseChanged)
	}
	if eventKindCancelledByNewerRevision != "cancelled-by-newer-revision" {
		t.Fatalf("cancelled kind = %q", eventKindCancelledByNewerRevision)
	}
}

func TestDiscardReplicaEvent(t *testing.T) {
	// The default sink keeps tests and the CLI working; the outbox replaces it.
	if err := discardReplicaEvent(context.Background(), ReplicaEvent{Kind: eventKindPhaseChanged}); err != nil {
		t.Fatalf("discardReplicaEvent() = %v, want nil", err)
	}
}

// isUUIDShaped checks the id is a uuid-shaped string (36 characters, four
// dashes) without pinning the test to one generator.
func isUUIDShaped(value string) bool {
	if len(value) != 36 {
		return false
	}
	return strings.Count(value, "-") == 4
}
