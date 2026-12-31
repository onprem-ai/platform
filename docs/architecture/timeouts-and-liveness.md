# Timeouts and liveness

A request crosses five hops, and three long-lived connections carry the platform's own
traffic. Each hop has its own limits, set in the component that owns the hop, so the
values are spread across the code by design. This document is the map that ties them
together: what each limit is, where it is set, why it has its value, how it relates to
the limits beside it, and which alert fires when it is broken.

The numbers live in the code; this document names the file and constant that hold each
one. When a value changes, the code and its comment change; this page changes only when
a relationship or a rule does.

## Rules

- **No library defaults on a connection's behavior.** A default that changes with a
  library upgrade changes the connection with it, and nobody reading our code can see
  it. Every limit that decides when a connection or request is cut is written in our
  code, including the ones that match a default today.
- **Code, not configuration.** A limit nobody tunes per deployment is a constant, not an
  environment setting: a value an operator can set wrong is a way to reintroduce the
  outage it prevents. An environment setting is kept only where an operator genuinely
  needs a different value.
- **Every limit states its reason** in a comment beside the constant: what goes wrong
  with a smaller value, and what goes wrong with a larger one.
- **Outer limits are longer than inner ones.** A hop that gives up before the hop behind
  it turns a slow success into a failure and leaves the inner hop working for nobody.
- **Silence is never allowed to look like death.** Anything that may be idle longer than
  the shortest idle limit in front of it sends a keepalive or a heartbeat.
- **Liveness travels as messages, not as transport pings.** The edge proxy decrypts the
  inference node's connections, and HTTP/2 PING frames end at a decrypting proxy; a
  heartbeat message inside the stream crosses it like any other message.
- **Every cut is counted where it happens.** A sampled gauge misses a connection that
  drops and reconnects between two samples; the alerts read counters.

## A request's path

```
client ─► proxy (operator's) ─► API gateway ─► inference API tunnel ─► inference node ─► engine
```

| Hop | Limit | Value | Where |
|---|---|---|---|
| client → gateway | Keep-alive of an idle client connection | 75 s | `api_gateway/__main__.py` `KEEP_ALIVE_SECONDS` |
| gateway | Total request timeout: the response must have started | 600 s | `api_gateway/request_timing.py` `REQUEST_TIMEOUT_SECONDS` |
| gateway | Early commit of a streamed response | 2 s | `request_timing.py` `EARLY_COMMIT_SECONDS` |
| gateway | Keepalive comment while a stream is silent | every 15 s | `request_timing.py` `STREAM_KEEPALIVE_INTERVAL_SECONDS` |
| gateway | First-token deadline | grows with the request: 10 s to 600 s | `request_timing.py` `first_token_deadline_seconds` |
| gateway | Gap between chunks after the first token | 120 s | `request_timing.py` `STREAM_CHUNK_IDLE_TIMEOUT_SECONDS` |
| gateway | Wait for a request slot on a session, when sessions are bounded | 30 s | `request_timing.py` `REQUEST_SLOT_WAIT_SECONDS` |
| gateway | Concurrent requests per tunnel session | unbounded (0) | `api_gateway/tunnel.py` `MAX_CONCURRENT_REQUESTS` |
| gateway | Graceful shutdown: in-flight requests may finish | 600 s | `request_timing.py` `SHUTDOWN_GRACE_SECONDS`; Docker `stop_grace_period: 610s` |
| tunnel | Per-request deadline sent to the node | the gateway's 600 s | the `X-Onprem-Ai-Request-Deadline` header, set in `tunnel.py` |
| node → engine | Engine request | bounded by the gateway's deadline | `inferenceapitunnel/reversed.go` `serveRequest` |

### How the request limits relate

- **Proxy ≥ gateway ≥ node.** A proxy in front of the gateway must allow at least 600 s
  per request; the node abandons the engine request at the same deadline the gateway
  gives up at, so an engine never generates for a request the gateway already answered.
  What a proxy must allow is in the operator page "Long Requests and Timeouts".
- **Keepalive < every idle limit.** Streams send a comment at least every 15 s. Common
  proxy idle limits are 30 to 60 s; the keepalive stays well inside both. The keepalive
  is also at most half the chunk-gap limit, so the gap limit still fires on a real stall.
- **Early commit < first-token deadline.** A fast engine failure (inside 2 s) keeps its
  own status code; after the commit, a failure travels inside the stream as an error
  event, never as a silent close.
- **The first-token deadline scales with the prompt.** A built-in curve of healthy
  first-token times by prompt size, times 5, never below 10 s and never above the
  request timeout. It uses the request's size in characters, which is known before
  anything is sent to the engine.
