# Network requirements

Binding requirements for every connection into the control plane. Every design and every
change to ports, names, certificates, proxies or paths is checked against this list
before it is proposed. A design that breaks one of them is not offered.

## R1. Everything works with plain IP addresses

- Every connection works when the control plane is reached by IP address only
  (for example `192.168.0.250`), with no DNS name anywhere: inference nodes, browsers,
  API clients, the control-plane API, and the inference API.
- DNS names are optional. An operator may add them; nothing may require them.
- Every client, the inference node included, sends the host name it dialled as its TLS
  server name (SNI), and none when it dials an IP address. Nothing on a control-plane
  machine routes by server name: each machine's edge proxy serves one site per port, so
  a connection without SNI reaches the same site as one with it (the default site).
- Routing by server name happens only in front of the control plane, in a shared
  router an operator adds (R12), and only for control planes reached by a DNS name.
  A control plane reached by IP address needs no such router and works without one.
- Every certificate a client checks names the address it is reached by: an IP SAN for
  an IP address, a DNS SAN for a name.
- An IPv6 address works like an IPv4 address. It is written in brackets in a URL and
  wherever a port follows it: an API client's base URL is `https://[fd00::10]/v1`, and
  an inference node's address with a port `[fd00::10]:8443`.

## R2. Ports

Two published ports, each changeable:

| Setting | Default | Carries | The edge proxy (nginx) |
|---|---|---|---|
| Inference port (`API_HTTPS_PORT`) | 443 | The LLM inference API (OpenAI and Anthropic compatible), and, without a port of their own, every inference node connection: joining, management stream, file transfer, leaving, inference API tunnel, metrics writes | Decrypts the outer TLS and routes by path (R5) |
| Control plane port (`ADMIN_HTTPS_PORT`) | 3443 | Admin UI, the control-plane API, MCP | Decrypts (HTTPS) |

- Telling the connections on the inference port apart works with plain IPs (R1): the
  edge proxy decrypts every connection and routes each request by its path, which
  needs no name from the client. Every path the table below does not give to an
  inference node connection is the inference API.
- The control plane port is separate so the admin surface never shares a site with
  the inference API, and so it can be firewalled to admin networks alone.
- Port 8450 is not reused: it is the inference API's port today, and reusing it for the
  control plane would silently change what existing client URLs reach.
- **Inference nodes can have a port of their own** (`NODE_CONNECT_HTTPS_PORT`; without
  it they use the inference port). It is a third published port that carries their
  connections and no inference API, and the inference port then refuses them. An operator
  can so open the two to different networks. It works with plain IPs like the inference
  port (R1): the port tells them apart, never a name.
- **While the control plane port changes through the web UI or MCP, the previous one stays
  open** until somebody signed in on the new one, so a firewall that blocks the new port locks
  nobody out.
- **While the port for inference nodes changes, the previous one stays open** until every
  inference node uses the new one
  ([`control-plane-address.md`](control-plane-address.md), The previous port stays open
  during the change).
- **The API can answer over plain HTTP too** (`API_TLS_MODE=allow-http`, port
  `API_HTTP_PORT`, 80 by default), for API clients that cannot use HTTPS. It is off by
  default, and the port number alone never opens it. The port carries the inference API
  and nothing else: no inference node connection (R8), nothing of the control plane port,
  and no redirect to HTTPS, because a client has sent its key and its prompt before it
  reads one. A service of its own publishes it, so that opening, changing or closing it
  restarts nothing an inference node is connected through.
- Nothing else is published.

### Every connection on the ports

| Port | Traffic | Path (prefix) | Goes to |
|---|---|---|---|
| 443 | Every inference node connection: joining, management stream and leaving, file transfer, inference API tunnel, metrics writes | `/inference-node/v1/connect/<connection>` (a WebSocket upgrade) | Inference node transport endpoint (8460), which ends the inner TLS with the node's certificate and passes each call to its service |
| 443 | Inference API (`/v1/...`) | Every other path | API gateway, inference API (8450) |
| 3443 | Admin UI | `/` | Control plane |
| 3443 | Control-plane API | `/api/...` | Control plane |
| 3443 | MCP | `/mcp` and `/mcp/flat` (exact, no trailing slash) | Control plane |
| 3443 | Socket.IO | `/socket.io/` | Control plane |

