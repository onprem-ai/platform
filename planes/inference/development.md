# Inference-node development

The inference node always runs as a native standalone lifecycle-manager process. There is no containerized inference-node mode. This preserves direct host GPU access and keeps development aligned with the packaged `launchd` or `systemd` service.

## Start the complete development stack

From the repository root (with `tmux` installed):

```sh
./dev/run-dev.sh
```

The script starts the control-plane Compose project and the native lifecycle
manager, built with the pinned Go toolchain, inside a persistent tmux
session. Running the command again attaches to the existing session instead
of starting duplicate processes. The binary carries the hardware
observation bindings for its platform; runtime probes activate the
providers that are actually available.

Open:

- UI: `http://localhost:5173`
- Control-plane health: `http://localhost:8437/health`
- VictoriaMetrics: `http://localhost:8428/vmui/`

`./dev/run-dev.sh` prints the complete map of published service ports — among
them the control plane port (`https://localhost:3443`) and the inference port
(`https://localhost:443`), which serves the inference API and every inference
node connection: joining, the management stream, file transfers, the inference
API tunnel and the metrics writes, routed by path behind the edge proxy — when
the stack starts, when it becomes healthy, and on `./dev/run-dev.sh --status`.

The inference node's health and status endpoints (`/healthz`, `/readyz`, `/version`,
`/metrics`) are served on the Unix socket `diagnostics.sock` in its data directory
(`.dev-runtime/planes/inference/diagnostics.sock` in the development session), not on a
TCP port. They are not an inbound control-plane interface, and no other machine can
reach them.

Verify locally:

```sh
curl --unix-socket .dev-runtime/planes/inference/diagnostics.sock http://inference-node/readyz
curl --unix-socket .dev-runtime/planes/inference/diagnostics.sock http://inference-node/version
```

Expected readiness:

```json
{"status":"ready","management_connected":true}
```

Use the mouse wheel to scroll through output; this enters tmux copy mode, which you can leave by pressing `Q`. Press `Ctrl-C` while attached to stop the lifecycle manager and control-plane containers. Press `Ctrl-B`, then `D`, to detach while leaving the session running. Re-run `./dev/run-dev.sh` to attach again.

Inspect or stop a detached session with:

```sh
./dev/run-dev.sh --status
./dev/run-dev.sh --stop
```

To start only the inference node against an existing control plane:

```sh
./dev/run-dev.sh --inference-node-only --control-plane-gateway-address 192.168.0.240
```

This skips Docker entirely; the inference node's health and status endpoints stay on its socket.

## Manual native startup

Keep the control-plane Compose project running, then build the lifecycle
manager with the pinned toolchain (`sudo dev/setup.sh` installs it):

```sh
cd planes/inference/lifecycle-manager
go build -o ../../../.dev-runtime/run-dev/lifecycle-manager/onprem-ai-node ./cmd/onprem-ai-node
mkdir -p ../../../.dev-runtime/planes/inference
```

Start the lifecycle manager with a host-local database; its health and status socket is
`diagnostics.sock` in the data directory:

```sh
INFERENCE_NODE_DATA_DIRECTORY="$(cd ../../.. && pwd)/.dev-runtime/planes/inference" \
INFERENCE_NODE_DATABASE_PATH="$(cd ../../.. && pwd)/.dev-runtime/planes/inference/inference-node.sqlite" \
BOOTSTRAP_CONTROL_PLANE_ADDRESSES="127.0.0.1:443" \
INFERENCE_NODE_DISPLAY_NAME="$(hostname)" \
../../../.dev-runtime/run-dev/lifecycle-manager/onprem-ai-node run
```

The native process connects outbound to the control plane, persists its identity and accepted desired state in SQLite, reports host GPU inventory and current telemetry, and advertises its detected execution class.

## Historical metrics

The lifecycle manager owns local `vmagent`, configures it from the VictoriaMetrics `remote_write` endpoint received in desired state after the handshake, and supervises it as part of the inference node. See [`../../contracts/metrics.md`](../../contracts/metrics.md) for the authoritative contract.

`vmagent` scrapes the lifecycle manager's `/metrics` on its health and status socket and writes to the lifecycle manager's metrics relay on `127.0.0.1:8430`, which forwards the writes outbound to VictoriaMetrics. vmagent itself listens on no port. `dev/run-dev.sh` does not configure a URL, expose the endpoint, or start a separate `vmagent`; starting the lifecycle manager starts the complete metrics path automatically.

Current CPU, RAM, and GPU data reach the UI through management gRPC, Redis, and Socket.IO.

## Identity and state

The lifecycle manager creates an identity on first initialization and persists it in its SQLite database. Reusing the database preserves the identity across restarts.

To intentionally reset the native development identity:

```sh
rm .dev-runtime/planes/inference/inference-node.sqlite
```

That path is `INFERENCE_NODE_DATABASE_PATH` from the "Manual native startup" block above. All development runtime state lives under the repository-level `.dev-runtime/` directory; `planes/inference/` beneath it is this inference node's data directory.

Do not delete the database while the lifecycle manager is running.

## Native engine development

Direct-process engines are separate installations. The lifecycle manager discovers and supervises them; it does not install them implicitly.

Development paths can point to local engine builds or environments:

```dotenv
LLAMA_CPP_SERVER_PATH=/absolute/path/to/llama-server
MLX_LM_PYTHON_PATH=/absolute/path/to/mlx-environment/bin/python
```

A development restart must terminate or safely preserve managed child processes according to explicit development policy. It must not leave an untracked inference process using compute resources.

## Troubleshooting

### The native process cannot connect to the control plane

Confirm that the inference port is published:

```sh
nc -vz 127.0.0.1 443
```

The node sends the address's host name as the TLS server name (none for an IP
address) and accepts only a certificate that names the address it dials, so
dial the control plane by an address its inference port certificate names
(`127.0.0.1` and `localhost` in the development stack).

### Another inference node already serves the health and status socket

Another native lifecycle-manager process runs with the same data directory. The start
names it; stop it (`./dev/run-dev.sh --stop`), or start with `--replace-running`. A
socket file that a stopped process left is removed by the next start.

### Port 8430 is already in use

The metrics relay is the inference node's one TCP listener (`127.0.0.1:8430`). The start
names the port and the command that finds its holder:

```sh
lsof -nP -iTCP:8430 -sTCP:LISTEN
```

The listener must show `127.0.0.1:8430`, never `*:8430` or `0.0.0.0:8430`.

### Metal is not detected

Run the hardware provider tests:

```sh
cd planes/inference/lifecycle-manager
go test ./internal/hardware/
```
