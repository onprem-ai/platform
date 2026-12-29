<picture>
  <source media="(prefers-color-scheme: dark)" srcset="planes/control/frontend/public/img/logos/onprem_logo_text_white.svg">
  <img alt="onprem.ai" src="planes/control/frontend/public/img/logos/onprem_logo_text_black.svg" width="220">
</picture>

# Platform

> The production layer around inference engines like vLLM and SGLang, running on your own GPU server clusters.

<p>
  <a href="#quickstart">Quickstart</a> ·
  <a href="https://www.onprem.ai/en/ai-llm-models/">Models</a> ·
  <a href="https://www.onprem.ai/en/platform/docs/">Documentation</a> ·
  <a href="https://www.onprem.ai/en/platform/releases/">Releases</a> ·
  <a href="CONTRIBUTING.md">Contributing</a>
</p>

<div>

[![Latest release](https://img.shields.io/github/v/release/onprem-ai/platform?label=Latest%20release&color=blue&logo=github&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/releases)
[![Go vulnerabilities](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/go-vulnerabilities.json&logo=go&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Python vulnerabilities](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/python-vulnerabilities.json&logo=python&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Frontend vulnerabilities](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/frontend-vulnerabilities.json&logo=npm&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Image vulnerabilities](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/image-vulnerabilities.json&logo=docker&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/publish.yml)
[![Component tests](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/component-tests-status.json&logo=githubactions&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Machine end-to-end](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/machine-e2e-status.json&logo=ubuntu&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/machine-e2e.yml)
[![Control plane backend coverage](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/control-plane-backend-coverage.json&logo=python&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Control plane frontend coverage](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/control-plane-frontend-coverage.json&logo=vuedotjs&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Inference node coverage](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/inference-node-coverage.json&logo=go&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![API gateway coverage](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/api-gateway-coverage.json&logo=python&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Container admission control coverage](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/container-admission-control-coverage.json&logo=go&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Sonar quality gate](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/sonar-quality-gate.json&logo=sonarqubecloud&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/sonar.yml)
[![Control plane frontend typecheck](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/control-plane-frontend-typecheck.json&logo=typescript&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Dev setup](https://img.shields.io/endpoint?url=https://license.api.onprem.ai/v1/badges/onprem-ai/platform/dev-setup-status.json&logo=ubuntu&logoColor=white&style=for-the-badge)](https://github.com/onprem-ai/platform/actions/workflows/dev-setup.yml)

</div>

## Quickstart

On a Linux machine with Docker, or a Mac with Docker Desktop:

```bash
curl -fsSL https://get.onprem.ai/platform | sh
```

To add another GPU server to the cluster, simply copy its install command from the control plane:

```bash
curl -fsSL https://get.onprem.ai/node/v<release> | sh -s -- \
  --join-token <token> --control-plane-addresses 192.168.0.250 \
  --control-plane-root-certificate-sha256 <fingerprint>
```

For installs on Proxmox, VMware, Nutanix or KVM, read the [installation guides](https://www.onprem.ai/en/platform/docs/#guides-installation).

## Key features

### Deploy with confidence

| | |
|---|---|
| **Hardware qualified, declarative deployments** | Each model is deployed from a version-controlled container recipe qualified for that exact GPU, with images, weight revisions and engine settings pinned and benchmarks published. You are told before a deployment starts whether it fits in GPU memory. |
| **GPU memory booking** | Every replica books its GPU memory. A deploy checks each chosen GPU against what is booked and what is measured, other programs included, and says before it starts if a model will not fit. |
| **Self-healing inference workers** | Each GPU server reconciles on its own to what you declared: model weights are cached and verified ahead of the deployment, GPU memory is freed before the next model takes it, and a server restarted halfway picks up where it left off. |
| **Multi-Node GPU Cluster set up in minutes** | One server runs the whole stack; each further GPU server joins with one install command, and you place a model's replicas on the nodes you choose via MCP, UI or API. The control plane is stateless and can run as several instances, with all durable state in PostgreSQL and S3-compatible storage. |

### Unified API gateway

| | |
|---|---|
| **KV-Cache aware Loadbalancer** | All replicas are served behind one OpenAI- and Anthropic-compatible API, routed by the embedded llm-d router by prompt cache and load. Every model gets a real completion request each minute for uptime monitoring. |
| **Fails fast, not slow** | An overloaded model answers at once with a clear error code instead of queueing every client into a timeout. |
| **API keys, single sign-on and audit log** | API keys with token usage per key, roles with single sign-on and an audit log. |

### Full observability

| | |
|---|---|
| **Built-in monitoring with GPU fault alerts** | A Prometheus-compatible metrics stack is built in, with alert rules that catch GPU hardware faults (memory errors, overheating, failing links). |
| **GPU health** | Hardware faults (Xid errors, ECC memory errors, overheating, throttling) are read on every node, and 48 alert rules speak up before a GPU fails outright. |
| **Live monitoring** | GPU, memory, disk, and per-container resource use on every node, and uptime per model, day by day. |
| **Error reports** | A failure the operator cannot fix writes one report package, secrets removed, that you hand to support by its id. |

### Built to run unattended

| | |
|---|---|
| **Recursive self-healing** | The platform heals itself with its own intelligence. No outside AI service is needed, and nothing leaves your network. The system that serves the AI uses that same AI to keep itself running. |
| **Outbound-only GPU servers, airgap ready** | GPU servers only dial out to your control plane, so they need no inbound port and no VPN. Without internet access, it installs and updates from your own mirror. |
| **Resilient downloads** | Model weights and container images download in a queue per node, resume after an interruption, are checked against their digests, and are shared between models that need the same files. |
| **Signed, tested releases with automatic rollback** | Every release is scanned for known vulnerabilities, signed, and installed, updated and rolled back on a clean machine before it is published. On your machines the installer verifies signature and checksum, the platform's main services and every model run without root, and an update goes back on its own if it does not become healthy. |
| **Operable by AI agents through MCP** | An AI agent can operate it through an MCP endpoint, an HTTP API and a command line, guided by built-in step-by-step skills (deploy a model, triage an alert, find out why a model fails), with exactly the permissions you give its key, and every change it makes is recorded in the audit log. People do the same in the admin UI, under the same roles. |

## Development

Set up a new machine once (it installs Go, uv, Node and Docker at pinned versions, so it needs `sudo`):

```bash
sudo dev/setup.sh
```

Then run the whole stack locally:

```bash
./dev/run-dev.sh --fresh      # start the control plane, with a wiped state
./dev/run-dev.sh --status     # what is running, and where
./dev/run-dev.sh --stop       # stop it
dev/gates.sh                  # every quality gate: tests, types, lint, coverage
dev/gates.sh --list           # the gates, to run one: dev/gates.sh <name>
```

`dev/setup.sh --check` changes nothing and lists what is missing. [`DEVELOPMENT.md`](DEVELOPMENT.md) explains the gates and the workflow, and [`CONTRIBUTING.md`](CONTRIBUTING.md) is the path to a first change.

<details>
<summary>What <code>dev/setup.sh</code> installs</summary>

- **Go** at `/usr/local/go` (the version `go.mod` pins, archive digest verified), with `go` and `gofmt` linked into `/usr/local/bin`.
- **System tools** through apt: Docker with its compose plugin, tmux, curl, lsof, unzip, python3, and gcc (the NVML binding is cgo).
- **uv** at `~/.local/bin/uv`; uv provides the Python each project's `requires-python` names.
- **fnm** at `~/.local/share/fnm` with the Node version `.nvmrc` pins, and one block in `~/.bashrc` that activates it.
- **The dependencies** from the lockfiles: `uv sync --locked` for the backend and the API gateway, `npm ci` for the frontend.
- **The pinned quality-gate tools** (`dev/go-quality.sh --lint`).

It ends by proving the result from a fresh login shell, and rerunning it is safe. Open a new terminal (or log in again, for the docker group) before you start. The Dev setup badge above is the same setup, run on a fresh Ubuntu 24.04 in CI.

In a sandbox where `~/.cache` is not writable, the caches are pointed into the workspace; see [`AGENTS.md`](AGENTS.md) (Development machine setup). A GPU dev node needs the machine's NVIDIA driver and userspace libraries; the GPU-host test tier needs real hardware (see [`planes/inference/lifecycle-manager/tests/README.md`](planes/inference/lifecycle-manager/tests/README.md)).

</details>

### Repository layout

| Path | What lives there |
|---|---|
| [`planes/control/`](planes/control/) | The control plane: backend, frontend, API gateway, and its deployment (`deploy/`) |
| [`planes/inference/`](planes/inference/) | The inference node: lifecycle manager, Container admission control, and its build (`deploy/`) |
| [`contracts/`](contracts/) | The gRPC contract between the two planes |
| [`release/`](release/) | The release script, release notes, and the one-line installer |
| [`docs/`](docs/) | Architecture and design documents |
| [`dev/`](dev/) | Machine setup, the local stack, and the quality gates |

## Contributing

Contributions are welcome. Start with [`CONTRIBUTING.md`](CONTRIBUTING.md); [`AGENTS.md`](AGENTS.md) holds the rules every change follows, and [`SECURITY.md`](SECURITY.md) explains how to report a vulnerability.

## License

OnPrem.AI Platform is licensed under the [Business Source License 1.1](LICENSE). It is free to use in production for small companies (less than EUR 1M annual revenue, Affiliates included) and for non-profit use, which includes evaluation and testing by anyone, but not to offer it to others as a competing hosted service. Every other production use needs a commercial license from Onprem Technologies GmbH. Two years after each version is published, that version becomes available under the Apache License 2.0.
