---
name: optimize-model
description: >-
  Find fast serving settings for a model on its GPUs in hours: research the levers (FP8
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

## 0. Plan and clock

- Find the service, its profile, catalog and GPUs (`inference_services_read`, operation
  `get`). Read `compose.yaml`, `ai-deploy.yaml` and the latest journal entries
  (`model_catalog_read`, operation `catalogs_files_read`).
- Propose: draft, test service and GPUs, goal (one user, many users, long context, or a
  balance), time budget, levers in order. Wait for confirmation. Then change the draft and
  redeploy the test service each round without asking again.
- Never change the production service, never publish, never exceed the budget without
  asking. Write the start time; check it each round. Budget spent: decide, then run the full
  benchmark.

## 1. Research (no GPU, up to 30 min)

"Research" in docs:guides/models-and-deployments/adding-a-new-model.md lists what to read.

- **Precision: FP8 default** for weights, KV cache and drafter, or a smaller format the
  publisher or engine recommends for this GPU (NVFP4 on Blackwell). Set the KV cache type
  explicitly (engine default is 16-bit). No trusted FP8 checkpoint: quantize at load time.
  16-bit only for a cited reason: a publisher or engine recommendation against FP8, or a
  quality loss your checks measured. Journal: the precision of all three, each 16-bit reason
  with its link.
- **Speculative decoding: use it when it exists.** MTP heads (`num_nextn_predict_layers`
  in `config.json`), publisher drafter, trusted drafter, engine model-free method. The
  baseline runs with it on, as the publisher sets it.
- **Engine and image:** native support for the architecture; publisher image or plugin;
  confirm support in the pinned image; the publisher's reasoning and tool-call parsers.
- **Performance first:** a setting that needs a missing package or plugin: build the image,
  tell the operator.
- List the levers in expected order: speculative length, KV cache and context, scheduler
  limits, kernels and backends, load-adaptive options.

## 2. Set up

- Catalog with an upstream: no changes. Duplicate the profile into a catalog without one
  (`model_catalog_change`, operation `catalogs_files_duplicate_deploy_profile`) or create a
  draft (`model_catalog_change`, operation `catalogs_drafts_create`).
- Own model name in `ai-deploy.yaml` (`api.routing_model_id`) and `compose.yaml` (served
  name), for example ending in -tuning, so no client request reaches it. Commit
  (`model_catalog_change`, operation `catalogs_files_commit`).
- Deploy as the test service (`inference_services_change`, operation `deploy`, dry run
  first; docs:guides/models-and-deployments/deploying-models.md). Wait until ready, with a
  pause between checks.

## 3. Answer checks before any speed number

Through the client path: every reasoning mode, tool calls (parallel if claimed), an answer
from a tool result, every input type and API the card claims, known-answer questions
repeated, a hidden fact at growing context up to the maximum. Read the start-up log
(docs:guides/models-and-deployments/model-logs.md): weights, KV cache tokens, kernels,
warnings. Repeat in every round that can change answers.

## 4. Rounds

Probe: fixed requests in flight, unique prompts, warm-up, fixed window (the guide's "The
probe"); calibrate once against the full benchmark; decide on inter-token latency and
per-user speed, not on throughput inside the noise. Per lever:

1. Change one setting in `compose.yaml`; commit, message names setting and value.
2. Redeploy (`inference_services_change`, operation `redeploy`); wait until ready. No
   start: read the log, record why, revert, next lever.
3. Repeat the answer checks the change can affect.
4. Probe at 1, a middle and a high level.
5. Read the engine's figures: KV cache size and use, running and waiting requests,
   speculative acceptance.
6. Keep only a win above the noise where the goal needs it. Stop a direction that loses at
   every level; bracket a numeric winner. Wins at one end, loses at the other: look for a
   load-adaptive option first.
7. Journal the round at once; tell the operator in one line.

## 5. Decide, full benchmark once

- Choose against the goal; default: best one-user speed that keeps most throughput. Say
  what it gives up.
- **Limits from the rules, never from memory.** At this step open
  docs:guides/models-and-deployments/measuring-cpu-and-host-memory.md, table "From the
  measurement to the profile". Set each reservation, limit and
  `hardware.memory.host_bytes` from its row and the last probe's top level. Journal: value,
  measured figure, row. Never a value from memory, another profile or an estimate.
- Commit, redeploy, run the full benchmark on exactly these settings
  (`inference_services_change`, operation `replicas_benchmark_start`, all workloads; poll
  `inference_services_read`, operation `replicas_benchmark_get`, until finished). GPU memory
  peak: the skill `measure-gpu-memory`. After it: CPU and host memory of start-up and run
  (`time_series_read`, operation `query`, the guide's queries); no throttling above 1 %, no
  limit hit. Recompute every value from the table; commit each difference. Machine lost:
  restore, start again. Other failure: find why first.
- One workload fails: never rerun the full benchmark to test a fix. Fix one setting, run
  only that workload (`inference_services_change`, operation `replicas_benchmark_start`)
  past the failing level, then the full benchmark once on the final settings.

## 6. Finish

- Commit the benchmark file unchanged at the path the run answers, plus only the journal
  line (docs:guides/models-and-deployments/measuring-model-performance.md). Never edit
  figures or replace another run's file.
- `ai-deploy.yaml`: measured GPU memory. Journal (the guide's "The journal"): GPU, engine,
  image, precisions with reasons, every round with numbers (failed ones too), CPU and host
  memory per container with the values set, ideas not tried.
- `README.md` in the form of the catalog's rule
  ([Writing profile texts](https://github.com/onprem-ai/deployment-catalog/blob/main/docs/writing-profile-texts.md#the-readme)):
  every section in its order, checkpoint linked at its revision. Read the rule, not another
  README; the hints `readme.sections` and `readme.checkpoint-revision` name gaps.
- Published model name back in both files; commit; check
  (`model_catalog_read`, operation `deploy_profiles_check`).
- **Final review.** Read this skill again from the top. Per step: done as written? Each
  rule-set value (GPU memory, reservations, limits, `hardware.memory.host_bytes`):
  recompute from the guide's rule and the measurement. Journal "Final review": one line per
  value, with its rule. Fix, commit, check again.
- Undeploy the test service (`inference_services_change`, operation `undeploy`; confirm
  first, destructive).
- Report in a few lines: baseline, winner and why, headline figures, memory peak against
  booking, open items. Publishing and redeploying production: offer; run only on the
  operator's word.
