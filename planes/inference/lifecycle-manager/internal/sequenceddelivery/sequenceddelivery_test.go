package sequenceddelivery

import (
	"context"
	"errors"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"strings"
	"sync"
	"testing"
	"time"
)

// sequencedRecord is one record of the in-memory store the boundary tests
// run over: a payload plus the sequence the store assigned it.
type sequencedRecord struct {
	payload  string
	sequence int64
	setAside string
}

// memoryStore is the durable-store contract in memory: strictly increasing
// sequences on append, retention that can drop acknowledged records, and
// one acknowledged cursor that survives the stream — which is all
// "ack-after-crash" needs, because the stream and the loop are the state a
// crash takes.
//
// inclusive is the one deliberately breakable part: set it and the read
// filter answers "at or above" instead of "above" — the exact off-by-one
// the read guard exists to catch in a real store's SQL.
type memoryStore struct {
	mu             sync.Mutex
	records        []sequencedRecord
	nextSequence   int64
	acknowledgedTo int64
	inclusive      bool
	// highestDiscarded is the highest sequence deleteRange removed.
	highestDiscarded int64
}

func newMemoryStore() *memoryStore {
	return &memoryStore{nextSequence: 1}
}

func (m *memoryStore) Append(_ context.Context, record sequencedRecord) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sequence := m.nextSequence
	m.nextSequence++
	record.sequence = sequence
	m.records = append(m.records, record)
	return sequence, nil
}

func (m *memoryStore) ReadAbove(_ context.Context, sequence int64) ([]sequencedRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var records []sequencedRecord
	for _, record := range m.records {
		if record.setAside != "" {
			continue
		}
		above := record.sequence > sequence
		if m.inclusive {
			above = record.sequence >= sequence
		}
		if above {
			records = append(records, record)
		}
	}
	return records, nil
}

func (m *memoryStore) HighestSequenced(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nextSequence - 1, nil
}

func (m *memoryStore) HighestDiscarded(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.highestDiscarded, nil
}

func (m *memoryStore) AcknowledgeUpTo(_ context.Context, sequence int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sequence > m.acknowledgedTo {
		m.acknowledgedTo = sequence
	}
	return nil
}

func (m *memoryStore) SetAside(_ context.Context, sequence int64, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for index := range m.records {
		if m.records[index].sequence == sequence {
			m.records[index].setAside = reason
			return nil
		}
	}
	return fmt.Errorf("no record at %d to set aside", sequence)
}

func (m *memoryStore) setAsideReasons() map[int64]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	reasons := map[int64]string{}
	for _, record := range m.records {
		if record.setAside != "" {
			reasons[record.sequence] = record.setAside
		}
	}
	return reasons
}

// deleteRange drops retained records so a gap opens above the cursor.
func (m *memoryStore) deleteRange(first, last int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var kept []sequencedRecord
	for _, record := range m.records {
		if record.sequence >= first && record.sequence <= last {
			m.highestDiscarded = max(m.highestDiscarded, record.sequence)
			continue
		}
		kept = append(kept, record)
	}
	m.records = kept
}

// testStream builds the stream over the store with the test's sequence
// extractor and a gap record that names the missing range.
func testStream(store *memoryStore, withGapRecord bool) *Stream[sequencedRecord] {
	options := StreamOptions[sequencedRecord]{
		Store:      store,
		Vocabulary: testVocabulary,
		SequenceOf: func(record sequencedRecord) int64 { return record.sequence },
	}
	if withGapRecord {
		options.GapRecord = func(firstMissing, lastMissing int64) sequencedRecord {
			return sequencedRecord{payload: fmt.Sprintf("gap %d..%d", firstMissing, lastMissing)}
		}
	}
	return NewStream(options)
}

var testVocabulary = Vocabulary{
	ReplayAction:      "replay this producer's records from",
	AcknowledgeAction: "acknowledge this producer's records up to",
	Producer:          "this producer's outbox",
	Record:            "a record this producer appended",
}

