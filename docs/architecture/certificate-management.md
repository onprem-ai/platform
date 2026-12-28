# Certificate management

How every connection between the planes is encrypted, how each party proves who it is,
where the private keys live, and how certificates are made, delivered, renewed and
revoked, and which certificate authorities the control plane's own outbound connections
trust. This document is the map; the code that holds each rule is named beside it. The
operator's view is the guide
`docs/guides/installation/inference-node-installation.md`.

## Rules

- **The control plane is its own certificate authority.** One root certificate per
  deployment issues every certificate the stack uses. No public CA, no ACME, no
  trust-on-first-use.
- **A private key is made where it is used and never leaves.** An inference node makes
  its own key and sends only a certificate signing request. The root's key is the one
  key the control plane holds, and it is stored encrypted.
- **Every connection between the planes is TLS 1.3, twice.** The outer TLS goes to the
  edge proxy, which proves itself with the certificate for the address the node
  dialled. Inside it, end to end, the inner TLS goes to the inference node transport
  endpoint (`inference-node-transport.md`): the inference node proves who it is with its
  inference node certificate from the root, and the endpoint with its own certificate
  from the root. There is no plaintext mode and no fallback. The endpoint hands each
  call to the service on the machine's internal network (`network-requirements.md`, R2,
  R5).
- **Server identity is the address.** The certificate a control-plane machine presents
  on the inference port names the address the client dialled (an IP SAN or a DNS SAN),
  one certificate per address for inference nodes and API clients alike. An inference
  node accepts it when it chains to the system trust store or to the control plane's
  own root, pinned by the install command's `--control-plane-root-certificate-sha256`. Inside, the node accepts the
  transport endpoint's certificate only from the control plane's own roots (the trust
  bundle, or while joining the pinned root), never the system trust store, so a proxy
  that inspects TLS with an authority the machine trusts cannot read the inner
  connection.
- **One mechanism for every inference node.** Joining with a single-use join token,
  renewing with the current certificate, revoking on removal. Control-plane components
  hold no certificate of their own, except the two that end TLS: the edge proxy and the
  inference node transport endpoint.
- **The certificate names the party.** A connection is bound to the identity in its
  certificate, never to the identity a message claims.
- **Nothing waits on a loop.** A certificate is issued in the answer to the request
  that asked for it. A party that cannot reach the control plane keeps serving with the
  certificate it has and retries in the background.

## The parties and their certificates

| Party | Certificate | Key made by | Key kept in | Used for |
|---|---|---|---|---|
| Control plane | Root certificate, 10 years | `init` step | PostgreSQL, encrypted | Signing every other certificate |
| Edge proxy, each control-plane machine | Two server certificates (`edge-inference-api`, `edge-control-plane`), 90 days | Certificate writer | PostgreSQL, encrypted; written 0600 into the `edge-certificates` volume | The outer TLS of everything on the inference port 443 (the inference API and every inference node connection), the control plane port 3443 |
| Inference node transport endpoint | One server certificate (`inference-node-transport-endpoint`), naming only `urn:onprem-ai:inference-node-transport-endpoint`, 90 days | Certificate writer | PostgreSQL, encrypted; written 0600 into the `edge-certificates` volume | The inner TLS of every inference node connection |
| Operator (uploaded) or installer (provisioned) | The certificate on `edge-inference-api` and `edge-control-plane`, when chosen; its own lifetime | The operator's certificate authority | PostgreSQL, encrypted; written 0600 into `edge-certificates` | Instead of the edge's own for those two, for browsers, API clients and inference nodes alike |
| Inference node | Inference node certificate, 30 days (1 to 365, Configuration page) | Inference node | Its data directory, 0600 | Every connection it opens |

One name per concept, the same in code, contracts, columns, UI and documents:

| Concept | Name | UI wording |
|---|---|---|
| The control plane's own signing certificate and key | root certificate | Root CA |
| A certificate an endpoint of the control plane presents | server certificate | certificate for *address* |
| A certificate an inference node presents | inference node certificate | node certificate |
| A certificate and key the operator uploads | uploaded certificate | Uploaded |
| A certificate and key the installer hands over from files on the machine | provisioned certificate | Installer files |
| The set of root certificates a verifier accepts | trust bundle | (not shown) |
| The single-use secret in the install command | join token | (part of the install command) |

**Why these choices.**

- **One tier.** A root key kept offline with an online intermediate is stronger, but it
  needs an operator ceremony an appliance install cannot ask for. The mitigations are
  short leaf lifetimes, rotation from the UI, and a root key that never leaves the
  database unencrypted.
- **No ACME.** Most on-premises deployments have no publicly resolvable name. A public
  certificate reaches the stack as an uploaded or provisioned certificate instead.
- **ECDSA P-256.** Supported everywhere, browsers included. Post-quantum signatures
  (ML-DSA) are not supported by Go's TLS, gRPC or browsers; adopting them later is a
  root rotation, not a redesign.
- **Lifetimes.** A server certificate lives 90 days: renewal costs nothing here, a short
  lifetime keeps a leaked server key useful only briefly, and it stays well inside the
  398 days browsers allow publicly trusted certificates, so nothing depends on how a
  browser treats a root installed by hand. An inference node certificate's lifetime
  (default 30 days) bounds how long a revoked certificate stays usable where a
  revocation check is missed; a longer one tolerates a longer outage of the node's
  connection to the control plane. A change applies to certificates issued or renewed
  after it.
