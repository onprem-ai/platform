# Hardware providers

Status: design proposal, 2026-09-01

## Purpose

The inference plane must not assume that all compute devices are NVIDIA GPUs. It must support different processors, memory models, operating systems, drivers, telemetry APIs, and inference engines through explicit providers.

This document ranks common LLM inference hardware and proposes provider boundaries for discovery, telemetry, allocation, and execution.

## Hardware priority

There is no authoritative global popularity dataset for self-hosted LLM inference. This order is a practical product priority based on ecosystem adoption, Hugging Face support, inference-engine support, and relevance to on-premises installations.

| Priority | Hardware family | Common environments | Principal software stacks | Initial support target |
|---|---|---|---|---|
| 1 | NVIDIA GPU | Linux workstations and servers; public clouds | CUDA, NVML, vLLM, SGLang, TensorRT-LLM, llama.cpp | Full container and direct-process support |
| 2 | CPU | All hosts; x86-64 and ARM64 | llama.cpp, OpenVINO, Transformers, vLLM CPU | Portable fallback and small quantized models |
| 3 | Apple Silicon GPU | M-series Macs and Mac Studios | Metal, MLX/MLX-LM, llama.cpp, Core ML, vLLM-Metal | Native macOS direct-process support |
| 4 | AMD GPU | Linux workstations and servers | ROCm, AMD SMI, vLLM, SGLang, TGI | Container and direct-process support |
| 5 | Intel GPU and NPU | Intel workstations, edge systems, and servers | oneAPI Level Zero, OpenVINO, Intel XPU | Direct process first; containers where supported |
| 6 | Intel Gaudi HPU | Dedicated datacenter servers and selected clouds | SynapseAI, Optimum Habana, TGI, vLLM plugin | Optional datacenter provider |
| 7 | Google TPU | Google Cloud and specialized installations | XLA, JAX, PyTorch/XLA, TPU inference runtimes | Optional environment-specific provider |
| 8 | AWS Inferentia/Trainium | AWS instances | Neuron, Optimum Neuron, TGI, vLLM integrations | Optional cloud-specific provider |
| 9 | Other accelerators | Regional or specialized deployments | Ascend CANN, Groq, Cerebras, SambaNova, Tenstorrent, Rebellions, Cambricon, IBM Spyre | External provider interface after core providers stabilize |

Hugging Face documents NVIDIA CUDA, AMD ROCm, Apple Metal, Intel XPU, Intel Gaudi, CPU, Google TPU, and AWS Neuron support across Transformers and inference integrations. Hugging Face now recommends engines such as vLLM, SGLang, llama.cpp, and MLX instead of treating one serving engine as universal.

## Important platform differences

### NVIDIA

NVML is the preferred programmatic source. It provides stable device handles by UUID or PCI address and exposes memory, utilization, power, temperature, health-related data, and MIG topology. `nvidia-smi` is useful as a fallback, but NVIDIA states that its textual output is not guaranteed to remain backward compatible.

### AMD

AMD SMI is the preferred source for supported Linux systems. It discovers AMD devices and reports static information, memory, utilization, temperature, power, processes, and topology. AMD recommends its Python or C++ library rather than parsing CLI output. AMD SMI requires the AMD driver and supports Linux bare-metal and Linux guest environments.

### Apple Silicon

Apple GPUs use unified memory rather than independent VRAM. Metal exposes devices, `recommendedMaxWorkingSetSize`, and `currentAllocatedSize`, but these values do not have the same meaning as dedicated VRAM capacity and global VRAM use on a discrete GPU. The provider must report a unified-memory model and must not label all system memory as VRAM.

Metal access requires a native macOS process. A lifecycle manager inside Docker Desktop runs in a Linux virtual machine and cannot use the host Metal GPU. Apple Silicon inference therefore uses the direct-process execution class with preinstalled MLX-LM, llama.cpp, Core ML, or another Metal-capable engine.

### Intel

