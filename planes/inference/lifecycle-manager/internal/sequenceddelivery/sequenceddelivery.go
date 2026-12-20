package sequenceddelivery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/cenkalti/backoff/v5"
)

// ErrStreamEnded marks a delivery failure caused by the stream itself
// ending. The delivery loop stops instead of retrying when a send fails
// with it (or a wrap of it), because whatever carried the records is ending
// for the same reason.
var ErrStreamEnded = errors.New("the record stream ended while delivering records")

// Store is the durable record store the delivery machinery runs over: one
// append-only stream of records with strictly increasing per-producer
// sequences and one acknowledged cursor.
type Store[Record any] interface {
	// Append durably appends one record and returns the sequence the store
	// assigned it, strictly greater than every sequence it has ever
	// assigned (SQLite AUTOINCREMENT is the reference spelling: the
	// high-water mark survives deletion).
	Append(ctx context.Context, record Record) (int64, error)
	// ReadAbove returns every retained record above the sequence, oldest
	// first — strictly above, never the record at the sequence itself.
	ReadAbove(ctx context.Context, sequence int64) ([]Record, error)
	// HighestSequenced is the highest sequence ever assigned, whatever
	// retention deleted.
	HighestSequenced(ctx context.Context) (int64, error)
	// HighestDiscarded is the highest sequence retention ever deleted; 0
	// when it never deleted one. A value above the consumer's cursor means
	// retention dropped records the consumer does not hold. Sequences may
	// be sparse (a stream that inherited numbers from a shared counter),
	// so a gap is measured against what was deleted, never inferred from
	// the lowest sequence still on disk.
	HighestDiscarded(ctx context.Context) (int64, error)
	// AcknowledgeUpTo persists the consumer's cursor at the sequence —
	// inclusive: everything at or below it is acknowledged.
	AcknowledgeUpTo(ctx context.Context, sequence int64) error
	// SetAside durably marks the record at the sequence as one that can
	// never be delivered, with the complete reason. ReadAbove never
	// returns a set-aside record again; it stays on disk for inspection.
	SetAside(ctx context.Context, sequence int64, reason string) error
}

// Vocabulary is how one consumer's cursor refusal and replay warnings name
// their stream, so the guard's messages read in the consumer's own words
// while the guard itself lives once.
type Vocabulary struct {
	// ReplayAction names what a replay cursor was handed to, for example
	// "replay this inference node's events from".
	ReplayAction string
	// AcknowledgeAction names what an acknowledge cursor was handed to, for
	// example "acknowledge this inference node's events up to".
	AcknowledgeAction string
	// Producer names the append-only store, for example "this node's
	// outbox".
	Producer string
	// Record names one record the producer appended, for example "an event
	// this node appended".
	Record string
	// CursorAboveHighest, when non-nil, is called when the consumer resumes
	// from a cursor above the highest sequence ever assigned — the
	// consumer's own warning text, in its own vocabulary. Nil means the
	// stream logs a generic warning through its logger.
	CursorAboveHighest func(cursor, highest uint64)
}

// Stream is one producer's sequenced record stream plus the cursor
// machinery over it: the unrepresentable-cursor refusal, the replay
// assembly, and the guarded reads.
type Stream[Record any] struct {
	store      Store[Record]
	vocabulary Vocabulary
	sequenceOf func(Record) int64
	gapRecord  func(firstMissing, lastMissing int64) Record
	log        *slog.Logger
}

// StreamOptions is everything one stream needs; NewStream refuses nothing
// here because each field's absence has a documented default rather than a
// silent one.
type StreamOptions[Record any] struct {
	Store      Store[Record]
	Vocabulary Vocabulary
	// SequenceOf is one record's sequence as the store read it back.
	SequenceOf func(Record) int64
	// GapRecord builds the record that reports a retention gap when rows
	// above the cursor were already deleted — it leads the replay so the
	// gap is visible to the consumer instead of a silent hole. A stream
	// whose store never deletes rows above the cursor passes nil; a gap
	// that appears anyway is then an error, never a silent skip.
	GapRecord func(firstMissing, lastMissing int64) Record
	// Logger receives the generic warnings; nil discards them.
	Logger *slog.Logger
}

