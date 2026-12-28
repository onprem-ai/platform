# Host RAM allocation

## Scope

This document defines how the control plane books host RAM for inference service
replicas, how it computes what is free on an inference node, how it warns when a
deploy does not fit, and which processes the kernel stops first when an inference node
runs out of memory. It is the counterpart of
[`gpu-memory-allocation.md`](gpu-memory-allocation.md) and follows the same rule: a
booking is advice, never a refusal (AGENTS.md, "warn and hint, never block a
deployment").

What is built is the warn-only ledger and the replicas' OOM score. What is proposed and
not built is listed in the status section of
[`host-ram-booking.md`](../proposals/host-ram-booking.md).

## Vocabulary

One name per concept, in code, API, database and UI:

| Concept | Name | Operator wording |
|---|---|---|
| A node's RAM as installed, from its hardware inventory (`memory_total_bytes`) | total host RAM | Total |
| Host RAM one replica booked at deploy: the profile's `hardware.memory.host_bytes` | allocated host RAM | Allocated |
| What a replica's containers hold by their own memory accounting, as the node reports it (`ContainerTelemetry.memory_used_bytes`) | container memory used | Container memory |
| The largest `memory` limit a container runs with | container memory limit | Container limit |
| What planning may still book on the node (below) | free host RAM | Free to allocate |

Container memory is not used host RAM in the sense of the proposal: memory the kernel
does not charge to the container (driver-mapped memory, such as an engine table kept in
CUDA-mapped host memory) is not in it. A replica can hold more than its container memory
and its booking both say.

## The booking

- A replica books allocated host RAM when it is deployed: the `hardware.memory.host_bytes`
  of the profile its service runs (the catalog's, or the service's deployed profile
  snapshot for replicas added later). The deploy writes it to
  `desired_inference_service_replicas.host_ram_allocated_bytes`, on the replica row, under
  the node-row lock the deploy takes for the VRAM booking, so two concurrent deploys onto
  one node see each other's bookings.
- A profile that states no `host_bytes` books nothing: the column is NULL, never an
  invented amount, and the replica counts at its measured container memory, or not at
  all.
- The booking lasts as long as the replica's row: while the replica is stopped, failed,
  waiting for downloads or being stopped after an undeploy. A failed replica that an
  unrelated change restarts had its RAM booked all along.
- The booking is a snapshot: a later change to the profile does not change it.
- The booking is only what the replica holds for itself. Memory that several replicas
  share (one table that the replicas of one deploy profile revision on one inference node
  use together) is never written to `host_ram_allocated_bytes`, not as a whole and not
  split among the replicas. It gets a booking of its own, counted once per sharing group
  (the Sharing section of [`host-ram-booking.md`](../proposals/host-ram-booking.md)). A
  table each replica holds for itself, in its own `/dev/shm`, is part of that replica's
  booking.
- Replicas deployed before the column existed are filled at the control plane's start
  (`control_plane.host_ram_allocation.fill_host_ram_allocated_from_snapshots`) from the
  deployed profile snapshot their service runs, because migration 0135 cannot reach
  object storage. Only a NULL row is written, so every control-plane backend instance may
  run it at once. A snapshot that cannot be read gets one error report
  (`host-ram-booking-fill-failed`) naming its service, and its replicas stay NULL until
  the next start. A snapshot that states no `host_bytes` is read again at each start and
  leaves its replicas NULL.

### Placeholder bookings

Most shipped profiles state 16 GiB or 32 GiB: values written before anything was
measured. The proposal marks such a booking "placeholder" until the profile carries a
measured host-RAM card. No profile can carry one yet (the deploy profile format has no
such key), so the control plane has no signal that tells a measured booking from a
placeholder one, and marks none: every booking is the profile's stated value. The
placeholder flag arrives with the card.

## Free host RAM

```text
free host RAM = total host RAM
              - sum over the node's replicas of max(allocated host RAM, container memory used)
```

- **The booking protects headroom**: a replica that holds less than it booked grows into
  it under load.
- **The measurement protects against what is there**: a replica whose containers hold
  more than it booked takes that much.
- **Per replica, never per node**, as for VRAM. A replica of several containers counts
  the sum of its containers' memory.
- A replica whose containers the node does not report (not running) counts at its
  booking.
- **Negative means overbooked**: the node has promised or holds more than its RAM, and
  every surface says "overbooked by <size>".
- **Not counted**: a host RAM reserve for the operating system and the platform, memory
  programs outside the replicas hold, and memory the container accounting does not see.
  Free host RAM is what the bookings leave of the total, not what the machine can still
  give; the API says so where it describes the figure.
- A node that reported no RAM size has no free figure.
- Replicas drafted in a deploy request, or in the deploy page's list, count at their
  bookings; replicas the same request replaces give back what they hold.

`control_plane.host_ram_allocation.read_host_ram_ledgers` computes the ledger from the
replica rows and the node's latest telemetry.

## Where it is shown

- **The `inference_service_inventory` channel** carries it per inference node as
  `host_ram` (`HostRamLedger`): `memory_total_bytes` (the node's RAM, under the name its
  hardware inventory gives it), `host_ram_allocated_bytes`,
  `container_memory_used_by_replicas_bytes`, `free_host_ram_bytes`,
  `largest_container_memory_limit_bytes`, `container_memory_limit_above_total_host_ram`,
  and per replica its booking, its container memory and its container limit
  (`replica_bookings`).
- **`POST /api/v1/inference-services/propose-replica-placement`** answers
  `host_ram_allocated_bytes_per_replica` and `profile_largest_container_memory_limit_bytes`
  for the profile, and per inference node its `host_ram` ledger,
  `free_host_ram_after_draft_bytes` (the list counted) and
  `profile_container_memory_limit_above_total_host_ram` (the profile's limit against the node's
  RAM).
- **The Servers page** (`NodeCards.vue`): the node's RAM box shows Allocated, Free to
  allocate ("overbooked by <size>" with a warning icon when negative) and Container limit
  ("<size>, above RAM" when it is). The info icon opens the figures per replica and what
  is not counted.
- **The deploy page**: the requirements say what one replica allocates; each node above
  its GPUs (`DeployGpuChooser.vue`) shows its host RAM once the list is counted and the
  profile's container memory limit with its verdict against the node's RAM.

## Warnings

A deploy is never refused, disabled or hidden for host RAM. Each replica of a deploy, and
each entry of the deploy page's list, is judged by `host_ram_warnings` beside the GPU
rules (`control_plane.replica_placement.replica_warnings`), and each warning names its
replica:

| Code | Headline | When |
|---|---|---|
| `host-ram-insufficient` | Not enough host RAM | The node's free host RAM, the list counted, is below the replica's booking. The text names what is free, the total, what other replicas booked and by how much the node is then overbooked. |
| `host-ram-size-unreported` | Host RAM size unknown | The replica books host RAM, and the node reported no RAM size. |
| `container-memory-limit-above-host-ram` | Limit above host RAM | A container of the profile sets a memory limit larger than the node's RAM: the limit does not stop the container before the RAM runs out; the kernel does. |

Automatic placement does not read host RAM: a node is eligible on its GPUs alone, and a
replica it places on a node short of RAM carries the warning.

## The replicas are the first to be killed

When a machine runs out of memory, the kernel's OOM killer stops the process with the
highest badness, its memory plus its OOM score adjustment's share of the RAM. The
lifecycle manager creates every replica container with `OomScoreAdj` 1000, the highest
(`ReplicaOOMScoreAdjustment`, `internal/containers/materialization.go`); the machine's own
processes (the lifecycle manager, the container engine, a control plane on the same
machine) keep 0 or lower. The kernel therefore stops a replica first, and among several
replicas the one holding the most memory; the replica fails with an error the node
reports ("Not enough RAM"), and the machine keeps running.

- Raising a score needs no privilege. The node's container admission check
  (`planes/inference/container-admission-control/admission.go`) admits `OomScoreAdj` only
  from 0 to 1000 and refuses a negative value, which would shield a container and make
  the kernel stop the machine's own processes first.
- Containers created before this release keep their score until the node creates them
  again (a restart or a redeploy of the replica).
- With `vm.panic_on_oom` set to 1 or 2 the kernel panics instead of choosing a process,
  and the score has no effect. The node reports that setting and leaves it
  ([O6](inference-node-operations-requirements.md)).
- Benchmark and other replica job containers keep the default score.

## What it does not cover

Unified-memory machines (`hardware.memory.unified_bytes`), NUMA placement, hugepages,
virtual machines with ballooning, swap (a cushion, not capacity), and Kubernetes nodes.
The rest of the proposal's design is listed in its status section.