Intel Level Zero Sysman exposes device enumeration and system-management domains for memory, engines, power, temperature, reliability, and subdevices. OpenVINO exposes CPU, GPU, and NPU inference devices and can select or combine devices. Intel GPU tiles and NPUs must remain distinct resources rather than being reduced to one GPU count.

### CPU

CPU is an executable compute target, not an accelerator. It is always represented in host inventory and can be exposed as a schedulable compute device when an installed engine supports CPU inference. NUMA topology and effective memory limits matter on larger servers. `hwloc` is a possible portable topology source, but normal OS APIs are sufficient for the first implementation.

## Canonical hardware inventory

The lifecycle manager normalizes host inventory into one strict Pydantic model. The same typed structure crosses the Protobuf boundary, is persisted by the control plane, and is returned to the frontend.

```text
NodeHardwareInventory
├── schema_version
├── observed_at
├── operating_system
│   ├── id                       optional kebab-case canonical ID
│   ├── name                     optional
│   ├── version                  optional
│   ├── build_id                 optional
│   ├── architecture             optional
│   ├── description              optional opaque diagnostic value
│   ├── kernel_name              optional
│   ├── kernel_version           optional
│   ├── libc_name                optional
│   └── libc_version             optional
├── system
│   ├── vendor                   optional kebab-case canonical ID
│   ├── model                    optional kebab-case canonical ID
│   ├── model_identifier         optional raw vendor identifier
│   ├── display_name             optional
│   ├── sku                      optional
│   ├── environment_type         optional: physical | virtual-machine | container
│   ├── identity_source          optional
│   ├── vendor_display_name      optional raw SMBIOS value
│   ├── product_name             optional raw SMBIOS value
│   ├── product_version          optional raw SMBIOS value
│   └── product_family           optional raw SMBIOS value
├── baseboard                    optional structured motherboard identity
├── firmware                     optional structured BIOS/firmware identity
├── processors[]
└── compute_devices[]
```

`ComputeDevice` is the only accelerator model:

```text
ComputeDevice
├── compute_device_id            stable platform-owned identity
├── kind                         optional: cpu | gpu | npu | hpu | tpu | other
├── vendor                       optional kebab-case canonical ID
├── model                        optional kebab-case canonical ID
├── display_name                 optional raw vendor display name
├── provider                     discovery provider; required
├── provider_device_id           optional raw provider identity
├── pci                          optional
│   ├── address                  optional
│   ├── vendor_id                optional
│   ├── device_id                optional
│   ├── subsystem_vendor_id      optional
│   └── subsystem_device_id      optional
├── parent_compute_device_id     optional
├── partition_profile            optional
├── memory                       optional
│   ├── model                    optional: dedicated | unified | host
│   └── capacity_bytes           optional
├── access_backends[]
├── capabilities[]
├── identity_source              optional
├── compute_capability           optional: CUDA major.minor ("12.0")
├── limits                       the GPU's fixed limits, each optional
│   ├── power_limit_default_watts
│   ├── power_limit_settable_min_watts
│   ├── power_limit_settable_max_watts
│   ├── temperature_slowdown_celsius
│   ├── temperature_shutdown_celsius
│   ├── vbios_version
│   ├── sm_clock_max_megahertz
│   └── memory_clock_max_megahertz
└── topology                     how the GPU is attached, each optional
    ├── numa_node_ids[]
    ├── cpu_affinity_list        the kernel's CPU list ("0-23,48-71")
    ├── nvlink_link_count, nvlink_active_link_count, nvlink_version
    ├── nvlink_active_links_to_nvswitch, nvlink_active_links_to_gpu
    ├── nvlink_fabric_state      not-started | in-progress | completed
    ├── nvlink_fabric_health, nvlink_fabric_error
    └── iommu_mode               off | passthrough | translated | the kernel's type
```

The inventory also lists, once per unordered pair of GPUs, how the two are connected (`gpu_pair_connections`): the PCIe path between them, the NVLink links joining them directly, whether both reach an NVSwitch, and whether the driver allows direct copies by kind.