- **A client that leaves is noticed before the response starts.** The gateway watches the
  client connection while it waits for the engine and cancels the request on the node;
  without that it notices a gone client only when it next writes to it.

### Why these values

- **600 s request timeout:** the longest prompt a model in the catalog accepts prefills in
  minutes, and a generation of thousands of tokens takes minutes more. A shorter timeout
  cuts real work; a longer one lets a hung engine hold a client.
- **2 s early commit:** an engine rejects a malformed request in milliseconds; 2 s keeps
  such a rejection a readable status code while committing long before any proxy's idle
  limit.
- **120 s chunk gap:** reasoning models pause between chunks for tens of seconds; 30 s cut
  them off.
- **10 s first-token floor:** below about 40k characters the curve times 5 is shorter
  than this, so the floor is the whole deadline for most requests. Ten seconds without a
  first token on a short prompt is a stalled or overloaded engine; the client gets a 503
  with `Retry-After: 2` instead of an open-ended wait.
- **Unbounded tunnel concurrency:** each engine bounds what it runs at once
  (`--max-num-seqs`, `--max-running-requests`) and queues the rest. A fixed per-node count
  in the tunnel throttled every model on the node to a fraction of what its engine could
  run. Admission by the size of the work, per model, belongs where the KV cache pool is
  known.

## The long-lived connections

Three gRPC connections run for as long as an inference node runs. The node dials all
three, with one transport policy, to the edge proxy on the control-plane machine's
inference port; the edge proxy decrypts them and forwards each over plain HTTP/2 to its
server (`network-requirements.md`, R2, R5).

| Connection | Server | Server policy | Client policy |
|---|---|---|---|
| Inference API tunnel | API gateway | `api_gateway/grpc_transport.py` | `lifecycle-manager/internal/grpctransport` |
| Management stream | control-plane backend instance | `control_plane/grpc_transport.py` | same |
| File transfers (ByteStream) | control-plane backend instance | `control_plane/grpc_transport.py` | same |

| Setting | Value | Why |
|---|---|---|
| Heartbeat, management stream (`ManagementStreamHeartbeat`) and inference API tunnel (`TunnelHeartbeat`) | every 3 s from each side, once the stream is established (after the hello exchange), whatever other traffic flows | lets each side tell a quiet peer from a dead one through the decrypting edge proxy |
| Dead peer | no message of any kind from the peer for 3 intervals (9 s) | finds a silently dead path (a NAT that dropped the mapping, a pulled cable, a killed control-plane machine) in about 9 to 10 s instead of after TCP retransmission gives up; one or two lost heartbeats on a congested link do not end a healthy stream |
| Registration (management stream) and handshake (inference API tunnel) deadline | 30 s from the connection to the control plane's confirmation, or to the API gateway's control stream and welcome | a peer that accepts the connection and never confirms it would hold the node without a heartbeat to end it (no heartbeat flows before the hello exchange); the node ends the attempt with the reason and connects again (`managementstream/client.go` `registrationTimeout`, `inferenceapitunnel/reversed.go` `handshakeTimeout`) |
| A message that takes long to handle | no limit on the work; one error report after 30 s, naming the message | the receive loop only reads, so a long reconcile never delays the next heartbeat; the report shows what holds the messages behind it (`managementstream/dispatch.go` `messageHandlingStallReport`) |
| gRPC keepalive pings | not used | HTTP/2 PING frames do not cross the decrypting edge proxy, so they would only test the hop to the edge |
| Edge proxy gRPC read and send timeout | 60 s (`grpc_read_timeout`, `grpc_send_timeout`, `client_body_timeout`) | far above the 3 s heartbeat, so the edge never cuts a quiet but healthy stream; it ends only a stream whose two sides both stopped |
| Connection age and idle limit | none (written as the maximum) | a forced reconnect interrupts every request in flight |
| Transport retries | off | the run loops own reconnects and must see every failure |
| Reconnect backoff (channel) | 1 s base, ×1.6, 20 % jitter, 10 s max | grpc-go's published base, factor and jitter, capped at the run loops' ceiling (`grpctransport.go`) |
| Management stream reconnect (run loop) | at once after a connection that stayed up `RECONNECT_MAX_SECONDS`; otherwise a uniform random wait between zero and a ceiling doubling from `RECONNECT_INITIAL_SECONDS` (1 s) to `RECONNECT_MAX_SECONDS` (10 s, `transport.MaxRetryCeiling`) | `managementstream/client.go` `run`, `nextReconnectBackoff`, `fullJitter` |
| Announced-address retry while on a recovery address | the same cadence as the management stream reconnect, from the floor again for every stream through a recovery address; no constant of its own | `managementstream/client.go` `tryAnnouncedInBackground` |
| Inference API tunnel reconnect (run loop) | at once after a served connection; otherwise a uniform random wait between zero and a ceiling doubling from 1 s to 10 s | `inferenceapitunnel/run.go` `Run`, `transport.Backoff` |

