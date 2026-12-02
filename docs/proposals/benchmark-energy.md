# The energy a benchmark's GPUs used, in every benchmark file

Status: accepted; not built yet. Decided: the control plane measures the
energy from the metrics store (not the inference node, not the load generator); a level
stores only what was measured; GPUs only; the maximum power, no percentile; every
benchmark kind gets the same fields.

## Problem

A replica benchmark says how fast a model runs on a set of GPUs, but not what it costs in
energy: how many joules one page, one embedding input or one output token takes. That
figure compares models, engines and GPUs for an operator who pays for power, and it
changes with the concurrency, so it belongs beside the speed figures of each level.

## Decision

### Who measures it

The inference node already reads each GPU's cumulative energy counter (NVML's millijoule
total, `GpuTelemetry.total_energy_millijoules`) and its power draw, and its vmagent sends
them to the metrics store every 2 s (`onprem_ai_gpu_energy_consumed_millijoules_total`,
`onprem_ai_gpu_power_usage_watts`, labelled by `inference_node_id` and `gpu_uuid`).

The control plane reads them. When a run's level ends, it knows the level's window and
the replica's GPUs, and it queries the store for those GPUs over that window. The
inference node knows nothing of benchmarks (docs/architecture/replica-benchmarks.md, "Who
knows what a benchmark is"), and the load generator has no access to the GPUs; neither
changes.

### The window, in one clock

- The load generator writes each level's `window_started_at`: the start of its
  measurement window, UTC, RFC 3339 with milliseconds and `Z`
  (`2026-11-17T05:51:02.413Z`). The window ends at `window_started_at` plus
  `window_seconds`.
- The load generator runs on the inference node, and vmagent stamps every sample with the
  same node's clock: the window and the samples share one clock, so a clock difference
  between the control plane and the node cannot shift the range.
- The control plane parses the time as timezone-aware UTC and never as a naive or local
  time, and queries the store with Unix timestamps.
- At each edge of the window it interpolates linearly between the two samples around it;
  the error is at most one sample interval of energy at each edge.
- A counter that falls inside the window (a GPU reset, a node restart), a GPU without a
  counter, or a window the store holds no samples for gives `null` for that level: never
  a guess.

### What a file stores

Only what was measured. Every derived figure (the mean power, the energy per page, per
input, per output token) is computed by the control plane, in the one function that
computes a benchmark's card figures, as `peak_figures` and `peak_rates` are today.

```yaml
run:
  load_generator: { ... }
  energy:                          # absent when no energy was measured
    source: gpu-energy-counter     # each GPU's cumulative energy counter, from the metrics store
    scope: replica-gpus            # the GPUs the replica ran on, summed: no CPU, no host
    sample_interval_seconds: 2
results:
- workload: ocr-pages/1.0.0
  levels:
    concurrency:          [1, 2]
    window_started_at:    ['2026-11-17T05:51:02.413Z', '2026-11-17T06:10:11.902Z']
    window_seconds:       [1142.78, 707.51]
    # ... the existing series ...
    gpu_energy_joules:    [389012, 241330]   # the energy the replica's GPUs used inside the window
    gpu_power_watts_max:  [412, 455]         # the highest power sample inside the window
```

- `gpu_energy_joules`: the sum over the replica's GPUs of each counter's difference
  across the window.
- `gpu_power_watts_max`: the highest summed power sample inside the window. No
  percentile: the load inside a level is constant, so the mean (derived from the energy)
  is the typical draw and the maximum the peak; a percentile would lie between them, and
  a level of a few seconds has too few samples for one.

### Derived by the control plane

| Figure | From |
|---|---|
| mean power | `gpu_energy_joules / window_seconds` |
| energy per page (OCR) | `gpu_energy_joules / (pages_per_minute x window_seconds / 60)` |
| energy per input (embeddings) | `gpu_energy_joules / (inputs_per_second x window_seconds)` |
| energy per output token (text generation) | `gpu_energy_joules / (decode_tokens_per_second x window_seconds)` |

The card shows the lowest energy per unit with the concurrency it was measured at, such
as "Page: 11.3 s / 8.7 pages/min / 2.4 kJ per page at 2": the energy per unit is usually
lowest at a high concurrency, so the card names where.

### Every benchmark kind

| Kind | Schema now | With energy |
|---|---|---|
| Text generation | 1.1.0 | 1.2.0 |
| Embeddings | 1.0.0 | 1.1.0 |
| OCR | 1.1.0 | 1.2.0 |
| Decisions | 1.0.0 | 1.1.0 |

Each gets `run.energy` and the level series `window_started_at`, `gpu_energy_joules` and
`gpu_power_watts_max`, all optional: every file written before stays valid. A file
written before this has no `window_started_at`, and the metrics store keeps samples for a
limited time, so its energy cannot be added afterwards.

The OCR schema is at 1.1.0 for its full pass (`ocr-pages/1.1.0`), so energy takes its
next minor version, 1.2.0.

## New data structures

The schema versions above (document schemas of the deploy profile). Considered: a
separate energy file beside each benchmark file (two files that must be read together,
and a second copy of the levels' windows), and fields on the levels only, without
`run.energy` (a reader could not tell what was measured: GPUs only, or the host too).
The versions and the fields are accepted.

## The cold reads

To be run before building: a level with the energy series and `run.energy`, shown to a
fresh agent, asked what `gpu_energy_joules` covers (which devices, which time) and how it
would compute the energy per page.
