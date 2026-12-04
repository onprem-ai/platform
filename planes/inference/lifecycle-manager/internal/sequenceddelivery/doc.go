// Package sequenceddelivery is the unified machinery for one producer's
// sequenced record stream with an acknowledged cursor. The node-event
// outbox and the audit ledger both deliver durably appended records above a
// cursor their consumer acknowledged, and the bugs discovered on one must
// benefit the other — so the cursor guard, the replay assembly, and the
// delivery loop live here once, generic over the record type.
//
// The guards this package owns, each learned the hard way on one consumer:
//
//   - the cursor validation that refuses a value at or beyond MaxInt64: the
//     int64 conversion of such a cursor wraps negative, which once replayed
//     everything while the warning above it said nothing was replayed — and
//     silently acknowledged nothing on the acknowledge path;
//   - strictly-increasing sequences on every read: a store that reorders,
//     repeats, or returns a record at or below the cursor it was asked to
//     read above is not replayable, and the refusal names both numbers;
//   - ack-only-after-durable-processing: the delivery loop NEVER
//     acknowledges. What a connection has put on a wire is not what the
//     consumer stored; the durable cursor moves only when the consumer says
//     so (its handshake, or a cursor it states while the connection stays
//     up), never because records were sent.
package sequenceddelivery