- **nginx as the edge proxy.** It also serves the built UI, so the stack has one proxy.
  It loads certificates per handshake through variable certificate paths; the trust
  bundle and the revoked serials need a reload, which its entrypoint runs when the
  certificate writer signals a change. Envoy's dynamic secret API would save that
  signal at the price of a second proxy technology, and Caddy's certificate automation
  is ACME, which the stack does not use.

## Connections

Each control-plane machine publishes its ports through its edge proxy, nginx
(`planes/control/frontend/edge/nginx.conf`), and nothing else
(`network-requirements.md`, R2). The edge proxy decrypts the outer TLS of every
connection and asks for no client certificate. On the inference port it passes every
inference node connection, a WebSocket upgrade at `/inference-node/v1/connect/<connection>`,
to the inference node transport endpoint, which runs the inner TLS and forwards each call
to the internal listener in brackets, over plain HTTP/2 on the compose network only. On a
machine with a port of its own for inference nodes (`NODE_CONNECT_HTTPS_PORT`), that port
does the same with the same certificate, and carries no inference API.

| Connection | Port | Server side | Client proves itself with | Server proves itself with |
|---|---|---|---|---|
| Inference node, joining | 443 | Control-plane backend instance (8453) | Join token (no certificate yet) | Outer: `edge-inference-api`, naming the dialled address, chain to the system trust store or the pinned root. Inner: the endpoint's certificate, chain to the pinned root |
| Inference node, management stream, file transfer, leaving | 443 | Control-plane backend instance (8451) | Inference node certificate, inner TLS | Outer as above; inner: the endpoint's certificate, chain to the trust bundle |
| Inference node, model traffic (inference API tunnel) | 443 | API gateway (8452) for the tunnel's messages; the node serves the requests | Inference node certificate, inner TLS | As above |
| Inference node, metrics writes (vmagent, through the lifecycle manager) | 443 | VictoriaMetrics (8428, `/api/v1/write`) | Inference node certificate, inner TLS, revoked serials refused by the endpoint | As above |
| API client, the inference API | 443 | API gateway (8450) | API gateway key (in the request) | `edge-inference-api` |
| Browser, the UI, the control plane's API, MCP | 3443 | Control plane (8437) | Session or API key | `edge-control-plane` |

The inference node sends the host name it dialled as its outer TLS server name, and
none for an IP address. The transport endpoint requires an inference node certificate on
every connection but joining and checks that it chains to the trust bundle; it forwards
the verified certificate in the `X-Inference-Node-Certificate` header (URL-escaped PEM
of the leaf) and the node's address in `X-Forwarded-For`, and sets both itself on every
call, so a value a node sends never reaches a service. The control-plane backend
instance and the API gateway read the identity from that header, check the certificate
against `issued_certificates` (issued by this control plane, not revoked, its node not
removed), and refuse a request without it (`INFERENCE_NODE_CERTIFICATE_MISSING`). The
services' ports are published by nothing, so only the endpoint reaches them, and the
header is believed on the same ground `X-Forwarded-For` is.

Revocation of an inference node certificate on the gRPC paths is the services' check,
so a removed node receives the refusal that names its next step
(`INFERENCE_NODE_REMOVED`). VictoriaMetrics checks nothing, so on the metrics connection
the transport endpoint itself refuses a certificate whose serial is in
`revoked-inference-node-serials.map` (written by the certificate writer: every revoked,
unexpired inference node certificate of every trusted root).

Traffic between control-plane containers on the compose network (PostgreSQL, Redis,
object storage, VictoriaMetrics queries, the hops behind the edge proxy and the
transport endpoint) is not encrypted: it never leaves the machine.

**The edge proxy in development.** The development stack (`planes/control/compose.yaml`)
runs the same edge proxy on the production edge's pinned nginx image, with the files
mounted instead of baked in, and serves the control plane on the same ports, so
development exercises the same routing, headers, limits and TLS. `edge/nginx.conf` is
the routing every deployment shares; the one part that differs is how the control plane
port's `location /` answers: `control-plane-ui.production.conf` serves the built files,
`control-plane-ui.development.conf` passes to the Vite dev server with the WebSocket
upgrade, so hot module replacement keeps working. The gate
`dev/gates.sh control-plane-edge` asserts that both include the same routing file.

**The edge proxy's certificates** (`control_plane/edge_certificate_writer.py`) name
every IP address and the hostname of the machine, the machine's own control-plane
address for inference nodes in effect, and every address the machine still announces to
inference nodes: during an address change the previous address stays named until every
inference node that is not removed reaches the new one and it is retired
([`control-plane-address.md`](control-plane-address.md)). The machine's addresses are detected at runtime, on the machine, by
the `machine-address-detector` service, the one service with the machine's network
(a process in a container on a bridge network cannot see them), and written to the
`machine-addresses` volume; the certificates follow them when they change. The
inference port's certificate also names the hosts of the API URLs (the API address and
the LAN addresses); both name the **additional certificate names** (below), `localhost` and
`127.0.0.1`. Never the process's own hostname: in a container
it is the container's id, new at every start, so a certificate naming it would be
replaced at every restart; a test fails when any stored certificate name is the test
process's hostname. Each machine's certificates name its own addresses under the shared
endpoint names; the writer looks up the one naming exactly its names, so two machines
never take each other's.