// NewStream creates one producer's stream.
func NewStream[Record any](options StreamOptions[Record]) *Stream[Record] {
	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Stream[Record]{
		store:      options.Store,
		vocabulary: options.Vocabulary,
		sequenceOf: options.SequenceOf,
		gapRecord:  options.GapRecord,
		log:        logger,
	}
}

// ValidateCursor refuses a cursor that cannot name a record this stream
// assigned: at or beyond MaxInt64 the int64 conversion wraps negative,
// which replays everything on the read path and acknowledges nothing on the
// write path — both silently, both under a warning that says the opposite.
// The refusal is the fix, and it lives here once for every consumer.
func (s *Stream[Record]) ValidateCursor(cursor uint64, action string) error {
	if cursor < math.MaxInt64 {
		return nil
	}
	return fmt.Errorf(
		"refusing to %s cursor %d: the cursor is at or beyond the highest sequence %s can represent, "+
			"so it cannot name %s; either the cursor belongs to a different producer or it is corrupt",
		action, cursor, s.vocabulary.Producer, s.vocabulary.Record)
}

// Append durably appends one record and returns the sequence the store
// assigned it.
func (s *Stream[Record]) Append(ctx context.Context, record Record) (int64, error) {
	return s.store.Append(ctx, record)
}

// ReadAbove returns every retained record above the sequence, oldest first,
// with the strictly-increasing guard: a record at or below the sequence it
// was asked to read above, or a sequence that does not advance, is refused
// with both numbers rather than replayed in an order the store never wrote.
func (s *Stream[Record]) ReadAbove(ctx context.Context, sequence int64) ([]Record, error) {
	records, err := s.store.ReadAbove(ctx, sequence)
	if err != nil {
		return nil, err
	}
	previous := sequence
	for index, record := range records {
		current := s.sequenceOf(record)
		if current <= sequence {
			return nil, fmt.Errorf(
				"the sequenced records this store read above %d include one at %d; a record at or "+
					"below the cursor is not above it, and a store that returns one is not replayable",
				sequence, current)
		}
		if index > 0 && current <= previous {
			return nil, fmt.Errorf(
				"the sequenced records this store read above %d are not strictly increasing (%d then "+
					"%d); a store that reorders or repeats sequences is not replayable",
				sequence, previous, current)
		}
		previous = current
	}
	return records, nil
}

// setAside persists one record as undeliverable. A record without a
// sequence of its own (a gap record) exists only in memory, so there is
// nothing to persist: the loop still skips it and reports it.
func (s *Stream[Record]) setAside(ctx context.Context, record Record, reason *UndeliverableError) error {
	sequence := s.sequenceOf(record)
	if sequence <= 0 {
		return nil
	}
	if err := s.store.SetAside(ctx, sequence, reason.Error()); err != nil {
		return fmt.Errorf("could not set aside %s at %d, which can never be delivered (%w): %w",
			s.vocabulary.Record, sequence, reason.Reason, err)
	}
	return nil
}

// HighestSequenced is the highest sequence ever assigned, whatever
// retention deleted. The delivery loop clamps the consumer's cursor to it:
// a cursor above this number names a stream this producer's database no
// longer has.
func (s *Stream[Record]) HighestSequenced(ctx context.Context) (int64, error) {
	return s.store.HighestSequenced(ctx)
}

// AcknowledgeCursor persists the consumer's cursor — inclusive, and only
// when the consumer stated one: a zero cursor acknowledges nothing. This is
// the ONLY path that moves the durable cursor; the delivery loop never
// calls it (see Deliver).
func (s *Stream[Record]) AcknowledgeCursor(ctx context.Context, cursor uint64) error {
	if cursor <= 0 {
		return nil
	}
	if err := s.ValidateCursor(cursor, s.vocabulary.AcknowledgeAction); err != nil {
		return err
	}
	return s.store.AcknowledgeUpTo(ctx, int64(cursor)) //nolint:gosec // the guard that opened this function refuses a cursor at or beyond MaxInt64, so the conversion cannot wrap
}

