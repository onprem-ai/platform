# Inference API tunnel and serving status

## Problem

Inference nodes are installed behind NAT and firewalls and must not accept connections from
the control plane or API gateway. At the same time, the API gateway must send the
requests of API clients to inference service replicas running on those nodes, and an operator must be able to
tell the difference between a healthy local replica and one that clients cannot reach.

## Decision

Each inference node maintains one outbound **inference API tunnel** to the control-plane
machine its management stream is connected to, while the control plane's desired state
switches it on (`DesiredState.connections.inference_api_tunnel_enabled`). It is a connection of the
inference node transport ([`inference-node-transport.md`](inference-node-transport.md)),
separate from the management stream, file transfers and metrics writes, with the HTTP/2
roles reversed: the node serves, the control plane sends. The API gateway never dials an
inference node; it sends requests through the connection the node opened.

The lifecycle manager derives the routable set from observed local state. A replica is offered
to the API gateway only when:

- its runtime phase is `INFERENCE_SERVICE_REPLICA_PHASE_READY`;
- it has a TCP port whose desired exposure is `INGRESS_EXPOSURE_GATEWAY`;
- Docker published that port on a loopback address.

The loopback target remains private to the inference node. It is not sent to the gateway. A
gateway request names an `inference_service_replica_id`; the lifecycle manager resolves that ID
to its current loopback target and forwards the request there.

## Registration and authority

The node sends a complete, monotonically revisioned route set after the tunnel handshake and
whenever local routability changes. Complete replacement avoids missed add/remove deltas after a
reconnect. The API gateway validates every route independently and acknowledges every replica.
An acknowledgement belongs to one gateway session and one route-set revision; it is invalid as
soon as that session ends or a newer route set replaces it.

The API gateway is authoritative for whether it accepted a route. The inference node is
authoritative for whether the local replica is healthy and which loopback target currently serves
it. Neither side infers success merely because it wrote a message to the stream.

One tunnel multiplexes every replica on an inference node. A failure to register one replica must
not disconnect or suppress other replicas.

## Two independent status dimensions

Runtime readiness and gateway routability remain separate:

- `InferenceServiceReplicaStatus.phase` answers whether the local process or containers are
  healthy and ready.
- `InferenceGatewayRouteStatus.phase` answers whether the API gateway accepted and can route to
  that replica.

A replica is externally serving only when its runtime phase is `READY` and its gateway route phase
is `ROUTABLE`. Runtime `READY` is never redefined to include network registration.

The lifecycle manager reports:

1. node-level `ConnectionStatus(CONNECTION_KIND_INFERENCE_GATEWAY)` in every `NodeSnapshot` and as
   `NodeEvent.connection` whenever it changes; and
2. one `InferenceGatewayRouteStatus` nested in each reported replica status.

Each API gateway names the control-plane machine it runs on in its welcome
(`api_gateway_control_plane_node_id`, from `CONTROL_PLANE_NODE_ID` in the machine's
`machine.env`). The node then reports one entry for that API gateway beside each of the two:
`ConnectionStatus.inference_gateway_connections` and
`InferenceServiceReplicaStatus.inference_gateway_routes`. The combined values stay what a
reader that knows no list reads: the connection status is the entry closest to connected,
taken whole, and the replica's route is ROUTABLE when one API gateway accepted it. The
control plane keeps the combined route in typed columns of
`observed_inference_service_replica_statuses` and each API gateway's in
`observed_inference_gateway_routes`; the inventory answers both
(`inference_gateway_route`, `inference_gateway_routes`).

The control plane persists both because an operator still needs the last complete, sanitized
failure after a process restart. Live updates use the existing `inference_service_inventory` and
`inference_node_inventory` Socket.IO channels. No second frontend real-time transport is added.

## Operator presentation

