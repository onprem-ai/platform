# GPU observability

An inference node must answer three questions about each NVIDIA GPU: how much memory is
in use and who holds it, how busy the GPU is and for whom, and whether the hardware is
healthy. This document names the source the node reads for each answer, why that source
and not another, and the limits the node carries. Each choice below was checked on real
hardware against the driver's own command-line tool. The facts that support each choice
are kept here in short form.

The NVIDIA provider (`planes/inference/lifecycle-manager/internal/hardware/nvidia/`)
reads NVML through the go-nvml binding (pinned in the module's `go.mod`). The per-replica
attribution lives in `internal/reconciliation/gpu_attribution.go` and
`gpu_attribution_snapshot.go`. The device-health scrape lives in `internal/dcgm/`. The
metric names are listed in [`contracts/metrics.md`](../../contracts/metrics.md). How the
planes split the metrics work is in [Metrics and observability](metrics-and-observability.md).
The provider interface is in
[`planes/inference/hardware-providers.md`](../../planes/inference/hardware-providers.md).

## Sources at a glance

| Question | Source | Where |
|---|---|---|
| Whole-GPU memory, utilization, temperature, power | NVML device queries (`nvmlDeviceGetMemoryInfo`, utilization rates, temperature, power) | NVIDIA provider |
| Which process holds how much memory | NVML's three per-device process tables, read from the host | `internal/hardware/nvidia/processes.go` |
| Which replica a process belongs to | The container's host process tree (or the direct-process engine's tree), joined by host PID | `internal/reconciliation/gpu_attribution.go` |
| Memory no replica holds | Whole-GPU used minus the attributed sum: the residual | `onprem_ai_gpu_vram_used_other_bytes` |
| How busy each process keeps the GPU | `nvmlDeviceGetProcessUtilization`, newest sample per PID | `internal/hardware/nvidia/nvml_linux.go` |
| ECC counters, row remapping, energy, clocks, throttle reasons | NVML device queries | the GPU health-counter series in `internal/telemetry/prometheus.go` |
| Xid errors, PCIe replays, NVLink errors, memory temperature, power and thermal violations | The node-managed DCGM exporter | `internal/dcgm/` |
| KV cache use, queue depth, token throughput | The engine's own `/metrics` | the replica's engine |
| Everything above when the NVML binding is broken | `nvidia-smi --query-compute-apps` and its device queries | the provider's `nvidia-smi` access backend |

## Memory per process: the three NVML tables

NVML keeps three process tables per device, one for each kind of context: compute
(`nvmlDeviceGetComputeRunningProcesses`), MPS compute
(`nvmlDeviceGetMPSComputeRunningProcesses`) and graphics
(`nvmlDeviceGetGraphicsRunningProcesses`). The provider reads all three on every device.
One table is not enough: an MPS client holds memory but appears only in the MPS table,
and a desktop context (a monitor plugged into the node) appears only in the graphics
table. A table the driver refuses becomes a note in the answer, never a smaller answer.

Why these tables are the source:

- **They are complete and exact.** Every version of the call (`_v1`, `_v2`, `_v3`)
  returns every holder with byte-exact memory. The values match `nvidia-smi
  --query-compute-apps` byte for byte with three and with four holders on the card.
  `nvidia-smi` reads the same compute table; it only adds the process name, which it
  takes from the caller's `/proc`.
- **The binding picks the newest symbol.** On current drivers that is `_v3`. Its element
  is the 24-byte `_v2` layout (pid, used memory, GPU instance id, compute instance id).
  There is no hidden host-PID field.
- **The count probe works as documented.** A call with a zero count answers
  `NVML_ERROR_INSUFFICIENT_SIZE` with the needed count, and the binding's sizing loop
  converges on it.
- **No value is invented.** A process for which the driver does not state its memory has
  a nil value in the domain model. A zero is a real reading. The two are different facts
  on the wire.

`nvmlDeviceGetRunningProcessDetailList` (one call for all modes, with a versioned struct)
returns the same holders and adds the confidential-compute protected memory. The node
does not use it. The go-nvml binding never sets the call's `mode` field, so through the
binding it reaches compute contexts only. Confidential computing is not enabled on any
supported node, so the protected-memory field adds nothing today. If confidential
computing is enabled later, this call becomes the source for protected memory, which the
three tables do not show.

## Attribution to replicas: the host process tree