func appendPayloads(t *testing.T, stream *Stream[sequencedRecord], payloads ...string) {
	t.Helper()
	for _, payload := range payloads {
		if _, err := stream.Append(context.Background(), sequencedRecord{payload: payload}); err != nil {
			t.Fatalf("Append(%q) error = %v, want nil", payload, err)
		}
	}
}

// TestReadAboveIsStrictlyAboveTheCursor is the off-by-one boundary: a
// cursor equal to a record's sequence excludes that record and includes the
// next one. "Above" never means "and above".
func TestReadAboveIsStrictlyAboveTheCursor(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one", "two", "three")

	records, err := stream.ReadAbove(context.Background(), 1)
	if err != nil {
		t.Fatalf("ReadAbove(1) error = %v, want nil", err)
	}
	if len(records) != 2 || records[0].payload != "two" || records[1].payload != "three" {
		t.Fatalf("ReadAbove(1) = %v, want the two records strictly above 1", records)
	}

	records, err = stream.ReadAbove(context.Background(), 0)
	if err != nil {
		t.Fatalf("ReadAbove(0) error = %v, want nil", err)
	}
	if len(records) != 3 {
		t.Fatalf("ReadAbove(0) = %d records, want all three", len(records))
	}

	records, err = stream.ReadAbove(context.Background(), 3)
	if err != nil {
		t.Fatalf("ReadAbove(3) error = %v, want nil", err)
	}
	if len(records) != 0 {
		t.Fatalf("ReadAbove(3) = %d records, want none at or below the highest", len(records))
	}
}

// TestAcknowledgeCursorIsInclusive is the other half of the off-by-one:
// acknowledging "up to" a sequence includes the record at that sequence —
// the read is exclusive, the acknowledge is inclusive, and both boundaries
// are pinned here once for every consumer.
func TestAcknowledgeCursorIsInclusive(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one", "two", "three")

	if err := stream.AcknowledgeCursor(context.Background(), 2); err != nil {
		t.Fatalf("AcknowledgeCursor(2) error = %v, want nil", err)
	}
	store.mu.Lock()
	acknowledged := store.acknowledgedTo
	store.mu.Unlock()
	if acknowledged != 2 {
		t.Fatalf("acknowledged cursor = %d, want 2 (inclusive of the record at 2)", acknowledged)
	}

	// A zero cursor acknowledges nothing: the consumer stated no position.
	if err := stream.AcknowledgeCursor(context.Background(), 0); err != nil {
		t.Fatalf("AcknowledgeCursor(0) error = %v, want nil", err)
	}
	store.mu.Lock()
	acknowledged = store.acknowledgedTo
	store.mu.Unlock()
	if acknowledged != 2 {
		t.Fatalf("acknowledged cursor = %d after a zero cursor, want unchanged 2", acknowledged)
	}
}

// TestTheCursorGuardRefusesAtAndBeyondMaxInt64 pins the overflow fix in its
// one home: a cursor at MaxInt64 or beyond cannot name a record the store
// assigned, and converting it to int64 would wrap negative — replaying
// everything on the read path and acknowledging nothing on the write path,
// both silently. Both actions refuse it, both name the number.
func TestTheCursorGuardRefusesAtAndBeyondMaxInt64(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one")

	for _, cursor := range []uint64{9223372036854775807, 9223372036854775808, 18446744073709551615} {
		_, replayErr := stream.ReplayAbove(context.Background(), cursor)
		if replayErr == nil || !strings.Contains(replayErr.Error(), "refusing to replay this producer's records from cursor") {
			t.Fatalf("ReplayAbove(%d) error = %v, want the unrepresentable-cursor refusal", cursor, replayErr)
		}
		if !strings.Contains(replayErr.Error(), fmt.Sprintf("cursor %d", cursor)) {
			t.Fatalf("ReplayAbove(%d) error = %v, want the cursor number in the refusal", cursor, replayErr)
		}
		acknowledgeErr := stream.AcknowledgeCursor(context.Background(), cursor)
		if acknowledgeErr == nil || !strings.Contains(acknowledgeErr.Error(), "refusing to acknowledge this producer's records up to") {
			t.Fatalf("AcknowledgeCursor(%d) error = %v, want the unrepresentable-cursor refusal", cursor, acknowledgeErr)
		}
		// Nothing was acknowledged and nothing was replayed by either path.
		store.mu.Lock()
		acknowledged := store.acknowledgedTo
		store.mu.Unlock()
		if acknowledged != 0 {
			t.Fatalf("acknowledged cursor = %d after refused cursors, want 0", acknowledged)
		}
	}

	// The guard's edge: MaxInt64-1 is the highest representable cursor and
	// passes; the refusal belongs to the value that cannot be named, not to
	// the neighborhood.
	if err := stream.ValidateCursor(9223372036854775806, testVocabulary.ReplayAction); err != nil {
		t.Fatalf("ValidateCursor(MaxInt64-1) error = %v, want nil: the highest representable cursor is legal", err)
	}
}

