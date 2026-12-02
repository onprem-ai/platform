# The control-plane address for inference nodes

## Scope

This document describes how inference nodes find a control-plane machine, and how that
address changes without losing an inference node: where the address comes from, how the
certificates follow it, how every inference node proves it can reach a new address
before the old one goes, and how an inference node and an operator see a connection that
works while new ones fail. The endpoint lists an inference node keeps and the order it
tries them in are in [`inference-mesh-connectivity.md`](inference-mesh-connectivity.md);
the connection itself is in [`inference-node-transport.md`](inference-node-transport.md);
the certificates are in [`certificate-management.md`](certificate-management.md); the
rules every design here follows are in [`network-requirements.md`](network-requirements.md).

## One address per control-plane machine

Every connection an inference node opens goes to one address of a control-plane machine,
on its inference port (443 by default): joining, the management stream, file transfers,
the inference API tunnel and the metrics writes. The machine's edge proxy routes each by
its path (`/inference-node/v1/connect/<connection>`). An inference node therefore needs
one fact per machine, its address, and the desired state names no address at all:
`ConnectionSpec` only switches the inference API tunnel and the metrics forwarding on
(`inference_api_tunnel_enabled`, `metrics_forwarding_enabled`), and every connection
dials the machine the management stream is connected to and moves with it.

This makes the address the single point every connection depends on. It also makes the
failure this document is about possible: when the certificate stops naming the address
an inference node dials, the management stream, opened and verified earlier, keeps
working, while every new connection fails its TLS check. Nothing about the open stream
shows it.

## Where the address comes from

Every control-plane machine has its own address for inference nodes. It is a setting of
the machine, on its row in `control_plane_nodes`: `control_plane_address_mode` and
`control_plane_address`, set on the Configuration page (Network, Inference node
endpoints, one section per machine, each saved on its own) or through
`PUT /api/config/inference-node-endpoints` with the machine's `control_plane_node_id`:

- **automatic** (the default): the machine's own LAN address, as its
  `machine-address-detector` found it (below). Nothing else: the API gateway's public
  base URL is never an address for inference nodes. It is one name for every machine,
  for API clients, and changing it moves no inference node.
- **manual**: the address the operator entered for that machine, or the
  `CONTROL_PLANE_ADDRESS` in the machine's environment, which the machine adopts as its
  manual address when it first registers and never reads again. A new install seeds
  it with settings of `/etc/onprem-ai/control-plane/config.env`:
  `CONTROL_PLANE_ADDRESS=HOST`, `API_GATEWAY_PUBLIC_BASE_URL=https://HOST[:PORT]`, and
  `INFERENCE_PORT=PORT` for another port than 443. With the one-line installer they
  are variables before `sh`. Before the machine registers (the installer's
  certificate check runs before the first start) the seed is the address in effect as
  it is. The control plane adopts the two addresses at its first start only: the
  Configuration page is where they change afterwards.

The address in effect, and where it came from (`manual` or `machine-lan-address`), is
decided in one place (`control_plane/control_plane_address.py`).
`control_plane_address_in_effect` is the address a machine uses now, whatever the mode,
and `control_plane_endpoint` is the `host:port` every inference node connection to that
machine dials, the port always named and spelled as inference nodes report the
endpoints they use (IPv6 unbracketed), so the two compare as text.

**The machine's LAN address is detected on the machine, never guessed from a request.**
A process in a container on a bridge network sees only the container's network, and the
address a browser opened the page on can be a router's, a tunnel's or a name. So the
`machine-address-detector` service, the one service on the host network, detects the
machine's addresses at start and every 30 seconds and writes them to the
`machine-addresses` volume, only when they change:

```json
{"lan_address": "192.168.0.245", "machine_addresses": ["192.168.0.245", "fd00::5"]}
```

`lan_address` is the source address of the machine's default route; without a default
route through one of the machine's own interfaces, its first IPv4 address, else its first
unique local IPv6 address (`fd00::/8`), else its first IPv6 address; null without any.
It is never a container bridge's address. `machine_addresses` is every address of the
machine's interfaces with the container bridges' last, then its hostname. Loopback,
link-local and rotating IPv6 addresses are left out of both: a temporary (privacy)
address the kernel replaces every few hours and a deprecated one it is about to drop
(flags 0x01 and 0x20 in `/proc/net/if_inet6`) would go stale in the certificates and
in the addresses inference nodes dial. The service runs as an unprivileged user with a read-only root, no capabilities and
no new privileges; it needs none, because reading routes and interfaces is allowed to
anyone. The control plane and the edge certificate writer read the file, mounted read
only.

