# Management stream scenarios

Each file here describes the management stream at its boundary: the
inference node's side of its connection to the control plane. A scenario
scripts the control plane (which addresses answer, what each connection
does, what it sends), the node's own facts (its event outbox, its workload
observation, its certificate) and the passage of time, and states what the
node does in answer: the connections it attempts and in what order, the
messages it sends on each, the results it answers desired states with, the
events it replays, the status it reports, and when it stops.

Nothing in a scenario names an internal field, a lock or a goroutine.
`scenario_runner_test.go` is this package's runner. It runs the real
client over real gRPC with mutual TLS 1.3, against a scripted control plane
on in-memory connections, inside `testing/synctest`: time passes only when
the scenario says so, and every timer (the reconnect backoff, the
renewal due time, the retry delays) fires exactly.

## File shape

```yaml
scenarios:
  - name: the-node-registers-first-and-the-confirmation-comes-first
    known_defect: <the issue's URL>   # optional, see below
    node: {...}             # optional, see below
    control_plane: {...}    # optional, see below
    steps: [...]
```

A scenario with `known_defect` pins the intended behavior of a defect
reported in that issue, which the current client does not meet yet. The
runner skips it by default, naming the issue, and runs it when
`KNOWN_DEFECTS=1`, where it fails until the fix lands. The fix removes the
key in the same change.

## Node

```yaml
node:
  addresses: [192.0.2.10:443, 192.0.2.11:443]  # the bootstrap control-plane addresses (default one: 192.0.2.10:443)
  desired_state_revision: 0      # the revision the node remembers at start (default 0)
  same_endpoint_retries: 3       # how often the last connected address is retried first (default 3)
  reconnect_initial_seconds: 1   # the backoff floor (default 1)
  reconnect_max_seconds: 30      # the backoff ceiling (default 30)
  certificate_lifetime_days: 30  # the node certificate's lifetime; it was issued an hour before the start (default 30)
  certificate_names_other_node: false  # the certificate names another node than the node runs as (default false)
  joined: true                   # false: the node has no certificate at all (default true)
  workloads: true                # the node reports workload observations (default true)
  transfers_take_seconds: 5      # a file transfer the control plane asks for completes on its own after this long; absent: only a finish_transfer step completes it
  reports_snapshots: true        # the node sends a snapshot when it connects and on every snapshot_request (default false: it sends none)
```

The node's identity, its boot id and its version are fixed by the runner;
expectations never name them.

## Control plane

What every address does unless a step changes it:

```yaml
control_plane:
  addresses:
    192.0.2.10:443: accept     # accept | refuse_connection | refuse_stream | close_before_confirmation | close_after_confirmation | confirm_other_first | certificate_omits_address
    192.0.2.11:443: refuse_connection
  event_cursors: {inference-service-replica-event: 0, error-report: 0, software-update: 0}
  holds: [renewal_answer]      # holds armed before the node starts, for calls its first connection makes at once
  refuse_renewals: true        # every certificate renewal is answered with a refusal
```

| Behavior | What the control plane does |
|---|---|
| `accept` | Completes TLS, reads the registration, confirms it, and keeps the stream open, answering renewals |
| `refuse_connection` | Nothing listens: the connection attempt fails |
| `refuse_stream` | Completes TLS and refuses the stream with a status (see `refuse_stream` step) |
| `close_before_confirmation` | Reads the registration and closes the stream without confirming it |
| `close_after_confirmation` | Confirms the registration, then closes the stream |
| `confirm_other_first` | Answers the registration with a desired state instead of the confirmation |
| `certificate_omits_address` | Presents a certificate that names another address than the one the node dials, from the next TLS handshake on: a stream already open stays, every new connection fails the check |

An address that refuses streams names its status under `refusals`: the
gRPC status code, the refusal's reason (the `ErrorInfo.reason` of
`contracts/management.md`, "Refusals"), and the operator message. Without
`reason` the status carries no `ErrorInfo`: an unexpected refusal.

```yaml
control_plane:
  refusals:
    192.0.2.10:443: {code: PERMISSION_DENIED, reason: INFERENCE_NODE_REMOVED, message: "This inference node was removed from the control plane."}
```

An address not listed refuses connections. The confirmation carries the
`event_cursors`: the highest sequence of each event stream the control
plane says it holds.

## Steps

Every step is a mapping with exactly one key. After every step that is not
an expectation, the runner **settles**: it lets the node and the control
plane run until every piece of work is blocked on time passing or on
another input. Time never passes on its own; only `advance` moves it.

When the steps end, the runner stops the node (as `stop` does) and the
control plane.

| Step | Meaning |
|---|---|
| `advance: <seconds>` | Time passes. |
| `address: {address, behavior}` | From now on the address behaves this way (a table value above). |
| `refuse_stream: {address, code, reason, message}` | The address refuses the stream with this gRPC status code (`PERMISSION_DENIED`, `UNAUTHENTICATED`, `UNAVAILABLE`, ...), refusal reason (optional) and message. |
| `close_stream: {}` | The control plane ends the live stream cleanly. |
| `break_stream: {}` | The live connection breaks: the transport fails under both sides. |
| `send: {kind, ...}` | The control plane sends one message on the live stream (see Messages). |
| `append_event: {kind, id}` | The node durably records one event of this kind for delivery (`inference-service-replica-event`, `error-report`, `software-update`); `id` names it in expectations. |
| `set_workloads: {resources: [{kind, id, phase}]}` | The node's workload observation now reports these resource results; phases `READY`, `FAILED`, `PENDING`, ... |
| `hold: {operation}` | The next call of the operation blocks until `release`: `apply` (the node applying a desired state; a stop gives it up), `receive` (the control plane taking in the node's next message; everything behind it waits unread, and is lost if the connection ends first), `renewal_answer` (the control plane answering a certificate renewal), `observe` (the node reading its workloads' resource results, for a desired state result or a progress report). |
| `release: {operation}` | The held call proceeds (or, if it has not begun yet, the hold is withdrawn). |
| `finish_transfer: {id}` | The file transfer the control plane asked for under this id finishes now. |
| `stop: {}` | The node's ordered shutdown runs, and the step ends when it has. |
| `observe: {...}` | Read the node's status (see Status). |
| `expect: {...}` | Check what the control plane saw (see Expectations). |