// TestReplayAboveReplaysEverythingAboveTheCursorAfterAReconnect pins
// reconnect-replay: what an earlier connection put on a wire is in-memory
// state that died with it, so a fresh connection replays everything above
// the acknowledged cursor — including records the dead connection already
// sent but the consumer never acknowledged.
func TestReplayAboveReplaysEverythingAboveTheCursorAfterAReconnect(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one", "two", "three")

	// A first "connection" sends everything above 1...
	sent, err := stream.ReplayAbove(context.Background(), 1)
	if err != nil {
		t.Fatalf("first ReplayAbove(1) error = %v, want nil", err)
	}
	if len(sent) != 2 {
		t.Fatalf("first replay = %d records, want 2", len(sent))
	}
	// ...and dies before the consumer acknowledges anything beyond 1.

	replayed, err := stream.ReplayAbove(context.Background(), 1)
	if err != nil {
		t.Fatalf("second ReplayAbove(1) error = %v, want nil", err)
	}
	if len(replayed) != 2 || replayed[0].payload != "two" || replayed[1].payload != "three" {
		t.Fatalf("reconnect replay = %v, want both records above the cursor again", replayed)
	}
}

// TestTheAcknowledgedCursorSurvivesTheStreamAndBoundsTheReplay is the
// ack-after-crash boundary: the cursor is durable state in the store, the
// stream and the loop are not, so a new stream over the same store resumes
// exactly above what the consumer acknowledged — nothing acknowledged is
// resent, nothing unacknowledged is lost.
func TestTheAcknowledgedCursorSurvivesTheStreamAndBoundsTheReplay(t *testing.T) {
	store := newMemoryStore()
	firstStream := testStream(store, false)
	appendPayloads(t, firstStream, "one", "two", "three")
	if err := firstStream.AcknowledgeCursor(context.Background(), 2); err != nil {
		t.Fatalf("AcknowledgeCursor(2) error = %v, want nil", err)
	}

	// The crash: a fresh stream, the same durable store.
	secondStream := testStream(store, false)
	replayed, err := secondStream.ReplayAbove(context.Background(), 2)
	if err != nil {
		t.Fatalf("replay after the restart error = %v, want nil", err)
	}
	if len(replayed) != 1 || replayed[0].payload != "three" {
		t.Fatalf("replay after the restart = %v, want only the unacknowledged record", replayed)
	}
	// The cursor survived the restart too.
	store.mu.Lock()
	acknowledged := store.acknowledgedTo
	store.mu.Unlock()
	if acknowledged != 2 {
		t.Fatalf("acknowledged cursor after the restart = %d, want 2", acknowledged)
	}
}

// TestReplayAboveLeadsWithTheGapRecordWhenRetentionDroppedTheRange: a
// consumer resuming below the oldest retained record gets the gap named
// first — a visible hole, never a silent skip.
func TestReplayAboveLeadsWithTheGapRecordWhenRetentionDroppedTheRange(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, true)
	appendPayloads(t, stream, "one", "two", "three")
	store.deleteRange(1, 2)

	replayed, err := stream.ReplayAbove(context.Background(), 0)
	if err != nil {
		t.Fatalf("ReplayAbove(0) over a gap error = %v, want nil", err)
	}
	if len(replayed) != 2 {
		t.Fatalf("replay over a gap = %d records, want the gap record plus the retained one", len(replayed))
	}
	if replayed[0].payload != "gap 1..2" {
		t.Fatalf("the replay's first record = %q, want the gap naming 1..2", replayed[0].payload)
	}
	if replayed[1].payload != "three" {
		t.Fatalf("the replay's second record = %q, want the retained one", replayed[1].payload)
	}
}

