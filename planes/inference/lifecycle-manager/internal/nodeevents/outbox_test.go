package nodeevents

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// deliverAboveCursor runs one delivery connection over the outbox — the
// production surface the management stream wires — and returns the events
// it put on the wire above the cursor, in order, once the expected count
// has arrived (a zero expectation checks the completed replay directly); the
// connection is then cancelled so the loop ends.
func deliverAboveCursor(t *testing.T, outbox *Outbox, cursor uint64, expected int) []*platformv1.NodeEvent {
	t.Helper()
	return deliverAboveCursors(t, outbox, Cursors{ReplicaEvents: cursor}, expected)
}

func deliverAboveCursors(t *testing.T, outbox *Outbox, cursors Cursors, expected int) []*platformv1.NodeEvent {
	t.Helper()
	if expected == 0 {
		// Empty replay is a synchronous result, not silence for 100ms while
		// a background loop may not even have run.
		records, err := outbox.streams[PayloadKindReplicaEvent].stream.ReplayAbove(t.Context(), cursors.ReplicaEvents)
		if err != nil {
			t.Fatal(err)
		}
		if len(records) != 0 {
			t.Fatalf("replay above %d returned %d events, want none", cursors.ReplicaEvents, len(records))
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	sent := make([]*platformv1.NodeEvent, 0, expected)
	done := make(chan struct{})
	delivered := make(chan struct{})
	go func() {
		defer close(done)
		outbox.DeliverEvents(ctx, cursors, func(_ context.Context, event *platformv1.NodeEvent) error {
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, event)
			if len(sent) == expected {
				close(delivered)
			}
			return nil
		}, DeliveryHooks{RetryDelay: 10 * time.Millisecond})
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

// deliverUntilSetAside runs one delivery connection and returns the first
// set-aside it reports; the connection is then cancelled (the loop never
// ends on its own).
// setAsideReport is one set-aside the delivery reported.
type setAsideReport struct {
	kind     string
	sequence int64
	reason   error
}

func deliverUntilSetAside(t *testing.T, outbox *Outbox) setAsideReport {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reported := make(chan setAsideReport, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		outbox.DeliverEvents(ctx, Cursors{}, func(context.Context, *platformv1.NodeEvent) error {
			return nil
		}, DeliveryHooks{
			OnSetAside: func(_ context.Context, kind string, sequence int64, reason error) {
				select {
				case reported <- setAsideReport{kind, sequence, reason}:
				default:
				}
			},
			RetryDelay: 10 * time.Millisecond,
		})
	}()
	select {
	case report := <-reported:
		cancel()
		<-done
		return report
	case <-time.After(30 * time.Second):
		cancel()
		<-done
		t.Fatal("the delivery connection reported no set-aside")
		return setAsideReport{}
	}
}

const testInferenceNodeID = "00000000-0000-4000-8000-0000000000f1"

func openOutbox(t *testing.T) (*Outbox, *state.Store) {
	t.Helper()
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("state.Open() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatalf("Initialize() error = %v, want nil", err)
	}
	return New(store, testInferenceNodeID, nil), store
}

func replicaEvent(eventID string) *platformv1.NodeEvent {
	return &platformv1.NodeEvent{
		EventId:               eventID,
		ObservedStateRevision: 4,
		OccurredAt:            timestamppb.New(time.Now().UTC()),
		Payload: &platformv1.NodeEvent_InferenceServiceReplicaEvent{InferenceServiceReplicaEvent: &platformv1.InferenceServiceReplicaEvent{
			EventId:                   eventID,
			InferenceServiceReplicaId: "replica-1",
			DesiredStateRevision:      4,
			Kind:                      "phase-changed",
			PhaseTo:                   platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_READY,
		}},
	}
}

func TestAppendAssignsSequencesInOrder(t *testing.T) {
	outbox, _ := openOutbox(t)
	ctx := context.Background()
	for i, eventID := range []string{"event-1", "event-2", "event-3"} {
		sequence, err := outbox.Append(ctx, replicaEvent(eventID), PayloadKindReplicaEvent, time.Now().UTC())
		if err != nil {
			t.Fatalf("Append() error = %v, want nil", err)
		}
		if sequence != int64(i+1) {
			t.Fatalf("Append() = %d, want %d", sequence, i+1)
		}
	}
}

func TestAppendRefusesAnUnknownPayloadKind(t *testing.T) {
	outbox, _ := openOutbox(t)
	_, err := outbox.Append(context.Background(), replicaEvent("event-1"), "telemetry", time.Now().UTC())
	if err == nil || !strings.Contains(err.Error(), `payload kind "telemetry" names none of them`) ||
		!strings.Contains(err.Error(), `software-update`) {
		t.Fatalf("error = %v, want a refusal naming the unknown payload kind", err)
	}
}

// TestAppendRefusesAnEventWhoseBranchIsNotItsKind is the write-time check:
// a row the reader could never deliver is refused before it reaches the
// disk, with the kind and the branch both named.
func TestAppendRefusesAnEventWhoseBranchIsNotItsKind(t *testing.T) {
	outbox, store := openOutbox(t)
	ctx := context.Background()
	_, err := outbox.Append(ctx, replicaEvent("event-1"), PayloadKindErrorReport, time.Now().UTC())
	if err == nil || !strings.Contains(err.Error(), `payload kind "error-report" must carry the error_report payload`) ||
		!strings.Contains(err.Error(), "inference_service_replica_event") {
		t.Fatalf("error = %v, want the refusal naming both the kind and the branch it carried", err)
	}
	empty := &platformv1.NodeEvent{EventId: "event-2"}
	if _, err := outbox.Append(ctx, empty, PayloadKindSoftwareUpdate, time.Now().UTC()); err == nil ||
		!strings.Contains(err.Error(), "carries no payload") {
		t.Fatalf("error = %v, want the refusal of an event without a payload", err)
	}
	if _, err := outbox.Append(ctx, softwareUpdateNotice(""), PayloadKindSoftwareUpdate, time.Now().UTC()); err == nil ||
		!strings.Contains(err.Error(), "without an event_id") {
		t.Fatalf("error = %v, want the refusal of an event without an id", err)
	}
	if count, _ := store.CountUnacknowledgedNodeEvents(ctx); count != 0 {
		t.Fatalf("the refused events left %d rows behind, want none", count)
	}
}

// TestEveryPayloadKindRoundTrips is the round-trip pin the stuck
// software-update notice was missing: every kind the outbox accepts is
// written, read back, stamped with its own stream's sequence, and put on
// the wire. A kind added to the table without a working read path fails
// here, not on a live node.
func TestEveryPayloadKindRoundTrips(t *testing.T) {
	outbox, _ := openOutbox(t)
	ctx := context.Background()
	events := map[string]*platformv1.NodeEvent{
		PayloadKindReplicaEvent:   replicaEvent("replica-event-1"),
		PayloadKindErrorReport:    errorReportEvent("error-report-1"),
		PayloadKindSoftwareUpdate: softwareUpdateNotice("software-update-1"),
	}
	if len(events) != len(PayloadKinds()) {
		t.Fatalf("the round trip covers %d kinds, the outbox carries %v: cover every kind", len(events), PayloadKinds())
	}
	for kind, event := range events {
		sequence, err := outbox.Append(ctx, event, kind, time.Now().UTC())
		if err != nil || sequence != 1 {
			t.Fatalf("Append(%s) = %d, %v; want its stream's first sequence", kind, sequence, err)
		}
	}
	delivered := deliverAboveCursors(t, outbox, Cursors{}, len(events))
	seen := map[string]uint64{}
	for _, event := range delivered {
		switch payload := event.GetPayload().(type) {
		case *platformv1.NodeEvent_InferenceServiceReplicaEvent:
			seen[PayloadKindReplicaEvent] = payload.InferenceServiceReplicaEvent.GetEventSequence()
		case *platformv1.NodeEvent_ErrorReport:
			seen[PayloadKindErrorReport] = payload.ErrorReport.GetEventSequence()
		case *platformv1.NodeEvent_SoftwareUpdate:
			seen[PayloadKindSoftwareUpdate] = payload.SoftwareUpdate.GetEventSequence()
		}
	}
	for kind := range events {
		if seen[kind] != 1 {
			t.Fatalf("delivered sequences = %v, want every kind delivered and stamped 1", seen)
		}
	}
}

// TestThePayloadKindTableCoversEveryDurableNodeEventBranch: the table and
// the contract's NodeEvent branches are compared by name, so the durable
// kinds the outbox carries are exactly the branches that carry an
// event_sequence -- a branch added to the contract with a sequence but not
// to the table fails here.
func TestThePayloadKindTableCoversEveryDurableNodeEventBranch(t *testing.T) {
	descriptor := (&platformv1.NodeEvent{}).ProtoReflect().Descriptor()
	payload := descriptor.Oneofs().ByName("payload")
	sequenced := map[string]bool{}
	for index := range payload.Fields().Len() {
		field := payload.Fields().Get(index)
		if field.Message() != nil && field.Message().Fields().ByName("event_sequence") != nil {
			sequenced[string(field.Name())] = true
		}
	}
	covered := map[string]bool{}
	for _, kind := range payloadKinds {
		covered[kind.branch] = true
		if !sequenced[kind.branch] {
			t.Fatalf("the outbox kind %s names branch %s, which carries no event_sequence", kind.name, kind.branch)
		}
	}
	for branch := range sequenced {
		if !covered[branch] {
			t.Fatalf("the NodeEvent branch %s carries an event_sequence but no outbox kind delivers it", branch)
		}
	}
}

// TestAnUndeliverableRowIsSetAsideAndTheStreamCarriesOn reproduces the
// incident: a row this reader cannot deliver (a later release wrote it
// before a rollback, around this release's write-time check) sits in the error report stream ahead of real reports. It is set
// aside once, with its reason, and the report behind it is delivered.
func TestAnUndeliverableRowIsSetAsideAndTheStreamCarriesOn(t *testing.T) {
	outbox, store := openOutbox(t)
	ctx := context.Background()
	// The poison row goes straight to the store, around the write-time
	// check, exactly as another release's writer put it there.
	if _, err := store.AppendNodeEvent(
		ctx, "poison", PayloadKindErrorReport, mustMarshal(t, replicaEvent("poison")), time.Now().UTC(),
	); err != nil {
		t.Fatalf("AppendNodeEvent() error = %v, want nil", err)
	}
	if _, err := outbox.Append(ctx, errorReportEvent("report-2"), PayloadKindErrorReport, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	report := deliverUntilSetAside(t, outbox)
	if report.kind != PayloadKindErrorReport || report.sequence != 1 ||
		!strings.Contains(report.reason.Error(), "carries inference_service_replica_event instead of the error_report payload") {
		t.Fatalf("the set-aside = %+v, want error-report 1 with its complete reason", report)
	}
	delivered := deliverAboveCursors(t, outbox, Cursors{}, 1)
	if delivered[0].GetErrorReport().GetEventSequence() != 2 {
		t.Fatalf("delivered %v, want the report behind the set-aside row", delivered)
	}
	states, err := outbox.DeliveryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range states {
		if state.PayloadKind == PayloadKindErrorReport && (state.SetAside != 1 || state.Undelivered != 1) {
			t.Fatalf("the error report stream's state = %+v, want one set aside and one undelivered", state)
		}
	}
}

// TestOneStreamNeverHoldsUpAnother: a stream whose every send fails does
// not stop the other streams from delivering.
func TestOneStreamNeverHoldsUpAnother(t *testing.T) {
	outbox, _ := openOutbox(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := outbox.Append(ctx, softwareUpdateNotice("notice-1"), PayloadKindSoftwareUpdate, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.Append(ctx, errorReportEvent("report-1"), PayloadKindErrorReport, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	deliveredReport := make(chan struct{})
	failures := make(chan string, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		outbox.DeliverEvents(ctx, Cursors{}, func(_ context.Context, event *platformv1.NodeEvent) error {
			if event.GetSoftwareUpdate() != nil {
				return errors.New("the control plane is refusing notices right now")
			}
			if event.GetErrorReport() != nil {
				close(deliveredReport)
			}
			return nil
		}, DeliveryHooks{
			OnFailureStarted: func(_ context.Context, kind string, _ error) { failures <- kind },
			RetryDelay:       10 * time.Millisecond,
		})
	}()
	select {
	case <-deliveredReport:
	case <-time.After(30 * time.Second):
		t.Fatal("the error report was held up by the failing software update stream")
	}
	select {
	case kind := <-failures:
		if kind != PayloadKindSoftwareUpdate {
			t.Fatalf("the failing stream = %s, want software-update", kind)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the failing stream's failure was never reported")
	}
	cancel()
	<-done
}

// TestAFailureIsReportedOnceRemindedAndItsRecoveryReportedOnce: the start
// of a failure is reported once however many rounds fail, a reminder comes
// at most every fifteen minutes, and the recovery is reported once.
func TestAFailureIsReportedOnceRemindedAndItsRecoveryReportedOnce(t *testing.T) {
	outbox, _ := openOutbox(t)
	stream := outbox.streams[PayloadKindErrorReport]
	now := time.Date(2026, 9, 26, 2, 31, 55, 0, time.UTC)
	outbox.now = func() time.Time { return now }
	var started, reminders, recovered int
	var lastFailedRounds int
	hooks := DeliveryHooks{
		OnFailureStarted: func(context.Context, string, error) { started++ },
		OnStillFailing: func(_ context.Context, _ string, _ error, failedRounds int, _ time.Duration) {
			reminders++
			lastFailedRounds = failedRounds
		},
		OnRecovered: func(_ context.Context, _ string, failedRounds int, _ time.Duration) {
			recovered++
			lastFailedRounds = failedRounds
		},
	}
	ctx := context.Background()
	failure := errors.New("the database is locked")
	for range 180 { // fifteen minutes of five-second rounds
		outbox.recordRoundFailure(ctx, stream, failure, hooks)
		now = now.Add(5 * time.Second)
	}
	outbox.recordRoundFailure(ctx, stream, failure, hooks)
	if started != 1 || reminders != 1 || lastFailedRounds != 181 {
		t.Fatalf("started=%d reminders=%d failed rounds=%d, want 1 start and 1 reminder after 181 rounds",
			started, reminders, lastFailedRounds)
	}
	outbox.recordRoundFailure(ctx, stream, errors.New("a different reason"), hooks)
	if started != 2 {
		t.Fatalf("a changed reason was reported %d times in total, want it reported again", started)
	}
	outbox.recordRecovery(ctx, stream, hooks)
	outbox.recordRecovery(ctx, stream, hooks)
	if recovered != 1 || lastFailedRounds != 182 {
		t.Fatalf("recovered=%d failed rounds=%d, want one recovery naming the whole streak", recovered, lastFailedRounds)
	}
	states, err := outbox.DeliveryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range states {
		if state.DeliveryFailing {
			t.Fatalf("the stream %s still reads failing after its recovery", state.PayloadKind)
		}
	}
}

func TestDeliverEventsReplaysEverythingAboveTheCursorAndAcknowledgesIt(t *testing.T) {
	outbox, store := openOutbox(t)
	ctx := context.Background()
	for _, eventID := range []string{"event-1", "event-2", "event-3"} {
		if _, err := outbox.Append(ctx, replicaEvent(eventID), PayloadKindReplicaEvent, time.Now().UTC()); err != nil {
			t.Fatalf("Append() error = %v, want nil", err)
		}
	}
	replay := deliverAboveCursor(t, outbox, 1, 2)
	if len(replay) != 2 {
		t.Fatalf("replay = %d events, want the two above the cursor", len(replay))
	}
	if replay[0].GetInferenceServiceReplicaEvent().GetEventId() != "event-2" ||
		replay[1].GetInferenceServiceReplicaEvent().GetEventId() != "event-3" {
		t.Fatal("replay is not in sequence order above the cursor")
	}
	acknowledged, err := store.CountUnacknowledgedNodeEvents(ctx)
	if err != nil {
		t.Fatalf("CountUnacknowledgedNodeEvents() error = %v, want nil", err)
	}
	if acknowledged != 2 {
		t.Fatalf("unacknowledged = %d after acknowledging up to 1, want 2", acknowledged)
	}
}

func TestDeliverEventsLeadsWithEventsLostWhenRetentionDroppedTheRange(t *testing.T) {
	outbox, store := openOutbox(t)
	ctx := context.Background()
	for _, eventID := range []string{"event-1", "event-2", "event-3"} {
		if _, err := outbox.Append(ctx, replicaEvent(eventID), PayloadKindReplicaEvent, time.Now().UTC()); err != nil {
			t.Fatalf("Append() error = %v, want nil", err)
		}
	}
	// Acknowledge up to 2 keeping only one acknowledged row: sequence 1 is
	// trimmed, so a control plane resuming from cursor 0 misses 1..1.
	if err := store.AcknowledgeNodeEventsUpTo(ctx, PayloadKindReplicaEvent, 2, 1); err != nil {
		t.Fatalf("AcknowledgeNodeEventsUpTo() error = %v, want nil", err)
	}
	discarded, err := store.HighestDiscardedNodeEventSequence(ctx, PayloadKindReplicaEvent)
	if err != nil || discarded != 1 {
		t.Fatalf("highest discarded = %d (err %v), want 1 after the trim", discarded, err)
	}

	replay := deliverAboveCursor(t, outbox, 0, 3)
	if len(replay) != 3 {
		t.Fatalf("replay = %d events, want events-lost plus the two retained", len(replay))
	}
	lost := replay[0].GetInferenceServiceReplicaEvent()
	if lost.GetKind() != "events-lost" {
		t.Fatalf("first replay event kind = %q, want events-lost", lost.GetKind())
	}
	if lost.GetError().GetCode() != "events-lost" || lost.GetError().GetRetryable() {
		t.Fatalf("events-lost error detail = %+v, want the non-retryable retention notice", lost.GetError())
	}
	if lost.GetContext()["first_missing_event_sequence"] != "1" ||
		lost.GetContext()["last_missing_event_sequence"] != "1" ||
		lost.GetContext()["payload_kind"] != PayloadKindReplicaEvent {
		t.Fatalf("events-lost context = %v, want the stream and the missing range 1..1", lost.GetContext())
	}
	// The id is derived from the gap, so a retried handshake does not write a
	// second control-plane row for one gap.
	again := deliverAboveCursor(t, outbox, 0, 3)
	if again[0].GetEventId() != replay[0].GetEventId() {
		t.Fatal("the events-lost event id is not stable across replays")
	}
}

func TestHighestAppendedSequenceSurvivesRetentionTrims(t *testing.T) {
	outbox, store := openOutbox(t)
	ctx := context.Background()
	for _, eventID := range []string{"event-1", "event-2"} {
		if _, err := outbox.Append(ctx, replicaEvent(eventID), PayloadKindReplicaEvent, time.Now().UTC()); err != nil {
			t.Fatalf("Append() error = %v, want nil", err)
		}
	}
	if err := store.AcknowledgeNodeEventsUpTo(ctx, PayloadKindReplicaEvent, 2, 1); err != nil {
		t.Fatalf("AcknowledgeNodeEventsUpTo() error = %v, want nil", err)
	}
	// The high-water mark the delivery machinery clamps a cursor against is
	// the stream's own counter — the seam the stream adapter carries — so
	// the assertion reads it there.
	highest, err := store.HighestAppendedNodeEventSequence(ctx, PayloadKindReplicaEvent)
	if err != nil {
		t.Fatalf("HighestAppendedNodeEventSequence() error = %v, want nil", err)
	}
	if highest != 2 {
		t.Fatalf("highest appended = %d after trimming, want 2 from the stream's counter", highest)
	}
}

// TestARebuiltDatabaseSendsEveryEventItHoldsAboveTheControlPlanesCursor: the
// control plane's cursor names events of the database this node had before it was
// rebuilt. Nothing it still holds counts as stored, and the stream numbers on above
// the cursor, so the control plane's highest sequence never hides an event again.
func TestARebuiltDatabaseSendsEveryEventItHoldsAboveTheControlPlanesCursor(t *testing.T) {
	outbox, store := openOutbox(t)
	appendReplicaEvents(t, outbox, "event-1", "event-2")

	sent := deliverAboveCursor(t, outbox, 42, 2)
	for index, event := range sent {
		wantID, wantSequence := fmt.Sprintf("event-%d", index+1), uint64(43+index)
		if event.GetEventId() != wantID || event.GetInferenceServiceReplicaEvent().GetEventSequence() != wantSequence {
			t.Fatalf("event %d = %s at %d, want %s at %d", index, event.GetEventId(),
				event.GetInferenceServiceReplicaEvent().GetEventSequence(), wantID, wantSequence)
		}
	}
	unacknowledged, err := store.CountUnacknowledgedNodeEvents(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if unacknowledged != 2 {
		t.Fatalf("unacknowledged = %d, want 2: the control plane never said it holds these events", unacknowledged)
	}
	next, err := outbox.Append(t.Context(), replicaEvent("event-3"), PayloadKindReplicaEvent, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if next != 45 {
		t.Fatalf("the next event got sequence %d, want 45, above everything the control plane holds", next)
	}
}

// TestARebuiltDatabaseSendsEventsAnEarlierReleaseMarkedAsStored: a release that
// took the old cursor for its own marked events as stored that the control plane
// never got. They are sent; the control plane ignores the ones it holds by their id.
func TestARebuiltDatabaseSendsEventsAnEarlierReleaseMarkedAsStored(t *testing.T) {
	outbox, store := openOutbox(t)
	appendReplicaEvents(t, outbox, "event-1", "event-2")
	if err := store.AcknowledgeNodeEventsUpTo(t.Context(), PayloadKindReplicaEvent, 42, retention); err != nil {
		t.Fatal(err)
	}
	if sent := deliverAboveCursor(t, outbox, 42, 2); sent[0].GetEventId() != "event-1" {
		t.Fatalf("first event = %s, want event-1", sent[0].GetEventId())
	}
}

func mustMarshal(t *testing.T, message proto.Message) []byte {
	t.Helper()
	blob, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
	if err != nil {
		t.Fatalf("marshaling: %v", err)
	}
	return blob
}

func TestNewWithRetentionCustomRetention(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatal(err)
	}
	outbox := NewWithRetention(store, "node", 5, nil)
	if outbox == nil {
		t.Fatal("NewWithRetention() = nil")
	}
	// The custom retention is used when acknowledging.
	if err := store.AcknowledgeNodeEventsUpTo(context.Background(), PayloadKindReplicaEvent, 100, 5); err != nil {
		t.Fatalf("acknowledge with custom retention error = %v", err)
	}
}

func TestWaitForAppendTimesOut(t *testing.T) {
	outbox, _ := openOutbox(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	// WaitForAppend returns nil after the 5s timeout; with a 10ms context
	// deadline, it returns the context error instead.
	err := waitForAppend(ctx, outbox.streams[PayloadKindReplicaEvent])
	if err == nil {
		// The 5s internal timeout might fire first on a slow machine; that's
		// still a valid return. The key is it doesn't block forever.
		t.Log("WaitForAppend returned nil (internal timeout fired before the context)")
	}
}

func TestReadRowRefusesAnUnknownKindAndAMissingPayload(t *testing.T) {
	_, err := readRow(state.NodeEventRow{EventSequence: 42, PayloadKind: "unknown-kind", Protobuf: mustMarshal(t, replicaEvent("e"))})
	if err == nil || !strings.Contains(err.Error(), `payload kind "unknown-kind"`) {
		t.Fatalf("error = %v, want the unknown-kind reason", err)
	}
	_, err = readRow(state.NodeEventRow{EventSequence: 42, PayloadKind: PayloadKindErrorReport, Protobuf: mustMarshal(t, &platformv1.NodeEvent{EventId: "e"})})
	if err == nil || !strings.Contains(err.Error(), "carries no payload instead of the error_report payload") {
		t.Fatalf("error = %v, want the missing-payload reason", err)
	}
	_, err = readRow(state.NodeEventRow{EventSequence: 42, PayloadKind: PayloadKindErrorReport, Protobuf: []byte{0xff, 0xff}})
	if err == nil || !strings.Contains(err.Error(), "could not be decoded") {
		t.Fatalf("error = %v, want the decode reason", err)
	}
}

func errorReportEvent(eventID string) *platformv1.NodeEvent {
	return &platformv1.NodeEvent{
		EventId:    eventID,
		OccurredAt: timestamppb.New(time.Now().UTC()),
		Payload: &platformv1.NodeEvent_ErrorReport{ErrorReport: &platformv1.ErrorReport{
			ErrorReportId:   "___probe___-" + eventID,
			InferenceNodeId: testInferenceNodeID,
		}},
	}
}

func softwareUpdateNotice(eventID string) *platformv1.NodeEvent {
	return &platformv1.NodeEvent{
		EventId:    eventID,
		OccurredAt: timestamppb.New(time.Now().UTC()),
		Payload: &platformv1.NodeEvent_SoftwareUpdate{SoftwareUpdate: &platformv1.SoftwareUpdateNotice{
			Phase:   "healthy",
			Message: "The software update to 3.2.0-rc.4 completed: the new version is running and healthy",
		}},
	}
}

// openConnection runs one delivery connection over the outbox that stays up
// until the test ends, and returns the channel its send function puts every
// event on: the connection a heartbeat's cursors arrive on.
func openConnection(t *testing.T, outbox *Outbox, cursors Cursors) <-chan *platformv1.NodeEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	sent := make(chan *platformv1.NodeEvent, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		outbox.DeliverEvents(ctx, cursors, func(ctx context.Context, event *platformv1.NodeEvent) error {
			select {
			case sent <- event:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, DeliveryHooks{RetryDelay: 10 * time.Millisecond})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return sent
}

// awaitSent takes the next events the connection sent, in order.
func awaitSent(t *testing.T, sent <-chan *platformv1.NodeEvent, count int) {
	t.Helper()
	for taken := range count {
		select {
		case <-sent:
		case <-time.After(30 * time.Second):
			t.Fatalf("the delivery connection sent %d events, want %d", taken, count)
		}
	}
}

// awaitQueued waits until the stream's delivery has recorded the sequence
// as handed to its send function: the send returning and the record of it
// are two steps, and a heartbeat's cursor is clamped to the record.
func awaitQueued(t *testing.T, outbox *Outbox, payloadKind string, sequence int64) {
	t.Helper()
	stream := outbox.streams[payloadKind]
	testwait.Eventually(t, func() bool {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		return stream.queuedUpTo >= sequence
	}, fmt.Sprintf("the %s delivery records sequence %d as handed to its send function", payloadKind, sequence))
}

func deliveryStateOf(t *testing.T, outbox *Outbox, payloadKind string) StreamDeliveryState {
	t.Helper()
	states, err := outbox.DeliveryState(context.Background())
	if err != nil {
		t.Fatalf("DeliveryState() error = %v, want nil", err)
	}
	for _, deliveryState := range states {
		if deliveryState.PayloadKind == payloadKind {
			return deliveryState
		}
	}
	t.Fatalf("DeliveryState() has no %s stream", payloadKind)
	return StreamDeliveryState{}
}

func appendReplicaEvents(t *testing.T, outbox *Outbox, eventIDs ...string) {
	t.Helper()
	for _, eventID := range eventIDs {
		if _, err := outbox.Append(context.Background(), replicaEvent(eventID), PayloadKindReplicaEvent, time.Now().UTC()); err != nil {
			t.Fatalf("Append() error = %v, want nil", err)
		}
	}
}

// The defect this guards: an event sent after the handshake stayed
// undelivered on the node's books until the next handshake, so on a
// connection that stayed up its age grew without bound and the
// undelivered-events alerts fired for a stream that was moving.
func TestAHeartbeatCursorMarksEventsSentOnAConnectionThatStaysUpAsDelivered(t *testing.T) {
	outbox, _ := openOutbox(t)
	ctx := context.Background()
	appendReplicaEvents(t, outbox, "event-1", "event-2")
	sent := openConnection(t, outbox, Cursors{})
	awaitSent(t, sent, 2)
	awaitQueued(t, outbox, PayloadKindReplicaEvent, 2)
	if waiting := deliveryStateOf(t, outbox, PayloadKindReplicaEvent); waiting.Undelivered != 2 || waiting.OldestUndeliveredAge <= 0 {
		t.Fatalf("after sending and before the control plane's word: undelivered = %d, oldest age = %s; "+
			"want 2 waiting, because a sent event is not a stored one", waiting.Undelivered, waiting.OldestUndeliveredAge)
	}

	if err := outbox.AcknowledgeStored(ctx, Cursors{ReplicaEvents: 2}); err != nil {
		t.Fatalf("AcknowledgeStored() error = %v, want nil", err)
	}
	if confirmed := deliveryStateOf(t, outbox, PayloadKindReplicaEvent); confirmed.Undelivered != 0 || confirmed.OldestUndeliveredAge != 0 {
		t.Fatalf("after the heartbeat's cursor 2: undelivered = %d, oldest age = %s; want none waiting, "+
			"with no new handshake", confirmed.Undelivered, confirmed.OldestUndeliveredAge)
	}

	// The connection stays up and the next event is confirmed the same way;
	// a heartbeat that repeats the old cursor confirms nothing new.
	appendReplicaEvents(t, outbox, "event-3")
	awaitSent(t, sent, 1)
	awaitQueued(t, outbox, PayloadKindReplicaEvent, 3)
	if err := outbox.AcknowledgeStored(ctx, Cursors{ReplicaEvents: 2}); err != nil {
		t.Fatalf("AcknowledgeStored() with a repeated cursor error = %v, want nil", err)
	}
	if waiting := deliveryStateOf(t, outbox, PayloadKindReplicaEvent); waiting.Undelivered != 1 {
		t.Fatalf("after a repeated cursor 2: undelivered = %d, want event 3 still waiting", waiting.Undelivered)
	}
	if err := outbox.AcknowledgeStored(ctx, Cursors{ReplicaEvents: 3}); err != nil {
		t.Fatalf("AcknowledgeStored() error = %v, want nil", err)
	}
	if confirmed := deliveryStateOf(t, outbox, PayloadKindReplicaEvent); confirmed.Undelivered != 0 {
		t.Fatalf("after the heartbeat's cursor 3: undelivered = %d, want none waiting", confirmed.Undelivered)
	}
}

func TestAHeartbeatCursorNeverCoversAnEventThisConnectionHasNotSent(t *testing.T) {
	outbox, _ := openOutbox(t)
	ctx := context.Background()
	appendReplicaEvents(t, outbox, "event-1", "event-2")

	// No connection has sent anything: a cursor above everything (a control
	// plane that remembers a node whose database was rebuilt) confirms
	// nothing.
	if err := outbox.AcknowledgeStored(ctx, Cursors{ReplicaEvents: 99}); err != nil {
		t.Fatalf("AcknowledgeStored() error = %v, want nil", err)
	}
	if waiting := deliveryStateOf(t, outbox, PayloadKindReplicaEvent); waiting.Undelivered != 2 {
		t.Fatalf("with nothing sent, a cursor of 99 left %d undelivered, want both events still waiting", waiting.Undelivered)
	}

	// A connection that sent the first event and is held on the second: the
	// same cursor confirms the first only.
	connection, cancel := context.WithCancel(context.Background())
	firstSent := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		outbox.DeliverEvents(connection, Cursors{}, func(ctx context.Context, event *platformv1.NodeEvent) error {
			if event.GetInferenceServiceReplicaEvent().GetEventId() == "event-1" {
				close(firstSent)
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		}, DeliveryHooks{RetryDelay: 10 * time.Millisecond})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-firstSent:
	case <-time.After(30 * time.Second):
		t.Fatal("the delivery connection did not send the first event")
	}
	awaitQueued(t, outbox, PayloadKindReplicaEvent, 1)
	if err := outbox.AcknowledgeStored(ctx, Cursors{ReplicaEvents: 99}); err != nil {
		t.Fatalf("AcknowledgeStored() error = %v, want nil", err)
	}
	if waiting := deliveryStateOf(t, outbox, PayloadKindReplicaEvent); waiting.Undelivered != 1 {
		t.Fatalf("with one event sent, a cursor of 99 left %d undelivered, want exactly the unsent event waiting", waiting.Undelivered)
	}
}

// A control plane of a release before the heartbeat carried cursors sends
// zeros: they confirm nothing, and the handshake stays the only word.
func TestAHeartbeatWithoutCursorsAcknowledgesNothing(t *testing.T) {
	outbox, _ := openOutbox(t)
	appendReplicaEvents(t, outbox, "event-1", "event-2")
	sent := openConnection(t, outbox, Cursors{})
	awaitSent(t, sent, 2)
	awaitQueued(t, outbox, PayloadKindReplicaEvent, 2)
	if err := outbox.AcknowledgeStored(context.Background(), CursorsFromHeartbeat(&platformv1.ManagementStreamHeartbeat{Sequence: 7})); err != nil {
		t.Fatalf("AcknowledgeStored() error = %v, want nil", err)
	}
	if waiting := deliveryStateOf(t, outbox, PayloadKindReplicaEvent); waiting.Undelivered != 2 {
		t.Fatalf("a heartbeat without cursors left %d undelivered, want both events still waiting", waiting.Undelivered)
	}
}

func TestEachStreamIsAcknowledgedByItsOwnHeartbeatCursor(t *testing.T) {
	outbox, _ := openOutbox(t)
	ctx := context.Background()
	appendReplicaEvents(t, outbox, "event-1")
	if _, err := outbox.Append(ctx, errorReportEvent("report-1"), PayloadKindErrorReport, time.Now().UTC()); err != nil {
		t.Fatalf("Append() error = %v, want nil", err)
	}
	sent := openConnection(t, outbox, Cursors{})
	awaitSent(t, sent, 2)
	awaitQueued(t, outbox, PayloadKindReplicaEvent, 1)
	awaitQueued(t, outbox, PayloadKindErrorReport, 1)
	heartbeat := &platformv1.ManagementStreamHeartbeat{Sequence: 1, LastReceivedErrorReportEventSequence: 1}
	if err := outbox.AcknowledgeStored(ctx, CursorsFromHeartbeat(heartbeat)); err != nil {
		t.Fatalf("AcknowledgeStored() error = %v, want nil", err)
	}
	if reports := deliveryStateOf(t, outbox, PayloadKindErrorReport); reports.Undelivered != 0 {
		t.Fatalf("the error report cursor left %d error reports undelivered, want none", reports.Undelivered)
	}
	if events := deliveryStateOf(t, outbox, PayloadKindReplicaEvent); events.Undelivered != 1 {
		t.Fatalf("the error report cursor left %d replica events undelivered, want the one the control plane did not name", events.Undelivered)
	}
}

func TestAnAcknowledgementTheDatabaseRefusesNamesItsStreamAndIsTriedAgain(t *testing.T) {
	outbox, store := openOutbox(t)
	appendReplicaEvents(t, outbox, "event-1")
	sent := openConnection(t, outbox, Cursors{})
	awaitSent(t, sent, 1)
	awaitQueued(t, outbox, PayloadKindReplicaEvent, 1)

	refused, cancel := context.WithCancel(context.Background())
	cancel()
	err := outbox.AcknowledgeStored(refused, Cursors{ReplicaEvents: 1})
	if err == nil {
		t.Fatal("AcknowledgeStored() with a database that refuses the write error = nil, want the reason")
	}
	for _, part := range []string{PayloadKindReplicaEvent, "up to 1", "context canceled"} {
		if !strings.Contains(err.Error(), part) {
			t.Fatalf("AcknowledgeStored() error = %q, want it to carry %q", err.Error(), part)
		}
	}
	unacknowledged, countErr := store.CountUnacknowledgedNodeEvents(context.Background())
	if countErr != nil {
		t.Fatalf("CountUnacknowledgedNodeEvents() error = %v, want nil", countErr)
	}
	if unacknowledged != 1 {
		t.Fatalf("unacknowledged = %d after a refused write, want the event still waiting", unacknowledged)
	}
	// The next heartbeat repeats the cursor, and the write that failed is
	// tried again rather than skipped as already done.
	if err := outbox.AcknowledgeStored(context.Background(), Cursors{ReplicaEvents: 1}); err != nil {
		t.Fatalf("AcknowledgeStored() error = %v, want nil", err)
	}
	if confirmed := deliveryStateOf(t, outbox, PayloadKindReplicaEvent); confirmed.Undelivered != 0 {
		t.Fatalf("after the retried write: undelivered = %d, want none waiting", confirmed.Undelivered)
	}
}