**The operator's own certificate.** Each of the two surfaces, the inference port
(`edge-inference-api`) and the control plane port (`edge-control-plane`), has a
**certificate source**: `issued` (Built-in, the edge's own from our root), `uploaded`,
or `provisioned` (Installer files). See "Uploaded and provisioned certificates" below.
Inference nodes connect to the inference port's certificate whatever its source: one
from a public certificate authority chains to their system trust store, the Built-in
one to the root they pinned. Either way it must name the addresses in the node's install
command. An uploaded or provisioned certificate is shared by every machine, so it must
name every machine's address that someone set by hand.

**Additional certificate names** (`control_plane_settings.additional_certificate_names`,
a text array, empty by default): DNS names and IP addresses an administrator adds under
Configuration → Security → Certificates, Edit names (`POST /api/certificates/set-additional-names`,
audited `certificate.set-additional-names`) for a DNS name or a virtual IP the machines'
own addresses do not include. Each entry must be a DNS name or an IP address; they are
normalized (lowercase, IP addresses compressed), deduplicated and at most 32, and a
refusal names each rejected entry. They go on `edge-control-plane` and
`edge-inference-api`, reissued at the certificate writer's next pass. The change needs
an administrator but no password confirmation, from a browser or a control plane API
key: like changing a machine's control-plane address for inference nodes, it reissues
certificates from this control plane's own root and changes no key, no root and no
certificate source. An uploaded or provisioned certificate is not changed; it must name
them itself.

**One valid certificate per party.** Issuing an edge certificate revokes, in the same
transaction, the certificate this machine's edge presented before (the one in its own
`edge-certificates` volume, then the one each pass delivered) and any naming exactly
the same names (`certificate_authority.revoke_replaced_server_certificates`). A
certificate with another set of names on the same endpoint is another control-plane
machine's and is never revoked. A machine that lost its volume while its addresses
changed leaves its previous certificate valid until it expires.

An inference node's renewal does not revoke the certificate it renews: the node presents
it until the new one is stored, and a lost answer must not strand the node.

Revoking a server certificate cuts no connection: no client reads a revocation list for
server certificates. The record is what the revocation is for: `issued_certificates`
and the Certificates card show one certificate per party.

**The record, through the API.** `GET /api/certificates/list` answers the card: its
`issued_certificates` hold the newest valid certificate per endpoint (and set of names)
and per inference node. With `include_revoked=true` they hold every row of
`issued_certificates`, revoked and expired ones too, newest first; every row carries its
`issued_certificate_id`, `serial_number` (hex), `issued_at`, `not_valid_before`,
`not_valid_after`, `revoked_at` (null when not revoked) and its `state` (`valid`,
`expiring`, `expired`, `revoked`). The card's **History** button, in the Issued
certificates header, opens the same list in a dialog.

**The card's state.** A certificate the control plane or an inference node renews
itself (source `issued`) is `expiring` once past two-thirds of its lifetime and not
renewed (`needs_renewal`): its lifetime may be shorter than 30 days. The root, an
uploaded and a provisioned certificate, which need an operator, are `expiring` within 30
days of expiry, when the expiry alerts start.

## Several control-plane machines

The control plane runs on one or many machines, each with its own edge proxy, its own
ports and its own certificates naming its own addresses: each machine has its own
control-plane address for inference nodes (`NODE_CONNECT_ADDRESS` in its config file, or
its detected LAN address) on its own port, and its certificates name that address and the addresses it
still announces during a change, never another machine's. There is no virtual IP: the
topology an inference node receives lists every machine's address with its inference
port (`ControlPlaneEndpoint`, `control_plane_endpoints` rows, each machine writing only
its own), and the inference node moves every connection (management stream, joining,
inference API tunnel, metrics) to the machine it is connected to, sending that machine's
host name as its outer TLS server name. Every machine's transport endpoint certificate
names the same URI, so the inner TLS needs no address. An operator's uploaded or
provisioned certificate is the one exception to "its own certificates": it is shared by
every machine, so it must name every machine's address that someone set by hand. Several
control planes may share one public address behind a router that forwards connections
still encrypted by their server name (`network-requirements.md`, R12). An operator may
add a virtual IP or a load balancer as one more address; nothing needs one.