// TestAGapWithoutAGapRecordIsAnError: a stream whose store never deletes
// unacknowledged records passes no gap record — and a gap that appears
// anyway is refused loudly, because a silent hole is the one thing a
// replay must never contain.
func TestAGapWithoutAGapRecordIsAnError(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one", "two", "three")
	store.deleteRange(1, 2)

	_, err := stream.ReplayAbove(context.Background(), 0)
	if err == nil || !strings.Contains(err.Error(), "no gap record was configured") {
		t.Fatalf("ReplayAbove(0) over a gap error = %v, want the missing-gap-record refusal", err)
	}
}

// TestReadAboveRefusesARecordAtOrBelowTheCursor: a store whose read answers
// "at or above" where every consumer asked for "above" has broken the one
// boundary the replay rests on, and the refusal names both numbers.
func TestReadAboveRefusesARecordAtOrBelowTheCursor(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one", "two", "three")

	// The off-by-one store: its filter is >= instead of >, so the record AT
	// the cursor comes back too.
	store.mu.Lock()
	store.inclusive = true
	store.mu.Unlock()

	_, err := stream.ReadAbove(context.Background(), 2)
	if err == nil || !strings.Contains(err.Error(), "include one at 2") {
		t.Fatalf("ReadAbove over an and-above store error = %v, want the at-or-below refusal", err)
	}
}

// TestReadAboveRefusesNonIncreasingSequences: a store that reorders or
// repeats sequences is not replayable, and the guard names the pair that
// broke the order.
func TestReadAboveRefusesNonIncreasingSequences(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one", "two", "three")

	// Corrupt the read order: swap two records' sequences.
	store.mu.Lock()
	store.records[0].sequence, store.records[2].sequence = store.records[2].sequence, store.records[0].sequence
	store.mu.Unlock()

	_, err := stream.ReadAbove(context.Background(), 0)
	if err == nil || !strings.Contains(err.Error(), "not strictly increasing") {
		t.Fatalf("ReadAbove over reordered records error = %v, want the strictly-increasing refusal", err)
	}
}

// TestAppendAssignsStrictlyIncreasingSequences: the store contract the
// guards rest on — every append's sequence is greater than every sequence
// assigned before it.
func TestAppendAssignsStrictlyIncreasingSequences(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	previous := int64(0)
	for index := range 5 {
		sequence, err := stream.Append(context.Background(), sequencedRecord{payload: "record"})
		if err != nil {
			t.Fatalf("Append() error = %v, want nil", err)
		}
		if sequence <= previous {
			t.Fatalf("Append() = %d after %d, want a strictly increasing sequence", sequence, previous)
		}
		previous = sequence
		if sequence != int64(index+1) {
			t.Fatalf("Append() = %d, want %d", sequence, index+1)
		}
	}
}

// loopRecorder captures what one delivery loop sent and how its rounds
// failed, with a settable failure count for the send.
type loopRecorder struct {
	mu          sync.Mutex
	sent        []string
	failures    int
	roundErrors []error
}

func (r *loopRecorder) send(_ context.Context, record sequencedRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failures > 0 {
		r.failures--
		return fmt.Errorf("the wire is broken (record %q)", record.payload)
	}
	r.sent = append(r.sent, record.payload)
	return nil
}

func (r *loopRecorder) onRoundFailure(_ context.Context, err error, consecutiveFailures int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.roundErrors = append(r.roundErrors, fmt.Errorf("streak %d: %w", consecutiveFailures, err))
}

func (r *loopRecorder) sentPayloads() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sent...)
}

