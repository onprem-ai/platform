---
name: optimize-model
description: >-
  Find fast serving settings for a model on its GPUs in hours, not days: research what the
  model, its checkpoints and the engine offer (FP8
  weights, KV cache and drafter by default; speculative decoding when it exists), check the
  answers first, change one setting per round in a draft and probe it, keep what wins, run
  the full benchmark once. Use when the operator asks to optimize, tune, speed up or
  benchmark a model, to add a model to a catalog, or to find better settings for its
  compose.yaml.
metadata:
  task: tune or benchmark a model
  operations: inference_services.replicas_benchmark_start
---

Guides: method and probe in docs:guides/models-and-deployments/optimizing-model-deployments.md
(read it first); research and answer checks in
docs:guides/models-and-deployments/adding-a-new-model.md; workloads in
docs:guides/models-and-deployments/measuring-model-performance.md. A guided search, not a
grid: one lever per round, a short probe each, one full benchmark at the end.

**Never download at start.** Replica start = no outside access (air-gapped): start command
and its scripts install, clone, fetch nothing, checksum or not, experimental or not. Files
under 3 MB together: the profile's container-files directory. From 3 MB: ask the operator,
suggest an image if a registry takes your push, else still container-files (hard limit:
1 MiB per file, 4 MiB together). The catalog's own rules (its AGENTS.md) come first. Weights,
large data: cached file sets. Image needed but not possible: stop, tell the operator what is
missing. Never install at start instead.

## 0. Plan and clock

- What your key may do: `control_plane_read`, operation `api_keys_get_own`. This work
  needs inference-services:write and model-catalog:write. When one is missing, ask the
  operator for a new key before you start.
- Find the service, its profile, catalog and GPUs (`inference_services_read`, operation
  `get`). Read `compose.yaml`, `ai-deploy.yaml` and the latest journal entries
  (`model_catalog_read`, operation `catalogs_files_read`): what was tried before.
- Propose: draft, test service and GPUs, goal (single-user speed, throughput at many users,
  long context, or a balance), time budget, levers in order. Wait for confirmation. Then change the draft and
  redeploy the test service each round without asking again.
- Never change the production service, never publish, never exceed the budget without
  asking. Write the start time; check it each round. Budget spent, or the operator asks you to decide: decide
  one set of settings, then run the full benchmark.

## 1. Research (no GPU, up to 30 min)

Most of the result is decided here, by reading. "Research" in docs:guides/models-and-deployments/adding-a-new-model.md lists what to read.

- **Precision: FP8 default** for weights, KV cache and drafter, or a smaller format the
  publisher or engine recommends for this GPU (NVFP4 on Blackwell). Set the KV cache type
  explicitly (engine default is 16-bit). No trusted FP8 checkpoint: quantize the official
  weights at load time; never fall back to 16-bit for lack of a checkpoint. 16-bit only for a cited reason: an
  explicit publisher or engine recommendation against FP8 for this model, or a quality loss
  your checks measured. A missing recommendation for FP8 is no reason. Journal: the precision of all three, each 16-bit reason
  quoted, with a link to its source.
- **Speculative decoding: use it when it exists.** MTP heads (`num_nextn_predict_layers`
  in `config.json`), publisher drafter, trusted drafter, engine model-free method. The
  baseline runs with it on, as the publisher recommends.
- **Engine and image:** which engine and version support the architecture natively;
  whether the publisher ships an image or plugin; confirm support inside the exact pinned
  image; use the publisher's reasoning and tool-call parsers.
- **Performance first:** a setting that needs a missing package or plugin: build the image
  rather than take a weaker setting, never install at start; tell the operator.
- List the levers in expected order: speculative length, KV cache and context, scheduler
  limits, kernels and backends, load-adaptive options.

## 2. Set up

- Catalog with an upstream: no changes. Duplicate only this profile into a catalog without one
  (`model_catalog_change`, operation `catalogs_files_duplicate_deploy_profile`) or create a
  draft (`model_catalog_change`, operation `catalogs_drafts_create`).
- Own model name in `ai-deploy.yaml` (`api.routing_model_id`) and `compose.yaml` (served
  name), for example ending in -tuning, so no client request reaches it. Commit
  (`model_catalog_change`, operation `catalogs_files_commit`).
- Deploy as the test service on the agreed GPUs (`inference_services_change`, operation `deploy`, dry run
  first; docs:guides/models-and-deployments/deploying-models.md). Wait until its replica
  serves (`inference_services_read`, operation `replicas_wait_for_change`).

## 3. Answer checks before any speed number