The inference node's card (Servers, Machine tab, Connectivity) shows the shared connection
on its own row: a status mark for the phase the node reported, with the phase and the
complete failure reason in its tooltip, and the endpoint the node reports for the tunnel,
the control-plane machine its management stream is connected to on the inference port:

```text
API gateway    ✓    grpcs://192.0.2.10:443
```

Each inference-service replica row shows its runtime phase and its deploy stage independently; the stage's reason rides an info icon on its pill:

```text
Node A    Running    Serving
Node B    Running    Unavailable (i)
                       The API gateway has not accepted this replica's route (failed)
```

A model name's availability is derived by the control plane from its replicas' deploy stages, never independently authored: Serving, Degraded, Deploying, or Not serving. The stages, the availability and their rules are in [`inference-service-lifecycle.md`](inference-service-lifecycle.md) ("Deploy stages"). A route that is not yet `ROUTABLE` on a replica that just became `READY` is a step of Starting for up to 5 minutes; a refused route, or one still not accepted after that, makes the replica Unavailable.

The gateway load-balances only across replicas it has acknowledged as routable.

## Failure semantics

- On tunnel loss, the gateway removes every route owned by that session immediately.
- On tunnel loss, the node marks its gateway connection disconnected and all acknowledgements from
  that session not routable.
- On reconnect, the node sends a fresh complete route set and waits for fresh acknowledgements.
- A route-set acknowledgement timeout is a retryable, actionable route failure; it never becomes
  serving optimistically.
- A replica that stops being locally ready disappears from the next complete route set before its
  local target is discarded.
- A replica that is removed (fewer replicas, an undeploy, a replaced replica) leaves the routes
  before it stops. The node withdraws it at the start of `STOPPING`, sends the route set without it
  at once instead of on the next 1-second poll, and waits for the API gateway's acknowledgement of
  that route set, at most 5 seconds (none is waited for without a connected API gateway). A
  request that reaches the node for a withdrawn replica is refused with
  `inference-service-replica-not-routable` before the engine sees it. The requests already running
  on the replica then finish, at most for the grace the desired state names
  (`replica_removal_request_grace`, an administrator's setting on the Configuration page's Network
  tab, default 30 seconds, at most 600), and only then is the workload stopped. The replica's
  status message says what the stop waits for, with the count of running requests
  (`internal/inferenceapitunnel/drain.go`, `internal/reconciliation/removal_drain.go`).
- Unknown replicas, oversized bodies, local HTTP failures, and gateway rejections preserve
  complete bounded sanitized reasons: a request the node does not forward is answered with
  the tunnel error code and the reason.
- Request and response bodies stay opaque HTTP bodies, each request its own HTTP/2 stream,
  preserving JSON, binary, and streaming response compatibility. A client that leaves resets
  its stream, and the engine request ends.

## URL and transport

The control plane switches the tunnel on in desired state
(`DesiredState.connections.inference_api_tunnel_enabled`), once any control-plane machine
has an address for inference nodes in effect (detected, or `NODE_CONNECT_ADDRESS`, per
machine). The desired state names no address: the node connects to the control-plane machine
its management stream is connected to, on its inference port, so every connection moves
together ([`network-requirements.md`](network-requirements.md), R6). The node reports the
endpoint it dials as `grpcs://<host>:<port>` in its connection status, the value the card
shows.

The tunnel is a connection of the inference node transport at
`/inference-node/v1/connect/inference-api-tunnel` on the inference port; the wire protocol
is [`contracts/inference-node-transport.md`](../../contracts/inference-node-transport.md),
"Inference API tunnel":

- After the inner TLS handshake the inference node is the HTTP/2 server and the transport
  endpoint the client. The endpoint opens one control stream carrying the tunnel's
  messages (`inference_api_tunnel.proto`: hello, welcome, route sets, their results,
  heartbeats) and passes them, unparsed, to the API gateway's `ConnectInference` (8452),
  with the verified certificate in `x-inference-node-certificate`, the node's address in
  `x-forwarded-for`, and its own request listener in `x-inference-node-transport-endpoint`.