// ReplayAbove returns what to send on a fresh connection from the
// consumer's cursor: everything above it, oldest first, with a retention
// gap reported first when rows inside the open range were already deleted.
// Everything above the cursor is replayed whether or not an earlier
// connection already put it on a wire — what was sent is in-memory state
// that died with that connection; what was acknowledged is durable.
func (s *Stream[Record]) ReplayAbove(ctx context.Context, cursor uint64) ([]Record, error) {
	if err := s.ValidateCursor(cursor, s.vocabulary.ReplayAction); err != nil {
		return nil, err
	}
	if err := s.AcknowledgeCursor(ctx, cursor); err != nil {
		return nil, err
	}
	highest, err := s.store.HighestSequenced(ctx)
	if err != nil {
		return nil, err
	}
	if cursor > uint64(highest) { //nolint:gosec // the store reports a non-negative high-water mark, so the conversion is lossless
		if s.vocabulary.CursorAboveHighest != nil {
			s.vocabulary.CursorAboveHighest(cursor, uint64(highest)) //nolint:gosec // as above
		} else {
			s.log.WarnContext(ctx,
				"the consumer resumes this record stream from a cursor above the highest sequence this "+
					"producer has ever assigned; either this producer's local database was rebuilt, or the "+
					"cursor belongs to a different producer. Nothing is replayed above the highest assigned sequence",
				"cursor", cursor,
				"highest_assigned_sequence", highest,
			)
		}
	}
	highestDiscarded, err := s.store.HighestDiscarded(ctx)
	if err != nil {
		return nil, err
	}
	records, err := s.ReadAbove(ctx, int64(cursor)) //nolint:gosec // the guard that opened this function refuses a cursor at or beyond MaxInt64, so the conversion cannot wrap
	if err != nil {
		return nil, err
	}
	if highestDiscarded > int64(cursor) { //nolint:gosec // the guard above keeps the cursor at or below MaxInt64-1, so the conversion cannot wrap
		firstMissing := int64(cursor) + 1 //nolint:gosec // reached only when the cursor is below a positive int64, so the conversion and the +1 cannot wrap
		if s.gapRecord == nil {
			return nil, fmt.Errorf(
				"this record stream can no longer keep the records %d to %d; they were dropped by its "+
					"local retention before the consumer acknowledged them, and no gap record was "+
					"configured to say so; a silent hole in the replay is never acceptable",
				firstMissing, highestDiscarded)
		}
		records = append([]Record{s.gapRecord(firstMissing, highestDiscarded)}, records...)
	}
	return records, nil
}

// UndeliverableError marks a record that can never be delivered: no retry,
// no wait, and no operator action changes the outcome, because the record
// itself is the problem (it cannot be decoded, or it names a kind this
// producer cannot put on the wire). The delivery loop sets such a record
// aside instead of retrying it, so one bad record never holds up the
// records behind it.
//
// Every other delivery error is transient -- the connection, the database,
// the consumer -- and is retried with a growing delay. The classification is
// the error's type, never its text.
type UndeliverableError struct {
	// Sequence is the record's sequence as the store assigned it.
	Sequence int64
	// Reason is the complete reason the record cannot be delivered.
	Reason error
}

func (e *UndeliverableError) Error() string {
	return fmt.Sprintf("record %d can never be delivered: %v", e.Sequence, e.Reason)
}

func (e *UndeliverableError) Unwrap() error { return e.Reason }

// Undeliverable wraps the reason a record can never be delivered.
func Undeliverable(sequence int64, reason error) error {
	return &UndeliverableError{Sequence: sequence, Reason: reason}
}

