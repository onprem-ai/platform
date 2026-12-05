# Console log streaming

Status: proposed, 2026-09-15

## Problem

An operator who starts an operation on an inference node — a software update, a
verification run, a cleanup job — can see its phase in the control plane, but not its
console output while it runs. The operation's own text is often the difference between
"waiting" and "understanding": a download script prints a progress bar and the mirror it
chose, a verification container prints what it actually probed, a cleanup job prints what
it is about to delete. None of that reaches an operator today.

The frontend still carries the terminal for it — `XTerminal.vue`, wired from
`UpdatesPage.vue` — pointing at HTTP endpoints that do not
exist in this control plane. They cannot be ported: the predecessor served those
endpoints with Server-Sent Events from a single-box backend that tailed a local log
file, and this control plane is stateless, multi-instance, and forbids a second
frontend real-time transport. The logs now originate on inference nodes, behind the
outbound-only rule, and must cross the management stream before any browser can see
them.

What is needed is one subsystem, not six endpoints: any operation on an inference node
that produces console output gets a live, resumable, archived console log in the UI, and
the producer side is small enough that wiring a new operation is an afternoon.

## Requirements

These are the behaviors the predecessor's update page proved an operator depends on.
They are requirements; the mechanism that met them (file tailing over SSE) is not part
of this design.

1. **Live tail.** Lines appear while the operation runs, not after it finishes.
2. **Resume without losing the place.** A browser that drops and reconnects —
   Socket.IO reconnect, tab sleep, control-plane instance restart — continues from
   where it left off. Anything the viewer genuinely missed is shown as a gap marker,
   never as a silent hole.
3. **A fresh operation is a fresh stream.** No heuristic detects "the log file was
   rewritten"; a new run has a new identity from its first line.
4. **Progress lines overwrite.** Output like `47% |███ | 32 MiB/s` repaints one line,
   because a terminal that scrolls every tick is unreadable.
5. **The operator knows when output stopped being live.** Reconnects and degradation
   print a banner in the terminal; a frozen pane and a working one must not look alike.
6. **The terminal stays readable after the end.** It does not auto-close on success or
   failure, and a viewer who opens it late sees the finished output without waiting on
   a stream that will never emit.
7. **The full log is durable.** Every finished run leaves a downloadable archive, even
   though the live window is bounded.
8. **Opening early is fine.** The terminal opens before the operation prints anything
   and waits.
9. **Colors render live; plain text is available for download.** ANSI passes through to
   the terminal; the archive and downloads offer stripped text.
10. **Secrets never leave the node.** Log lines are redacted and length-capped before
    they cross any boundary.
11. **One subsystem, many producers.** Update runs, verification, cleanup jobs, and
    future operations are sources of the same shape; a new source is a new enum value
    and a producer call, not a new transport.

## Decision

```
inference node ──(gRPC management stream, node-initiated)──> holding instance
    │                                                            │
    │                                                     validate, registry row
    │                                                            │
    │                                              Redis Stream (replay buffer)
    │                                                            │
    │                                              Redis Pub/Sub (chunk notification)
    │                                                            │
    │                                              every instance's listener
    │                                                            │
    │                                              Socket.IO room per stream
    ▼                                                            ▼
full log file on node ──(ByteStream upload on finish)──> object storage archive
                                                             PostgreSQL: the
                                                             authoritative stream
                                                             registry row
```

1. **Console log chunks ride the management stream.** One new payload in
   `InferenceNodeMessage`: `ConsoleLogChunk` (field 21, the next free number). The
   stream is node-initiated, bidirectional, and already carries progress of the same
   class (`TransferProgress` inside `NodeSnapshot`). Console output of a management
   operation is management-plane traffic; the separate-connections rule separates
   management from tunneling, metrics, and file transfer, not management subtypes. If a
   future source ever threatens to starve the stream, a second node-initiated stream is
   the escape hatch — not a protocol change.
2. **Redis is the buffer, and it is losable.** One Redis Stream per console log stream
   holds the live window: appended by the holding instance, read by any instance for
   replay, TTL-bounded, trimmed, and never authoritative. This follows
   `observed_progress.py`'s settled pattern (spec decision 11): state that matters for
   minutes and is worthless after the operation is archived does not belong in
   PostgreSQL.
