package nodeevents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/sequenceddelivery"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// retention is how many delivered events each stream keeps on disk so a
// control plane resuming from an older cursor can still be served; beyond
// this the gap becomes an events-lost event rather than a silent hole.
const retention = 10_000

// unacknowledgedWarningRows is how many unacknowledged rows the outbox may
// hold before it says so. retention only ever trims acknowledged rows, so the
// growth must be visible before the disk answers for it.
const unacknowledgedWarningRows = 50_000

// unacknowledgedCheckInterval is how many appends pass between two counts of
// the unacknowledged rows; the first append of a process always counts.
const unacknowledgedCheckInterval = 1000

// DefaultStillFailingReminder is how often a delivery failure that has not
// cleared is reported again: once when it starts, then once per interval
// with the number of failed rounds since, never once per retry.
const DefaultStillFailingReminder = 15 * time.Minute

// The payload kinds the outbox carries. Each names one branch of
// NodeEvent.payload and one event stream: every kind is numbered, delivered,
// acknowledged, and retried on its own, so one kind never holds up another.
const (
	PayloadKindErrorReport    = "error-report"
	PayloadKindReplicaEvent   = "inference-service-replica-event"
	PayloadKindSoftwareUpdate = "software-update"
)

// payloadKind is everything the outbox knows about one kind, in one place:
// the NodeEvent branch it names, how to recognise that branch, and how to
// stamp the stream's sequence onto it. Writing and reading both go through
// this table, so the two can never disagree about which kinds exist -- the
// defect that once let a node write a software-update notice its own reader
// then refused forever.
type payloadKind struct {
	name string
	// branch is the NodeEvent.payload field name, for messages.
	branch string
	// stamp sets the sequence on the message's branch and reports whether
	// the message carries this kind's branch at all.
	stamp func(event *platformv1.NodeEvent, sequence uint64) bool
}

var payloadKinds = []payloadKind{
	{
		name:   PayloadKindErrorReport,
		branch: "error_report",
		stamp: func(event *platformv1.NodeEvent, sequence uint64) bool {
			payload, ok := event.GetPayload().(*platformv1.NodeEvent_ErrorReport)
			if ok && payload.ErrorReport != nil {
				payload.ErrorReport.EventSequence = sequence
				return true
			}
			return false
		},
	},
	{
		name:   PayloadKindReplicaEvent,
		branch: "inference_service_replica_event",
		stamp: func(event *platformv1.NodeEvent, sequence uint64) bool {
			payload, ok := event.GetPayload().(*platformv1.NodeEvent_InferenceServiceReplicaEvent)
			if ok && payload.InferenceServiceReplicaEvent != nil {
				payload.InferenceServiceReplicaEvent.EventSequence = sequence
				return true
			}
			return false
		},
	},
	{
		name:   PayloadKindSoftwareUpdate,
		branch: "software_update",
		stamp: func(event *platformv1.NodeEvent, sequence uint64) bool {
			payload, ok := event.GetPayload().(*platformv1.NodeEvent_SoftwareUpdate)
			if ok && payload.SoftwareUpdate != nil {
				payload.SoftwareUpdate.EventSequence = sequence
				return true
			}
			return false
		},
	},
}

func lookupPayloadKind(name string) (payloadKind, bool) {
	for _, kind := range payloadKinds {
		if kind.name == name {
			return kind, true
		}
	}
	return payloadKind{}, false
}

// PayloadKinds lists the kinds the outbox carries, sorted: one event stream
// each.
func PayloadKinds() []string {
	names := make([]string, 0, len(payloadKinds))
	for _, kind := range payloadKinds {
		names = append(names, kind.name)
	}
	sort.Strings(names)
	return names
}

// quotedList renders a vocabulary for a refusal message: quoted names,
// comma-separated, "and" before the last.
func quotedList(values []string) string {
	if len(values) == 1 {
		return fmt.Sprintf("%q", values[0])
	}
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, fmt.Sprintf("%q", value))
	}
	return strings.Join(quoted[:len(quoted)-1], ", ") + " and " + quoted[len(quoted)-1]
}

// payloadBranchName is the NodeEvent.payload branch a message carries, for
// refusal messages; empty when it carries none.
func payloadBranchName(event *platformv1.NodeEvent) string {
	if event == nil {
		return ""
	}
	message := event.ProtoReflect()
	field := message.WhichOneof(message.Descriptor().Oneofs().ByName("payload"))
	if field == nil {
		return ""
	}
	return string(field.Name())
}