The edge proxy decrypts the outer TLS of every connection on these ports and asks for no
client certificate on any of them. An inference node's identity travels inside its
connection: the inference node transport ([inference-node-transport.md](inference-node-transport.md))
carries a second, inner TLS 1.3 session from the node to the transport endpoint, with
the node's certificate, which the edge proxy cannot see. The endpoint verifies that
certificate against the trust bundle and forwards each call to its service with the
verified certificate in `X-Inference-Node-Certificate` and the node's address in
`X-Forwarded-For`; it always sets both, so a value a node sends never arrives. The
control-plane backend instance and the API gateway check revocation and removal
themselves; VictoriaMetrics checks nothing, so the endpoint refuses a revoked node's
metrics writes. The services are reached over plain HTTP on the internal compose
network; none of their ports is published, so only the edge proxy reaches the endpoint,
and only the endpoint and the edge proxy reach the services.

## R3. Paths do not collide

- The inference API owns the whole HTTP site on the inference port and keeps its
  client-facing paths at the root (`/v1/...`), because OpenAI- and Anthropic-compatible
  clients append them to a base URL.
- The control plane owns the whole HTTP site on the control plane port (`/`, `/api/...`,
  `/mcp`, `/mcp/flat`, `/socket.io/`).
- No path is served on both ports, and a test asserts it.

## R4. Inference nodes connect from anywhere

- Outbound only from the inference node; no inbound port on the node.
- Works through NAT, corporate firewalls that allow only outbound 443, 5G and satellite
  links.
- Works through forward proxies: `HTTPS_PROXY` and `NO_PROXY` in the node's
  configuration file (a first install saves them from the shell).
- Works through proxies that decrypt and inspect TLS and speak only HTTP/1.1, without
  the site exempting anything: the inference node transport carries every connection
  in a WebSocket with its own TLS inside, which such a proxy passes on but cannot read.
  A proxy that also blocks WebSocket upgrades cannot carry it; the node names the proxy
  and the exemption to make.

## R5. The edge proxy routes; identity and liveness are inside the connection

- The edge proxy decrypts the outer TLS of every inference node connection and passes
  its WebSocket upgrade to the transport endpoint by path (R2). The endpoint ends the
  inner TLS and checks the node certificate's chain; the service behind it checks the
  inference node's membership (revocation, removal) from the forwarded certificate.
- Every connection is pinged every 20 seconds, which keeps every proxy on the path from
  closing it as idle; a peer silent for 60 seconds is gone. Liveness of the long-lived
  streams (the management stream and the inference API tunnel) is an application
  heartbeat inside the stream, every 3 seconds from each side; a side that hears nothing
  from its peer for 3 intervals treats it as dead
  (`docs/architecture/timeouts-and-liveness.md`).
- The edge proxy never cuts a quiet but healthy connection: its read and send timeouts
  (60 s) are far above the ping interval.

## R6. High availability without a virtual IP

- The control plane runs on one or many machines; each machine runs its own edge proxy
  on the ports of R2.
- Inference nodes keep a list of control-plane machine addresses (IPs, R1) and rotate
  through it for every connection, moving all connections together.
- A virtual IP or an external load balancer is optional, added by an operator as one
  more address; nothing depends on it.
- Each machine announces its own address for inference nodes: detected on the machine
  (its LAN address) or set by the operator in that machine's config file
  (`NODE_CONNECT_ADDRESS`). The topology therefore holds one address per machine, and an
  inference node connects through any of them. `API_ADDRESS` is for API clients and is
  never an address for inference nodes.
- The install command names every machine's address, comma-separated
  (`--control-plane-addresses 10.0.0.5,10.0.0.6:8443,[fd00::10]`); one is enough
  to join, every address is more robust when a machine is down at install time. The
  inference node checks each address against the root the command pins before it
  joins, and refuses an address of a different control plane.
- A machine's address changes without losing an inference node: the old address stays
  announced and named in that machine's certificates until every inference node reaches
  the new one ([`control-plane-address.md`](control-plane-address.md)).

## R7. One proxy product

- The edge proxy is nginx: TLS termination on both ports, routing by path, and the
  PROXY protocol from a shared router (R12). A shared router in front (R12) is the
  operator's product choice; nothing requires one. The inference node transport endpoint
  is a component of the control plane behind it, not a second proxy product.

## R8. Every connection between the planes is encrypted

- Every connection between an inference node and the control plane is TLS 1.3 twice:
  the outer TLS to the edge proxy, and inside it, end to end, the inner TLS to the
  transport endpoint, with the inference node's certificate on every connection after
  joining; there is no plaintext mode and no fallback. The hops from the edge proxy to
  the endpoint and from the endpoint to the service stay on the machine's internal
  compose network.