The install command names every machine's address and pins this control plane's root.
Before joining, the inference node checks each address against that root and refuses an
address whose certificate is issued by a root the address presents itself that is not this
control plane's. The root's name decides the words, never the trust: a root named like a
control plane's (`onprem.ai control plane root <date>`) is another control plane
(`control-plane-address-of-another-control-plane`, "`<address>` belongs to a different
control plane"); any other is another server with its own certificate authority
(`control-plane-address-not-this-control-plane`, "`<address>` is not this control
plane", naming the root). A running inference node reports such a certificate in the
same words, never as a generic TLS failure.

## Encryption

| What | Choice |
|---|---|
| Protocol | TLS 1.3 between the planes, on both the outer and the inner TLS. For other clients, each port's minimum is TLS 1.2 (default) or TLS 1.3 only |
| Key exchange | X25519MLKEM768 (hybrid post-quantum), falling back to X25519 |
| Ciphers | The fixed TLS 1.3 set: AES-256-GCM, AES-128-GCM, ChaCha20-Poly1305; for TLS 1.2, ECDHE with AES-GCM or ChaCha20-Poly1305 only |
| Certificate keys | ECDSA P-256 |

X25519MLKEM768 is the default of Go's TLS and of the BoringSSL that `grpcio` ships. The
edge proxy sets `ssl_ecdh_curve X25519MLKEM768:X25519:prime256v1` on an nginx image
built with OpenSSL 3.5 (`nginx:1.30.7-alpine`, pinned by digest in
`planes/control/frontend/Dockerfile` and the dev compose file).

Each port's lowest TLS version is an operator choice (Configuration, Security,
Certificates, Minimum TLS version; `control_plane_settings`), or the deployment's when
`API_MINIMUM_TLS_VERSION` or `ADMIN_MINIMUM_TLS_VERSION` is set in `config.env`, which
the page then shows read-only. The default is TLS 1.2 (Mozilla's intermediate profile
without DHE): reverse proxies, older SDKs and corporate middleboxes that cannot speak
TLS 1.3 connect, while every client that can still negotiates TLS 1.3 with the hybrid
key exchange, and TLS 1.3's downgrade protection keeps it there. The certificate writer
renders it into `edge-tls-policy-inference-port.conf` and
`edge-tls-policy-control-plane-port.conf` beside the certificates
(`control_plane/edge_tls_policy.py`), and the edge reloads on `certificates.ready`. The
gate `dev/gates.sh control-plane-edge` checks the image's OpenSSL, that the hybrid key
exchange is negotiated, that TLS 1.2 is accepted with a forward-secret AEAD suite and
refused with a CBC one by default, and that TLS 1.3 only refuses TLS 1.2 on its port
alone. Inference nodes (Go) refuse anything below TLS 1.3 on the outer TLS, whatever the
edge allows; the inner TLS is TLS 1.3 only on both sides, with X25519MLKEM768 first. The
listeners behind the transport endpoint (8451, 8452, 8453) speak plain HTTP/2 on the
compose network and are published by nothing.

Leaf certificates assert only digital signature as key usage, carry a subject key
identifier, and never outlive their root.

## Uploaded and provisioned certificates

`control_plane/public_certificates.py`; the card's routes in `control_plane/certificates_api.py`.

- **Validation**, for an upload, an import of the installer's files, and a hand-back,
  each refusal an expected error naming the fix: the key matches the leaf (ECDSA P-256
  or P-384, or RSA of 2048 bits or more, no passphrase), the leaf is a server
  certificate, the chain is complete and in order (each certificate signed by the next;
  the last a root, or signed by a public root the image's `ca-certificates` holds), the
  leaf is valid now and for at least 7 more days, and its names cover every
  control-plane machine's `NODE_CONNECT_ADDRESS`, for the inference API every machine's
  `API_ADDRESS`, for the admin surface every machine's `ADMIN_ADDRESS`, and for an
  upload the address the request reached the control plane on (an IP address only by an
  IP SAN, R1). Loopback and `.invalid` names never count. A machine's detected LAN
  address is not required: a certificate that does not name it is accepted with a
  warning naming the machine, because inference nodes cannot connect to that machine
  through it. This machine's addresses (detected by the `machine-address-detector`
  service) that the certificate does not name are named in the answer and on the card,
  not refused: `hostname -I` on a Docker host lists the container bridges, which no
  certificate authority signs.
- **Storage**: an `issued_certificates` row with `source` `uploaded` or `provisioned`,
  the endpoint it serves, the chain the operator gave, and the key AES-GCM encrypted
  under the configuration encryption key bound to the row's id, as a server
  certificate's. Its serial is its own CA's: serials are unique among `issued` rows only.
- **The source** is that row: at most one unrevoked uploaded or provisioned row per
  endpoint (a unique partial index), and none means Built-in. `revoked_at` on these
  rows is when the certificate was taken out of service (another source chosen, or a
  newer one stored). The certificate writer keeps issuing the Built-in certificate
  beside it, so switching back is immediate, and writes the chosen one into
  `edge-certificates` under the endpoint's file names.
- **Uploading** (`POST /api/certificates/upload`) and **choosing a source**
  (`POST /api/certificates/set-source`) are an administrator's, audited
  (`certificate.upload`, `certificate.set-source`). A browser session confirms with the
  administrator's password, or, for an account without one (single sign-on), a sign-in
  within the last 10 minutes (`auth.confirm_own_identity`). An upload is also
  accepted from an administrator's control plane API key (a provisioner that renews
  through the API); choosing a source and rotating the root are browser only.
- **Provisioned**: `onprem-ai-ctl install`, and `config apply` or a start when the paths
  changed, read the settings `TLS_CERTIFICATE_FILE` and `TLS_PRIVATE_KEY_FILE` (paths
  only) from `/etc/onprem-ai/control-plane/config.env` and copies the files into
  `<install directory>/tls/` (`certificate.pem`, `private-key.pem`, uid 1000, 0400,
  directory 0700) beside `source-paths.env`, the two paths it was given, and runs
  `python -m control_plane.edge_certificate_writer check-provisioned` before the stack
  starts: a refused certificate stops the install with the reason, and `config apply`
  puts the previous files back. The directory is mounted read-only into the certificate
  writer and the control-plane backend. The writer reads it at every pass (30 seconds)
  and stores a certificate whose fingerprint differs from the one last read, validated
  as an upload: in use when Installer files is the source or no source was ever chosen,
  otherwise stored already out of service, which the card shows as "changed and not in
  use". A refused renewal leaves the last valid certificate in service and is logged
  with the reason. Choosing Installer files reads and validates the current files at
  once and uses them for both surfaces. The paths in `source-paths.env` stay on the
  machine; PostgreSQL holds what was read.
