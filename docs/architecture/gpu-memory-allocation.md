# GPU memory allocation and replica placement

## Scope

This document defines how the control plane books GPU memory for inference service
replicas, how it computes what is free on a GPU, and how the replicas of one inference
service are placed across inference nodes. The inference node takes no part in the
booking: it admits a replica to its GPUs by UUID, and reports what it measures.

Host RAM is booked the same way, per replica on its inference node, with the same rule
(a booking that does not fit is a warning, never a refusal):
[`host-ram-allocation.md`](host-ram-allocation.md).

## Vocabulary

One name per concept, in code, API, database, and UI:

| Concept | Name | Operator wording |
|---|---|---|
| A GPU's memory capacity, from hardware detection | total VRAM | Total |
| VRAM one replica booked on one GPU at deploy: the hardware booking | allocated VRAM | Allocated |
| VRAM the replica's engine is told to use on one GPU: the engine booking | engine VRAM limit | Engine limit |
| VRAM measured for one replica's own processes on one GPU | used VRAM | Used |
| VRAM measured on a GPU for processes that are not this node's replicas | VRAM used by other processes | Used by other programs |
| What planning may still place on a GPU (below) | free VRAM | Free to allocate |

Allocated VRAM is a booking, a record the control plane keeps. Used VRAM is a
measurement the inference node reports. Free VRAM is the one figure computed from both.

## The booking

- A replica books allocated VRAM on every GPU it is assigned when it is deployed: the
  `hardware.gpu.memory_bytes_per_device` of the profile its service runs. That is the
  catalog's profile, or the service's own copy when the operator changed the amount at
  deploy: `POST /api/v1/inference-services/propose-gpu-memory-edit` answers the edited
  marker (the hardware booking set to the chosen amount, the engine booking moved by the
  same difference), which the deploy sends as `deploy_profile_file_replacements` and
  stores in the service's deployed profile snapshot. Replicas added later read the same
  snapshot, so they book the same amount.
- The booking lasts as long as the replica's record: from deploy until the inference node
  confirms the stop after an undeploy, including while it is stopped, failed, waiting for
  downloads, or being stopped. A removed replica keeps its booking until its row is
  deleted, so "free to allocate" rises when the memory is given back, not at the click.
- The booking is a snapshot. A later change to the deploy profile does not change the
  booking of a replica already deployed.

The amount is decided once, when the deployment plan is rendered, and lands in two
places from that one number:

```text
allocated VRAM (bytes, per GPU)
 ├─► desired_inference_service_replica_gpu_assignments.vram_allocated_bytes
 │     the booking: what planning reads
 └─► the deployment plan: the engine's own memory flag
       what the engine obeys
```

