# Error reports

## Scope

This document describes the error report system: what turns a failure into an error
report, what a report and its package hold, how both planes capture them, where they are
stored, how a package written on an inference node reaches the control plane, and the
surfaces an operator uses to find, read and hand on a report.

Which failed requests to the control plane write a report is the error trace policy's
decision (`docs/architecture/error-trace-policy.md`). How a failure is classified and
worded for the operator is in AGENTS.md ("Non-negotiable error classification").

## Why error reports exist

A failure that reaches the operator as "Request failed with status code 500" helps
nobody: the reason is in one process's log, the person who sees it cannot hand it on, and
a failure on an inference node is further away still. An error report turns every
failure a person can see into something they can find and send: a small durable row with
an id, listed and filterable, and an **error report package**, the debugging material a
developer would otherwise collect by hand from a machine they cannot reach. The id is in
every answer that shows the failure, so a customer who writes "I get an error" can send
the report support asks for.

## Vocabulary

| Concept | Name | Never |
|---|---|---|
| The row: metadata of one failure | error report | error, incident, failure record |
| The debugging material of one report | error report package | bundle, failure bundle, error dir, dump |
| Files inside a package | package files | attachments, artifacts |
| Ids of the platform objects a failure involves | involved object ids | related resources |
| The area of the platform the failure belongs to | error report domain | module, component, kind, category |
| Moving files between an inference node and the control plane | inference node file transfer | upload, sync, tunnel |

Operator-facing text says "inference node", "the node's connection to the control plane"
and "GPU", never the internal names (AGENTS.md, canonical vocabulary).

## Design rules

1. **One set of concepts, one mechanism per plane.** The control plane captures
   control-plane failures; the inference node captures its own. Both use the same
   concepts: lean rows, packages, two-stage capture, coalescing, eviction, redaction. They
   differ where the planes differ: the inference node has reconciliation loops and
   containers, the control plane has HTTP requests and users, and an inference node's
   package reaches the control plane only through the inference node file transfer.
2. **Collect where the data lives, the moment the failure happens.** Every piece of
   debugging material is gathered on the machine that holds it, immediately after the
   failure. Nothing is lost to log rotation, a removed container or a restart, and the
   collection logic lives in one place per plane. Moving a package later is transport
   only: a checksum and a copy.
