# Node-managed volumes: weights, kernel caches and shared memory

Status: proposal. Brings together #409 (a persistent kernel cache per inference node), the sharing phase of
`docs/proposals/host-ram-booking.md` (phase 7, decision 10) and its gate #378, and the weights volumes that
exist today, as one mechanism.

## Problem

A replica's container gets two kinds of storage today: the model's weights, mounted read-only from the cached
file set the inference node downloaded (`x-ai-deploy: {weights: <role>}`), and the profile's read-only
`container-files/`. Everything else it writes lives in the container and is gone when it stops. The compose
subset refuses host paths, host namespaces and external volumes, so a profile cannot work around that.

Two needs do not fit:

- **Kernel caches (#409).** Engines compile GPU kernels at start, up to about 20 minutes for large profiles.
  Every start compiles again, so profiles bake caches into their images, and a baked cache is tied to the
  machine it was warmed on: a cache warmed on an AVX-512 CPU killed the engine with SIGILL on an Intel Core node
  (`docs/learnings/261125-baked-kernel-cache-sigill-intel-core.md`).
- **Tables several replicas could share (host RAM proposal, phase 7; #378).** The one-GPU Qwen3.8 Flash Next
  replica holds a 26.8 GiB PLE n-gram table in host RAM. Two replicas hold it twice and do not fit a 61.6 GiB
  machine; on 2026-12-01 two of them next to a running replica exhausted the RAM and the kernel and earlyoom
  killed engines (#473). The engine can keep the table in shared memory and let a second replica attach to it
  (`VLLM_PLE_TABLE_MEMORY=shared`, `VLLM_PLE_SHARED_TABLE_ROLE=attach`), but each container has its own
  `/dev/shm`: two containers never see each other's.

Both are data that one replica writes and others reuse, which the inference node must create, key, guard while
it is written, account for and remove. Weights are the same with the node as the writer. Designed separately,
the three would get three lifecycles, three ways to say who may write, and three places in the Storage view and
the RAM ledger. Designed together, a newcomer learns one pattern.

## Decisions

1. **One mechanism, three roles.** A named volume of the compose subset may carry exactly one `x-ai-deploy` role:
   `weights`, `cache` or `shared-memory`. The inference node creates and owns every such volume; a profile never
   names a host path, a size on disk or a lifetime.
2. **The role says the medium, who writes and how long it lives** (table below). Nothing else in the format does.
3. **One key function.** Which replicas share a volume is decided by a key the node computes: a canonical hash
   over role-specific inputs (#409, design question 1, decided 261125). Two replicas share a volume only when
   their keys are equal, and only on one inference node; nothing is shared between machines.
4. **Fill once, then use.** A `cache` or `shared-memory` volume is either `empty` or `filled` when a replica
   starts. The first replica of a key fills it; the node starts the next replica of the same key only when the
   filler is ready, and that replica finds it `filled`. The container learns which from one environment
   variable per volume, `AI_DEPLOY_VOLUME_<NAME>=empty|filled`; how an engine acts on it (compile and write,
   build the table, attach to it) is the profile's own wiring in `compose.yaml` and `container-files/`, never a
   field of the format ("Generic fields only", `docs/architecture/ai-deploy-profiles/format.md`).
5. **A failed fill is thrown away.** A volume whose filler failed before it was ready is discarded, not reused:
   a half-written kernel cache or table crashes the next start.
6. **Counted once, where it lives.** A weights or cache volume counts against the disk of the cached file set
   directory and shows in the node's Storage view. A shared-memory volume counts against the machine's host RAM
   once, in the host RAM ledger (host RAM proposal, decision 10), not once per replica.
7. **Operators can see and clear every volume** per inference node (UI, API, MCP, node CLI). Clearing a volume
   a running replica uses is refused with the replicas that use it.

## The three roles

| | `weights: <role>` (exists) | `cache: <name>` (#409) | `shared-memory: <name>` (new) |
|---|---|---|---|
| Holds | a cached file set: the checkpoint the deploy names | what an engine writes to start faster next time: compiled kernels, autotuning results | what replicas of one model would otherwise each hold in RAM: a lookup table, an embedding table |
| Medium | disk, in the cached file set directory | disk, in the cached file set directory, `kernel-caches/` | RAM: a tmpfs the node creates with the declared `size` |
| Who writes | the inference node (download), before the replica starts | the filling replica; then each replica of the key | the filling replica only |
| Mount | read-only | read-write | read-write for the filler, read-only for the others (if the engine's attach allows it; #378 answers) |
| Key inputs | the model weights cache key (exists) | schema version, engine image digests, normalised command and environment, `model`, CPU, GPUs, driver branch (#409) | schema version, engine image digests, normalised command and environment, `model`, the volume's name and `size` |
| Survives a container stop | yes | yes | yes, while another replica of the key uses it, then for a grace period (default 10 minutes) so a redeploy reuses it |
| Survives a reboot of the machine | yes | yes | no: RAM. The next replica finds it `empty` and fills it again |
| Removed | when no deployment references it (exists) | when no deployment of its key exists on the node, after a grace period, and above a size cap per node (#409 question 4) | after the last replica of its key stopped and the grace period ended |
| Counted against | disk (Storage view) | disk (Storage view) | host RAM, once per machine (RAM ledger) |
| Second, unrelated model that uses it | every model | every engine that compiles (vLLM, SGLang, TensorRT-LLM) | DeepSeek V4 and V4.1 Engram tables, Gemma 3n per-layer embeddings, Qwen3.8 PLE tables |

## The common lifecycle

```
declared in compose ──> key computed by the node ──> volume exists? ──no──> created empty
                                                          │                     │
                                                         yes                    │
                                                          │                     v
                                      filled <── filler ready <── first replica fills (AI_DEPLOY_VOLUME_<NAME>=empty)
                                        │                               │
                                        v                               └─ fails before ready ──> discarded
                    later replicas start (AI_DEPLOY_VOLUME_<NAME>=filled)
                                        │
                     last user stops ──> grace period ──> removed (shared-memory; cache by its own rules)
```

- **Start gate.** While a volume of a key is being filled, the node holds back every other replica of that key
  on that node, with the status "Waiting for <volume> to be filled by replica <id>". This is the same gate the
  host RAM proposal uses for concurrent starts; it also avoids the start storm of #374. A wait never blocks a
  deploy: the deploy is accepted and the replica waits.
- **What "ready" is.** The filler is ready when its replica reaches READY. A profile whose engine fills the volume
  later than that is a profile bug, the same as an engine that answers its health check too early.
- **Kernel caches keep #409's rules** within this lifecycle: the key, the `cache-key.yaml` manifest, seeding from
  an AVX2-warmed image cache, the size cap and the `kernel-caches/` folder outside the node's data directory.
  After the fill, replicas of the key write new kernels into the cache while they run; whether that needs a
  per-file lock or a scratch directory promoted by an atomic rename is #409's question 2 and stays open there.
- **Shared memory is written once.** After the fill, the volume is read-only for every replica, so no replica can
  corrupt a table another one reads.

## Accounting

- **tmpfs is charged to the cgroup that first touches a page.** The filler's container limit must cover the table:
  the filler's booking includes the volume's `size`, the other replicas' bookings do not. When the filler's
  container is removed, the kernel moves the charge to the parent cgroup; the pages stay in RAM and in the
  ledger until the volume is removed.
- **The ledger counts a shared-memory volume once per machine**, as an entry of its own next to the replicas, with
  the replicas that use it. Placement (#375) adds the `size` only for the first replica of a key on a machine.
- **Swap.** A tmpfs can be swapped out; a table that is swapped makes every lookup a disk read. The volume is
  created without `noswap` today (Linux 6.4 and newer offer it); whether to set it is an open question.

## Format changes

In `docs/architecture/ai-deploy-profiles/compose-subset.md`, "Used":

- `volumes`: named volumes, each with exactly one `x-ai-deploy` role: `{weights: <role>}` (a weights role of
  `ai-deploy.yaml`), `{cache: <name>}` or `{shared-memory: <name>, size: <Compose size>}`. A `size` is required for
  `shared-memory` and refused for the other roles.
- A service mounts a `weights` volume read-only (`:ro`), a `cache` volume read-write, a `shared-memory` volume
  without a mode: the node decides, read-write for the filler, read-only for every replica that starts with
  `filled`. A mode on a `shared-memory` mount is refused.

What a deploy writes into the plan gains, per `cache` and `shared-memory` volume, the key and the volume's state
at the replica's start, so the node and the plan agree on which replica fills. Both validators and
`contracts/deployment-plans/compose-subset-conformance.yaml` cover the new roles.

## Inference node changes

- Compute the keys (one function, inputs per role) and keep, per volume: key, role, location, state (`empty`,
  `filling` with the filler's replica id, `filled`), size, users, last used.
- Create a `cache` folder under `<cached file set directory>/kernel-caches/<key>/` (#409) and a `shared-memory`
  volume as a Docker volume of the `local` driver with `type=tmpfs` and `o=size=<size>`, named
  `onprem-ai-shared-<first 16 hex of the key>`.
- Hold the start gate, set `AI_DEPLOY_VOLUME_<NAME>`, mount the volume per role and state, discard a volume whose
  filler failed, remove volumes after their grace period, and treat a shared-memory volume as `empty` after the
  machine rebooted.
- Report every volume in the node's snapshot: Storage view for disk, the RAM ledger for shared memory, with the
  replicas that use it.

## Rollout

0. **Measurement (#378), before anything else of the shared-memory role:** two throwaway replicas of the one-GPU
   Qwen3.8 Flash Next profile on one machine, the table in a tmpfs volume mounted into both by hand, the second
   with `VLLM_PLE_SHARED_TABLE_ROLE=attach`. It shows whether the engine attaches across containers at all,
   whether it can attach read-only, and what the second replica costs in RAM, start time and speed. If it does
   not work, phases 4 and 5 wait for the engine, and phases 1 to 3 stand on their own. The same measurement
   covers the cheaper variants first: two replicas of the disk card (#63) on one machine (the per-replica
   figures are measured, the pair is not), and the table read through the page cache (buffered or `mmap`) instead
   of `O_DIRECT`, whose pages the kernel shares and can reclaim (see "What the first measurements ... add").
1. The key function and the volume registry on the node, with `weights` volumes moved onto it (no behaviour
   change).
2. The format: `cache` and `shared-memory` roles in the compose subset, validators and conformance.
3. `cache` volumes (#409): the kernel cache, with its seeding, cap, clearing and Storage view.
4. `shared-memory` volumes: the start gate, the fill handshake, read-only after fill, grace period, reboot.
5. Accounting with the host RAM ledger (host RAM proposal, phase 7): booked once per machine, placement aware.

## What the first measurements and the 2026-12-01 incident add

Added after the proposal was merged, from the disk card (deployment-catalog #63), the out-of-memory incident of
2026-12-01 (#473) and the research for #487.

**1. What fits on the 61.6 GiB machine.** The incident is the acceptance case: a running two-GPU replica (about
16 GiB of host RAM) and two one-GPU replicas. Per replica, measured: private table 31.6 GiB resident (33.7 GiB
while loading, #375); disk table 4.7 to 5.5 GiB at rest, 8.3 GiB at its start peak (#63). Shared table: expected,
not measured.

| Three replicas (one two-GPU, two one-GPU) | Host RAM | Fits 61.6 GiB |
|---|---|---|
| Private table in RAM (today) | 16 + 2 x 31.6 = 79 GiB | no, not even without the two-GPU replica (63.2 GiB) |
| Table on disk (#63) | 16 + 2 x 5.5 = 27 GiB, 33 GiB at the starts | yes, per-replica figures; two together are not measured |
| Shared table in RAM (this proposal) | 16 + 27 + 2 x ~4 = ~51 GiB | expected yes, with 10 GiB left; unmeasured (#378) |

The disk route needs no platform change and already fits. The shared-memory role is worth its cost only where
the prefill speed of the in-RAM table matters (the disk card's prefill is 22 to 28 % slower). The order of the
rollout below follows from that.

**2. The page cache already shares read-only data between containers, with no volume role.** Weights are shared
this way today: every replica mounts the same cached file set read-only and the kernel keeps one copy of the pages.
A table that is a file of the checkpoint, read through the page cache (a buffered read or an `mmap`) and not with
`O_DIRECT`, would be shared the same way, with no fill step, no start gate and no extra accounting. It is also
the safer memory class: clean file pages are reclaimable (the kernel drops them under pressure instead of
killing a replica), tmpfs is not. The disk card reads with `O_DIRECT` (native AIO) because the engine's own reader
does, so it bypasses the cache. Whether a buffered or `mmap` reader of the same table gives the speed of the
in-RAM table is not known; it is the cheapest thing #378 can measure and may remove the need for the
`shared-memory` role for tables that are derived from checkpoint files. A table the engine builds at start (not a
file of the checkpoint) still needs the role.

**3. tmpfs is the one memory class no OOM killer can free.** Killing the replicas that use a shared-memory volume
frees their own memory and never the table, so under pressure the kernel or earlyoom kills replicas for nothing
while the table stays. This argues for:

- a hard bound: the sum of the `size` of all shared-memory volumes on a machine stays below a fraction of its RAM
  (a default of one half, to be measured), refused or warned at deploy with the numbers (#375);
- the ledger counting the volume as unreclaimable and the replicas' bookings separately, so the free-RAM figure the
  start gate uses is the real one;
- the volume's lifetime following its users (decision 7 and the grace period), so an idle table does not hold
  27 GiB for nobody.

**4. A failed fill must be observed, not timed out.** Decision 5 discards a volume whose filler failed. The node
has to learn about the failure deterministically, from the container's exit and its out-of-memory events
(#487: the cgroup's `oom_kill` counter, Docker `oom` events, `memory.oom.group=1` so a kernel kill ends the whole
container instead of leaving a hung engine that is still "filling"), not from a health-check timeout. A filler
killed by a userspace killer (earlyoom) leaves no kernel trace; it is the case the kill hook of #487 covers.

**5. The start gate must count load peaks, not resident figures.** A one-GPU replica needs 33.7 GiB while
loading and 31.6 GiB at rest; the disk card 8.3 GiB at its start and 5.5 GiB at rest. The gate (host RAM proposal,
"The start gate") admits a replica when the free RAM covers its peak, and a shared-memory volume is created
before the filler's peak, so the gate adds the volume's `size` to the filler's own start peak.

## Alternatives considered

- **The table through the page cache** (consideration 2 above): no volume role, reclaimable, shared for free. An
  alternative for tables that are files of the checkpoint, to be measured with #378 before the `shared-memory`
  role is built.
- **Share `/dev/shm` between containers (`ipc: shareable` / `ipc: container:<name>`).** Couples the two
  containers' lifetimes (the second cannot outlive the first), exposes every other shared segment of the first
  container, and is a host-namespace option the compose subset refuses on purpose. A volume says exactly what is
  shared.
- **A host path the profile names (`/dev/shm/...`, `/var/cache/...`).** The compose subset refuses host paths so
  that where data lives is the node's decision; a profile could otherwise reach anything on the machine.
- **Bake caches into images (today).** Tied to the warming machine's CPU, driver and GPU (#409, SIGILL), and the
  image grows with every cache.
- **Keep the PLE table on disk instead of sharing it in RAM.** Merged as its own card
  (`qwen38-flash-next-nvidia-fp4-1m-disk`, deployment-catalog #63): about 5 GiB of host RAM per replica, decode as
  fast as with the table in RAM, prefill 22 to 28 % slower. It is the answer for machines where prefill speed
  matters less than fitting more replicas; sharing in RAM is the answer when both matter. The two do not exclude
  each other.
- **Three separate designs.** Three lifecycles and three operator surfaces for one pattern.

## Open questions

1. Can a replica attach to the table read-only, or does the engine's attach need write access? (#378)
2. Kernel cache writes after the fill: per-file lock or scratch directory and atomic promote? (#409, question 2)
3. What does a replica waiting at the start gate show, and how long may it wait before the wait itself is
   reported?
4. `noswap` for shared-memory volumes, where the kernel offers it? Hugepages (`huge=always` on the tmpfs) for
   fewer TLB misses on a large table? The measurement of phase 0 can compare both.
5. May replicas of two different inference services with the same key share a volume? The key says they run the
   same model, image and settings; a control plane serves one organisation, so the proposal says yes.
6. How long does refilling a shared-memory volume take after a reboot, and does a replica waiting at the start gate
   meanwhile show that duration? The measurement of phase 0 records it.
7. Does the engine have a buffered or `mmap` reader for the PLE table (so the page cache can share it), or only
   the `O_DIRECT` reader of the disk mode? If it has one, is its speed close to the in-RAM table? (#378)
8. What fraction of a machine's RAM may all shared-memory volumes together take, and is it a default, a node
   setting or a placement rule (#375)?

## The cold reads

Two fresh agents, no project files, the `cold-read` skill's prompt.

**Excerpt 1:** a compose service mounting `model` (`weights: main`, `:ro`), `kernel-cache` (`cache: kernels`) and
`ple-table` (`shared-memory: ple-table`, `size: 28G`), plus `AI_DEPLOY_VOLUME_PLE_TABLE=empty` (or `filled`).
Reading: weights are platform-provided and read-only; the kernel cache is a persistent, writable node-disk cache
keyed by something like the image and GPU; `ple-table` is a 28 GB RAM region (tmpfs) other replicas of the same
model attach to, lost on reboot; `empty` means "you are first, build it", `filled` means "use it, don't rewrite
it", a snapshot at start, not a live lock; tmpfs pages are charged to the cgroup that first touches them, so the
filler's limit must cover the table. It guessed every mounter of `ple-table` could write, and asked: what key
decides sharing, who sets `filled` and when (a lock or a ready protocol), whose limit the 28 GB counts against and
what happens beyond the declared size, when the region is freed, whether a corrupt cache can be reset, and
whether `filled` means read-only.

**Excerpt 2 (tasks):** roles `a` (`weights: main`), `b` (`cache: kernels`), `c` (`shared-memory: lookup-table`,
`size: 28G`) for six jobs. Chose `b` for compiled kernels, `a` for the checkpoint, `c` for a 27 GB table two
replicas read; none for scratch files (a shared region may outlive one container), none for user data, none for
sharing kernels between machines (`b` is per machine; kernels depend on GPU, driver and CUDA). Survives a reboot:
`a` and `b` yes, `c` no. Asked what decides that two replicas get the same region, who fills it and how a second
replica knows it is complete, whose RAM budget the 28G counts against, when it is freed, how long a rebuild takes,
and whether hugepages or `mlock` are supported.

**Verdict: passes with gaps.** Every reading matches the design in what is written, shared and lost. The gaps and
how they are closed:

- *Which replicas share* is the key (decision 3); the `size` and the engine image are in the shared-memory key, so
  a different model or engine never attaches to another's table.
- *Who sets `filled`, half-written content* is the start gate and decision 5: the node, not a marker file, decides;
  a failed fill is discarded.
- *Write access after `filled`* was the one reading that differed: a container that starts with `filled` gets the
  shared-memory volume mounted read-only, so the difference is enforced by the mount, not only described (section
  "The three roles", row "Mount"). The plan's mount mode is the node's, and the compose subset refuses a mode on a
  `shared-memory` mount, so a profile cannot request write access.
- *Beyond the declared size*: the tmpfs is created with `size`, so a fill that needs more fails with "No space left
  on device" and is discarded (decision 5); the replica's error report names the volume and its size.
- *Whose limit*: the filler's booking (section "Accounting").
- *Freed when; reset*: the lifecycle and decision 7.
- *Rebuild time, hugepages, `mlock`*: added to the open questions and to the measurement of rollout phase 0.
