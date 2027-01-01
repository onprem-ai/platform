# Inference mesh connectivity

## Scope

This document defines management connectivity between inference nodes and the control plane. The topology is hierarchical, not a full peer-to-peer mesh.

- The control plane is authoritative for desired state.
- Each inference node is authoritative for its observed hardware and runtime state.
- A deployment can contain multiple inference nodes and multiple control-plane nodes.
- Each inference node maintains exactly one active management stream.

## Why inference nodes are outbound-only

Outbound-only connectivity is a core product requirement. GPU servers are often installed behind firewalls, NAT, site routers, or restrictive enterprise networks. Requiring inbound connectivity would force operators to configure port forwarding, VPN routes, firewall exceptions, public addresses, or per-node certificates before they could add compute capacity.

An inference node therefore initiates all operational connections:

- joining, the management stream and leaving, and file transfers, to the control-plane backend;
- the inference API tunnel to the API gateway;
- Prometheus `remote_write` from lifecycle-manager-owned `vmagent` to VictoriaMetrics, through the lifecycle manager's loopback relay (see [`contracts/metrics.md`](../../contracts/metrics.md) and [`metrics-and-observability.md`](metrics-and-observability.md)).

Every one of them is a connection of the **inference node transport** ([`inference-node-transport.md`](inference-node-transport.md)) to a control-plane machine's address on its **inference port** (443 by default): a WebSocket over TLS with the dialled host name as the server name (none when the address is an IP address), and inside it a second TLS 1.3 session, end to end, carrying the node's certificate and HTTP/2. That machine's edge proxy decrypts the outer TLS and passes the connection by its path to the inference node transport endpoint, which ends the inner TLS and forwards each call to its service; see [`network-requirements.md`](network-requirements.md) and [`certificate-management.md`](certificate-management.md). The connections pass forward proxies, and proxies that inspect TLS, without anything exempted. An inference node therefore needs one fact per control-plane machine, its address, and one open outbound port. Several control planes can share one public address behind a router that forwards connections still encrypted by their server name, each reached by its own DNS name ([`network-requirements.md`](network-requirements.md), R12).

The control plane does not initiate connections to an inference node. Inference workloads and lifecycle-manager control interfaces are not exposed to the control-plane network. The local diagnostics listener can be restricted to the inference-node host or its administrative network.

This design makes an inference node deployable wherever outbound access to the configured control-plane addresses is available. It avoids router changes, inbound firewall rules, direct inference-node addressing, peer-to-peer NAT traversal, and mandatory VPN connectivity. It also reduces the exposed attack surface of every inference node.

## Identity

Use UUIDs as primary keys for control-plane entities:

- `inference_node_id`: stable identity of an enrolled inference node.
- `control_plane_node_id`: stable identity of a control-plane machine.
- `cp_backend_instance_id`: identity of one control-plane backend process; generated at process start.
- `inference_node_session_id`: identity of one management-stream connection.

A control-plane node ID survives process restarts. A backend instance ID does not. An inference node proves its `inference_node_id` with its inference node certificate on every connection, and a connection is bound to the identity the certificate names, not to the one a message claims (`certificate-management.md`).

## Control-plane endpoint registry

Each inference node owns a persistent local SQLite database. The database is private to that inference node and is never shared with another inference node or the control plane. An inference node does not have access to the control-plane PostgreSQL database.

The local database stores two control-plane endpoint sources:

- **Bootstrap endpoints:** supplied during installation or local administration (`CONTROL_PLANE_ADDRESSES` in the node's config file). They provide initial access and emergency recovery and are not removed by control-plane updates.
- **Discovered endpoints:** sent through an authenticated management stream as a complete, revisioned control-plane topology. The inference node validates and atomically persists each accepted revision.

Every endpoint records when the inference node last connected through it successfully.

The install and connect commands take the bootstrap endpoints as one comma-separated list, one address per control-plane machine: `--control-plane-addresses 10.0.0.5,10.0.0.6:8443,[fd00::10]` (port 443 when none is given, an IPv6 address bracketed). The command the control plane hands out names every machine that has an address, the machine that created the join token first, then by hostname. One address is enough to join; every address is more robust when a machine is down at install time. Before joining, the command checks every address against the root it pins (`--control-plane-root-certificate-sha256`): the outer TLS only, with no join token sent. An address whose certificate is issued by a root it presents itself, other than the pinned one, refuses the whole command: with code `control-plane-address-of-another-control-plane` ("`<address>` belongs to a different control plane: its certificate is issued by another root ... Nothing was installed.") when the root is named like a control plane's (`onprem.ai control plane root <date>`), and with `control-plane-address-not-this-control-plane` ("`<address>` is not this control plane ...") for any other root, such as a router's own certificate authority; an address that cannot be checked is kept with a warning; the join goes through the first address that passed, and every address is written to `CONTROL_PLANE_ADDRESSES` in the given order. At runtime such a certificate is reported in the same words ("`<address>` belongs to a different control plane ..." or "`<address>` is not this control plane ..."), never as a generic TLS failure.

A topology entry identifies the stable `control_plane_node_id`, the machine's address (that machine's own control-plane address for inference nodes, detected on the machine or set in its config file; [`control-plane-address.md`](control-plane-address.md)) and the port its edge proxy takes inference node connections on, its inference port (`ControlPlaneEndpoint.management_port`, 443 by default). The inference node retains the last valid non-empty topology if an update is invalid, incomplete, or would remove all usable endpoints. The enabled endpoints of the accepted topology are the **announced list**; before any topology was accepted, the bootstrap endpoints are. An endpoint the topology disables is never part of it.

The **recovery list** is tried only after every announced endpoint failed: the endpoints this inference node connected through before that are not announced now, most recent first and bounded to five, then the bootstrap endpoints it never connected through. A discovered endpoint that drops out of the topology is forgotten unless the node once connected through it. Recovery exists for an announced list that is wrong: an operator who announces an address no inference node can reach loses no node that can still reach an address it used before.

The control-plane backend sends topology changes to connected inference nodes. An inference node that is offline learns the new topology after connecting through any endpoint it already knows. The control-plane backend also sends the topology before every desired state it pushes, so a connected inference node learns a change without reconnecting. The control plane keeps an address it announced before until every inference node that is not removed, connected or not, reaches the one that replaces it ([`control-plane-address.md`](control-plane-address.md)), so an inference node that is offline during the change learns the new address when it connects through the previous one.

## Endpoint selection and reconnection

An inference node rotates within the announced list and falls back to the recovery list. It holds one management stream at a time, through one address. Its only other connections to an announced address it does not use are reachability checks ([`control-plane-address.md`](control-plane-address.md)): a connection up to the inner TLS, closed before any registration, at most one per address per round.

The inference node uses this algorithm:

1. Select an announced address and establish one outbound management stream. After a restart, the announced address it most recently connected through goes first.
2. Keep that stream while it is healthy.
3. After connection loss, try the same address up to three times with short jittered exponential backoff, as long as it is still announced.
4. If those attempts fail, shuffle the other announced addresses and try each address once.
5. If every announced address failed, try each recovery address once.
6. After all candidates fail, wait with bounded jittered exponential backoff and start a new cycle.
7. Reset backoff only after a connection remains healthy for a configured stability period.

The exact retry counts, delays, timeouts, and stability period are configuration values. Failed attempts must preserve actionable sanitized errors.

### Running on a recovery address

A management stream connected through a recovery address is a fallback, not a destination, and the node treats it so:

- **It keeps trying the announced list in the background.** While the stream serves, the node tries each announced address once per round, on the same cadence as its connect cycles (a uniform random wait under a ceiling doubling from `RECONNECT_INITIAL_SECONDS` to `RECONNECT_MAX_SECONDS`; no constant of its own). An attempt completes the handshake as this node: the control plane admits it like any connection.
- **It switches back without a restart.** The first announced address that completes the handshake takes over: the node ends the recovery stream and serves the new one at once, in the connection loop's own sequence, so the gap is the recovery stream's teardown, never a reconnect cycle. The control plane admitted the new stream's hello and superseded the recovery stream's session at that moment (session fencing, below), so two streams are never both admitted. The switch only goes from the recovery list to the announced list, so it cannot flap: the way back to a recovery address is the normal cycle, after every announced address failed again. A background handshake still in flight when the recovery stream ends for another reason is cancelled with it, and the connection loop joins the background attempt before it serves anything else, so no stream exists the loop does not know about. If the recovery stream ends with an error in the same moment as a switch, the announced stream still takes over; if it ends because the node stops, the announced stream is closed unused.
- **It reports why.** Every snapshot carries `management_stream_through_recovery_endpoint`, and while it is true the announced addresses the node could not reach in its latest round (`unreachable_announced_control_plane_endpoints`) and the first failure of the consecutive failed rounds (`announced_control_plane_endpoints_unreachable_since`). The control plane keeps them with the node's management connection report and the Servers card's Connectivity box shows its sentence: "Connected through `<address>`, an address it used before, because the announced control-plane address `<X>` has not been reachable since `<time>`. Check the control-plane address for inference nodes under Configuration." The report clears when the switch back completes.
- **It records each switch once.** The node's audit ledger gets one `control-plane-address.switched` row when the stream switches to a recovery address and one when it switches back, never one per retry. `onprem-ai-node doctor` names the address in use and why.

### Changing the address

A control-plane machine's address for inference nodes changes without losing an inference node, one machine at a time: the new address is announced and named in that machine's certificates beside the old one, every inference node checks each announced address (a connection up to the inner TLS, closed before any registration) and reports each check with its reason in its snapshots, and the old address is retired only when every inference node that is not removed reports the new one as reachable. An inference node whose stream still runs through a retired address then moves to an announced one. The complete design, from address detection to what the operator sees, is in [`control-plane-address.md`](control-plane-address.md).

## Sessions and leases

A management stream is owned by one backend instance running on one control-plane node. Its durable session record contains:

```text
inference_node_session_id
inference_node_id
control_plane_node_id
cp_backend_instance_id
connected_at
lease_renewed_at
lease_expires_at
ended_at
end_reason
```

Durable connection state is derived from the session lease. Do not store an authoritative `connected` Boolean. While that lease remains active, the latest Redis telemetry receipt refines the live view: fresh telemetry is `connected`, and more than five seconds without telemetry is `reconnecting`. After lease expiry the durable states are `disconnected` and, once no durable contact occurred within the configured lost threshold, `lost`.

Administrative state is independent and stored in PostgreSQL:

- `active`: the node can connect and is eligible for scheduling while connected;
- `removed`: a durable tombstone hidden from normal fleet views; reconnection is rejected.

A node that takes no work for a while is in maintenance, a state the node owns and
reports, not an administrative state (`docs/architecture/inference-node-maintenance.md`).

A session is active only when:

```text
ended_at IS NULL
AND lease_expires_at > database_current_time
AND the owning backend instance lease is valid
```

`NodeTelemetry` is the control plane's liveness signal for an inference node's state. Its receipt checkpoints the management-session lease at most once every 30 seconds; the high-frequency telemetry samples themselves remain in Redis and are not persisted to PostgreSQL. The liveness of the stream itself is the `ManagementStreamHeartbeat` both sides send every 3 seconds: a side that hears nothing from the other for 3 intervals ends the stream ([`timeouts-and-liveness.md`](timeouts-and-liveness.md)).

A newly authenticated session for an inference node supersedes its previous session. All renew, end, and command-delivery operations must compare the inference-node session ID. A stale backend instance must not renew, end, or issue commands through a superseded session.

Brief overlap can occur during partitions and reconnect races. Session fencing makes only the newest accepted session authoritative.

Each control-plane backend instance renews its own lease in `control_plane_backend_instances` at every heartbeat (`CP_BACKEND_INSTANCE_HEARTBEAT_SECONDS`, 10 s; the lease lasts `CP_BACKEND_INSTANCE_LEASE_SECONDS`, 30 s). A renewal that fails (the database is full, restarting or unreachable) is tried again at the next heartbeat; the loop ends only when the instance stops. A streak of failed renewals writes one error report (`control-plane-instance-lease-renewal-failed`, naming the `cp_backend_instance_id`), and the next success ends the streak. While the lease is stale, the sessions the instance holds are not active, so their nodes read `disconnected` and get no new work; a node whose own session lease is still current then reads that the cause is the control plane, with the instance's report id, never the plain advice to check its machine and network (`control_plane/software_updates/connection_status.py`).

