# Hardware detection

## Scope

This document defines how an inference node finds out what its machine can run: which
GPUs it holds, which vendor stack works on them, which inference engines are installed
as host programs, and how that answer reaches the operator. What the control plane makes
of the reported GPU names (products) is the [hardware catalog](hardware-catalog.md);
the GPU metrics and health counters that follow detection are in
[gpu-observability.md](gpu-observability.md) and
[metrics-and-observability.md](metrics-and-observability.md).

## Capabilities, not a yes or no

"No NVIDIA GPU" can mean four different things, each with a different fix: no GPU in the
machine, a GPU with a broken driver, a working driver without container access, or
everything working except health monitoring. So each hardware provider reports a set of
**capabilities**, each in one of four states:

| State | Meaning |
|---|---|
| `available` | checked, works |
| `unavailable` | checked, does not work; the reason says what was tested, why it failed and the next step |
| `not_checked` | could not be tested, because a prerequisite failed; the reason names the prerequisite |
| `not_applicable` | the wrong platform; it will never apply here |

`not_checked` is the important distinction: "we could not test container inference
because the driver is broken" is a different fact from "we tested it and it does not
work", and the operator needs to know which one is shown.

Every provider answers the same four capabilities, so the operator reads every vendor
the same way, and may add vendor-specific ones:

| Capability | Meaning |
|---|---|
| `inference_direct_process` | can run engines as host processes |
| `inference_container` | can run engines in containers |
| `monitoring_per_process` | can attribute GPU memory and utilization to processes |
| `monitoring_device_health` | can detect hardware failures (XID errors, ECC, row remapping) |

A provider's overall verdict is one of `fully_capable`, `partially_capable`,
`hardware_present_but_unusable`, `not_present` and `not_applicable`.

## The platform gate

The platform decides which providers can exist at all:

| Provider | Platforms |
|---|---|
| `nvidia` | Linux, macOS, Windows |
| `amd` | Linux, macOS, Windows |
| `intel` | Linux |
| `apple-metal` | macOS |

A provider the platform can host runs its detection chain. Every other known provider
still reports, with the verdict `not_applicable` and its platform reason
(`not_applicable_reason`), so the set of providers is the same on every machine and only
the verdicts differ.

## The detection chains

Each provider runs its own chain of gates; a gate that fails marks every capability
behind it `not_checked`. The chain's length is the provider's own.

NVIDIA has four gates:

1. **Hardware present**: NVIDIA display controllers on the PCI bus (vendor `10de`) and
   the `/dev/nvidia*` device nodes.
2. **Driver usable**: NVML loads, initializes and reads its version; `nvidia-smi` is the
   fallback. A failure carries the exact driver error.
