# Compose-first deployment and target rendering

Status: proposal. The compose file an inference node runs today, and the subset it
accepts, ignores and refuses, are in
[`compose-subset.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/compose-subset.md). This
proposal keeps what is not built: rendering the same file to other targets.

## Decision

A container-based Inference Deployment Profile should be able to store a real
`compose.yaml` as its executable service topology. `ai-deploy.yaml` remains the profile's
metadata, artifact, hardware, interface, and qualification document and points to the
Compose file.

The Compose file is not arbitrary Compose. A profile claiming portability uses a strict,
versioned **AI Deploy Compose subset**. The reference tooling validates that subset and
can render it to:

- Docker Compose for local execution;
- a Kubernetes Pod/Deployment/Service;
- KServe `InferenceService` where its constraints permit; and
- this platform's inference service replica desired-state contract.

This gives contributors a familiar file they can inspect and run while retaining a
machine-translatable contract. It also handles multi-container inference workloads
without forcing container topology into the already metadata-heavy marker.

## Why store Compose rather than only generate it

A real Compose file provides immediate value:

- `docker compose config` gives contributors familiar validation and inspection;
- multi-container dependencies, networks, volumes, commands, and health checks are
  visible in one standard format;
- runtime developers can reproduce a deployment without installing Kubernetes;
- Dockerfiles and local runtime modifications sit naturally beside it;
- IDEs and existing Compose tooling understand it; and
- the file remains useful outside this platform.

A custom container graph embedded entirely in `ai-deploy.yaml` would largely reinvent
Compose and then require custom tooling before a contributor could run anything.

## Why not accept unrestricted Compose

General Docker Compose cannot be translated reliably or safely to Kubernetes. Examples
include:

- bind mounts to arbitrary host paths;
- `build`, privileged mode, host networking, arbitrary devices, and Docker socket access;
- container names and cross-project external networks;
- restart and update semantics that do not map directly to controllers;
- `depends_on` startup conditions that Kubernetes does not implement directly;
- Compose services having separate network namespaces while containers in one Kubernetes
  Pod share a network namespace; and
- GPU requests, secrets, shared memory, and health checks having different target
  representations.

Therefore “machine-translatable” means every accepted field has defined target semantics.
A field is ignored only when running without it changes neither what a container does
nor what it may access, and the checker names it; every other unsupported field is
refused.

## Profile layout

```text
profile-root/
├── ai-deploy.yaml
├── compose.yaml
├── .env.example
├── runtime/
│   ├── pipeline/
│   │   └── Dockerfile
│   └── vlm/
│       └── patches/
├── container-files/
├── journal/
└── benchmarks/
```

The marker connects deployment topology to model artifacts, hardware, and interfaces:

```yaml
$schema: https://schemas.onprem.ai/ai-deploy-profiles/v1/ai-deploy.schema.json
display:
  name: PaddleOCR-VL 1.5
  short_description: Structured document parsing with a pipeline and VLM sidecar.
model:
  # Immutable weights omitted here.
  ...
hardware:
  gpu:
    product: nvidia-rtx-pro-6000-blackwell
    count: 1
    memory_bytes_per_device: 8589934592
runtime:
  engine: paddleocr
  compose: compose.yaml
```

`runtime.compose` is relative to the profile root. It is fixed by the Git source revision.
The profile digest still covers only the exact marker bytes, as decided elsewhere; the
source revision identifies the exact Compose file.

## AI Deploy Compose subset

The subset is described in
[`compose-subset.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/compose-subset.md). For
other targets, the subset may need fields an inference node does not run today
(startup dependencies, restart policy, a read-only root filesystem). Each is added to
the subset only with its meaning on every target.

`ipc: host` deserves special handling. Some inference engines currently need it, but it
weakens isolation and does not map cleanly to every target. Prefer bounded shared-memory
volumes. If host IPC remains necessary, represent it as an explicit profile requirement
and portability limitation rather than accepting arbitrary Compose `ipc` values.

## Extensions