The renewal after a stale lease resumes nothing that another instance took over. The instance lease owns no inference node by itself: each session is fenced by its own id and session lease, and a node that connected to another instance meanwhile ended this instance's session in that registration (`superseded_by_new_session`). The renewal brings back only the sessions no other instance took. A row marked ended (`process_ended_at`) is never re-opened: a renewal that changes no row is reported as a failure.

## Version compatibility

The control plane and the inference nodes ship as one platform release with one version number (`VERSION.toml`, semantic versioning: `MAJOR.MINOR.PATCH`). Whether an inference node and the control plane can work together is decided by comparing their **major** versions. The inference node reports its version in `NodeHello.lifecycle_manager_version` when it connects, and the control plane reports its own in `ControlHello.control_plane_version`; both are parsed through the one release version type each side has (`control_plane.software_updates.release_version`, `internal/version.ReleaseVersion`), never compared as strings. A development build reports the stamp `dev/build-version.sh` makes (`X.Y.Z-dirty`, `X.Y.Z-<commit>`), and the release it was built from decides; a version that names no release is not judged, and the node is treated as compatible with the reason logged. The decision is the control plane's (`control_plane/software_updates/compatibility.py`), made when the node's hello arrives; the node only logs what it sees.

| Inference node's major version | Result |
|---|---|
| Same as the control plane's | Compatible, in both directions, whatever the minor and patch versions. |
| Older than the control plane's | The node connects in the `update_required` state and is updated from the control plane. |
| Newer than the control plane's | The connection fails with a clear reason: update the control plane. |

### What a major version means

A major version is the promise of wire compatibility between the control plane and the inference nodes:

- **Minor and patch releases only add** to the management contract: new fields, messages, and enum values. Protobuf skips what a reader does not know, so an older and a newer side of the same major work together, and a feature one side lacks shows as "not reported", never as an error. A field that is no longer used is deleted with its number and its name reserved; neither encoding an older side reads (binary, protobuf JSON) sees the difference.
- **A breaking change requires a new major release.** Breaking is: removing or renumbering a field, changing a field's type or meaning, making an absent value mean something new, or removing a message or enum value.
- **Exact equality is not required.** Every control plane release would otherwise put every inference node in `update_required` until it is updated, for no reason.

### Deployment plan formats

A replica's deployment plan is a document rendered once, at deploy time, in one format version (`DeploymentPlanReference.deployment_plan_format_version`). A running replica keeps the plan it was deployed with until it is deployed again, so the format is part of what an inference node must keep reading across its updates:

- **An inference node runs every plan format of its major.** It reports them in `NodeCapabilities.supported_deployment_plan_format_versions` (`SupportedFormatVersions` in `internal/deploymentplans`). A minor or patch release that introduces a format adds it to the list and keeps every earlier format of the major, so a node update never stops a running replica because of the plan it was deployed with.
- **The control plane renders a deploy in the oldest format that holds it** (`deployment_plan_format_version_for`): format 4, format 5 when an attached env file needs it (a mounted env file, or a filename that is not `<name>.env`), format 8 (`DEPLOYMENT_PLAN_FORMAT_VERSION`, the newest) when the profile's compose file states `ulimits` or `security_opt`. It refuses a deploy to a node that does not report the format the plan needs, naming what of the deploy needs it and the next step: update the node's software, then deploy again. Running replicas are not touched, and a node that runs only format 4 keeps receiving every deploy it can run.
- **A major release may drop earlier formats.** A control plane of the new major then redeploys the replicas whose plans it no longer renders, at its start, audited, the way release 5.0 redeploys replicas whose model weights were renamed (`control_plane.model_weight_upgrade`).

A replica job's plan (format 6, `JobFormatVersion`) is a format of its own: one service that runs once, next to a replica on its network. Format 7 (`JobMountsFormatVersion`) adds read-only volumes, each bound to a cached file set the job's start lists in `cached_file_set_mounts`. A replica's plan is never format 6 or 7 (its formats are 4, 5 and 8), and the control plane starts a job only on a node that reports the format the job's plan needs, refusing it otherwise with the same next step.

We do not re-render running replicas on a minor release, because every such re-render restarts a model, minutes without serving, with no operator choice.