3. **Container runtime for this vendor**: the container engine answers and the NVIDIA
   Container Toolkit is registered with it (the same probe the node's own start uses).
4. **Health monitoring**: the DCGM exporter is available. This gate never blocks
   inference: a failure only makes `monitoring_device_health` unavailable.

| Gate 1 | Gate 2 | Gate 3 | Gate 4 | What the operator reads |
|---|---|---|---|---|
| fails | | | | no NVIDIA GPU in this machine |
| passes | fails | not checked | not checked | GPU found, driver failed: the exact error, reinstall the driver |
| passes | passes | fails | not checked | the driver works, containers cannot reach the GPU: install the NVIDIA Container Toolkit |
| passes | passes | passes | fails | everything works; hardware health monitoring is not available |
| passes | passes | passes | passes | fully capable |

Apple Metal has two: the GPU is present (the platform's own hardware report), and the
Metal framework initializes and lists the device. It has no container gate (Metal offers
no GPU access to containers) and no DCGM gate.

AMD and Intel run gate 1 only (PCI vendor `1002` with `/dev/kfd`, and `8086`): a machine
with such a GPU is told that the hardware was found and that this release cannot use it
(usability `not_supported`), never shown nothing.

A machine with GPUs of several vendors runs every applicable chain independently and
reports each provider. Each provider's detection is bounded to 5 seconds; one that does
not answer reports that the check did not complete.

## What a detection reports

A provider detection (`ProviderDetection` in `NodeCapabilities`, sent with the node's
hello) carries:

- the overall verdict and, for `not_applicable`, the platform reason;
- the devices found, also when unusable (a broken driver still names the GPUs the PCI
  scan saw), each with its usability (`usable`, `driver_failed`, `unknown`,
  `not_supported`) and the exact error or reason;
- every capability with its state and reason;
- the dependency versions the gates settled on (`driver`, `nvml-library`, `cuda`,
  `nvidia-container-toolkit`, `dcgm-exporter`, `metal`), each in the vendor's own
  spelling, with its state, its reason when not available, and whether it was found on
  the host or as a container image. Every expected dependency carries a row whatever its
  state, because the missing row is often the diagnosis itself;
- the **probe evidence**: what the node ran and what came back, one entry per probe in
  the order the chain ran them, always, refusals included. Each entry is redacted and
  bounded (16 KiB). The control plane stores and serves it verbatim, and the panel's
  details dialog and `onprem-ai-node doctor` show it with a Copy button per entry, so a
  verdict that looks wrong is checked against the exact answer the node read, and an
  operator can hand it to support whole. The reason says what to do; the evidence shows
  what the node saw.

Parsers whose reading depends on spelling details (macOS field names, driver output
shapes) follow the corpus under `docs/architecture/detection-mechanisms/`: the verified fields, the
parser rules and the fixtures that pin them. An unknown spelling an operator's evidence
shows is recorded there, and the parser learns it.

## Engine presence checks

The matching question for software: which inference engines can the node start as host
processes (llama-server, MLX-LM, oMLX, Ollama), and in which version? Every registered
engine is checked, found or not, through the engine adapter's own `Discover`, the same
probe a replica launch runs, so the report and a launch never disagree. Each check is
bounded to 5 seconds and answers `detected` (with the engine's own version spelling when
it reports one), `not_detected` (what was looked for and the install step) or no verdict
(the check did not complete: a defect or a wedged install, never an absence). Each
carries its probe evidence (`InferenceEngineDetection`). The checks run on every
platform: which engines a node can start is a property of the node, not of its
operating system. Container engines (vLLM, SGLang) are never checked on the host: they
arrive with the model as container images.

## Where the operator sees it

- **The panel** (Servers page, a node's Machine tab). The hardware column starts with
  the GPU hardware check: one row per vendor the platform checked, detected vendors
  with their mark and GPU count, absent ones with a muted cross, and the complete reason
  behind an info icon. A detected vendor's block lists the machine's facts only: one row
  per dependency with the version the gate read, and hardware facts such as Apple's GPU
  model and core count. The capabilities themselves are not panel rows. The runtime
  column lists the inference engines with their versions and the container runtime.
- **`onprem-ai-node doctor`** on the node lists every known provider, `not_applicable`
  ones with their platform reason, with the full capability matrix, every
  `not_checked` blocker and every fix, and the engine presence checks.

## Health monitoring

On a machine where the chain reports the NVIDIA driver usable and the container engine
available, the node runs the DCGM exporter as a container it manages: pulled by digest,
started with the GPUs attached, scraped for device-health fields (XID errors, ECC
counters, row remapping, power and thermal violations, link errors), and stopped at
shutdown. Elsewhere it is never started, and the capability is `not_checked` or
`not_applicable`, not an error. The node also reads per-GPU counters from NVML directly
(ECC errors, remapped rows, energy, clocks and throttle reasons) into its telemetry
sample. Details: [gpu-observability.md](gpu-observability.md).

## Recognizing a reinstalled machine

The installation's node UUID can change on reinstall. On the first
identity report from a new registration, `control_plane/hardware_fingerprint.py`
compares its hardware signals with stored registrations. A connected
registration cannot be adopted. The order of comparison matters.

| Tier | Signal | Comparison |
|---|---|---|
| 1 | Public TPM endorsement key | Exact match when available |
| 2 | SMBIOS product UUID | Normalize equivalent UUID spellings |
| 3–5 | System, board and chassis serials | Compare each serial separately in that order |
| 6 | Machine ID | Identifies an OS installation |
| 7–9 | GPU UUIDs, disk serials and physical MAC addresses | Compare each set separately in that order |

Use the strongest tier both sides can supply. A set matches when the live
set contains all recorded members, allowing hardware additions. An absent
signal leaves the next tier available. Multiple candidates at the same
tier are an ambiguity to show the operator. Never pick one automatically.

The operator can decline the association or confirm adoption of the old
identity. Confirmation allows the node to reconnect under the original
registration and retain its history. See [certificate management](certificate-management.md)
for re-enrollment. Keep the identity signals out of published test snapshots.

## Dependency groups on the Servers page

The node reports whether it found a dependency on the host or in a
container. The form describes where the component runs. It stays the
same if responsibility for installing it changes. `NodeCards.vue` groups
by that field and renders an unspecified form after the groups without
a heading. Guessing from a component name would hide an inconclusive probe.

The NVIDIA driver determines the CUDA compatibility ceiling. Its NVML
library and the NVIDIA Container Toolkit run on the host. A host CUDA
toolkit is optional for engines that bring their own runtime. The DCGM
exporter belongs to the containerized group because the node runs a
pinned image. Its version tells the reader which image is running.