- **Why the settings carry paths and the directory is mounted.** A key in an
  environment variable shows up in `docker inspect` and process listings, so the
  settings name files, never PEM content. The directory, not each file, is mounted:
  renewal tools replace a file by renaming a new one over it, which a single-file bind
  mount does not see. A provisioner that renews on the machine writes into
  `<install directory>/tls/` directly, with that owner and mode.
- **Why the card shows the paths read-only.** The control plane runs in containers and
  reads only what is mounted into them; a path typed in the browser names a file no
  container can see until the stack is recreated as root. Making any typed path
  readable would mean mounting the machine's filesystem, so an administrator account,
  or a stolen session of one, could read any file on the machine through a form field.
  And a path is a fact about one machine, while the settings row holds facts every
  control-plane backend instance shares.

## Rotating the root certificate

`certificate_authority.rotate_root`, `POST /api/certificates/rotate-root` (administrator,
password confirmation, audited `certificate.rotate-root`).

1. A new root is made `active`; the previous one becomes `retiring`. The trust bundle
   (`trusted_roots`, newest first) carries both, in every inference node's desired state
   (the route announces a desired state change for every inference node), in the
   services' certificate checks, and in the transport endpoint's certificate check. A
   second rotation is refused while one is in progress.
2. Inference node certificates are issued from the new root at once. An inference node
   renews immediately when its trust bundle's newest root did not sign its certificate.
3. **Server certificates follow once every inference node trusts the new root.**
   `server_issuing_root` is the root server certificates come from and join commands
   pin: the retiring root while any inference node still holds a valid certificate from
   it and none from the new one (`inference_nodes_waiting_for_new_root`), the active
   root otherwise. The edge's two Built-in certificates and the transport endpoint's
   issue from it, and each reissues when its certificate's root is not that one.
4. **Retirement**: the retiring root is set `retired` once no unrevoked, unexpired
   certificate it issued is still needed (an inference node's with none from the new
   root, an endpoint's with none from the new root:
   `certificates_still_needing_retiring_root`, `retire_root_when_superseded`). It then
   leaves the trust bundle.

The card's **Rotation progress** says how far it is, from the same records ("1 of 2
inference nodes use the new root. gpu-07 has been offline since ..."). An inference
node offline for the whole rotation cannot verify the new certificates when it returns
and needs a new install command; the confirmation dialog says so.

## Expiry alerts

The root and an uploaded or provisioned certificate in use are the certificates the
control plane cannot renew itself. Each is one sample of
`onprem_ai_control_plane_certificate_not_valid_after_seconds` per minute
(`control_plane/certificate_expiry_series.py`, in the push that carries the inference
node liveness series), and `planes/control/alert-rules/certificates.yaml` warns 30 days
and pages 7 days before each expires, naming where the fix is.

## Initialization

When the control plane is installed or started:

1. The `init` container (`python -m control_plane.initialize`) applies the database
   migrations.
2. It makes the root certificate if no active one exists: an ECDSA P-256 key, a
   10-year certificate (`pathlen:0`), the key stored as AES-GCM ciphertext under the
   configuration encryption key with its associated data bound to the row's id. A
   unique index on the active root keeps it to one.
3. The `init` container stops; the control-plane backend instances start. They read the
   root and never make one; without one they refuse to start and say to run
   `docker compose up -d` again. Each opens 8451 and 8453 behind the transport endpoint.
4. The certificate writer issues the edge proxy's and the transport endpoint's
   certificates and writes them, the trust bundle and the revoked inference node serials
   into `edge-certificates`; the edge proxy and the transport endpoint serve them.
5. The API gateway starts, serves its HTTP API (8450) and opens 8452 behind the
   transport endpoint. It holds no certificate.

## Joining

**An inference node** joins with the install command from Servers, Add Inference Node:

1. The dialog makes a join token: 32 random bytes, single use, valid for 15 minutes,
   only its SHA-256 stored (`inference_node_join_tokens`), shown once and never logged
   or written into an error report. Each opening of the dialog makes a new one and
   cancels none: two operators adding two machines at once never break each other's
   commands, and an unused token expires. One token adds one inference node.
2. The node makes its key on the machine.
3. It connects to the install command's address on the inference port (the enrollment
   connection, to 8453 behind the transport endpoint) and checks, before it sends
   anything, that the edge's certificate names that address and chains to the system
   trust store or to a root whose SHA-256 equals the install command's
   `--control-plane-root-certificate-sha256`,
   and that the transport endpoint's certificate inside chains to that pinned root. A failure is shown with the address,
   the names the certificate carries and the next step: the control plane's certificate
   must name the address in the install command (Configuration, Security,
   Certificates, Edit names).
4. It sends the token and its signing request (`EnrollInferenceNode`).
5. The control plane checks the token (exists, unused, unexpired, meant for an inference
   node), marks it used, and answers with the node's certificate and the trust bundle.