Compose supports extension fields beginning with `x-`. The format uses one reserved
namespace, `x-ai-deploy`, described in
[`compose-subset.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/compose-subset.md): a
volume's weights role, and a service's liveness check of another service. Extensions
must be few, typed, and target-neutral. They must not become a hidden Kubernetes
PodSpec. If extension fields grow to reproduce Kubernetes, the abstraction has failed.

## Multi-container semantics

One profile replica is one **workload group**, on an inference node today and on every
other target. Every Compose service in the file belongs to that group:

- scheduled together on one machine;
- started and stopped as one unit;
- connected through a private network;
- allocated the profile's GPUs as declared per service;
- reached from outside only through the API gateway, on the ports the marker names with
  `container` and `port` (for client requests, and for the engine event
  streams the platform reads); and
- replaced together.

This matches the existing PaddleOCR-VL deployment: a public pipeline container and a VLM
sidecar must share lifecycle and GPU capacity.

Supporting independent service scaling or placement would turn the format into a general
application orchestrator. That is out of scope for version 1 and should use separate
profiles or a higher-level application description.

## The networking mismatch

Docker Compose services reach each other through service DNS names, while containers
rendered into one Kubernetes Pod reach each other through `localhost`. The PaddleOCR-VL
profile configures its pipeline to call `http://vlm:8090`, which works under Compose and
on an inference node but not in a shared Kubernetes Pod.

Do not solve this with target-specific copies of the entire deployment. Define logical
service endpoint variables generated by the renderer:

```yaml
services:
  pipeline:
    environment:
      VLM_ENDPOINT: ${AI_DEPLOY_ENDPOINT_VLM}
```

The tool materializes:

```text
Docker Compose: http://vlm:8090
Kubernetes pod: http://127.0.0.1:8090
```

A container file such as a pipeline configuration reads `VLM_ENDPOINT`. This is a small portable
abstraction over a genuine target difference. Hard-coded `localhost` dependencies cause
the portability validator to reject a Compose portability claim unless the service uses
an explicitly supported shared-network mode.

## Startup and failure coupling

The current PaddleOCR-VL catalog entry contains an important behavior that plain Compose
does not fully describe:

- the pipeline waits for the VLM sidecar;
- if the sidecar remains dead, the pipeline must also restart to release GPU memory; and
- replacement uses stop-before-start to prevent VRAM overlap.

These are deployment semantics, not incidental shell code. The portable model needs:

- readiness dependencies;
- liveness checks that may target another logical service;
- restart/failure coupling for the workload group;
- stop-before-start replacement; and
- GPU-memory drain policy.

Compose rendering can implement readiness through `depends_on: condition:
service_healthy` plus service retry behavior. Kubernetes rendering can use probes and
workload-level restart semantics. The inference node's reconciler can apply its existing
replacement and VRAM drain policy. If a target cannot preserve a declared behavior, the
renderer refuses that target.

## Artifact and volume handling

A directly runnable Compose file cannot know where every operator stores model weights.
Use named logical volumes in Compose and bind them to model artifacts in `ai-deploy.yaml`.
The reference command materializes a generated override file rather than editing the
profile:

```text
ai-deploy up ./profile-root
```

Conceptually it performs:

1. validate the marker and Compose subset;
2. resolve/download immutable artifacts;
3. select a compatible local hardware product and configuration;
4. generate an ephemeral `.env` and Compose override with local paths, ports, and GPU
   allocation;
5. run `docker compose` with the base and generated override; and
6. preserve complete sanitized errors from acquisition, rendering, and Compose.

A knowledgeable user can inspect the generated configuration with:

```text
ai-deploy compose render ./profile-root
```

The checked-in `.env.example` documents optional user inputs but contains no secrets.
Generated `.env` and overrides are scratch artifacts and must not be committed.

## GPU semantics

How a compose file reserves GPUs, and what a deploy writes in their place, is in
[`compose-subset.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/compose-subset.md). Other
targets express the same reservation in their own terms (a Kubernetes device request,
a KServe resource limit); the profile names the GPU count once, as Compose spells it.

## Rendered files

Generated Compose/Kubernetes/KServe files are build artifacts, not normative sources.
Normally do not commit them into each profile because they drift from the marker and
Compose topology.

For debugging or demonstration, a profile may include target examples under:

```text
rendered-examples/
├── compose.yaml
└── kserve.yaml
```

They are explicitly non-normative and CI should regenerate and compare them. The importer
never chooses a rendered example over the canonical marker plus Compose file.

## Translation guarantees

A profile must declare target support based on validation, not optimism:

- **schema-valid:** marker and Compose subset are valid;
- **renderable:** the reference renderer can produce the target representation;
- **verified:** the rendered target was actually started and passed conformance checks;
- **benchmarked:** a benchmark record exists for that target and profile digest.

Machine translation guarantees structural semantics, not equal performance. A benchmark
run on Docker Compose is not automatically a Kubernetes benchmark even when both are
rendered from the same profile.

## Consequences

### Advantages

- excellent local contributor experience;
- natural multi-container support;
- less custom deployment syntax;
- inspectable and mostly directly runnable profiles;
- one topology can feed Compose, Kubernetes, KServe, and the inference node; and
- current complex OCR deployments fit without flattening them into one container.

### Costs

- the subset and renderer become substantial specification work;
- networking, startup, probe, and GPU semantics need precise definitions;
- some Compose features must fail validation;
- some Kubernetes features cannot be represented; and
- target-specific verification remains necessary.

These costs are preferable to either pretending arbitrary Compose is portable or storing
several hand-maintained deployment manifests that silently drift apart.

## Initial implementation test cases

The specification repository should include complete, CI-validated examples that also
act as renderer conformance fixtures. Before committing to the subset, prove lossless
rendering for:

1. one-container vLLM text generation with external model weights;
2. PaddleOCR-VL's two-container pipeline/VLM sidecar, shared GPU, startup dependency,
   cross-container liveness coupling, and shared memory;
3. audio transcription with multipart input and workload-appropriate metrics;
4. FLUX image generation with a custom runtime image, generated binary output, and
   resolution/step configurations;
5. llama.cpp as a direct process;
6. PP-OCRv6 with two independently mounted model artifacts; and
7. Lightricks LTX audio/video generation once tested on hardware where it is supported,
   or as an explicitly unsupported negative fixture.

PaddleOCR-VL is the decisive translation test. If the format cannot represent its
lifecycle correctly in both Compose and Kubernetes, it is not yet a portable
multi-container deployment format. See
[`tooling-and-repositories.md`](tooling-and-repositories.md#normative-examples-and-conformance-fixtures)
for the example layout and coverage expectations.