3. **The capture must not become a second failure.** The part that runs inside the
   failing process is small, bounded and guarded; the part that reads logs, queries the
   database and talks to the container engine runs in a separate process (see "Capture in
   two stages"). No collector code can take down a reconciliation loop, the node's
   connection to the control plane, or an API.
4. **No new dependencies on the inference node beyond what the job needs.** Package files
   use formats the node already speaks: Prometheus text exposition and JSON.
5. **One window.** Every "what happened before" file covers the fifteen minutes before
   the failure, so the files line up when read side by side.

## What writes a report

Five planes write reports, named by the contract's `ErrorReportPlane`:

| Plane | What writes a report |
|---|---|
| `ERROR_REPORT_PLANE_CONTROL_PLANE` | A failed request, as the error trace policy decides (by default every 5xx, every refusal of a signed-in caller including a 409, and a call under `/api/` that reached no route); an unhandled exception in the management stream receive loop, a Socket.IO handler or a background task |
| `ERROR_REPORT_PLANE_INFERENCE_NODE` | An unexpected failure in the lifecycle manager; a reconciliation failure (a replica, a model weight download or a model image pull that ends `FAILED`); an unclean shutdown detected at the next start; a failure the node retries on its own, once per streak |
| `ERROR_REPORT_PLANE_API_GATEWAY` | A failure no client caused; submitted to the control plane |
| `ERROR_REPORT_PLANE_FRONTEND` | A crash of the control plane's pages in a browser; submitted to the control plane |
| `ERROR_REPORT_PLANE_CLI_CTL` | A defect of `onprem-ai-ctl`; submitted to the control plane it is signed in to |

A reconciliation failure writes one report for the terminal failure, never one per retry
along the way. The error code says whether our code crashed: an unexpected exception
always carries `unexpected-exception` with `exception_class_name` naming the class; a
handled failure carries the specific code its handler assigned (`container-exited`,
`docker-call-failed`, `time-limit-exceeded`, `unclean-shutdown`, ...). A 409 refusal of
an operator command carries `operator-command-refused`; any other refusal the policy
writes a report for carries `request-refused-<status>`. There is no separate kind field:
"crashes only" is `error.code == "unexpected-exception"`.

On the control plane, `control_plane.error_reports.record_error_report` is the one entry
point for a failure in this process; the HTTP exception handlers, the management stream,
the Socket.IO handlers and the background tasks call it. It returns the id at once and
does everything else in the background. On the inference node, the
`internal/errorreports` writer plays the same part.

### Submitted reports

The API gateway, the frontend and `onprem-ai-ctl` hold no object storage key and no
management stream, so they hand each report to the control plane with
`POST /api/v1/error-reports/submit` (permission `error-reports:submit`). The caller mints
the id, because it already gave it to its own client. A later submit of a stored id moves
only the occurrence count and the last occurrence forward, so a retry is safe. A submit
holds at most 16 plain-text files and 4 MiB together; a larger file is refused with the
limit, never cropped silently. Every field and file goes through the control plane's
redactor. A report from the frontend or the command line names the person who submitted
it.

## The report

The wire shape is `ErrorReport` in `contracts/proto/onprem_ai/platform/v1/inference_management.proto`,
and it is also the `manifest.json` of the package. It carries: `error_report_id` (a
UUIDv7, minted where the failure happened, so ids sort by time), `occurred_at`, `plane`,
`inference_node_id` (empty for control-plane reports), `domain`, `operation`, `error`
(the `ErrorDetail`: code, redacted message of at most 4 kB, retryable, context),
`exception_class_name`, the innermost frame in our code (`source_file`,
`source_function`, `source_line`), `involved_object_ids`, the package's size, file list,
state and state reason, and the coalescing fields `occurrence_count` and
`last_occurred_at`.

- The **error report domain** is the API domain the failure belongs to
  (`inference-services`, `model-weights`, `model-images`, `inference-nodes`, `auth`, ...);
  for a request it is the path segment after `/api/v1/`.
- The **operation** is the route template for a request (`POST /api/v1/inference-services/deploy`),
  or a phrase for a loop (`reconcile inference service replica`).
- **Involved object ids** are the ids of the platform objects the failure involves, keyed
  by their id name. For a request they come from path parameters and the known id fields
  of the body (`inference_node_id`, `deploy_profile_path`, `inference_service_id`,
  `inference_service_replica_id`, `model_weight_directory`, `env_file_id`,
  `env_file_version_id`). For a refusal, the UUIDs the refusal sentence names are added
  under `object_ids_named_in_the_refusal`, so two refusals about different replicas do
  not coalesce.
- Every package file is listed in `package_files` with its size and a description the
  collector wrote, so an operator sees what a package holds before downloading it. A new
  package file needs no frontend change.

A replica's `FAILED` event names the report written for it
(`InferenceServiceReplicaEvent.error_report_id`). The `error` on the observed status, on
the replica event and on the report is the same `ErrorDetail`; no summary is invented.

## The known errors

One file, `contracts/error-codes/known-errors.yaml`, holds every failure code an inference
service replica, a model weight download or a model image pull can report, and the lost
connection of an inference node, with what both planes need to say it to a person and to
answer support from one report. An entry:

```yaml
- code: inference-service-replica-gpu-out-of-memory
  headline: Not enough VRAM
  class: expected
  evidence:
    - engine_error_line
    - log_output
    - gpu_memory_at_failure
    - other_replicas_on_gpus_at_failure
  engine_log_lines:
    vllm:
      - 'Free memory on device \(.*\) on startup is less than desired GPU memory utilization'
      - 'torch\.OutOfMemoryError: CUDA out of memory'
```

| Field | Effect |
|---|---|
| `code` | The stable code, contract vocabulary. A minor release only adds codes; a code is never renamed or removed. |
| `headline` | The two to four words the UI and the support text show. |
| `class` | `expected` or `unexpected`: the operator message's wording only. Every failure writes its report, whatever its class. |
| `evidence` | The context keys the inference node collects at the failure, before it concludes a cause, by the code the failure arrives with. |
| `engine_log_lines` | RE2 patterns (Go's `regexp`), grouped by the engine that prints them. When a replica fails while it starts and its engine's log matches one, whatever the engine, the failure reports this code (`failureCodeFromLog` in the reconciler). Entries are tried in file order and patterns in list order; the first match wins. Each pattern has a test with a real engine line. |

- **One source, two copies.** `contracts/gen/generate.sh known-errors` copies the file byte
  for byte into the inference node (`internal/knownerrors`, embedded) and the control plane
  (`control_plane/known_errors.yaml`); a test in each plane fails when its copy differs. The
  frontend reads headline and class from the API, never from a copy.
- **Older and newer planes.** An inference node never sends a code its release does not
  know. A code an older control plane does not know is shown with the code as its headline
  and a plain message; the report is complete either way.
- **Only while starting.** A pattern decides the code only for a failure while the replica
  starts: "CUDA out of memory" then means the start did not fit. The same line under load
  later is a different failure and keeps its own code.
  `inference-service-replica-engine-log-declared-failure` ("Engine reported failure") is
  the code for an engine line no entry matches yet.

The evidence keys, filled on the inference node from what it already holds when it decides
the failure, redacted and cropped there (ids are never shortened):

| Key | Content |
|---|---|
| `engine_error_line` | The engine's own error line: the last line before the failure that names an exception or an error |
| `log_output` | The failing container's last log lines, at most 10,000 characters. The crop keeps the end, where the newest lines are, and a marker says how many earlier lines the package holds; identical lines in a row fold into one with a count (each tensor-parallel worker prints the same error) |
| `gpu_memory_at_failure` | For each GPU of the replica, by full id: memory used and total, from the node's own GPU reading at the failure |
| `other_replicas_on_gpus_at_failure` | The other replicas on those GPUs at the failure, with full ids and phase |
| `engine_command` | The engine's command line as the container ran it, redacted |
| `image_reference` | The image with its digest |
| `container_state` | Docker's own state of the failed container: exit code, error text, when it finished, and whether Docker reports a memory kill. That mark is Docker's conclusion, and Docker misses kills, so the text says "Docker reports no memory kill (it misses some)" |
| `container_events` | Docker's own events for the failed container in the capture window: a signal somebody sent through Docker, its end and exit code. Docker answers for a removed container too, and keeps only its newest events |
| `out_of_memory_kill_lines` | The lines of the kernel's log and of the out-of-memory daemons' logs that name the replica's containers or processes, or why there are none, and the memory kills the containers' control groups counted |
| `host_memory_at_failure` | The machine's RAM, swap and memory pressure at the failure, and the host RAM each replica held |
| `inference_node_release` | The node's release, added by the node's error report writer to every report |

### An engine that ended: evidence, then the conclusion

An engine's end reaches the node in five ways: its container failed to start, exited while
starting, exited after READY, its log declared the failure, or its health check failed. All
of them, and the codes they are reported with, name one evidence list (`engine_ended` in the
known errors file). `classifyFailure` reads it first; `concludeEngineEnd`
(`internal/reconciliation/engine_end.go`) then concludes from that evidence and nothing
else. A failed start's container is already removed and has no runtime record, so the
failure carries its `container_id`: the kernel's log and Docker's events are matched by it.

| Conclusion | Rests on | Code |
|---|---|---|
| Not enough RAM, naming the container's limit or the machine's RAM | A line of the kernel or of an out-of-memory daemon about the replica; else Docker's mark, or a kill its control group counted. The kernel's line says which memory ran out (`CONSTRAINT_MEMCG` is a limit) | `inference-service-replica-host-out-of-memory` |
| Stopped from outside | An ending signal in Docker's events; else exit code 137 or 143 of an engine whose log names no error, when the kernel's log was read and shows no memory kill | `inference-service-replica-stopped-from-outside` |
| No conclusion | Everything else without an error line of the engine. The Cause says what was looked at and what could not be read | the code the failure arrived with |

An error line in the engine's log is the engine's own conclusion: the Cause gives it as "the
engine says: …", unless the evidence shows a memory kill or a signal sent through Docker. A
machine that is short of memory is evidence only: nothing is concluded from it alone.

`concluded_from` in the report's context lists what the conclusion rests on, one item per
line: the exit code, the kill line or what the logs answered, Docker's mark, Docker's events
and the engine's error line, also where they contradict the conclusion.

## Coalescing

A failure whose coalescing key matches a report whose last occurrence is within the last
60 seconds writes no new row and no new package: it increments `occurrence_count`, moves
`last_occurred_at`, and the answer carries the existing id. The key is a sha256 digest,
computed by the writer and stored on the row, of the plane, the inference node, the
domain, the operation, the error code, the exception class, the source file and line, and
the involved object ids. Including the involved objects means one crash-looping replica
coalesces into one report, while one cause failing ten replicas gives ten.

A report a start writes for a problem an earlier start already reported (an unusable
file a start reads, for example) coalesces regardless of the window, so the same problem
keeps one report across starts. An evicted report is never joined.

The inference node coalesces before it sends; the control plane does not coalesce what an
inference node sent.

## The package

A package holds the debugging material of one report. Its files, on both planes unless
stated:

| File | Content |
|---|---|
| `manifest.json` | the `ErrorReport` as JSON (protobuf JSON mapping) |
| `stack_trace.txt` | control plane: the full trace with the value of every local, frame by frame, redacted; inference node: the goroutine stack captured when the failure was recorded, led by the error's class and message (Go has no stack locals). Absent for a failure that raised no exception; the report then says why |
| `log_tail.txt` | the process's log lines of the fifteen minutes before the failure, at most 5000, redacted |
| `timeline.json` | one time-ordered list of what happened in the fifteen minutes before the failure, each entry with timestamp, source and a one-line summary. Inference node: replica, download and image pull events of every object, not only the failed one; desired state revisions and their apply results; connects and disconnects of the node's connection to the control plane; messages on that connection as type, direction and size, never payloads; container engine events across all containers. Control plane: API calls as method, path template, status, duration and user; audited actions; inference node connections; replica events |
| `state_snapshot.json` | the world at the moment of failure: replicas with phase and GPU allocations, running containers, downloads and image pulls in progress, the desired state revision in force; on the control plane its inference nodes and, for a report involving one, the revision it was given and the one it applied |
| `metrics_history.prom` | fifteen minutes of the plane's own samples in Prometheus text exposition with millisecond timestamps, importable into VictoriaMetrics with `/api/v1/import/prometheus`. From an in-memory ring, so it works when VictoriaMetrics is down |
| `metrics_history_<inference_node_id>.prom` | control plane, report involving an inference node: that node's last fifteen minutes from VictoriaMetrics, which lives on the control plane. When the query fails the file is absent and the manifest says why |
| `request.json` | control plane, request failures: method, path template, query, headers without `Cookie` and `Authorization`, body up to 1 MiB, redacted |
| `replica_spec.json` | inference node, replica failures: the desired replica spec, secrets removed |
| `containers/<name>.log`, `containers/<name>.inspect.json` | inference node, reconciliation failures: the last 5000 lines of each involved container's log, and the container engine's inspect output with `Env` values redacted |
| `gpus.json`, `host.json` | inference node: GPU state from the hardware provider and host facts at the moment of failure |
| `collection_notes.txt` | inference node: what the collector could not gather, with the complete reason, and what it trimmed |

On the control plane, a step that fails leaves a zero-byte entry in the manifest whose
description says why the file is absent, never a silent gap.

One package is capped at 200 MiB. The collector cuts the oldest part of the trimmable
files first (the inference node's container logs before anything else, then the
timeline, the log tail and the metrics history), never below 4 KiB each, marks the cut in
the file and in its description, and never cuts the manifest, the stack trace, the
request or the state snapshot: they are the failure itself.

## Capture in two stages

Collection code runs exactly when the process is already in trouble, and every line of it
can cause a second failure. The capture is therefore split so the part inside the
failing process is small, bounded and guarded, and the part that reads logs, queries the
database and talks to the container engine runs where its crash cannot reach anything
else.

**Stage 1, the seed, in the process.** Bounded, in-memory work plus a few small file
writes, a few milliseconds, after the caller already has the id:

- mint the UUIDv7 and build the report metadata;
- render the stack frames; on the control plane each local's `repr` runs inside its own
  guard, capped at 512 characters, the whole trace at 1 MiB, and a `repr` that raises is
  recorded as `<repr failed: ExceptionClass: message>`;
- copy the in-process rings, which live in this process and nowhere else: the log ring,
  the telemetry sample ring and the connection message ring, and on the control plane
  the API access ring;
- take the already-buffered request (an ASGI middleware keeps each request body up to
  1 MiB so a handler that consumed it can still be captured);
- redact all of it, write the seed files (`manifest.json`, `stack_trace.txt`,
  `log_tail.txt`, `metrics_history.prom`, `request.json`, the ring-sourced part of
  `timeline.json`), insert the row as `PENDING`, and start stage 2.

The seed never uses the failed request's database session, which may be rolled back or
poisoned; it opens its own. Every step has its own guard: a failing step is logged with
its complete reason and the next step runs, so a blocked file write does not also cost
the row.

**Stage 2, the collector, a separate short-lived process.** On the control plane
`python -m control_plane.error_reports collect <error_report_id>`; on the inference node
a re-exec of the binary under a hidden `onprem-ai-node error-reports collect
<error_report_id>`. One child per report, at most two at a time, killed after 60
seconds, its address space capped at 512 MiB, its output captured and bounded by the
parent. It adds what needs I/O or another system: the database-sourced timeline entries,
the state snapshot, and on the inference node the container engine's events, the
container logs and inspect output, `gpus.json` and `host.json`. It completes the
manifest, marks the row `AVAILABLE`, and runs eviction.

If the child fails, times out or is killed, the parent marks the row `PARTIAL` with the
child's exit status and last error lines as the reason. A `PARTIAL` package is still
downloadable: the seed alone holds the stack trace, the log tail and the request, which is
most of what a developer needs. A collector crash cannot touch the parent's event loop,
memory or database connections; a fault in a GPU or container engine call dies in the
child.

The control-plane collector's address space cap limits what it may map, not what it
touches: a `MemoryError` in a `PARTIAL` reason means the collector asked for more address
space than that, usually because a package file grew far past what one should be.

## Storage on the control plane

The control plane is stateless (AGENTS.md, "Non-negotiable state placement"): the row is
a record in PostgreSQL and the package is a document in object storage.

The table `error_reports` holds one row per report from every plane. Its columns are the
report's fields (with the `ErrorDetail` as `error_code`, `error_message`,
`error_retryable`, `error_context`) plus what only the control plane knows:

| Column | Meaning |
|---|---|
| `username`, `client_ip` | who made the request that failed; control-plane and submitted reports only |
| `package_location` | `CONTROL_PLANE` or `INFERENCE_NODE`: where the package's bytes are |
| `package_state` | `PENDING`, `AVAILABLE`, `PARTIAL`, `RETRIEVING`, `RETRIEVED`, `EVICTED` |
| `package_state_reason` | the complete, redacted reason for `PARTIAL` or `EVICTED` |
| `retrieval_started_at`, `retrieval_collected_package_state`, `retrieval_collected_package_state_reason` | set while a retrieval runs: when it started, and the state and reason to return to if it fails |
| `retrieved_at` | when the package arrived from the inference node |
| `event_sequence` | the inference node's per-node error report event sequence; NULL for every other plane |
| `coalescing_key` | the digest of "Coalescing", indexed |

Rows are never evicted; only packages are. Package files are stored in object storage
under `error-reports/<error_report_id>/<path inside the package>`, so every control-plane
backend instance can serve every package and none owns one. The seed and the collector
write into a scratch directory under the operating system's temporary directory and the
collector stores every file from there; losing scratch costs a retry, never a package.

**Eviction.** After each package is stored, the oldest packages this plane holds are
deleted and their rows marked `EVICTED` until the total size is under the cap. The cap is
`control_plane_settings.error_report_package_cap_bytes`, 2 GiB when NULL, read at every
write so a change takes effect on the next report.

**Settings.** `GET` and `PUT /api/v1/config/error-reports` (the Configuration page,
section "Error reports") hold the control plane's package cap and the inference nodes'
package directory and cap. The inference node values travel in the desired state
(`DesiredState.error_reports`, `ErrorReportSettings`): an empty directory means
`<data directory>/error-reports`, a zero cap means 2 GiB.

## Reports from inference nodes

### The inference node's writer

The inference node's writer (`internal/errorreports`) follows the same rules as the
control plane's: the same package layout, the two stages, coalescing within 60 seconds,
and eviction under the cap from the desired state (2 GiB by default). The node keeps its
reports in its own SQLite database and its packages under its package directory, by
default `<INFERENCE_NODE_DATA_DIRECTORY>/error-reports/<error_report_id>/`. Every report
is appended to the node's durable event outbox and sent as `NodeEvent.error_report` with
the next error report event sequence; reports written while the node is disconnected
arrive after it reconnects, resumed from
`ControlHello.last_received_error_report_event_sequence`. The node resends the report on
every change (a coalesced repeat, `PENDING` to `AVAILABLE` or `PARTIAL`, later
`EVICTED`), so the control plane knows the package's state before an operator asks.

### Triggers on the inference node

- **Unexpected failures**: one wrapper around the management stream loop, each
  reconciliation loop, the node's HTTP handlers and every CLI command.
- **Reconciliation failures**: a replica, a model weight download or a model image pull
  that ends `FAILED`. The reconciler's `ErrorDetail` is the report's error, and the
  collector adds `replica_spec.json`, the container logs and inspect output, `gpus.json`
  and `host.json`.
- **Unclean shutdown**: the node writes a start marker, with its process id, when it
  starts and removes it on a clean shutdown. A marker present at the next start means the
  previous process died without shutting down (a fault in a driver binding, a kill, a
  power loss). The node then writes a report with code `unclean-shutdown`, domain
  `inference-nodes` and no exception class. The in-memory rings died with that process,
  so the collector reads its last fifteen minutes from the service manager's journal into
  `log_tail.txt`, and the manifest says so.

### Ingest on the control plane

The management stream stores `NodeEvent.error_report` as a row with
`package_location = INFERENCE_NODE`, keyed on the report id: the first arrival inserts
the row; a later one (a replay after a reconnect, or a resend after a change) updates the
occurrence count, the last occurrence, the package state, its reason, size and file list,
and nothing else. The ingest collects nothing of its own (design rule 2). A report that
arrives in an inference node session that has already ended is dropped with a log line;
the node replays it into its next session.

Once this plane has moved on, what the node says about its own copy no longer applies: a
row whose package is on the control plane keeps this plane's state, and a `RETRIEVING`
row keeps that state while the node's report updates the state and reason the retrieval
would return to. The one exception is a node reporting `EVICTED` during a retrieval:
there is nothing left to bring, so the transfer ends and the row becomes `EVICTED` with
the node's reason.

### The local CLI

`onprem-ai-node error-reports list` and `onprem-ai-node error-reports export
<error_report_id> [destination]` read the node's own reports and write a package as the
same zip the file transfer sends, for an inference node that cannot reach the control
plane. Both are read-only: they never create the node's database or identity, because
the node they inspect may already have failed.

## Inference node file transfer

Bulk bytes never travel on the management stream. The inference node file transfer uses
Google's `ByteStream` API, vendored as `contracts/proto/onprem_ai/platform/v1/bytestream.proto`
(`contracts/proto/onprem_ai/platform/v1/BYTESTREAM_VENDORED.md` says why it lives there):
`Write` uploads a resource to the control plane, `Read` downloads one, `QueryWriteStatus`
returns the committed offset to resume an interrupted `Write`. The inference node is
always the gRPC client, so it stays outbound-only; the byte stream is a logical
connection of its own beside the management stream and the inference API tunnel
(`docs/architecture/inference-node-transport.md`, "Byte streams").

The management stream carries only the small control messages: the control plane's
`FileTransferRequest` (a UUIDv7 `file_transfer_id`, the direction, the resource name, a
deadline, and for a download the expected size and sha256) and the node's
`FileTransferCompleted` (size, sha256, or an `ErrorDetail` saying why it could not).
Resource names are paths, for example
`inference-nodes/<inference_node_id>/error-reports/<error_report_id>/package.zip`; a new
kind of file is a new path, not a contract change. Deployment plans and console log
archives use the same transfer.

### Retrieving a package

An inference node is disposable: a package left on it is lost with it. So every package
travels to the control plane by itself soon after the failure that wrote it. When a
report arrives, when the node connects, and when a transfer completes, the control-plane
backend instance holding the node's management stream asks for the node's oldest package
that is still on the node, one package per node at a time. The node uploads in 256 KiB
chunks and paces all its package uploads together to
`ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND` (2 MB/s by default), because its uplink
also carries the inference traffic. An operator can ask for a package with
`retrieve-package` too, which is how a failed retrieval is retried.

A retrieval moves the row to `RETRIEVING` and records the state and reason the node
collected. The node zips the package into a staging directory, uploads it, resumes from
`QueryWriteStatus` after a dropped connection, and sends `FileTransferCompleted`. The
control plane stages the upload under its temporary directory, checks the size and the
sha256 against the completion, unpacks it into object storage, and sets
`package_location = CONTROL_PLANE`, `package_state = RETRIEVED` and `retrieved_at`. The
staged bytes are deleted whatever the outcome and never count against the cap.

A retrieved package is `RETRIEVED` whatever the node called it. When the node's state was
`PARTIAL`, the reason becomes "Collected on the inference node as PARTIAL: <the node's
reason>": the state says where the bytes are, the reason says what is in them.

When a retrieval fails:

- a node that evicted the package answers with the reason, and the row becomes `EVICTED`
  with it;
- every other failure (the node's connection ends, a completion carrying an error, a
  size or digest that does not match, a transfer past its ten-minute deadline) restores
  the state the node collected, `AVAILABLE` or `PARTIAL`, and the reason is shown to the
  operator.

A deadline sweep runs every 30 seconds and at startup: it returns any row that has been
`RETRIEVING` longer than the deadline with no open transfer on this instance to its
collected state, so a backend instance that stopped mid-retrieval leaves no row stuck.
Staged files older than one deadline are deleted at startup on both planes.

Every refusal the node can answer produces a `FileTransferCompleted` carrying the error
and no error report (`file-transfer-resource-unknown`, `error-report-package-missing`,
`error-report-package-pending`, `error-report-package-evicted`,
`file-transfer-deadline-exceeded`, `inference-node-shutting-down`): a refusal is not an
unexpected failure. A defect in the node's transfer client produces both an
`unexpected-exception` report and a completion with its complete reason, so the control
plane never waits out the deadline to learn the node has a bug. At shutdown the node
refuses new transfers, gives running ones ten seconds while the connection is still up,
and cancels the rest.

Only the control-plane backend instance that holds the node's management stream can send
the request; another instance answers that the node is not connected to it.

## Commands

Command-oriented routes under `/api/v1/error-reports/`, each asking for
`error-reports:read` (a package holds the value of every local and the body of the
request that failed):

| Route | What it does |
|---|---|
| `POST list` | reports newest first, at most 200 per page; filters `plane`, `domain`, `inference_node_id`, `error_code`, `inference_service_id` and `inference_service_replica_id` (read from the involved object ids), `crashes_only`, `occurred_before` and `occurred_after` (both strict) |
| `POST get` | one report, its stack trace frames when the package is on the control plane (or `stack_trace_absent_reason`), the support text, and a label for each known error context key |
| `POST retrieve-package` | asks the inference node for a package that is still on it, in `AVAILABLE` or `PARTIAL`; answers 202 with the transfer's id and deadline. A partially collected package is often the one an operator most needs, so it is never refused for being partial. Refused with a sentence when the package is already here or already being retrieved, or when the node is not connected (an expected wait) |
| `GET download-package?error_report_id=` | the package as `error-report-<error_report_id>.zip`, built from object storage off the event loop and streamed; 409 while the package is still on the inference node |
| `POST submit` | a report from the API gateway, the frontend or `onprem-ai-ctl` (see "Submitted reports"); permission `error-reports:submit` |

The MCP endpoint serves the same operations to agents, with three reads of their own in
place of `list` and `get` (`control_plane/error_reports/agent_reads.py`): `overview` answers one row
per failure, counting every report that differs only in ids and numbers, and `search` the
single reports in short rows, both with the filters of `list` and a `query`; `detail`
answers one report with its long texts shortened and named, each whole on request, the
support text included.

**The support text** (`support_text` of `get`) is one report as Markdown that answers
support's first question: the known error's headline, what failed and why, the engine's
own error line and log tail, the deploy profile pinned to its catalog revision, the GPUs
at the failure, versions, then the package's state and files. It is built from the
stored report on every read, never stored, and is the same text in the UI, the API and
MCP. A cropped part says so; ids are never shortened.

## Operator surfaces

- **The answer.** A 5xx answers with `ErrorReportResponse`: `error_report_id`,
  `occurred_at`, `domain`, `operation`, `error`, `exception_class_name`, `stack_trace`
  (frames only, no locals) and `detail` repeating the message. The stack trace, the
  domain, the operation and the exception class are given only to an authenticated
  caller; an anonymous caller gets the id, the code and the message, so they can quote
  the id to someone who can look it up. A refusal below 500 keeps its body as the route
  wrote it and gains `error_report_id` when a report was written. A failure the policy
  wrote no report for carries no id, never an invented one.
- **The toast.** A response body with `error_report_id` produces a persistent toast with
  the error code, the complete message, Copy, and a link to the report.
- **The list** at `/error-reports`, fed by the Socket.IO channel `error_report_inventory`
  (the latest 200 reports, through the existing snapshot loop). Consecutive rows that
  agree on plane, inference node, domain, operation and error code collapse into one
  with a summed count, neighbours only, because the rows between two occurrences are part
  of the story. Plane, domain, inference node and "crashes only" filter in the toolbar; a
  "More filters" popover holds the error code, the inference service, the replica and
  "occurred after", answered by the `list` command. Every set filter is in the page
  address under the `list` command's own names, so a replica's actions menu links to its
  reports.
- **The detail page** at `/error-reports/<error_report_id>`: the header with the id,
  time, plane, inference node, domain, operation, user and client IP; the error; the
  stack trace frames; the involved objects as links; the package with its state and
  file list, **Download package** and **Retrieve from node**. **Copy to Clipboard**
  copies the support text. Action failures render on the card, complete.

## Redaction and access

One redactor per plane (`control_plane/redaction.py`, the node's `internal/redaction`)
is applied to everything that leaves a process as text: the message, the context, every
local in a stack trace, log lines, the request body, timeline entries, `Env` in container
inspect output and the replica spec. It replaces bearer tokens and other authorization
credentials; values under keys or environment names matching `password`, `secret`,
`token`, `api_key`, `license_key`, `authorization`; signed URL query parameters; user
information in a URL; `Cookie` and `Authorization` headers; and PEM blocks. The body
fields that hold an env file's text are replaced before the request is captured. Every
other character is kept: an error an operator cannot act on is the failure this system
exists to end.

`get` and `download-package` resolve a package from the validated UUID only; no API
answer carries a path. The redactor recognises the shapes above; a secret written in
free-text prose (a quoted header, a custom string form of an object, a YAML fragment in a
message) that matches none of them is not caught.
