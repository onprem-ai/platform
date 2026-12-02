# The engine's memory share, computed by the inference node when the engine starts

Status: accepted (2026-11-09), not built. Today the control plane writes
vLLM's and PyTorch's share when it renders the plan, and SGLang runs the share its profile
writes ([`gpu-memory-allocation.md`](../architecture/gpu-memory-allocation.md), "The flag
the deploy writes"). This proposal moves the computation to the inference node, at the
moment the engine starts, for every engine with a memory share, so SGLang is held to its
booking too.

## Requirement

**A1. The platform controls the absolute amount of GPU memory an engine is told, in
bytes, for every engine.** The amount is the engine booking
(`runtime.engine_memory_booking_bytes_per_device`, else the hardware booking
`hardware.gpu.memory_bytes_per_device`). An engine's own option is only the way to tell it
that amount; it is never the source of the amount.

## Why the computation moves to the inference node

The engines' options are shares of different bases:

| Engine | Option | A share of | What it covers |
|---|---|---|---|
| vLLM | `--gpu-memory-utilization` | the GPU's whole memory | weights, KV cache, CUDA graphs, the activation peak it measured at start |
| PyTorch (diffusers, LTX pipelines) | `per_process_memory_fraction` | the GPU's whole memory | everything the process allocates through PyTorch |
| SGLang | `--mem-fraction-static` | the memory free when the engine starts | weights and KV cache; CUDA graphs and activations come on top |

Sources: vLLM computes `requested_memory = total_memory * gpu_memory_utilization` and
only checks that so much is free
([memory budget, line by line](https://supercharleszhu.github.io/posts/2026-06-04-00/)).
SGLang measures the free memory before it loads the weights and sizes the KV pool as what
is free after loading minus `free_at_start * (1 - mem_fraction_static)`
([`kv_cache_configurator.py`](https://github.com/sgl-project/sglang/blob/b498f462/python/sglang/srt/mem_cache/kv_cache_configurator.py),
`_profile_available_bytes`); a SGLang maintainer: "If that GPU only has 40G left, it will
take 40 * 0.7" ([issue 3265](https://github.com/sgl-project/sglang/issues/3265)). Three
SGLang replicas started one after another on one GPU with the same 0.27 got 97,503,
53,149 and 20,961 KV tokens
([same-GPU data parallelism](https://sgl-project.github.io/sglang-omni/basic_usage/mps_dp.html)).
Some third-party guides call SGLang's base the total memory; the code above says it is
the free memory.

For a share of the whole GPU, the control plane has every input when it renders the plan.
For SGLang, the base is the memory free at the engine's own start, which only the
inference node can measure, and only then. One place computes every engine's share, so
the rule is the same for all of them and is written once: the inference node, when it
starts the engine.

## Decisions

1. **The plan carries the amount, not the share.** The control plane writes the engine
   booking in bytes into the plan (a render-time field of the GPU-using service, beside
   `device_ids`), and marks where the share goes. It no longer computes a share.
2. **The inference node computes the share right before it starts the engine:**
   - vLLM, PyTorch: `share = engine booking / the GPU's whole memory`.
   - SGLang: `share = engine booking / the memory free on the GPU at that moment`, read
     from NVML right before the container starts.
   - Rounded down, so the engine is never told more than its booking.
   - On GPUs of different sizes (or with different free memory), the smallest result:
     one service takes one share.
3. **Engines on one GPU start one after another.** The inference node starts a replica
   whose engine measures free memory at start (SGLang) only when no other engine on the
   same GPU is starting, and it waits until the engine reports that its memory pool is
   allocated. Two engines measuring at the same time each count the other's memory as
   free.
4. **Where the share goes:** the same places the control plane writes today (vLLM's flag
   as its own list item or `--flag=value`, `GPU_MEMORY_UTILIZATION`,
   `per_process_memory_fraction`, also inside a script's text), plus SGLang's
   `--mem-fraction-static`. A profile with several GPU-using services keeps its written
   values, as today.
5. **What the node did is visible:** the replica's start record names the share it
   wrote, the base it used (whole or free memory, in bytes) and the engine booking, so an
   operator and the DevOps agent can see why an engine got the memory it got.
6. **A share above 1 is refused at start**, with the booking, the free memory and the
   next step (free memory on the GPU, or deploy on another GPU); the engine would fail
   anyway, later and less clearly.

## Rejected: SGLang's `--max-total-tokens` (a fixed KV cache size in tokens)

A token count is the same on every GPU, so it removes the dependence on the neighbours.
It does not fulfil A1:

- **It caps only the KV cache**, not the weights, the drafter, the CUDA graphs or the
  activations.
- **Tokens are not bytes.** The bytes per token depend on the KV cache precision (FP8 is
  half of BF16; quantized KV caches differ again), the model's layers, KV heads and head
  size, MLA's compressed latent, the drafter's own cache, and the page size.
- **On hybrid models, one token count does not name one pool.** Sliding-window models
  have two pools (`--swa-full-tokens-ratio`); Mamba and GDN models hold state per
  request, not per token (`--mamba-full-memory-ratio`, `--max-running-requests`).
- **The conversion changes between SGLang versions:** `--max-total-tokens` was not
  honoured with unified memory (52,639 tokens used with a limit of 16,384,
  [PR 42678](https://github.com/sgl-project/sglang/pull/42678)), and the sizing of hybrid
  pools changed ([PR 36041](https://github.com/sgl-project/sglang/pull/36041)).
- The only general source of the count is a measurement of exactly one compose file on
  one image (`measured_kv_cache_tokens_per_replica`); a changed KV precision or SGLang
  version changes the bytes while the stored count stays.

For the same reason, vLLM's `--kv-cache-memory-bytes` is not used: it caps the KV cache
in bytes, but not the weights and the rest.

## Limits that stay

- **SGLang's budget covers weights and KV cache only.** CUDA graphs and activations come
  on top. The hardware booking covers that overshoot only because it is measured
  ([`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md), "The two GPU memory
  bookings").
- **A neighbour that grows after SGLang started** takes memory SGLang counted as free.
  That is the neighbour exceeding its own booking, which `ModelVramAboveAllocated` reports
  (enforcing it is planned).

## What changes

- **Contract:** a render-time field in the deployment plan's compose subset that carries
  the engine booking in bytes for the GPU-using service; a new plan format version, so a
  node that does not compute the share keeps receiving plans with the share written by
  the control plane (today's behaviour).
- **Control plane:** writes the booking instead of the share for nodes that run the new
  format; `vram_engine_limit_bytes` records the booking, and the node's start record the
  share it wrote.
- **Inference node:** computes and writes the share before start (decision 2), starts
  engines that measure free memory one after another per GPU (decision 3), records what
  it did (decision 5).
- **Checker:** `replica.engine-gpu-memory` stops judging SGLang's written share.
- **Docs:** `gpu-memory-allocation.md` and the format's specification (the catalog's
  `spec/docs/format.md`) describe the node's computation once it is built.

## Acceptance

- The same SGLang profile deployed on an empty GPU and on a GPU where another replica
  already holds 40 GiB holds the same amount (within the share's rounding) on both.
- vLLM deploys as today: the share computed by the node equals today's share written by
  the control plane.
- A start whose share would be above 1 is refused with the booking, the free memory and
  the next step.
- Two SGLang replicas deployed on one GPU at the same time start one after another, and
  each gets its booking.