The tables name host PIDs. The attribution join maps each PID to a replica:

- For a container replica, Docker's inspect names the container's own process
  (`State.Pid`). The node then walks that process's full host process tree through the
  kernel's children files (`internal/containers/processtree.go`).
- For a direct-process replica, the node walks the tree of the engine process.

The walk is necessary because the process that holds the memory is usually a child of
the container's first process, not that process itself. In vLLM the engine core runs as a
child process of the API server and holds almost all of the memory. Some vLLM versions
also give the API server a CUDA context of about 550 MiB, and newer versions give it
none. A join on the first process alone therefore sees no memory, or only the API
server's share. The tree walk is correct across engine versions and engines. Community
tools that attribute GPU memory per engine use the same walk.

Each replica's share is reported per GPU and per process, with the labels
`gpu_uuid`, `process_id`, the replica's identity labels and the MIG labels
`gpu_instance_id` and `compute_instance_id` (see "MIG" below).

## The residual: memory no replica holds

The whole-GPU used memory (`nvmlDeviceGetMemoryInfo`) is the authority for the card. The
residual is the whole-GPU used memory minus the sum attributed to this node's replicas.
It is exported per GPU as `onprem_ai_gpu_vram_used_other_bytes` and reported to the
control plane with the replica statuses. When the attributed sum covers the card, the
residual is 0, because no memory of other processes can be proved.

