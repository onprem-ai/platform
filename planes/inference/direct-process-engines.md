# Direct-process inference engines

Status: design proposal, 2026-09-02

## Purpose and scope

The inference plane supports two execution classes:

- **Container:** the control plane specifies an image, command, environment, mounts, devices, ports, and health checks. The lifecycle manager runs that specification through a generic container executor. It does not detect or understand the engine inside the container.
- **Direct process:** the lifecycle manager integrates with software installed on the host. It must detect the engine, determine its capabilities, translate desired state into engine-specific operations, and observe its state.

This document applies only to direct-process execution. Container engine choices such as vLLM, SGLang, or TensorRT-LLM belong in control-plane catalog entries and typed container-replica specifications.

Direct-process integration includes both supervised executables such as `llama-server` and independently running host services such as Ollama or LocalAI.

## Engine support priorities

The table lists all direct-process engines currently identified for integration. Priority describes product order, not current implementation status.

- **A:** primary support; design and implement first.
- **B:** planned specialist support after the primary adapters are stable.
- **C:** evaluate and implement according to customer demand.
- **D:** compatibility only; do not invest without a concrete requirement.

| Order | Priority | Engine | Integration | OS | Hardware | Acceleration backends | Status |
|---:|:---:|---|---|---|---|---|---|
| 1 | A | llama.cpp | Supervised executable | Linux, macOS, Windows | CPU, Apple Silicon, NVIDIA GPU, AMD GPU, Intel GPU | Metal, CUDA, ROCm/HIP, Vulkan, SYCL | First implementation target |
| 2 | A | Ollama | Delegated host runtime | Linux, macOS, Windows | CPU, Apple Silicon, NVIDIA GPU, AMD GPU | Metal, CUDA, ROCm/HIP, Vulkan | Planned |
| 3 | A | LocalAI | Delegated host runtime | Linux, macOS, Windows | CPU, Apple Silicon, NVIDIA GPU, AMD GPU, Intel GPU/NPU | Metal, CUDA, ROCm/HIP, Vulkan, SYCL, OpenVINO | Planned |
| 4 | A | MLX-LM | Supervised executable | macOS | Apple Silicon | Metal | Planned |
| 5 | B | vLLM | Supervised executable | Linux, macOS | CPU, Apple Silicon, NVIDIA GPU, AMD GPU, Intel GPU | Metal, CUDA, ROCm/HIP, Intel XPU | Planned specialist adapter |
| 6 | B | SGLang | Supervised executable | Linux, macOS | CPU, Apple Silicon, NVIDIA GPU, AMD GPU, Intel GPU | Metal, CUDA, ROCm/HIP, Intel XPU | Planned specialist adapter |
| 7 | B | OpenVINO Model Server | Supervised executable or delegated host runtime | Linux, Windows | CPU, Intel GPU/NPU | OpenVINO | Planned specialist adapter |
| 8 | B | TensorRT-LLM | Supervised executable | Linux, Windows | NVIDIA GPU | CUDA | Planned specialist adapter |
| 9 | C | llama-box | Supervised executable | Linux, macOS, Windows | CPU, Apple Silicon, NVIDIA GPU, AMD GPU, Intel GPU | Metal, CUDA, ROCm/HIP, Vulkan, SYCL | Evaluate |
| 10 | C | Infinity | Supervised executable | Linux, macOS, Windows | CPU, Apple Silicon, NVIDIA GPU, AMD GPU | Metal, CUDA, ROCm/HIP | Evaluate |
| 11 | C | whisper.cpp | Supervised executable | Linux, macOS, Windows | CPU, Apple Silicon, NVIDIA GPU, AMD GPU | Metal, CUDA, ROCm/HIP, Vulkan | Evaluate |
| 12 | C | faster-whisper | Supervised executable | Linux, macOS, Windows | CPU, Apple Silicon, NVIDIA GPU | CUDA | Evaluate |
| 13 | C | stable-diffusion.cpp | Supervised executable | Linux, macOS, Windows | CPU, Apple Silicon, NVIDIA GPU, AMD GPU, Intel GPU | Metal, CUDA, ROCm/HIP, Vulkan, SYCL | Evaluate |
| 14 | C | ComfyUI | Delegated host runtime | Linux, macOS, Windows | CPU, Apple Silicon, NVIDIA GPU, AMD GPU, Intel GPU | Metal, CUDA, ROCm/HIP, Intel XPU | Evaluate |
| 15 | D | Hugging Face TGI | Supervised executable | Linux | CPU, NVIDIA GPU, AMD GPU, Intel GPU | CUDA, ROCm/HIP, Intel XPU | Compatibility only; upstream is archived and in maintenance mode |