- The API gateway sends each request to a replica to that request listener (port 8461 on
  the compose network) with the replica in the path, the node and the deadline in
  headers; the endpoint opens one stream on the node's connection for it. Flow control is
  the stream's window, so one slow client does not stall the others.
- The node presents its inference node certificate on the inner TLS, the same credentials
  its management stream uses, read again at every connection so a renewed certificate
  applies to the tunnel too. A connection without a certificate that chains to the trust
  bundle is refused by the transport endpoint; a call that reaches the API gateway without
  the forwarded certificate is refused with `INFERENCE_NODE_CERTIFICATE_MISSING`. The API
  gateway holds no certificate of its own.
- The API gateway reads the inference node certificates, the removed inference nodes,
  the adopted identities and the desired replicas from PostgreSQL in the refresh that
  already keeps its API gateway key table current, once a second.
- Before a tunnel is registered, the API gateway checks the forwarded certificate the
  way the control-plane backend instance does: the node named in its URI subject
  alternative name (`urn:onprem-ai:inference-node:<uuid>`) holds that certificate, issued
  and not revoked; the node is not removed; and `TunnelHello.inference_node_id` is that
  node (or the registration an operator adopted it as). Otherwise the call ends with
  `PERMISSION_DENIED` and the reason `INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED`,
  `INFERENCE_NODE_REMOVED` or `INFERENCE_NODE_IDENTITY_MISMATCH` in a
  `google.rpc.ErrorInfo` (`contracts/management.md`, "Refusals"), which the endpoint passes
  to the node as the control stream's trailers; the message is the operator's alone. While
  the API gateway cannot read PostgreSQL for more than 30 seconds, new tunnels are refused
  with `UNAVAILABLE` and the reason `INFERENCE_NODE_MEMBERSHIP_UNAVAILABLE`.
- A hello whose `dialed_control_plane_node_id` names another control-plane machine than the
  one the API gateway runs on is refused with `FAILED_PRECONDITION` and the reason
  `INFERENCE_API_TUNNEL_REACHED_ANOTHER_API_GATEWAY`, before any route is registered; an
  empty one is not checked. The node names the machine that answered its management stream,
  by the id that machine says in its `ControlHello`. On an address that no topology named
  (an install address, a load balancer in front of several machines) it names none, and
  any of them takes the tunnel.
- The check is repeated after every refresh for every open tunnel: a tunnel whose
  certificate was revoked or expired, or whose node was removed, is ended with the same
  status and code, and its routes leave the routing table. A connection lives at most 28
  hours before the node reconnects and is authenticated from the start.
- Both sides send a `TunnelHeartbeat` every 3 seconds on the control stream; a side that
  hears nothing from the other for 3 intervals ends the tunnel, and the API gateway
  withdraws the node's routes ([`timeouts-and-liveness.md`](timeouts-and-liveness.md)).
- A route the node announces is accepted only when it names an inference service
  replica the control plane wants on that node, with that inference service and that
  routing model id; any other is answered `FAILED` with
  `inference-gateway-route-not-desired` and never receives a request.
- Byte streams to a replica's ports declared `INGRESS_EXPOSURE_BYTE_STREAM` travel on the
  same connection as `CONNECT` streams; the node refuses every other target.

The encryption policy (TLS 1.3, X25519MLKEM768 key exchange) is the one every node
connection follows: [`certificate-management.md`](certificate-management.md),
"Encryption".

## Paths of the API gateway

The API gateway answers on its own origin (`8450` by default). Nothing it serves is under
`/api/v1`: that prefix belongs to the control plane, and on a shared origin `/api` is proxied
there, so a gateway example written that way returns the control plane's 404 rather than an
inference response.

### Debug paths: one service or one replica, one container port

```text
/_debug/services/<inference_service_id>/<container>/<port>/<remaining-path>
/_debug/replicas/<inference_service_replica_id>/<container>/<port>/<remaining-path>
```