// validateForAppend is the write-time check: the kind is one the outbox
// carries, and the event carries exactly that kind's payload branch, with
// an id. A message that fails it is refused before it reaches the disk, so
// the reader never meets a row it cannot deliver because of how it was
// written.
func validateForAppend(event *platformv1.NodeEvent, kindName string) (payloadKind, error) {
	kind, known := lookupPayloadKind(kindName)
	if !known {
		return payloadKind{}, fmt.Errorf(
			"the outbox carries only %s, and payload kind %q names none of them",
			quotedList(PayloadKinds()), kindName)
	}
	if event.GetEventId() == "" {
		return payloadKind{}, fmt.Errorf("a %s node event without an event_id cannot be appended to the outbox", kindName)
	}
	probe := proto.Clone(event).(*platformv1.NodeEvent) //nolint:forcetypeassert // Clone returns the type it was given
	if !kind.stamp(probe, 0) {
		branch := payloadBranchName(event)
		if branch == "" {
			branch = "no payload"
		}
		return payloadKind{}, fmt.Errorf(
			"a node event of payload kind %q must carry the %s payload, and this one carries %s; "+
				"refusing to append a row the outbox could never deliver",
			kindName, kind.branch, branch)
	}
	return kind, nil
}

// eventsLostEventIDNamespace derives events-lost event ids from the gap: a
// node that cannot reach the control plane retries the handshake, and a random
// id would write one control-plane row per attempt for one gap.
var eventsLostEventIDNamespace = uuid.MustParse("0d7b58e3-4f0f-5a25-9c8b-2a3f0d1e6b47")

// nodeEventStore is the durable state the outbox reads and writes.
type nodeEventStore interface {
	AppendNodeEvent(ctx context.Context, eventID, payloadKind string, nodeEventProtobuf []byte, occurredAt time.Time) (int64, error)
	ListNodeEventsAbove(ctx context.Context, payloadKind string, eventSequence int64) ([]state.NodeEventRow, error)
	AcknowledgeNodeEventsUpTo(ctx context.Context, payloadKind string, eventSequence int64, retention int) error
	SetAsideNodeEvent(ctx context.Context, payloadKind string, eventSequence int64, reason string) error
	ContinueNodeEventsAbove(ctx context.Context, payloadKind string, eventSequence int64) error
	CountUnacknowledgedNodeEvents(ctx context.Context) (int, error)
	NodeEventStreamStatistics(ctx context.Context) ([]state.NodeEventStreamStatistics, error)
	HighestDiscardedNodeEventSequence(ctx context.Context, payloadKind string) (int64, error)
	HighestAppendedNodeEventSequence(ctx context.Context, payloadKind string) (int64, error)
}

// phaseTransitionStore is the combined-write seam the outbox's atomic
// phase-transition append runs through: one transaction carrying the
// replica's phase row, the outbox event, and the audit ledger row.
// Satisfied by *state.Store; a store without it (a test fake) refuses the
// atomic append loudly rather than falling back to separate writes.
type phaseTransitionStore interface {
	RecordInferenceServiceReplicaPhaseTransition(
		ctx context.Context, replicaID, phase string,
		event state.NodeEventAppend,
		auditRow audit.PreparedRecord,
	) (int64, error)
}

// outboxRecord is one outbox row at the sequenced-delivery boundary: the
// event with its assigned sequence stamped on the payload branch. The
// events-lost record carries sequence 0 — it is a statement about the
// missing sequences, not one of them. A row the reader could not turn back
// into a deliverable event carries the reason in undeliverable instead of
// an event, so the delivery sets it aside rather than failing on it.
type outboxRecord struct {
	event         *platformv1.NodeEvent
	payloadKind   string
	occurredAt    time.Time
	sequence      int64
	undeliverable error
}

// streamStore adapts one stream of the outbox's store to the unified
// sequenced-delivery machinery: the append marshals (the blob never carries
// a sequence — the column is the only place the value lives, and the reader
// stamps it onto the message), the read decodes and stamps, and the
// acknowledge keeps this stream's retention trimming.
type streamStore struct {
	store       nodeEventStore
	payloadKind string
	retention   int
}

