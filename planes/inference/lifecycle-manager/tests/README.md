# Tests

Go unit tests live beside their packages (`internal/...`). This directory holds
the cross-package test infrastructure: fake control plane, fake inference API
gateway, fake Docker Engine, fake model-storage responder, fake
`llama-server`, the file-transfer receiver, and the committed SQL fixtures
that pin the field-upgrade guarantee (the lifecycle manager continues
databases written by earlier releases of the lifecycle manager).

## GPU-host integration tests (`gpuhost/`)

`tests/gpuhost` runs the Docker/GPU boundary against a **real Docker
Engine and a real NVIDIA GPU** on this machine. They are manual-only: no CI job runs
them, and a plain `go test ./...` never compiles them. Opt in with both the build tag
and the environment switch:

```sh
ONPREMAI_RUN_GPU_HOST_TESTS=1 \
  go test -tags gpuhost -timeout 15m ./tests/gpuhost
```

Without the tag the package compiles to nothing (an untagged `doc.go` keeps
`go test ./...` green); without the environment switch the tests skip. A machine that
opts in but cannot satisfy a prerequisite (no socket, no GPU, no toolkit) **fails with
the complete reason** instead of skipping — the point is what the tests prove about
real hardware.

What they cover:

- `verification_test.go` — the light probe against the real daemon, then the full
  container verification: a short-lived GPU container must run to completion and show
  the GPU device paths inside it.
- `executor_test.go` — a busybox httpd replica with a GPU device request, a
  model-weight bind mount, and a published loopback port that answers HTTP; then the
  full lifecycle (inspect running, stop, inspect exited, remove) and a no-leftovers
  assertion.
- `modelimages_test.go` — a pinned pull by digest from Docker Hub, the digest verified
  against what Docker recorded, a no-op second reconcile, and removal when the
  revision no longer lists the image.

- `reconciler_loop_test.go` — the plane-level reconciler-integration loop:
deploy → READY → replace via restarted_at → a fresh lifecycle manager adopts
the survivor → undeploy, on real Docker + GPU (one manual run with the suite).
- `gpu_attribution_test.go` — the per-PID GPU attribution join against the
  real driver's process tables: a container replica's whole host process
  tree attributed to its GPU, beside an untracked stranger on the same
  card.
- `nvidia_process_tables_test.go` — the NVIDIA provider's process-table
  reads against the real driver (the per-PID table the attribution join
  consumes), on hardware the CI never sees.
- `common_test.go` / `e2e_harness_test.go` — the suite's own plumbing: the
  daemon client and node identity every test shares, and the e2e's fake
  control plane harness (a contract-speaking server on a loopback port).

`e2e_test.go` — **the end-to-end completion criterion**: the busybox GPU replica
  through the REAL stack (a contract-speaking fake control plane pushes the desired
  state over the management stream; the model-image loop verifies against real Docker;
  the transition engine runs the phases on the real GPU), asserting the exact
  five-event sequence `DEPENDENCIES_LOADING → DRAINING_VRAM → CONTAINER_STARTING
  → MODEL_LOADING → READY` through the durable outbox, the serving status, APPLIED for
  the revision, and a clean undeploy.
  The run needs the GPU free of foreign memory use — the drain correctly refuses an
  occupied GPU — so it skips with the drain's complete reason when the machine's GPU
  is busy.

Everything the suite creates carries the ownership label
`ai.onprem.inference-node-id=gpuhost-test-node`, so its leftover sweep (before and
after every run) can only ever touch its own containers and networks — never a real
inference node's. Images are pinned by sha256 digest (`hello-world:latest`, `busybox:1.36.1`),
exactly as production pulls are pinned.
