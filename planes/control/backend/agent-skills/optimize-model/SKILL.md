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
---

The method and the probe are in docs:guides/models-and-deployments/optimizing-model-deployments.md, the
research and the answer checks in docs:guides/models-and-deployments/adding-a-new-model.md, the
benchmark's workloads in docs:guides/models-and-deployments/measuring-model-performance.md. Read the
first before you start. A guided search, not a grid: find by reading the few levers this
model, checkpoint, engine and GPU have; check the answers before any speed number; change one
lever per round and measure it with a short probe; run the full benchmark once, on the chosen
settings.

## 0. Agree on the plan and keep the clock

- Access: a control plane API key whose scopes name `model-catalog:write`
  (docs:guides/automation/apis-and-cli.md, "API access for an agent"). For the answer
  checks, make an API gateway key (`api_gateway_change`, operation `keys_create`) and
  revoke it at the end (operation `keys_revoke`).
- Find the model: the inference service, its deploy profile and catalog, the GPUs its replica
  runs on (`inference_services_read`). Read the profile's `compose.yaml`, `ai-deploy.yaml`
  and latest `journal/` entries (`model_catalog_read`, operation `catalogs_files_read`): what
  was tried before.
- Find the GPUs of the same product that no replica uses (`inference_services_read`,
  operation `propose_replica_placement`). Ask the operator which of them the session may
  use, and for how long. Use only those.
- Propose the plan to the operator: the draft, the test services and their GPUs, the goal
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

- **Precision: FP8 by default.** The target for the model weights, the KV cache and any
  drafter is FP8, or a smaller format where the publisher or engine recommends one for this
  GPU (NVFP4 on Blackwell). Without a trusted FP8 checkpoint, quantize the official weights
  at load time rather than serve 16-bit. 16-bit is used only for a specific reason: an
  explicit recommendation by the publisher or the engine against FP8 for this model, or a
  quality loss your answer checks measured. A missing recommendation for FP8 is not a reason.
- **The baseline is a verified recipe, unchanged.** Start from the publisher's or the
  engine's verified recipe for this GPU, and add or change no KV cache option in it. The
  engine chooses the KV cache type from the checkpoint and the GPU: read the type it chose
  from the start-up log (step 3), never assume it. Change the KV cache type only as a round
  of its own (step 4), with the answer checks: an engine can refuse a type that you name.
  The journal names the precision of all three (the KV cache's as the log states it), and
  quotes each reason for 16-bit with a link to its source.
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

- Work in a draft of a catalog without an upstream (`model_catalog_change`, operation
  `catalogs_drafts_create`). A catalog that follows an upstream takes no changes and has no
  drafts: duplicate only this profile into the draft (operation
  `catalogs_files_duplicate_deploy_profile`).
- Give the profile its own model name, in `ai-deploy.yaml` (`api.routing_model_id`) and in
  `compose.yaml` (the served model name), for example with `-tuning`, so the test service
  gets no client's request. Commit it (`model_catalog_change`, operation
  `catalogs_files_commit`).
- Deploy it as the test service on the agreed GPUs (`inference_services_change`, operation
  `deploy`, with `dry_run` first), and wait until its replica is ready (`wait_seconds`
  between checks). While it downloads, the bytes and the speed are in the node's transfers
  (`inference_nodes_model_artifacts_read`, operation `list`, `transfers_by_id`).
  docs:guides/models-and-deployments/deploying-models.md explains the deploy.

## 3. Check the answers before any speed number

A faster model that answers worse is a failed result. With the baseline settings, check
through the path clients use: every reasoning mode, tool calls (parallel ones if claimed), an
answer built from a tool result, every input type and API the card claims, a fixed set of
short questions with known answers repeated several times, and a hidden fact at increasing
context lengths up to the card's maximum. Read the start-up log, which is readable when the
start has finished (`logs_read`, operation `list` with the replica's id, then operation `read`
with `pattern` and `tail_lines`; docs:guides/models-and-deployments/model-logs.md): weights, the
KV cache's type and tokens, kernels and backends chosen, every warning. Repeat the checks in
every round that can change answers: precision, quantization, speculative settings that are
not lossless.

## 4. Rounds: one change, a short probe

The probe holds a fixed number of requests in flight against the engine, with unique
prompts, a warm-up and a fixed window (the guide's "The probe"). Calibrate it once against
the full benchmark; decide on the inter-token latency and per-user speed, which repeat
closely, not on a throughput figure inside the noise.

With more than one confirmed GPU, measure one setting per GPU at the same time: one test
service per GPU, the changed `compose.yaml` passed in `deploy_profile_file_replacements`,
and one check that parallel figures match the figures of one service alone (the guide's
"Several GPUs: measure settings in parallel"). The full benchmark of step 5 runs alone.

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
- Commit the chosen settings, redeploy, and run the full benchmark on exactly them
  (`inference_services_change`, operation `replicas_benchmark_start`, all workloads; read it
  with `inference_services_read`, operation `replicas_benchmark_get`, until it is no longer
  `running`). Read the replica's peak GPU memory after the run, in one query (the
  `measure-gpu-memory` skill, step 2). If the machine was lost, tell the operator and start
  again when it is back; if the run failed for another reason, find why before you run it
  again.
- When the full benchmark fails on one workload (a failed request, an engine crash, a
  collapse at some level), never rerun the whole benchmark to test the fix: the workloads that
  passed take most of its hour. Find the cause, change one setting, then run only the failing
  workload against the replica (`replicas_benchmark_start` with `workloads` naming it and
  `concurrency_levels` naming the level where it failed and the one above). Run the full
  benchmark again only after that workload passes, once, on the final settings.

## 6. Finish

- Commit the run's `benchmark_file` as it is, at its `benchmark_file_path` under the profile
  (`benchmarks/<YYYY-MM-DD>-<HHMM>Z-llmperfbench.yaml`), with only a `journal:` line added
  naming the session's entry. Never edit its figures and never replace another run's file.
  Its numbers belong to the compose file it measured, so measure the committed settings.
- Write the measured GPU memory into `ai-deploy.yaml` and the session's journal entry
  (`journal/<date>-<topic>.md`): the GPU, the engine and image, the precision of weights, KV
  cache and drafter with the reasons, every round with its numbers, failed rounds included,
  and the ideas not tried.
- Set the model name back to the published one, in both files, and commit; check the profile
  (`model_catalog_read`, operation `deploy_profiles_check`). Correct each error and warning,
  or review it and write in the journal why it stays.
- Undeploy every test service (`inference_services_change`, operation `undeploy`; confirm
  first: it is destructive). Revoke the API gateway key you made, and a control plane API key
  you made for yourself.
- Report in a few lines: the baseline, the winner and what made it, the full benchmark's
  headline figures, the memory peak against the booking, what is still open. Publishing the
  draft and redeploying the production service are the operator's decisions: offer them, and
  run them only when the operator says so.