// Loop is how one consumer's connection delivers a stream's records: how
// one record is put on the wire, how the loop waits for appends, how a
// failed round and a set-aside record are reported, and how long to wait
// before the next attempt.
type Loop[Record any] struct {
	// Send puts one record on the wire. An UndeliverableError sets the
	// record aside and the round carries on with the next record; any
	// other error fails the round; the loop stops entirely only when the
	// error wraps ErrStreamEnded.
	Send func(ctx context.Context, record Record) error
	// WaitForAppend blocks until something new is appended, the wait times
	// out (so a second process appending to the same store is still
	// noticed), or the context ends. Nil waits five seconds.
	WaitForAppend func(ctx context.Context) error
	// OnRoundFailure sees every failed round with the streak count; the
	// first failure of a streak is consecutiveFailures == 1, so a report
	// per streak (never per retry) is one comparison. Nil drops nothing —
	// the failure is still retried — but a consumer should always report.
	OnRoundFailure func(ctx context.Context, err error, consecutiveFailures int)
	// OnRecovered sees the first successful round after a failure streak,
	// with the number of failed rounds it ended, so a consumer that
	// reported the streak once can say once that it is over.
	OnRecovered func(ctx context.Context, failedRounds int)
	// OnSetAside sees every record the loop set aside, once, with the
	// reason; the record is not sent again by this loop or any later one.
	// A failure to persist the set-aside fails the round instead (the
	// record is then retried, never silently skipped).
	OnSetAside func(ctx context.Context, record Record, reason *UndeliverableError)
	// RetryDelay is the wait after the first failed round. Each further
	// failure of the same streak doubles it, with jitter, up to
	// MaxRetryDelay; a successful round resets it.
	RetryDelay time.Duration
	// MaxRetryDelay caps the growing wait. At or below RetryDelay (the
	// zero value included) the wait does not grow.
	MaxRetryDelay time.Duration
}

// appendPollInterval is WaitForAppend's default when the loop carries none:
// the same five-second bound the outbox's own wait uses, so a nil hook
// polls rather than spins.
const appendPollInterval = 5 * time.Second

// retryBackOff is the loop's retry schedule: the library's exponential
// backoff with jitter (cenkalti/backoff, already this module's retry
// vocabulary through the gRPC dependency), seeded from the loop's two
// bounds. Used as a schedule only -- the loop owns its rounds, its streak
// count and its context, which backoff.Retry's retry-until-success
// semantics would hide.
func retryBackOff(initial, maximum time.Duration) *backoff.ExponentialBackOff {
	if maximum < initial {
		maximum = initial
	}
	schedule := backoff.NewExponentialBackOff()
	schedule.InitialInterval = initial
	schedule.MaxInterval = maximum
	schedule.Multiplier = 2
	schedule.RandomizationFactor = 0.2
	if maximum == initial {
		// A fixed delay stays exactly fixed: no jitter around a schedule
		// that promised not to grow.
		schedule.RandomizationFactor = 0
	}
	schedule.Reset()
	return schedule
}

// Deliver runs one connection's delivery loop over the stream: one full
// replay above the consumer's cursor, then incremental rounds above the
// in-memory send high-water mark.
//
// The send mark starts clamped to the highest sequence ever assigned: a
// cursor above it names a stream this producer's database no longer has,
// and a mark left up there would sit above every record appended next.
//
// A record that can never be delivered is set aside -- persisted as such,
// reported once through OnSetAside -- and the round carries on with the
// records behind it. Every other failure reaches OnRoundFailure and the
// round is retried after a growing delay; only the context ending, or a
// send failing with ErrStreamEnded, stops the loop. A replay abandoned half
// way through is retried in full, and the consumer's ingest is idempotent
// on the record's id.
//
// The loop NEVER acknowledges: a record on a wire is not a record the
// consumer stored. The durable cursor moves only through
// AcknowledgeCursor, which is called with a cursor the consumer stated (in
// its handshake, or while the connection stays up) — never by this loop.
// That is the ack-only-after-durable-processing guard.
func Deliver[Record any](ctx context.Context, stream *Stream[Record], cursor uint64, loop Loop[Record]) {
	sentUpTo := int64(0)
	replayDone := false
	consecutiveFailures := 0
	schedule := retryBackOff(loop.RetryDelay, loop.MaxRetryDelay)
	for {
		if ctx.Err() != nil {
			return
		}
		if err := deliverOneRound(ctx, stream, cursor, loop, &sentUpTo, &replayDone); err != nil {
			if ctx.Err() != nil || errors.Is(err, ErrStreamEnded) {
				return
			}
			consecutiveFailures++
			if loop.OnRoundFailure != nil {
				loop.OnRoundFailure(ctx, err, consecutiveFailures)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(schedule.NextBackOff()):
			}
			continue
		}
		if consecutiveFailures > 0 && loop.OnRecovered != nil {
			loop.OnRecovered(ctx, consecutiveFailures)
		}
		consecutiveFailures = 0
		schedule.Reset()
		if err := waitForAppend(ctx, loop.WaitForAppend); err != nil {
			return
		}
	}
}