// TestDeliverReplaysOnceThenReadsIncrementally: the loop sends the whole
// replay above the cursor on its first round, then only what is new — a
// record appended after the replay is delivered without resending anything.
func TestDeliverReplaysOnceThenReadsIncrementally(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one", "two")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recorder := &loopRecorder{}
	go Deliver(ctx, stream, 1, Loop[sequencedRecord]{
		Send:          recorder.send,
		WaitForAppend: func(context.Context) error { return nil },
		RetryDelay:    time.Millisecond,
	})

	// The replay above the cursor 1 is "two".
	testwait.Eventually(t, func() bool {
		payloads := recorder.sentPayloads()
		return len(payloads) == 1 && payloads[0] == "two"
	}, "the replay above the cursor to deliver its one record")
	if payloads := recorder.sentPayloads(); len(payloads) != 1 || payloads[0] != "two" {
		t.Fatalf("the loop sent %v, want only the record above the cursor", payloads)
	}

	// Something new is appended; the incremental round delivers it alone.
	appendPayloads(t, stream, "three")
	testwait.Eventually(t, func() bool {
		payloads := recorder.sentPayloads()
		return len(payloads) == 2 && payloads[1] == "three"
	}, "the incremental round to deliver the new record alone")
	payloads := recorder.sentPayloads()
	if len(payloads) != 2 || payloads[0] != "two" || payloads[1] != "three" {
		t.Fatalf("the loop sent %v, want the replay then the new record, nothing resent", payloads)
	}
	cancel()
}

// TestDeliverNeverAcknowledges is the ack-only-after-durable-processing
// guard: the loop delivers every record, and the durable cursor never
// moves — what a connection sent is not what the consumer stored.
func TestDeliverNeverAcknowledges(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one", "two", "three")

	ctx, cancel := context.WithCancel(context.Background())
	recorder := &loopRecorder{}
	go Deliver(ctx, stream, 0, Loop[sequencedRecord]{
		Send:          recorder.send,
		WaitForAppend: func(context.Context) error { return nil },
		RetryDelay:    time.Millisecond,
	})

	testwait.Eventually(t, func() bool {
		return len(recorder.sentPayloads()) == 3
	}, "the loop to deliver all three records")
	cancel()
	if payloads := recorder.sentPayloads(); len(payloads) != 3 {
		t.Fatalf("the loop sent %v, want all three records", payloads)
	}
	store.mu.Lock()
	acknowledged := store.acknowledgedTo
	store.mu.Unlock()
	if acknowledged != 0 {
		t.Fatalf("the acknowledged cursor = %d after the loop delivered everything, want 0: sending is not storing",
			acknowledged)
	}
}

// TestDeliverRetriesAFailedRoundAndReportsEveryFailureOfTheStreak: a failed
// round never ends the loop; every failure reaches OnRoundFailure with the
// streak count, and the round eventually succeeds.
func TestDeliverRetriesAFailedRoundAndReportsEveryFailureOfTheStreak(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recorder := &loopRecorder{failures: 2}
	go Deliver(ctx, stream, 0, Loop[sequencedRecord]{
		Send:           recorder.send,
		WaitForAppend:  func(context.Context) error { return nil },
		OnRoundFailure: recorder.onRoundFailure,
		RetryDelay:     time.Millisecond,
	})

	testwait.Eventually(t, func() bool {
		payloads := recorder.sentPayloads()
		return len(payloads) == 1 && payloads[0] == "one"
	}, "the retried round to deliver its record")
	if payloads := recorder.sentPayloads(); len(payloads) != 1 || payloads[0] != "one" {
		t.Fatalf("the loop sent %v, want the record after the retries recovered", payloads)
	}
	recorder.mu.Lock()
	roundErrors := append([]error(nil), recorder.roundErrors...)
	recorder.mu.Unlock()
	if len(roundErrors) != 2 {
		t.Fatalf("the loop reported %d failed rounds, want 2", len(roundErrors))
	}
	if !strings.Contains(roundErrors[0].Error(), "streak 1:") || !strings.Contains(roundErrors[1].Error(), "streak 2:") {
		t.Fatalf("the round failures = %v, want the streak count on each", roundErrors)
	}
}