A partition is also a `ComputeDevice` with a parent. This supports NVIDIA MIG, Intel GPU tiles, and future partitionable accelerators without adding a vendor-specific hierarchy to the scheduler.

Canonical IDs are URL-safe kebab-case strings. Raw identifiers and display names remain available for diagnostics when a provider supplies them. Inventory identity is separate from changing telemetry.

### Missing values and required fields

The inference plane is the semantic authority for hardware inventory. Transport, persistence, API, and frontend representations must preserve these rules without reinterpretation.

A field is required only when onprem.ai can generate or guarantee it. Discovery-dependent hardware facts are nullable. Providers must not use sentinel strings such as `unknown`, `n/a`, or an empty string to represent missing knowledge. Enum members describe real domain states only; they must not include an `unknown` member.

The lifecycle manager guarantees these values:

- The managed node has an `inference_node_id`. The lifecycle manager generates it when it initializes its SQLite database and preserves it across restarts and upgrades. This ID is outside `NodeHardwareInventory` because it identifies the managed node, not its observed hardware.
- Every inventory has `schema_version` and `observed_at`.
- Every discovered compute device has a stable platform-owned `compute_device_id` and the `provider` that discovered it. The ID must remain stable while the underlying device is unchanged.
- Structural collections such as `processors`, `compute_devices`, `access_backends`, and `capabilities` are always present. They can be empty.

All other hardware properties are observations and are nullable unless a narrower provider contract guarantees them. This includes operating-system identity, architecture, kernel and libc identity, system vendor and model, processor properties, device kind, vendor identifiers, PCI identity, memory facts, access-backend versions, and identity-source metadata. The lifecycle manager collects these as structured facts; the combined operating-system description is diagnostic-only and no downstream component may parse it. A provider must report only facts that it can support. It must not invent a canonical vendor, model, capability, or fallback identity to satisfy a required string field.

Use these presence semantics consistently:

- A concrete value means that the provider determined that value.
- `null` means that the property applies but its value was not determined or is temporarily unavailable.
- An empty collection means that inventory collection completed and found no members.
- An omitted field is reserved for a partial payload or protocol-version compatibility. Ordinary complete inventory responses use explicit nullable fields.
- `other` is a real classification for a known device that does not fit a defined kind. It is not a replacement for a missing kind.
- An unrecognized concrete enum value is invalid and must be rejected. It must not be silently converted to `null` or another value.

Provider and vendor identities are observations. They do not replace platform identity. If no stable provider or vendor identifier exists, the lifecycle manager assigns and persists `compute_device_id` after matching the device from the best stable evidence available. It must not create a new ID on every scan.

Use identity evidence in this order:

1. A stable vendor or provider UUID. NVIDIA NVML UUIDs and equivalent vendor identities are preferred.
2. A persistent operating-system device identity or device path supplied by the provider.
3. A normalized PCI domain, bus, device, and function address when the device is PCI-attached.
4. A fingerprint of stable descriptive properties only when stronger evidence is unavailable.

Do not use enumeration indexes or transient kernel names such as `card0`, `renderD128`, or a provider list position. Linux kernel enumeration order can change across boots. Ubuntu, Rocky Linux, RHEL, and other systemd-based distributions expose the same sysfs and udev identity mechanisms; providers should use native vendor APIs first and udev/sysfs persistent properties as fallback evidence. PCI addresses are stable across normal reboots but can change when hardware moves to another slot or firmware topology changes, so vendor UUIDs remain preferable.

The lifecycle-manager SQLite database stores only a SHA-256 hash of fallback identity evidence with the assigned UUID. It does not store serial numbers or raw hardware UUIDs in the identity mapping. If two devices have the same weak fingerprint in one observation, identity assignment fails instead of depending on discovery order. Replacing hardware at the same PCI location can retain the assigned platform identity when no stronger evidence exists; this limitation is explicit and is why providers should supply vendor UUIDs whenever possible.

