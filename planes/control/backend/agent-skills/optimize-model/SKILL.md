---
name: optimize-model
description: >-
  Find fast serving settings for a model on its GPUs in hours, not days: research what the
  model, its checkpoints and the engine offer (FP8 weights, KV cache and drafters by default,
  speculative decoding when it exists), check the answers first, then change one setting per
  round in a draft and measure it with a short probe, keep what wins, and run the full
  benchmark once on the result. Use when the operator asks to optimize, tune, speed up or
  benchmark a model, to add a model to a catalog, or to find better settings for its
  compose.yaml.
metadata:
  task: tune or benchmark a model
  operations: inference_services.replicas_benchmark_start
---

The method and the probe are in docs:guides/models-and-deployments/optimizing-model-deployments.md, the
research and the answer checks in docs:guides/models-and-deployments/adding-a-new-model.md, the
benchmark's workloads in docs:guides/models-and-deployments/measuring-model-performance.md. Read the
first before you start. A guided search, not a grid: find by reading the few levers this
model, checkpoint, engine and GPU have; check the answers before any speed number; change one
lever per round and measure it with a short probe; run the full benchmark once, on the chosen
settings.

## 0. Agree on the plan and keep the clock

- Find the model: the inference service, its deploy profile and catalog, the GPUs its replica
  runs on (`inference_services_read`, operation `get`). Read the profile's `compose.yaml`,
  `ai-deploy.yaml` and latest journal entries (`model_catalog_read`, operation
  `catalogs_files_read`): what was tried before.
- Propose the plan to the operator: the draft, the test service and its GPUs, the goal
  (single-user speed, throughput at many users, long context, or a balance), the time budget,
  and the levers in the order you will try them. Wait for the confirmation. With it, you
  change the draft and redeploy the test service in every round without asking again.
- Never change the production service, never publish, and never exceed the time budget
  without asking again.
- Write the start time down and check it every round. When the budget is spent, or the
  operator asks you to decide, decide: one set of settings, then the full benchmark.

## 1. Research before you touch a GPU

Most of the result is decided here, by reading; up to half an hour. "Research" in
docs:guides/models-and-deployments/adding-a-new-model.md lists what to read.

- **Precision: FP8 by default.** The model weights, the KV cache and any drafter are FP8, or
  a smaller format where the publisher or engine recommends one for this GPU (NVFP4 on
  Blackwell). Set the KV cache precision explicitly: an engine's default is the model's
  16-bit type. Without a trusted FP8 checkpoint, quantize the official weights at load time
  rather than serve 16-bit. 16-bit is used only for a specific reason: an explicit
  recommendation by the publisher or the engine against FP8 for this model, or a quality
  loss your answer checks measured. A missing recommendation for FP8 is not a reason. The
  journal names the precision of all three, and quotes each reason for 16-bit with a link to
  its source.
- **Speculative decoding: check for it, and use it when it exists.** Built-in prediction
  heads (MTP, `num_nextn_predict_layers` in `config.json`), a drafter from the publisher, a
  trusted drafter, then a model-free method of the engine. If one exists, the baseline runs
  with it on, as the publisher recommends it.
- **The engine and image.** Which engine and version support the architecture natively, and
  whether the publisher ships its own image or plugin. Confirm support inside the exact image
  you pin. Use the reasoning and tool-call parsers the publisher names.
- **Performance first.** When a setting needs something the image lacks (a package, a
  plugin), build the image rather than take a weaker setting, and say so to the operator.
- Write the candidate levers in the order you expect them to matter: speculative length, KV
  cache and context, scheduler limits, kernels and backends, load-adaptive options.

## 2. Set up

- A catalog that follows an upstream takes no changes: duplicate only this profile into a
  catalog without an upstream (`model_catalog_change`, operation
  `catalogs_files_duplicate_deploy_profile`), or create a draft (`model_catalog_change`,
  operation `catalogs_drafts_create`).
- Give the profile its own model name, in `ai-deploy.yaml` (`api.routing_model_id`) and in
  `compose.yaml` (the served model name), for example ending in -tuning, so the test
  service gets no client's request. Commit it (`model_catalog_change`, operation
  `catalogs_files_commit`).
- Deploy it as the test service on the agreed GPUs (`inference_services_change`, operation
  `deploy`, as a dry run first), and wait until its replica is ready, with a pause between
  checks. docs:guides/models-and-deployments/deploying-models.md explains the deploy.

## 3. Check the answers before any speed number

A faster model that answers worse is a failed result. With the baseline settings, check
through the path clients use: every reasoning mode, tool calls (parallel ones if claimed), an
answer built from a tool result, every input type and API the card claims, a fixed set of
short questions with known answers repeated several times, and a hidden fact at increasing
context lengths up to the card's maximum. Read the start-up log (docs:guides/models-and-deployments/model-logs.md):
weights, KV cache tokens, kernels and backends chosen, every warning. Repeat the checks in
every round that can change answers: precision, quantization, speculative settings that are
not lossless.

## 4. Rounds: one change, a short probe