The first selects a routable replica of that one inference service -- chosen among its
replicas as described under "Which replica" below; the second reaches exactly the named
replica. Both preserve the HTTP method, headers, body, response status, response headers,
and response body, and send the request to the named container port, one the replica's
deploy profile names (`container` and `port` of an API or engine event). They are the inference API
tunnel's ingress rather than control-plane commands: a request is forwarded, and the path
after the port is whatever that container's own API expects. They are how a service with
no `routing_model_id` is reached, and how an operator or a test points at one named service
or replica. Every forwarded response names the replica that answered in
`X-Onprem-Ai-Inference-Service-Replica-Id`.

### Which container port

A deploy profile names, for each of its APIs and engine event streams, the compose service
and port that answer it (its `container` and `port`). The control plane records
them at deploy and sends them in the replica's spec; the node reaches no other port of the
replica for the gateway, and advertises them with the replica's route. The gateway sends an
OpenAI request to the replica's OpenAI port, an Anthropic request to its Anthropic port
(translated to Chat Completions on the OpenAI port when the profile names none), a passthrough
request to the port of the path prefix it matched, and names the container and port in the
tunnel request path (`/inference-node/v1/tunnel/replicas/<replica>/<container>/<port><engine
path>`). A request the replica has no port for is refused with that reason.

### Selected by the model name in the request body

`POST /v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/messages`, and any
other `POST` under `/v1/` select a replica by the `model` value in the request body. `GET
/v1/models` reports the names the gateway can currently route; the gateway answers it rather
than forwarding to a replica, because a replica can list models that are not routable here, and
one name served by three replicas of two services would otherwise be listed three times.

Only `model` is read out of the body, and the bytes forwarded are the client's own: an engine
that validates the name it was served under then agrees with the gateway about which model is
answering, and fields the gateway has never heard of survive the trip.

`routing_model_id` is a routing label, not an identity. Each inference service is given one
when it is deployed -- the deploy profile's declared name by default, or a name the operator
chooses for that service alone -- and several services may carry the same one, in which case
a request goes to a routable replica of any of them.

### Which replica

Every routable replica of the requested name (or of the inference service named by id) is a
candidate. The API gateway asks the llm-d router's endpoint picker, which it runs as a child
process, to choose among them for each request whose engine path is `/v1/chat/completions` or
`/v1/completions` (a `/v1/messages` request is asked with its translated Chat Completions
body): the picker scores the candidates by the prompt prefixes each recently served and by
their queue depth and KV cache utilization. The picker reaches each replica at a loopback
address of its own inside the gateway's container, forwarded through this tunnel, so it
reads the engines' metrics without any connection into an inference node. Any other request,
and every request while the picker cannot answer within 250 ms, goes to a random candidate;
the `replica_selection` label of `onprem_ai_api_gateway_requests_total` says which happened, and a
streak of picker failures writes an error report. Details: `planes/control/api-gateway/README.md`
("Which replica serves a request").

A service with no model name is not routable this way and is addressed by id through the
ingress above. Every one of the 66 shipped deploy profiles currently declares a name, but a
deployment may supply none -- an engine with no model concept cannot be given one
truthfully -- and the absence is preserved rather than filled in with the deploy profile path,
which would advertise a template as if it were a model.

The gateway sees only what is routable now, so "nobody deployed that model" and "it is still
loading a checkpoint" are the same observation: the refusal is a 503 naming the requested
model and listing the names currently served. Refusals are shaped for the client on that
path -- OpenAI-style generally, Anthropic-style on `/v1/messages` -- because a client that
cannot parse an error body reports a transport failure and never shows the reason.

Two known gaps, both intentional: an engine's unversioned endpoints (TEI's `/embed`, for
example) are reachable only by inference service id, and there is no per-request model
override for a client that must land on one specific service on a shared name.