`ComputeDeviceObservation` is an inference-plane discovery DTO, not a second inventory model. It permits a provider to report a device before a platform ID is assigned. The registry resolves every observation to the canonical `ComputeDevice` model before inventory, telemetry, persistence, or transport uses it. A provider without a stable native ID must use the resolved devices passed to `sample()` so telemetry carries the assigned `compute_device_id`.

A temporary probe failure is not an empty inventory and must not erase the last valid inventory. Preserve the last valid inventory, record its observation time, and report the current provider error and freshness separately.

```text
ComputeDeviceTelemetry
├── compute_device_id
├── observed_at
├── utilization_percent         optional
├── memory_capacity_bytes       optional
├── memory_used_bytes           optional
├── temperature_celsius         optional
├── power_usage_watts           optional
├── healthy                     optional
├── power_limit_enforced_watts  optional: the limit enforced now, a cap included
├── pcie_link_generation_current / _max, pcie_link_width_current / _max   optional
├── fan_speed_percent           optional: absent on a passively cooled GPU
└── performance_state           optional: 0 (P0) to 15
```

The NVIDIA provider reads these through single NVML calls, one per value. NVML's batch
read (`nvmlDeviceGetFieldValues`) is not used: most of these values have no field id, and
the Go binding's reuse of the result buffer adds the old value into the new one
(github.com/NVIDIA/go-nvml issue 46). The power limit is NVML's enforced limit, because the
configured one misses a limit the machine's BMC sets. A low current PCIe generation at
idle is power saving; a current width below the maximum is a fault. On the nvidia-smi
fallback the same values come from a second query, so a driver that does not know one of
its fields loses only these values; `--query-gpu` has no temperature threshold field, so
the thresholds stay absent there. The GPU memory's temperature is not read through NVML,
which reports it only for HBM GPUs: the GPU health monitor (DCGM) reads it, and the
telemetry carries that reading (`memory_temperature_celsius`).

Numeric telemetry fields have presence. A missing value means unsupported or unavailable. Zero means a measured zero. For unified-memory devices, `memory.capacity_bytes` is the provider-defined recommended or allocatable working set. It is not called VRAM. The provider documents whether `memory_used_bytes` is system-wide, device-wide, or process-local.

The control plane's Python packages use strict Pydantic models for structured data (never dataclasses), with SQLAlchemy for persistence and Protobuf for gRPC transport. The lifecycle manager's structured data is its Go domain structs (`internal/domain`, `internal/hardware`), with the same Protobuf contract on the wire.

## Provider boundaries

Hardware discovery, telemetry, allocation, and inference execution are separate concerns. One vendor module can implement several interfaces, but the lifecycle manager must not require that it does.

The lifecycle manager's provider seam is one interface, `internal/hardware/registry.go`:

```go
type Provider interface {
	ProviderName() string
	Probe(ctx context.Context) ProviderDetection
	Discover(ctx context.Context, detection ProviderDetection) ([]domain.ComputeDeviceObservation, error)
	Sample(ctx context.Context, detection ProviderDetection) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error)
	Close(ctx context.Context) error
}
```

Allocation and execution are not provider protocols: the reconciliation executors (`internal/containers`, `internal/engines`) own them.

The coordinator owns scheduling policy and calls providers. Providers do not read desired state, choose replicas, publish gRPC messages, or write control-plane state.

## Hardware access and packaging

A provider accesses hardware through a vendor management library or a vendor CLI. Hardware discovery and telemetry do not require an inference engine, CUDA toolkit, ROCm development toolkit, or model framework.

Use this preference order:

1. Probe the native vendor management binding.
2. Use the binding when it and the required driver library are available.
3. Otherwise, probe a supported vendor CLI.
4. Use the CLI through asynchronous subprocess execution as a compatibility fallback.
5. If neither source is available, report the provider as `UNSUPPORTED` or `MISCONFIGURED` with an actionable sanitized reason.