### Messages

| `kind` | Fields | What it is |
|---|---|---|
| `desired_state` | `revision`, `node: other` (optional), `trust_bundle: new_root` (optional) | A desired state for this node (or, with `node: other`, for another node), optionally carrying a trust bundle with a new root |
| `topology` | `revision`, `endpoints: [address, ...]` | The control plane's endpoints, all enabled |
| `snapshot_request` | | A request for a node snapshot |
| `file_transfer_request` | `id` | A request for a file transfer; the node's transfer runs as `transfers_take_seconds` says and answers `file_transfer_completed <id>` |

## Status

```yaml
- observe:
    connected: true
    address: 192.0.2.10:443
    desired_state_revision: 2
    membership: inference-node-removed   # the stop code; absent or null: none
    refusal: true                        # the node holds an operator refusal message
    stopped: true                        # the connection loop ended
    stop_reason: membership               # membership | none
    certificate_renewals: 1
```

Every key is optional; only the ones given are checked.

## Expectations

```yaml
- expect:
    attempts: [192.0.2.10:443, 192.0.2.11:443]   # every connection attempt reaching TLS or failing, in order
    attempts_between: [16, 23]      # the number of attempts so far lies in this range (for jittered waits)
    registrations: 3                # registrations the control plane received
    sent: [hello, snapshot, desired_state_result ACCEPTED 1, desired_state_result RECONCILING 1, event inference-service-replica-event e1]
    results: [ACCEPTED 1, RECONCILING 1, APPLIED 1]   # every desired state result, in order
    events: [e1, e2]                # the events the control plane received, by id, in order, across connections
    events_by_kind:                 # the same, per event stream; streams are independent, so only the order within one is promised
      inference-service-replica-event: [e1, e2]
      error-report: [r1]
    renewals: 1                     # certificate renewal requests the control plane received
    held: [apply]                   # the calls a hold is blocking right now, sorted
    applied: [1 applied, 2 given up]  # how each application of a desired state ended, in order
    reachable_announced: [192.0.2.10:443, 192.0.2.20:443]  # announced addresses whose check passed, in the latest snapshot on the live stream (needs reports_snapshots)
    unreachable_because: {192.0.2.21:443: "connection refused"}  # a fragment of each failed check's reason, in the same snapshot
```

`sent` lists the messages the control plane received on the most recent
connection, in order, by payload: `hello`, `snapshot`, `telemetry`,
`desired_state_result <STATE> <revision>`, `event <payload kind>
<id>` (events by the id their `append_event` gave), `event transfer`,
`event replica_status`, `event connection`, `certificate_renewal`,
`file_transfer_completed <id>`. A
message kind a scenario does not mention in `sent_kinds` is ignored:

```yaml
- expect:
    sent_kinds: [hello, desired_state_result, event]   # only these kinds are listed and compared
    sent: [hello, desired_state_result ACCEPTED 1, desired_state_result RECONCILING 1]
```

Without `sent_kinds`, telemetry and connection-status events are left out
(they depend on node data no scenario scripts) and everything else is
compared.

## What the runner fixes

- Every address is reached through the same TLS server name and endpoint
  identity the real control plane presents; the node's certificate is
  verified on every connection. Certificates are issued inside the
  scenario's clock.
- The node runs on a real SQLite store, with the scenario's bootstrap
  addresses.
- The node has no node data (no telemetry, no hardware inventory), so the
  stream carries only what the scenario causes: no telemetry, no connection
  status events, and no snapshot (a snapshot carries the inventory).
- The randomness in the reconnect backoff's jitter and in the order of
  untried announced addresses is real: scenarios advance past the jitter's
  upper bound (1.2 times the backoff) and list announced addresses whose
  order does not matter with `attempts_unordered`.

## What is not pinned

- **The stream's heartbeat.** The client sends its
  `ManagementStreamHeartbeat` every 3 seconds and ends a stream whose
  control plane sent nothing for three intervals. No scenario drives
  that time: the runner pins the interval far beyond any scenario's
  virtual time, because a beat at the contract's cadence would appear in
  every `sent` expectation between the steps' advances, and the scripted
  control plane answers nothing on its own, so the node's silence rule
  would end every stream. The heartbeat's cadence and its silence rule
  are pinned by the client's own test (`heartbeat_test.go`). Vocabulary
  for it (a send kind, a node-side interval, a control plane that answers
  or falls silent) is owed to this language.
- **How the last stream ends on a stop.** The ordered stop puts the
  node's half-close (END_STREAM) on the stream and then cancels the
  stream. gRPC queues the half-close; when the cancel reaches the
  transport before the queued frame is written, the transport drops it
  and resets the stream instead. In this runner the control plane reads a
  reset in roughly 4 of 10 stops that follow a transfer completion. The
  messages sent before the stop arrived in every run, and the scenarios
  pin that; whether the end is clean is a race in the current
  implementation, so no scenario pins it. The runner keeps the
  expectation key `stream_ended_cleanly: true` for the day the stop waits
  for its half-close to be written.
