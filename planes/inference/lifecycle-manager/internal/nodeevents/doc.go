// Package nodeevents is the inference node's durable event outbox: one
// event stream per payload kind (replica events, error reports, software
// update notices), each appended to SQLite first and put on the wire second,
// with replay above the control plane's cursor for that stream after every
// reconnect. The streams are independent: each numbers, delivers,
// acknowledges and retries its own events, so a stream that cannot deliver
// never holds up another.
//
// Nothing an operator must hear about is logged per retry: a delivery
// failure is reported when it starts, reminded at most every fifteen
// minutes, and its end is reported once. An event that can never be
// delivered (it cannot be decoded, or its message does not carry its
// kind's payload) is set aside -- kept on disk with its reason, reported
// once, never sent again -- and the events behind it carry on. This
// release's write path refuses such an event before it reaches the disk; the
// set-aside is for rows it did not check: a row a later release wrote before
// the node was rolled back to this one (a payload this release cannot
// read), or a row damaged on disk.
//
// We do not adopt a messaging framework (Watermill's forwarder and poison
// queue were considered): the transport is fixed to the node's own
// management stream, the control plane owns the cursors in PostgreSQL and
// hands them over in the handshake, and a poison queue here is one status
// column on the table this package already owns.
//
// The cursor mechanics — the unrepresentable-cursor refusal, the replay
// assembly with its retention-gap reporting, the guarded reads, the
// set-aside, and the delivery loop itself — live in
// internal/sequenceddelivery, shared with the audit ledger; this package is
// the outbox's store adapter, its payload-kind table, and the delivery
// health that outlives one connection.
package nodeevents