| Provider | Preferred access | CLI fallback | Host prerequisite |
|---|---|---|---|
| NVIDIA | NVML through cgo (`internal/hardware/nvidia`) | `nvidia-smi` for process observation (`internal/computedeviceprocesses`) | NVIDIA driver and NVML |
| AMD | not implemented; detected for presence and container pass-through only | `amd-smi` (planned) | AMD driver and AMD SMI libraries |
| Apple | the operating system's own hardware reporter (`system_profiler`), parsed pure-Go | — (the reporter is the source) | Native macOS and Metal |
| Intel GPU | not implemented | `xpu-smi` (planned) | Intel GPU driver and Level Zero |
| Intel NPU | not implemented | Supported vendor diagnostics (planned) | OpenVINO runtime and NPU driver |
| CPU | `/proc` and `/sys` read directly (Go standard library) | — | No GPU dependency |

Native bindings are preferred for periodic telemetry because they provide typed values, structured error codes, richer partition information, and lower overhead than starting a subprocess every two seconds. CLI output is suitable for bootstrap and fallback behavior but can change between driver versions. NVIDIA explicitly states that `nvidia-smi` text output is not guaranteed to remain backward compatible.

Keep the base lifecycle-manager installation small. The provider bindings compile into the binary for their platform — NVML through cgo on Linux (a pure-Go stub elsewhere), the Apple reporter parser pure-Go — so there is nothing to install conditionally; runtime probes, not installation scripts, determine which providers are available. A binding that cannot initialize must not prevent the lifecycle manager from starting or other providers from operating: it reports an explicit status instead.

The driver and native management library remain host prerequisites. The lifecycle-manager package does not redistribute them. For container execution, expose only the required device files and read-only management libraries. Do not install complete SDKs merely to collect telemetry.

Inference-engine dependencies are separate from hardware-observation dependencies. For example:

- NVML can inspect an NVIDIA GPU without installing vLLM.
- Metal can identify an Apple GPU without installing MLX-LM.
- AMD SMI can inspect an AMD GPU without installing a model server.
- OpenVINO is required only when it is also used for device discovery or inference execution.

A provider records which access backend it selected, such as `nvml`, `nvidia-smi`, `amdsmi`, `metal`, or `level-zero-sysman`. This makes diagnostics and capability differences explicit.

## Provider registry

Use an explicit registry with built-in providers first:

```text
providers/
├── base.py
├── registry.py
├── host.py
├── nvidia.py
├── amd.py
├── apple.py
├── intel.py
└── cpu.py
```

Provider selection sequence:

1. Load providers enabled by local configuration.
2. Call every provider's lightweight `probe()` concurrently with a timeout.
3. Mark a provider as `available`, `unsupported`, `misconfigured`, or `failed`.
4. Call `discover()` only for available providers.
5. Normalize devices into the common model.
6. Reject duplicate stable identities instead of silently selecting one provider.
7. Sample telemetry concurrently with per-provider timeouts.
8. Preserve the last inventory across temporary telemetry failures, but attach the current error and freshness state.

Do not load arbitrary third-party code into the lifecycle-manager process. Add an out-of-process provider protocol later if external vendors require extensions. This isolates crashes, dependency conflicts, and privileges.

## Initial providers

### Host provider

Runs on every node. Reports structured operating-system, kernel, libc, architecture, CPU topology, total and available memory, and host utilization. The raw platform description is retained only for diagnostics and is never parsed downstream. It does not claim accelerator ownership.

Cheap `/proc` and `/sys` observations remain in-process. Risky vendor libraries and tools run as independent short-lived helper processes with per-probe timeouts, bounded output, bounded concurrency, and one overall inventory deadline. One helper crash or timeout leaves only that probe unavailable and cannot prevent later probes, management-stream startup, or publication of a partial validated inventory.

### NVIDIA provider

