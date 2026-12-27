# Lifecycle manager

The inference-node **lifecycle manager**: the one implementation of the
service that runs on every inference node. It holds the node's identity and
SQLite state, dials the control plane over one outbound management stream,
reconciles the node toward the desired state the control plane sends, runs
inference workloads on the compute devices it finds, and reports progress,
readiness, and failures back. The component's name is the **lifecycle
manager** everywhere an operator can see it — service names, logs,
contracts, errors, and documentation.

The committed SQL fixtures under `tests/fixtures/` pin the field-upgrade
guarantee: the lifecycle manager opens and continues databases written by
release 4.4.0 and later, and refuses an older one with the reinstall it needs.

## What the node service does

`onprem-ai-node run` loads the node's identity from its SQLite database
(creating it when absent, preserving an identity an earlier version
created), refuses to start while another inference-node process is running
on the same machine — naming it completely, and stopping it first when
started with `--replace-running` — serves the health and status endpoints
(`/healthz`, `/readyz`, `/version`, `/metrics`) on the Unix socket
`diagnostics.sock` in its data directory, which only root and the service
account can open (a socket file a crashed node left is removed at start),
maintains the outbound
connection to the control plane (registration, confirmation-first,
endpoint rotation, reconnect with backoff, rejected-desired-state
recording), and reconciles:

- **model weights** — downloads from OnPrem AI model storage with signature
  verification, live progress, and terminal-failure error reports;
- **model images** — pinned container-image pulls with digest verification;
- **inference service replicas** — the transition engine (dependencies →
  image pull → container start → model load → ready), GPU allocation by
  UUID with per-replica VRAM attribution, drain, per-engine phase time
  limits, restart adoption of surviving containers, container and direct-process
  execution paths;
- **vmagent** — the supervised, pinned metrics-forwarding binary, switched on
  by the desired state; it scrapes `/metrics` on the node's socket, listens
  on no port of its own, and writes to the lifecycle manager's loopback
  metrics relay (`127.0.0.1:8430`), which forwards each write over its own
  connection to the control-plane machine the management stream is connected
  to. The relay is the node's one TCP listener: vmagent's remote write can
  dial only TCP.

Observed state, node events (a durable outbox with sequenced delivery),
snapshots, and error reports travel the management stream; the inference
API tunnel carries the node's inference traffic to the API gateway; error
report packages upload through the file-transfer channel. Every connection
(joining, the management stream, file transfers, leaving, the inference API
tunnel, the metrics writes) is a connection of the inference node transport
(`docs/architecture/inference-node-transport.md`, over `contracts/transport/go`):
it dials one control-plane machine on its inference port (443 unless the
address names another), sends the address's host name as the outer TLS
server name (none for an IP address), accepts only an edge certificate that
names that address and chains to this machine's trusted roots or the control
plane's own root, and inside a WebSocket runs a second TLS 1.3 session with
its own certificate to the control plane's transport endpoint, trusting only
the control plane's own roots there. On the inference API tunnel the node is
the HTTP/2 server: every request to a replica arrives as its own stream. The management stream and the inference API tunnel
carry a heartbeat every 3 seconds each way, and end when the peer sent
nothing for 9 seconds. The node's list of
machines is the control plane's announced endpoint list, and the tunnel and
the metrics writes move with the management stream when it rotates. Every
operator-visible failure is either expected (an operator action or wait
resolves it, the message names the next step) or unexpected (an error
report is generated and the message names its id).

## CLI

No command updates the node: it is updated only from its control plane, to the
control plane's release, by the same executor the install uses, and a failed
update goes back on its own to the version before it
(`docs/architecture/updates.md`). A broken node is uninstalled and installed
again with the command from Servers, Add Inference Node.

- `onprem-ai-node run [--replace-running]` — the service (above). Its health
  and status endpoints need no address: `sudo curl --unix-socket
  /var/lib/onprem-ai/inference-node/diagnostics.sock http://inference-node/readyz`.
- `onprem-ai-node doctor [--verify-containers] [--json]` — the diagnostics
  report: hardware, connectivity, Docker verification, in operator words or
  as JSON.
- `onprem-ai-node error-reports list | export ID [DESTINATION]` — list a
  node's error reports and copy one package out; read-only by design, so it
  works on a node that has failed.
- `onprem-ai-node install …` — the first install: fetch the release
  manifest, install beside the running version, and take over the node's
  service; `--if-installed restart|reinstall|reset` says what to do
  when a node is already installed here. `--control-plane-addresses`
  names one control-plane machine or several, comma-separated
  (`10.0.0.5,10.0.0.6:8443,[fd00::10]`); giving every machine's address is
  more robust when one machine is down at install time. Before the join,
  every address is checked against the root certificate the command pins
  (`--control-plane-root-certificate-sha256`): an address of a different
  control plane stops the command before anything is installed (failure
  code `control-plane-address-of-another-control-plane`), as does an
  address of another server with its own certificate authority
  (`control-plane-address-not-this-control-plane`), an address that
  cannot be checked is kept with a warning, and the join goes through the
  first address that passes. All of them go into
  `CONTROL_PLANE_ADDRESSES`, in the given order.