6. From then on the node uses its certificate on every connection.

`onprem-ai-node install` joins before it downloads anything, so a slow download never
outlasts the token. The one-line install of a control plane and an inference node on one
machine gets its token from the `init` step's local command
(`python -m control_plane.join_token_local`), handed to the node in a 0600 file.

**Accepted risk: the join token on the command line.** The install command carries the
token as an argument, so on the machine it is visible in the process list while the
command runs, in sudo's log and in the shell history. We keep the one-line command
deliberately: a token works once, expires after 15 minutes, is useless without the root
fingerprint the same command pins, and is spent by the install that uses it. Teleport
(`--token`), Kubernetes (`kubeadm join --token`) and Tailscale (`--authkey`) make the
same trade-off. The bootstrap never prints the token and hands it to the binary in a
0600 file the binary deletes after reading.

A join token is made for an inference node; one made for another purpose is refused:
`join-token-wrong-purpose`.

## Identity on a connection

- An inference node certificate names its node in a URI SAN,
  `urn:onprem-ai:inference-node:<inference_node_id>`.
- The control plane and the API gateway accept a certificate only if they issued it and
  have not revoked it (`issued_certificates`), and bind the connection to the node it
  names. A `NodeHello` that claims another node is refused, with one exception: after
  an operator confirmed a hardware-fingerprint identity adoption, the node may present
  its old id once and must renew at once for a certificate naming it.
- Refusals carry a typed reason the node acts on, a `google.rpc.ErrorInfo` in the
  status details, and an operator message with no code in it
  (`contracts/management.md`, "Refusals", has the model and the full table):
  `INFERENCE_NODE_REMOVED`, `INFERENCE_NODE_CERTIFICATE_MISSING`,
  `INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED`, `INFERENCE_NODE_IDENTITY_MISMATCH`, and
  for joining `JOIN_TOKEN_UNKNOWN`, `JOIN_TOKEN_EXPIRED`, `JOIN_TOKEN_USED`,
  `JOIN_TOKEN_WRONG_PURPOSE`, `PREVIOUS_INFERENCE_NODE_NOT_REMOVED`,
  `PREVIOUS_INFERENCE_NODE_PROOF_INVALID`, `CERTIFICATE_SIGNING_REQUEST_INVALID`. No
  client reads meaning from the message.
- Authorization on the inference API tunnel is continuous: after every once-a-second
  refresh the API gateway checks each open tunnel again and ends one whose certificate
  was revoked or expired or whose node was removed. A route a node announces is
  accepted only when it names a replica the control plane wants on that node, with that
  inference service and routing model id (`inference-gateway-route-not-desired`
  otherwise).

## Runtime

**Renewal.** Every party renews at two-thirds of its certificate's lifetime with a new
key, authenticated by its current certificate, never by a token:

- an inference node over its management stream (`InferenceNodeCertificateRenewal`); it
  also renews when the trust bundle brings a root that did not sign its certificate, and
  after an identity adoption;
- the certificate writer renews the edge proxy's and the transport endpoint's
  certificates itself, and reissues them
  when the machine's addresses, the control-plane addresses this machine itself announces
  to inference nodes or the additional certificate names change, or a root rotation moved server certificates to
  the new root; the edge reloads within 30 seconds without a restart.

A party that cannot reach the control plane keeps its certificate and retries.

**The trust bundle** reaches every inference node in its desired state
(`ConnectionSpec.trust_bundle_pem`), so a root rotation reaches nodes the way every other
change does.

**Removal.** Removing an inference node (Servers, Remove, or `onprem-ai-node uninstall`
calling `LeaveInferenceNode`) sets it to `removed`, ends its sessions and revokes its
certificates in one transaction. Its next connection is refused with the reason
`INFERENCE_NODE_REMOVED`, and the node stops retrying. A node can remove only itself:
`LeaveInferenceNode` carries no id, the caller's certificate names the node. Leaving is
audited as the Remove action is (`inference-node.set-administrative-state`, trigger
`grpc`, `requested_by: "inference node uninstall"`), and a node already removed gets
success, so an interrupted uninstall can run again. One transition function
(`transition_inference_node_administrative_state`) serves the Remove action, leaving,
the rejoin of a removed node and identity adoption, so revocation and the end of the
sessions happen the same way on every path.

**Adding back.** A removed node comes back only with a new join token, run on the
machine with `onprem-ai-node connect`, and only by proving it holds the removed node's
private key:

- A machine that still holds its identity (its key and certificate in
  `<data directory>/node-identity/`, which `onprem-ai-node remove-data` and `--remove-data` keep unless
  `--reset-identity`) sends its old id (`previous_inference_node_id`), its last
  certificate (`previous_inference_node_certificate_pem`) and an ECDSA P-256 signature by
  the old key (`previous_inference_node_proof`) over SHA-256 of `"onprem-ai inference
  node rejoin v1"`, the join token's SHA-256 and the new signing request's DER public
  key. The signature is bound to that token and that new key, so it cannot be replayed
  for another join.
