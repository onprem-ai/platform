# Software update auditing and reporting

Status: proposed 2026-09-18. No implementation yet — this document is the
design record for the review. It builds on
`docs/architecture/updates.md` (the update
machinery) and stays inside the two existing machinery arcs: the node's audit
ledger and the error-report pipeline. It deliberately does not build a second
audit path — the control-plane audit receiver
([`audit-log.md`](../architecture/audit-log.md)) is the general who→revision→machine wire, and this
proposal's surfaces join onto the facts that arc will carry rather than
replacing them.

## What exists today

- **The node's audit ledger** (`internal/audit`): every state change writes a
  row in the same transaction as the change, with a stable action vocabulary
  (`download.claimed`, `download.failed`, `model-weight.added`,
  `replica.transitioned`, …) and a trigger that attributes the cause —
  `desired-state-revision` (the control plane's revision number) or
  `internal` (the deciding code's own function pointer). The model-weights
  download wiring is the pattern: claim and terminal failure are the two
  recorded transitions.
- **Error reports**: the updater already generates them for unexpected
  failures on both paths — the desired-state observer reports a digest
  mismatch or a malformed pin, the CLI wrapper reports the same class. The
  first live proof exists: the rc.2 CLI's wrong-field refusal produced a
  real error report on the installed node. Expected failures (network,
  unpublish) are notices with their next step, never reports — the
  classification rules hold today.
- **The who, already recorded**: the control plane's pin request stores
  `requested_by_user_id` and `requested_at` on the
  `desired_inference_node_lifecycle_manager_releases` row. The operator's
  identity is a control-plane fact; the node never learns a username, and
  never needs to.
- **Progress notices**: `SoftwareUpdateNotice` events flow node → outbox →
  management stream → control-plane ingester → Redis bus → the panel, with
  the stable phase vocabulary. They are transient by design — no replay, no
  persistence: the durable view was the node's reported version.

## The gaps

1. **The update lifecycle writes no ledger rows.** A switch — the largest
   state change a node can make to itself — is invisible to the audit
   ledger, while a model-weight download writes two rows.
2. **The notices leave no durable history.** A browser that was not open
   during an update sees nothing of it afterwards; there is no answer to
   "what updates happened on this node, and how did each end?"
3. **The who is recorded but surfaced nowhere.** The desired row knows who
   requested the pin; no API or panel view joins that fact with what the
   node then did.

## The design

Three layers, each inside an existing arc.

### 1. The node's ledger rows for the update lifecycle

The updater's transitions write rows with the existing vocabulary
discipline, in the same transaction as the change they describe — the
model-weights wiring's shape, applied to the update:

| Action | When | Trigger |
|---|---|---|
| `software-update.pinned` | the consumer accepts a pin that differs from the active install | `desired-state-revision` (the revision that carried the pin) |
| `software-update.installed` | the side-by-side install completed | `internal` (the consumer's function) |
| `software-update.switched` | the marker written and `current` flipped | `internal` |
| `software-update.healthy` | the restarted process cleared its marker | `internal` (the watch's function) |
| `software-update.rolled-back` | the never-healthy window rolled the active version back | `internal` |
| `software-update.failed` | an update attempt ended without a switch (expected or unexpected) | `desired-state-revision` or `internal`, by origin |

The revision is the join key: the control plane knows which revision carried
which pin and who requested it, so `software-update.pinned` at revision N
assembles, control-plane side, into "operator X pinned release Y at time Z."
The node's ledger never carries a username — identity is a control-plane
fact, joined by revision, exactly the shape Phase B generalizes.

### 2. The control plane's durable update history

The notices already ride the node-event pipeline; the ingester currently
drops them after the bus. The change: the ingester persists each notice as a
node event row (the pipeline the replica events already use), and one query
surface assembles the history per inference node —

- who requested the pin, and when (the desired row),
- the ordered phases the node reported (the persisted notices),
- the outcome: the node's reported version before and after (the node rows'
  history of `lifecycle_manager_version` values across hellos).

Surface: one API route (`/api/v1/inference-nodes/software-updates/history`,
command-oriented, administrator-scoped) and one panel section on the node
card (the update dialog gains a history list under the offer). This is a
domain surface like the error-report inventory — it queries joined facts, it
does not replicate them.

### 3. Failure evidence before the machinery starts: the boot record

A report is written by running code — so the update's crash cases are
handled by arranging that a crash is always followed by running code that
either finishes the job or reports. Three cases, by when the process dies:

| Crash timing | What follows | Report |
|---|---|---|
| before the switch | the old version restarts; the persisted pin retries the update | yes, when the retry reproduces a defect-class failure |
| after the switch, new version runs but never healthy | the pending-switch watch rolls back after the window | yes, with the rolled-back row and both versions |
| after the switch, new version crashes again and again before the window ends | its fifth start rolls back before it does anything else; the old version sends the rolled-back notice | yes, by the surviving reader |
| after the switch, new version never reaches its first line | nothing of it executes; systemd's start limit gives up | the surviving reader reports the absence (below) — the break-glass corner stays documented |

The instrument for the last two rows is the **boot record**: the new
version's startup writes a plain append log to its data directory from its
first instruction — process started, configuration loaded, store opened,
then one line per migration step with its result — before the reporting
machinery, the management stream, or anything else exists. The file is the
evidence a dying process leaves behind, and it needs no machinery to write.

The **surviving reader** is the old version: after a rollback (or on finding
a stale pending-switch marker), the running process reads the failed
target's boot record. A record whose tail shows a defect-class failure
becomes an error report carrying that tail; the history row records the
reason the rollback happened. An absent record is itself the finding — the
new version never reached its first line (an exec or linker-level failure),
the report says exactly that, and the operator break-glass procedure is the
named next step. Nothing is asked of the journal or of privileges the
service account does not have: the record is a file the node already owns.

### 4. Error-report coverage, made explicit

Unexpected update failures already report. The proposal makes the coverage
complete and tested rather than incidental: a rollback that itself fails, a
marker that cannot be read, a switch whose install root is unwritable — each
is an unexpected class with a test asserting the report and its operator
wording. Expected failures stay notices: an operator's retry is the fix, and
the rules forbid dressing an operator action as a defect.

### 5. The database across a failed migration: snapshot, then restore on failure — unconditionally

The honest baseline first: the node's store creates its schema with
idempotent `CREATE TABLE IF NOT EXISTS` statements — there are no versioned
migrations today, so nothing can fail yet. The first schema change an
idempotent create cannot express (an added column, a widened constraint) is
when this section becomes load-bearing, and it arrives with this rule
already decided:

**An update whose new version migrates the database takes a pre-migration
snapshot first; if that update fails — any reason — the rollback restores
it. Unconditionally.**

Why unconditional rather than a conditional restore for the one case where
the old code cannot open the migrated database: the node's SQLite is
megabytes (the terabytes are model weights in the data directory, which a
restore never touches), so the PostgreSQL-scale argument for keeping a
migrated database does not exist here — and the unconditional rule removes
every subtle requirement the conditional one carried. No reliance on
migrations being additive-only; no mixed-provenance state where the old
code runs on rows the failed version wrote during its health window; and a
retried update starts from the same bytes as the first attempt, so the
whole update-and-rollback cycle is idempotent from a fixed point.

The mechanics:

1. **Snapshot before the first migration step** — through SQLite's own
   backup path (`VACUUM INTO`), never a naive file copy beside a live WAL —
   to `<data>/state-backups/pre-migration-<from>-to-<to>.db`.
   **Retention: exactly one snapshot** (n=1): a snapshot is never deleted
   by the update that took it succeeding — the moment the database just
   changed is the worst moment to lose the recovery file — it is evicted by
   the *next* migration's snapshot, and the eviction writes the new
   snapshot first and removes the old one second, so a process dying
   between the two leaves two (harmless, the next cycle evicts) rather than
   zero. One snapshot matches the machinery's one-step automatic rollback,
   and staleness — not disk, at megabytes a copy — is the bound's reason:
   each older snapshot is more destructive to restore, because it erases
   the audit ledger's recent rows, the one thing in the database the
   control plane cannot resend. The honest edge this leaves: a manual
   multi-step rollback runs older code on a newer schema with no snapshot —
   the corner where additive-only migrations remain the safety net.
   The ordering makes the failure modes line up by construction: a missing
   snapshot always means no migration ran, and a plain code rollback is
   already byte-exact.
2. **The surviving version restores, never the failing one.** The old
   version's startup finds that it took over from a failed release (the
   rollback's record, or a pending-switch marker that names another release)
   and that the database has a newer schema than its own, restores its own
   pre-migration state from the snapshot (a database it can run on is left
   alone, so an older snapshot never replaces newer data; discarding any
   stale `-wal`/`-shm` beside the database — a snapshot restored into a
   live WAL is a corrupted view), records the restoration as a ledger row
   and a notice naming both versions, then runs. Even the cannot-execute
   corner works: break-glass points `current` back, and the old version
   performs the same restore-and-report. Broken code is never asked to
   clean up after itself.
3. **What a restore discards, honestly:** the failed version's writes
   during its health window — accepted desired-state revisions (the
   control plane resends them on reconnect; PostgreSQL is authoritative)
   and the attempt's ledger rows (the rollback path itself records the
   durable trace of the attempt). Nothing irreplaceable; the node's
   identity predates any migration and is inside the snapshot.
4. **Additive-only migrations stay good practice, demoted from load-bearing:**
   they keep manual later rollbacks and mixed fleets cheap, but the
   automatic path does not depend on them.

The boot record carries each migration step, so a migration failure's own
error — which step, what it hit — travels in the rollback's error report
instead of staying in the journal.

## Acceptance criteria (updated with the boot record and the migration rules)

1. An update driven from the panel produces, on the node's ledger, the
   pinned → installed → switched → healthy sequence, each row attributed by
   revision or function, with nothing else changed by the arc.
2. The history route answers for one node: who requested each update, the
   ordered phases, and the version movement — assembled from the desired
   row, the persisted notices, and the node's reported versions, never from
   a second copy of those facts.
3. A forced unexpected failure (an unwritable install root) generates an
   error report whose package carries the updater's own detail, and the
   panel's history shows the failed attempt with its notice wording.
4. A rollback after a never-healthy switch appears in the history as
   `rolled-back` with both versions named, and the ledger carries the
   matching row.
5. No username or operator identity reaches the node, its ledger, or its
   error-report packages; the join happens control-plane side, by revision.
6. A forced migration failure writes the failing step and its error to the
   boot record, and the rollback's error report carries that record's tail;
   the pre-migration snapshot exists, and the rollback restores the database
   to it byte-identically — the restored file's digest equals the snapshot's
   — with the restoration recorded as a ledger row and a notice naming both
   versions. A second, successful migration evicts the first snapshot only
   after its own is written, and exactly one snapshot remains.
7. A new version that cannot execute at all leaves no boot record; the
   surviving reader's report says exactly that and names the break-glass
   procedure.
8. A failed update whose new version ran no migration (no snapshot file)
   rolls back the code only, and the database is already byte-exact for the
   old version — no restore, and the absence of the snapshot is what proves
   it.

## Deliberately not in this proposal

- **The Phase B receiver**: the general audit wire to the control plane is
  its own registered arc; when it lands, the update's ledger rows ride it
  like every other row — this proposal neither waits for it nor duplicates
  it.
- **Node-side retention policy for the new rows**: the ledger's existing
  retention rules apply unchanged; updates are not special.
- **Alerting on failed updates**: the notices and the history surface make
  failures visible; wiring alert rules on top is a separate, small decision
  once the history exists.
