# The control-plane address for inference nodes

## Scope

This document describes how inference nodes find a control-plane machine, and how its
address or its port changes without losing an inference node: where both come from, how
the certificates follow the address, how every inference node proves it can reach the new
one before the old one goes, and how an inference node and an operator see a connection that
works while new ones fail. The endpoint lists an inference node keeps and the order it
tries them in are in [`inference-mesh-connectivity.md`](inference-mesh-connectivity.md);
the connection itself is in [`inference-node-transport.md`](inference-node-transport.md);
the certificates are in [`certificate-management.md`](certificate-management.md); the
rules every design here follows are in [`network-requirements.md`](network-requirements.md).

## One address per control-plane machine

Every connection an inference node opens goes to one address of a control-plane machine,
on the port that machine has for inference nodes (443 by default): joining, the management stream, file transfers,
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

Every control-plane machine has its own address for inference nodes, a setting of that
machine's config file (`/etc/onprem-ai/control-plane/config.env`):

- **automatic**, without the setting `NODE_CONNECT_ADDRESS` (the default): the machine's
  own LAN address, as its `machine-address-detector` found it (below). Nothing else: the
  address API clients use (`API_ADDRESS`) is never an address for inference nodes, and
  changing it moves none.
- **manual**: the address in `NODE_CONNECT_ADDRESS`, a host name or an IP address without
  a protocol and without a port. A new install takes it as `--node-connect-address HOST`.

The port is `NODE_CONNECT_HTTPS_PORT` (`--node-connect-https-port PORT`), and without that
setting `API_HTTPS_PORT`, the port of the inference API: inference nodes and API clients
then share one port. With a port of its own, for example to open it to another network than
the inference API, the machine publishes one port more, and the API port takes no inference
node (below, The ports of one edge proxy).

A machine reads its config file at every start and reports what it runs with into its own
row of `control_plane_nodes` (`record_config_file_addresses`): `control_plane_address_mode`
and `control_plane_address`, `node_connect_https_port` (the port inference nodes dial),
`api_address`, `api_https_port`, `admin_address` and `admin_https_port`. So any
control-plane backend instance answers for every machine, and the file stays the only home
of the setting (`docs/architecture/installation.md`, Where a setting lives): a change
through the web UI, the API or MCP writes the file on the machine (below, Changing the
settings through the web UI or MCP).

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

**Each machine reports what its detector found.** The volume is local to its machine, so
each machine writes its detected LAN address into its own row when it registers and at
every heartbeat when the answer changed: `lan_address_detected`, the IP addresses of its
other interfaces in `other_lan_addresses_detected`, or the reason there is none in
`lan_address_detection_unavailable_reason` (cropped to 1000 characters), with
`lan_address_reported_at`. Any control-plane backend instance therefore answers for
every machine. Without a detected address, automatic mode has no address and says why
(`control_plane_address_detection_unavailable_reason`), and a machine that has not
reported yet says so; it never falls back to a guess.

