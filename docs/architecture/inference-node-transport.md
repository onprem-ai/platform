# Inference node transport

How every connection between an inference node and the control plane is carried, and
why. The wire protocol, byte for byte, is
[`contracts/inference-node-transport.md`](../../contracts/inference-node-transport.md);
both planes run one implementation of it, the Go module
[`contracts/transport/go`](../../contracts/transport/go).

## Requirements

- **R1. Port 443 outbound only, plain IP addresses, no inbound connection to an
  inference node** ([network-requirements.md](network-requirements.md)).
- **R2. Works through a TLS inspection proxy that speaks only HTTP/1.1**, without the
  customer exempting anything. In banks, government and large enterprises, outbound
  traffic can pass a proxy that ends TLS, inspects it and re-encrypts it with the
  organization's own certificate authority (Zscaler, Palo Alto, Fortinet, Broadcom and
  similar), and such a proxy may downgrade HTTP/2 to HTTP/1.1.
- **R3. End-to-end confidentiality and integrity between the inference node and the
  control plane**, whoever ends the outer TLS: an inspection proxy can neither read
  prompts nor change, inject or replay messages.
- **R4. Node identity proven inside the connection** with the node's own key and
  control-plane-issued certificate, and the usual revocation, expiry and removed-node
  checks. No second credential.
- **R5. Raw byte streams to declared replica ports**, so a control-plane component can
  speak any TCP protocol to an engine (KV cache event subscriptions, for example)
  without the tunnel knowing that protocol.
- **R6. Flow control per stream**: a slow client or a large upload does not stall other
  requests on the same connection, nor the control stream's heartbeats. HTTP/2 also
  limits the whole connection, so the tunnel sizes its windows to keep every stream's
  window together below the connection's, with room left for the control stream
  (`contracts/inference-node-transport.md`, Flow control).
- **R7. Each layer replaceable on its own**: a new binding or session protocol changes
  nothing above it.
- **R8. One configured path, never automatic switching between transports.**
- **R9. Open to further applications without transport changes**: a new kind of byte
  stream target (an SSH session to the inference node, for support) adds a target kind
  and its authorization rule, and changes nothing in layers 1 to 3.

## Four layers

| Layer | Name | Job | Here |
|---|---|---|---|
| 4 | Application protocols | What flows: the management stream, file transfers, joining, the inference API tunnel's messages, an HTTP request to a replica, a byte stream, metrics writes | gRPC and HTTP, the services' own messages |
| 3 | Multiplexing | Many streams in one connection, each with its own flow control, cancellation (reset) and headers | HTTP/2 framing (RFC 9113) |
| 2 | Security | Node identity, confidentiality, integrity, replay protection, end to end | TLS 1.3 (RFC 8446), mutual, inside the binding |
| 1 | Binding | An ordered, reliable byte stream from the node to the control plane on port 443 | WebSocket (RFC 6455) over TLS over HTTP/1.1 |

```text
inference node                                                 control plane
  application protocols   <------------------------------------>  application protocols
  HTTP/2 framing (streams, windows, resets)                       HTTP/2 framing
  inner TLS 1.3, node certificate <------- end to end ---------->  inner TLS 1.3 (transport endpoint)
  WebSocket binary frames                                         WebSocket (edge proxy passes it on)
  outer TLS to the edge proxy  --- may be ended by an inspection proxy ---  edge proxy
  TCP, port 443 outbound only
```

The **outer TLS**, node to edge proxy with the edge's own certificate, authenticates
nothing but the edge to the node. An inspection proxy may end it; all it then sees is
the inner TLS's ciphertext.

### Why each layer is what it is

- **WebSocket, the one binding.** It is an ordinary HTTP/1.1 request upgraded to a
  two-way byte stream, which passes HTTP/1.1-only and inspecting proxies that allow
  WebSocket (most do: Teams and Slack depend on it), and direct connections work just as
  well, so it is the only binding (R8): one binding is tested and fails in known ways.
  The binding is an interface (connect, read, write, close with a reason), so a later
  one replaces it without touching layers 2 to 4 (R7). The pitfalls it was chosen
  against are in
  [`docs/learnings/261010-websocket-tunnel-pitfalls.md`](../learnings/261010-websocket-tunnel-pitfalls.md).