// Append durably appends one event and returns the sequence its stream
// assigned.
func (a streamStore) Append(ctx context.Context, record outboxRecord) (int64, error) {
	blob, err := proto.MarshalOptions{Deterministic: true}.Marshal(record.event)
	if err != nil {
		return 0, fmt.Errorf("could not serialize a node event for the outbox: %w", err)
	}
	return a.store.AppendNodeEvent(ctx, record.event.GetEventId(), a.payloadKind, blob, record.occurredAt)
}

// ReadAbove returns every retained, deliverable event of this stream above
// the sequence, oldest first, with the stored sequence stamped onto the
// payload branch. A row that cannot be decoded, or whose message does not
// carry its kind's branch, is returned marked undeliverable: the delivery
// sets it aside and carries on, instead of every round failing on it.
func (a streamStore) ReadAbove(ctx context.Context, sequence int64) ([]outboxRecord, error) {
	rows, err := a.store.ListNodeEventsAbove(ctx, a.payloadKind, sequence)
	if err != nil {
		return nil, err
	}
	records := make([]outboxRecord, 0, len(rows))
	for _, row := range rows {
		event, readErr := readRow(row)
		records = append(records, outboxRecord{
			event:         event,
			payloadKind:   row.PayloadKind,
			sequence:      row.EventSequence,
			undeliverable: readErr,
		})
	}
	return records, nil
}

// readRow decodes one stored row and stamps its sequence, or says why the
// row can never be delivered.
func readRow(row state.NodeEventRow) (*platformv1.NodeEvent, error) {
	event := &platformv1.NodeEvent{}
	if err := proto.Unmarshal(row.Protobuf, event); err != nil {
		return nil, fmt.Errorf("the stored %s event %d could not be decoded: %w", row.PayloadKind, row.EventSequence, err)
	}
	kind, known := lookupPayloadKind(row.PayloadKind)
	if !known {
		return nil, fmt.Errorf("the stored event %d has payload kind %q; this release carries only %s",
			row.EventSequence, row.PayloadKind, quotedList(PayloadKinds()))
	}
	if !kind.stamp(event, uint64(row.EventSequence)) { //nolint:gosec // a stored event sequence is positive (the table's CHECK), so the conversion is lossless
		branch := payloadBranchName(event)
		if branch == "" {
			branch = "no payload"
		}
		return nil, fmt.Errorf("the stored %s event %d carries %s instead of the %s payload its kind names",
			row.PayloadKind, row.EventSequence, branch, kind.branch)
	}
	return event, nil
}

// HighestSequenced is the highest sequence this stream ever assigned.
func (a streamStore) HighestSequenced(ctx context.Context) (int64, error) {
	return a.store.HighestAppendedNodeEventSequence(ctx, a.payloadKind)
}

// HighestDiscarded is the highest sequence retention deleted from this
// stream.
func (a streamStore) HighestDiscarded(ctx context.Context) (int64, error) {
	return a.store.HighestDiscardedNodeEventSequence(ctx, a.payloadKind)
}

// AcknowledgeUpTo persists the control plane's cursor for this stream and
// trims its acknowledged rows beyond the retention.
func (a streamStore) AcknowledgeUpTo(ctx context.Context, sequence int64) error {
	return a.store.AcknowledgeNodeEventsUpTo(ctx, a.payloadKind, sequence, a.retention)
}

// SetAside marks one event of this stream as one that can never be
// delivered.
func (a streamStore) SetAside(ctx context.Context, sequence int64, reason string) error {
	return a.store.SetAsideNodeEvent(ctx, a.payloadKind, sequence, reason)
}

// ContinueAbove numbers this stream's events on above the sequence.
func (a streamStore) ContinueAbove(ctx context.Context, sequence int64) error {
	return a.store.ContinueNodeEventsAbove(ctx, a.payloadKind, sequence)
}

// eventStream is one payload kind's stream and its delivery health, which
// outlives any one connection: a failure that persists across reconnects is
// one failure, reported once.
type eventStream struct {
	kind     payloadKind
	stream   *sequenceddelivery.Stream[outboxRecord]
	appended chan struct{}

	mu               sync.Mutex
	failingSince     time.Time
	failedRounds     int
	lastReminderAt   time.Time
	reportedFailure  string
	setAsideReported int
	// queuedUpTo is the highest sequence the current connection's delivery
	// has handed to its send function, 0 before it handed any; a new
	// connection's delivery starts it again.
	queuedUpTo int64
	// acknowledgedUpTo is the highest sequence a heartbeat's cursor has
	// already marked delivered on the current connection, so a heartbeat
	// that repeats a cursor costs no database write.
	acknowledgedUpTo int64
}