The residual is the hedge against a table that is not complete. It shows memory that the
tables did not name or that no replica owns (another tenant, a desktop session, a stray
process) instead of hiding it. With all holders attributed, the measured residual is
small (tens of MiB, the driver's own overhead), so the tables are complete on current
drivers. The residual proves this on every sample instead of assuming it. The residual
and DCGM's `DCGM_FI_DEV_FB_RESERVED` measure different things.

## Utilization per process

`nvmlDeviceGetProcessUtilization` returns one sample per process that had non-zero
utilization in the driver's sample period: SM, memory bandwidth, encoder and decoder,
each in percent. The node passes a last-seen timestamp of 0 (everything the driver still
holds) and keeps the newest sample for each PID.

What the call means, and how the node handles it:

- **`NVML_ERROR_NOT_FOUND` is the idle card's answer, not a failure.** The driver
  returns it when no process has a retained sample. On an inference node that is most of
  the time between requests. The node maps it to an empty sample list with a note.
  `nvidia-smi pmon` shows the same fact as dashes. Treating it as a read failure would
  hide utilization exactly when the card is idle.
- **The buffer must fit the driver's sample ring, not the number of processes.** The
  driver asks for a fixed capacity (72 entries on current drivers) whatever the number of
  holders. The binding sizes the buffer from the count the first call reports. A process
  that arrives between the two calls makes the second call return
  `NVML_ERROR_INSUFFICIENT_SIZE`, so the node reads once more with the new count.
- **A zero and "no sample" are different facts.** After activity stops, the driver keeps
  returning real zero samples for about 30 to 40 seconds before the entry expires. The
  domain model keeps "no sample" as nil. The node samples much more often than that
  retention, so a burst is not missed. The peak of a burst can be missed, because a
  sample is an aggregate since the last one the driver recorded.
- **SM utilization is time-based.** NVIDIA defines it as the share of the sample window
  in which the process had at least one kernel on any SM. A process that keeps one SM
  busy all the time reads 100%. It is not occupancy.
- **The values agree with NVIDIA's own tools.** Under load the provider's values
  matched `nvidia-smi pmon` per process and `nvidia-smi dmon` for the device within one
  or two percent.

## The `nvidia-smi` fallback

When the NVML binding fails on a node (a missing library, a version mismatch), the
detection chain selects the `nvidia-smi` access backend. The provider then reads
`nvidia-smi --query-compute-apps` and the `--query-gpu` device queries. These read the
same driver tables as NVML. The answer carries two notes: `nvidia-smi` reports compute
contexts only, so MPS and graphics clients were not sampled, and it reports no
per-process utilization, so those samples were not taken.

## Why the reader runs on the host

Current drivers answer process queries in the caller's PID namespace. Inside a
container, NVML and `nvidia-smi` give the container's own processes with
namespace-local PIDs and correct memory, and leave out the processes of every other
namespace. Older drivers leaked host PIDs into containers or reported zero memory for
other namespaces. Under either behavior, a reader inside a container cannot see the whole
card. It cannot see other tenants or the residual, so it cannot support placement or
memory decisions.

The node's lifecycle manager reads NVML from the host PID namespace, so it sees every
holder, and it uses host PIDs as the join key. If an operator ever needs the PID a
container sees, the second field of `NSpid` in `/proc/<host pid>/status` gives it. Only a
host-side reader can make that mapping; a container cannot find the host PIDs of its own
processes.

## The engine's own metrics

vLLM's `/metrics` gives the KV cache use, the queue depth and the token throughput.
NVML cannot see these values. vLLM gives no device memory in bytes, neither in total nor
per process. Its configured `gpu_memory_utilization` multiplied by the card's total
predicts the engine's NVML footprint closely, but that number comes from configuration,
not from a measurement. It cannot see other tenants or growth beyond the plan. The node
therefore combines the engine's metrics with the NVML values for each replica, and it
never uses the engine's metrics as the source for device memory.

The API gateway reads the same exposition of every replica through the inference API tunnel
every 15 seconds and stores the figures only the engine knows as its own series: KV cache
use and size, running and waiting requests, preemptions, and the tokens speculative decoding
drafted and had accepted (`onprem_ai_api_gateway_backend_...`, `contracts/metrics.md`). A
figure an engine does not state has no series: SGLang states no draft token counts.

The inference node reads the engine's token counts itself, every 10 seconds: prompt tokens
computed, prompt tokens the prefix cache answered, and generated tokens
(`onprem_ai_inference_service_replica_engine_...`). They count every request the engine
worked on, also one whose client gave up, which the API gateway cannot count.

## Device health: NVML counters and the DCGM exporter

The node reads two kinds of health data, from two sources.

**NVML health counters.** The provider reads the volatile and aggregate ECC counters,
the row remapper's counts, its pending and failure flags, the cumulative energy, the SM
and memory clocks, and the raw throttle-reason bitmask. These are exported as the
`onprem_ai_gpu_ecc_*`, `onprem_ai_gpu_row_remapping_*`, `onprem_ai_gpu_energy_*`, clock
and `onprem_ai_gpu_throttle_reasons_bitmask` series.

**The DCGM exporter.** NVIDIA's DCGM gives health signals that the node's NVML reads do
not carry: Xid errors, PCIe replay counts, NVLink error counters, memory temperature, and
power and thermal violation times. The node runs the exporter as a container that the
node manages (`internal/dcgm/manager.go`):

- The node starts it only when the detection chain finds the NVIDIA driver usable and
  Docker available. On any other node the capability is `not_checked` or
  `not_applicable`, never an error. A start failure is logged, writes an error report and
  is shown in the node's GPU health monitoring status. Inference is not affected.
- The image is pinned by tag and sha256 digest (`DefaultExporterImage` in
  `internal/dcgm/availability.go`, which `DCGM_EXPORTER_IMAGE` can replace with another
  image that is pinned the same way).
- The node writes its own counter set (`internal/dcgm/counters.csv`) into its data
  directory and mounts it read-only into the container. The set is the exporter's default
  set plus the Xid, violation, ECC, NVLink error and profiling fields. A GPU without
  NVLink never states the NVLink families. An absent family means "not collected",
  never zero. One field the pinned exporter does not know stops the exporter at
  startup, so the gpuhost test `tests/gpuhost/dcgm_test.go` checks the counter file
  against the pinned image.
- The node scrapes the exporter on loopback port 9400, every 30 seconds by default
  (`DCGM_SCRAPE_INTERVAL_SECONDS`). It turns the families into health events
  (`internal/dcgm/scrape.go`). A level family (Xid, row-remap failure) fires when its
  value is nonzero and changed. A counter family fires when its value grew. Every event
  writes an audit ledger row. An Xid error, a row-remap failure, an uncorrectable row
  remap and an uncorrectable ECC error also write an error report. The node re-exports
  the families as `onprem_ai_gpu_xid_error_code`, `onprem_ai_gpu_pcie_replay_total`,
  `onprem_ai_gpu_nvlink_*_errors_total`, `onprem_ai_gpu_memory_temperature_celsius` and
  `onprem_ai_gpu_dcgm_reachable`.

DCGM is a health source only, never a second source for process data. The exporter
emits device-level series only: no PID label, no per-process field, no flag that adds
them. NVIDIA's maintainers state this, and a live run of the exporter showed it. The
exporter's per-process collection for Kubernetes calls the same two NVML functions the
node already calls (`nvmlDeviceGetComputeRunningProcesses`,
`nvmlDeviceGetProcessUtilization`). It also needs the Kubernetes API to map PIDs to
pods, and on a host without Kubernetes it adds nothing. Reading NVML directly gives the
same data with fewer moving parts.

What each health signal means and what to do about it is the
[GPU alert reference](../concepts/gpu-alert-reference.md),
which is part of the product documentation. The
[alert coverage](../concepts/alert-coverage.md)
page shows which rules apply to which hardware.

## MIG

MIG is not built on the inference node: the node does not enumerate MIG devices, and
no part of the system creates MIG partitions or places replicas on them. The design is
[`docs/proposals/gpu-partitioning-mig.md`](../proposals/gpu-partitioning-mig.md). What
exists is the vocabulary:

- The per-replica GPU series carry the `gpu_instance_id` and `compute_instance_id`
  labels. The labels are empty without MIG.
- The contract carries `GpuAllocation.mig_device_uuid` and `mig_profile`, and
  `MigDeviceTelemetry` in the GPU telemetry.
- Without MIG, every table entry has the documented "not in MIG mode" value
  `0xFFFFFFFF` in both instance-id fields.

These NVML facts limit what the node can observe under MIG. The parent device handle
returns only aggregate data, so per-instance process tables need the MIG device handles
(`nvmlDeviceGetMigDeviceHandleByIndex`). Per-process utilization is not supported under MIG. Under
MIG, attribution is therefore memory only, and an instance's load comes from the
instance-level utilization on its MIG handle. A GPU that supports MIG can still answer
"No MIG-supported devices found" when one of the prerequisites is missing: a recent
driver, a minimum vBIOS, and, on workstation editions, the compute display mode.

## Sources the node does not use

- **NVML accounting mode** (`nvmlDeviceGetAccountingPids`,
  `nvmlDeviceGetAccountingStats`). Only root can enable it. It tracks only processes
  started after it was enabled. It gives cumulative values in a bounded buffer. It
  repeats what the tables and samples give live.
- **cgroup v2 device memory (`dmem`).** The controller is in current kernels, but the
  NVIDIA driver does not charge GPU memory to it: `dmem.current` is empty for a
  container that holds tens of GiB. Check it again on driver upgrades. If the driver
  starts to charge GPU memory to it, it becomes a second per-container source that the
  kernel enforces.
- **Readers inside containers**, including engine-side accounting that reads NVML from
  inside the workload. They see only their own processes (see "Why the reader runs on
  the host").
- **DCGM for process data** (see "Device health").

## Known limitations

- **Unsampled reads as zero in the exposition.** The domain keeps "no sample" (nil)
  apart from a real zero. The per-replica utilization series and the replica statuses
  still write 0 for nil. The NVML health counters do the same: a GPU without a counter
  and a GPU at zero give the same sample. The DCGM families do not have this gap.
- **Time-sharing can attribute utilization to the wrong process.** NVIDIA warns that
  without MPS, the driver can attribute a time slice to one process only. Check
  per-replica utilization under real load from several tenants before any decision
  depends on its percentages. Memory attribution is not affected.
- **`nvmlDeviceGetProcessesUtilizationInfo` cannot be used through the pinned go-nvml.**
  The binding never allocates the array, so the call always answers
  `NVML_ERROR_INSUFFICIENT_SIZE`. The node uses `nvmlDeviceGetProcessUtilization`, which
  works.
- **go-nvml upgrades need the hardware check.** Three binding behaviors have caused
  problems before: the symbol dispatch, the two-step utilization sizing, and the version
  field of the detail list. After a go-nvml upgrade, run the gpuhost tests again.

## Verification on real hardware

`tests/gpuhost/nvidia_process_tables_test.go`
(`TestNVIDIAProcessTablesSeeEveryComputeApp`) runs the provider against `nvidia-smi` on
a real GPU host. Every holder `nvidia-smi` reports must appear with the same memory, no
table may fail, and utilization must give a valid answer when the card is idle and when
it is under load. `tests/gpuhost/dcgm_test.go` starts the pinned DCGM exporter with the
node's counter file. The gpuhost tests never run in CI. To run them, use the `gpuhost`
build tag with `ONPREMAI_RUN_GPU_HOST_TESTS=1` (`tests/gpuhost/doc.go`).