3. **The live hop carries the payload, not a pointer.** The chunk itself is published on
   a dedicated Redis Pub/Sub channel; every instance's listener emits it to its local
   Socket.IO subscribers with no read round trip. The buffer is only read on
   (re)subscribe. Sub-millisecond fanout, and the buffer stays cold while nobody joins.
4. **Socket.IO rooms are per stream.** One new channel, `console_log_stream`, whose
   subscription names a `console_log_stream_id`; the room is
   `console_log_stream:<console_log_stream_id>`.
5. **PostgreSQL keeps the record; object storage keeps the bytes.** A
   `console_log_streams` registry row — identity, source, timestamps, outcome, final
   sequence, archive reference — is authoritative. On a stream's finish the node uploads
   the full log through the existing ByteStream file transfer into S3-compatible object
   storage; a new kind of file is a new resource name, and the contract does not change.
6. **Sequences come from the node.** One producer per stream means no coordination:
   `sequence` starts at 1 and increases by 1 per chunk. Gaps and duplicates are
   detectable and handled (below).

## The console log stream

One **console log stream** is the complete console output of one run of one operation on
one inference node. It starts when the operation starts and finishes exactly once.

| Concept | Name | Never |
|---|---|---|
| The streamed text | console log | tail, stdout, job output |
| One live session of one operation run | console log stream | log session, stream id |
| One batched message | console log chunk | log event, log line message |
| The Redis live window | console log buffer | log cache, tail buffer |
| The durable full log in object storage | console log archive | history zip, log package |
| The producer kind | console log source | log type, channel |

Names in code, contract, columns, keys, and UI strings come from this table:
`console_log_stream_id`, `ConsoleLogChunk`, `ConsoleLogSource`,
`onprem_ai:console_log_buffer:<console_log_stream_id>`, the `console_log_stream`
channel. A console log archive is not an error report package and does not ride the
error report prefix.

A stream's identity is minted by the node: a UUID per operation run. The registry row is
created idempotently on the first chunk, so a stream that is never observed mid-flight
still leaves a record when it finishes.

## The wire contract

One new message in `inference_management.proto` (field 21 of the `InferenceNodeMessage`
oneof; nothing else in the contract changes):

```protobuf
enum ConsoleLogSource {
  CONSOLE_LOG_SOURCE_UNSPECIFIED = 0;
  CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE = 1;   // first consumer lands with the update flow
  CONSOLE_LOG_SOURCE_VERIFICATION_RUN = 2;
  CONSOLE_LOG_SOURCE_MODEL_IMAGE_CLEANUP = 3;
}

enum ConsoleLogStreamOutcome {
  CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED = 0;
  CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED = 1;
  CONSOLE_LOG_STREAM_OUTCOME_FAILED = 2;
  CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED = 3;    // the operation could not finish
}

message ConsoleLogChunk {
  string console_log_stream_id = 1;   // UUID, one per operation run
  string inference_node_id = 2;
  ConsoleLogSource console_log_source = 3;
  string operation_reference = 4;     // e.g. the update operation's id, verbatim
  uint64 sequence = 5;                // 1-based, +1 per chunk, assigned by the node
  repeated string lines = 6;          // redacted, line-capped, ANSI preserved
  bool stream_started = 7;            // set on sequence 1
  ConsoleLogStreamOutcome stream_finished = 8;  // set on the last chunk only
  uint32 omitted_line_count = 9;      // lines dropped by backpressure since the last chunk
}
```

The control plane tolerates a source or outcome value it does not recognize — recorded
as unspecified with a warning carrying the numeric value, exactly as
`observed_progress.py` tolerates a newer node's transfer phase. Raising here would take
a whole management stream down over one log chunk.

## The control-plane substrate

One package, `control_plane/console_logs/`, owns the concept end to end. Every module
takes injected dependencies (Redis client, database session, socket server) and every
Redis failure logs the complete reason and degrades — a failed buffer write never
reports success, a failed replay leaves the terminal live but unbackfilled, and the
registry row in PostgreSQL is unaffected.