A faster model that answers worse is a failed result. With the baseline settings, run the
capability tests (`inference_services_change`, operation `capability_tests_run`) once per
reasoning mode: tool calls under every tool choice setting, parallel and streamed calls, an
answer from a tool result, pictures, text free of parser markup; pass or fail per case
(docs:guides/models-and-deployments/capability-tests.md). A newly released model often fails
one. Record every failed case and fix it before you measure (the guide's "When a case
fails"). Then, through the client path, what they do not cover: every other input type and
API the card claims, a fixed set of short known-answer questions repeated several times, a
hidden fact at growing context up to the card's maximum. A defect of the serving stack these
find and the capability tests passed over is a gap in the set: tell the operator and offer
to report it (the guide's "When the set misses a defect"). Read the start-up log
(docs:guides/models-and-deployments/model-logs.md): weights, KV cache tokens, kernels
and backends chosen, every warning. Repeat in every round that can change answers
(precision, quantization, speculative settings that are not lossless).

## 4. Rounds

Probe: the guide's "The probe"; calibrate once against the full benchmark; decide on
inter-token latency and per-user speed (they repeat closely), not on throughput inside the
noise. Per lever:

1. Change one setting in the draft's `compose.yaml`; commit, message names setting and value.
2. Redeploy the test service (`inference_services_change`, operation `redeploy`); wait
   until ready. No start: read the replica's log, record why, set the value back, next lever.
3. Repeat the answer checks the change can affect.
4. Probe at the agreed levels: 1, a middle and a high one.
5. Read the engine's figures for the probe's time (`time_series_read`, operation `query`;
   the guide's "The engine's figures" has the queries): KV cache size and use, running and
   waiting requests, preemptions, speculative acceptance.
6. Keep only a win above the noise where the goal needs it. Stop a direction that loses at
   every level; bracket a numeric winner with one value on each side. Wins at one end, loses at
   the other: look for a load-adaptive option first, and check the engine supports the
   combination.
7. Journal the round at once; tell the operator in one line.

**The GPUs must be the limit, not a value you set**, except for a convincing reason: the goal
needs the cap, or a higher value measurably lost. Journal it. Name every flat curve's cause
(the guide's "Find what limits the throughput"). Unless throughput levels off below the request
limit (`--max-num-seqs`, `--max-running-requests`), probe the coding workload at it and at
1.5 times it. Requests wait, KV cache far below 1: double it, redeploy, probe again, while
the KV cache holds the longest promised request. Memory cost: start-up log, no estimate.

## 5. Decide, full benchmark once

- Choose against the goal; default: best one-user speed that keeps most throughput. Say
  what it gives up.
- **Limits from the rules, never from memory.** At this step open
  docs:guides/models-and-deployments/measuring-cpu-and-host-memory.md, table "From the
  measurement to the profile". Set each reservation, limit and
  `hardware.memory.host_bytes` from its row, with figures read from the metrics store at the
  last probe's highest concurrency level. Journal entry, section "CPU and host memory":
  value, measured figure, row. Never a value from memory, another profile or an estimate.
- Commit, redeploy, run the full benchmark on exactly these settings
  (`inference_services_change`, operation `replicas_benchmark_start`, no workloads named: one run, all four; follow
  it with `inference_services_read`, operation `replicas_benchmark_wait_for_change`, then
  read it with `inference_services_read`, operation `replicas_benchmark_get`). GPU memory:
  read the replica's use every half minute while it runs, the highest is the peak (the skill
  `measure-gpu-memory`). After it: every container's CPU and host memory of start-up and run
  (`time_series_read`, operation `query`, the guide's queries); no throttling above 1 %, no
  limit hit. Recompute every value from the table with the benchmark run's figures and the
  start-up's (the higher memory peak). A value other than the committed one: change and
  commit it, and write in the journal that the benchmark measured the compose file before
  that change. Machine lost (unreachable
  or stopped): bring it back, run again. Other failure: find why first.
- **Before you give up the GPUs:** a workload levels off exactly at a cap without such a reason: not final.
  Raise it (step 4), then the full benchmark again; no budget left: tell the operator which
  cap. No cap left: engine settings are final.
- One workload fails (a failed request, an engine crash, a collapse at a level): never
  rerun the full benchmark to test a fix, the passed workloads take most of its time. Find
  the cause, change one setting, run only that workload against the replica
  (`inference_services_change`, operation `replicas_benchmark_start`) past the failing
  level. Only after it passes: the full benchmark once, on the final settings.

## 6. Finish

- Commit the benchmark file at the path the run answers, unchanged except one added line
  naming the journal entry (docs:guides/models-and-deployments/measuring-model-performance.md).
  One file, every workload: the card shows only the newest file.
  Never edit figures or replace another run's file. Its numbers belong to the compose file
  it measured: measure the committed settings (only the limits of step 5 may change after
  it, with the journal note).
- Measured GPU memory into `ai-deploy.yaml` and the journal. Journal entry (named and written as the guide's "The journal" says): GPU, engine,
  image, precisions with reasons, every round with numbers (failed ones too), CPU and host
  memory per container with the values set, ideas not tried.
- `README.md` in the form of the catalog's rule
  ([Writing profile texts](https://github.com/onprem-ai/deployment-catalog/blob/main/docs/writing-profile-texts.md#the-readme)):
  from the journal and the benchmark file, every section in its order ("This profile",
  "Does it fit", "Speed", "Settings that differ from the recipe", "How we deployed it", ...),
  checkpoint linked at its revision. Read the rule, not another README; the profile check's
  hints `readme.sections` and `readme.checkpoint-revision` name gaps.
- Published model name back in both files; commit; check
  (`model_catalog_read`, operation `deploy_profiles_check`).
- **Final review.** Read this skill again from the top. Per step: done as written?
  `compose.yaml`, its scripts, start-up log: nothing downloaded or installed at start? Each
  rule-set value (GPU memory, reservations, limits, `hardware.memory.host_bytes`):
  recompute from its rule (GPU memory: the skill `measure-gpu-memory`; the rest: the CPU and
  memory guide's table) and the measurement. Same journal entry, section "Final review": one
  line per value, with its rule. Fix and commit each difference (a changed limit gets the
  journal note of step 5), then run the profile check
  again.
- Undeploy the test service (`inference_services_change`, operation `undeploy`; confirm
  first, destructive).
- Report in a few lines: baseline, winner and why, headline figures, memory peak against
  booking, open items. Publishing and redeploying production: offer; run only on the
  operator's word.
