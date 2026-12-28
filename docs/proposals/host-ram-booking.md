# Host RAM measurement, reserve and placement

The [host RAM ledger](../architecture/host-ram-allocation.md) already books
`hardware.memory.host_bytes` and warns about overbooking. The container
figures can miss memory mapped by the GPU driver. This proposal would
measure that gap, distinguish loading and serving peaks and use the
measurements for placement.

## The proposed profile measurements

Record the components at the serving peak in bytes. Report a warning when
the peak exceeds the booking. Record the loading peak separately for the
start queue.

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

Flag bookings without measurements as placeholders. Decide whether those
profiles qualify for automatic placement. Show pressure and use above the
booking, and offer an optional strict policy to refuse a deploy that does
not fit. Where the engine supports a host memory limit, measure variants
with the limit set. Verify the sampler against known anonymous, tmpfs and
mapped allocations and test the queue with concurrent starts.

## Measuring in the benchmark

Today the GPU card is measured by a person or the agent reading `vram_used_bytes` from the API about every 30 seconds while a
benchmark runs ([measuring-gpu-memory](../guides/models-and-deployments/measuring-gpu-memory.md)). A 30-second sample
misses spikes, and the number lives in a journal, not in the data.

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
let a machine run several one-GPU replicas where today one fits. It is a separate step, and it changes the booking. This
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

Check whether operators understand the names before adding them to the profile format.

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

- The node sizes `/dev/shm` from the profile's need instead of a quarter of the host's RAM.
- A node-managed RAM-backed volume that the replicas of one sharing group mount. The compose subset refuses bind mounts and host
  namespaces; `x-ai-deploy` volume roles such as `weights` are the pattern.
- The node owns the table's lifetime.
- Accounting per sharing group, as above. The sampler's `device_mapped` and `tmpfs` classes are where the split between a replica's
  own memory and the shared part is measured.

**Sharing is not a prerequisite of anything else in this proposal.** The other changes work with each replica holding its own table,
inside its own `host_bytes`. **A measurement is nice to have before the implementation starts, and necessary before sharing:** two
throwaway replicas of one profile on one machine, the table in a mount shared by hand, the second replica started with
`VLLM_PLE_SHARED_TABLE_ROLE=attach` (which can only attach, never build a second table). It shows whether the engine's sharing works
across containers, which container the kernel charges for the table, and what a second replica costs in host RAM, start time and
speed. It needs no change to the platform.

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
  implementation, necessary before sharing.
- Sharing: whether `deployed_profile_snapshot_digest` is the right key of a sharing group, or whether a narrower key (the weights,
  the engine image and the table's options alone) lets two profile revisions that differ elsewhere share one table.
- Sharing: where the shared part lives. A column on the service row beside `deployed_profile_snapshot_digest` holds a copy per
  service when two services run the same digest; a table with one row per (inference node, deploy profile revision) holds the group
  itself. The approval request under "extend existing data structures" decides.
- Sharing: whether the group's term is `max(shared allocated host RAM, measured size of the group's shared volume)`, or the shared
  booking alone.
- Sharing: whether the shared part stays booked while the group has any replica row on the node, stopped and failed replicas
  included, and whether the node removes the shared volume only when the group's last replica row is gone.
