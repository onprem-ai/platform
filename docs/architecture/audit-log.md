# Audit log

Who did what, to which target, when, and what came of it. Two ledgers answer that
question, one per plane, because the state-placement rule decides where each fact lives:
the control plane owns operator identity, the inference node owns its own state.

- **The control plane's audit log** (`control_plane_audit_log`, PostgreSQL): every
  mutating control-plane command, by an operator or by the control plane itself, leaves
  one record. It is the only place an operator's identity exists: the identity stops at
  the authenticated request and never reaches an inference node.
- **The inference node's audit log** (`inference_node_audit_log`, the node's SQLite):
  every state change and decision on the node leaves one record attributed to what
  caused it on the node: the desired state revision that asked for it, or the node's own
  function that decided it. It works with no connection to the control plane.
- **The join is the desired state revision.** The control plane records every revision
  it builds for a node (`desired-state.revision-built`, target
  `<inference_node_id>/<revision>`); the node attributes each change to the revision
  that caused it. Who acted, which revision that produced, and what then happened on the
  machine are read across both ledgers at `(inference_node_id, revision)`.

Each ledger is named for its owner, not its subject, like `control_plane_settings`: the
control plane's log also carries actions that never touch a node (sign-in, keys, users,
certificates, settings).

## The control plane's audit log

The recorder is `control_plane/audit.py` (`record_audit`, `record_refusal`); the query
routes are `control_plane/audit_routes.py`; the refused-attempt path is
`control_plane/audit_refusals.py` and `control_plane/error_reports/request_traces.py`.

### Actors

Every record carries exactly one actor, and `actor_kind` says which kind. Operator or
system is a first-class question, never an inference.

- **`user`**: an authenticated account. `actor_user_id`, `actor_username` (a snapshot
  at the time of the action: an account renamed later does not rewrite who acted),
  `actor_control_plane_api_key_id` (the control plane API key the action was taken with;
  NULL for a browser session), and `client_ip`, the address the request came from
  (`source_address_of` in `control_plane/request_identity.py`, the one way to read it).
  For an MCP tool call the address is the one the agent's own request came from, on
  every record the tool call writes. The list answers the key's name beside its id
  (`actor_control_plane_api_key_name`), read from the key's own record for the whole
  page in one query; the audit table stores the id only, and a key is revoked, never
  deleted, so the name is always there.
- **`system`**: the control plane acting on its own (a revision it builds, a node's
  enrollment or departure, a provisioned key, a recovery command run on the machine).
  When a seeded system account acted, the record carries its real id and name; when the
  control plane acted with no account, both are NULL. A placeholder name such as
  `system` is never written (the no-invented-values rule).

### The record

The record is origin-neutral: an action happened, and something caused it. No column
assumes the cause was an HTTP request; what an HTTP request adds lives in the trigger.

| Column | Meaning |
|---|---|
| `audit_log_id` | UUID, minted per record |
| `occurred_at` | when it happened; the timeline order |
| `actor_kind`, `actor_user_id`, `actor_username`, `actor_control_plane_api_key_id`, `client_ip` | the actor (above) |
| `action` | a member of the closed vocabulary (below) |
| `trigger_kind`, `trigger` | what fired it (below) |
| `inference_node_id` | the inference node it touched, when one; the dominant filter |
| `routing_model_id` | the routing model a deploy, restart or undeploy touched; the Status page's timeline places the action on that model's lane. NULL for every other action |
| `targets` | `[{"kind": "...", "id": "..."}]`, at most 32 |
| `parameters` | the action's inputs, credential fields dropped and bounded (below); NULL when there is nothing to record |
| `outcome` | `succeeded`, `refused` or `failed` |
| `outcome_reason` | why it was refused or failed, in operator words; cropped, never refused |
| `error_report_id` | the error report written for this attempt, when one was |