- The control plane accepts the old id only when the node exists and is `removed` (its
  row locked until the commit), the certificate is one it issued to exactly that id
  (`issued_certificates`; revoked is fine, it proves past membership), its URI SAN names
  that id, and the signature verifies with the certificate's key over that exact
  message. Then it revokes the old certificates, sets the node `active`, and audits the
  change (`inference-node.set-administrative-state`, `requested_by: "inference node
  connect"`, `proof_method: "previous-key"`). Anything else is refused with
  `previous-inference-node-proof-invalid` (or `previous-inference-node-not-removed`
  for a node that is not removed), and the operator is told to add the machine as a new
  inference node.
- A machine without its identity (its data removed with `--reset-identity`, or uninstalled) joins
  as a new inference node; when the Servers page shows that it matches the removed node's
  hardware (the hardware fingerprint), the operator confirms the match there and the old
  record comes back.

A join token alone never takes over a removed node's id: removed node ids are visible to
every signed-in operator, and the token is not bound to a node.

**Moving a machine to another control plane.** `onprem-ai-node remove-data`, `onprem-ai-node disconnect
--remove-data` and `onprem-ai-node connect --remove-data` remove everything the node holds except, by default,
its identity. Joining another control plane replaces the kept identity with the new
enrollment (`onprem-ai-node connect --remove-data` joins as a new inference node when the identity's trust
bundle does not hold the root the join command pins); `--reset-identity` removes it as
well, so the machine is exactly a freshly installed node that has never joined.

**Errors.** Expected, each naming the next step: a refused upload or installer file, an
expiring uploaded or provisioned certificate, a root fingerprint that does not match
the install command, an unknown, expired, used or wrong-purpose join token, a rejoin
without a valid proof, a removed node reconnecting, a server certificate that does not
name the dialled address, an inference node offline through a rotation. Unexpected,
writing an error report: a stored private key that does not decrypt, a signing failure,
an issued certificate that fails its own verification (`CertificateAuthorityError`).
Private keys, join tokens and signing requests never appear in error text, logs or
error report packages; certificates and fingerprints are public and may.

## The control plane's outbound trust

The control plane's own outbound connections (license, updates, model storage, single
sign-on, git catalogs) trust the public roots, the machine's own trust store, and the
certificate authorities the operator puts into
`/etc/onprem-ai/trusted-certificate-authorities/` (`control-plane-file-layout.md`).
Every control-plane container trusts the same set, through one bundle written at each
start:

- The one-shot compose service `trusted-certificate-authorities-bundle-writer`
  (`python -m control_plane.trusted_certificate_authorities_bundle`, the control plane
  image, no network, read-only) runs at every start of the control plane. It reads the
  image's Alpine roots, the machine's trust store (its folder mounted read-only) and
  the operator's folder through the control plane's one reader
  (`control_plane/trusted_certificate_authorities.py`), and writes `ca-bundle.pem`
  (atomically, through a partial file) and then `ca-bundle.ready` (the start time and
  the SHA-256 fingerprints of the operator certificates it merged) into the volume
  `trusted-certificate-authorities-bundle`. An unusable file is named and skipped; the
  writer fails only when it cannot write a complete bundle, and then no service that
  needs it starts. It reads no database, no Redis and no secret, so the API gateway
  still starts without the control plane.
- Every service built from the backend, API gateway or update-sidecar image mounts the
  volume read-only at `/var/lib/onprem-ai/trusted-certificate-authorities-bundle` and
  waits for the writer (`service_completed_successfully`). The images set
  `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`, `AWS_CA_BUNDLE`,
  `GRPC_DEFAULT_SSL_ROOTS_FILE_PATH`, `GIT_SSL_CAINFO` and `CURL_CA_BUNDLE` as image
  variables at the bundle, so every process in the container, `docker compose exec`
  included, trusts the same authorities. The update job mounts the same volume
  (`planes/inference/container-admission-control/updatejob.go`).
- A folder change takes effect at `sudo onprem-ai-ctl restart`, which runs the writer
  again. A single service restarted alone reads the existing bundle, so containers never
  disagree. The volume holds nothing to back up.
- The control-plane backend still reads the folder itself: for the Certificates card,
  whose `restart_required` compares the folder now with the fingerprints in
  `ca-bundle.ready`, and for the error report each unusable file writes at start (one
  per file and reason, coalesced across starts). The writer writes no report, because
  the database may not be ready when it runs.

We do not merge the trust in an entrypoint script per image: its variables would exist
only in the entrypoint's process tree (a `docker compose exec` would not trust the
folder), the folder rules would exist once per language, and a container restarted alone
would read the folder again while the others kept the trust of their last start.

## Where each fact lives