Implementation: NVML through cgo (`internal/hardware/nvidia`), compiled into the Linux binaries with a pure-Go stub on every other platform. It owns NVIDIA physical GPUs. Each GPU reports its CUDA compute capability as the driver states it (`compute_capability`, major.minor such as `12.0`), because an engine's kernels and quantization formats depend on it; a driver that cannot read it leaves the field absent, and a read failure other than "not supported" is logged with NVML's reason. Each GPU also reports how it is attached, read once with the inventory (`topology.go`). Where each value comes from, and why:

- NUMA nodes and CPUs: NVML's memory and CPU affinity, scoped to the node. Not `nvmlDeviceGetNumaNodeId`, which is the GPU's own NUMA node and exists only where the GPU is one (Grace systems), and not sysfs `numa_node`, which is -1 on machines whose firmware publishes no PCIe-to-NUMA table.
- NVLink: the links are walked until the driver answers INVALID_ARGUMENT (an older driver knows fewer links than the header's maximum). Only links in state enabled are active: a PCIe card that takes an NVLink bridge answers for its links with no bridge fitted. On NVSwitch boards a link's remote end is the switch, so a pair is "through NVSwitch" when both GPUs reach one, never by matching PCI addresses. The NVLink version is NVML's enum turned into the version (6 is 4.0).
- The fabric: `nvmlDeviceGetGpuFabricInfoV`, looked up before the call because drivers before 550 lack it, read as v3 and as v2 where the driver knows only v2. Its error is read only once the state is completed. A GPU stuck in `in-progress` has no working NVLink: the fabric manager did not finish.
- The IOMMU mode: the type of the GPU's IOMMU group in sysfs. Direct copies over PCIe on Linux bare metal need it off or in passthrough; in translated mode the driver still answers "ok" while the copies hang or slow down.
- Per pair: `nvmlDeviceGetTopologyCommonAncestor` for the PCIe path, and `nvmlDeviceGetP2PStatus` for each kind of direct copy separately, because NVLink present does not imply read allowed.

Inside a virtual machine every one of these is the hypervisor's layout, not the machine's. The nvidia-smi fallback reads none of them.

### Apple provider

Runs only in a native macOS lifecycle manager. It reads the operating system's own hardware reporter (`system_profiler`) and parses it pure-Go; a native Metal device enumeration would need cgo against the macOS frameworks and break the node's pure-Go cross-platform builds, so the reporter's own Metal-support answer is the honest proxy. It reports the Apple GPU, unified-memory semantics, the Metal generation, and the supported native engines; what the reporter cannot answer is reported as not checked rather than guessed.

### AMD provider

Not implemented in the lifecycle manager. AMD hardware is detected for presence and named in the container pass-through rules; inventory and telemetry arrive with the AMD SMI library binding, which will own AMD GPUs and report ROCm/driver capabilities. CLI parsing is only a compatibility fallback.

### Intel provider

Use Level Zero Sysman for Intel GPU inventory and telemetry. Use OpenVINO device discovery to report executable CPU, GPU, and NPU targets. Keep physical inventory separate from runtime-engine compatibility.

### CPU provider

Use portable operating-system APIs for the first version. Add `hwloc` only when NUMA-aware placement is implemented. Report CPU execution as available only when a supported preinstalled engine passes its probe.

## Engine compatibility

Hardware presence does not imply that every engine can run on it. Report compatibility as a separate matrix:

```text
EngineCapability
├── engine                       LLAMA_CPP | MLX_LM | VLLM | SGLANG | OPENVINO | ...
├── engine_version
├── execution_class              CONTAINER | DIRECT_PROCESS
├── supported_compute_device_ids[]
├── supported_model_formats[]
├── supported_quantizations[]
└── limitations[]
```

Examples:

- NVIDIA plus CUDA can support containerized vLLM and SGLang.
- Apple Silicon can support native MLX-LM or llama.cpp but not a Linux CUDA container.
- AMD plus ROCm can support compatible vLLM, SGLang, or TGI containers.
- Intel CPU/GPU/NPU can support engine-specific OpenVINO deployments.
- A CPU may support llama.cpp while not supporting an installed vLLM build.

The scheduler matches the model format, quantization, engine, execution class, and compute-device capabilities. It does not schedule from vendor name alone.

## Container and native deployment

Provider visibility depends on the lifecycle-manager boundary:

- Linux NVIDIA and AMD nodes can run the lifecycle manager in a container when required device files and management libraries are exposed.
- Native macOS is required for Metal.
- Native execution may also be preferable for desktop Intel GPU/NPU support.
- Container discovery reports only devices exposed to that container. It must not imply that no other host devices exist.

The node hello must state the observation scope:

```text
HOST_NATIVE | CONTAINER_VISIBLE | VIRTUAL_MACHINE_VISIBLE
```

This lets the UI say `0 visible accelerators` instead of incorrectly claiming that the physical host has no accelerators.

## Error and freshness model

Each provider result includes:

```text
status: AVAILABLE | UNSUPPORTED | MISCONFIGURED | FAILED
observed_at
error_code
sanitized_message
retryable
```

Rules:

- Missing tools and drivers produce an explicit provider status.
- Command, library, and parsing errors retain complete actionable sanitized details.
- One failed provider does not suppress healthy providers.
- Telemetry collection does not terminate the management stream.
- Inventory changes trigger a new observed-state revision.
- High-frequency telemetry stays in Redis and VictoriaMetrics, not PostgreSQL.
- Redis TTL and frontend expiry prevent stale values from appearing current.

## Incremental implementation plan

1. Introduce internal `ComputeDevice` and provider protocols without changing the wire contract.
2. Move host metrics into `HostTelemetryProvider`.
3. Move current `nvidia-smi` logic into `NvidiaTelemetryProvider`.
4. Add provider status and telemetry-field presence to the management contract.
5. Replace top-level `GpuDevice` and `GpuTelemetry` with generic compute-device messages while retaining deprecated fields during migration.
6. Add native macOS packaging and an Apple Metal helper.
7. Add direct-process llama.cpp and MLX-LM engine adapters.
8. Add AMD SMI, then Intel Level Zero/OpenVINO providers.
9. Add allocation providers only after inventory identity and telemetry semantics are stable.
10. Consider an isolated external-provider protocol for specialist accelerators.

## Sources

- [Hugging Face Transformers kernel platforms](https://huggingface.co/docs/transformers/main/en/kernel_doc/overview)
- [Hugging Face TGI multi-backend support](https://huggingface.co/docs/text-generation-inference/main/en/multi_backend_support)
- [Hugging Face TGI AMD support](https://huggingface.co/docs/text-generation-inference/main/installation_amd)
- [Hugging Face TGI Gaudi backend](https://huggingface.co/docs/text-generation-inference/backends/gaudi)
- [Hugging Face TGI Neuron backend](https://huggingface.co/docs/text-generation-inference/main/en/backends/neuron)
- [vLLM supported platforms](https://docs.vllm.ai/en/stable/getting_started/installation/)
- [Apple MLX](https://github.com/ml-explore/mlx)
- [Apple Metal recommended working-set size](https://developer.apple.com/documentation/metal/mtldevice/recommendedmaxworkingsetsize)
- [Apple Metal current allocated size](https://developer.apple.com/documentation/metal/mtldevice/currentallocatedsize)
- [NVIDIA NVML API](https://docs.nvidia.com/deploy/nvml-api/nvml-api-reference.html)
- [AMD SMI](https://rocm.docs.amd.com/projects/amdsmi/en/latest/index.html)
- [Intel Level Zero Sysman](https://oneapi-src.github.io/level-zero-spec/level-zero/latest/sysman/PROG.html)
- [OpenVINO supported devices](https://docs.openvino.ai/2026/documentation/compatibility-and-support/supported-devices.html)
- [hwloc](https://www.open-mpi.org/projects/hwloc/)