`error_report_id` is a reference, not a foreign key: error report packages are evicted
to their cap while audit records stay. A record without one carries, in the API answer,
`error_report_absent_reason` saying why (a success writes no report; a refusal of the
operator's own input may write none).

Indexes: `occurred_at`, `(actor_user_id, occurred_at)`, `(inference_node_id,
occurred_at)`, `(routing_model_id, occurred_at)`, `action`, `trigger_kind`,
`error_report_id`.

### The action vocabulary

`action` is a closed vocabulary, `AUDIT_ACTIONS` in `control_plane/audit.py`. A write
with a value outside it fails loudly, and a route that declares an unknown action with
`audited(...)` fails at import. Adding an action is a deliberate change in the change
that introduces the command, because the audited actions correspond to the state
machines they drive. Where a command route already names the operation, the action
reuses that name (`inference-service.deploy`, `cached-file-set.remove`,
`control-plane-api-key.create`, `settings.error-trace-policy.update`); the area names
come first so the list sorts by area. `GET /api/v1/audit-log/list-actions` answers the
whole vocabulary. The vocabulary holds only actions the code writes: an action for a
command that does not exist yet (first-user setup, a retention purge, the delivery of an
inference node's records) is added with that command. The `action` column has no
database check, so removing an action no release wrote changes no table.

Three actions are not commands of one route:

- `desired-state.revision-built`: the record of a new desired state revision for a
  node, the control plane's half of the join.
- `auth.login-failed`: a refused sign-in, with the attempted username and the client
  address, never any credential. Failed sign-ins are a security signal and belong in
  the trail.
- `request.refused`: a refused or failed request that is not an attempt of an audited
  command (the route guard's 401, 403 and 404 included), recorded when the error trace
  policy says so ([Error trace policy](error-trace-policy.md)).

### Triggers

The trigger answers what fired the action, kept out of the action name so the
vocabulary stays one word per action. `trigger_kind` is the indexed dimension;
`trigger` holds the kind's context, and every kind carries the pointer to follow back to
the source:

| `trigger_kind` | `trigger` |
|---|---|
| `api` | `{"method", "route", "request_id"}`: an HTTP request, from a browser session or from a script with a control plane API key (`actor_control_plane_api_key_id` tells the two apart) |
| `mcp` | `{"method", "route", "request_id"}`: a tool call an agent made through the MCP endpoint (`/mcp`, `/mcp/flat`); the route is the one the tool ran |
| `grpc` | `{"service", ...}`: the enrollment or management service call that caused it |
| `internal` | `{"function": "control_plane.model_weight_upgrade"}`: the code pointer |

The table's check (`ck_audit_log_trigger_kind`, migrations `0133_audit_trigger_kind_check`
and `0139_audit_trigger_kind_mcp`) admits these four kinds and no other: a kind is added
with the code that writes it.

`mcp` is decided in one place. The route behind a tool is the route a page or a script
calls, and it names its trigger `api`; `record_audit` stores `mcp` in its place when the
action is a tool call an agent made through the MCP endpoint
(`came_through_mcp_endpoint` in `control_plane/request_identity.py`), so no route decides
it. A refusal at the endpoint's own gate (a key that does not verify, before any tool
runs) is `mcp` too. The built-in DevOps agent calls the same tools in process and never
passes the endpoint: its records are `api`. A record of an action through MCP therefore
names the acting user, the key, the agent's address and the kind `mcp`.

`trigger_ref` in the list filter matches any value inside `trigger`, so one request, one
node session or one function can be followed through the trail. The `request_id` is
minted per record; the control plane has no request correlation id that one command's
record and the revision record it caused would share.

### Attempts as well as successes

A command that succeeded and a command that was refused both leave a record, so who
tried is as answerable as who did.

- **Success**: the route writes the record in its own database session, so the change
  and its record commit together or not at all.
- **Refusal (409) or failure (5xx)**: the route's transaction rolls back, because the
  refusal is the point. The exception handler that turns the failure into an error
  report then writes the attempt's record in its own short transaction
  (`record_refused_command`), carrying the command's action, the refusal sentence and
  the id of the error report it just wrote. The toast, the `/audit` row and the error
  report page therefore name the same report, matched by id rather than by time. The
  report is started first so the record can carry its id; a report that could not be
  written leaves the record with no link, never an invented one; a record that cannot
  be written is logged with its complete reason and never turns the 409 into a 500.
- A route that writes its own record of a refusal (a refused sign-in is
  `auth.login-failed`) is not recorded a second time.

### Parameters: dropped, redacted, bounded

The parameters snapshot is an API body or a function's arguments, under the same rules:

- Credential-named fields (`password`, `secret`, `token`, `key`, `api_key`,
  `license_key`, `authorization`, `credential` and the like) are dropped entirely, at
  every depth, not redacted in place. A redacted password field still confirms the
  field existed and invites probing; an absent one says nothing.
- The serialized snapshot is bounded at 16 KiB. A larger one is kept as its first
  16 KiB with the marker `…(truncated)`, so a reader knows the bound fired.
- `outcome_reason` is cropped rather than refused, like every operator text (CLAUDE.md,
  "Crop text, refuse identities"); a refused request's reason passes the redactor
  before it is recorded.

### Written once

The application only inserts. Migration `0090_audit_log_insert_only` adds triggers that
refuse every UPDATE, DELETE and TRUNCATE of the table, naming the table, so neither a
defect nor someone holding the control plane's database access can quietly rewrite who
did what. A migration that must backfill existing rows disables the triggers for its own
statements and says so. The table's owner can still drop the triggers; a separate
insert-only database role and an off-host copy of the records are the stronger answers
and are not built.

Records are not chained by hash. Anyone able to write the table could recompute the
chain, and every write would have to read the latest hash first, which forks the chain
under concurrent writers.

### Reading it

- `POST /api/v1/audit-log/list`: filters `actor_user_id`, `actor_kind`, `trigger_kind`,
  `action`, `exclude_actions`, `inference_node_id`, `occurred_from`, `occurred_until`, `trigger_ref`,
  `audit_log_id`; `limit` 1 to 500, default 25; newest first; rows
  without `trigger`, `parameters` and `error_report_absent_reason`, which
  `include_details: true` adds; `next_cursor` is the
  oldest record of the page, and a cursor naming no record is refused with 422. Each
  record names its key by id and by name (`actor_control_plane_api_key_id`,
  `actor_control_plane_api_key_name`); `trigger_kind: "mcp"` answers what agents did. The
  question the log exists for, "everything that touched this inference node today,
  newest first, with who did it", is one request.
- `GET /api/v1/audit-log/list-actions`: the vocabulary, for the action filter.
- Both require `audit-log:read`. The trail names users, so reading it is withheld from
  the Operator role; an Administrator holds it, and a control plane API key holds it
  when its scopes do.
- The `/audit` page lists and filters the records and links each one to its error
  report. Its actor cell says who acted and how: the user alone for a browser session,
  "<user>, with <key name>" for a control plane API key, and "<user>, through MCP,
  with <key name>" for an agent's tool call. Its filter **Through** narrows by
  `trigger_kind`: API or browser (`api`), MCP (`mcp`), inference node (`grpc`), the
  control plane itself (`internal`). The Status page's timeline shows deploys, restarts and undeploys on their
  model's lane through `routing_model_id`.

Records are kept indefinitely. The table holds one row per command; there is no
retention setting and no purge.

## The inference node's audit log

The record types and the recorder are `internal/audit`; the table and its transactions
are `internal/state` (`audit.go`); the CLI is `onprem-ai-node audit-log list`.

### What is recorded

Every transition and decision of the node's state machines, in their own vocabulary
(`internal/audit/audit.go`, closed and validated on write like the control plane's):

- the download queue: `download.enqueued`, `download.claimed`, `download.cancelled`,
  `download.dismissed`, `download.failed`;
- the model weight directories in the node's database: `model-weight.added`,
  `model-weight.removed`, and `cached-file-set-directory.changed`;
- replicas and GPUs: `replica.transitioned` (one row per phase transition, written
  beside the node event that delivers it), `gpu.allocated`, `gpu.drained`,
  `gpu.health-event-detected` (an Xid error, a row remapping or an uncorrectable ECC
  error the DCGM health scrape found);
- the node itself: `node.adopted` (a workload that survived a restart),
  `node.unclean-shutdown-detected` (with the error report it wrote),
  `control-plane-address.switched` (one row per switch between the announced addresses
  and the recovery list, never per retry), `maintenance.started`,
  `maintenance.entered`, `maintenance.ended`;
- software updates: `software-update.pinned`, `.installed`, `.switched`, `.healthy`,
  `.rolled-back`, `.failed`, `.restored`, `.pruned`.

### Triggers: what caused it on the node

The node never learns who clicked. Its actor is the trigger, one of two kinds
(`trigger_kind`, enforced by a CHECK):

- `desired-state-revision`: `{"kind": "desired-state-revision", "revision": 7}`. The
  person behind the revision is in the control plane's log, at the same revision.
- `internal`: `{"kind": "internal", "function": "modelweights.manager.claim"}`: the
  node's own decision, with the code pointer to follow (the claim of a download, its
  terminal failure, adoption, the unclean shutdown check, the DCGM health scan, the
  updater, maintenance, the address selection).

Records carry `outcome` and `outcome_reason` (redacted), `targets` and `parameters`
under the same rules as the control plane's: credential-named fields dropped, the
snapshot bounded at 16 KiB with the same marker.

### Same transaction as the change

A record whose state change is a row in the node's own database is written in that
change's transaction (`RunInTransaction` with `AppendAuditRecordInTransaction`): either
failing rolls both back, so a change without its record cannot commit. A record whose
change lives elsewhere (the download queue's own database, an engine process, a start
marker) is written in its own short transaction, and the site that wrote it surfaces a
failure loudly. The node's log is append-only by its code; its SQLite has no trigger
that refuses changes.

### Reading it on the node

`onprem-ai-node audit-log list [--filter-action ACTION] [--revision N] [--since TIME]
[--limit N]` prints the records as JSON, newest first. It reads the local database
only, which is what an operator needs on a node that cannot reach the control plane.

### Delivery to the control plane

Not built. The table already carries the delivery shape (`delivery_sequence`,
`acknowledged`, `set_aside_at`, `set_aside_reason`), and `audit.NewDeliveryStream`
builds a stream over the same sequenced delivery machinery the node event outbox uses
(`internal/sequenceddelivery`: replay above the control plane's acknowledged cursor,
set aside a record that can never be carried). What is missing is the wire: no contract
message carries an audit record, the control plane does not store the node's records,
and no query joins the two ledgers. The delivery lands without a change to the node's
table, and until then the node's log is read only on the node. Delivery failure, once
built, never blocks the node: the node's log is authoritative for the node.

The wire must state the control plane's cursor while the stream stays up, not only at
the handshake: in `ControlHello` and in every `ManagementStreamHeartbeat`, the way the
node's event streams do (`contracts/management.md`, "Event streams"). A cursor stated
only at the handshake leaves every record sent afterwards unacknowledged for as long as
the connection lasts, and a backlog measured from it reads as a delivery that stopped
on a node where everything works.

## Not built

- Delivery of the node's records and the joined query (above).
- Retention: both logs keep every record.
- An insert-only database role and an off-host copy of the control plane's records.
- A request correlation id shared between a command's record and the revision record it
  caused; the revision record is attributed to the control plane (`system`,
  `internal`) today, and the command's own record carries the operator.
- First-user setup is not recorded, and no scheduled job writes a record: neither has an
  action or a trigger kind until it is built.

## Why each rule

| Rule | Why |
|---|---|
| Insert-only, refused by the database | History that can be rewritten is not an audit trail |
| Same-transaction writes | No state where the action happened and its record is lost |
| Attempts and refusals recorded | "Who tried" is as answerable as "who did" |
| Username snapshot | A rename must not rewrite history |
| Sign-in failures recorded, credentials never | The trail shows probing without becoming a leak |
| Credential fields dropped, not redacted | A redacted field still confirms the field existed |
| Bounded parameters | The trail cannot become a denial-of-service vector or a data leak |
| Reading needs `audit-log:read` | The trail names users |
| `system` actor explicit, NULL when no account | Operator or system is a first-class question; no invented names |
| Origin-neutral record | An HTTP request is one entry point of many |
| Closed action vocabulary | The audited actions follow the state machines; a new action is a deliberate change |
| Two ledgers, one join | The node owns its state's timeline, the control plane owns operator identity; the revision joins them |
