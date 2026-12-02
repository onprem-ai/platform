# Host RAM allocation: booking, reserve and placement

Status: partly built. Revised after an independent review and after research on other
engines, kernel pressure signals and NVIDIA's memory accounting.

- **Built**, and described in
  [`host-ram-allocation.md`](../architecture/host-ram-allocation.md): phase 0's OOM score
  (the replicas' containers run with the highest OOM score adjustment, and the node's
  container admission check refuses a lower one), and the warn-only part of phase 3: each
  replica books `hardware.memory.host_bytes` on its replica row at deploy, free host RAM is
  computed per node from the bookings and the containers' measured memory, and the API,
  the Servers page and the deploy page show it, "overbooked by <size>" included, with a
  warning that never stops the deploy.
- **Not built**: phase 0's measurements; phases 1 and 2 (the per-replica host RAM series
  by class, the benchmark series, the host-RAM card and its checks); the rest of phase 3
  (the host RAM reserve and its role defaults, eligibility for automatic placement, the
  placeholder flag, which needs the card as its signal); phases 4 to 7. Until phase 1,
  the ledger's measured use is the container's own memory accounting, which leaves out
  driver-mapped memory.

**Result.** The built decisions are in `docs/architecture/host-ram-allocation.md`, the
counterpart of [`gpu-memory-allocation.md`](../architecture/gpu-memory-allocation.md); the
outline at the end says where the rest goes as it is built. This file keeps the history
and its status becomes "built" when every phase is.

## Problem

Placement books GPU memory (two bookings, see
[gpu-memory-breakdown-and-logs](gpu-memory-breakdown-and-logs.md)) and nothing else. Host RAM is not
part of it, although a replica can hold far more than the container's memory accounting shows, and what it
holds can grow while it serves.

Measured on a host with 61.6 GiB of RAM and 10 GiB of swap, with the one-GPU `qwen3.8-flash-next` profile
(`nvidia-rtx-pro-6000-blackwell/qwen38-flash-next-nvidia-fp4-1m` of `onprem-ai/deployment-catalog`; platform 5.6.0):

- One replica holds **31.6 GiB** resident at rest and about 33.7 GiB at the peak while the weights load.
  26.8 GiB of it is the PLE table, which the engine keeps in CUDA-mapped host memory (`VLLM_PLE_CPU_OFFLOAD=1`; the
  engine logs `Using 26.82 GiB of private CUDA-mapped host memory for this TP rank's PLE table`; "this TP rank's"
  suggests the amount may multiply with tensor parallelism). `VLLM_PLE_CPU_OFFLOAD=0` cannot start on one GPU:
  the table does not fit next to the weights.
- The profile booked 24G (compose reservation) and 48 GiB (`hardware.memory.host_bytes`) and limited the
  container to 48G. The container's cgroup showed 25.7 GiB at its peak and `docker stats` 7.1 GiB: the
  table is **not charged** to the container on this host, and a container limit does not hold it.
- The placement preview answers with GPU figures only. `host_bytes` is parsed (`ai_deploy_profiles.py`); no placement,
  check or frontend code reads it.
- Two replicas started within seconds of each other (#374), both loaded their weights, RAM and swap ran
  out (`Free swap = 136kB`) and the kernel killed one engine process. The same happened earlier when a
  second container was started next to a running replica. With `vm.panic_on_oom = 1` (set by the machine's
  setup, outside the platform; the node warns about it and leaves it, see
  [O6](../architecture/inference-node-operations-requirements.md)) the host would have rebooted instead, in a loop.

The same class of problem is not specific to this model. The repository's own earlier incidents on other
engines: a sidecar whose cgroup limit (6Gi) sat below its real footprint (about 5.0 GB anonymous plus 1.37 GB
of `/dev/shm`, which counts against the same cgroup) thrashed at the ceiling for days before the kernel killed it
([260713](../learnings/260713-paddleocr-vlm-ram-oom-vram-restart-deadlock.md)); and an OCR engine whose host RAM
grew about 8 MB per processed document (input and prefix caches that never hit) from 3.9 to 8.9 GiB, while the kubelet's
`memory.available` read 2.0 GiB where `MemAvailable` read 8.7 GiB because it counts active page cache as used
([260720](../learnings/260720-paddleocr-node-memory-eviction-cascade.md)). So what a replica holds when it serves can
exceed what it held when it became ready, and depends on the workload.

Machines differ in RAM and models in what they need: no constant in a profile or in the platform fits both. Tickets: #375 (the
gap), #374 (restarts), #277 (`/dev/shm` size), #357 (`panic_on_oom`). The figures of this one profile are corrected in
`onprem-ai/deployment-catalog#24`; this proposal is the general rule behind them.

## Prior art: what we take and what we leave

