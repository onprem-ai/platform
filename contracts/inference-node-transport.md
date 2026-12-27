# Inference node transport

How every connection between an inference node and the control plane is carried. The
design and its reasons are in
[`docs/architecture/inference-node-transport.md`](../docs/architecture/inference-node-transport.md);
the implementation both planes run is the Go module
[`transport/go`](transport/go) (`github.com/onprem-ai/platform/contracts/transport/go`).
Any other implementation follows this document and is checked against that module's tests.

## Layers

```text
gRPC and HTTP/2                  the services, unchanged (management.md, file-transfer.md, ...)
inner TLS 1.3, mutual            this document, "Inner TLS"
WebSocket (RFC 6455), binary     this document, "WebSocket"
outer TLS to the edge proxy      the inference port, the control plane's server certificate
TCP, outbound from the node      direct, or through the node's forward proxy (HTTP CONNECT)
```

## Connections and paths

Each logical connection is its own TCP connection, WebSocket and inner TLS session, at
its own path on the inference port:

| Connection | Path |
|---|---|
| Enrollment (joining) | `/inference-node/v1/connect/enrollment` |
| Management stream, leaving | `/inference-node/v1/connect/management` |
| File transfers | `/inference-node/v1/connect/file-transfers` |
| Inference API tunnel | `/inference-node/v1/connect/inference-api-tunnel` |
| Metrics writes | `/inference-node/v1/connect/metrics` |

`v1` is the version of the WebSocket and inner TLS layers. Inside the inner TLS, the node
is the HTTP/2 client and its requests carry the services' gRPC method paths
(`/onprem_ai.platform.v1.InferenceManagementService/Connect`, ...), on every connection
but the inference API tunnel.

## Inference API tunnel

On this connection the HTTP/2 roles are reversed: after the inner TLS handshake the
inference node is the HTTP/2 server and the control plane's transport endpoint the client,
because it is the control plane that opens every request. Paths inside, and the helpers
both planes use, are in `transport/go` (`tunnel.go`).

- **Control stream.** The endpoint opens one `POST /inference-node/v1/tunnel/control`.
  Its request body carries the API gateway's `GatewayTunnelMessage`s and its response
  body the node's `NodeTunnelMessage`s (`inference_api_tunnel.proto`), each framed as
  gRPC frames a message: one byte 0 (no compression), four bytes of big-endian length,
  the message. The endpoint passes the frames unparsed to the API gateway's
  `ConnectInference` and ends the request with the call's gRPC status as trailers
  (`Grpc-Status`, `Grpc-Message`, `Grpc-Status-Details-Bin`), so a refusal reaches the
  node with its reason. The node answers a second control stream on one connection with
  `409`.
- **Requests.** Each request to a replica is one stream at
  `/inference-node/v1/tunnel/replicas/<inference service replica id>/<container>/<port><engine path>`
  (the container and port one of the replica's `GatewayUpstream`s names, one path segment
  each, split on the path as sent, so an escaped `/` stays inside its segment), its
  query, method, headers and body those of the engine request, and
  `X-Onprem-Ai-Request-Deadline` (RFC 3339) the moment the node stops waiting for the
  engine. The node forwards it to the replica's loopback port and streams the answer
  back. A request the node does not forward is answered with `X-Onprem-Ai-Tunnel-Refusal`
  naming the tunnel error code (`inference-service-replica-not-routable`,
  `gateway-upstream-unknown` for a container and port the replica does not answer requests
  on, `gateway-upstream-not-http` for an engine event port,
  `request-body-too-large`, `inference-service-request-failed`,
  `inference-service-request-deadline-exceeded`) and the reason in the body. A stream the
  endpoint resets is a client that left: the node stops the engine request. A
  connection that takes no new stream while it is still up (the node's HTTP/2 server
  sent GOAWAY) is closed by the endpoint, and the node reconnects.
- **Byte streams.** A byte stream is one HTTP/2 `CONNECT` stream (RFC 9113, 8.5) to one
  target on the node, named in headers: `X-Onprem-Ai-Byte-Stream-Target-Kind`, and for
  the kind `replica-port`, `X-Onprem-Ai-Byte-Stream-Replica-Id` and
  `X-Onprem-Ai-Byte-Stream-Port` (the port as the replica's desired state declares it).
  The node decides, deny by default: it opens the stream only to a port of a running
  replica declared with the exposure `INGRESS_EXPOSURE_BYTE_STREAM`, on loopback, and
  refuses anything else with `X-Onprem-Ai-Tunnel-Refusal` (`byte-stream-target-unknown`
  for a kind it does not know, `byte-stream-target-refused` for a target it does not
  allow, `byte-stream-target-unreachable` for a port that did not accept) and the reason.
  Accepted, it answers `200` and copies bytes both ways until either side ends; flow
  control is the stream's window. A control-plane component opens one through the
  endpoint's request listener: a `CONNECT` with the same headers and the node in
  `X-Onprem-Ai-Inference-Node-Id`. Adding a target kind adds a value to this vocabulary
  and its rule on the node.
- **Flow control.** Both ends set the same HTTP/2 settings
  (`TunnelHTTP2Config` in `tunnel.go`): at most 2048 concurrent streams, a 512 KiB
  window per stream, and a connection window of every stream's window plus 8 MiB. The
  windows of all streams together never reach the connection's window, so request and
  response bodies can never use up the window the control stream's messages need: the
  heartbeats keep flowing whatever the requests carry. The API gateway admits fewer
  requests per node than the stream limit (`max_concurrent_requests` in its welcome).
- **The API gateway's side.** The endpoint names its request listener (host:port on the
  compose network) in the `x-inference-node-transport-endpoint` metadata of the
  `ConnectInference` call; the API gateway sends each request for that session there,
  naming the node in `X-Onprem-Ai-Inference-Node-Id`. A node with no tunnel at that
  endpoint is answered `503` with the refusal `inference-gateway-connection-lost`.