The interval and the miss count are one constant pair per component:
`heartbeatInterval` and `heartbeatMisses` in the inference node,
`HEARTBEAT_INTERVAL_SECONDS` and `HEARTBEAT_MISSES_BEFORE_DEAD` in the control-plane
backend and the API gateway. Each side counts its heartbeats' `sequence` from 1 per
stream. A heartbeat is otherwise ignored: it is never treated as an unknown message.

A heartbeat proves only that the peer's messages arrive, so nothing may stand between
a message's arrival and the moment it is counted:

- The inference node's receive loop never handles a message whose handling may block.
  It notes liveness and hands each message on: a desired state, a topology, a snapshot
  request and the other messages that need their order go to one ordered handler per
  connection; the event cursors a heartbeat carries go to a writer that keeps only the
  newest; replica jobs, file transfers and the other commands that start work of their
  own are dispatched at once, so a cancel never waits behind a desired state
  (`managementstream/dispatch.go`).
- The inference API tunnel carries the control stream and every request stream on one
  HTTP/2 connection. Its windows keep every stream's window together below the
  connection's, with room for the control stream, so request bodies an engine has not
  read yet never hold its heartbeats back; the API gateway admits fewer requests than
  the node's stream limit (`contracts/inference-node-transport.md`, Flow control).