| Fact | Home |
|---|---|
| Root certificates, their state (`active`, `retiring`, `retired`) and encrypted keys | `certificate_authorities` |
| Every issued certificate, its endpoint or node, its encrypted key (the edge's certificates, uploaded and provisioned ones), its revocation | `issued_certificates` |
| A client-facing surface's certificate source | `issued_certificates`: its one unrevoked `uploaded` or `provisioned` row; none means Built-in |
| The installer's certificate files and the paths they came from | `<install directory>/tls/` on the machine (`source-paths.env`), read-only in the certificate writer and the control plane |
| Join tokens (digest, purpose in `join_token_purpose`, expiry, use) | `inference_node_join_tokens` |
| Inference node certificate lifetime | `control_plane_settings.inference_node_certificate_lifetime_days` |
| Names an administrator adds to the certificates from our root | `control_plane_settings.additional_certificate_names` |
| A node's key and certificate, trust bundle, pinned root | `<data directory>/node-identity/` on the node, kept by `onprem-ai-node remove-data` and `--remove-data` unless `--reset-identity` |
| What the edge proxy and the transport endpoint serve and check: their certificates, the trust bundle, the revoked inference node serials | The `edge-certificates` volume (`trust-bundle.pem`, `revoked-inference-node-serials.map`), written by the certificate writer from PostgreSQL |
| The certificate authorities the control plane's outbound connections trust | The operator's `/etc/onprem-ai/trusted-certificate-authorities/`; merged at each start into the `trusted-certificate-authorities-bundle` volume (`ca-bundle.pem`, `ca-bundle.ready`) |

PostgreSQL is authoritative, and no control-plane backend instance keeps a key on disk.
The API gateway reads it as its own role, `onprem_ai_api_gateway`, which can `SELECT`
exactly the columns the gateway reads and nothing else
(`control_plane/api_gateway_database_role.py`; the `init` step applies the grants on
every run, with the password from the `api_gateway_database_password` secret): it never
receives the database owner's credentials, so a compromised API gateway cannot make a
join token, clear a revocation or switch a removed node back on.
A database backup alone signs nothing: the root's key needs the configuration encryption
key too (`docs/guides/machine-administration/secrets.md`).

## Code

| Concern | Code |
|---|---|
| Root, issuing, revocation, verification | `planes/control/backend/control_plane/certificate_authority.py` |
| Root creation, the API gateway's database role | `planes/control/backend/control_plane/initialize.py`, `control_plane/api_gateway_database_role.py` |
| The listeners behind the transport endpoint, identity from the forwarded certificate | `control_plane/management.py`, `control_plane/inference_node_membership.py` |
| Join tokens, joining, leaving, renewal, refusals | `control_plane/inference_node_membership.py`, `control_plane/join_token_local.py` |
| Removed, active | `control_plane/inference_node_administrative_state.py` |
| The Configuration page's Certificates card: the view, upload, certificate source, root rotation | `control_plane/certificates_api.py`, `planes/control/frontend/src/components/CertificatesCard.vue` |
| Uploaded and provisioned certificates: validation, storage, the source | `control_plane/public_certificates.py` |
| Root rotation and retirement, the root server certificates come from | `control_plane/certificate_authority.py` (`rotate_root`, `server_issuing_root`, `retire_root_when_superseded`) |
| Expiry series and alerts | `control_plane/certificate_expiry_series.py`, `planes/control/alert-rules/certificates.yaml` |
| The installer's certificate files | `planes/control/ctl/internal/controlplane/install.go` (`onprem-ai-ctl install` with the settings `TLS_CERTIFICATE_FILE`, `TLS_PRIVATE_KEY_FILE`) |
| The edge proxy's and the transport endpoint's certificates, trust bundle and revoked inference node serials (from `issued_certificates.revoked_at`), the import of the installer's files | `control_plane/edge_certificate_writer.py` |
| The edge proxy: TLS termination, routing by path, the shared-router switch | `planes/control/frontend/edge/` (`nginx.conf`, the per-environment UI part, the reload on new certificates, the gate `test-edge.sh`) |
| The transport endpoint: the inner TLS, the node certificate check, the forwarded identity header, revoked metrics writes | `planes/control/inference-node-transport-endpoint/`, `contracts/transport/go/` |
| The addresses inference nodes and browsers are given (inference port, control plane port) | `control_plane/control_plane_addresses.py` |
| API gateway: tunnel authentication and route authorization | `planes/control/api-gateway/api_gateway/inference_node_authentication.py`, `api_gateway/tunnel.py` |
| Inference node: key, certificate, joining, the rejoin proof, refusal wording | `planes/inference/lifecycle-manager/internal/nodeidentity/` |
| Inference node: `onprem-ai-node connect`, `disconnect`, `remove-data` and the data removal that keeps the identity | `cmd/onprem-ai-node/cli_membership.go`, `cmd/onprem-ai-node/membership_join.go` |
| Inference node: the transport for every dial, server certificate verification on both TLS layers | `internal/grpctransport/`, `contracts/transport/go/`, `internal/nodeidentity/` |
| Inference node: renewal | `internal/managementstream/certificate_renewal.go` |
| Contract | `contracts/proto/onprem_ai/platform/v1/inference_management.proto` (`InferenceNodeEnrollmentService`: `EnrollInferenceNode`, `LeaveInferenceNode`) |
| The outbound trust: the folder's reader, the shared bundle and its writer | `control_plane/trusted_certificate_authorities.py`, `control_plane/trusted_certificate_authorities_bundle.py`, the `trusted-certificate-authorities-bundle-writer` service in `planes/control/deploy/compose.template.yaml` |

## Registry trust

The inference node combines the system roots with the machine's usable
certificate authorities for its own outbound connections. The control
plane and the node use the same administrator-managed folder. The reader
refuses a folder that other users can write.

The container engine makes its own connections when pulling images.
The control plane installer and the inference node's container admission
control maintain their own certificate file under each registry's
`certs.d` directory. They preserve unrelated files and leave the host
trust store alone. Podman reads `certs.d/docker.io`. Docker uses the
system roots for Docker Hub, so `doctor` calls out that exception.