- **TLS 1.3 inside, not cryptography of our own.** It reuses the node's ECDSA P-256 key
  and certificate, the trust bundle and the revocation and removal checks (R4), in Go's
  `crypto/tls`. The node verifies the inner server certificate against the control
  plane's own roots only (the trust bundle, or while joining the pinned root), never the
  machine's system roots: an inspection proxy's certificate authority is installed in
  exactly those, and trusting them inside would let the proxy read the inner connection
  too (R3).
- **HTTP/2 framing for multiplexing.** It provides independent streams, a flow-control
  window per stream and per connection (R6), reset for cancellation, headers and
  trailers, in maintained libraries. gRPC runs on it unchanged, so every gRPC service
  and message is carried as it is. A byte stream is an HTTP/2 `CONNECT` stream (RFC
  9113, 8.5). Extended CONNECT (RFC 8441) is not used: Go's HTTP/2 disables it unless a
  process sets `GODEBUG=http2xconnect=1`, and plain CONNECT carries a byte stream as
  well.

We do not use a VPN (WireGuard, Tailscale: inbound reach into nodes, UDP), a generic
TCP-over-WebSocket tunnel (chisel, frp: a second credential and listening sockets on
the control plane), gRPC carried over a WebSocket (two session layers and two
flow-control layers), the Noise protocol (its curves cannot reuse our P-256 X.509
issuance and revocation), or MASQUE (it needs UDP 443, often blocked where R2 applies).

## The components

- **Inference node** (the lifecycle manager): dials every connection
  (`internal/grpctransport`, over the module), through its forward proxy when one is
  configured (`internal/outboundproxy`).
- **Edge proxy** (`planes/control/frontend/edge/nginx.conf`): ends the outer TLS on the
  inference port and passes every `/inference-node/v1/connect/<connection>` upgrade to
  the transport endpoint, with the node's address in `X-Forwarded-For`. It cannot see
  node identities and asks for no client certificate.
- **Inference node transport endpoint** (`planes/control/inference-node-transport-endpoint`):
  one container per control-plane machine, stateless like the edge. It accepts the
  WebSocket, ends the inner TLS, verifies the node certificate against the trust bundle,
  and forwards each HTTP/2 stream in plaintext to the service behind it, setting
  `x-inference-node-certificate` and `x-forwarded-for`. It is Go because the control
  plane's gRPC servers are Python grpcio, whose core serves only real sockets and
  cannot run gRPC over an in-memory stream. Each node connection is forwarded over one
  upstream connection for its whole life, so a management stream stays on one
  control-plane backend instance.
- **The services** (the control-plane backend, the API gateway, VictoriaMetrics' write
  path) keep their own checks: revocation and removed nodes for every gRPC call
  (`control_plane/inference_node_membership.py`,
  `api_gateway/inference_node_authentication.py`). VictoriaMetrics checks nothing, so
  the endpoint refuses a revoked node's metrics writes itself.

## The connections

Each logical connection is its own TCP connection, WebSocket and inner TLS session
(CLAUDE.md keeps them separate):

| Connection | What it carries | HTTP/2 client |
|---|---|---|
| Enrollment | Joining (`InferenceNodeEnrollmentService.EnrollInferenceNode`); the node has no certificate yet, the join token and the pinned root are the proof | inference node |
| Management | The management stream (`InferenceManagementService.Connect`) and leaving | inference node |
| File transfers | `google.bytestream.ByteStream` | inference node |
| Inference API tunnel | The tunnel's messages, every request to a replica, byte streams | control plane (reversed) |
| Metrics | vmagent's writes: vmagent writes to the lifecycle manager's loopback relay (`127.0.0.1:8430`, the inference node's one TCP listener, because vmagent's remote write dials only TCP), which forwards over this connection | inference node |

### The inference API tunnel: reversed roles

Only an HTTP/2 client opens streams, and on this connection it is the control plane
that opens every request. So after the inner handshake the inference node is the HTTP/2
server and the transport endpoint the client (the design cloudflared uses for the same
reason):

- The endpoint opens one control stream carrying the tunnel's messages (hello, welcome,
  route sets, heartbeats), framed as gRPC frames them, and passes it unparsed to the API
  gateway's `ConnectInference`, naming its own request listener (port 8461 on the
  compose network) in the call's metadata.
