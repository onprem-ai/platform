# Inference node transport endpoint

The control plane's end of the inference node transport
([`contracts/inference-node-transport.md`](../../../contracts/inference-node-transport.md)).
A service of the control plane's compose stack beside the edge proxy; it publishes no
port. It listens on `:8460` for the edge and on `:8461` for the API gateway's requests to
inference nodes.

The edge proxy ends the outer TLS on the inference port and passes every
`/inference-node/v1/connect/<connection>` WebSocket upgrade here, with the node's address
in `X-Forwarded-For`. The endpoint:

1. accepts the upgrade, or refuses it with the reason (an unknown connection, a browser,
   a request without the transport's subprotocol, or more than 200 new connections in a
   second, answered `503` with a random `Retry-After` of 1 to 5 seconds);
2. runs the inner TLS 1.3 handshake with its own certificate
   (`urn:onprem-ai:inference-node-transport-endpoint`, issued from the control plane's
   root by the certificate writer) and, on every connection but enrollment, requires an
   inference node certificate that chains to the trust bundle;
3. serves the connection's HTTP/2 streams and forwards each one, in plaintext HTTP/2, to
   the service behind it, over one upstream connection per node connection, so every
   stream of one management stream reaches the same control-plane backend instance:

   | Connection | Upstream |
   |---|---|
   | `enrollment` | `backend:8453` |
   | `management`, `file-transfers` | `backend:8451` |
   | `metrics` | `victoria-metrics:8428`, `POST /api/v1/write` only |

   Each call carries the verified certificate (URL-escaped PEM) in
   `X-Inference-Node-Certificate` and the node's address in `X-Forwarded-For`; the
   endpoint always replaces both, so a value a node sent itself never arrives.
4. on an `inference-api-tunnel` connection the roles are reversed: the node is the
   HTTP/2 server. The endpoint opens the tunnel's control stream and passes its messages,
   unparsed, to the API gateway's `ConnectInference` (`api-gateway:8452`), adding the
   certificate, the address and `x-inference-node-transport-endpoint`, the address of its
   own request listener (`:8461`, the compose network only). The API gateway sends each
   request to a replica there, naming the node; the endpoint opens one stream on that
   node's connection per request. A request whose caller leaves resets its stream, and
   the node stops the engine request.

The services keep their own checks: revocation and removed nodes for every gRPC call
(`control_plane/inference_node_membership.py`,
`api_gateway/inference_node_authentication.py`). VictoriaMetrics checks nothing, so the
endpoint refuses a metrics write from a revoked certificate itself, from
`revoked-inference-node-serials.map`.

It reads its certificate, its key, the trust bundle and the revoked serials from the
certificate writer's volume (`/var/lib/onprem-ai/edge-certificates`, read-only), and
reads them again whenever the writer renames `certificates.ready` into place, so a
renewal, a root rotation or a revocation reaches the next connection without a restart.
It runs as uid 1000, the writer's, because the keys there are mode 0600.

## Failures and error reports

A connection the endpoint refuses, or a call it cannot pass on, fails on the inference
node that made it, and that node's own error report carries the reason; the endpoint logs
it with the node's address and id. What only the endpoint knows (it cannot read its
certificate or the trust bundle, or stopped answering) is reported by the control plane:
every control-plane backend instance asks the endpoint's `/healthz` every 30 seconds and
writes one error report (`inference-node-transport-endpoint-unhealthy`) per streak of
two or more failed checks (`control_plane/transport_endpoint_health.py`): one failed check
alone is a control plane starting, whose first check can run before the endpoint's
container is up.

The API gateway's requests to a node fail at the endpoint, where the node cannot see
them. The endpoint keeps, for every node, the facts of its inference API tunnel
connection and of the last five that ended (`transport.TunnelHub.Facts`): when it opened,
the requests it carried and failed, the current streak of failures and its start, the
last request that succeeded, whether it still takes requests, and how it ended. Every
failed request's error carries them in one line. A connection that takes no new request
while it is still up (its HTTP/2 server sent GOAWAY, or its HTTP/2 layer broke) is closed
at once, so the node reconnects. The endpoint answers the facts as JSON on
`GET /inference-node/v1/tunnel/connections` (the compose network only: the edge proxy
passes it nothing but `/inference-node/v1/connect/`), and the same health check reads it:
a node whose requests are failing gets one error report
(`inference-api-tunnel-requests-failing`, the node in its involved objects) per streak,
with the connection's facts in its context.

## Build

The image is built from the repository root, because the endpoint imports the transport
module the lifecycle manager dials with:

```bash
docker build -f planes/control/inference-node-transport-endpoint/Dockerfile .
```

Tests and scanners run in `dev/gates.sh go-test` and `dev/gates.sh go-quality`.