- `onprem-ai-node connect`, `disconnect`, `remove-data` — join a control
  plane again or another one, leave it, and remove the node's data while
  keeping its software and, unless `--reset-identity`, its identity
  (`connect --remove-data` and `disconnect --remove-data` take the same
  removal). `connect --control-plane-addresses` takes the same list
  and runs the same check, and refuses before it changes anything.
- `onprem-ai-node config apply | check | show` — the settings of the node's
  config file. `apply` checks the file and restarts the service with it, and
  restarts nothing when nothing changed; `check` shows what `apply` would
  change; `show` lists every setting in effect, where it comes from, and the
  edits that are not applied yet. The settings in effect are the ones the
  running service started with (`/proc/<pid>/environ`; on macOS the service
  definition), so no second record of them exists.
- `onprem-ai-node stop | start` — stop everything the node runs and free the
  GPUs, staying stopped after a reboot until `start`. `start` refuses a config
  file with a mistake and names the line.
- `onprem-ai-node uninstall [--remove-data] [--dry-run] [--json]` — remove
  the software, and with `--remove-data` the data too.
- `onprem-ai-node audit-log list [--filter-action ACTION] [--since TIME]
  [--limit N]` — read this node's audit log as the control plane's audit
  page does.
- `onprem-ai-node cached-file-set-dir get | set PATH` — show or change where this node
  keeps its model weights. `set` runs only while the node's service is
  stopped and only while it holds no model weights and no download is
  running; it is the same operation the control plane's Servers → Config
  tab runs on a connected node.
- `onprem-ai-node version` — the compiled-in release identity.

Commands that act on a control plane through its admin API (signing in, pushing
and pulling catalogs, and `onprem-ai-ctl api`, any route of the API with the
stored sign-in) are in the control plane's program, `onprem-ai-ctl`
(`planes/control/ctl`).

## Running against the fake control plane (no real control plane needed)

```sh
go run ./tests/fakecontrolplane --port 18443 --join-token ___probe___token
# in another terminal:
./dev/run-dev.sh \
  --inference-node-only --control-plane-addresses 127.0.0.1:18443
```

The fake control plane speaks the real gRPC management contract over the
real inference node transport, behind an in-process edge and transport
endpoint on its one port, as on a control-plane machine: the outer TLS 1.3,
the WebSocket, the inner TLS 1.3 requiring the inference node certificate on
every connection but the join, and each call routed by its path.
It prints its root certificate's SHA-256; a node joins it with
`onprem-ai-node connect --control-plane-addresses 127.0.0.1:18443
--join-token ___probe___token --control-plane-root-certificate-sha256
<printed fingerprint>`. It logs every registration and is test
infrastructure only.

## Layout

- `cmd/onprem-ai-node` — the executable: the composition root that wires every
  internal seam into the running node, and the CLI commands.
- `internal/` — the packages: `managementstream` (the control-plane
  connection), `reconciliation` (the transition engine),
  `modelweights`/`modelimages`/`downloadqueue` (acquisition),
  `containers`/`engines` (the two execution paths), `hardware` (NVIDIA,
  Apple Metal), `state`/`nodeevents`/`audit` (durable state),
  `errorreports`/`redaction`/`probeevidence`, `inferenceapitunnel`,
  `filetransfers`, `telemetry`/`vmagent` supervision, `config`, `version`,
  `domain`, `platform`, `processes`/`processgroup`/`computedeviceprocesses`,
  `nodeexclusivity` (the one-node-per-machine start check and `--replace-running`),
  `diagnostics`, `sequenceddelivery`, `modelstorage`, `dcgm`,
  `productionusage` (the internal-API usage gate).
- `tests/` — the fakes and cross-package tests (fake control plane, fake
  API gateway, GPU-host suite, SQL fixtures); Go unit tests live beside
  their packages.

## Build and test

```sh
go build ./...
go vet ./...
go test -race ./...
```

The Go toolchain version is pinned in `go.mod` (Go 1.27.1); `sudo
dev/setup.sh` installs exactly that version at `/usr/local/go` on a new
machine (see the root README). `contracts/gen/generate.sh` provisions the
pinned protoc and Go plugins into `.dev-runtime/toolchains` on first use.

Contract bindings are generated, never hand-edited: regenerate with
`contracts/gen/generate.sh go` and commit the result; CI fails when
committed bindings are stale.

### GPU-host integration tests (manual only)

`tests/gpuhost` runs the Docker/GPU boundary against a real Docker Engine
and a real NVIDIA GPU on this machine. It is never run by CI and never by a
plain `go test ./...`; opt in with both switches:

```sh
ONPREMAI_RUN_GPU_HOST_TESTS=1 \
  go test -tags gpuhost -timeout 15m ./tests/gpuhost
```

See `tests/README.md` for what each test proves and how leftovers are kept
to the suite's own ownership label.