### The build check

`dev/gates.sh contracts-compatibility` (and the cross-component job in CI) runs `contracts/compatibility/check.sh`, with its fixture tests (`contracts/compatibility/test-check.sh`):

- **Breaking changes since the last stable release.** `buf breaking` compares `contracts/proto/` with the same directory at the highest stable release tag (`vX.Y.Z`, no suffix), in buf's `WIRE_JSON` category: what changes how an older side reads the bytes or the protobuf JSON of a message. A field deleted with its number and its name reserved passes; a deleted field that leaves either free fails. A breaking change fails unless the major version in `VERSION.toml` is above that tag's major. buf is pinned by version and by each platform's binary digest, like protoc for the bindings. A message renamed in a minor release changes neither its bytes nor its JSON, but buf compares field types by their full name: each rename a human approved is a line in `contracts/compatibility/message-renames.txt`, and the release copy is compared with that message renamed first. The line is removed once a stable release carries the new name, because that release no longer declares the old one.
- **The part that never breaks**, below: its fields are rendered from the tree and compared with `contracts/compatibility/never-breaking.txt`. Any change fails, additions included, in a major release too. A change to that list needs a human's explicit approval; how to make it is in `contracts/compatibility/never-breaking.sh`.

### An inference node newer than the control plane: the connection fails with a clear reason

The control plane cannot understand a newer major, and it cannot move the node back to an older release. Only an operator can fix this, by updating the control plane. The node does not connect, and both sides say why:

- The control plane registers the node as usual (a node it has never seen appears on the Servers page), records the attempt as a session that ended at once with the code `control-plane-update-required` and no error report, and ends the connection with the refusal `CONTROL_PLANE_UPDATE_REQUIRED` (`FAILED_PRECONDITION`, contracts/management.md, "Refusals"), whose metadata names both versions. The node's card shows the attempt: the node tried to connect, this control plane is too old for it, and updating the control plane under Updates resolves it. The card's "Error report ID:" line says N/A.
- The inference node logs the same reason with both versions, and keeps retrying with its normal backoff, so it connects on its own once the control plane is updated.

This is an expected error: an operator action resolves it, so the message names the action and no error report is written. The error trace policy decides reports for requests to the control plane's HTTP API; this refusal is answered on the node's connection, where the attempt on the node's record is its trace.

### An inference node older than the control plane: `update_required`

Refusing the node would lock out the one thing that can fix it remotely: the software update. The control plane accepts the connection instead and puts the node in the **`update_required`** state, stored on the node's record (`inference_nodes.update_required`), set or cleared by every hello:

- **Everything on the node keeps running, and keeps serving.** Its models stay up and clients can still reach them through the API gateway. The update is needed so the control plane can manage the node again, not because the models stopped working.
- **The control plane changes nothing else on the node.** It sends no new models, removes none, and changes no settings. It never sends a desired state that would replace what the node runs, because a desired state is a complete replacement. The one thing it sends is the **pin-only desired state** (`DesiredState.lifecycle_manager_release_only`), and only when an operator requested an update to a newer release: the node hands the pin to its updater and keeps everything else exactly as it is (contracts/management.md, "Desired state").
- **The node's card says why and what to do:** its software is too old for this control plane; update it under Servers, in the node's menu under Software update. The Updates page's row for the node says the same with the release it offers. The node is not offered as a deploy target, and a deploy naming it is refused with the same next step.
- **The update ends the state on its own.** The node updates, restarts (its models keep serving through the restart), and reconnects with a compatible major; nothing else is needed.
- **A node no update from the control plane can reach is told to reinstall.** The decision is the release server's: its update API answers `reinstall` for the node (docs/architecture/updates.md), for example for a release before 4.4.0 (the first that understands the pin-only desired state; any older one would read it as a complete desired state) or a node more than one major version older than its control plane. The card then names the real fix instead of the update, with the release server's reason: run the install command from Servers, Add Inference Node on that machine. The control plane compares only the majors to choose the state; it holds no rule about which update can reach a node.

### The part that never breaks

Updating an older node needs a small part of the management contract that every release, of every major, understands. It never breaks, not even in a major release:

- the hello messages (`NodeHello`, `ControlHello`) and the version each side reports;
- the connection status reports;
- a desired state that changes only the software update pin and leaves everything else on the node as it is;
- the software update notices.

A change to any of these is refused by the build check. The reason and the next step for an `update_required` node live on the control plane's pages, not on the node: an old node cannot read a field added after its release, so its own view stays minimal.

### Rolling out a major release

The control plane is updated first. A control plane of major `N` accepts nodes of every older major in `update_required`, so the inference nodes can be updated one at a time from the control plane, each straight to the control plane's release. Nodes the release server answers `reinstall` for are told to reinstall (above). The release notes of a major release say that older inference nodes need an update after the control plane is updated. Every release from 4.4.0 on understands the pin-only desired state, so the first major release that relies on it is 5.

### Wording

`update_required` is the one name for this state, in code, contracts, storage, and UI text ("Update required"). Operator-facing text never calls it quarantined, isolated, blocked, or infected: those words describe security incidents, and a node that only needs a software update is not one.

## Persistence boundaries

The control plane and inference nodes have separate persistence responsibilities.

### Control plane

PostgreSQL is the shared source of truth for:

- enrolled inference nodes;
- control-plane nodes and backend instances;
- desired state and its revisions;
- observed inventory;
- management sessions and leases.

All backend instances read the same desired-state revision. They must not independently create conflicting desired state.

A long-lived stream is local to its owning backend process. Redis Pub/Sub provides transient cross-backend notifications. PostgreSQL remains authoritative; Redis messages contain only an event type, entity IDs, and revision numbers.

For browser updates, every control-plane backend instance combines authoritative PostgreSQL inference-node inventory and status with the latest resource usage in Redis. It sends a complete, ID-keyed `inference_node_inventory` snapshot through the existing authenticated Socket.IO/WebSocket layer every two seconds and immediately when a browser subscribes. The frontend atomically replaces its Pinia inventory; it does not poll inference-node state through REST. Server-Sent Events are not used.

For control delivery, a backend that commits a desired-state change publishes an invalidation event. The backend instance that owns the inference-node stream reads the authoritative desired state from PostgreSQL and sends it on that stream. Redis must never carry authoritative desired state, credentials, complete inventory snapshots, or high-volume metrics.

### Inference node

Each inference node uses its private SQLite database as the durable source of truth for its own local operation. It stores:

- stable inference-node identity;
- its enrolled identity; its key, certificate, trust bundle and pinned root are files in `<data directory>/node-identity/`, not rows (`certificate-management.md`);
- bootstrap control-plane endpoints;
- discovered control-plane topology and its accepted revision;
- last accepted desired state and revision;
- applied desired-state revision;
- local resource-to-directory mappings;
- reconciliation and transfer state;
- local workload state.

The SQLite database survives lifecycle-manager and inference-node restarts. It lets the inference node continue reconciling the last accepted desired state during a control-plane outage. It contains no fleet-wide state and no information about other inference nodes.

## Failure behavior

- **Inference-node process crash:** its session lease expires unless it reconnects.
- **Control-plane backend crash:** its instance and inference-node session leases expire.
- **Control-plane node failure:** the inference node retries that address, then selects another configured address.
- **Network partition:** the inference node can create a newer session elsewhere; the old session is fenced and later expires.
- **Database outage:** existing streams can remain temporarily usable, but no session ownership or desired-state transition is committed until PostgreSQL is available. Each backend instance keeps retrying its lease renewal and reports the streak once; its sessions count as connected again at the first renewal after the database recovers.
- **Redis outage:** authoritative state remains safe in PostgreSQL. Current resource usage expires, while each control-plane backend instance continues sending inventory snapshots from PostgreSQL with resource usage absent until Redis recovers.

## Database initialization and upgrades

The control-plane init container (`python -m control_plane.initialize`, the control-plane backend image run with its own command) migrates the database for every installation and upgrade. An empty PostgreSQL database is created from the baseline revision. An existing database receives only newer migrations. The init step holds a PostgreSQL advisory lock for the whole run, so two init containers never migrate at once; it refuses a database at a revision its build does not know (a newer release migrated it) and changes nothing; and it logs the revisions it applies and the revision it ends at. The backend process never calls `create_all()` and does not start until the init container completes successfully.