- On the outer TLS the inference node accepts the edge's certificate when it names the
  address the node dialled and chains either to the system trust store (which holds an
  inspecting proxy's authority) or to the control plane's own root, pinned by the
  install command's `--control-plane-root-certificate-sha256`. On the inner TLS it accepts only a certificate from
  the control plane's own roots (the trust bundle, or while joining the pinned root),
  never the system trust store, so an inspecting proxy cannot read inside.
- Modern, mainstream cryptography only: X25519MLKEM768 key exchange (X25519 fallback),
  ECDSA P-256 certificates.
- For every other client of the edge (browsers, API clients, a reverse proxy in front),
  the lowest TLS version is a per-port setting: TLS 1.2 by default, so a proxy or SDK
  that cannot speak TLS 1.3 connects (TLS 1.2 limited to forward-secret AEAD suites),
  or TLS 1.3 only. A client that can speak TLS 1.3 negotiates it either way. Set under
  Configuration, Security, or by `API_MINIMUM_TLS_VERSION` and
  `ADMIN_MINIMUM_TLS_VERSION` in the config file; inference nodes refuse
  anything below TLS 1.3 themselves, so the setting never weakens their connections.

## R9. Joining with a join token

- An inference node joins only with a join token the control plane created; there is no
  approval prompt.
- A join token is cryptographically random (256 bits), works once, expires 15 minutes
  after it was created, and is stored only as its SHA-256.
- Each opening of the Add Inference Node dialog creates a new token.
- A removed inference node can never reconnect with its old token or certificate; a new
  join token is required, and with one an operator can add back a node removed by
  mistake. The node comes back under its old id only by proving it holds that node's
  private key; a join token alone never takes over a removed node's id.
- Removed inference nodes stay visible in the UI (Servers, page menu, List removed nodes).
- The one-line install of a control plane and an inference node on one machine joins
  the node automatically, without the dialog.

## R10. Certificates

- The root certificate is created in the `init` step, beside the database migrations.
- A private key is made where it is used and never leaves that component.
- An inference node gets its certificate by joining, on the inference port.
  Control-plane components hold no certificate of their own, except the two that end
  TLS: the edge proxy (the outer TLS) and the inference node transport endpoint (the
  inner TLS, `urn:onprem-ai:inference-node-transport-endpoint`), both written by the
  certificate writer.
- Certificate delivery never blocks startup and never waits on a polling loop: a
  certificate comes in the answer to its request, and a component serves what needs no
  certificate meanwhile.

## R11. Names

- The control plane is reached by its address (an IP address or a DNS name) and by
  nothing else: no connection uses a fixed or invented server name, and every
  certificate a client checks names the address the client dialled.
- One certificate per address serves both API clients and inference nodes on the
  inference port: the operator's own (uploaded or provisioned), shared by every machine
  and so required to name every machine's address that was set by hand, or the built-in
  one from the control plane's root, which each machine issues for its own addresses
  and every name the operator adds under Configuration, Security, Certificates, Edit
  names.

## R12. Shared SNI-passthrough router

- Several control planes may share one public address behind a router that forwards
  each connection, still encrypted, by its TLS server name to the control plane that
  name belongs to. The router never decrypts; each control plane's edge proxy does
  (R5). Behind such a router every control plane is reached by its DNS name.
- One setting per port in the config file, both empty by default, names the router:
  `API_TRUSTED_PROXY_ADDRESSES` for the inference port and a separate port for inference
  nodes, and `ADMIN_TRUSTED_PROXY_ADDRESSES` for the control plane port (IP addresses or CIDR
  ranges). Set, every connection on that port must open with a PROXY protocol header (so
  it must arrive through the router), and the original client address in that header is
  believed only from the listed addresses; the control plane and the API gateway then
  see the real client address. Empty, that port takes no PROXY protocol header and the
  client address is the connection's. The ports stay the same either way.
- One setting per port, because a router may front one port and not the other (the
  inference API public behind it, the admin UI reached directly). A port cannot take the
  header from some connections and not from others: nginx expects it on every connection
  of a listener or on none.
- Only IP addresses and CIDR ranges are accepted; there is no keyword for "any".
  `0.0.0.0/0,::/0` trusts every address, which lets any machine that reaches that
  port directly claim any client address; it is safe only when nothing but the router
  can reach that port.

## Where each requirement stands

- **Built on the control plane:** the ports (R2; `API_HTTPS_PORT`, `ADMIN_HTTPS_PORT` and
  the optional `NODE_CONNECT_HTTPS_PORT`, settings of
  `/etc/onprem-ai/control-plane/config.env`, and the render gate refuses any other
  published port), TLS termination and routing by path on
  the inference port, the inference node transport endpoint and its certificate check
  (R2, R5), the shared-router switch (R12), one site per port (R3, asserted by
  `dev/gates.sh control-plane-edge` and the frontend's `edgeRouting.test.ts`), TLS 1.3
  with X25519MLKEM768 at the edge and each port's minimum TLS version (R8), and
  certificates naming every IP address of the machine (R1): the
  `machine-address-detector` service detects the machine's addresses at runtime, on the
  machine, and writes them to the `machine-addresses` volume, and the certificate writer
  (`control_plane/edge_certificate_writer.py`) issues the edge's certificates for them
  and follows them when they change; DNS names stay optional (R1): an administrator adds
  one, or a virtual IP, under Configuration → Security → Certificates, Edit names. Each
  machine's address and port for inference nodes are its own settings
  (`NODE_CONNECT_ADDRESS`, `NODE_CONNECT_HTTPS_PORT`), and each machine announces its own
  in the topology (R6); the
  install command names every machine's address, the port only when it is not 443, an
  IPv6 address bracketed. A changed address or port is announced beside the previous one,
  both addresses are in that machine's certificates and both ports are open, until every
  inference node that is not
  removed reports it reaches the new one; with no inference node registered the previous
  one is retired at once ([`control-plane-address.md`](control-plane-address.md)). The
  edge is `planes/control/frontend/edge/nginx.conf`, the same in development and
  production (R7). The control plane's own outbound connections take the forward proxy
  that the settings `HTTPS_PROXY` and `NO_PROXY` of
  `/etc/onprem-ai/control-plane/config.env` name. Every install, start and
  `onprem-ai-ctl config apply` writes them into the generated `config.generated.env`. The
  compose file passes them to every service that connects outside the machine (the control
  plane, the API gateway, the catalog git server, Alertmanager, the update-sidecar, every
  update-job container; `x-outbound-proxy-environment` in
  `planes/control/deploy/compose.template.yaml`), and `onprem-ai-ctl` takes them for its
  own downloads: an install from `config.env`, an update from the settings in effect. The
  control-plane backend's outbound HTTP clients build through one factory
  (`control_plane/outbound_http.py`): `external_http_client` takes the proxy for
  destinations outside the machine, `internal_service_http_client` ignores it
  (`trust_env=False`) for the stack's own services, which `NO_PROXY` always lists beside
  the operator's exceptions, so internal traffic never takes the proxy. A new proxy is
  tested by one request to the software release URL before the install saves it, with
  the machine's own trust store and the operator's certificate authorities from
  `trusted-certificate-authorities/` trusted in addition to the public roots (every
  control-plane container trusts the same set through the shared bundle
  `trusted-certificate-authorities-bundle-writer` publishes at each start, which the
  images' `SSL_CERT_FILE` names); the proxy's password is redacted in every output and
  error report. The Configuration page's Outbound proxy card and `onprem-ai-ctl doctor`
  show the saved settings and check the connections through them. Container image pulls
  go through the container engine, whose own proxy settings apply; both planes compare
  them with the platform's before a first install downloads its images
  (`planes/inference/container-admission-control/enginesetup`).
- **Built on the inference node:** every connection (joining, management stream, file
  transfer, leaving, inference API tunnel, metrics writes) dials the control-plane machine
  the management stream is connected to, on its inference port, sending that machine's
  host name as SNI (none for an IP), and moves with it (R6; `internal/controlplanemachine`,
  `cmd/onprem-ai-node/tunnel_wiring.go`); the addresses the operator gives are a
  comma-separated list of `host[:port]`, port 443 by default, IPv6 bracketed
  (`internal/controlplaneaddress`), each checked against the pinned root before the
  join (`cmd/onprem-ai-node/control_plane_address_check.go`); every connection
  is the inference node transport (`internal/grpctransport` over `contracts/transport/go`),
  vmagent's metrics writes included, through the lifecycle manager's loopback relay
  (`internal/telemetry`); both long-lived streams send the 3-second heartbeat (R5). Every
  outbound connection takes the forward proxy the node's configuration file names (R4;
  `HTTPS_PROXY` or `https_proxy`, `NO_PROXY` or `no_proxy`, read by Go's own rules, so
  loopback addresses never take it; `internal/outboundproxy`). A first install saves the
  shell's variables there; from then on the file alone counts, for the service and every
  command. The transport dials
  through an HTTP CONNECT tunnel of the node's own dialer, with both TLS layers inside
  it; the HTTP downloads (software updates, model weights through signed URLs, the
  license server's address check) configure their transports with it. A proxy that
  inspects TLS carries the connections; one that answers inside the inner TLS is
  refused and named, with the exemption to make; an unreachable proxy and a proxy
  refusing the tunnel name the proxy (its credentials redacted), its answer and the next
  step. `onprem-ai-node doctor` reports the
  proxy and checks the control plane through it. Model images are pulled by Docker,
  whose own proxy settings apply.

## Later goals (decided, not scheduled)

- Each inference node holds an inference API tunnel to every API gateway it can reach.
- One stable entry point for inference API clients that survives losing an API gateway.