- The API gateway sends each request to a replica to that listener; the endpoint opens
  one stream on the node's connection for it, and the node forwards it to the replica's
  loopback port. A client that leaves resets the stream and the engine request ends;
  the deadline travels in a header; flow control is the stream's window.
- Byte streams are CONNECT streams on the same connection.
- A connection that is up but takes no new stream (the node's server sent GOAWAY, the
  HTTP/2 layer broke under a transport that did not) is closed by the endpoint, so the
  node reconnects within seconds: a tunnel that is up and cannot carry a request must
  not exist, because the API gateway would keep the node's replicas routable while
  every request to them failed.
- The node cannot see a request that fails at the endpoint, so the endpoint keeps the
  facts of each node's connection and of the last five that ended (opened, requests
  carried and failed, the current streak of failures, the last success, whether it takes
  requests, how it ended). Every failed request's error carries them, and the control
  plane reads them beside the endpoint's health and writes one error report per node and
  streak of failing requests (`inference-api-tunnel-requests-failing`).

### Byte streams

A byte stream reaches one **target** on the inference node; the node decides, per
**target kind**, before any byte moves:

| Target kind | Target | Authorization on the inference node |
|---|---|---|
| `replica-port` | A replica and a port its desired state declares | The port is declared for that replica with the exposure `INGRESS_EXPOSURE_BYTE_STREAM`, the replica is running, and the port is bound on loopback |

`INGRESS_EXPOSURE_BYTE_STREAM` marks a port reachable by a control-plane byte stream and
never by a client request. It is separate from `INGRESS_EXPOSURE_GATEWAY`, of which a
replica has exactly one.

The rules every target kind follows:

- **Deny by default.** A kind the node does not know, or a target its desired state does
  not allow, is refused with the reason; nothing else on the node is reachable.
- **The node decides.** A compromised control-plane component cannot open what the
  node's desired state does not allow.
- **A new target kind** adds a value to the vocabulary in the contract and its rule on
  the node, with tests that every other target is refused. Layers 1 to 3 do not change.
- The node connects to the target on loopback and copies bytes both ways; either side's
  end ends the other. The target's backpressure reaches the opener through the stream
  window.

A control-plane component opens one through the endpoint's request listener (a
`CONNECT` naming the node), with `transport.OpenByteStream` or the module's hub.

## Lifetime

- **Reconnecting.** After an established connection ends, the node reconnects at once;
  a failed attempt waits a random time between zero and a ceiling that doubles from 1
  to 10 seconds (1, 2, 4, 8, 10), so a node that cannot connect tries again within 10
  seconds, 5 on average. Every connection the node opens uses this one policy
  (`transport.Backoff`). The endpoint admits 200 new connections a second and answers the rest `503`
  with a random `Retry-After` of 1 to 5 seconds, so a control plane coming back is not
  overrun by every node at once.
- **Liveness.** The node pings every 20 seconds; the endpoint ends a node silent for 60
  seconds. The services' own heartbeats keep working above it.
- **Renewal.** Go's `crypto/tls` cannot send a TLS 1.3 KeyUpdate, so instead every
  connection is reopened after a random 20 to 28 hours, with fresh keys from a new
  handshake.

## Principles taken from WireGuard

- **No negotiation**: the inner TLS allows TLS 1.3 only, one cipher suite set and one
  curve preference; changing them is a protocol version change.
- **No work before authentication**: nothing is opened, accepted or allocated per node
  before the inner handshake completes, and new connections are admitted at a bounded
  rate.
- **Key = permissions**: a node announces only replicas its desired state assigns it,
  and a byte stream reaches only a declared port.
- **Timers over state**: liveness is pings and heartbeats.

## Costs

- One more TLS handshake per connection (about one round trip when it starts), nothing
  per request.
- About 30 to 60 bytes per frame for the WebSocket frame and the inner TLS record.
- Two layers of encryption; well under one percent of a core at inference traffic
  rates.
- The edge proxy cannot read node traffic or see node identities: the endpoint and the
  services log what the edge used to.

## Releases

The transport is part of the wire contract between the planes
([inference-mesh-connectivity.md](inference-mesh-connectivity.md), Version
compatibility).
