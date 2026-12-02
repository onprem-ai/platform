# Console log follow and the console log archive

Status: proposed, 2026-09-27

## Problem

An operator can watch an inference service replica's deployment console log while the
deployment runs: the containers' output from their start until the replica reaches a
terminal phase (`docs/proposals/console-log-streaming.md`). Two things are missing.

1. **After the deployment, the output is gone.** The live window in Redis evaporates
   five minutes after the stream finishes, and the console log archive the streaming
   design promises -- the whole run, in object storage, downloadable -- was never built.
   An operator debugging last Tuesday's failed deployment has nothing to read.
2. **A running model cannot be observed at all.** Once the replica is ready, its
   deployment stream ends by design, so requests to a serving model, its warnings, its
   crashes-in-waiting add no line anywhere an operator can reach. The only way to read a
   serving model's output today is a shell on the inference node, which the operator
   surface rule forbids as the only path.

## Decision

Two features on the one console log path. Nothing here adds a transport: follow streams
and archives travel exactly where deployment streams already do.

### 1. The console log archive (completing the streaming design)

When a console log stream finishes, the control-plane backend instance holding the
node's management stream asks the node for the stream's full log file through the
inference node file transfer:

```
inference-nodes/<inference_node_id>/console-log-archives/<console_log_stream_id>/console.log
```

The node uploads the file its producer wrote -- the same redacted lines, ANSI stripped
-- as it is, not zipped. The control plane verifies the size and SHA-256, stores it in
object storage under `console-log-archives/<console_log_stream_id>/console.log`, writes
`archive_object_key`, `archive_byte_size`, and `archive_sha256` onto the stream's
registry row, and tells every subscribed browser through the console log bus that the
archive landed.

- **What is archived:** every finished stream whose source writes a log file. A
  followed stream (below) writes none and is never archived: it is on-demand
  observation, and the container engine's own log is its record.
- **Reading it:** `POST /api/v1/logs/read-archive` answers the archive's
  text (bounded: the last 2 MiB, with a first line saying what was left out), which the
  console log panel renders when the live window is gone; `GET
  /api/v1/logs/download-archive?console_log_stream_id=` downloads the
  whole file.
- **A missing archive is expected, never a defect.** The node was disconnected when the
  stream finished, the file was swept by the node's own retention, or the upload failed:
  the row keeps no archive reference, the panel says "The archived console log is not
  available: <reason in operator words>", and the registry row's other facts stay.
- **Retention:** the control plane keeps the newest 1000 console log archives; the sweep
  that runs after each stored archive deletes the oldest objects beyond that and clears
  their references. A bound with a reason, not a setting: no operator acts on it, and an
  archive is a debugging aid, not a record the platform depends on.

### 2. Console log follow

An operator opens a replica's **live logs**: the most recent output of every process
the replica runs, then new output as it happens, for as long as the dialog stays open.

**The contract names what is followed, never how it runs.** A follow request names a
typed target -- today an inference service replica -- and the node resolves the
target's output sources itself: each container's log through the container engine for a
container replica, the engine process's captured standard output and error for a
direct-process replica. A new runtime is a new reader on the node; the contract does not
change. A future target (the inference node's own service log) is a new member of the
target `oneof`.

**Every chunk says whose output it carries.** `ConsoleLogChunk.output_source` names the
process the chunk's lines came from (a container's name from the deploy profile, or
`engine` for a direct process); the producer starts a new chunk whenever the source
changes. The deployment stream uses the same field instead of the `[container] ` prefix
it used to write into the text, so every multi-process stream reads alike.

#### The wire contract

```protobuf
// ControlPlaneMessage payload 23
message ConsoleLogFollowRequest {
  string console_log_stream_id = 1;  // minted by the control plane: the follow's identity
  oneof target {
    InferenceServiceReplicaOutputTarget inference_service_replica = 2;
  }
  uint32 history_line_count = 3;        // recent lines per output source before following
  google.protobuf.Timestamp follow_until = 4;  // the lease; a repeat with a later value renews it
}

message InferenceServiceReplicaOutputTarget {
  string inference_service_replica_id = 1;
}

// ControlPlaneMessage payload 24
message ConsoleLogFollowStop {
  string console_log_stream_id = 1;
}

enum ConsoleLogSource { ...; CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_OUTPUT = 5; }
enum ConsoleLogStreamOutcome { ...; CONSOLE_LOG_STREAM_OUTCOME_STOPPED = 4; }
message ConsoleLogChunk { ...; string output_source = 10; }
```

- **The control plane mints a followed stream's id.** The browser must subscribe to the
  stream before the node's first chunk arrives, and a node-minted id would cost a
  request/answer round trip through the stream holder. A deployment stream's id stays
  node-minted; the two never collide because both are UUIDs.
