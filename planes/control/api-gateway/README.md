# API gateway

The API gateway accepts inference API requests and routes them over connections opened by
inference nodes. It never connects to an inference node on its own.

- HTTP listens on `8450`.
- `InferenceTunnelService.ConnectInference` listens on `8452` over plaintext HTTP/2
  gRPC. Neither port is published. An inference node reaches the tunnel through the
  inference node transport (`contracts/inference-node-transport.md`): the control plane's
  transport endpoint ends the node's encrypted connection, verifies its certificate, and
  passes the tunnel's messages (hello, welcome, route sets, heartbeats) to this service on
  one control stream.

The endpoint passes the certificate it verified, URL-escaped PEM, in the
`x-inference-node-certificate` metadata, the node's address in `x-forwarded-for`, and the
address of its own request listener in `x-inference-node-transport-endpoint`; it always
sets them itself, so a value a node sent never arrives. A tunnel is registered only when
that certificate names, in its URI SAN, the node the tunnel's hello claims (or the
registration an operator adopted it as), and the control plane issued it and has not
revoked it, and the node is not removed (`api_gateway/inference_node_authentication.py`).
A call without the certificate is refused as `INFERENCE_NODE_CERTIFICATE_MISSING`; one
whose certificate cannot be read is not recognized, with what is wrong with it in the
message. The check is repeated after every refresh for every open tunnel, and a tunnel
that no longer passes is ended. A route is accepted only for a replica the control plane
wants on that node, with that service and routing model id. Log lines name the node by the
address in `x-forwarded-for`.

Each request to a replica goes to the request listener the session named, as plain HTTP
(`api_gateway/tunnel.py`, `_forward`): the path
`/inference-node/v1/tunnel/replicas/<replica id><engine path>`, the node in
`x-onprem-ai-inference-node-id`, and the deadline in `x-onprem-ai-request-deadline`. The
endpoint opens one HTTP/2 stream on the node's connection for it, and the node forwards it
to the replica's engine. A request whose client leaves closes its connection: the stream
is reset and the engine request ends. A request the node refuses (a replica it no longer
serves, an engine it cannot reach) answers `x-onprem-ai-tunnel-refusal` with the code and
the reason, which the gateway reports.

The gateway holds no certificate and no key of its own, and never joins the control
plane: the encryption ends at the transport endpoint.

The gateway needs the control plane's PostgreSQL and does not start without it: it reads
the API gateway keys, the inference node certificates, the removed nodes, the adopted
identities and the desired replicas from there, once a second, and writes nothing. It
connects as its own read-only role, `onprem_ai_api_gateway`, never as the database owner:
`API_GATEWAY_DATABASE_URL` names the host, port and database
(`postgresql://postgres:5432/onprem_ai`, no credentials), and the role's password is the
secret file `API_GATEWAY_DATABASE_PASSWORD_FILE` (default
`/run/secrets/api_gateway_database_password`). The control plane's init step creates the
role and grants it exactly the columns the gateway reads
(`planes/control/backend/control_plane/api_gateway_database_role.py`).

### Liveness of the tunnel

HTTP/2 PING frames do not cross the transport endpoint, so liveness is carried by
messages on the control stream (`api_gateway/tunnel.py`). After the welcome the gateway sends a `TunnelHeartbeat`
every 3 seconds (`HEARTBEAT_INTERVAL_SECONDS`), its `sequence` counting from 1, whatever
else flows; the inference node sends its own at the same interval. When nothing at all
arrived from the node for 3 intervals (`HEARTBEAT_MISSES_BEFORE_DEAD`, 9 seconds), the
gateway ends the session: its routes leave the routing table, its end is counted as
`connection_lost` in `onprem_ai_api_gateway_inference_api_tunnel_sessions_ended_total`, and the log line says how
long the node was silent. A received heartbeat is otherwise ignored. The server sends no
keepalive pings of its own and never refuses a client for pinging
(`api_gateway/grpc_transport.py`).

## Two ways a request finds a replica

**By the model name in the request body** -- the product surface:

```text
POST /v1/chat/completions     POST /v1/completions      POST /v1/embeddings
POST /v1/messages             POST /v1/{any other v1 path}
GET  /v1/models
```

Only the body's `model` field is read; the bytes forwarded onward are the client's own, so
the engine sees the name the client sent. One model name may be served by several inference
services and by several replicas of one -- the name is a routing label, never an identity --
and the replica is chosen as the next section says. `GET /v1/models` reports the names this
gateway can currently route, answered by the gateway itself rather than proxied to one
replica.

