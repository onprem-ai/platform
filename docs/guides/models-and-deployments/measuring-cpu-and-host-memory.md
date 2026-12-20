---
title: Measuring CPU and host memory
order: 22
description: Read the CPU and host memory every container of a replica used during its start-up and the full benchmark from the metrics store, set the profile's CPU and memory reservations, limits and host memory booking from the measurement, and write both into the journal.
---

A deploy profile states, for each container in `compose.yaml`, the CPU and host memory it
reserves and the most it may use, and in `ai-deploy.yaml` the host memory the replica books:

```yaml
# compose.yaml
deploy:
  resources:
    reservations:
      cpus: "2"          # guaranteed share when the node's CPUs are busy
      memory: 8G
    limits:
      cpus: "4"          # the most the container may use; Docker's NanoCpus
      memory: 12G        # the kernel stops the container here

# ai-deploy.yaml
hardware:
  memory:
    host_bytes: 12884901888   # the host RAM the replica books on its node
```

These numbers are measured like the GPU memory, never guessed. A guessed limit hurts in
two ways:

- **A limit above the node's CPU count fails the deploy.** Docker refuses to create a
  container whose CPU limit is larger than the machine's CPUs (`range of CPUs is from 0.01
  to 8.00, as there are only 8 CPUs available`). A 4B OCR model with a guessed limit of 12
  could not start on an 8-CPU node, although it needs far fewer.
- **A generous reservation or booking takes room other replicas need.** Several replicas
  share one node's CPUs and RAM. A booking several times the real use leaves the node
  "full" while it idles.

Serving engines use little CPU: the GPU does the work, the CPU feeds it. Where it was
measured on H200, text models used at most 1.3 to 2.5 cores under full load. Models that
preprocess on the CPU (image decoding and resizing for vision and OCR models, tokenizing
long prompts at high concurrency, a separate API server process per GPU) use more. Only the
measurement says how much.

## What is recorded

The inference node writes every replica container's own kernel counters (cgroup v2) to the
metrics store every 2 seconds ([metrics contract](../../../contracts/metrics.md)), labelled
with `inference_service_replica_id` and `container_name`:

| Series | What it is |
|---|---|
| `onprem_ai_inference_service_replica_container_cpu_usage_seconds_total` | the CPU time the container used; its rate is the cores in use |
| `onprem_ai_inference_service_replica_container_cpu_throttled_seconds_total` | the time the container was held back by its CPU limit; it grows when the limit is too low |
| `onprem_ai_inference_service_replica_container_memory_used_bytes` | the memory the container needs now: `memory.current` less the page cache the kernel can reclaim (the mapped weight files are not counted) |
| `onprem_ai_inference_service_replica_container_memory_limit_hits_total` | how often the container reached its memory limit |
| `onprem_ai_inference_service_replica_container_oom_kills_total` | processes the kernel killed for the memory limit |

Nothing has to be sampled by hand: read the series after the run with an instant query
(`GET /api/v1/time-series/query`; the agent's `time_series_read`, operation `query`), as for
the GPU memory.

The container's memory does not count memory the GPU driver maps for the engine (pinned or
CUDA-mapped host memory, such as an offloaded table or CPU-offloaded weights). When the
engine's log names such memory (`cpu_offload_gb`, `swap_space`, a "CUDA-mapped host memory"
line; [Model logs](./model-logs.md)), add it to the replica's figure yourself and say so in
the journal.

## When to measure

Measure on the same test service and the same full benchmark as the GPU memory
([Measuring GPU memory](./measuring-gpu-memory.md)), on exactly the committed
`compose.yaml`. Two windows, read separately:

- **Start-up**: from the deploy to the replica being ready. Loading and converting the
  weights, compiling kernels (`torch.compile`, Triton's `ptxas`) and capturing CUDA graphs
  can take several cores and the most host memory for a short time.
- **Load**: the full benchmark, every workload. For an OCR or vision model, its
  image workload at the highest concurrency drives the CPU.

During the optimizing rounds, the probe at the highest level gives an early reading. Set the
limits from it before the full benchmark, so the full benchmark measures the settings you
commit ([Optimizing model deployments](./optimizing-model-deployments.md), "Finish").

## The queries

Replace `<id>` with the replica's id and `[2h]` with the window's length. The query is
evaluated now, so a window that ended earlier takes an `offset` of the time since its end:
the start-up of 10:02 to 10:13, read at 11:05, is `[11m:10s] offset 52m` in a subquery and
`[11m] offset 52m` otherwise. Every query answers one series per container.

Cores, the highest 30-second average:

```
max_over_time(rate(onprem_ai_inference_service_replica_container_cpu_usage_seconds_total{inference_service_replica_id="<id>"}[30s])[2h:10s])
```

Cores, the median under load (what the replica uses most of the time while it serves):

```
quantile_over_time(0.5, rate(onprem_ai_inference_service_replica_container_cpu_usage_seconds_total{inference_service_replica_id="<id>"}[30s])[2h:10s])
```

Throttled share of the run, the time held back by the limit against the CPU time used:

```
increase(onprem_ai_inference_service_replica_container_cpu_throttled_seconds_total{inference_service_replica_id="<id>"}[2h])
  / increase(onprem_ai_inference_service_replica_container_cpu_usage_seconds_total{inference_service_replica_id="<id>"}[2h])