The inference node ends a stream whose peer went silent with a reason an operator
reads ("the control plane at `<address>` stopped answering for 9 seconds") and
reconnects; the control-plane backend instance and the API gateway end the session as
connection lost (the API gateway withdraws the node's routes at once).

## How each side notices the other is gone

| What fails | Who notices | How fast | Where set |
|---|---|---|---|
| Path between node and control-plane machine dies silently (management stream or inference API tunnel) | both ends' heartbeat | about 9 to 10 s (3 missed 3 s heartbeats) | `HEARTBEAT_INTERVAL_SECONDS`, `HEARTBEAT_MISSES_BEFORE_DEAD`; `heartbeatInterval`, `heartbeatMisses` |
| Tunnel session ends | gateway (counts the end, withdraws routes) and node (reconnects) | at once | `tunnel.py`, `inferenceapitunnel/run.go` |
| Node stops talking to the control plane | control plane (session lease) | silent for about 9 to 10 s ends the session (heartbeat); reconnecting from 10 s to 60 s after the end, then disconnected, lost after 900 s | `HEARTBEAT_INTERVAL_SECONDS`, `HEARTBEAT_MISSES_BEFORE_DEAD`; `config.py` `inference_node_reconnecting_after_seconds`, `inference_node_session_lease_duration_seconds`, `inference_node_lost_after_seconds`; `software_updates/connection_status.py` `reconnecting_window_seconds` |
| Control-plane backend instance cannot renew its own lease (database full or unreachable) | the instance itself (renewal retried at every heartbeat, one error report per streak); every node it holds reads disconnected, with the control plane named as the cause | heartbeat 10 s, lease 30 s | `config.py` `cp_backend_instance_heartbeat_seconds`, `cp_backend_instance_lease_seconds`; `control_plane_instances.py` `maintain_cp_backend_instance_lease` |
| Node restarts for a software update the operator requested | control plane (update window) | shows updating at once; update failed after 900 s away | `config.py` `inference_node_lost_after_seconds`, read through `software_updates/connection_status.py` `update_window_seconds` |
| Node connected but its reports stop | control plane (report freshness) | 3 × the 30 s snapshot pull | `config.py` `snapshot_request_interval_seconds`; `inference_service_inventory.py` `_report_freshness_bound` |
| A replica stops serving through the whole chain | smoke test (a real request through the gateway) | one check per minute; a result counts for 5 minutes | `config.py` `smoke_test_interval_seconds`; `service_uptime.py` `SMOKE_VERDICT_FRESHNESS_SECONDS` |
| A `READY` engine does not answer its health check | inference node | 12 failed checks in a row (about 80 s) in the first 20 minutes after the container started, 6 (about 40 s) later, then the replica fails and is started again; a container that exited fails at once | `reconciliation/deployment_plan.go` `planHealthCheck*`; `reconciliation/probes.go` `readyHealthCheckRetries` |
| An engine does not finish its start | the engine itself (vLLM: its front end gives up and exits), then the inference node | vLLM: `VLLM_ENGINE_READY_TIMEOUT_S` in the profile, 600 s without it; the node's start period for the engine's service is that value plus 30 s, and the model loading and starting phase limits are at least that long; other engines: 20 minutes | profile `compose.yaml` environment; `reconciliation/deployment_plan.go` `engineStartDeadlines`; checker rule `engine.start-timeout` |
| An engine answers its health check slowly | node's health check, published as a metric | every probe | `reconciliation/probes.go`; exposition in `telemetry/prometheus.go` |
| The gateway's key database is unreachable | gateway | refreshes every 1 s, refuses after 30 s stale | `api_gateway/api_key_auth.py` |

Alerts are evaluated every 30 s (`compose.yaml`, vmalert `-evaluationInterval`).

### Reconnecting

**Reconnecting** states a recorded fact: the node's session ended at least 10 seconds
(`inference_node_reconnecting_after_seconds`) and less than one session lease ago, and no
new one is open. In the first 10 seconds the node still reads **Connected**, so a node
that is back at once never changes its badge; the badge's message says that the
connection ended, and the node gets no new work meanwhile. The session's own end decides it, never the age of a
telemetry sample. Telemetry shares the node with everything else it does, so a sample can
be late on a connection that works; a late sample leaves the live numbers old and the
status **Connected**. A silent node is found by the heartbeat, which ends the session.
The live numbers have their own limit (`inference_node_telemetry_ttl_seconds`, 10 s after
the last sample) and can turn to N/A before the badge changes; they never change it.
A session the control plane refused or failed reads **Disconnected** at once, with its
reason on the node's card, because connecting again does not resolve it.

### The software update window

A software update ends with the inference node exiting and starting again into the
new release, so its connection drops by design. While an update the operator requested
is in flight (pinned, no outcome reported yet, the node not yet reporting the pinned
version) and the connection ended after the request, the operator reads **Updating**,
not Disconnected. If the node has not connected again within the update window, the
reading becomes **Update failed**. A failure or rollback the node itself reported wins
over both.

The window is the liveness bound after which a node is lost
(`inference_node_lost_after_seconds`, 900 s), reused rather than a second constant:

- **Long enough for a slow restart.** The node proves the new release healthy within
  120 s or rolls back and restarts again (`cmd/onprem-ai-node/main.go`, the pending-switch
  watch), a cold machine may also reboot, and each reconnect backs off up to 10 s. A
  shorter window reports a slow but healthy update as failed.
- **No longer than lost.** Updating is what disconnected means while an update is in
  flight, and update failed is what lost means then: the two readings of a node that
  does not come back change at the same moment, so a node is never "updating" while it
  would otherwise read as lost.

`InferenceNodeLost` does not count the window: the liveness series writes 1 for a node
that is updating (`node_liveness_series.py` `counts_as_heard_from`), so a planned
restart never pages. A node past the window writes 0 and the alert fires 15 minutes
later, as for any other node.

### A software update always ends

No update stays "running" for good, and none blocks the next one. How an inference
node's update stands is one rule (`software_updates/attempt.py`), read by the Updates
page, the "Software update…" dialog, the request route and the update history:

- The node reports the requested release: the update is done, whether or not its last
  notice arrived.
- The node reported an end (`healthy`, `failed`, `rolled-back`): that is the outcome.
- The control plane was updated meanwhile and no longer sends the requested release: not
  finished.
- No progress for the update window above (900 s): not finished. The page says what was
  last seen, and Update works again.

A notice is placed on the control plane's clock when it arrives: the node's clock gives
only how long the node held it back (`ingest.py` `occurred_on_the_control_planes_clock`),
so two machines' clocks are never compared.

On the inference node:

| What | Limit | Then |
|---|---|---|
| A release download that receives nothing (`updater/stall.go` `downloadStallLimit`) | 1 min of silence | the attempt is tried again, 3 in all, then `failed` |
| A release that runs but is not healthy (the pending-switch watch) | 120 s | rolled back |
| A release that crashes before that (`updater/unproven.go` `MaximumUnprovenStarts`) | 5 starts | rolled back, by the first thing a start does |
| The stop that ends in the new release (`cmd/onprem-ai-node/failed_release.go` `restartStopLimit`) | 3 min | the process exits |
| The step into maintenance while the database refuses it (`maintenance.go` `enterRetryDelay`) | tried again after 5 s, up to 1 min apart | one error report for the streak |

The download is bounded by silence, not in total: a slow connection may take its time.
A release whose program cannot run at all reaches no code of its own and stays the
manual step.

In the control plane's own update:

| What | Limit | Then |
|---|---|---|
| The image download reports nothing (`ctl/internal/engine/command.go` `pullStallLimit`) | 10 min of silence | the update stops; nothing was changed |
| The machine downloads the program that runs the update (`UPDATE_JOB_DOWNLOAD_GRACE`) | 12 min, longer than the update-sidecar's own 10 | the request is closed as failed |
| The database update, the switch or the health check (`UPDATE_STEP_WARNING_AFTER`) | 30 min | a warning with the next step, never a stop: ending one of these halfway does more harm than waiting |

### The root programs' answer

When a release changes a program the inference node runs as root, the node's update
writes its request to the machine's root updater after the release is installed and
before it switches, and waits for the answer naming that request
([inference-node-root-program-updates.md](inference-node-root-program-updates.md)).
The wait is bounded by 2 minutes (`internal/updater/root_programs.go`
`rootProgramsAnswerTimeout`), read once a second (`rootProgramsAnswerPollInterval`), and
an unanswered request is written a second time after 10 seconds
(`rootProgramsRequestRepeatAfter`), because systemd misses a write while it reloads its
units:

- **Long enough for the run.** The root updater fetches and verifies the build the node
  has just fetched itself, so the download service is reachable and the bytes are tens
  of megabytes; with the self-check and the restart of two services, a run takes
  seconds. Two minutes covers a slow link several times over. Shorter stops an update
  whose root programs were still downloading and would have been installed.
- **No longer than needed.** A run that never started (a machine whose watcher is
  stopped) writes nothing, and the revision that carried the pin is not reconciled
  until the update returns. Past the bound the update stops with nothing switched and
  names the machine's service `onprem-ai-root-programs` and its journal.
- **Shorter than the run's own limit, on purpose.** The root updater's unit allows a
  run 5 minutes (`TimeoutStartSec=5min`, `internal/installer/service.go`), so here the
  waiting side gives up before the side it waits for, the one exception to "outer
  limits are longer than inner ones". A run cut short by the service manager leaves the
  request unanswered, which is the case the kept previous version is started for, so the
  run is never cut short for a slow download. A run that finishes after the node
  stopped waiting leaves the programs installed, and the next attempt of the same
  update finds them unchanged and switches without asking again.

## Which alert catches a broken limit

| Symptom | Alert | Reads |
|---|---|---|
| Tunnel sessions keep ending | `InferenceNodeApiGatewayConnectionUnstable` | `onprem_ai_api_gateway_inference_api_tunnel_sessions_ended_total` |
| Node has no tunnel at all | `InferenceNodeApiGatewayDisconnected` | `onprem_ai_control_plane_inference_node_gateway_connected` |
| Requests failed because a session ended | `ModelRequestsInterrupted` | `onprem_ai_api_gateway_inference_api_tunnel_requests_interrupted_total` |
| Replica running but not routable | `ModelNotRoutable` | `onprem_ai_control_plane_inference_service_replica_running`, `…_routable` |
| Node's status of a replica is stale | `ModelStatusStale` | `onprem_ai_control_plane_inference_service_replica_report_age_seconds` |
| Engine health check slow | `ModelHealthCheckSlow` | `onprem_ai_inference_service_replica_health_check_duration_seconds` |
| Client traffic keeps failing | `ModelRequestErrorsSustained` | `onprem_ai_api_gateway_requests_total` |
| Whole chain fails for a model, also when the tunnel is up but nothing answers through it | `ModelTestRequestsFailing` | `onprem_ai_control_plane_smoke_test_ok` |
| Control plane stops hearing from a node | `InferenceNodeLost` | `onprem_ai_control_plane_inference_node_connected` |

The rules are in `planes/control/alert-rules/api-gateway-connection.yaml`,
`model-serving.yaml`, `model-test-requests.yaml` and `inference-node-service.yaml`.

## We do not

- **Leave a stream silent before its first token**, because a proxy's idle limit then
  cuts a healthy prefill.
- **Bound concurrency in the tunnel by a fixed count**, because it caps every model on a
  node below what its engine can run.
- **Set a stream's chunk gap at 30 s**, because reasoning models pause longer.
- **Read a sampled connection gauge to detect drops**, because a drop and reconnect
  between two samples is invisible in it.
- **Rely on gRPC keepalive pings for liveness**, because HTTP/2 PING frames end at the
  decrypting edge proxy and say nothing about the service behind it.