// Outbox appends events durably and replays them above the control plane's
// cursors, one stream per payload kind. One cursor per stream is persisted
// (acknowledged) and one is not: what a given connection has already sent is
// an in-memory high-water mark in the delivery loop, because a message on a
// wire is not a message the control plane stored. The persisted cursor moves
// only on the control plane's word: its ControlHello at the handshake, and
// its heartbeats while the connection stays up (AcknowledgeStored).
type Outbox struct {
	streams           map[string]*eventStream
	store             nodeEventStore
	inferenceNodeID   string
	log               *slog.Logger
	mu                sync.Mutex
	appendsUntilCount int
	// now is the clock the delivery health reads; tests replace it.
	now func() time.Time
}

// New creates the outbox with the default retention.
func New(store nodeEventStore, inferenceNodeID string, logger *slog.Logger) *Outbox {
	return newOutbox(store, inferenceNodeID, retention, logger)
}

// NewWithRetention creates the outbox with an explicit retention, for tests.
func NewWithRetention(store nodeEventStore, inferenceNodeID string, retention int, logger *slog.Logger) *Outbox {
	return newOutbox(store, inferenceNodeID, retention, logger)
}

func newOutbox(store nodeEventStore, inferenceNodeID string, retention int, logger *slog.Logger) *Outbox {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	outbox := &Outbox{
		streams:         map[string]*eventStream{},
		store:           store,
		inferenceNodeID: inferenceNodeID,
		log:             logger,
		now:             time.Now,
		// appendsUntilCount starts at zero so the first append of this
		// process counts.
	}
	for _, kind := range payloadKinds {
		kindName := kind.name
		outbox.streams[kindName] = &eventStream{
			kind:     kind,
			appended: make(chan struct{}, 1),
			stream: sequenceddelivery.NewStream(sequenceddelivery.StreamOptions[outboxRecord]{
				Store: streamStore{store: store, payloadKind: kindName, retention: retention},
				Vocabulary: sequenceddelivery.Vocabulary{
					ReplayAction:      "replay this inference node's " + kindName + " events from",
					AcknowledgeAction: "acknowledge this inference node's " + kindName + " events up to",
					Producer:          "this node's " + kindName + " event stream",
					Record:            "a " + kindName + " event this node appended",
					CursorAboveHighest: func(cursor, highest uint64) {
						logger.WarnContext(context.Background(),
							"the control plane resumes one of this inference node's event streams from a "+
								"cursor above the highest sequence this node has ever appended to it: this "+
								"node's local database was rebuilt. Every event the node holds is sent again, "+
								"numbered above that cursor; the control plane ignores the ones it already has",
							"payload_kind", kindName,
							"last_received_event_sequence", cursor,
							"highest_appended_event_sequence", highest,
						)
					},
				},
				SequenceOf: func(record outboxRecord) int64 { return record.sequence },
				GapRecord: func(firstMissing, lastMissing int64) outboxRecord {
					return outboxRecord{
						event:       outbox.eventsLostEvent(kindName, firstMissing, lastMissing),
						payloadKind: PayloadKindReplicaEvent,
					}
				},
				Logger: logger,
			}),
		}
	}
	return outbox
}

// Append durably appends one node event to its kind's stream and returns
// the sequence the stream assigned. The event is checked first: its kind
// must be one the outbox carries and its payload must be that kind's
// branch, so nothing reaches the disk that the reader would refuse. The
// stored blob never carries a sequence: the column is the only place the
// value lives, and the reader stamps it onto the message.
func (o *Outbox) Append(
	ctx context.Context,
	nodeEvent *platformv1.NodeEvent,
	payloadKind string,
	occurredAt time.Time,
) (int64, error) {
	if _, err := validateForAppend(nodeEvent, payloadKind); err != nil {
		return 0, err
	}
	stream := o.streams[payloadKind]
	sequence, err := stream.stream.Append(ctx, outboxRecord{
		event:       nodeEvent,
		payloadKind: payloadKind,
		occurredAt:  occurredAt,
	})
	if err != nil {
		return 0, err
	}
	o.signalAppend(ctx, stream)
	return sequence, nil
}