An engine running inside an onprem.ai-managed container is outside this table. It is handled by the generic container executor even when the same engine also has a direct-process adapter.

## Control model

onprem.ai provides one control-plane UI and one desired-state model across supported host engines. Users select, acquire, load, unload, start, stop, and remove models through onprem.ai. They do not need to use an engine-specific UI.

PostgreSQL is authoritative for control-plane desired state. The lifecycle manager reconciles that state with the selected engine on an inference node.

An engine can manage internal processes, caches, or model files. This does not make its state authoritative. Its adapter translates onprem.ai desired state into engine-specific operations and reports the observed result.

Manual engine-side changes are drift. The adapter reports them and applies the configured reconciliation policy. It must not silently claim that desired state was applied.

The lifecycle manager does not install engines implicitly. Direct-process engines are independently installed, versioned, approved, upgraded, and rolled back.

## Direct-process integration types

### Supervised executable

The lifecycle manager starts one or more engine processes for an inference service replica. It owns:

- executable and version validation;
- command arguments and environment;
- process identity and persistence;
- allocated ports and compute devices;
- readiness and liveness checks;
- stdout and stderr capture: the last 2000 lines, which an operator follows live from the control plane (the replica's live logs), and the stderr tail that explains an engine that exited. An engine adopted after a lifecycle manager restart has no pipes to read, so its output cannot be followed until the replica restarts;
- graceful shutdown and forced termination;
- restart recovery and orphan cleanup.

Examples include `llama-server` and `mlx_lm.server`.

### Delegated host runtime

A separately running host service owns its internal workers, model store, and process lifecycle. The lifecycle manager controls it through a supported local API or CLI.

Examples include Ollama and LocalAI.

Delegation does not bypass onprem.ai. The control plane remains the user-facing management surface and desired-state authority. The adapter owns translation, observation, drift detection, and error reporting.

## Required adapter behavior

Each adapter implements only operations supported by its engine and reports capabilities explicitly.

```text
probe
  Find the executable or local service endpoint.
  Report version, installation identity, health, and access method.

discover
  Report available models, loaded models, active replicas, endpoints, and capabilities.

prepare
  Validate model format, compatibility, arguments, resources, and writable paths.

acquire_model
  Download, import, register, or delegate acquisition as configured.

start_or_load
  Start a supervised process or ask a delegated runtime to load a model.

inspect
  Report readiness, runtime identity, resource use, endpoint, and errors.

stop_or_unload
  Stop serving the model and wait for process exit and resource release.

remove_model
  Remove engine-owned model data only when desired state and retention policy permit it.

recover
  Reassociate persisted replicas after lifecycle-manager or host restart.
```

All operations must be asynchronous, cancellable where practical, idempotent, and bounded by timeouts. Errors must retain actionable sanitized details.

## Engine identity

Engine IDs are stable strings, not a closed Protobuf enum:

```text
llama_cpp
ollama
localai
mlx_lm
vllm
sglang
openvino_model_server
tensorrt_llm
llama_box
infinity
whisper_cpp
faster_whisper
stable_diffusion_cpp
comfyui
hugging_face_tgi
```

Future host-engine adapters can add IDs without changing the execution-provider interface.

An observed installation includes:

```text
engine_id
engine_version
integration_type          supervised_executable | delegated_host_runtime
executable_path           optional
service_endpoint          optional
installation_id
supported_model_formats
supported_accelerators
capabilities
health
```

Do not infer compatibility from the engine name alone. Capabilities depend on engine version, build flags, installed extensions, hardware, and model.

## Capabilities

Adapters can report capabilities such as:

```text
chat_completion
text_completion
responses
embeddings
reranking
multimodal
tool_calling
structured_output
continuous_batching
multi_device
model_pull
model_import
model_load
model_unload
model_remove
```

Accelerator backends are reported separately:

```text
cpu
metal
cuda
rocm
vulkan
intel_xpu
openvino
```

Capability reporting determines whether a desired inference service replica is valid before the lifecycle manager attempts to start or load it.

## llama.cpp

The first complete adapter targets `llama-server`.

The adapter will:

- detect the executable and parse build and version information;
- identify compiled acceleration backends;
- accept local, verified GGUF model paths;
- allocate a loopback address and port;
- start one managed server process per replica;
- use engine health and model endpoints for readiness;
- preserve stdout and stderr diagnostics;
- stop gracefully, then force termination after a timeout;
- wait for compute allocation release and VRAM drain;
- recover or clean up persisted process state after restart.

The first reconciliation slice downloads and verifies one GGUF model, starts `llama-server`, reports readiness, and stops cleanly. Inference routing through the separate inference tunnel follows.

## Ollama

Ollama is a delegated host runtime. It remains independently installed and owns its daemon, workers, and model store. The adapter uses its local API to:

- verify runtime version and health;
- list locally available models;
- pull models with progress reporting;
- inspect loaded models and their expiration and memory data;
- load or keep a model resident;
- unload a model;
- delete a model when retention policy permits;
- route supported inference requests.

The adapter maps the onprem.ai model resource ID to an immutable Ollama model digest where available. Mutable tags alone are insufficient for applied-state confirmation.

If an operator changes Ollama directly, the adapter reports drift and reconciles according to policy. The Ollama UI or CLI is not the authoritative onprem.ai management path.

An Ollama instance started as an onprem.ai container replica is not covered by this adapter. It remains an ordinary container workload unless the product explicitly adds nested delegated management for that replica.

## LocalAI

LocalAI is a delegated host runtime. The adapter uses its discovery, model-management, and backend-monitor APIs to:

- inspect runtime version and capabilities;
- list installed and available models;
- install or import model configurations;
- monitor installation progress;
- preload a model backend;
- inspect backend health and memory use;
- shut down a model backend;
- remove model configuration and data when permitted;
- route supported inference APIs.

LocalAI can internally select llama.cpp, vLLM, MLX, audio, image, or other backends. onprem.ai records both the outer engine ID `localai` and the observed delegated backend when LocalAI exposes it.

The adapter must avoid double management. For a LocalAI-managed model, onprem.ai delegates internal backend processes and model layout to LocalAI instead of starting those processes directly.

A LocalAI instance started as an ordinary container replica does not require this host-runtime adapter.

## MLX-LM

MLX-LM is a supervised executable for Apple Silicon. The adapter targets `mlx_lm.server` in an independently installed and approved Python environment.

The adapter will:

- detect the executable and MLX-LM version;
- verify Apple Silicon and Metal availability;
- validate an MLX-compatible local model directory;
- start the server on an allocated loopback port;
- inspect readiness and supported API features;
- stop and recover the process through the common supervisor.

The lifecycle manager does not add MLX-LM to its own PEX environment. Engine dependencies remain isolated from lifecycle-manager dependencies.

## Model ownership

Each desired model declares one acquisition mode:

```text
onprem_managed
  onprem.ai downloads, verifies, stores, and passes a local model path.

engine_managed
  The adapter asks the host engine to pull or import the model and verifies the resulting identity or digest.

external
  The model already exists outside onprem.ai. The adapter validates and references it without deleting it.
```

Ownership controls deletion:

- `onprem_managed`: onprem.ai can remove its managed files according to retention policy.
- `engine_managed`: the adapter can request engine-side deletion according to retention policy.
- `external`: onprem.ai must not delete the model data.

`llama.cpp` and MLX-LM normally use `onprem_managed` or `external`. Ollama and LocalAI normally use `engine_managed` or `external`.

## API normalization

Host-engine HTTP APIs are not assumed to be identical. The inference gateway exposes the supported onprem.ai OpenAI- and Anthropic-compatible contracts. The direct-process adapter or gateway translation layer handles known engine differences.

Unsupported features fail before scheduling where possible. They are not silently ignored.

Management requests to delegated host runtimes remain local to the inference node. Inference traffic uses the separate inference tunnel. Metrics remain on their separate metrics connection.

## First implementation boundary

The first implementation adds:

1. a direct-process engine-provider interface;
2. installation and capability discovery shown by `onprem-ai-node engines list`;
3. a shared process supervisor for executable-based engines;
4. a complete llama.cpp adapter;
5. tests with a fake executable and HTTP readiness endpoint;
6. an interface that permits Ollama and LocalAI adapters without special cases in reconciliation.

Ollama and LocalAI follow as explicit host-runtime integrations. Their internal lifecycle management is delegated, but their user-facing model lifecycle remains controlled through onprem.ai.

## References

- [llama.cpp](https://github.com/ggml-org/llama.cpp)
- [llama.cpp server](https://github.com/ggml-org/llama.cpp/tree/master/tools/server)
- [MLX-LM server](https://github.com/ml-explore/mlx-lm/blob/main/mlx_lm/SERVER.md)
- [Ollama API](https://docs.ollama.com/api/introduction)
- [LocalAI API discovery](https://localai.io/docs/features/api-discovery/)
- [LocalAI backend monitor](https://localai.io/docs/features/backend-monitor/)