## Which replica serves a request

The gateway runs the **llm-d router's endpoint picker** (llm-d's own code, built in the image from
its source at a pinned commit) as a child process and asks it, per request, which replica
serves the request (`api_gateway/endpoint_picker.py`). The candidates are the routable
replicas of the requested model name, or of the inference service named by id; the picker
scores them by how much of the prompt's prefix each one has recently served (so a shared
system prompt, a multi-turn chat or an agent loop lands where its prefix is already in the
KV cache) and by load (queue depth and KV cache utilization, read from each engine's
metrics once a second). The request is then forwarded over the inference API tunnel as
before.

- **What the picker reads.** Requests whose engine path is `/v1/chat/completions` or
  `/v1/completions` -- whether addressed by the body's model name, by path prefix or by
  inference service id. A `/v1/messages` request is translated before its replica is
  chosen, and the picker reads the Chat Completions body (a replica that speaks the
  Messages API itself still receives the client's bytes). Any other request is routed at
  random among the candidates, by rule.
- **How the picker reaches the replicas.** Every routable replica gets its own loopback
  address, `127.77.x.y:8000` inside the gateway's container, which forwards through the
  tunnel (`api_gateway/replica_addresses.py`); the addresses are listed in the endpoints
  file the picker watches. Nothing is published.
- **When the picker cannot answer** (not running, no decision within 250 ms, an error,
  an answer that is not a candidate, a broken exchange), the request is routed at random
  among the same candidates and served. Each streak of such failures writes one error
  report, with the picker's own words and its last log lines, and the
  `ApiGatewayReplicaSelectionFallback` alert fires after 5 minutes of them. A picker that
  exits is started again (1, 2, 4 ... seconds, at most 30).
- **What it can and cannot know.** The picker's prefix index is approximate: it remembers
  where it sent each prefix, and does not see an engine evict it. Each gateway instance
  runs its own picker, which sees only that instance's traffic. Prefix affinity helps only
  replicas whose engine runs with prefix caching on.

`onprem_ai_api_gateway_requests_total` says how each request's replica was chosen, in its
`replica_selection` label: `llm_d_router`, `random` (a request the picker does not read),
`random_fallback`, or `direct` (a `/_debug/replicas/` request named the replica).

**`/v1/messages` is the one path that may be translated.** An Anthropic Messages request
aimed at an engine that speaks OpenAI's Chat Completions is translated in both directions
-- request, response, and streaming events -- including tool calls, tool results, images,
and `system` prompts. The decision is made against the protocols the selected route
advertises: a replica advertised to speak the Messages API gets the client's bytes
unchanged, exactly like every other path. `ANTHROPIC_REQUEST_TRANSLATION` is `auto` by
default and can be forced to `always` or `never`, because a route's protocols are the
node's claim rather than a measurement until they are derived from what the engine
actually serves.

The translated stream:

- The response is held until the first translated event, or the first-token deadline,
  which grows with the size of the request (`request_timing.first_token_deadline_seconds`:
  at least 10 seconds, never more than the 600-second request timeout). Before that
  moment a failure is still a refusal with a status and a body; after it, the only
  honest way to report a failure is an `event: error` frame inside the stream, because
  the 200 is already committed. On the deadline the request is dropped, so the engine
  stops generating for a client that is no longer waiting, and the 503 carries a
  `Retry-After`.
- An engine that produces nothing for 120 seconds after its first event is a stalled
  generation, not a slow one, and is reported the same way.
- While the engine thinks, the stream sends `event: ping` every 15 seconds so
  intermediaries do not reap the connection; the idle limit, not the pings, decides when
  a wait is dead.
- A stream that ends without finishing is reported as truncated, not treated as complete.
- The translated request asks the engine to include usage
  (`stream_options.include_usage`), so the Anthropic `message_delta` carries the engine's
  real token counts rather than zeros.
- Translated SSE responses set the headers that stop reverse proxies buffering them.

An engine's rejection of a translated request is answered as 502 with the engine's status
and reason verbatim: the gateway rewrote the request, so it cannot claim the engine's 400
is the client's fault, and an engine-side 401 must never become this gateway's 401.

**By the model name at the head of the path** -- the ingress for APIs a request body
cannot describe:

```text
ANY  /<routing_model_id>/<engine path>
```

The first segment is the model's routing label -- the same name a client sends as
`model` on the body-routed paths -- and everything after it is the engine's own path,
forwarded unchanged with the body exactly as the client sent it: no translation, no body
reading. Multipart uploads, binary payloads, and custom JSON reach their engines this
way. Every HTTP method is forwarded. The prefix is always stripped (`/<name>` forwards
`/`), because the routing label *is* the prefix. A name colliding with the gateway's own
first segments (`v1`, `_debug`, `healthz`) is unreachable by this path (the deploy profile
checker refuses a passthrough path_prefix under them) -- the body-routed paths and the debug paths
still reach it.

**Debug paths** -- one container port of one inference service, or of one replica:

```text
/_debug/services/<inference_service_id>/<container>/<port>/<remaining-path>
/_debug/replicas/<inference_service_replica_id>/<container>/<port>/<remaining-path>
```

Method, headers, body, path and response pass through unchanged. The first chooses a
replica of the service as every other path does; the second reaches exactly that replica,
with no choice, or refuses with the reason when it is not routable here. Both name the
container and port (an API's `container` and `port` in the deploy profile); a
replica refuses a container and port its profile does not name. This is how an inference
service with no model name is reached, and how a request is pointed at one service or one
replica for diagnostics. The ids come from `GET /api/v1/inference-services/list`.

Every forwarded response names the replica that answered in
`X-Onprem-Ai-Inference-Service-Replica-Id`, and every replica the request was sent to in
`X-Onprem-Ai-Inference-Attempts` (`<replica id>=<reason>, ..., <replica id>=answered`).
Request headers starting with `X-Onprem-Ai-` are this gateway's own: one a client sends is
removed before the request reaches a node.

### Retry on another replica

A request the chosen replica provably never took goes to another replica of the same model
or inference service (`api_gateway/replica_retries.py`). The proof is the inference node's
own refusal before any response head: `inference-service-replica-not-routable` (the
replica is being removed or is not routable any more) or
`inference-service-request-not-delivered` (its engine refused, reset or broke the
connection before it answered anything). Nothing else is retried: a timeout, a tunnel
session that ended, or an engine that answered anything may have done work, and a streamed
generation would run twice. Each further attempt goes to a replica not yet tried; with
none left, the first failure is answered, naming every attempt, and its error report
carries them. An administrator sets whether it retries, the attempts in total (default 2,
at most 5) and the wait between them (default 0, at most 5000 ms) on the Configuration
page's Network tab (`GET`/`PUT /api/config/api-gateway-retries`); the gateway reads them
with its other records once a second (its database role reads exactly those three
columns of `control_plane_settings`). Every retry counts in
`onprem_ai_api_gateway_replica_retries_total{reason}`. The translated Messages API path
chooses its replica before it translates, and is not retried.

## Long requests

LLM calls take minutes, so every limit on a request's path is written in code, in
`api_gateway/request_timing.py`, not read from the environment. Every forwarding path
(by model name, by path prefix, by the debug paths) goes through one function,
`main._forward_long_request`, so one set of rules holds for all of them:

- **The request timeout is 600 seconds.** The gateway sends this deadline to the
  inference node with the request, and the node abandons the engine request at the same
  moment.
- **A streamed request commits within 2 seconds.** An engine that answers inside that
  window is passed through with its own status and body, so a fast failure stays a
  failure the client can read. One still waiting is a long prefill: the response starts
  with `200` and an SSE comment (`: stream-open`), so no proxy sits on headers with
  nothing to forward.
- **Silence gets keepalives.** While the engine sends nothing, before the first token and
  between chunks, a `: keepalive` comment goes out every 15 seconds.
- **The first-token deadline grows with the prompt**, and 120 seconds without data after
  the first token is a stall. Both end a committed stream with an error event, never a
  silent close.
- **A client that leaves before the response starts cancels the engine request.** The
  gateway watches the client's connection while it waits for the engine; without that it
  would notice the client was gone only when it next wrote to it.
- **The tunnel does not throttle.** An inference node's session carries as many
  requests as clients send (`tunnel.MAX_CONCURRENT_REQUESTS = 0`); each engine bounds what
  it runs at once and queues the rest. A bound set there is applied on both ends, and a
  request that waits 30 seconds for a slot is refused with 503
  `concurrency_budget_exceeded` and a `Retry-After`.
- **A stopping gateway lets requests finish.** `python -m api_gateway` runs uvicorn with a
  600-second graceful shutdown, and the compose file gives Docker a matching
  `stop_grace_period`.

What a proxy in front of the gateway must allow is in the operator documentation
(`docs/concepts/concurrency-and-overload.md`, "A proxy or load balancer in front
of the gateway").

## Browsers

`API_GATEWAY_ALLOW_BROWSER_REQUESTS` (default `true`) decides whether a browser may call
this gateway directly from a web page -- the control plane's playground does. On, the
gateway answers a browser's CORS preflight and marks its responses readable from any
origin; every request still requires an API gateway key, exactly as for any other client, and no
cookie ever crosses (the gateway is cookieless by design and stays that way). The gateway
is the one CORS voice on the browser-facing response: an engine's own CORS headers (vLLM
ships wildcard CORS by default) are dropped at the tunnel boundary, because a second
`Access-Control-Allow-Origin` makes the browser reject the response outright. Off
(`false`), the gateway serves non-browser clients only, byte for byte as before. Any
other value fails startup with the reason rather than being guessed.

## Metrics

This process pushes its own samples to VictoriaMetrics outbound, every
`METRICS_PUSH_INTERVAL_SECONDS` (default 15), to `VICTORIA_METRICS_IMPORT_URL`. It serves no
`/metrics` endpoint and nothing scrapes it, for the same reason an inference node's metrics
port is loopback-only. A malformed URL stops startup rather than failing silently every
interval.

Only what the gateway observes itself is reported: requests by operation, API family, the
inference service and replica that answered, and status class; token counts as the engines
report them in the responses this gateway forwards anyway (input and output separately,
never an estimate, and never from reading request bodies beyond the model name routing
needs); time to first byte and whole request duration; bytes in and out; rejections by
reason, with the attribution the refusal could honestly make (`routing_model_id` once a
route matched, `api_gateway_key_name` once a key authenticated, empty before either was
known); how each request's replica was chosen (`replica_selection`); tunnel connections,
routable replicas and routable model names; each replica's
engine KV cache utilization as the poll below reads it; and its own push health.

One omission is deliberate. **Model names from requests that matched nothing are absent from
the labels**, because those names are client input: they appear in the refusal body and the
log line, and never as a time series, so one client inventing model names cannot exhaust the
metrics backend. `onprem_ai_api_gateway_rejections_total{reason=...}` and the client-facing
`error.code` come from the same definition in `gateway_metrics.py`.

## Backend engine figures

The gateway polls every routable replica's engine for its KV cache utilization, every
`BACKEND_KV_CACHE_POLL_INTERVAL_SECONDS` (default 15), by sending `GET /metrics` through the
inference API tunnel it routes requests through -- no second connection, no inbound reach
into an inference node. The reading is re-exposed as
`onprem_ai_api_gateway_backend_kv_cache_utilization` per replica, labeled with the routing model for
the Usage page's model rows, and kept in an in-process snapshot that the routing decisions
balancing replicas by cache pressure will read. The same exposition states the size of the
engine's KV cache pool, re-exposed as `onprem_ai_api_gateway_backend_kv_cache_capacity_tokens` with the
same labels: vLLM's `kv_cache_size_tokens` from `vllm:cache_config_info` (`num_gpu_blocks`
times `block_size` for a vLLM that does not state it), or
SGLang's `sglang:max_total_num_tokens`.

The same poll re-exposes what the engine states about its requests, with the same labels: the
requests it runs (`onprem_ai_api_gateway_backend_requests_running`) and queues
(`..._backend_requests_waiting`), its preemptions (`..._backend_preemptions_total`), and the tokens its
speculative decoding proposed (`..._backend_draft_tokens_total`) and had accepted
(`..._backend_accepted_draft_tokens_total`; vLLM only, SGLang states no such counts). An engine
with several schedulers states a line for each, and the replica's figure is their sum. The three
counts are the engine's own and start again at zero when the engine restarts, which `rate()` and
`increase()` handle.

Each series is set only for a value the engine stated. An engine that states no KV cache
family (a passthrough-only service, a non-LLM engine) gets no utilization series, an engine that
has not sized its cache yet gets no capacity series, and a failed poll removes all of the
replica's series rather than freezing or zeroing them: absent means unknown, and
`onprem_ai_api_gateway_backend_kv_cache_poll_failures_total` says why. This is the same
absent-never-means-zero rule the inference nodes' own exposition follows.

The engine's token counts are not polled here: the inference node reads and writes them. The
gateway counts the cached input tokens each answer states
(`onprem_ai_api_gateway_cached_input_tokens_total`, with
`onprem_ai_api_gateway_cache_reported_input_tokens_total` as the hit rate's denominator), and
copies the prefix cache figures of its own llm-d router (`onprem_ai_api_gateway_llm_d_router_...`).
How the levels fit together is in `contracts/metrics.md`.

## Errors

A refusal arrives in the shape the client on that path parses: an OpenAI-shaped
`{"error": {...}}` generally, an Anthropic-shaped `{"type": "error", ...}` on
`/v1/messages`. Both carry the gateway's rejection reason as `error.code`
(`model_not_available`, `concurrency_budget_exceeded`, `ttft_deadline_exceeded`,
`invalid_api_key`, ...); the Anthropic body adds it next to Anthropic's own coarser
`error.type`, which a client that does not know the field ignores. A request whose body names no model is a 400 with the specific reason (no
body, not JSON, no `model` field, not a string, empty). A model name nobody deployed, a
path that is not one of the gateway's own and names no deployed model, and a debug path's
port the model does not answer on are a 404 with `no_such_route`, saying the API gateway
has no such route and that the answer is the gateway's, not an engine's; the gateway tells
a deployed name from an unknown one by the control plane's desired replicas, which it
reads with its other records. A deployed model with no replica ready right now (loading,
its inference node away) is a 503 with `model_not_available` that names the model and
lists the names currently served: a retry can succeed. No refusal below 500 writes an
error report.

## Error reports

A failure the gateway did not expect (a request it could not forward for a reason it does
not classify, an exception no route answered, a background loop that keeps failing)
writes one error report, which an operator finds under **Error reports**, plane **API
gateway**. The client's answer carries the report's id, in `error.error_report_id` and in
the message, so the person who met the failure has something to send to support.

- `report_failure` (`api_gateway/error_reports.py`) is the one function a failure path
  calls: it logs the failure and builds its report together, redacted (no API key, bearer
  token or password leaves the process).
- The gateway writes no report itself (it has no object storage key and only a read-only
  database role). It hands each one to the control plane with
  `POST /api/v1/error-reports/submit`, authenticated with its own control plane API key
  (`API_GATEWAY_CONTROL_PLANE_API_KEY_FILE`, address `API_GATEWAY_CONTROL_PLANE_URL`).
  The key belongs to the service account `api-gateway`, whose one role may only submit
  error reports: a leaked gateway key reads nothing. The installer makes the key and
  gives the control plane only its digest.
- The gateway never waits for the control plane: it starts and serves without it. Reports
  wait in memory (at most 200; past that the oldest is dropped with a log line) and are
  submitted with a retry after 1, 2, 4 ... seconds, at most 10, with jitter. A report the
  control plane refuses is logged with the reason and not retried.
- Repeats of one cause within 60 seconds join one report: the gateway submits it again
  under the same id with the higher count, and the control plane moves only the count
  and the last occurrence forward. A background loop writes one report per streak of
  failures (`FailureStreak`), and a success ends the streak.
- A request that failed on a replica names the replica in its report: the inference node,
  the inference service and the replica in `involved_object_ids` (so the report is found
  under each of them on the Error reports page), and the route set revision the replica
  was routable in and its tunnel session in the error context. The message names the
  replica and its node, not only the address the node used to reach it.
- Every report carries the gateway's route changes of the last fifteen minutes as its
  `timeline.json` (`api_gateway/route_changes.py`): each route set it accepted from an
  inference node, and each replica that entered or left its routable set, with the route
  set revision or the session end that caused it. The control plane merges them with the
  replica events and audit records of the same window, so a request that failed on a
  replica being removed shows when the gateway stopped routing to it next to when the
  replica stopped. The history is in memory, at most 2000 entries; a restart starts it
  empty.
- A report still waiting when the gateway stops is named in its log. A gateway that dies
  without stopping leaves no report yet.

## Not under `/api/v1`

Nothing here lives under `/api/v1`: that prefix is the control plane's, on another port, and
on a shared origin `/api` is proxied there -- a gateway example written that way answers with
the control plane's 404 instead of running inference.

The inference node receives the tunnel URL from the control plane in desired state,
registers each locally ready replica, and forwards requests to its loopback-only replica
port. See [`../../../contracts/inference-node-transport.md`](../../../contracts/inference-node-transport.md)
("Inference API tunnel").