**A certificate must name a chosen address, never a guessed one.** An operator's
certificate (uploaded, or the installer's files) is shared by every machine, so it
must name `NODE_CONNECT_ADDRESS` of every machine that sets it, and for the inference API
every `API_ADDRESS`, for the admin surface every `ADMIN_ADDRESS`. The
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
   name its port for inference nodes, and its certificates follow them. The enabled rows of every
   machine form the control-plane topology, revisioned
   (`control_plane_topology.topology_revision`). The control plane sends it on every
   management stream when the stream opens and before every desired state it pushes, so
   an inference node whose stream stays up learns an address change without
   reconnecting; the inference node stores a revision only when it is newer. Its enabled
   endpoints are the inference node's **announced list**: one address per machine, and
   during a change also the endpoints that machine still announces.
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
   `--control-plane-addresses 10.0.0.5,10.0.0.6:8443,[fd00::10]` (the port only
   when it is not 443, an IPv6 address bracketed). Before joining, the inference node
   checks every address against the root the command pins
   (`inference-mesh-connectivity.md`, Control-plane endpoint registry).

The desired state names no address, only switches: the inference API tunnel and the
metrics forwarding are on when any machine has an address in effect, and
`control_plane_api_url` uses the first machine by hostname that has one, so every
control-plane backend instance builds the same desired state.

Who moves a machine's address:

- **`onprem-ai-ctl config apply`** on that machine, or its next start, after an edit of
  `NODE_CONNECT_ADDRESS`, `NODE_CONNECT_HTTPS_PORT` or `API_HTTPS_PORT`, or a change of them
  through the web UI or MCP: the machine starts with the new address and port, adds its
  endpoint row and announces it.
- **The heartbeat** of every control-plane backend instance (every 10 seconds): reports
  the machine's detected LAN address, reads its address in effect again, so a detected
  address that changed (a new DHCP lease, a moved machine) gets its row and is
  announced, and decides whether the machine's previous addresses can be
  retired (below). A failed announcement is due again at the next heartbeat until it
  succeeds, and the streak of failures writes one error report
  (`control-plane-address-follow-failed`).

## Changing the address or the port without losing an inference node

An endpoint is an address with its port, so a changed port is a new endpoint exactly as a
changed address is, and everything in this chapter holds for both. An endpoint the control
plane announced before is retired only when every inference node
has proven it can reach the one that replaces it. Until then both are announced and
both are named in the certificates. The change runs per machine: each machine announces
and retires its own addresses, and a change on one machine leaves every other machine's
addresses as they are.

### 1. The new address is added beside the old one

The machine, at its start or at its heartbeat, enables the new address's endpoint row
and leaves the rows the inference nodes use enabled. The topology revision advances, the
certificates name both addresses within 30 seconds, and every connected inference node
receives the topology with its next desired state.

### 2. Every inference node checks every announced address

While its management stream runs through an announced address, an inference node checks
every announced address once per round, on its reconnect cadence (a random wait under a
ceiling that doubles from `RECONNECT_INITIAL_SECONDS` to `RECONNECT_MAX_SECONDS`). The
address in use is checked too: the stream proves the certificate and the network of the
moment it was opened, not of now.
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
not be opened). The control plane keeps the checks with the inference node's management
connection report (`management_connection.recovery_fallback.announced_endpoint_checks`).

### 3. The old address is retired when every inference node reaches the new one

At every heartbeat, the machine asks one question: has every inference node that is not
removed reported a check of the new address that passed after the change started? A
check from before the change does not count: the same address may have been announced in
an earlier change, and a check then proves nothing about the certificates and the
network now.

- **Yes**: the machine's previous rows are disabled in one transaction, the topology
  revision advances, and its certificates drop the previous addresses within 30
  seconds. With no inference node registered there is nobody to wait for, and the
  machine retires them at once.
- **No**: the previous addresses stay announced and named in the certificates.

Inference nodes that are offline are waited for too. An offline inference node learns
the new address only when it connects through an address it knows; an old address
retired before that would cut it off for good. The operator who does not want to wait
for an inference node that will not come back has two ways:

- **Remove it** on the Servers page (its administrative state `removed`): a removed
  inference node is not waited for, and it must join again to come back.
- **Finish the change without it**, with the button on the Configuration page or
  `POST /api/config/inference-node-endpoints/finish-change`. The caller names every
  inference node that is left behind (`leave_behind_inference_node_ids`); a waiting one
  that is not named refuses the request (409) and nothing changes, so a node that went
  offline since the person looked is never cut off unseen. The previous endpoints are
  retired at once, and the answer carries the command that connects a node left behind
  again (`reconnect_command`). That node keeps its registration, its models and its
  identity.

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

### The previous port stays open during the change

A changed address needs nothing from the machine: its edge proxy answers on every address.
A changed port does, because the engine publishes it. So `onprem-ai-ctl` keeps the previous
port published until the previous endpoint is retired:

1. **`config apply` or a start with another port for inference nodes** records the port
   that was in effect as `PREVIOUS_NODE_CONNECT_HTTPS_PORT` in `config.generated.env` and
   starts the service `edge-previous-node-connect-port`, a second container of the edge
   proxy that publishes only that port. When the previous port stays published anyway (it
   is still the API's port), no container is needed and only the record is written.
   The command names the inference nodes that move and says that API clients on a changed
   API port do not move by themselves.
2. **The keeper** (`onprem-ai-ctl run`) asks the control plane every two minutes, while a
   port is recorded, whether it can go (`control_plane.previous_node_connect_port`, run in
   the backend's container): no endpoint of this machine names the port any more, or no
   inference node is registered.
3. **Then it closes the port:** it removes the container, takes the port out of the
   firewall rules it wrote, and deletes the record. A failure keeps the record and writes
   one error report (`previous-node-port-not-closed`), and the next check tries again.

A third port while the change is under way is refused with the two ports it has, because a
machine keeps one previous port. Going back to the previous port is allowed and ends the
change the same way. `API_HTTPS_PORT`, `NODE_CONNECT_HTTPS_PORT` and `ADMIN_HTTPS_PORT` are
checked before anything changes: a port another program has is refused with that program's
name.

### The ports of one edge proxy

The edge proxy listens on 443 for the inference API and inference nodes, and on 444 for
inference nodes only, both with the same certificate, and on 8080 for the inference API
without TLS; the compose file decides which of them the machine publishes:

| Service | Publishes | Runs |
|---|---|---|
| `edge` | `API_HTTPS_PORT` to 443, `ADMIN_HTTPS_PORT` to 3443 | always |
| `edge-node-connect-port` | `NODE_CONNECT_HTTPS_PORT` to 444 | with a port of its own for inference nodes |
| `edge-previous-node-connect-port` | the previous port, to 443 when it was the API's port and to 444 when it was a port of its own | while a change keeps it open |
| `edge-api-http-port` | `API_HTTP_PORT` to 8080 | with `API_TLS_MODE=allow-http` |
| `edge-previous-admin-port` | the previous port of the web UI, to 3444 | after a change of `ADMIN_HTTPS_PORT` through the web UI or MCP, until somebody signed in on the new port |

A machine with a port of its own for inference nodes refuses them on the API's port with
421 (Misdirected Request) and the number of the right port, which `onprem-ai-node install`,
`connect` and `doctor` show before anything changes (the
certificate writer writes that rule for the edge proxy,
`control_plane/edge_node_connections_conf.py`), so a firewall that opens the API port to
everyone opens nothing for inference nodes. The container of a previous port always takes
them. On the port for inference nodes the inference API is not found (404).

`onprem-ai-ctl` writes `API_HTTP_PORT` into `config.generated.env` only while the config
file allows plain HTTP. No service that an inference node is connected through reads the
variable, so a change restarts none of them. The control plane learns the port from the
`machine-address-detector` service, which writes it beside the machine's addresses, and
reports it in the machine's row (`control_plane_nodes.api_http_port`) at its next
heartbeat. `GET /api/gateway/endpoints` then answers the addresses as
`plain_http_api_urls`, apart from the HTTPS ones; no example uses them.

### What the operator sees

`GET /api/config/network-settings` (MCP: `config_read`, `network_settings`) is the one read
to follow a change with. Beside the settings `in_effect`, which are the target, each machine
has a `transition`: null when nothing moves, otherwise its steps in order
(`control_plane/network_transition.py`). It is there however the change began: through the
web UI or MCP, with `config apply`, or because the machine's own address changed.

| Step | Is there while | Ends |
|---|---|---|
| `apply-settings` | the machine has not ended a change asked for in the web UI, the API or MCP | when `last_change` has its outcome |
| `move-inference-nodes` | an endpoint before is announced, and as `done` until the port before is closed | by itself, when every inference node has reached the new endpoint |
| `close-previous-node-port` | the machine keeps the port before open | 2 to 4 minutes after the move, by itself |
| `close-previous-web-ui-port` | the machine keeps the web UI's port before open | when a person signs in on the new port |

Each step says where it is (`now`), where it goes (`target`), what it waits for
(`waits_for`: a step, a machine, each inference node with its reason, or a sign-in), its
latest end when nothing goes wrong (`ends_by`), and what a person must do (`what_to_do`, null
when it goes on by itself). Its `state` is `waiting`, `in-progress`, `done`, or `overdue`
once `ends_by` has passed. The steps are read from the records of the table "Where each fact
lives" at every request, and stored nowhere. The Network settings card shows the same steps
and reads them again every 5 seconds while there are any.

`GET /api/config/inference-node-endpoints` (MCP: `config_read`) answers
`control_plane_machines`, one entry per machine by hostname: `control_plane_node_id`,
`hostname`, `control_plane_address_mode`, `control_plane_address`,
`control_plane_address_detected` and `control_plane_address_detection_unavailable_reason`
(what the machine last reported, and when: `lan_address_reported_at`),
`control_plane_address_in_effect`, `control_plane_endpoint`, and the machine's change in
progress as `address_change`, null when only its address in effect is announced:

- `new_endpoint`, `previous_endpoints` (to keep reachable until the list is empty), and
  `started_at`, when the new endpoint was announced beside them;
- `waiting_for_inference_nodes`, by display name, each with its `connection_status`
  (`connected`, `disconnected`, `lost`), `last_contact_at`, `new_endpoint_check` (its
  latest failed check of the new address: `checked_at` and the complete
  `failure_reason`; null when it has not checked it yet) and `reachable_endpoints` (the
  announced addresses whose latest check passed; null when it has reported no checks).

The Inference node endpoints card on the Configuration page shows one section per
machine, read-only, with the settings and the config file that change its address and port,
and in each the same: an amber box naming the new and
the previous endpoint, the instruction to keep the previous one reachable, one line
per waiting inference node (it cannot reach the new endpoint, with the reason and when it
checked; it has not checked it yet; or it is offline, since when, with the pointer to
removing it), and the button that finishes the change without them. The card reads again by
itself, every 5 seconds during a change.

On the machine, `sudo onprem-ai-ctl config apply`, `onprem-ai-ctl status` and
`sudo onprem-ai-ctl doctor` name the previous port that is still open, each inference node
it waits for with the reason, and what to do.

A failed check is a finding, not a failure: the inference node keeps its stream and keeps
checking, and nothing switches until the control plane retires the old address. The
reason is the inference node's own sentence and names the fix, for example: "The
certificate presented by 192.0.2.20:443 does not name 192.0.2.20 (it names
198.51.100.99), so this inference node did not trust the connection. ... add 192.0.2.20
under Configuration, Security, Certificates, Edit names, or use an address the
certificate names."

## Changing the settings through the web UI or MCP

The Network settings card (Configuration, Network) and
`POST /api/config/network-settings/change` (MCP: `config_change`,
`network_settings_change`) change the eight address and port settings of one control-plane
machine, of several, or of all: `API_ADDRESS`, `API_HTTPS_PORT`, `API_TLS_MODE`,
`API_HTTP_PORT`, `NODE_CONNECT_ADDRESS`, `NODE_CONNECT_HTTPS_PORT`, `ADMIN_ADDRESS` and
`ADMIN_HTTPS_PORT`. The value is saved in that machine's `config.env` and nowhere else. The
control plane never reads or writes the file: the keeper of the machine
(`onprem-ai-ctl run`, [keep-running.md](keep-running.md)) does both, for these eight names
only, and applies the file as `config apply` does.

### The way of a change

1. **The request is recorded** in the row of each machine it names
   (`control_plane_nodes.settings_change_*`), by whichever backend instance the request
   reached, with an audit record. A setting left out stays as it is; `null` removes its line,
   so the default counts.
2. **The machine's own backend instance hands it to the machine's keeper**
   (`NetworkSettingsFollower`, `control_plane/network_settings_change.py`), through two small
   folders on the machine. It takes only the row of its own machine, so no instance needs a
   way to another machine:

   | File | Written by | Holds |
   |---|---|---|
   | `state/settings-exchange/request/request.json` | the backend | `change_id`, the `settings` to write, `also_apply_edits`, and `take_before`, the time after which the keeper leaves the request alone |
   | `state/settings-exchange/answer/answer.json` | the keeper | the eight settings as the file has them, its mistakes, the edits not applied, the previous port of the web UI and of inference nodes, and `change`: how far the last request came |

   The backend's container can write the first folder and only read the second. Neither file
   holds a secret: the answer names every edit that waits, and the value of an address or a
   port only.
3. **The keeper checks the request** (`settings_request.go`) and does not trust the control
   plane: a name outside the eight, a value with other characters than an address, a port or a
   mode has, a file with a mistake, a port that another program uses, and edits that wait and
   that the request does not name are all refused before anything changes.
4. **It writes the lines and applies the file.** Before the first service restarts, it writes
   the state `applying` and waits three seconds, so the caller still gets that answer from the
   control plane that restarts.
5. **A change the control plane does not become healthy with is taken back.** The file is put
   back byte for byte, the control plane runs with the settings before, and the keeper writes
   an error report.
6. **The backend instance that runs then reads the answer** and records how the change ended,
   with a second audit record. So the outcome is known also when the control plane restarted
   in between, and also when the keeper itself was restarted: the next keeper finds the request
   and its own `applying`, and finishes.

`settings_change_state` is one of:

| State | Means |
|---|---|
| `requested` | recorded; the keeper has not taken it yet |
| `applying` | the machine writes the file and restarts its services |
| `applied` | the control plane runs with the settings |
| `refused` | nothing was changed; the message says why |
| `taken-back` | the control plane was not healthy with them and runs with the settings before |
| `not-taken` | the machine did not take the request in time (30 seconds; 5 minutes for a machine whose control plane is off), and does not take it later |

Every state that is not `applied` at the end carries the keeper's own message and an error
report.

### Edits of the file that wait

Somebody can have edited the file without applying it. A change applies the whole file, so it
would take these edits too. The keeper names them in its answer at every round; the card and
`GET /api/config/network-settings` show them as `edits_not_applied`, and a change is refused
(409) until `also_apply_edits` names each one. The keeper checks the names again: an edit made
since the person looked refuses the change.

### Several machines

Addresses and ports belong to one machine, so a change names the machines
(`control_plane_node_ids`). They change one after the other, by hostname, so one machine
still answers while another restarts. The first that does not succeed ends the change of the
machines after it as `refused`, and the message names the machine that failed.
`NODE_CONNECT_ADDRESS` can only be set for one machine at a time: inference nodes tell the
machines apart by it.

### The previous port of the web UI

`ADMIN_HTTPS_PORT` carries the web UI, the API and MCP, so a new port that a firewall blocks
would lock everybody out of the place where it can be changed back. After a change through the
web UI or MCP the previous port therefore stays open:

1. The keeper records it as `PREVIOUS_ADMIN_HTTPS_PORT` in `config.generated.env` and starts
   `edge-previous-admin-port`, a second container of the edge proxy.
2. The edge proxy tells the backend which of the two ports a request came through
   (`X-Edge-Listener-Port`). The first request of a signed-in browser through the new port
   proves that a person reaches it (`control_plane/web_ui_port.py`); a key does not, because an
   agent on the machine itself reaches every port.
3. The backend writes the port into `state/settings-exchange/request/web-ui-reached.json`, and the
   keeper closes the previous one at its next round.

A change on the machine (`config apply` or a start) keeps no previous port of the web UI: the
person at the machine can change it back there.

### When a change is not possible

`changes_unavailable_reason` says why, and the card's button is disabled with the same
sentence: the machine has no `config.env`, the file has a mistake, or the keeper has not
reported for two minutes (it is stopped) or never (the machine is a Mac, where no keeper
runs). A change that is not finished refuses the next one (409).

### Who may change them

The routes ask for `settings:read` and `settings:write`. A configuration management tool that
writes the file, such as Ansible, writes over a change made here at its next run; the header of
`config.env` says so. A machine that is managed that way is changed there.

## The name of a machine

`control_plane_nodes.hostname` is the machine's own name, as `machine-address-detector` reads
it on the host network. A container's hostname is a random id that changes at every update, so
it is never used: messages, the order of several machines and the pages all use the machine's
name.

## A connection that works while new ones fail

The change above keeps this state from arising. When it arises anyway (a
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
  address in question. When it is the address the inference node is connected through, the
  status is `degraded` too: the node is lost when the connection it holds ends.

## Where each fact lives

| Fact | Home |
|---|---|
| Each machine's addresses and ports, as settings | that machine's `/etc/onprem-ai/control-plane/config.env` |
| What each machine runs with, as it reported it | `control_plane_nodes`: `control_plane_address`, `control_plane_address_mode`, `node_connect_https_port`, `api_address`, `api_https_port`, `admin_address`, `admin_https_port` |
| The machine's detected addresses, on the machine | the `machine-addresses` volume, written by `machine-address-detector` |
| Each machine's report of its detected LAN address | `control_plane_nodes.lan_address_detected`, `other_lan_addresses_detected`, `lan_address_detection_unavailable_reason`, `lan_address_reported_at` |
| The endpoints each machine announces, and since when | `control_plane_endpoints` (`enabled`, `updated_at`) |
| The previous port a machine keeps open for inference nodes | `PREVIOUS_NODE_CONNECT_HTTPS_PORT` in that machine's `config.generated.env`; `control_plane_nodes.previous_node_connect_https_port` is the machine's report of it |
| The previous port of the web UI while it is open | `PREVIOUS_ADMIN_HTTPS_PORT` in that machine's `config.generated.env`; `control_plane_nodes.previous_admin_https_port` is the machine's report of it |
| The settings as the config file has them, its mistakes and the edits not applied | the file; `control_plane_nodes.config_file_lines`, `config_file_mistakes` and `config_file_edits_not_applied` are the keeper's report, with its time in `config_file_reported_at` |
| A change through the web UI, the API or MCP: what was asked, and how it ended | `control_plane_nodes.settings_change_*`; the audit log keeps the earlier ones |
| The API's plain HTTP port while it is open | `API_HTTP_PORT` in that machine's `config.generated.env`; `control_plane_nodes.api_http_port` is the machine's report of it |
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
  change, the retirement and its topology revision, a changed port, finishing a change
  without the waiting nodes, the certificate names during and
  after a change, the topology on every desired state push, two machines with two
  different addresses, and the addresses of a database that are taken into a machine's
  config file by its update (`test_addresses_for_config_file.py`), so no inference node
  moves.
- **Changes through the web UI and MCP**: the keeper's side in
  `planes/control/ctl/internal/controlplane/settings_request_test.go` (every refusal, a change
  taken back, a keeper stopped in the middle, the previous port of the web UI), the control
  plane's in `tests/control_plane/test_network_settings_change.py` (several machines, an
  answer after a restart, a machine that does not answer, the audit records), the steps of the
  transition in `tests/control_plane/test_network_transition.py`, and the card in
  `NetworkSettingsCard.test.ts`.
- **The ports of a machine** (`planes/control/ctl/internal/controlplane/node_port_test.go`):
  the previous port recorded by an apply and by a start, the port that stays published
  anyway, a third port, a port another program has, and the keeper that closes it. The
  edge proxy's side is `planes/control/frontend/edge/test-edge.sh`: which port takes the
  inference API, which takes inference nodes.
- **The install command's check** (`cmd/onprem-ai-node/control_plane_address_check_test.go`):
  an address of another control plane refuses the command
  (`control-plane-address-of-another-control-plane`), an address of another server with
  its own certificate authority refuses it as not this control plane
  (`control-plane-address-not-this-control-plane`), an address that cannot be checked
  only warns, and the join goes through the first address that passed.
- **The machine e2e** (`release/e2e/run-machine-e2e.sh`, step 1b): on a real machine,
  the detected LAN address, the certificate naming it, a second address added at
  runtime and named within 120 seconds, and the detector's restart.
