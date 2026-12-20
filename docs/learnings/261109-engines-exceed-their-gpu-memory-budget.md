# Inference Engines Take More GPU Memory Than They Are Told

> **Finding:** vLLM told to use 83.58 GiB of a GPU held 86.3 GiB at its peak under load,
> 2.7 GiB (3.3 percent) beyond its own budget. The overshoot was the same whether the
> profile booked 84 GiB or 88 GiB for the replica: the booking changes nothing in what
> the engine takes, only the engine's own memory option does. With an 84 GiB booking the
> replica held 2.5 GiB more than it booked, memory its neighbours on the GPU were
> promised.
>
> **Root cause:** an engine's memory option sets its own budget (weights, KV cache, the
> activation peak it profiled at start). Under load it allocates beyond that budget:
> activations of larger batches than the start-up profile ran, sampler buffers,
> allocator fragmentation. SGLang does the same: in 2026-07 a SGLang replica grew about
> 3.3 GiB past its `--mem-fraction-static 0.83` budget during its first speculative
> decoding and never gave it back
> ([`260713-paddleocr-vlm-ram-oom-vram-restart-deadlock.md`](260713-paddleocr-vlm-ram-oom-vram-restart-deadlock.md)).
>
> **Resolution:** a profile states two amounts. The engine booking
> (`runtime.engine_memory_booking_bytes_per_device`) is what the engine is told. The
> hardware booking (`hardware.gpu.memory_bytes_per_device`) is what the replica holds:
> the engine booking, the overshoot measured under load, and a margin. Planning, alerts
> and any enforcement read the hardware booking. The overshoot is measured per profile,
> with a benchmark, never assumed.

**Date:** 2026-11-08 and 2026-11-09
**Node:** development inference node `host-c`
**Model:** `qwen38-27b-nvfp4` (Qwen3.8 27B NVFP4, MTP speculative decoding, two draft
tokens), vLLM v0.27.1, `--gpu-memory-utilization 0.88`, `--max-num-seqs 128`,
`--kv-cache-dtype fp8`
**Hardware:** NVIDIA RTX PRO 6000 Blackwell Server Edition, 94.97 GiB as vLLM reports it

---

## The measurement

The same profile was deployed twice on the same GPU, as a test service with its own model
name, so the API gateway sent it no client's request. Only the booking changed. Each run:
load the model, read the engine's start-up lines from the deployment log
(`logs/read`), benchmark the replica (`replicas_benchmark_start`, every level up to
concurrency 64, three or four workloads), and read the replica's measured memory every
half minute while the benchmark ran.

| | Booking 84 GiB | Booking 88 GiB |
|---|---|---|
| The engine's budget, from its log (`Desired GPU memory utilization is (0.88, 83.58 GiB)`) | 83.58 GiB | 83.58 GiB |
| Weights / CUDA graphs / KV cache, from its log | 22.13 / 0.71 / 58.22 GiB | 22.13 / 0.71 / 58.22 GiB |
| Peak activation the engine profiled at start | 2.33 GiB | 2.33 GiB |
| Measured use at rest, after start | 83.36 GiB | 84.14 GiB |
| Measured use at the peak, under the benchmark | 86.52 GiB | 86.28 GiB |
| Peak beyond the engine's budget | 2.94 GiB | 2.70 GiB |
| Peak minus the booking | +2.52 GiB | -1.72 GiB |

- The peak came in the workload of short prompts and long answers (256 tokens in, 1024
  out; now `max-decode`), between concurrency 32 and 64. The workload of long prompts
  (8192 tokens in; now `max-prefill`) raised the use less.
- One process held the memory on each GPU, `VLLM::EngineCore` in the replica's own
  container (`inspect_processes`): the overshoot is the engine's own, not another
  program's.
- The memory did not go back after the load ended: the replica kept its peak.
- The same overshoot was seen before, on four production replicas of the same profile
  (about 86 GiB each against 84 GiB booked).

## Why the booking cannot just be the engine's option

The engine's option is a share, and a share is not an amount. vLLM's
`--gpu-memory-utilization` is a share of the GPU's whole memory; SGLang's
`--mem-fraction-static` is a share of the memory free when the engine starts, so on a GPU
another replica shares, the same share is far less. Planning several replicas on one GPU
needs a fixed amount per replica, so the profile books bytes, and the engine's share is
derived from them. Today the share is written into the profile's compose file by hand,
for an empty GPU; computing it at deploy time from the engine booking and that GPU's
memory is planned.

A single booking used for both meanings fails one of them:

- the booking equal to what the engine is told: the replica holds more than it booked,
  and a neighbour on the same GPU can run out of memory;
- the booking equal to what the replica holds, and the engine told that much: the
  engine takes its overshoot on top again.

## What follows

- **Two bookings in the deploy profile:** the hardware booking (required, as before) and
  the engine booking (optional). Format: https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md,
  "The two GPU memory bookings".
- **Measured at the peak, not at rest:** the profile's
  `runtime.measured_gpu_memory_bytes_per_device` holds the parts at the peak while
  benchmarked; the peak must stay at or below the hardware booking, and the profile
  check warns when it does not. A measurement at rest showed 83.36 GiB, 3.2 GiB below
  the peak.
- **A reproducible procedure:** load the model, benchmark it, measure the peak, compare it
  with the hardware booking. A peak above the booking is a change to propose to the
  catalog. The operator guide `docs/guides/models-and-deployments/measuring-gpu-memory.md` and the
  DevOps agent's `measure-gpu-memory` skill run it.
- **Operations read the hardware booking:** `ModelVramAboveAllocated` compares the
  measured use with it. With the engine's overshoot inside the hardware booking, the
  alert fires only on a real deviation. Stopping a replica that goes well beyond its
  hardware booking is a separate decision.
- **The catalog card:** `qwen38-27b-nvfp4` books 84 GiB and holds 86.5 GiB under load. Its
  hardware booking goes to 88 GiB, with an 84 GiB engine booking; its KV cache and
  context are unchanged.