// TestDeliverStopsWhenTheStreamEnds: a send failing with ErrStreamEnded —
// or a wrap of it — ends the loop instead of retrying, because whatever
// carried the records is ending for the same reason.
func TestDeliverStopsWhenTheStreamEnds(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		Deliver(ctx, stream, 0, Loop[sequencedRecord]{
			Send: func(context.Context, sequencedRecord) error {
				return fmt.Errorf("%w: the connection closed", ErrStreamEnded)
			},
			WaitForAppend: func(context.Context) error { return nil },
			RetryDelay:    time.Millisecond,
		})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop after a stream-ended send failure")
	}
}

// TestDeliverStopsWhenTheContextEnds: the caller's context is the other
// clean stop, on the retry wait as well as the round boundary.
func TestDeliverStopsWhenTheContextEnds(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Deliver(ctx, stream, 0, Loop[sequencedRecord]{
			Send: func(context.Context, sequencedRecord) error {
				return errors.New("the wire is always broken")
			},
			WaitForAppend: func(context.Context) error { return nil },
			RetryDelay:    50 * time.Millisecond,
		})
	}()
	// No sleep before the cancel: the loop must stop in whichever state it
	// is when the context ends -- mid-retry-wait or between rounds -- and
	// the select below answers whether it did.
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop within 5 seconds of cancellation")
	}
}

// TestDeliverClampsTheSendMarkToTheHighestAssignedSequence: a cursor above
// everything the producer ever assigned names a stream its database no
// longer has; the send mark starts clamped to the highest so the next
// appended record is still delivered.
func TestDeliverClampsTheSendMarkToTheHighestAssignedSequence(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one")

	ctx, cancel := context.WithCancel(context.Background())
	recorder := &loopRecorder{}
	// The loop's own wait is the signal that the clamping round has run: the
	// first WaitForAppend call happens after the cursor was clamped to the
	// highest assigned sequence, so the test knows the mark is settled
	// before it appends -- the sleep this replaces hoped the round had
	// happened by 20 milliseconds in, and a slow runner could beat it,
	// leaving the append clamped away too (the mark would settle at the new
	// record's own sequence, and nothing would ever deliver).
	firstRoundSettled := make(chan struct{})
	var firstRoundOnce sync.Once
	go Deliver(ctx, stream, 99, Loop[sequencedRecord]{
		Send: recorder.send,
		WaitForAppend: func(context.Context) error {
			firstRoundOnce.Do(func() { close(firstRoundSettled) })
			return nil
		},
		RetryDelay: time.Millisecond,
	})

	select {
	case <-firstRoundSettled:
	case <-time.After(30 * time.Second):
		t.Fatal("the loop never reached its wait after the clamping round")
	}
	if payloads := recorder.sentPayloads(); len(payloads) != 0 {
		t.Fatalf("the loop sent %v above a cursor past everything appended, want nothing", payloads)
	}
	appendPayloads(t, stream, "two")
	testwait.Eventually(t, func() bool {
		payloads := recorder.sentPayloads()
		return len(payloads) == 1 && payloads[0] == "two"
	}, "the record appended after the clamped mark to be delivered")
	cancel()
	if payloads := recorder.sentPayloads(); len(payloads) != 1 || payloads[0] != "two" {
		t.Fatalf("the loop sent %v, want the record appended after the clamped mark", payloads)
	}
}

// poisonSender refuses one payload as undeliverable forever and sends every
// other; it counts how often the poison was offered, so a test can assert
// the loop stopped offering it.
type poisonSender struct {
	loopRecorder
	poison        string
	poisonOffered int
	setAside      []string
}

func (p *poisonSender) send(ctx context.Context, record sequencedRecord) error {
	if record.payload == p.poison {
		p.mu.Lock()
		p.poisonOffered++
		p.mu.Unlock()
		return Undeliverable(record.sequence, errors.New("this record names a kind the wire does not carry"))
	}
	return p.loopRecorder.send(ctx, record)
}