- **The node answers with the stream, not with a result message.** A follow the node
  cannot serve -- an unknown replica, a replica with nothing running, the node's follow
  limit reached -- is one terminal chunk, outcome `FAILED`, whose line says why in
  operator words. The viewer is already subscribed to that stream, so the reason lands
  exactly where the operator is looking.
- **A follow ends by stop, by lease, or by its target.** `ConsoleLogFollowStop`, or
  `follow_until` passing, ends the stream `STOPPED`. The replica's processes ending --
  undeploy, restart, crash -- ends it `INTERRUPTED` with a line saying what happened; a
  restart does not silently re-attach to the new containers, because the operator should
  see the restart.
- **Bounds on the node** (constants with reasons): at most 8 concurrent follows per
  inference node (each is one reader per output source); `history_line_count` at most
  1000 per output source (the default 500); a lease at most 5 minutes ahead. A request
  beyond a bound is clamped, and the clamp is said in the stream's first line.
- **No local file.** A followed stream writes no log file on the node and is never
  archived: the follow is observation of a log the container engine (or the engine
  process capture) already keeps.

#### Direct-process replicas

The engine executor keeps each launched engine's standard output and standard error in a
bounded line ring (the last 2000 lines; today standard output is discarded and standard
error is held only until the process exits) and fans new lines out to any follower. A
process adopted after a lifecycle manager restart has no pipes the new process could
read; following it ends `FAILED` with a line saying the output of an engine started
before the node's last restart cannot be followed until the model is restarted.

#### The control plane

Socket.IO rooms are per control-plane backend instance, and the node's management stream
is held by exactly one instance, so the follow is carried by a PostgreSQL row and the
notification bus -- the desired-state pattern, not a request/answer broker:

1. `POST /api/v1/inference-services/replicas/follow-output` (any signed-in user) mints
   the stream id, inserts a `console_log_follows` row (stream id, inference node,
   target replica, requesting user, `follow_until` = now + 90 s), commits, and publishes
   `inference_node.console_log_follow_changed` on the notification bus. It answers the
   stream id; the browser subscribes to the `console_log_stream` room for it.
2. The instance holding the node's management stream -- the requesting one included --
   re-reads the row and sends `ConsoleLogFollowRequest`, or `ConsoleLogFollowStop` for a
   row that is stopped or expired.
3. `POST .../renew-output-follow` every 30 s while the dialog is open moves
   `follow_until`; `POST .../stop-output-follow` on close sets `stopped_at`. Each
   publishes the same notification. A browser that vanishes stops renewing, and the
   node ends the stream when the lease passes: no instance has to notice a disconnect.
4. When a node's management stream (re)connects, the holding instance sends a request
   for every live follow row of that node, so a follow survives a redial and a
   notification the bus lost.
   A request for a stream id whose follow already ended on the node is ignored there:
   restarting it would restart the sequence at 1 and the control plane would drop the
   chunks as duplicates. So `renew-output-follow` refuses a follow that is stopped or
   whose lease has passed ("These live logs have ended. Open Live logs again ..."), and
   following again always mints a fresh stream id.
5. Every renewal sends the follow request again, so a request the node did not receive
   is delivered by the next renewal. A follow whose node has sent nothing yet stays open
   until its lease passes: a quiet engine is not a failure, and a node that cannot serve
   the follow answers with one terminal chunk that says why.
6. The chunks travel the existing path unchanged: ingest, registry row, replay window,
   bus, room. Follow rows are pruned an hour after they stop or expire.

`console_log_follows` is a record, not a document: typed columns only.

#### The frontend

- The replica's actions menu gains **Live logs**; the existing item becomes **Deployment
  log**. Both open the same large console log dialog.
- Live logs: open calls `follow-output`, renders the stream, renews every 30 s, and stops
  on close or unmount. A chunk's `output_source` is shown as a dim `[source]` prefix.
- Deployment log: while the live window lasts it replays as today; once it is gone, the
  panel reads the archive and offers its download.

## Operator surface

Both capabilities are control-plane paths over the management stream, run by the
inference node's unprivileged service account (the container engine socket it already
uses; the engine processes it already launches). The local path already exists: the
deployment log files under the node's data directory, and the container engine's own
log on the node.

## Rollout

1. Contract: the fields and messages above, bindings regenerated.
2. Node: `output_source`, the archive upload, the follow handler (containers, then
   direct processes).
3. Control plane: archive request, store, registry write, state notification, routes;
   follow row, migration, notification forwarding, commands.
4. Frontend: menu items, follow lifecycle, source prefix, archive reading and download.