- **`registry.py`** — the `console_log_streams` table and its store, one module owning
  the table so writers and readers cannot drift (the `error_reports/store.py` pattern).
  Columns: `id`, `inference_node_id`, `console_log_source`, `operation_reference`,
  `started_at`, `finished_at`, `outcome`, `final_sequence`, `archive_object_key`,
  `archive_byte_size`, `archive_sha256`, timestamps.
- **`buffer.py`** — the Redis Stream per stream: append (XADD with explicit id
  `0-<sequence>`), trim (XTRIM MAXLEN), expire, and `read_from(sequence)` (XRANGE). The
  append pipeline is one transactional exchange — XADD, XTRIM, EXPIRE together — so a
  crash between writes can never leave an untrimmed or unexpiring key (the
  `observed_progress.py` one-exchange rationale).
- **`bus.py`** — the chunk notification on a dedicated pub/sub channel, published by the
  holding instance, subscribed by every instance, Pydantic-validated, malformed payloads
  logged with the payload head and skipped (the `notifications.py` pattern).
- **`ingest.py`** — the seam the management stream calls: protobuf → strict Pydantic
  `ConsoleLogChunkRecord`, registry upsert, buffer append, bus publish, room emit. One
  call site, wired beside the existing snapshot handling in `inference_nodes.py`.
- **`socket_channel.py`** — subscribe, replay, and emit. Subscription joins the room and
  is answered with a replay from the buffer; authorization is checked here (today: an
  authenticated active user, the connect gate; the hook is where a per-node permission
  slots in). A terminal stream is answered with the registry row and the archive
  reference, not a live join.
- **`archive.py`** — on the finished chunk, request the upload
  (`inference-nodes/<inference_node_id>/console-log-archives/<console_log_stream_id>/console.log`,
  node to control plane), receive it through the package-store S3 seam under a dedicated
  `console-log-archives` prefix, verify the digest, and write the archive reference onto
  the registry row.

The bus notification, the buffer entry, and the Socket.IO payload are one Pydantic
shape, `ConsoleLogChunkRecord` — one model crossing three boundaries beats three models
that drift.

## The Redis design

**Structure: Redis Stream, not a list.** Entry ids are `0-<sequence>`, which makes
replay a ranged read from an exact cursor (`XRANGE 0-<cursor+1> +`), makes trimming
independent of the window start, and gives at-least-once deduplication for free: after a
management-stream redial the node re-sends its bounded send window, and an XADD whose id
already exists is a no-op rather than a duplicate.

**Key:** `onprem_ai:console_log_buffer:<console_log_stream_id>` — the
`onprem_ai:<concept>:<entity>` convention of `observed_progress.py`.

**Bounds (constants with rationale, not settings — no operator can act on them):**

| Bound | Value | Why |
|---|---|---|
| Line length | 500 code points in a chunk, cut with `...`; 64 KiB in the archive | the redaction default already in the lifecycle manager; the archive keeps a long line whole (an engine start-up line with its memory figures), and a followed container log arrives in pieces of at most 64 KiB |
| Chunk coalescing | ≤ 250 ms or 64 lines or 32 KiB | latency ceiling vs. bus chattiness |
| Buffer window | 2000 entries (~1 MiB) | a late viewer sees the whole run of anything short; long runs cut the middle, the archive has all of it |
| Active TTL | 900 s | the fifteen-minute window the error report rings already standardize |
| Terminal TTL | 300 s | finished streams evaporate once the archive reference is on the row |

**What is not in Redis: anything authoritative.** Redis restarting mid-run is a
degraded live view, never a lost record: the registry row stays, the archive is
complete, and the next chunks re-establish the window as they arrive.

## Backpressure

The operation on the node never waits on a browser. Bounded queues at every hop, and
the first that fills sheds:

1. The producer coalesces and, if its send window to the management stream is full
   (gRPC flow control), drops oldest and counts — the next chunk carries
   `omitted_line_count`, which renders as an explicit gap marker naming the archive.
2. The holding instance's append is bounded by the buffer trim; a Redis outage logs the
   complete reason and the live path continues (publish and emit are independent of the
   buffer).
3. A slow Socket.IO client is python-socketio's problem per connection; the room emit
   never blocks ingest.