func (p *poisonSender) onSetAside(_ context.Context, record sequencedRecord, reason *UndeliverableError) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.setAside = append(p.setAside, fmt.Sprintf("%s: %v", record.payload, reason))
}

// TestAnUndeliverableRecordIsSetAsideAndNeverBlocksTheRecordsBehindIt is
// the poison-message guard. It is the incident that motivated it: one
// record the wire could never carry sat at the head of an inference node's
// event stream, every round failed on it, and every record behind it
// waited for fifteen hours. Now the record is set aside once -- persisted
// with its reason, reported once -- and the records behind it are
// delivered in the same round.
func TestAnUndeliverableRecordIsSetAsideAndNeverBlocksTheRecordsBehindIt(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one", "poison", "three", "four")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sender := &poisonSender{poison: "poison"}
	var failedRounds []error
	var failedMu sync.Mutex
	rounds := make(chan struct{}, 16)
	go Deliver(ctx, stream, 0, Loop[sequencedRecord]{
		Send: sender.send,
		WaitForAppend: func(ctx context.Context) error {
			select {
			case rounds <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Millisecond):
				return nil
			}
		},
		OnRoundFailure: func(_ context.Context, err error, _ int) {
			failedMu.Lock()
			failedRounds = append(failedRounds, err)
			failedMu.Unlock()
		},
		OnSetAside: sender.onSetAside,
		RetryDelay: time.Millisecond,
	})
	// Several rounds pass: the replay and at least two incremental ones.
	for range 3 {
		select {
		case <-rounds:
		case <-time.After(30 * time.Second):
			t.Fatal("the delivery loop did not complete its rounds")
		}
	}
	cancel()

	if payloads := sender.sentPayloads(); strings.Join(payloads, ",") != "one,three,four" {
		t.Fatalf("the loop sent %v, want every record except the poison, in order", payloads)
	}
	sender.mu.Lock()
	offered, setAside := sender.poisonOffered, append([]string(nil), sender.setAside...)
	sender.mu.Unlock()
	if offered != 1 {
		t.Fatalf("the poison record was offered %d times, want exactly once: a record that can never "+
			"be delivered is never retried", offered)
	}
	if len(setAside) != 1 || !strings.Contains(setAside[0], "names a kind the wire does not carry") {
		t.Fatalf("the set-aside reports = %v, want one naming the complete reason", setAside)
	}
	failedMu.Lock()
	defer failedMu.Unlock()
	if len(failedRounds) != 0 {
		t.Fatalf("the loop reported failed rounds %v, want none: setting a record aside is not a failure", failedRounds)
	}
	reasons := store.setAsideReasons()
	if !strings.Contains(reasons[2], "record 2 can never be delivered") {
		t.Fatalf("the store's set-aside reasons = %v, want record 2 persisted with its reason", reasons)
	}
}

// TestASetAsideRecordIsNotReplayedOnTheNextConnection: the set-aside is
// durable, so a fresh loop from the same cursor -- the next connection --
// never offers the record again.
func TestASetAsideRecordIsNotReplayedOnTheNextConnection(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one", "poison", "three")
	if err := store.SetAside(context.Background(), 2, "record 2 can never be delivered"); err != nil {
		t.Fatal(err)
	}
	replayed, err := stream.ReplayAbove(context.Background(), 0)
	if err != nil {
		t.Fatalf("ReplayAbove(0) error = %v", err)
	}
	if len(replayed) != 2 || replayed[0].payload != "one" || replayed[1].payload != "three" {
		t.Fatalf("the replay = %v, want the two deliverable records and not the set-aside one", replayed)
	}
}