// waitForAppend waits for the next append through the loop's hook, or the
// default poll when it carries none.
func waitForAppend(ctx context.Context, hook func(ctx context.Context) error) error {
	if hook != nil {
		return hook(ctx)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(appendPollInterval):
		return nil
	}
}

// deliverOneRound performs one delivery pass: the replay on the first
// round, the incremental read above the send mark on every later one. A
// gap record the replay leads with carries no sequence of its own — its
// SequenceOf answers 0 — so it is sent but never advances the mark.
func deliverOneRound[Record any](
	ctx context.Context,
	stream *Stream[Record],
	cursor uint64,
	loop Loop[Record],
	sentUpTo *int64,
	replayDone *bool,
) error {
	if !*replayDone {
		// The clamp needs the highest sequence before the mark is taken
		// from the cursor, and the cursor is validated before its int64
		// conversion so an unrepresentable one can never wrap the mark
		// negative on its way to the refusal that ends the round.
		if err := stream.ValidateCursor(cursor, stream.vocabulary.ReplayAction); err != nil {
			return err
		}
		highest, err := stream.HighestSequenced(ctx)
		if err != nil {
			return err
		}
		*sentUpTo = int64(cursor)     //nolint:gosec // ValidateCursor above already refused every cursor that does not fit int64, so the conversion is lossless
		if uint64(highest) < cursor { //nolint:gosec // the store reports a non-negative high-water mark, so the conversion is lossless
			*sentUpTo = highest
		}
		replay, err := stream.ReplayAbove(ctx, cursor)
		if err != nil {
			return err
		}
		if err := deliverRecords(ctx, stream, loop, replay, sentUpTo); err != nil {
			return err
		}
		// Only once the whole batch is on the wire: a replay abandoned half
		// way through is retried in full, and the consumer's ingest is
		// idempotent on the record's id.
		*replayDone = true
		return nil
	}
	records, err := stream.ReadAbove(ctx, *sentUpTo)
	if err != nil {
		return err
	}
	return deliverRecords(ctx, stream, loop, records, sentUpTo)
}

// deliverRecords sends one batch in order, setting aside every record that
// can never be delivered and advancing the send mark past it: a poison
// record costs itself, never the records behind it.
func deliverRecords[Record any](
	ctx context.Context,
	stream *Stream[Record],
	loop Loop[Record],
	records []Record,
	sentUpTo *int64,
) error {
	for _, record := range records {
		sequence := stream.sequenceOf(record)
		if err := loop.Send(ctx, record); err != nil {
			var undeliverable *UndeliverableError
			if !errors.As(err, &undeliverable) {
				return err
			}
			if err := stream.setAside(ctx, record, undeliverable); err != nil {
				return err
			}
			if loop.OnSetAside != nil {
				loop.OnSetAside(ctx, record, undeliverable)
			}
		}
		if sequence > *sentUpTo {
			*sentUpTo = sequence
		}
	}
	return nil
}