The column is the booking; planning reads it with one query and never opens or parses a
stored plan (records are not rebuilt from documents, `data-architecture.md`). The plan
carries the engine's copy; the engine never reads the database. The column stores bytes,
never a fraction, because one fraction is a different amount on GPUs of different
capacity. Beside it, `vram_engine_limit_bytes` records what the engine's flag takes of
that GPU (the flag's fraction of its capacity), NULL when the engine sets none. Both are
indexes of the plan, written when it is rendered, like the replica's GPU UUIDs.

## Two bookings: the hardware booking and the engine booking

A profile states two absolute amounts in bytes for each GPU a replica runs on, each
meaning the same on every deploy:

- **The hardware booking**, `hardware.gpu.memory_bytes_per_device` (required): the memory
  the replica holds. It is the booking planning reads (allocated VRAM), the amount free
  VRAM is computed from, and what `ModelVramAboveAllocated` compares the measured use
  with.
- **The engine booking**, `runtime.engine_memory_booking_bytes_per_device` (optional):
  the memory the engine is told to use. The engine's own memory flag is held to it. A
  profile without it holds the flag to the hardware booking.

Two, because engines take more than they are told: under load, activations and buffers
outside the engine's own budget add to what it holds. vLLM told 83.58 GiB was measured
at 86.3 GiB at its peak, with an 84 GiB and with an 88 GiB hardware booking alike
([`261109-engines-exceed-their-gpu-memory-budget.md`](../learnings/261109-engines-exceed-their-gpu-memory-budget.md)).
The hardware booking is the engine booking plus that measured overshoot plus a margin;
the profile's `runtime.measured_gpu_memory_bytes_per_device` records the peak it was
measured against ([`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md), "The two GPU memory
bookings"). One booking for both meanings fails one of them: equal to what the engine is
told, the replica holds more than it booked; equal to what the replica holds, the engine
told that much takes its overshoot on top again.

### The hardware booking's target

A profile's hardware booking stays at or below the product's total GPU memory minus 900 MiB,
so that an idle GPU of the product shows the booking as free. The 900 MiB holds what the driver
reserves for itself (`ComputeDeviceMemory.driver_reserved_bytes` in the node's inventory; about
what `nvidia-smi` shows as used on an idle GPU) and a margin for a driver that reserves more. An
RTX PRO 6000 Blackwell Server Edition has 97,887 MiB (102,641,958,912 bytes) with ECC on, its
driver reserves about 636 MiB (driver 595.71.05), and an idle GPU shows 97,251 MiB free. The
target is 96,987 MiB (101,698,240,512 bytes): 264 MiB below what an idle GPU shows free. A
95 GiB booking (97,280 MiB) is 29 MiB more than that GPU can ever show free.

The target was the total minus 1 GiB, rounded down to whole GiB (94 GiB, 96,256 MiB, for this
GPU; the catalog's profiles were moved to it in onprem-ai/deployment-catalog#26). Measured
peaks showed the extra 731 MiB per GPU was more than the margin a driver change needs, and it
cost every profile KV cache, so the target moved to 900 MiB below the total, without rounding.

It is a target, not a limit (warn and hint, never block): a profile whose measured peak is
over it keeps a booking above it, and its journal says so and that it has no margin for a
driver that reserves more. A booking is never above the card's total: no GPU of the product
can show that much as free.

An engine's memory flag is never a source of truth, and never a second statement of the
amount. The flags are fractions, and a fraction is a different amount on every GPU and
at every moment:

- **SGLang's `--mem-fraction-static`** is applied to the memory that is free when the
  engine starts, not to the GPU's capacity. SGLang measures the free memory before it
  loads the weights, and the KV cache gets what is free after loading minus
  `(1 - mem_fraction_static)` of that first measurement
  ([`model_runner_kv_cache_mixin.py`](https://github.com/sgl-project/sglang/blob/main/python/sglang/srt/model_executor/model_runner_kv_cache_mixin.py),
  `_profile_available_bytes`). On an empty GPU, 0.83 is about 83% of the GPU. On a GPU
  where another replica already holds 40 GiB, the same 0.83 is a much smaller amount.
- **vLLM's `--gpu-memory-utilization`** is a fraction of the GPU's total memory, and the
  engine refuses to start when less than that is free
  ([vllm-project/vllm#54932](https://github.com/vllm-project/vllm/pull/54932)).
- **PyTorch's `per_process_memory_fraction`** is a fraction of the GPU's total memory.

Without MIG, several replicas share one GPU, and each starts when some memory is already
taken. A fraction written in the profile therefore means a different amount depending on
what runs on the GPU when the replica is deployed. A profile that is right on an empty
GPU takes too little or too much on a shared one, and the booking no longer describes
what the engine holds.

The rule follows:

- The profile's author states the amounts in bytes: the hardware booking, and the engine
  booking. A memory flag in the compose file is not the amount.
- The checker judges the flag against the engine booking (the hardware booking when the
  profile states none), never the other way round: a disagreement is a defect of the
  flag.
- The deploy writes the flag when it renders the plan, from the engine booking (the
  hardware booking when the profile states none) and the chosen GPUs' memory, as the
  next section says. The value the compose file holds is replaced.

We do not read the amount from the engine flag, because the same fraction is a different
amount on a shared GPU.

## The flag the deploy writes

When the control plane renders a replica's deployment plan, it writes the engine's
memory share into the plan's compose file (`deployment_plans.engine_memory_share_of`):

```text
share = engine booking ÷ the usable memory of the smallest chosen GPU   (rounded down, 4 decimals)
usable memory = the GPU's capacity − what its driver reserves for itself
engine booking = runtime.engine_memory_booking_bytes_per_device
                 else hardware.gpu.memory_bytes_per_device
```

- It is the engine booking, not the hardware booking: the hardware booking holds the
  engine's overshoot under load on top of what the engine is told.
- It is taken of the memory the engine sees. The driver keeps part of each GPU for
  itself (636 MiB on an RTX PRO 6000 Blackwell), and CUDA reports the rest as the GPU's
  total: that is what vLLM and PyTorch take their share of. The inference node reports
  the reserved part beside the capacity (`ComputeDeviceMemory.driver_reserved_bytes`,
  NVML's v2 memory info). Without it (an older node, the nvidia-smi fallback), the share
  is taken of the capacity, and the engine gets slightly less than its booking, never
  more.
- It is written for vLLM's `--gpu-memory-utilization` and PyTorch's
  `per_process_memory_fraction`, each a share of the GPU's whole memory, so the written
  value is the booking on an empty GPU and on a shared one alike. One scanner
  (`control_plane/engine_memory_settings.py`) finds every place a service sets the
  share, for the checker, and replaces it, for the deploy:
  - a flag (`-` or `_` between its words) as a list item with its value in the next
    item, as `--flag=<value>`, inside a script's text (after a space, `=` or a line
    continuation), or inside another environment variable's value;
  - a config file's key a script writes (`gpu-memory-utilization: 0.9`), a JSON or
    Python mapping key, a Python keyword argument (`gpu_memory_utilization=0.9`);
  - the `GPU_MEMORY_UTILIZATION` environment variable, PyTorch's allocator option.

  Inside a script the value is one shell word, whatever it holds: a number, `$UTIL`,
  `${UTIL:-0.9}`, `"$UTIL"`, `$(command)`. The deploy replaces that word with a number,
  so where a variable would come from does not matter. Only the value changes; every
  other character stays. Comments are not settings: an option in a `#` comment is
  neither read nor replaced. Every setting of the service is written, so a repeated flag
  says the same each time.
- After writing, the deploy reads the share back from the rendered plan with the same
  scanner. A share that does not read back stops the deploy with an error report (a
  defect of the writer), and nothing starts with an amount nobody chose.
- One service takes one share: on GPUs of different sizes, the smallest GPU's, so no GPU
  gets more than the booking.
- It is rounded down, so the engine is never told more than its booking; a
  ten-thousandth of a 96 GiB GPU is under 10 MiB.
- `vram_engine_limit_bytes` records the written share of each GPU, and
  `vram_allocated_bytes` the hardware booking: both come from the profile's bytes.

The deploy runs the profile's flag as written in these cases, and the
`replica.engine-gpu-memory` rule judges it there:

- **SGLang's `--mem-fraction-static`:** a share of the memory free when the engine
  starts, which only the inference node knows then. A value written by the control plane
  would be right on an empty GPU only.
- **A profile with several GPU-using services:** how the booking divides between them
  is the profile author's.
- **A chosen GPU that reported no memory size.**

A profile whose engine sets no flag gets none written: where the flag would go in the
engine's command line is the profile's, and the `engine.gpu-memory-limit` rule names the
setting to add.

The checker says where this matters, never as an error:

- `engine.gpu-memory-share-written` (hint): the compose file sets a share the deploy
  replaces with another one: on the profile's GPU product (its memory in the hardware
  catalog) the value written there misses the engine booking by more than a hundredth of
  the GPU. The next step names the value to write there instead. The flag stays in the
  file: the deploy replaces only a setting that is there, and without one the engine is
  held to nothing (`engine.gpu-memory-limit`). A value that already comes out at the
  booking gets no hint.
- `engine.gpu-memory-share-computed` (warning): the share is an expression the deploy
  cannot replace (`gpu_memory_utilization=float(...)` in Python code), so the engine
  takes what the expression says.
- `engine.kv-cache-size-fixed` (warning): a setting fixes the KV cache's size apart from
  the booking. SGLang's `--max-total-tokens` applies as the smaller of the cap and what
  the share holds, so booked memory can stay unused and fewer requests run at once.
  vLLM's `--kv-cache-memory-bytes` makes vLLM ignore `--gpu-memory-utilization` for the KV
  cache, so the booking no longer holds the engine. An option in a script's comment line
  is not read.

Moving this computation to the inference node, at the moment the engine starts, so
SGLang is held to its booking too and every engine follows one rule, is proposed in
[`engine-memory-share-at-start.md`](../proposals/engine-memory-share-at-start.md).

## Enforcement

The booking is bookkeeping; the GPU does not enforce it. The engine does, through its own
memory flag, which `control_plane.gpu_memory_allocation.engine_gpu_memory_fraction` reads
from the plan's compose file:

| Engine | Flag | Value |
|---|---|---|
| vLLM | `--gpu-memory-utilization`, `gpu-memory-utilization:` as a line of a YAML config file the command's script writes for the engine, or `GPU_MEMORY_UTILIZATION` in the environment of images that pass it on | engine booking ÷ total VRAM |
| SGLang | `--mem-fraction-static` (the last one given, as its argument parser takes it), or `mem-fraction-static:` in a written config file | engine booking ÷ total VRAM, on an empty GPU |
| PyTorch-based engines (diffusers, diffusers-torchao, ltx-pipelines) | `per_process_memory_fraction:<share>` in `PYTORCH_CUDA_ALLOC_CONF` or `PYTORCH_ALLOC_CONF` in the environment (PyTorch 2.10 or later; an older PyTorch refuses the option at start), beside other allocator options | engine booking ÷ total VRAM |
| other engines (llama.cpp, OCR servers, PaddleX) | none: llama.cpp's `--fit-target` only keeps a margin free while it sizes itself at start, and Paddle's `FLAGS_fraction_of_gpu_memory_to_use` sizes only the first chunk and grows past it | the booking is recorded but not enforced |

A replica is held to its booking only when every GPU-using service of the profile sets a
flag: the shares of several flagged services add up, and one service without a flag
leaves the whole replica unheld, however its neighbours are held. The warning names the
containers that set none when the profile has more than one GPU-using service (a
recognition sidecar capped by vLLM beside a pipeline container that is not), and speaks
of the model's engine when it has one.

Every profile of every model catalog whose flag the deploy runs as written (the cases
above) is checked against this by the deploy profile checker's
`replica.engine-gpu-memory` rule (`deploy_profile_checks/rules/hardware.py`); a flag the
deploy writes is not judged, because the value in the compose file is replaced.
It applies the engine's flag to a GPU's memory and compares the result with the engine
booking (`memory_bytes_per_device` when the profile states none). A difference larger than `ENGINE_MEMORY_TOLERANCE_SHARE` of
that GPU's memory (one hundredth, which covers the rounding of a two-decimal fraction on a
GPU of any size, from a MIG slice to an H200) is a warning in the profile's check
report. The profile stays deployable. Where no deploy has chosen GPUs (a catalog import, the
model listing, the check route), the GPU's memory is the hardware catalog's figure for the
product the profile is qualified on, looked up in the catalog as it is then, so a product
added later checks every profile. On a deploy and on the deploy page, the rule runs once
per replica, on the memory each chosen GPU reports. A product the catalog does not list is
the `hardware.gpu-product` rule's hint (a later release may have added it), and the memory
rule says it could not run. The
shipped-catalog sweep in `test_deploy_profile_checks.py` fails any shipped profile either
rule warns about.

A profile whose engine sets no memory flag deploys like any other, and its booking is
recorded. The deploy page says so once for the profile, and the replica list shows the
booking as "not enforced". The deploy profile checker's `engine.gpu-memory-limit` rule
warns about a missing setting only for an engine the table gives one, and names that
setting as the next step; an engine with none is not judged, and the check says why.

## GPU products

A GPU is resolved to a product by the hardware catalog
([`hardware-catalog.md`](hardware-catalog.md)): the product whose driver names list the
name its driver reports, exactly. A deploy profile's `hardware.gpu.product` names a
product of kind `gpu`, and a GPU matches when it resolves to exactly that product; an
unknown or other product deploys with a warning and is not eligible for automatic
placement. The product's `memory_bytes` is the memory the engine's fraction applies to.

## Free VRAM

```text
free VRAM = total VRAM
          − Σ over the GPU's replicas of max(allocated VRAM, used VRAM)
          − VRAM used by other programs
```

- **The booking protects headroom.** A replica usually uses less than it booked (idle, KV
  cache not yet full, still loading); that headroom is the replica's own, because it
  grows into it under load. Planning on use alone would place a second replica into it.
- **Use protects against what is really there.** A replica using more than it booked,
  and memory other programs hold, cannot be given to a new replica whatever the bookings
  say.
- **Per replica, never per GPU.** On a 96 GiB GPU, replica A booked 40 and uses 10,
  replica B booked 40 and uses 60: the whole-GPU figures would leave 16 GiB by booking or
  26 GiB by use, but A grows back to 40 while B holds 60, so nothing is free. The
  per-replica maximum says so.
- A replica whose use is not measured counts at its booking. Memory used by other
  programs is the inference node's own attribution when a replica on the GPU carries one;
  on a GPU nothing is booked on, the whole measured use is other programs'.
- A GPU whose total VRAM the node did not report has no free figure.
- Replicas drafted in a deploy request count at their bookings.

`control_plane.gpu_memory_allocation.read_gpu_vram_ledgers` computes the ledger; the
`inference_service_inventory` channel carries it per inference node as
`gpu_vram_by_uuid`, and every replica's desired GPU allocations carry its booking, its
measured use, and the control plane's verdict of use above booking.

## One inference service, many replicas

One deploy creates one inference service with a list of replicas. A replica is one
inference node and its GPUs, with its own deployment plan (the plan names its GPUs), its
own env files after the service's, its own phase and its own failure: one replica's
failure rolls none of the others back. The API gateway round-robins across the
routable replicas of a service.

A service may run several replicas on one inference node. A GPU runs at most one replica
of a service that is not being removed: the deploy refuses a request naming one GPU for
two of its replicas (`_refuse_a_gpu_named_for_two_replicas`), and a GPU a running replica
of the same service already holds (`_refuse_a_gpu_a_running_replica_holds`). The rule
lives in the deploy code, not in a database constraint, because a removed replica keeps
its GPU booking until its stop is confirmed while a new replica of the service may book
the same GPU; the inference node starts the new one only once the GPU is free. Replicas
of different services may share a GPU within its free VRAM.

Every other GPU choice is advice, never a refusal; the deploy goes ahead and each warning
names its replica: a GPU of another product than the profile is qualified on, another
GPU count, a GPU without enough free VRAM, a GPU or node below the profile's minimum
compute capability, NVIDIA driver or CUDA version, an engine not held to its booking.
`control_plane.replica_placement` holds these rules once, for the deploy and for the
placement proposal alike. The minimums are compared with typed columns: each GPU's
compute capability in `inference_node_gpus`, replaced with every hardware inventory, and
the node's `nvidia_driver_version` and `nvidia_cuda_version` on `inference_nodes`,
replaced with every hello. Versions compare number by number (`"12.0"` is above `"9.0"`);
a value the node has not reported is NULL, and the deploy warns that the fit could not be
checked. The operator may know better than the profile, which is why none of these
refuses.

The deploy locks every named inference node's row `FOR UPDATE` in `inference_node_id`
order, so two concurrent deploys onto one GPU see each other's bookings and two
multi-node deploys never wait on each other in a cycle. Every deploy request carries a
`deploy_request_id` the caller mints once per deploy; it is unique on the service, so a
repeated request answers with the service it created and creates nothing.

`POST /api/v1/inference-services/set-replicas` makes a running service run exactly the
replicas it lists: the list is the whole desired set, and the control plane decides the
change. An entry on the same inference node and the same GPUs as a running replica keeps
it, untouched; every other running replica is undeployed (marked removed, see
"Undeploy" below) and every other entry deployed, in one transaction. The same list sent twice changes nothing, which is what makes a
retry safe without a request id. An empty list undeploys the service. New replicas run
the service's own deploy profile, from the catalog it was deployed from, after the
service's own env files, and are judged by the same code as a deploy's replicas
(`_prepare_replicas` in `control_plane.inference_services`), counting the VRAM the
leaving replicas give back; the one refusal is a GPU named for two entries.

The order on the node needs no coordination from the control plane: each affected node
receives one desired state with both the leaving and the new replicas, and its
reconciler stops what leaves before it starts what comes (a new replica that needs a
leaving one's GPUs keeps it until its own prerequisites are ready, then stops it). A GPU
handed from a leaving replica to a new one therefore serves nothing in between; there is
no staging that starts the new replica first. Nodes do not wait on each other.

## Placement

`POST /api/v1/inference-services/propose-replica-placement` answers, for one deploy
profile and the list of replicas built so far, every figure the deploy page shows (its title, the profile's name and subtitle, included),
and books nothing:

- every inference node with every reason it cannot take a replica (not connected, host
  processes, software too old for the deployment plan format, no GPUs reported);
- every GPU with its ledger, its free VRAM once the list is counted, every reason
  automatic placement passes it by, and which list entry already holds it;
- each list entry's warnings, judged as the deploy judges them;
- how many more replicas fit, and in `automatic_placement_shortfall_reason` the one reason over all
  inference nodes when none does or fewer than asked for do;
- with `replica_count_to_add`, that many replicas placed automatically;
- with `selected_gpus`, the GPUs the operator ticked cut into replicas, or why they
  cannot be;
- every running service of the profile with every replica it runs, which the deploy
  page offers as the starting list; with `inference_service_id` naming one, the list is
  that service's whole set, so what its replicas hold counts as free until the list
  names them again.

A GPU is **eligible** when it resolves to the profile's hardware product, meets its minimums, has free
VRAM of at least the booking, and runs no replica of this service in the list. A
node fits floor(eligible GPUs ÷ GPUs per replica) more replicas. Automatic placement uses
only eligible GPUs, so it makes no warning of its own. It spreads: each replica goes to
the node with the fewest replicas of the service so far, and within a node GPUs with
nothing allocated come first.

## Undeploy

An undeploy (and `set-replicas` without a replica) does not delete the replica's
record. It sets `desired_inference_service_replicas.removal_requested_at`, in the same
transaction as its audit record:

- The desired state each inference node receives leaves the removed replica out, so the
  node stops it at once. The API gateway stops routing to it at once too.
- The record, with its GPU booking, stays until the node's snapshot no longer contains
  the replica: the ingest (`replace_inference_service_replica_statuses`) then deletes it
  with every row that points at it, and the inference service when it was its last
  replica. One place decides "gone".
- A replica on a node that is lost when the undeploy runs can never confirm the stop: its
  record goes with the undeploy. A node that becomes lost later keeps its removed
  replicas listed, with a reason that says how they go: when the node reconnects (its
  first snapshot leaves them out), or when the operator removes the node, which deletes
  everything desired on it.
- Until then the replica's stage is Stopping ("Undeployed at 2026-12-28 14:02 UTC; the inference node is
  stopping it"); Failed with the node's reason and error report when the node cannot stop
  it; Unavailable when a connected node has not confirmed the stop for 10 minutes. A
  model name all of whose replicas are removed is Not serving, "Undeploying".
- Restart and retry refuse a removed replica (409); `set-replicas` refuses a service all
  of whose replicas are removed, which is being undeployed.
- A model weight or image a removed replica still runs from cannot be removed yet; the
  refusal names the replicas being stopped and says to remove it once they are gone.

The record stays because the engine holds its GPU memory until it has exited, and a
stop can fail: without the record, the GPU would show more memory in use than booked,
and a replica the node could not stop would keep running with no page naming it.