// AppendReplicaPhaseTransition durably records one replica phase transition
// as one unit: the replica's phase row, this outbox event, and the audit
// ledger row that records the transition commit in ONE transaction — a
// phase change without its event, or without its ledger row, rolls back
// together (the dual-write rule of docs/architecture/audit-log.md: one transition, one
// ledger row, one outbox event, same transaction; this outbox remains the
// event delivery mechanism). The event is checked exactly as Append checks
// it, and the append signal and the unacknowledged bookkeeping run exactly
// as Append's do.
func (o *Outbox) AppendReplicaPhaseTransition(
	ctx context.Context,
	replicaID, phase string,
	nodeEvent *platformv1.NodeEvent,
	payloadKind string,
	occurredAt time.Time,
	auditRow audit.PreparedRecord,
) (int64, error) {
	if _, err := validateForAppend(nodeEvent, payloadKind); err != nil {
		return 0, err
	}
	blob, err := proto.MarshalOptions{Deterministic: true}.Marshal(nodeEvent)
	if err != nil {
		return 0, fmt.Errorf("could not serialize a node event for the outbox: %w", err)
	}
	transitionStore, ok := o.store.(phaseTransitionStore)
	if !ok {
		return 0, fmt.Errorf(
			"this outbox's store cannot record a replica phase transition atomically: it does not " +
				"provide the combined phase-row/event/audit-row write the dual-write seam needs")
	}
	sequence, err := transitionStore.RecordInferenceServiceReplicaPhaseTransition(
		ctx, replicaID, phase,
		state.NodeEventAppend{
			EventID:     nodeEvent.GetEventId(),
			PayloadKind: payloadKind,
			Protobuf:    blob,
			OccurredAt:  occurredAt,
		},
		auditRow,
	)
	if err != nil {
		return 0, err
	}
	o.signalAppend(ctx, o.streams[payloadKind])
	return sequence, nil
}

func (o *Outbox) signalAppend(ctx context.Context, stream *eventStream) {
	select {
	case stream.appended <- struct{}{}:
	default:
	}
	if err := o.reportAnOutboxTheControlPlaneIsNotDraining(ctx); err != nil {
		o.log.WarnContext(ctx, "could not count the unacknowledged node events", "error", err.Error())
	}
}