**Each machine reports what its detector found.** The volume is local to its machine,
so each machine writes its detected LAN address into its own row when it registers and
at every heartbeat when the answer changed: `lan_address_detected`, or the reason there
is none in `lan_address_detection_unavailable_reason` (cropped to 1000 characters), with
`lan_address_reported_at`. Any control-plane backend instance therefore answers for
every machine. Without a detected address, automatic mode has no address and says why
(`control_plane_address_detection_unavailable_reason`), and a machine that has not
reported yet says so; it never falls back to a guess.

**A certificate must name a chosen address, never a guessed one.** An operator's
certificate (uploaded, or the installer's files) is shared by every machine, so it
must name the address of every machine whose address someone chose (manual mode). The
LAN address a machine detected is not required: a public certificate authority does
not sign a private address, and a machine behind a router is reached by another name.
A certificate that does not name it is accepted with a warning that names the machine,
says inference nodes cannot connect to it through this certificate, and says where to
name another address. The control plane's own certificates always name it.

## Where the address goes

Each machine's address in effect reaches three places, and each follows it on its own:

1. **The topology.** Each control-plane machine contributes endpoint rows
   (`control_plane_endpoints`: `control_plane_node_id`, `management_address`,
   `management_port`, `enabled`), and only the machine itself writes its own rows: they
   name its inference port, and its certificates follow them. The enabled rows of every
   machine form the control-plane topology, revisioned
   (`control_plane_topology.topology_revision`). The control plane sends it on every
   management stream when the stream opens and before every desired state it pushes, so
   an inference node whose stream stays up learns an address change without
   reconnecting; the inference node stores a revision only when it is newer. Its enabled
   endpoints are the inference node's **announced list**: one address per machine, and
   during a change also the addresses that machine still announces.
2. **The edge certificates.** Each machine's edge certificate writer names, in both of
   its edge certificates, its own address in effect, every address of its own enabled
   endpoint rows, its detected addresses, its hostname, the operator's additional names,
   `localhost` and `127.0.0.1`. It reads them every 30 seconds and issues a new
   certificate when the names differ. The writer knows its machine by
   `CONTROL_PLANE_NODE_ID`, as the backend does, so it names exactly this machine's rows.
3. **The install command.** A join token names every machine's address in effect
   (`management_addresses`: `control_plane_node_id`, `hostname`, `management_address`,
   `address_source`), the machine that created it first, then by hostname. The install
   and connect commands name them all, comma-separated, in that order:
   `--control-plane-gateway-address 10.0.0.5,10.0.0.6:8443,[fd00::10]` (the port only
   when it is not 443, an IPv6 address bracketed). Before joining, the inference node
   checks every address against the root the command pins
   (`inference-mesh-connectivity.md`, Control-plane endpoint registry).

The desired state names no address, only switches: the inference API tunnel and the
metrics forwarding are on when any machine has an address in effect, and
`control_plane_api_url` uses the first machine by hostname that has one, so every
control-plane backend instance builds the same desired state.

Who moves a machine's address:

- **A save** (`PUT /api/config/inference-node-endpoints` for one machine) stores that
  machine's setting. When the request reached that machine, it adds the endpoint row of
  the new address at once, announces it, and pushes every connected inference node a new
  desired state. A save for another machine stores only the setting; that machine
  follows it at its next heartbeat, within 10 seconds.
- **The heartbeat** of every control-plane backend instance (every 10 seconds): reports
  the machine's detected LAN address, reads its address in effect again, so a new
  setting or a detected address that changed (a new DHCP lease, a moved machine) gets
  its row and is announced, and decides whether the machine's previous addresses can be
  retired (below). A failed announcement is due again at the next heartbeat until it
  succeeds, and the streak of failures writes one error report
  (`control-plane-address-follow-failed`).

## Changing the address without losing an inference node

An address the control plane announced before is retired only when every inference node
has proven it can reach the address that replaces it. Until then both are announced and
both are named in the certificates. The change runs per machine: each machine announces
and retires its own addresses, and a change on one machine leaves every other machine's
addresses as they are.

### 1. The new address is added beside the old one

The machine, at the save it handles or at its heartbeat, enables the new address's
endpoint row and leaves the rows the inference nodes use enabled. The topology revision advances, the certificates name
both addresses within 30 seconds, and every connected inference node receives the
topology with its next desired state.

### 2. Every inference node checks every announced address

While its management stream runs through an announced address, an inference node checks
each other announced address once per round, on its reconnect cadence (a random wait
under a ceiling that doubles from `RECONNECT_INITIAL_SECONDS` to `RECONNECT_MAX_SECONDS`).
A check opens the management connection as far as its inner TLS: the TCP connection,
the outer TLS with the certificate check (the certificate must name the address), the
WebSocket upgrade, and the inner TLS with the inference node's certificate. It then
closes the connection before any registration, so the control plane sees no second hello
and the stream in use is never replaced. These checks are the only connections an
inference node opens to an address it does not use (`inference-mesh-connectivity.md`,
Endpoint selection).

Every snapshot carries the latest check of each announced address
(`announced_control_plane_endpoint_checks`: `endpoint`, `checked_at`, and `error` with
code `announced-endpoint-unreachable` and the complete reason when the connection could
not be opened). The address the stream runs through is listed as passed: the stream
proves it. The control plane keeps the checks with the inference node's management
connection report (`management_connection.recovery_fallback.announced_endpoint_checks`).

### 3. The old address is retired when every inference node reaches the new one

At every heartbeat of the machine, and right after a save it handles, the machine asks
one question: has every inference node that is not removed reported a check of the new
address that passed after the change started? A check from before the change does not count: the
same address may have been announced in an earlier change, and a check then proves
nothing about the certificates and the network now.

- **Yes**: the machine's previous rows are disabled in one transaction, the topology
  revision advances, and its certificates drop the previous addresses within 30
  seconds. With no inference node registered there is nobody to wait for, and the
  machine retires them at once.
- **No**: the previous addresses stay announced and named in the certificates.

Inference nodes that are offline are waited for too. An offline inference node learns
the new address only when it connects through an address it knows; an old address
retired before that would cut it off for good. The operator who does not want to wait
for an inference node that will not come back removes it on the Servers page (its
administrative state `removed`): a removed inference node is not waited for, and it must
join again to come back.

### 4. An inference node on a retired address moves

A retired address is no longer named in the certificates, so a stream that still runs
through it works while every new connection there fails. An inference node whose stream
runs through an address the topology no longer announces moves at its next check round:
it completes the handshake on an announced address, that stream takes over, and the old
one ends, the same handover as the switch back from a recovery address
(`inference-mesh-connectivity.md`, Running on a recovery address). In-flight inference
requests on the old inference API tunnel fail at that moment
(`inference-gateway-connection-lost`); the API gateway routes to the inference node
again as soon as the tunnel on the new address opens.

### What the operator sees

`GET /api/config/inference-node-endpoints` (MCP: `config_read`) answers
`control_plane_machines`, one entry per machine by hostname: `control_plane_node_id`,
`hostname`, `control_plane_address_mode`, `control_plane_address`,
`control_plane_address_detected` and `control_plane_address_detection_unavailable_reason`
(what the machine last reported, and when: `lan_address_reported_at`),
`control_plane_address_in_effect`, `control_plane_endpoint`, and the machine's change in
progress as `address_change`, null when only its address in effect is announced:

- `new_endpoint`, `previous_endpoints` (to keep reachable until the list is empty), and
  `started_at`, when the new address was announced beside them;
- `waiting_for_inference_nodes`, by display name, each with its `connection_status`
  (`connected`, `disconnected`, `lost`), `last_contact_at`, `new_endpoint_check` (its
  latest failed check of the new address: `checked_at` and the complete
  `failure_reason`; null when it has not checked it yet) and `reachable_endpoints` (the
  announced addresses whose latest check passed; null when it has reported no checks).

The Inference node endpoints card on the Configuration page shows one section per
machine, each with its own save, and in each the same: an amber box naming the new and
the previous address, the instruction to keep the previous one reachable, and one line
per waiting inference node: it cannot reach the new address (with the reason and when it
checked), it has not checked it yet, or it is offline (since when), with the pointer to
removing it.

A failed check is a finding, not a failure: the inference node keeps its stream and keeps
checking, and nothing switches until the control plane retires the old address. The
reason is the inference node's own sentence and names the fix, for example: "The
certificate presented by 192.0.2.20:443 does not name 192.0.2.20 (it names
198.51.100.99), so this inference node did not trust the connection. ... add 192.0.2.20
under Configuration, Security, Certificates, Edit names, or use an address the
certificate names."

## A connection that works while new ones fail

The address change above keeps this state from arising. When it arises anyway (a
certificate replaced by hand, a firewall rule that drops only new connections, a proxy
that stopped accepting), it is shown, not hidden:

- **The file transfers' connection.** Every snapshot carries a connection status of kind
  `CONNECTION_KIND_FILE_TRANSFERS`: the phase of the connection the latest file transfer
  opened, `CONNECTION_PHASE_FAILED` with code `file-transfer-connection-failed` and the
  complete reason when it could not connect. The control plane keeps it as
  `inference_nodes.file_transfers_connection`, and while the inference node is connected
  its `operator_connection_status` in `GET /api/v1/inference-nodes/list` is `degraded`,
  with a message that names the connection and the reason. The Servers card then shows
  the amber badge "Connection degraded" instead of a green "Connected"; a failed API
  gateway or metrics connection does the same.
- **The deployment plan it cannot fetch.** A plan file the inference node could not fetch
  names the reason in the waiting replica's status message ("the last attempt to fetch
  `compose.yaml` failed: ..."), never only "waiting for 2 of 2 files". The control
  plane writes one error report per streak of failed fetches for that inference node
  (`deployment-plan-fetch-failed`), and a fetch that works ends the streak.
- **The checks.** The announced endpoint checks above fail with the same reason for the
  address in question.

## Where each fact lives

| Fact | Home |
|---|---|
| Each machine's address setting and its mode | `control_plane_nodes.control_plane_address`, `control_plane_address_mode` |
| The machine's detected addresses, on the machine | the `machine-addresses` volume, written by `machine-address-detector` |
| Each machine's report of its detected LAN address | `control_plane_nodes.lan_address_detected`, `lan_address_detection_unavailable_reason`, `lan_address_reported_at` |
| The addresses each machine announces, and since when | `control_plane_endpoints` (`enabled`, `updated_at`) |
| The topology revision | `control_plane_topology.topology_revision` |
| What the certificates name | `issued_certificates` (each certificate with its subject alternative names) |
| Each inference node's checks of the announced addresses | `inference_nodes.management_connection.recovery_fallback.announced_endpoint_checks` (report echo) |
| Each inference node's file transfer connection | `inference_nodes.file_transfers_connection` (report echo) |
| The announced list, the recovery list and the bootstrap endpoints, on the inference node | its SQLite database (`inference-mesh-connectivity.md`, Control-plane endpoint registry) |

Nothing here is held in a control-plane backend instance's memory: any instance answers
for every machine, and any instance on a machine can take the next step of that
machine's address change.

## How it is tested

- **Management stream scenarios** (`planes/inference/lifecycle-manager/internal/managementstream/testdata/scenarios/connection.yaml`):
  a scripted control plane on real gRPC and mTLS, in virtual time. The address behaviour
  `certificate_omits_address` presents, from the next TLS handshake on, a certificate
  that names another address. The scenarios pin that the open stream stays, that a
  reconnect moves on to an address the certificate names, that a node reports which
  announced addresses it can reach with the certificate reason for the one it cannot,
  that a fixed certificate is found by the next round, and that a node whose address
  was retired moves its stream.
- **File transfers** (`internal/filetransfers`): a plan file a new connection cannot
  fetch reports the reason in the completion, the connection status and the replica's
  wait.
- **The control plane** (`tests/control_plane/test_control_plane_address_change.py` and
  others): the waiting list, offline and removed inference nodes, checks from before the
  change, the retirement and its topology revision, the certificate names during and
  after a change, the topology on every desired state push, two machines with two
  different addresses, a save for another machine that changes only its setting and
  leaves its endpoint rows to it, and the upgrade of a deployment whose inference nodes used the API
  gateway's public URL host (`test_migration_0101.py`: that host becomes every
  machine's manual address, so no inference node moves).
- **The install command's check** (`cmd/onprem-ai-node/control_plane_address_check_test.go`):
  an address of another control plane refuses the command
  (`control-plane-address-of-another-control-plane`), an address of another server with
  its own certificate authority refuses it as not this control plane
  (`control-plane-address-not-this-control-plane`), an address that cannot be checked
  only warns, and the join goes through the first address that passed.
- **The machine e2e** (`release/e2e/run-machine-e2e.sh`, step 1b): on a real machine,
  the detected LAN address, the certificate naming it, a second address added at
  runtime and named within 120 seconds, and the detector's restart.