```

Host memory, the peak:

```
max_over_time(onprem_ai_inference_service_replica_container_memory_used_bytes{inference_service_replica_id="<id>"}[2h])
```

Memory limit hits and out-of-memory kills, both must be 0:

```
increase(onprem_ai_inference_service_replica_container_memory_limit_hits_total{inference_service_replica_id="<id>"}[2h])
increase(onprem_ai_inference_service_replica_container_oom_kills_total{inference_service_replica_id="<id>"}[2h])
```

Run each query once for the start-up window and once for the benchmark's window. When a
query answers no series (the node's metrics do not arrive), say so in the journal and
measure on the machine instead (`docker stats` for the replica's containers every few
seconds while the run lasts); never fall back to a guess.

## From the measurement to the profile

For each container, from the load window:

| Value | Rule |
|---|---|
| `reservations.cpus` | the median cores under load, rounded up to a whole core, at least 1 |
| `limits.cpus` | the highest cores under load × 1.5, rounded up to a whole core, at least 2 |
| `reservations.memory` | the peak host memory, rounded up to a whole GiB |
| `limits.memory` | the peak host memory × 1.25, rounded up to a whole GiB, at least 2 GiB above the peak |
| `hardware.memory.host_bytes` | the sum of the containers' memory limits, plus driver-mapped memory the log names |

Use the higher of the start-up and load peaks for the memory: a container that is stopped
while it loads never becomes ready. For the CPU, use the load window: a start-up that uses
more cores than the limit is slowed, not stopped. When the start-up peak is far above the
limit, write the loading time with the limit in the journal, so the slower start is known.

Then check:

- **No throttling under load.** A throttled share above 1 % of the CPU time means the limit
  holds the replica back: raise it, and run the workload that drives the CPU again at its
  top levels to confirm.
- **The limit fits the nodes.** `limits.cpus` must not be larger than the CPU count of the
  smallest machine the profile's GPU product runs on, and with other replicas on the node
  should be well below it. When the measurement needs more, the journal says so.
- **No memory limit hits and no out-of-memory kills**, in either window.

## The journal

Write the measurement in the session's journal entry, next to the GPU memory:

```markdown
## CPU and host memory

Measured from the metrics store, replica `<id>`, start-up 10:02–10:13 UTC, full benchmark
10:14–11:02 UTC.

| Container | Window | Cores, median | Cores, highest | Throttled | Host memory, peak |
|---|---|---|---|---|---|
| inference | start-up | 1.1 | 3.8 | 0 % | 6.9 GiB |
| inference | benchmark | 1.4 | 2.6 | 0 % | 5.2 GiB |

| Value | Set | Rule (from the table above) |
|---|---|---|
| `reservations.cpus` | 2 | median 1.4 cores, rounded up |
| `limits.cpus` | 4 | highest 2.6 cores × 1.5 = 3.9, rounded up |
| `reservations.memory` | 7G | peak 6.9 GiB, rounded up |
| `limits.memory` | 9G | peak 6.9 GiB × 1.25 = 8.6, rounded up; 2.1 GiB above the peak |
| `hardware.memory.host_bytes` | 9 GiB | the sum of the memory limits |
```

Name the queries' windows, every container, the values set and the rule each came from. A
profile whose limits were set before this guide says in its next journal entry that the
earlier values were not measured.