// waitForAppend blocks until something new is appended to the stream, the
// wait times out so a second process appending to the same file is still
// noticed, or the context ends.
func waitForAppend(ctx context.Context, stream *eventStream) error {
	select {
	case <-stream.appended:
		return nil
	case <-time.After(5 * time.Second):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Cursors are the control plane's per-stream cursors from ControlHello: the
// highest sequence of each stream it has stored for this node.
type Cursors struct {
	ReplicaEvents   uint64
	ErrorReports    uint64
	SoftwareUpdates uint64
}

// CursorsFromHeartbeat reads the per-stream cursors the control plane's
// heartbeat carries: what it holds of each stream now, 0 from a control
// plane of a release before the heartbeat carried them.
func CursorsFromHeartbeat(heartbeat *platformv1.ManagementStreamHeartbeat) Cursors {
	return Cursors{
		ReplicaEvents:   heartbeat.GetLastReceivedInferenceServiceReplicaEventSequence(),
		ErrorReports:    heartbeat.GetLastReceivedErrorReportEventSequence(),
		SoftwareUpdates: heartbeat.GetLastReceivedSoftwareUpdateEventSequence(),
	}
}

// CursorsFromControlHello reads the per-stream cursors the control plane
// sent.
func CursorsFromControlHello(hello *platformv1.ControlHello) Cursors {
	return Cursors{
		ReplicaEvents:   hello.GetLastReceivedInferenceServiceReplicaEventSequence(),
		ErrorReports:    hello.GetLastReceivedErrorReportEventSequence(),
		SoftwareUpdates: hello.GetLastReceivedSoftwareUpdateEventSequence(),
	}
}

func (c Cursors) of(payloadKind string) uint64 {
	switch payloadKind {
	case PayloadKindReplicaEvent:
		return c.ReplicaEvents
	case PayloadKindErrorReport:
		return c.ErrorReports
	case PayloadKindSoftwareUpdate:
		return c.SoftwareUpdates
	default:
		return 0
	}
}

// DeliveryHooks is how one connection's delivery over this outbox reports
// what an operator must hear about. Each is called once per occurrence,
// never once per retry: a failure is reported when it starts (and again
// only if its reason changes), a reminder at most every
// StillFailingReminder while it lasts, and its end once. The send function is passed separately
// because it owns the connection's outbound queue.
type DeliveryHooks struct {
	// OnFailureStarted is called when a stream's delivery starts failing,
	// or keeps failing for a different reason than the one reported.
	OnFailureStarted func(ctx context.Context, payloadKind string, err error)
	// OnStillFailing is called at most every fifteen minutes while a
	// stream's delivery keeps failing, with the rounds failed since it
	// started and how long ago that was.
	OnStillFailing func(ctx context.Context, payloadKind string, err error, failedRounds int, failingFor time.Duration)
	// OnRecovered is called when a failing stream delivers again.
	OnRecovered func(ctx context.Context, payloadKind string, failedRounds int, failedFor time.Duration)
	// OnSetAside is called once for every event the delivery set aside
	// because it can never be delivered.
	OnSetAside func(ctx context.Context, payloadKind string, eventSequence int64, reason error)
	// RetryDelay is the wait after the first failed round; it doubles per
	// further failure up to MaxRetryDelay.
	RetryDelay    time.Duration
	MaxRetryDelay time.Duration
	// StillFailingReminder is how often OnStillFailing is called while a
	// failure lasts; zero means DefaultStillFailingReminder.
	StillFailingReminder time.Duration
}

// DeliverEvents runs one connection's delivery over this outbox: one
// independent loop per stream (the unified loop from
// internal/sequenceddelivery), each replaying above its own cursor and then
// delivering incrementally. It returns when every loop has ended — the
// context ending or the send reporting the stream closed. It never
// acknowledges: what a connection has sent is not what the control plane
// stored; the durable cursors move only when the control plane states them,
// in the handshake and in its heartbeats (AcknowledgeStored).
//
// The loops run under a sync.WaitGroup rather than errgroup: errgroup's
// first-error cancellation would let one stream's failure stop the others,
// which is exactly what the separate streams exist to prevent. A loop never
// returns an error; it ends only with its connection.
func (o *Outbox) DeliverEvents(
	ctx context.Context,
	cursors Cursors,
	send func(context.Context, *platformv1.NodeEvent) error,
	hooks DeliveryHooks,
) {
	var loops sync.WaitGroup
	for _, kind := range payloadKinds {
		stream := o.streams[kind.name]
		loops.Go(func() {
			o.deliverStream(ctx, stream, cursors.of(kind.name), send, hooks)
		})
	}
	loops.Wait()
}

func (o *Outbox) deliverStream(
	ctx context.Context,
	stream *eventStream,
	cursor uint64,
	send func(context.Context, *platformv1.NodeEvent) error,
	hooks DeliveryHooks,
) {
	kindName := stream.kind.name
	stream.mu.Lock()
	stream.queuedUpTo = 0
	stream.acknowledgedUpTo = 0
	stream.mu.Unlock()
	sequenceddelivery.Deliver(ctx, stream.stream, cursor, sequenceddelivery.Loop[outboxRecord]{
		Send: func(ctx context.Context, record outboxRecord) error {
			if record.undeliverable != nil {
				return sequenceddelivery.Undeliverable(record.sequence, record.undeliverable)
			}
			if err := send(ctx, record.event); err != nil {
				return err
			}
			stream.mu.Lock()
			stream.queuedUpTo = max(stream.queuedUpTo, record.sequence)
			stream.mu.Unlock()
			return nil
		},
		WaitForAppend: func(ctx context.Context) error { return waitForAppend(ctx, stream) },
		OnRoundFailure: func(ctx context.Context, err error, _ int) {
			o.recordRoundFailure(ctx, stream, err, hooks)
		},
		OnRecovered: func(ctx context.Context, _ int) {
			o.recordRecovery(ctx, stream, hooks)
		},
		OnSetAside: func(ctx context.Context, record outboxRecord, reason *sequenceddelivery.UndeliverableError) {
			stream.mu.Lock()
			stream.setAsideReported++
			stream.mu.Unlock()
			if hooks.OnSetAside != nil {
				hooks.OnSetAside(ctx, kindName, record.sequence, reason.Reason)
			}
		},
		RetryDelay:    hooks.RetryDelay,
		MaxRetryDelay: hooks.MaxRetryDelay,
	})
}

// AcknowledgeStored marks as delivered what the control plane says it holds
// while a connection stays up: the cursors of one of its heartbeats. Without
// it an event sent after the handshake stays undelivered on the node's books
// until the next handshake, however long the connection lasts, and its age
// reads as a stream that stopped.
//
// Each stream is acknowledged up to its cursor, and never past the highest
// event the current connection handed to its send function: the control
// plane's cursor is the highest sequence it holds, and a node whose database
// was rebuilt numbers its events again from 1, below a cursor that speaks of
// events it no longer has. The clamp keeps "the control plane stated it"
// from ever covering an event this connection has not sent. A cursor a
// heartbeat repeats costs nothing; a stream that could not be acknowledged
// is tried again on the next heartbeat, and the failures are returned
// together, each naming its stream.
func (o *Outbox) AcknowledgeStored(ctx context.Context, cursors Cursors) error {
	var failures []error
	for _, kind := range payloadKinds {
		stream := o.streams[kind.name]
		cursor := cursors.of(kind.name)
		stream.mu.Lock()
		upTo := stream.queuedUpTo
		if cursor < uint64(upTo) { //nolint:gosec // queuedUpTo is a stored event sequence or 0, never negative, so the conversion is lossless
			upTo = int64(cursor) //nolint:gosec // reached only when the cursor is below a non-negative int64, so the conversion cannot wrap
		}
		due := upTo > stream.acknowledgedUpTo
		stream.mu.Unlock()
		if !due {
			continue
		}
		if err := stream.stream.AcknowledgeCursor(ctx, uint64(upTo)); err != nil { //nolint:gosec // upTo is above acknowledgedUpTo, which is never negative, so the conversion is lossless
			failures = append(failures, fmt.Errorf(
				"could not record that the control plane holds this inference node's %s events up to %d: %w",
				kind.name, upTo, err))
			continue
		}
		stream.mu.Lock()
		stream.acknowledgedUpTo = max(stream.acknowledgedUpTo, upTo)
		stream.mu.Unlock()
	}
	return errors.Join(failures...)
}

// recordRoundFailure turns one failed round into what the operator hears:
// the start of a failure (or a changed reason) once, a reminder at most
// every fifteen minutes, nothing on the rounds in between.
func (o *Outbox) recordRoundFailure(ctx context.Context, stream *eventStream, err error, hooks DeliveryHooks) {
	now := o.now()
	stream.mu.Lock()
	started := stream.failingSince.IsZero()
	if started {
		stream.failingSince = now
		stream.lastReminderAt = now
	}
	stream.failedRounds++
	changed := !started && stream.reportedFailure != err.Error()
	reminder := hooks.StillFailingReminder
	if reminder <= 0 {
		reminder = DefaultStillFailingReminder
	}
	remind := !started && !changed && now.Sub(stream.lastReminderAt) >= reminder
	if started || changed {
		stream.reportedFailure = err.Error()
	}
	if remind {
		stream.lastReminderAt = now
	}
	failedRounds, failingFor := stream.failedRounds, now.Sub(stream.failingSince)
	stream.mu.Unlock()

	switch {
	case (started || changed) && hooks.OnFailureStarted != nil:
		hooks.OnFailureStarted(ctx, stream.kind.name, err)
	case remind && hooks.OnStillFailing != nil:
		hooks.OnStillFailing(ctx, stream.kind.name, err, failedRounds, failingFor)
	}
}

// recordRecovery ends a failure once. A healthy stream's successful rounds
// say nothing.
func (o *Outbox) recordRecovery(ctx context.Context, stream *eventStream, hooks DeliveryHooks) {
	stream.mu.Lock()
	if stream.failingSince.IsZero() {
		stream.mu.Unlock()
		return
	}
	failedRounds, failedFor := stream.failedRounds, o.now().Sub(stream.failingSince)
	stream.failingSince = time.Time{}
	stream.failedRounds = 0
	stream.reportedFailure = ""
	stream.mu.Unlock()
	if hooks.OnRecovered != nil {
		hooks.OnRecovered(ctx, stream.kind.name, failedRounds, failedFor)
	}
}

// StreamDeliveryState is one event stream's delivery state, for the node's
// metrics.
type StreamDeliveryState struct {
	PayloadKind string
	// Undelivered is how many events wait for the control plane,
	// set-aside events excluded.
	Undelivered int
	// OldestUndeliveredAge is how long the oldest of them has waited; 0
	// when none waits.
	OldestUndeliveredAge time.Duration
	// SetAside is how many events this stream holds that can never be
	// delivered.
	SetAside int
	// DeliveryFailing is true while the stream's delivery rounds fail.
	DeliveryFailing bool
}

// DeliveryState reads every stream's delivery state: the durable counts from
// the database, the failing flag from this process.
func (o *Outbox) DeliveryState(ctx context.Context) ([]StreamDeliveryState, error) {
	statistics, err := o.store.NodeEventStreamStatistics(ctx)
	if err != nil {
		return nil, err
	}
	now := o.now()
	states := make([]StreamDeliveryState, 0, len(statistics))
	for _, entry := range statistics {
		deliveryState := StreamDeliveryState{
			PayloadKind: entry.PayloadKind,
			Undelivered: entry.Undelivered,
			SetAside:    entry.SetAside,
		}
		if !entry.OldestUndeliveredAppendedAt.IsZero() {
			deliveryState.OldestUndeliveredAge = max(0, now.Sub(entry.OldestUndeliveredAppendedAt))
		}
		if stream, ok := o.streams[entry.PayloadKind]; ok {
			stream.mu.Lock()
			deliveryState.DeliveryFailing = !stream.failingSince.IsZero()
			stream.mu.Unlock()
		}
		states = append(states, deliveryState)
	}
	return states, nil
}

// reportAnOutboxTheControlPlaneIsNotDraining says so, periodically, when the
// unacknowledged rows pass the warning mark: counted once per check interval
// rather than on every append, because the count is a full table scan.
func (o *Outbox) reportAnOutboxTheControlPlaneIsNotDraining(ctx context.Context) error {
	o.mu.Lock()
	if o.appendsUntilCount > 0 {
		o.appendsUntilCount--
		o.mu.Unlock()
		return nil
	}
	o.appendsUntilCount = unacknowledgedCheckInterval
	o.mu.Unlock()

	unacknowledged, err := o.store.CountUnacknowledgedNodeEvents(ctx)
	if err != nil {
		return err
	}
	if unacknowledged >= unacknowledgedWarningRows {
		o.log.WarnContext(ctx,
			"this inference node is holding events the control plane has not acknowledged, "+
				"past the warning mark; retention only trims acknowledged events, so this "+
				"number grows for as long as the node cannot reach the control plane",
			"unacknowledged_node_events", unacknowledged,
			"warning_mark", unacknowledgedWarningRows,
		)
	}
	return nil
}

// eventsLostEvent builds one event saying which sequences of one stream this
// node could not keep, on the replica-event branch with no replica of its
// own: it is a statement about the node's event streams, not about one
// replica.
func (o *Outbox) eventsLostEvent(payloadKind string, firstMissing, lastMissing int64) *platformv1.NodeEvent {
	eventID := uuid.NewSHA1(
		eventsLostEventIDNamespace,
		fmt.Appendf(nil, "%s:%s:%d-%d", o.inferenceNodeID, payloadKind, firstMissing, lastMissing),
	).String()
	occurredAt := time.Now().UTC()
	replicaEvent := &platformv1.InferenceServiceReplicaEvent{
		EventId:    eventID,
		Kind:       "events-lost",
		OccurredAt: timestamppb.New(occurredAt),
		Error: &platformv1.ErrorDetail{
			Code: "events-lost",
			Message: fmt.Sprintf(
				"This inference node could no longer keep its %s events %d to %d; they were "+
					"dropped by its local retention before the control plane acknowledged them.",
				payloadKind, firstMissing, lastMissing,
			),
			Retryable: false,
		},
		Context: map[string]string{
			"payload_kind":                 payloadKind,
			"first_missing_event_sequence": fmt.Sprintf("%d", firstMissing),
			"last_missing_event_sequence":  fmt.Sprintf("%d", lastMissing),
		},
	}
	o.log.Warn("reporting lost inference node events to the control plane",
		"payload_kind", payloadKind,
		"first_missing_event_sequence", firstMissing,
		"last_missing_event_sequence", lastMissing,
	)
	return &platformv1.NodeEvent{
		EventId:               eventID,
		ObservedStateRevision: 0,
		OccurredAt:            timestamppb.New(occurredAt),
		Payload:               &platformv1.NodeEvent_InferenceServiceReplicaEvent{InferenceServiceReplicaEvent: replicaEvent},
	}
}
