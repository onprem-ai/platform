// Package audit is the inference node's audit ledger
// (docs/architecture/audit-log.md, "The inference node's audit log"):
// every node-side state change and decision leaves one
// immutable record attributed to its trigger, offline-first in the node's
// own SQLite, in the same transaction as the state change it records.
//
// The disciplines this package owns:
//
//   - the CLOSED action vocabulary, a code-level enum validated on write:
//     an unknown action fails the write loudly, because a new action is a
//     deliberate code change in the change that introduces it — the audited
//     actions correlate to the state machines they drive;
//   - the trigger model: a desired-state revision (the control plane's
//     actor joins at that revision) or a node-internal function pointer
//     (the decision is the node's own);
//   - parameters redacted through the error-report redaction family and
//     bounded (docs/architecture/audit-log.md, "Parameters: dropped,
//     redacted, bounded"), with credential-named fields DROPPED entirely, not
//     redacted in place — a redacted password field still confirms the
//     field existed and invites probing; an absent one says nothing;
//   - append-only, same-transaction writes: the recorder inserts through
//     the caller's SQLite transaction, so a state change without its audit
//     row rolls back together with it.
package audit
