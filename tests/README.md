# Tests

Cross-component and end-to-end tests belong here.

[`agent-tasks/`](agent-tasks/README.md) is different: operator tasks that real agents do on a
live platform, started by a person.

Keep component unit tests next to their source. Test deployment lifecycle, failure recovery, resource isolation, and contract compatibility here.

This directory holds the cross-component tests that drive the **control plane
itself**. Every scenario that drove an inference node against the control
plane lives in the lifecycle manager's own suites (the mapping is below):
nothing here needs an inference node on a path.

Run the suite with:

```bash
uv run --directory planes/control/backend pytest "$PWD/tests/integration" -q
```

The path must be absolute (or relative to `planes/control/backend`): `uv run
--directory` changes the working directory, and a repo-root-relative
`tests/integration` would be looked up inside `planes/control/backend` instead.

What remains here is control-plane-only: `test_shared_test_database.py` pins
the WAL configuration of the shared SQLite engine helper in `conftest.py`, so
a test that polls its database while another connection writes never meets
SQLite's rollback-journal `database is locked` refusal.

## Where the node-side scenarios live

Each scenario, and the suite that covers it:

- The management handshake (connect, registration, initial snapshot with the
  hardware inventory, telemetry, the first desired-state revision applied):
  `planes/inference/lifecycle-manager/internal/managementstream/client_test.go`
  and `progress_test.go`, driving the Go node against the contract-speaking
  fake control plane over real gRPC. The control plane's half of the exchange
  (session rows, lease renewals, desired-state pushes) is the backend's own
  suite, `planes/control/backend/tests/control_plane/test_management_desired_state.py`
  and `test_inference_node_states.py`.
- The inference API tunnel (a public request crossing the node-initiated
  gRPC tunnel to a replica): `.../internal/inferenceapitunnel/run_loop_test.go`
  against the fake API gateway over real gRPC — connect, advertise, serve,
  reconnect, reconfigure, disable. The gateway's half is
  `planes/control/api-gateway/tests/test_grpc_tunnel.py`.
- The error-report package retrieval (the node writes the package, the
  control plane asks on the management stream, the node uploads on its own
  channel): the node's half is `.../internal/filetransfers/client_test.go`
  over a real in-process ByteStream server, plus the composition-root wiring
  in `.../cmd/onprem-ai-node/error_report_wiring_test.go`; the control plane's
  retrieve-package command, coordinator, and download route are the backend's
  own file-transfer suite.
- The model-weight download loop (the control plane requests a download, the
  node enqueues it, progress flows back as transfer events, the directory
  reaches READY, removal dismisses it): the node's half is
  `.../internal/modelweights/e2e_test.go` (a real durable queue and a real
  HTTP origin) with the transfer-event assertions in
  `.../internal/managementstream/progress_test.go`; the request-download and
  remove routes and the progress cache are the backend's own suite.
- The GPU-host end-to-end runs (deploy through the phases to READY on a real
  GPU, serve the published port, undeploy; the image pull by digest; the
  event log): the Go module's manual `gpuhost` tier,
  `planes/inference/lifecycle-manager/tests/gpuhost/`.

## GPU-host end-to-end tests

The GPU-host tier lives in the lifecycle manager's module. Opt in on a Linux host with a
real Docker Engine, an NVIDIA GPU, and the NVIDIA Container Toolkit:

```sh
cd planes/inference/lifecycle-manager
ONPREMAI_RUN_GPU_HOST_TESTS=1 \
  go test -tags gpuhost -timeout 15m ./tests/gpuhost
```

Without the build tag the package compiles to nothing; without the
environment switch the tests skip. What each file covers is in
`planes/inference/lifecycle-manager/tests/README.md`.