| System | How it books memory | What we take | What we leave |
|---|---|---|---|
| **This platform, VRAM** ([`gpu-memory-allocation.md`](../architecture/gpu-memory-allocation.md)) | A booking is bookkeeping; the engine enforces it through its own flag. Two bookings (hardware, engine). `free = total - sum of max(allocated, used) - used by other programs`, per replica. Any other GPU choice is advice, never a refusal | The model, including advice instead of refusal | |
| **Kubernetes** ([reserve compute resources](https://kubernetes.io/docs/tasks/administer-cluster/reserve-compute-resources/), [node-pressure eviction](https://kubernetes.io/docs/concepts/scheduling-eviction/node-pressure-eviction/)) | The scheduler books memory *requests* against `Allocatable = capacity - kube-reserved - system-reserved - eviction threshold`; limits are enforced by the kernel, reactively. The kubelet evicts on `memory.available = capacity - working set`, where the working set excludes inactive file pages; it exports PSI but does not evict on it | The reserve as a first-class setting, kernel memory included; a working-set view of file pages; PSI as a signal | Its flat request, with no serving peak or loading peak and no driver memory |
| **cgroup v2** ([kernel documentation](https://www.kernel.org/doc/html/latest/admin-guide/cgroup-v2.html), [PSI](https://docs.kernel.org/accounting/psi.html)) | `memory.min`/`low` protection, `memory.high` throttle (never kills), `memory.max` kills; a page is charged to the cgroup that created it; tmpfs counts; `memory.peak`; `memory.pressure` with `some` and `full` | `memory.max` above the booking; `memory.peak` to size; PSI `full` as the sign of thrashing | `memory.high` and `memory.min`: no named writer (Docker has no option for either) and throttling stalls an engine instead of failing it |
| **Docker** ([resource constraints](https://docs.docker.com/engine/containers/resource_constraints/)) | `--memory` hard, `--memory-reservation` soft. No admission control | The soft/hard vocabulary | Nothing to delegate to on a single host |
| **VMware vSphere** ([memory management](https://www.vmware.com/docs/perf-vsphere-memory_management)) | Reservation, limit, shares; power-on refused when the reservation cannot be met; overhead memory counts; leave at least 10 % unreserved | The reservation as the guaranteed need, the 10 % margin | Ballooning, compression and swapping as reclaim; automatic page sharing (inter-VM sharing is off by default) |
| **KVM with a passthrough device** ([Proxmox](https://pve.proxmox.com/wiki/Dynamic_Memory_Management)) | The device pins all guest memory: no overcommit, no ballooning | Pinned memory is booked in full | |
| **NVIDIA drivers** ([open kernel modules](https://github.com/NVIDIA/open-gpu-kernel-modules/blob/main/kernel-open/nvidia/os-interface.c), [a measurement on one platform](https://forums.developer.nvidia.com/t/gb10-cudamalloc-memory-is-not-charged-to-the-process-or-its-cgroup-so-the-oom-killer-and-container-limits-cant-stop-a-unified-memory-freeze-580-17/387182)) | Memory-cgroup charging is opt-in per allocation path (`__GFP_ACCOUNT`); on one platform `cudaMalloc` was uncharged while pinned and managed host memory were charged. Newer drivers add a device-memory cgroup controller (`dmem`) | Measure; do not infer from the cgroup | |
| **llama.cpp and similar** ([load modes](https://manpages.debian.org/unstable/llama.cpp-tools/llama-server.1.en.html)) | Weights memory-mapped by default (page cache that the engine needs hot), or locked, or read privately | A working-set class | The assumption that page cache is free to drop |

Our own layer is justified by what none of them models: a **serving peak** and a **loading peak** that differ,
**driver-mapped memory** the container cannot see, **GPU memory and engine flags** that decide how much host memory a
model needs, and a **replica replacement** where the old and the new replica overlap. Docker has no scheduler to
delegate to.

## Decisions

1. **The same ledger as VRAM, with the same rule: advice, not refusal.** A replica books host RAM when it is
   deployed; the node reports what the replica uses; free host RAM is computed from both, per replica. A deploy that
   does not fit goes ahead with a warning that names the replica; automatic placement requires the node to be eligible.
   The one hard check is on the node: it does not start a replica whose loading peak does not fit (decision 7).
2. **A booking is bookkeeping.** The deploy derives the container's memory limit and reservation from the booking, as it
   derives the GPU flag from the engine booking; the profile check covers the compose memory settings. An engine
   option is written from the engine booking where the engine has one. Measured use, not the cgroup, decides whether a
   replica exceeds its booking. Where nothing holds a replica the replica list says "not enforced", as for VRAM.
3. **What is booked is the memory that cannot be given back.** Four classes: *cold cache* (inactive file pages: not
   booked); *working set* (file pages the engine needs hot, such as mapped weights, and active file pages: booked);
   *anonymous* (booked); *driver-mapped, pinned and tmpfs* (booked in full; no overcommit). The classes come from
   measurement, not from the engine's name.
4. **Two bookings, and the booking is the serving peak.** The hardware booking (`hardware.memory.host_bytes`) is the
   replica's measured **serving peak** plus a margin, held for the replica's whole life. The **loading peak** is not
   booked: it is checked when a replica starts. The engine booking (optional) is what the engine is told, where it has
   a host-memory option; most do not, and then the booking is "not enforced".
5. **It is measured during the benchmark, from the metrics store, with a concise breakdown.** The node reports host RAM and CPU as metrics;
   the control plane reads them per concurrency level, as it does the GPUs' power; the benchmark file carries the series and the profile's card
   carries a five-key breakdown at the peak, built like the VRAM one (sections "The data" and "Measuring in the benchmark").
6. **The machine keeps a reserve**, per machine, with a default by role (known from the install mode) and a measured
   suggestion. The reserve is a floor: when other programs use more, their measured use counts.
7. **A start gate on the node, one queue.** A replica starts only when free host RAM (`MemAvailable` minus the unfilled
   part of the running replicas' bookings) covers its loading peak. Starts, and weight loads, are one queue per node,
   shared with the GPU memory share's start serialisation
   ([engine-memory-share-at-start](engine-memory-share-at-start.md)), shipped together with the #374 fix.
8. **Use is measured per replica and judged against the booking**, with a verdict and an alert, as for VRAM; pressure
   (PSI) is the early warning. "Other programs" is a residual.
9. **The replicas are the first to be killed.** The replicas' containers get a higher OOM score than the platform's
   processes (simpler than lowering the platform's, and moot under `vm.panic_on_oom = 1`). A pressure-based user-space
   killer (`earlyoom`) is a machine setup recommendation, not platform code.
10. **Sharing is explicit, owned by the node and counted once per sharing group**, and a later phase. A sharing group is the
    replicas on one inference node that run the same deploy profile revision. The shared part is a number of its own
    (`hardware.memory.host_shared_bytes`, proposed), booked in addition to each replica's `host_bytes`, never inside it. It
    counts once per group on the node: not once per node for all its replicas, and not once per replica. Two profiles on
    one node are two groups and share nothing. tmpfs that one replica holds for itself counts against that replica's
    booking (section "Sharing").
11. **No overcommit, no ballooning, no reclaim layer of our own.**
12. **Kubernetes nodes.** The pod is bound with `nodeName`, which bypasses the kube-scheduler; only the kubelet admits.
    The control plane keeps its ledger there too, with `Allocatable` minus the reserve as the total. The booking is the
    pod's memory request and the limit its limit; the QoS class and the PriorityClass are specified so that the replicas,
    not the platform's pods, are evicted first.
13. **Out of scope, and said so:** unified-memory machines (`hardware.memory.unified_bytes` is one pool, two ledgers would
    be wrong), NUMA placement and per-node booking, hugepages, virtual machines with ballooning, and a `/proc/meminfo`
    that a container runtime virtualises. Each needs its own measurement before it is defined.

## Vocabulary

One name per concept, in code, API, database and UI (the same rule as for VRAM):

| Concept | Name | Operator wording |
|---|---|---|
| A machine's RAM, from hardware detection | total host RAM | Total |
| RAM kept for the operating system and the platform | host RAM reserve | Reserved for the system |
| RAM one replica booked at deploy: the hardware booking | allocated host RAM | Allocated |
| RAM the replica's engine is told to use, where it has an option: the engine booking | engine host RAM limit | Engine limit |
| Booked-class memory measured for one replica's processes | used host RAM | Used |
| The measured highest used host RAM while the replica serves a benchmark | serving peak | Serving peak |
| The measured highest while the weights load | loading peak | Loading peak |
| Memory measured for everything that is not this node's replicas | host RAM used by other programs | Used by other programs |
| What planning may still place on the machine | free host RAM | Free to allocate |

The container's own `memoryNeeded` figure (`containerstats`) is a cgroup measure of one container; "used host RAM"
adds what the cgroup does not charge and leaves out cold cache. The UI names them differently ("Container memory",
"Host RAM used") so they are not read as one.

## The data

**The profile's card: a concise host-RAM breakdown, built like the VRAM one.** The same rules as the GPU breakdown
([gpu-memory-breakdown-and-logs](gpu-memory-breakdown-and-logs.md), decisions 1 to 5): it lives under `runtime`; its name says it is a
measurement; a few fixed keys on one flat level, each optional, in bytes; the parts add up to the peak, which stays at or below the
booking (a warning when it does not); measured at the peak, while the profile is benchmarked.

```yaml
hardware:
  memory:
    host_bytes: ...                  # the hardware booking: the serving peak plus a margin
runtime:
  engine_host_memory_booking_bytes: ...   # optional: only for an engine with a host-memory option
  measured_host_memory_bytes_per_replica:      # at the serving peak, while benchmarked
    model_data: 28776280883          # 26.8 GiB: the PLE table, kept in host memory
    request_caches: ...              # host caches that grow with the requests
    runtime_overhead: ...            # the rest: the engine process, the CUDA context, buffers
  measured_host_memory_loading_peak_bytes_per_replica: 36185099469   # 33.7 GiB: checked at start, not booked
```

| Key | What it holds | Where the number comes from |
|---|---|---|
| `model_data` | model data the engine keeps in host memory instead of GPU memory: an offloaded table (the PLE table), CPU-resident layers, mapped weights the engine needs hot | the engine's log line, or the offload option's size |
| `kv_cache` | a KV cache tier in host memory, where the engine has one | the engine's log line |
| `request_caches` | host caches that grow with the requests: the multimodal input cache, the prefix cache | the soak workload (below): the growth up to the plateau |
| `shared_memory` | tmpfs and shared segments inside one replica: `/dev/shm`, a table the replica keeps there for itself, inter-process buffers. Never memory that several replicas share: that is the sharing group's shared part, which no per-replica card holds (section "Sharing") | the sampler's tmpfs class |
| `runtime_overhead` | everything else the replica holds: the engine process, the interpreter and framework, the CUDA context, buffers | the peak minus the other parts, as for VRAM |

- **No `unused`**: the headroom is the booking minus the peak, computed, as for VRAM.
- **The loading peak is not a part.** It is a separate number, the input of the start gate; the VRAM card has no counterpart.
- **Parts, not memory classes.** The classes (anonymous, tmpfs, driver-mapped, file working set) are how the memory is measured and are
  metric labels. The card says what the memory is for, because that is what an operator acts on (a variant that keeps the table on the GPU,
  an engine setting that bounds a cache). The author, or the agent with the `measure-gpu-memory` skill extended to host memory, matches the
  sampler's classes at the peak with the engine's log lines, and writes the remainder as `runtime_overhead`.
- The profile check holds the card to rules as for GPU memory: the parts add up to the peak, `host_bytes` is at least the peak, a hint when a
  profile has `host_bytes` and no card.
- **The existing `host_bytes` values are placeholders.** Of the shipped profiles, 58 state 16 GiB and 3 state 32 GiB. They
  are not measurements. Until a profile carries a card, its booking counts in the ledger and is shown as "placeholder", and it
  triggers no warning on its own.
- **Booked at deploy as a snapshot**: a column on the replica row, written under the node-row lock the deploy already takes
  (as the VRAM booking is), drafted replicas count at their bookings, and existing replicas and deployed-profile snapshots are
  backfilled with the booking their snapshot holds.

**The node's settings**, in the UI: the reserve and an optional strict policy (a deploy that does not fit is refused). Strict
is off by default.

**The ledger**, carried per node like `gpu_vram_by_uuid`: total, reserve, booked, used, other programs, free; and per
replica its booking, its use and the control plane's verdict.

## Enforcement

| What | Held by | Written by | Not held |
|---|---|---|---|
| A replica's container | `memory.max` and the reservation from the compose memory | the deploy, from the booking (the node already applies the compose memory to the container) | driver-mapped memory on the measured host |
| An engine with a host-memory option | the option | the deploy, from the engine booking | an engine without one: "not enforced" |
| tmpfs (`/dev/shm`) | the cgroup | | the node sizes `/dev/shm` itself from the host's memory (a quarter, capped; by design, not the plan's `shm_size`) |
| The platform's own processes | a lower OOM score than the replicas' | the deploy, on the replicas' containers | a panic policy (#357) |

## Free host RAM

```text
free host RAM = total host RAM
              - max(host RAM reserve, host RAM used by other programs)
              - sum over the node's replicas of max(allocated host RAM, used host RAM)
```

- **The booking protects headroom**: a replica that serves less than its peak keeps its headroom, which it grows into.
- **Use protects against what is really there**: a replica using more than it booked reduces what is free.
- **Per replica, never per machine**, as for VRAM. A replica of several containers has one booking, the sum of its containers.
- **Sharing adds one term per sharing group** (phase 7, section "Sharing"): the formula above then also subtracts each group's
  shared part, once per group on the node. Until then no replica shares memory with another and the formula is complete.
- **Other programs is a residual**: `(MemTotal - MemAvailable) - sum of the replicas' used host RAM`, never below 0. The
  reserve and this figure have the same scope: whatever the replicas do not hold. During the measurement the sum of the per-process
  figures is checked against the change in `MemAvailable`.
- A replica whose use is not measured counts at its booking. Swap is not counted: it is a cushion.
- **Replacement**: as for VRAM, the node stops the leaving replica first, its booking is given back when its stop is confirmed, and
  a replacement on a machine that fits only one such replica is advice, not a refusal.
- A failed or stopped replica keeps its booking until its row is deleted (#374 is why: a failed replica restarted by an unrelated
  change must have had its RAM booked all along).

`propose-replica-placement` returns these figures per node and the deploy page shows a host-RAM bar next to the GPU bars.

## Measuring in the benchmark

Today the GPU card is measured by a person or the agent reading `vram_used_bytes` from the API about every 30 seconds while a
benchmark runs ([measuring-gpu-memory](../../planes/control/backend/docs_content/guides/measuring-gpu-memory.md)). A 30-second sample
misses spikes (the weakness #357 found in the node's memory samples), and the number lives in a journal, not in the data.

RAM and CPU should be measured the way [benchmark-energy](benchmark-energy.md) measures the GPUs' power: **the node reports metrics, the
control plane reads them from the metrics store over each level's window.** Nothing samples inside the benchmark job, and the runtime
verdict and the alerts read the same series.

- **The node reports, per replica**, through its metrics agent every few seconds (the energy design uses 2): `used host RAM` as a gauge with
  a `class` label (`anonymous`, `tmpfs`, `device_mapped`, `file_working_set`), the container's cgroup `memory.peak`, the memory
  pressure (`some` and `full` over 10 seconds), and the container's cumulative CPU seconds, next to the existing GPU series. They are stamped with
  the node's clock, which is also the benchmark window's.
- **The control plane computes the levels** when the run ends, from each level's `window_started_at` and `window_seconds`:
  - **`host_ram_used_bytes_max`**: the highest used host RAM sample in the window, the sum of the classes. Highest, not a mean: a booking is a peak.
  - **`cpu_seconds`**: the replica's CPU time in the window (counter difference, interpolated at the edges as for energy), and
    **`cpu_cores_max`**: the highest per-sample CPU use. The mean (`cpu_seconds / window_seconds`) and the CPU cost per 1,000 output tokens
    are derived, never stored, as for energy. This is what an operator needs to size the cores per replica and what a later measured CPU figure
    of the card would read.
  - **Only what was measured**: a window with no samples, or a node that cannot read a class, gives `null` for the level, never a guess; the run's
    block (`run.resource_use`: `scope`, `sample_interval_seconds`, `includes_device_mapped`) says what was in the figure.
- **In the benchmark file**, as optional series beside the existing ones (`benchmark.series-length` already checks one value per level) and a
  `run.resource_use` block. They arrive in the same schema versions as the energy series: one version bump, not two.
- **The card is derived from the file**: the serving peak is the highest `host_ram_used_bytes_max`; the breakdown comes from the class series at that
  level and the engine's log lines (above); the profile check compares `host_bytes` with the peak.
- **A soak workload** (a new workload id in the load generator's `WORKLOADS.md`) for engines whose use grows with the number of requests (the OCR
  incident: 8 MB per document): constant load long enough to see a plateau, with the growth per 1,000 requests and whether a plateau was reached. A
  profile whose use has not plateaued is a warning, and the engine's cache settings are the fix, not a bigger booking.
- **The loading peak** comes from the same series, over the replica's start; the load format is recorded in the journal, since the peak depends on it.

Mechanism (open): the cgroup's counters are readable without privilege, but they do not show the driver memory the cgroup does not charge. The
per-process view (`smaps_rollup`, the driver's device mappings) needs a narrow root-run helper (the node already has root-run programs, each for one
job) or a sampler inside the replica's PID namespace. Without it the series is cgroup-based and the run says `includes_device_mapped: false`; for an
engine like the profile above that figure would be wrong by 27 GiB, so the helper is a precondition of a host-RAM card, not an option. The
sampling interval and the cost of reading a large process's `smaps_rollup` under load are measured before the helper is chosen.

## The start gate

A replica starts only when free host RAM, taking each running replica at the larger of its use and its booking, covers its **loading
peak**. The node loads one model's weights at a time (one queue with the GPU share's serialisation), moves the replica to a visible
"waiting for host RAM" phase when it queues (with its own time limit, not the phase limits of a load), and starts the next when the
previous load reports finished. A hung load times out and releases the queue. After a node reboot with several replicas, they start one
by one; the time that takes is part of the proposal's tests. "One at a time" is stricter than needed when the summed loading peaks fit;
the gate allows two loads when they do.

## The reserve and its defaults

The role is known from the install mode (control plane, node, or both); source addresses are not used, since they are fragile behind
a bridge or a proxy. A machine without the control plane is a compute node.

| Machine | Reserve (starting point) | Covers |
|---|---|---|
| Compute node only | the larger of 4 GiB and about 6 % of the RAM | the operating system, the container engine, the node, its metrics agent |
| Node and control plane on one machine | the larger of 10 GiB and about 15 % of the RAM | the above and the control plane's database, cache, metrics store, object storage and gateway, and the page cache they rely on |

These are not measurements: the control plane's full footprint was not summed (the containers sampled were small: backend 343 MiB,
metrics store 302 MiB, object storage 215 MiB, Postgres 59 MiB, gateway 51 MiB; the container engine 0.65 GiB). **A measured suggestion
replaces the guess over time**: the node measures what everything outside the replicas uses (the 95th percentile over a few days) and the
UI shows "suggested reserve 6.2 GiB, set 4 GiB"; it is never applied silently. A machine that also runs other software shows up as a larger
figure and a warning. The advice warns when less than about 10 % of the RAM remains (the vSphere guidance). On a Kubernetes node the reserve
is the kubelet's.

## Sharing

A table that several replicas can use (the PLE table of the one-GPU profile, `VLLM_PLE_TABLE_MEMORY=shared` in the engine) would
let a machine run several one-GPU replicas where today one fits. It is a later phase (phase 7), and it changes the booking. This
section says who shares, what is booked, and how often it counts.

### Who shares: the sharing group

A **sharing group** is the replicas on **one inference node** that run **the same deploy profile revision**: their services hold
the same `deployed_profile_snapshot_digest`.

- "The same checkpoint" is too loose. The same weights with another engine version or another table layout cannot use one table.
  The deploy profile revision pins the weights, the engine image and the engine's options together.
- Replicas of two different profiles are two groups. They share nothing, also on one node.
- Replicas on two inference nodes are two groups. A shared object never crosses a node.
- A group can hold one replica. Its shared part is then booked once, for that one replica.

### What is booked: two numbers, added

- **The per-replica booking** (`hardware.memory.host_bytes`, on the replica row as `host_ram_allocated_bytes`): what each replica
  holds for itself. It does not contain the shared part.
- **The shared part** (`hardware.memory.host_shared_bytes`, proposed): what all replicas of the group use together. It is booked in
  addition to `host_bytes`, never inside it.

The shared part counts **once per sharing group on the inference node**. It does not count once per node for all the node's
replicas, and it does not count once per replica.

```text
free host RAM = total host RAM
              - max(host RAM reserve, host RAM used by other programs)
              - sum over the node's replicas of max(allocated host RAM, used host RAM)
              - sum over the node's sharing groups of max(shared allocated host RAM, measured size of the group's shared volume)
```

**Example.** A node with 8 GPUs runs 2 different LLMs. Each fits on 1 GPU, and each has 4 replicas. LLM A books `a` per replica
and a shared part `S_A`. LLM B books `b` per replica and a shared part `S_B`. The 4 replicas of A share one object. The 4 replicas
of B share another. Nothing is shared between A and B.

```text
booked = 4 * a + S_A + 4 * b + S_B
```

Two wrong readings, which the ledger must not produce: `4 * (a + S_A) + 4 * (b + S_B)` (the shared part per replica), and
`4 * a + 4 * b + S` (one shared amount for the whole node). A test of the ledger arithmetic holds exactly this case.

**A profile that changes to sharing moves the table out of `host_bytes`.** A profile whose replicas each hold their own copy of the
table counts the table inside `host_bytes`. When the profile changes to sharing, its `host_bytes` goes down by the table and
`host_shared_bytes` takes it. A profile that states the table in both keys counts it twice.

### The node's volumes and the ledger's terms are one list

The node owns one shared volume per group key (the deploy profile revision). The ledger counts one shared amount per distinct key
among the node's replicas. So the volumes on the node and the shared terms in the ledger are the same list: a volume without a
ledger term, or a term without a volume, is a defect. The group's shared part stays booked while the group has a replica row on
the node, as a replica's booking stays while its row does. The node removes the volume when the group's last replica is gone.

### The measurement must not count the shared part twice

tmpfs pages are charged to the cgroup of the container that wrote them. So the replica that built the table has the whole shared
object in its measured container memory, and the replicas that attached have none of it. The ledger counts each replica at
`max(booking, measured)`. For the replica that built the table, the ledger first takes the measured size of the group's shared
volume out of that replica's measurement. Without that step the shared part counts twice: once in the group's term and once in
that replica's measurement. The memory limit of the replica that built the table must cover the table, because the kernel holds
that container to it.

### Names (proposed)

The names pass the cold-read test (`.claude/skills/cold-read/SKILL.md`) before they are built.

| Where | Name | Meaning |
|---|---|---|
| Deploy profile, beside `host_bytes` | `hardware.memory.host_shared_bytes` | Host RAM booked once per inference node for all replicas of one deploy profile revision, in addition to `host_bytes` |
| Ledger (`HostRamLedger`), per node | `shared_host_ram_groups` | One entry per (inference node, deploy profile revision) |
| One entry of it | `deployed_profile_snapshot_digest`, `host_ram_shared_allocated_bytes`, `inference_service_replica_ids` | The group's key, its shared part, and the replicas that share it |

- **Never a `replica_` prefix.** The value belongs to the group, not to a replica, and it does not live on the replica row.
- **Never bare "shared memory" for this concept.** The card's part key `shared_memory` is tmpfs and `/dev/shm` inside **one**
  replica, and it is part of that replica's `host_bytes`. The sharing group's shared part is memory **between** replicas, and it is
  never part of `host_bytes`. A single replica that keeps the table in its own `/dev/shm` already works, at the same speed: that
  table is charged to its container and is `shared_memory` of that replica, not a shared part.
- **The profile key is a change of the deploy profile format.** It is authored in the `onprem-ai/deployment-catalog` repository
  (`spec/docs/format.md` and its schemas), not here. It passes the format's "generic fields only" rule: it applies to every engine
  that can share a table or a segment between replicas, with the same meaning.
- **The group's home is a new data structure.** It needs the owner's approval under "extend existing data structures" before it is
  written. The candidates considered: the replica row's `host_ram_allocated_bytes` does not fit, because the value is not per
  replica, and a copy on each replica row would be several copies of one fact. A column on the service row, beside
  `deployed_profile_snapshot_digest`, holds the amount as a fact of the profile revision; the groups are then the distinct digests
  among a node's replicas. A table with one row per (inference node, deploy profile revision) holds the group itself. The approval
  request decides between them.

### What it needs

- The node sizes `/dev/shm` from the profile's need instead of a quarter of the host's RAM (today by design, #277).
- A node-managed RAM-backed volume that the replicas of one sharing group mount. The compose subset refuses bind mounts and host
  namespaces; `x-ai-deploy` volume roles such as `weights` are the pattern.
- The node owns the table's lifetime.
- Accounting per sharing group, as above. The sampler's `device_mapped` and `tmpfs` classes are where the split between a replica's
  own memory and the shared part is measured.

**Sharing is not a prerequisite of anything else in this proposal.** Phases 0 to 6 work with each replica holding its own table,
inside its own `host_bytes`. **A measurement is nice to have before the implementation starts, and necessary before phase 7:** two
throwaway replicas of one profile on one machine, the table in a mount shared by hand, the second replica started with
`VLLM_PLE_SHARED_TABLE_ROLE=attach` (which can only attach, never build a second table). It shows whether the engine's sharing works
across containers, which container the kernel charges for the table, and what a second replica costs in host RAM, start time and
speed. It needs no change to the platform.

## Rollout

Which phases are built is in the status section at the top; the steps below describe the plan.

0. Independent, cheap: the replicas' OOM score. Measure the control plane machine's footprint over a few days, and one profile of a
   non-vLLM engine (a diffusers or llama.cpp profile) with the same sampler, to test the classes.
   Nice to have, not a prerequisite: the two-replica sharing measurement described under Sharing.
1. The node reports per-replica used host RAM (by class), `memory.peak`, memory pressure and CPU seconds as metrics, next to the machine
   figures it already reports (`onprem_ai_inference_node_memory_total_bytes`, `..._used_bytes`). No behaviour change. The privileged read of
   the driver's mappings is decided here.
2. The control plane reads the RAM and CPU series per benchmark level (in the schema version of the energy series), the benchmark file
   carries them, the card with its five-key breakdown, the guide and the profile check (a hint).
3. The ledger and the advice: placement and the deploy page show host RAM, eligibility for automatic placement, the reserve and its role
   defaults; placeholder bookings are flagged. Warn-only.
4. The start gate and the queue, with the #374 fix.
5. The verdict and the alert on use above the booking; PSI.
6. The engine booking where an engine has the option; variants listed with their cards.
7. Shared objects (decision 10), after the sharing measurement (see Sharing): `host_shared_bytes` in the profile format, and one
   node-owned volume and one ledger term per sharing group (the replicas on one inference node that run the same deploy profile
   revision). No earlier phase depends on it.

Each phase ships with tests: the ledger arithmetic against recorded cases (the incident among them, which the advice of phase 3 would have
flagged once the first replica carried a card), the profile check's rules on the shipped catalog, the sampler against a process with known
anonymous, tmpfs and mapped memory, and the queue under concurrent starts. Phase 7 adds the case of two sharing groups on one
node (4 replicas each of 2 profiles: `4 * a + S_A + 4 * b + S_B`). A sweep that fails a shipped profile without a card comes
only after the hint has become a warning.

## Alternatives considered

- **Refuse at deploy.** It contradicts the VRAM rule this copies, and phase 1 would refuse small models on placeholder bookings.
  An optional strict policy covers who wants it.
- **Polling the API every 30 seconds, by a person or the agent**, as for VRAM. Spikes are missed and the figure stays in a journal.
- **A sampler inside the benchmark job.** It would serve only benchmarks; the metrics path serves the benchmark, the verdict and the alerts, and
  follows the energy design.
- **The memory classes as the card's keys.** They say how memory is measured, not what it is for; they stay metric labels.
- **Container limits as the mechanism.** They do not hold driver-mapped memory on the measured host, and charging depends on the driver and
  the allocation path.
- **The operator types each model's RAM.** Error-prone and per machine; the measurement is the authority.
- **Swap as capacity.** It was exhausted at the kill. A cushion, not RAM.
- **Ballooning, overcommit, automatic page sharing.** Replicas pin their memory; hypervisors switch these off for passthrough guests.
- **The `panic_on_oom` policy.** Decided apart from this proposal: the node reports the setting and does not change it ([O6](../architecture/inference-node-operations-requirements.md)).

## Open questions

- How the sampler reads the engine's processes (a root-run helper or a sampler in the replica's PID namespace), and what `smaps_rollup`
  costs under load.
- Completeness: which figure is the authority for "the host RAM this profile needs". A sum of classes is only as complete as the list
  of classes, and every class found so far was found by an incident. The candidate is the machine's own figure: on an otherwise idle
  node, the drop in `MemAvailable` from before the start to the loading peak and to the serving peak. The classes then explain that
  figure and never replace it. Open: whether the card's peak is that drop, and whether the part the classes do not explain is
  written as a part of its own (named for what it is: memory the replica caused that no class shows) instead of disappearing
  into `runtime_overhead`.
- Completeness: memory that no per-process view shows. The GPU driver allocates kernel memory for a process (its own bookkeeping,
  page tables, firmware buffers) that is mapped into no process, so neither the cgroup nor `VmRSS` nor `smaps_rollup` counts it.
  Only the machine's figures (`MemAvailable`, and `/proc/meminfo` fields such as `Slab` and `VmallocUsed`) show it. Open: how large
  it is per replica on the measured host, whether it grows with the GPU count or the context length, and whether the sampler can
  attribute it at all or it stays in the residual.
- Completeness: the residual while replicas run. Today "other programs" is everything the replicas' figures do not hold, so memory
  a replica causes but no class attributes counts as other programs, not as that replica. Open: whether the residual is split into
  the platform's own measured processes and an unattributed rest, and whether an unattributed rest that grows after a replica starts
  is a warning, so a memory kind the classes miss shows up as a figure instead of as an out-of-memory failure.
- Completeness: memory charged to whoever touched it first. The kernel charges a page cache page and a tmpfs page to the cgroup of
  the first process that touched it: weights read by an earlier container or by the node's download, a `/dev/shm` segment created by
  another replica. Open: whether per-replica figures from the cgroup are trusted at all for these classes, or measured per process
  only.
- Completeness: memory counted twice. `VmRSS` counts a page shared by several processes once per process, so summing it over a
  replica's processes (one per tensor-parallel rank, helpers) overstates the replica. `Pss` in `smaps_rollup` divides shared pages
  among the processes that map them. Open: whether the sampler sums `Pss`, and what a driver mapping shared between ranks counts as.
- Completeness: memory outside the container that the replica causes: the container runtime's process for the container, the
  buffered container log, the GPU driver's own background service. Open: whether each counts against the replica or against the
  reserve, and how large each is.
- Completeness: swap. Replica memory that was swapped out lowers both the cgroup's `memory.current` and the drop in
  `MemAvailable`, so a measurement on a host under pressure understates the need. Open: whether a benchmark measurement is valid
  only when the replica used no swap (the cgroup's `memory.swap.current` stays 0 over the window), or adds the swap it used.
- On hosts that do charge driver-mapped memory to the cgroup (one was observed elsewhere): whether the limit and the booking then count it twice.
- The reserve's percentages, and machines with other software.
- Which engines have a host-memory option, to fill the enforcement table as the GPU document does.
- Whether host RAM multiplies with tensor parallelism (the engine's log says "this TP rank's table"); to be measured with two GPUs.
- Host-memory tiers of the KV cache in engines (CPU offload, cache servers): unresearched.
- Whether the engine's shared table works across containers, which container the kernel charges for it, and its cost: the sharing measurement, nice to have before the
  implementation, necessary before phase 7.
- Sharing: whether `deployed_profile_snapshot_digest` is the right key of a sharing group, or whether a narrower key (the weights,
  the engine image and the table's options alone) lets two profile revisions that differ elsewhere share one table.
- Sharing: where the shared part lives. A column on the service row beside `deployed_profile_snapshot_digest` holds a copy per
  service when two services run the same digest; a table with one row per (inference node, deploy profile revision) holds the group
  itself. The approval request under "extend existing data structures" decides.
- Sharing: whether the group's term is `max(shared allocated host RAM, measured size of the group's shared volume)`, or the shared
  booking alone.
- Sharing: whether the shared part stays booked while the group has any replica row on the node, stopped and failed replicas
  included, and whether the node removes the shared volume only when the group's last replica row is gone.

## Evidence

One one-GPU replica, a derivative of the pinned image with the profile's kernel caches baked in, 61.6 GiB host, kernel 7.0, NVIDIA driver 595.71.05:

| | |
|---|---|
| Engine process after ready | `VmRSS` 31.6 GiB = `RssFile` 27.3 (the two driver mappings of `/dev/nvidiactl`, 23.8 and 3.0 GiB, are 26.8 of it) + `RssAnon` 3.8 + `RssShmem` 0.3 |
| Peak while loading | `RssAnon` 6.4 GiB on top of 27.3 GiB: 33.7 GiB |
| Cgroup under 16 concurrent long requests | `memory.max` 48 GiB, `memory.peak` 25.67 GiB, `anon` 6.34, `file` 13.94 (weight page cache), `docker stats` 7.1 GiB |
| `VLLM_PLE_CPU_OFFLOAD=0` | CUDA out of memory while loading (94.31 GiB held of 94.97 GiB) |
| `VLLM_PLE_TABLE_MEMORY=shared`, `/dev/shm` 32 GB | starts, cgroup `shmem` 27.16 GiB, `docker stats` 34.3 GiB, same speed; with the node's 15.4 GiB `/dev/shm`: `No space left on device` |
| `VLLM_PLE_TABLE_MEMORY=disk` | does not start: `io_uring` blocked by the default seccomp profile; without it a C++ `runtime_error` |
| Kernel kills | `Out of memory: Killed process ... (VLLM::EngineCor) ... file-rss:28182476kB`, `Free swap = 136kB`, container `OOMKilled=true` |
| Placement preview | GPU figures only |
| GPU memory | peak 93.23 GiB against the card's 93.32 GiB: unchanged |
| Earlier incidents on other engines | [260713](../learnings/260713-paddleocr-vlm-ram-oom-vram-restart-deadlock.md), [260720](../learnings/260720-paddleocr-node-memory-eviction-cascade.md) |

Not yet measured: the serving peak at the highest benchmark concurrency, a second engine, a host that charges driver memory to the cgroup,
and tensor parallelism of two.

## The architecture document this becomes

`docs/architecture/host-ram-allocation.md`, built the way
[`gpu-memory-allocation.md`](../architecture/gpu-memory-allocation.md) is:

| Section | Comes from |
|---|---|
| Scope | the Problem, trimmed: what the document defines and what it leaves to the node |
| Vocabulary | the vocabulary table above |
| The booking | decisions 1 to 4, the four memory classes, the placeholder rule |
| Two bookings: the hardware booking and the engine booking | decision 4, the card, and the enforcement table of engines |
| Enforcement | the enforcement table |
| Free host RAM | the formula, the residual and the replacement rules |
| Measuring in the benchmark | decision 5 and its section: the series, the levels, the soak workload |
| The host-RAM card | the five-key breakdown, the loading peak, the rules |
| The reserve | decision 6 and the defaults |
| Placement and the start gate | the advice, the eligibility, the queue |
| Verdict and alerts | decision 8 |
| Shared objects | decision 10 and the Sharing section (the sharing group, the shared part per group), when phase 7 is built |
| Kubernetes nodes | decision 12 |
| What it does not cover | decision 13 |

Other documents that change with it: `gpu-memory-allocation.md` (a pointer, and the shared terms), the profile format
(the catalog's `spec/docs/format.md` and its schemas: `host_bytes`, `host_shared_bytes`, the measured host-RAM card and the benchmark file's resource series),
`replica-benchmark-runs.md` and `benchmark-energy.md` (the RAM and CPU series), the load generator's `WORKLOADS.md` (the soak workload),
`metrics-and-observability.md` (the new metrics and the alert),
`inference-service-lifecycle.md` (the start gate and the queue), the measurement guide and the `measure-gpu-memory` skill.