The probe holds a fixed number of requests in flight against the engine, with unique
prompts, a warm-up and a fixed window (the guide's "The probe"). Calibrate it once against
the full benchmark; decide on the inter-token latency and per-user speed, which repeat
closely, not on a throughput figure inside the noise.

For each lever, one at a time:

1. Change one setting in the draft's `compose.yaml`; commit with a message naming it and its
   value.
2. Redeploy the test service (`inference_services_change`, operation `redeploy`); wait until
   it is ready. When it does not start, read the replica's log, record why, set the change
   back, and continue with the next lever.
3. Repeat the answer checks the change could affect.
4. Probe at the agreed levels: 1, a middle level, a high one.
5. Read the engine's own figures for the round: KV cache size and use, running and waiting
   requests, speculative acceptance.
6. Keep the change only when it wins where the goal needs it, above the noise. Stop a
   direction when it loses at every level; bracket a numeric winner with one value on each
   side. If a setting wins at one end and loses at the other, look for a load-adaptive option
   before you pick an end, and check that the engine supports the combination.
7. Write the round down at once, and tell the operator its result in one line.

## 5. Decide, then run the full benchmark once

- Choose against the goal from step 0; without one, the best single-user speed that keeps
  most of the throughput. Say what the choice gives up.
- Set the containers' CPU and memory reservations and limits from the last probe's highest
  level, read from the metrics store. Open
  docs:guides/models-and-deployments/measuring-cpu-and-host-memory.md now, at this step, and
  apply its table "From the measurement to the profile" row by row: the reservations, the
  limits and `hardware.memory.host_bytes` each come from one row. Never set a value from
  memory, from an earlier session, from another profile or by estimate. Write each value in
  the journal with the measured figure and the row it came from.
- Commit the chosen settings, redeploy, and run the full benchmark on exactly them
  (`inference_services_change`, operation `replicas_benchmark_start`, all workloads; read it
  with `inference_services_read`, operation `replicas_benchmark_get`, until it has
  finished). Read the replica's GPU memory every half minute while it runs: the highest
  value is the peak (the skill `measure-gpu-memory`). After it, read every container's CPU
  and host memory of the start-up and of the run (`time_series_read`, operation `query`, the
  guide's queries) and check them: no throttling above 1 %, no memory limit hit. Then open
  the guide's table again and recompute every value from these measurements; change every
  value that differs and commit it. If the machine was lost, bring it back
  and start again; if the run failed for another reason, find why before you run it again.
- When the full benchmark fails on one workload (a failed request, an engine crash, a
  collapse at some level), never rerun the whole benchmark to test the fix: the workloads that
  passed take most of its hour. Find the cause, change one setting, then run only the failing
  workload against the replica (`inference_services_change`, operation
  `replicas_benchmark_start` with only that workload) up to and past the level where it
  failed. Run the full benchmark again only after that workload passes, once, on the final
  settings.

## 6. Finish

- Commit the benchmark file the run answers, as it is, at the path the run answers for it
  under the profile, with only the line added that names the session's journal entry
  (docs:guides/models-and-deployments/measuring-model-performance.md says how). Never edit its figures and never replace another run's file. Its
  numbers belong to the compose file it measured, so measure the committed settings.
- Write the measured GPU memory into `ai-deploy.yaml` and the session's journal entry (named
  as the guide's "The journal" says): the GPU, the engine and image, the precision of weights, KV
  cache and drafter with the reasons, every round with its numbers, failed rounds included,
  the measured CPU and host memory per container with the reservations, limits and
  `hardware.memory.host_bytes` set from them (the guide's "The journal"), and the ideas not
  tried.
- Bring the profile's `README.md` up to the form of the catalog's rule
  ([Writing profile texts](https://github.com/onprem-ai/deployment-catalog/blob/main/docs/writing-profile-texts.md#the-readme)), from the journal and the benchmark
  file: every section it lists, in its order ("This profile", "Does it fit", "Speed",
  "Settings that differ from the recipe", "How we deployed it" and the rest), the checkpoint
  linked at its revision. Read the rule itself, not a neighbouring profile's README; the
  profile check's hints `readme.sections` and `readme.checkpoint-revision` name what is
  still missing.
- Set the model name back to the published one, in both files, and commit; check the profile
  (`model_catalog_read`, operation `deploy_profiles_check`).
- Final review, before you report or offer to publish: read this skill again from the top,
  and open again every guide it names. Long sessions lose steps from memory; this reading
  finds them. For each step, compare what you did with what the step says, and for each
  value in `ai-deploy.yaml` and `compose.yaml` that a guide rule sets (GPU memory, the
  reservations and limits, `hardware.memory.host_bytes`), compute it again from the rule
  and the measurement. Write the result in the journal under "Final review": one line per
  step, with the value and the rule it came from. Fix and commit every difference, then run
  the profile check again.
- Undeploy the test service (`inference_services_change`, operation `undeploy`; confirm
  first: it is destructive).
- Report in a few lines: the baseline, the winner and what made it, the full benchmark's
  headline figures, the memory peak against the booking, what is still open. Publishing the
  draft and redeploying the production service are the operator's decisions: offer them, and
  run them only when the operator says so.