## Failure semantics

| Failure | What the operator sees |
|---|---|
| Browser refresh | replay from the beginning of the buffer — the whole run of anything short |
| Socket.IO drop, instance restart | reconnect banner, replay from the last seen sequence, gap marker only if lines were truly dropped |
| Redis restart | banner "the console log was interrupted"; the live path resumes as chunks keep arriving; the finished archive is unaffected |
| Management stream drop mid-run | banner "the node's connection to the control plane was interrupted"; the node re-sends its bounded window, dedup by sequence, no visible gap for short drops |
| Inference node lost mid-run | the stream ends as `INTERRUPTED` when the node reports. A replica deployment stream whose node process died (killed, out of memory, crashed) ends `INTERRUPTED` on the node's next snapshot that no longer names it (`InferenceServiceReplicaStatus.console_log_stream_id`), and its log file, still on the node, is archived like any finished stream's. A node that never reconnects leaves its streams open (open question) |

Dropped lines are an expected condition with a message that names the next step: some
lines were not shown live; the archived console log has the complete output. A sequence
regression or a chunk that cannot be validated is a defect: it is logged with complete
detail and generates an error report, and the stream is marked interrupted rather than
silently skipping.

## Latency budget

| Hop | Typical |
|---|---|
| Producer coalescing window | ≤ 250 ms (the only designed wait) |
| Management stream (open HTTP/2 stream) | ~1 ms |
| Validate, XADD, PUBLISH | ~2 ms |
| Pub/Sub delivery | ~0.5 ms |
| Socket.IO emit + terminal render | ~2 ms |

Worst case ≈ the coalescing window plus single-digit milliseconds — against the
predecessor's 500 ms polling interval, and under the ~100 ms a human reads a terminal
at.

## Sanitization, secrets, authorization

- **At the source, once.** The lifecycle manager redacts each line
  (`RedactSensitiveDetailLine`: secrets removed, newlines collapsed, 500 code points)
  before it enters a chunk. Nothing downstream re-checks, because nothing downstream
  can recover what left the node.
- **The archive carries the same redacted text**, each line whole up to 64 KiB where a
  chunk cuts it at 500 code points, stripped of ANSI on upload; the digest in the
  registry row is of exactly those bytes.
- **Subscription is authorized per stream** at `socket_channel.py`: today the
  authenticated-active-user gate that `connect` already enforces; the check is a hook,
  so a per-node permission is added in one place. A stream that does not exist in the
  registry is refused with the reason, not an empty room.

Operator-facing wording follows the mapping table in
`docs/guides/devops-agent/debug-guides-overview.md`: the UI says "inference node", "the
node's connection to the control plane", "console log" — never "lifecycle manager",
"management stream", or "Redis".

## Frontend

- **`XTerminal.vue` becomes transport-agnostic.** The rendering brain stays — ANSI
  colors, `\r\x1b[K` progress-line overwrite, reconnect banners, no auto-close on the
  terminal marker. The `EventSource` internals and the `sseUrl` prop are deleted in the
  same change; the component takes a line feed.
- **`useConsoleLogStream(consoleLogStreamId)`** in the live-stats store: joins the
  `console_log_stream` room, keeps the last seen sequence, replays from it on every
  (re)connect, renders gap markers and banners, and holds terminal state (outcome,
  archive link) from the finished chunk and the registry row. Optimistic open before
  the first chunk is the same flag pattern `UpdatesPage.vue` already carries.
- **`ConsoleLogPanel.vue`** — terminal, status pill, download-archive action — is the
  reusable surface every page embeds.
- The `--- success ---` / `--- failed ---` text convention is replaced by structured
  metadata: the finished chunk carries the outcome and the panel renders the marker
  line from it. Control information stops traveling inside log text.
- `UpdatesPage.vue` stops being dangling and becomes a panel consumer when its
  producer lands.

The `subscribe` / `unsubscribe` Socket.IO events gain an optional parameters object
alongside the channel name; the seven existing channels keep their string form, which is
their genuine shape (they are inventories with no per-entity scope), and
`console_log_stream` requires `console_log_stream_id`. One protocol, no aliases.

## Producers and reuse