// TestASetAsideThatCannotBePersistedFailsTheRound: a set-aside the store
// refuses is a failed round, retried -- never a record silently skipped.
func TestASetAsideThatCannotBePersistedFailsTheRound(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one")
	sequence := int64(99) // no record at 99: the store refuses the set-aside
	loop := Loop[sequencedRecord]{
		Send: func(context.Context, sequencedRecord) error {
			return Undeliverable(sequence, errors.New("undecodable"))
		},
	}
	sentUpTo := int64(0)
	records := []sequencedRecord{{payload: "ghost", sequence: sequence}}
	err := deliverRecords(context.Background(), stream, loop, records, &sentUpTo)
	if err == nil || !strings.Contains(err.Error(), "could not set aside") || !strings.Contains(err.Error(), "undecodable") {
		t.Fatalf("deliverRecords() error = %v, want the set-aside refusal carrying the undeliverable reason", err)
	}
	if sentUpTo != 0 {
		t.Fatalf("the send mark moved to %d past a record that was neither sent nor set aside", sentUpTo)
	}
}

// TestTheRetryDelayGrowsAndResetsAfterRecovery: a streak of failed rounds
// waits longer each time, up to the cap, and the recovery is reported once
// with the length of the streak it ended.
func TestTheRetryDelayGrowsAndResetsAfterRecovery(t *testing.T) {
	schedule := retryBackOff(100*time.Millisecond, 800*time.Millisecond)
	schedule.RandomizationFactor = 0
	var waits []time.Duration
	for range 6 {
		waits = append(waits, schedule.NextBackOff())
	}
	want := []time.Duration{
		100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond,
		800 * time.Millisecond, 800 * time.Millisecond, 800 * time.Millisecond,
	}
	for index, wait := range waits {
		if wait != want[index] {
			t.Fatalf("the retry waits = %v, want %v: doubling, capped", waits, want)
		}
	}
	schedule.Reset()
	if wait := schedule.NextBackOff(); wait != 100*time.Millisecond {
		t.Fatalf("the first wait after a reset = %v, want the initial delay", wait)
	}
	fixed := retryBackOff(5*time.Second, 0)
	for range 3 {
		if wait := fixed.NextBackOff(); wait != 5*time.Second {
			t.Fatalf("a schedule without a larger cap waited %v, want exactly the fixed delay", wait)
		}
	}
}

func TestDeliverReportsTheRecoveryOnceWithTheStreakItEnded(t *testing.T) {
	store := newMemoryStore()
	stream := testStream(store, false)
	appendPayloads(t, stream, "one")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recorder := &loopRecorder{failures: 3}
	recovered := make(chan int, 4)
	go Deliver(ctx, stream, 0, Loop[sequencedRecord]{
		Send: recorder.send,
		WaitForAppend: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
		OnRoundFailure: recorder.onRoundFailure,
		OnRecovered:    func(_ context.Context, failedRounds int) { recovered <- failedRounds },
		RetryDelay:     time.Millisecond,
		MaxRetryDelay:  4 * time.Millisecond,
	})
	select {
	case failedRounds := <-recovered:
		if failedRounds != 3 {
			t.Fatalf("the recovery reported a streak of %d, want 3", failedRounds)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the loop never reported its recovery")
	}
	cancel()
	select {
	case extra := <-recovered:
		t.Fatalf("the recovery was reported twice (second streak %d)", extra)
	default:
	}
}

// TestSparseSequencesAreNotAGap: a stream whose sequences skip numbers --
// one that inherited them from a counter it once shared with other streams
// -- has nothing missing until retention actually deletes something. The
// lowest retained sequence sitting above the cursor is not evidence of a
// gap; a deletion is.
func TestSparseSequencesAreNotAGap(t *testing.T) {
	store := newMemoryStore()
	store.nextSequence = 3
	stream := testStream(store, true)
	appendPayloads(t, stream, "three")
	store.mu.Lock()
	store.nextSequence = 7
	store.mu.Unlock()
	appendPayloads(t, stream, "seven")

	replayed, err := stream.ReplayAbove(context.Background(), 0)
	if err != nil {
		t.Fatalf("ReplayAbove(0) error = %v", err)
	}
	if len(replayed) != 2 || replayed[0].payload != "three" || replayed[1].payload != "seven" {
		t.Fatalf("the replay over sparse sequences = %v, want the two records and no gap record", replayed)
	}
}
