<p align="center">
  <b>The AI cloud you own</b>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="planes/control/frontend/public/img/logos/onprem_logo_text_white.svg">
    <img alt="onprem.ai" src="planes/control/frontend/public/img/logos/onprem_logo_text_black.svg" width="320">
  </picture>
</p>

<p align="center">
  From one server to many: build, scale, and manage a fleet of distributed bare-metal LLM servers with confidence. Hardware-qualified, declarative, deployments, GPU memory booking, full observability, resilient networking, and one unified HA API gateway. Can be fully operated by humans or agents with recursive self-healing capabilities in airgapped environments.
</p>

<p align="center">
  <a href="#quickstart">Quickstart</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="docs/guides/getting-started.md">Docs</a> ·
  <a href="#development">Development</a> ·
  <a href="CONTRIBUTING.md">Contributing</a>
</p>

<div align="center">

[![Latest release](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-release.json&logo=github&logoColor=white)](https://github.com/onprem-ai/platform/releases)
[![Go vulnerabilities](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-go-vulnerabilities.json&logo=go&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Python vulnerabilities](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-python-vulnerabilities.json&logo=python&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Frontend vulnerabilities](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-frontend-vulnerabilities.json&logo=npm&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Image vulnerabilities](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-image-vulnerabilities.json&logo=docker&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/publish.yml)
[![Component tests](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-component-tests-status.json&logo=githubactions&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Machine end-to-end](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-machine-e2e-status.json&logo=ubuntu&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/machine-e2e.yml)
[![Control plane backend coverage](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-control-plane-backend-coverage.json&logo=python&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Control plane frontend coverage](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-control-plane-frontend-coverage.json&logo=vuedotjs&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Inference node coverage](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-inference-node-coverage.json&logo=go&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![API gateway coverage](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-api-gateway-coverage.json&logo=python&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Container admission control coverage](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-container-admission-control-coverage.json&logo=go&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Sonar quality gate](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-sonar-quality-gate.json&logo=sonarqubecloud&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/sonar.yml)
[![Control plane frontend typecheck](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-control-plane-frontend-typecheck.json&logo=typescript&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/component-tests.yml)
[![Dev setup](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/tomas-polach/a86fb4ad5e2ecb21c0a53493264f8e4c/raw/platform-dev-setup-status.json&logo=ubuntu&logoColor=white)](https://github.com/onprem-ai/platform/actions/workflows/dev-setup.yml)

</div>

## What onprem.ai is

onprem.ai is the production layer around inference engines such as vLLM and SGLang, on your own GPU servers. Each model is deployed from a version-controlled container recipe qualified for that exact GPU, with images, weight revisions and engine settings pinned and benchmarks published, and you are told before a deployment starts whether it fits in GPU memory. Each GPU server then reconciles on its own to what you declared: model weights are cached and verified ahead of the deployment, GPU memory is freed before the next model takes it, and a server restarted halfway picks up where it left off. Replicas run across machines behind one OpenAI- and Anthropic-compatible API, routed by the embedded llm-d router by prompt cache and load, and every model gets a real completion request each minute for uptime monitoring. A Prometheus-compatible metrics stack is built in, with alert rules that catch GPU hardware faults (memory errors, overheating, failing links), next to API keys with token usage per key, roles with single sign-on and an audit log. Every release is scanned for known vulnerabilities, signed, and installed, updated and rolled back on a clean machine before it is published; on your machines the installer verifies signature and checksum, the platform's main services and every model run without root, and an update goes back on its own if it does not become healthy. GPU servers only dial out to your control plane, so they need no inbound port and no VPN; without internet access, it installs and updates from your own mirror. An AI agent can operate it through an MCP endpoint, an HTTP API and a command line, guided by built-in step-by-step skills (deploy a model, triage an alert, find out why a model fails), with exactly the permissions you give its key, and every change it makes is recorded in the audit log; people do the same in the admin UI, under the same roles.

## Where to read next

- **Install:** [installing the control plane](https://www.onprem.ai/en/platform/docs/guides/installation/control-plane-installation/) and [adding an inference node](https://www.onprem.ai/en/platform/docs/guides/installation/inference-node-installation/), for the newest release.
- **Documentation:** [onprem.ai/en/platform/docs](https://www.onprem.ai/en/platform/docs/), the documentation of the newest release; for agents, every page as Markdown in its [llms.txt](https://www.onprem.ai/en/platform/docs/llms.txt).
- **Releases:** [onprem.ai/en/platform/releases](https://www.onprem.ai/en/platform/releases/), every release with what changed, what to do after the update, and its software bills of materials.
- **Models:** [onprem.ai/en/ai-llm-models](https://www.onprem.ai/en/ai-llm-models/), the models you can deploy. Each one is defined as a deploy profile in the official catalog, [onprem-ai/deployment-catalog](https://github.com/onprem-ai/deployment-catalog).
- **Source code:** this repository. The design documents are in [docs/](docs/).


| | Step | What happens |
|---|---|---|
| **01** | Install | One command sets up the control plane, and one command per GPU machine makes it an inference node. |
| **02** | Deploy | Pick a model from a catalog, choose its replicas on one or more inference nodes. The weights download to each node. |
| **03** | Serve | Call the model through one OpenAI-compatible API, with your own API keys. |

## Quickstart

On a Linux machine with Docker, or a Mac with Docker Desktop:

```bash
curl -fsSL https://get.onprem.ai/platform | sh
```

That installs the control plane and makes the same machine an inference node connected to it. Open the address it prints and create the first administrator. The installer runs as your user for the checks and downloads. Before the steps that need root, it says what it installs as root and why, and asks for `sudo` once. `| sudo sh` also works, for scripts that run as root.

| To install | Command |
|---|---|
| The control plane and an inference node (one machine) | `curl -fsSL https://get.onprem.ai/platform \| sh` |
| The control plane only | `curl -fsSL https://get.onprem.ai/control-plane \| sh` |
| Another inference node | `curl -fsSL https://get.onprem.ai/node \| sh -s -- --control-plane-gateway-address HOST[:PORT]` |

The *Add inference node* dialog on the Servers page hands you the last command with the address filled in. `--release 5.7.1` installs one exact release on a new machine.

> **Requirements:** the control plane needs Docker (x86-64 or ARM64), 4 CPU cores, 8 GB of RAM and about 1 GB of disk; the first install downloads about 450 MB. An inference node needs the GPU's driver, 4 GB of RAM for its software plus the host RAM of the models it runs, and outbound access to the control plane, nothing more.

After the install, everything happens in the control plane: deploying, updating, restarting, diagnosing. You never have to log in to an inference node again. The control plane updates itself from its Updates page, one step at a time as the release server names it, and goes back to the previous version on its own if a new one does not become healthy; its inference nodes are updated from there too. More in [Installing and updating the control plane](docs/guides/installation/control-plane-installation.md).

## Features

### Deploy with confidence

| | |
|---|---|
| **Declarative, hardware-qualified profiles** | A deploy profile says exactly which model, engine, and GPU it is qualified for, and how much GPU memory and disk it needs. Model catalogs ship ready-made profiles for vLLM and SGLang. |
| **GPU memory booking** | Every replica books its GPU memory. A deploy checks each chosen GPU against what is booked and what is measured, other programs included, and says before it starts if a model will not fit. |
| **Desired state, reconciled** | The control plane declares what should run; each inference node converges to it on its own. Replicas are replaced in the right order, GPU memory is freed before the next model takes it, and a node restarted halfway through picks up where it left off. |
| **Scale across machines** | One model runs as several replicas, on one or more inference nodes, behind one model name. |

### Unified API gateway

| | |
|---|---|
| **One API for every model** | OpenAI- and Anthropic-compatible routes (chat, completions, embeddings, messages), so existing apps and SDKs work unchanged. |
| **Load across replicas** | Requests are spread over every running replica of a model, wherever it runs. |
| **Fails fast, not slow** | An overloaded model answers at once with a clear error code instead of queueing every client into a timeout. |
| **Keys and usage** | API keys per team or app, token usage per key and per model, and a playground in the browser. |

### Full observability

| | |
|---|---|
| **Live monitoring** | GPU, memory, disk, and per-container resource use on every node, and uptime per model, day by day. |
| **GPU health** | Hardware faults (Xid errors, ECC memory errors, overheating, throttling) are read on every node, and 48 alert rules speak up before a GPU fails outright. |
| **Error reports** | A failure the operator cannot fix writes one report package, secrets removed, that you hand to support by its id. |
| **Audit log** | Every change, and every refused attempt, recorded with who did it. |

### Built to run unattended

| | |
|---|---|
| **Recursive self-healing** | The platform heals itself with its own intelligence. No outside AI service is needed, and nothing leaves your network. The system that serves the AI uses that same AI to keep itself running. |
| **Self-healing connectivity** | Inference nodes only dial out, so no firewall rule, public address, or VPN is needed. A dropped connection is rebuilt on its own, retrying, then switching to another control-plane address. Models keep serving meanwhile, and the node delivers what happened, in order, once it is back. |
| **Resilient downloads** | Model weights and container images download in a queue per node, resume after an interruption, are checked against their digests, and are shared between models that need the same files. |
| **Updates from the browser** | Update the control plane and every inference node from the UI. Each keeps its previous version and goes back to it on its own if the new one does not become healthy. |
| **Agent access** | An MCP endpoint gives AI agents the control plane's own operations, from reading a node's state to deploying a model, acting as the operator they work for through that operator's control plane API keys. |

## How it works

```
                ┌─────────────────────────────────────────────┐
 browser ──────►│                CONTROL PLANE                │◄────── your apps
 (UI, admin)    │  UI · API · API gateway (OpenAI-compatible) │  (OpenAI API)
                │  PostgreSQL · object storage · metrics      │
                └─────────────────────────────────────────────┘
                      ▲               ▲               ▲
                      │   outbound only: management, model traffic, metrics
                ┌─────┴──────┐  ┌─────┴──────┐  ┌─────┴──────┐
                │ inference  │  │ inference  │  │ inference  │
                │   node     │  │   node     │  │   node     │
                │ GPUs, vLLM │  │            │  │            │
                │ SGLang, …  │  │            │  │            │
                └────────────┘  └────────────┘  └────────────┘
```

- **The control plane** holds the desired state and the UI. It runs as a set of containers under Docker Compose and keeps no state of its own on disk: PostgreSQL, object storage and the metrics store hold it.
- **An inference node** is one machine with GPUs, and it follows the familiar per-machine agent pattern of the Kubernetes kubelet or the Nomad client: it registers with the control plane over its own outbound connection, receives the desired state, reconciles the model containers on its own machine (downloads the weights, starts the containers, checks their health), reports back, and keeps running and serving if the control plane is unreachable.
- **Every connection starts at the inference node.** It dials out to the control plane: two gRPC connections for management and the model traffic, and one for its metrics. See [inference mesh connectivity](docs/architecture/inference-mesh-connectivity.md).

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

In a sandbox where `~/.cache` is not writable, the caches are pointed into the workspace; see [`CLAUDE.md`](CLAUDE.md) (Development machine setup). A GPU dev node needs the machine's NVIDIA driver and userspace libraries; the GPU-host test tier needs real hardware (see [`planes/inference/lifecycle-manager/tests/README.md`](planes/inference/lifecycle-manager/tests/README.md)).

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

## Design principles

- **Install once, operate from the control plane.** Every capability after the first install (configuration, deployment, diagnostics, upgrade, rollback) is reachable from the control plane. A feature that works only when someone runs a command on an inference node is not finished. A local command may exist beside it, and for diagnostics it is valuable.
- **Outbound connections only.** Inference nodes open every connection. No per-site router changes, inbound firewall rules, or public addresses.
- **The control plane decides, the inference node acts.** The control plane declares the desired state and judges what it sees; the inference node applies it and reports progress, readiness, and failures. Observability follows the same split: see [metrics and observability](docs/architecture/metrics-and-observability.md).
- **One release, one version.** The control plane and the inference nodes ship together, and the major version is their compatibility promise.

The full set is in [`docs/architecture/design-principles.md`](docs/architecture/design-principles.md), and the limits on every connection are mapped in [timeouts and liveness](docs/architecture/timeouts-and-liveness.md).

## Contributing

Contributions are welcome. Start with [`CONTRIBUTING.md`](CONTRIBUTING.md); [`CLAUDE.md`](CLAUDE.md) holds the rules every change follows, and [`SECURITY.md`](SECURITY.md) explains how to report a vulnerability.

## License

OnPrem.AI Platform is licensed under the [Business Source License 1.1](LICENSE). It is free to use in production for small companies (less than EUR 1M annual revenue, Affiliates included) and for non-profit use, which includes evaluation and testing by anyone, but not to offer it to others as a competing hosted service. Every other production use needs a commercial license from Onprem Technologies GmbH. Two years after each version is published, that version becomes available under the Apache License 2.0.