## Outer TLS

The node's existing server rule for the control plane applies (the certificate names the
dialled address and chains to the system roots or the control plane's own roots). The
node offers only `http/1.1` in ALPN: the upgrade is an HTTP/1.1 mechanism, and the edge
proxy carries WebSockets over HTTP/1.1 only.

## WebSocket

The upgrade request is `GET <path>` with `Upgrade: websocket`, `Connection: Upgrade`,
`Sec-WebSocket-Version: 13`, and `Sec-WebSocket-Protocol: onprem-ai.inference-node-transport.v1`.
It carries no `Origin` header.

| Answer | Meaning | The node |
|---|---|---|
| `101` with the subprotocol | Accepted | Starts the inner TLS |
| `101` without the subprotocol | Not the transport endpoint (a misrouted path) | Refuses, names the address and `/inference-node/` |
| `503` with `Retry-After: <seconds>` | The endpoint admits a limited number of new connections per second | Waits that long plus a random part of it (at most 60 s), then retries |
| `400` | The request does not offer the subprotocol | (a defect) |
| `403` | The request carries an `Origin` header (a browser) | (never from a node) |
| `404` | The path names no connection | (a defect, or a newer node) |
| `421` | The port takes API clients only: inference nodes have a port of their own on this machine. The body names it | Reports the body; the address needs the other port |
| Anything else | A refusal by the control plane or by a device in between | Reports the status, `Server` and `Via` headers, and up to 512 bytes of the body |

After `101`, both sides send binary messages only:

- No message is longer than 16,640 bytes (16 KiB of TLS plaintext plus record overhead);
  a write that is longer is split into several messages, never fragmented within one.
  Middleboxes that inspect WebSocket traffic limit message sizes.
- A side refuses (closes) a message longer than 65,536 bytes.
- No compression extension is negotiated: the payload is TLS ciphertext.
- The node sends a WebSocket ping every 20 seconds. A ping unanswered for 20 seconds ends
  the connection as lost. The endpoint ends a connection whose node sent no ping for 60
  seconds. Pings keep every device on the path from closing a quiet connection; whether
  the service behind is alive is decided by the heartbeats inside (management.md,
  inference-tunnel.md).

## Inner TLS

Over the WebSocket's byte stream, the node runs a TLS 1.3 client handshake:

- TLS 1.3 only; key exchange X25519MLKEM768, else P-256; no session tickets, so every
  connection is a full handshake with fresh ephemeral keys.
- ALPN `h2`. A handshake that does not agree on `h2` is refused.
- The endpoint's certificate must chain to the control plane's own roots (the trust
  bundle, or the root the install command pinned while joining), never to the
  machine's system roots, be for server authentication, and carry the URI subject
  alternative name `urn:onprem-ai:inference-node-transport-endpoint`. No host name is
  checked: the outer layer routed the connection.
- The node presents its inference node certificate on every connection but enrollment
  (before it has one; the join token inside the gRPC call is the proof). The endpoint
  requires it, verifies it against the trust bundle and for client authentication, and
  requires exactly one `urn:onprem-ai:inference-node:<id>` URI subject alternative name.
  Revocation and removed nodes are checked by the service the connection reaches, from
  the certificate the endpoint passes on in the `x-inference-node-certificate`
  metadata.

## Connection lifetime

- **Reconnecting.** After a connection that was established ends, the node reconnects
  at once. A failed attempt waits a uniform random time between zero and a ceiling that
  doubles from 1 second to at most 10 seconds; an established connection starts the
  ceiling over.
- **Renewal.** The node reopens each connection after a uniform random age between 20
  and 28 hours. At that age the connection stops taking new work (the caller sends an
  HTTP/2 GOAWAY) and closes 11 minutes later, after the longest inference request.
- **Ends.** A connection that ended on its own says why: lost (no answer to a ping),
  renewed (its age), or the peer's close.