The predecessor's six SSE endpoints were six copies of one idea — update download,
update deploy, model image cleanup, benchmark job, capability test job, registry
garbage collection. Here they are sources of one shape:

| Source | Producer on the node | Status |
|---|---|---|
| `INFERENCE_SERVICE_REPLICA_DEPLOYMENT` | the replica's containers, polled from their start until the replica's terminal phase; the stream id rides the replica status | wired: the replica row offers the panel |
| `NODE_SOFTWARE_UPDATE` | the update flow's scripts, when the update capability lands | the driving consumer; `UpdatesPage.vue` already waits for it |
| `VERIFICATION_RUN` | verification container output | with the verification flow |
| `MODEL_IMAGE_CLEANUP` | image cleanup jobs | with the cleanup capability |

On the node, one Go package — `internal/consolelog` — is the whole producer surface:
`NewProducer(source, operationReference, send)` returns a stream with `Write(line)` and
`Finish(outcome)`; it redacts at emit, coalesces per the bounds, sequences, counts
dropped lines, and keeps the bounded send window that makes management-stream redials
invisible. Wrapping a command means handing it the process's stdout and stderr — the
direct-process engines already capture both. The node writes the full log file locally
(the archive's source and the CLI path: an operator on the node reads it there), which
satisfies the operator-surface rule — the capability is reachable from the control plane
and exists locally, one implementation behind both.

## Testing

- **Redaction at the source:** a line with a bearer token, a signed URL, and a license
  key crosses no boundary intact; the regression asserts the bytes at the Socket.IO
  payload and the archive.
- **Replay:** cursor correctness across reconnect, dedup on re-sent sequences, gap
  markers exactly where lines were dropped, fresh stream = fresh identity.
- **Terminal handling:** late subscriber to a finished stream gets registry state and an
  archive link, never a hanging room.
- **Error transparency:** every Redis boundary failure asserts the complete reason in
  the log (type and message), never a bare class name, and never a success return.
- **Classification:** an interrupted live view names the archive as the next step;
  a sequence regression generates an error report.
- **Bounds:** coalescing caps, buffer trim, TTLs — pinned by constants with their
  rationale comments, tested at the limits.

## Rollout

1. Contract: the proto messages, generated Python and Go bindings.
2. Control-plane substrate: registry migration, buffer, bus, socket channel, ingest —
   tested against fakes, no producer yet.
3. Node producer: `internal/consolelog`, wrapping one existing operation.
4. Frontend: composable, panel, `XTerminal.vue` rework, subscribe parameters.
5. First consumer wiring, end to end.
6. Archive upload through ByteStream and the S3 seam.

Each phase ships green on its own; nothing dangles after phase 4 that the UI can reach.

## Open questions

- **Abandoned-stream timeout.** How long an open stream of a node that never connects
  again, or of another source (a software update, a verification run, a model image
  cleanup), stays open before the control plane closes it as interrupted, and whether
  that is the same machinery that will time out update operations generally. (A node that
  connects again ends its dead process's deployment streams: see the failure table.)
- **On-demand tailing of long-running processes** is its own design:
  `docs/proposals/console-log-follow.md` (the follow request, `output_source`, and the
  completed archive flow).
- **Archive store shape:** a sibling store beside `package_store` or a generalized one —
  pinned in phase 6; either way the prefix and vocabulary are this document's.

## Related

- `contracts/proto/onprem_ai/platform/v1/inference_management.proto` — the management
  stream envelope the chunk joins
- `contracts/file-transfer.md` — the ByteStream upload the archive rides
- `planes/control/backend/control_plane/observed_progress.py` — the TTL-bounded,
  losable Redis cache precedent
- `planes/control/backend/control_plane/notifications.py` — the instance-to-instance
  bus pattern
- `planes/control/backend/control_plane/api_gateway_sparklines.py` — stream-in-Redis,
  degrade-to-none precedent
- `planes/control/backend/control_plane/socketio_server.py` — the channel and room
  substrate
- `planes/inference/lifecycle-manager/internal/redaction/redaction.go` — the line
  redactor applied at the source
- `planes/control/frontend/src/components/XTerminal.vue` — the terminal that stops
  waiting for endpoints that do not exist
