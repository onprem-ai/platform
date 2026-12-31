---
title: Optimizing model deployments
order: 19
description: Make a model faster on its GPUs with a guided search, one engine option per round, each measured with a short probe at a few chosen concurrency levels, the full benchmark once on the winner, and a pull request for the result.
---

A model's speed on a GPU depends on its checkpoint, its engine and the engine's options in the profile's `compose.yaml`. The defaults are rarely the best for one GPU. This guide finds better settings with a guided search, not a grid of every value: change one option per round and measure it with a short probe at a few concurrency levels; run the full benchmark once, on the settings you chose; then propose them. The `optimize-model` skill runs these steps. A model that no catalog holds yet starts with [Adding a new model](./adding-a-new-model.md).

## Before you start

- **Work in a draft.** Change the profile in a draft of a catalog without an upstream (see [Catalogs](./catalogs.md), "Try changes in a draft"). To tune a profile of a catalog that follows an upstream, duplicate it into a catalog without one first. Everyone else keeps deploying the published profile while you work.
- **Give the draft its own model name.** The API gateway sends a model's requests to every inference service with that model name. A test service that keeps the published name receives real clients' requests: your measurements are wrong, and a setting under test answers real clients. In the draft, change `api.routing_model_id` in `ai-deploy.yaml` (for example add `-tuning`), and the engine's served model name in `compose.yaml` to the same value. Set both back before you publish.
- **A setting never adds a download at start.** The files a setting needs go into `container-files/` or into the image, by their size: [Adding a new model](./adding-a-new-model.md), "Where to store what".
- **Use a GPU like the one the model runs on.** A result on another GPU model, or another number of GPUs, does not carry over.
- **Agree on the plan with the operator first**: the model, the GPUs, the goal (one user, many users, long context, or a balance), the time budget and the options to try. Every round redeploys the test service.

## Know the model and list the options

Most of the result is decided by reading, before any GPU time. Read what this model, checkpoint, engine and GPU offer: [Adding a new model](./adding-a-new-model.md), "Research", lists what to read, also for a profile someone else wrote. Read the profile's `journal/` too: what was tried before, and why a setting is what it is.

- **The levers.** Write the candidate options in the order you expect them to matter: the speculative length, the KV cache and context, the scheduler limits, kernels and backends (the start-up log names a missing tuned kernel configuration), options that change with the load. Only what this model, engine and GPU support goes on the list.

## Check the answers first

A faster model that answers worse is a failed result. With the baseline settings, run the answer checks of [Adding a new model](./adding-a-new-model.md), "Check the answers": the capability tests (`inference_services_change`, operation `capability_tests_run`, [Capability tests](./capability-tests.md)) once per reasoning mode, then the checks they do not cover. Repeat them in every round that can change answers (precision, quantization, speculative settings that are not lossless).

## The probe

A round is decided with a short probe, not the full benchmark: the full benchmark runs every level of every workload and takes one to three hours, the probe a few minutes.

- Run it as a benchmark at chosen levels: `inference_services_change`, operation `replicas_benchmark_start`, with `workloads` naming one workload (usually `mixed-load/1.1.0`; `max-prefill/1.0.0` for a change to prefill; `coding-greedy/1.0.0` for a speculative decoding setting) and `concurrency_levels` naming the levels, for example `[1, 16, 64, 256]`. The load generator measures exactly those levels, in that order, the same way the benchmark measures each level, and no plateau ends the workload: its `stop_reason` is `requested-levels`.
- `requests_per_level` (at least 4) sets how many requests each level measures, instead of the workload's at least 20 and at least twice the level. Fewer requests finish a level sooner and give rougher percentiles; at level 1 the 20 requests of the full benchmark take minutes on a large model.
- The probe offers no benchmark file to commit (`benchmark_file` is null): read its figures from `results` of `replicas_benchmark_get`. A model card shows the newest committed benchmark file, and a probe of a few levels must never stand in for a full benchmark there.
- Every request has a unique prompt (no prefix cache or speculative cache answers it from an earlier request) and, where the engine can ignore the end-of-sequence token, a fixed answer length. After a warm-up the level measures a window and counts only the tokens generated inside it: decode tokens per second, the inter-token latency, time to first token and prefill tokens per second.
- Do not probe a speculative decoding setting with `mixed-load` or `max-decode`: their prompts are random words and their answers continue past the end, which a drafter guesses far too rarely or far too often, so the speed they show is not the speed clients get. Probe it with `coding-greedy/1.0.0` ([Measuring model performance](./measuring-model-performance.md), "The coding benchmark"), whose real prompts are answered to their natural end.
- Levels: 1 (one user), a middle one and a high one; add a level only when a change targets it. In `mixed-load`, the lengths come from one seeded draw across the levels, so a probe that skips levels sends each level other lengths than the full benchmark does (the same distribution, not the same requests): compare probes with probes.
- Calibrate it once against the full benchmark at two levels, and repeat one run: the spread between runs is the noise. Decide on the inter-token latency and per-user speed, which repeat within a few percent; a throughput difference inside the noise is not a result. Discard the first run after a deploy.
- Keep the method identical across the rounds of one session: the same workload, levels and `requests_per_level`.

## Find what limits the throughput

A throughput that stops growing has a cause. When the cause is a value the profile sets, tuning is not finished, unless there is a convincing reason for that cap. Name the cause for every flat curve, from the engine's figures ([The engine's figures](#the-engines-figures)):

| What you see | What limits | Next round |
|---|---|---|
| Requests wait, KV cache far below 1, flat from the request limit on | `--max-num-seqs`, `--max-running-requests` | double it |
| Requests wait or are preempted, KV cache near 1 | KV cache memory | a higher engine booking, a smaller KV cache type, a shorter context if the goal allows it |
| Prefill flat, GPU not busy, or decode stalls while prompts are read | `--max-num-batched-tokens`, `--chunked-prefill-size` | one value on each side |
| No requests wait, KV cache far below 1, each added request slows the others | the GPUs | none: this is the end |

- Unless the throughput already levels off below the request limit, probe above it: `coding-greedy/1.0.0` at the limit and at one and a half times the limit. A probe that stays below a cap cannot show it.
- A higher request limit takes GPU memory from the KV cache (vLLM's CUDA graphs grow with it). Read both from the start-up log at each value. Never reject a value on an estimate: a start costs minutes, a second rental costs far more.
- Stop raising a cap when the throughput levels off below it, or when the KV cache no longer holds the longest request the profile promises.
- **A cap may stay for a convincing reason**: the agreed goal needs it (a speed for each user, a time to first token, the longest promised request), or a higher value was tried and failed or lost. Write the reason in the journal and the README, with the measured figure or the operator's words. Saved memory that nothing else needs, an estimate, a default or another profile's value is no reason.
- Write every value tried in the journal, with its throughput and KV cache size, and the cause that is left at the end.

**Before you give up the GPUs**, read the full benchmark's curves the same way. When a workload levels off exactly at a cap without such a reason, the settings are not final: raise the cap and measure again while the machine is there. When the time budget does not allow it, tell the operator which cap is left and what to try.

## One round

1. Change one option in the draft's `compose.yaml` and commit it, with a message that names the option and its new value.
2. Redeploy the test service (`inference_services_change`, operation `redeploy`), and wait until its replica is ready.
3. Repeat the answer checks the change could affect.
4. Probe at the agreed levels.
5. Read the engine's own figures for the time of the probe ([The engine's figures](#the-engines-figures)): KV cache size and use, running and waiting requests, preemptions, the speculative acceptance rate.
6. Keep the change only when it wins where the goal needs it. Stop a direction when it loses at every level; when a numeric value wins, try one value on each side. When a setting wins at one end and loses at the other (one user against many), look for an option that adapts to the load, and check that the engine supports the combination.
7. Write the round in the journal at once: the option, the value, the numbers, the engine's figures, and what you saw.

A round where the engine does not start (out of GPU memory, a refused option) is a result too. Read the replica's log ([Model logs](./model-logs.md)), write down why, set the option back, and continue.

## The engine's figures

The platform reads them from each replica's engine every 10 seconds and stores them, so you can read them after the probe. Query them with `time_series_read`, operation `query` (`GET /api/v1/time-series/query`), at the end of the probe; replace the replica's id, and make the window in `[...]` as long as the probe, at least one minute.

| Figure | Query |
|---|---|
| KV cache use, highest (0 to 1) | `max_over_time(onprem_ai_inference_service_replica_engine_kv_cache_utilization{inference_service_replica_id="<id>"}[5m])` |
| KV cache size in tokens | `onprem_ai_inference_service_replica_engine_kv_cache_capacity_tokens{inference_service_replica_id="<id>"}` |
| Requests computed at once, highest | `max_over_time(onprem_ai_inference_service_replica_engine_requests_running{inference_service_replica_id="<id>"}[5m])` |
| Requests waiting in the engine, highest | `max_over_time(onprem_ai_inference_service_replica_engine_requests_waiting{inference_service_replica_id="<id>"}[5m])` |
| Preemptions in the window | `increase_pure(onprem_ai_inference_service_replica_engine_preemptions_total{inference_service_replica_id="<id>"}[5m])` |
| Speculative acceptance rate (0 to 1) | `increase_pure(onprem_ai_inference_service_replica_engine_accepted_draft_tokens_total{inference_service_replica_id="<id>"}[5m]) / increase_pure(onprem_ai_inference_service_replica_engine_draft_tokens_total{inference_service_replica_id="<id>"}[5m])` |
| Prefix cache hit rate (0 to 1) | `sum(increase_pure(onprem_ai_inference_service_replica_engine_prompt_tokens_total{inference_service_replica_id="<id>",prompt_token_source="cached"}[5m])) / sum(increase_pure(onprem_ai_inference_service_replica_engine_prompt_tokens_total{inference_service_replica_id="<id>"}[5m]))` |

- For the hit rate of a model over all its replicas, select `routing_model_id="<model>"` instead of the replica. Never average the replicas' rates: a replica with little work would count as much as a busy one.
- For the hit rate per API gateway key, divide `sum by (api_gateway_key_name) (increase_pure(onprem_ai_api_gateway_cached_input_tokens_total[1h]))` by the same sum of `onprem_ai_api_gateway_cache_reported_input_tokens_total`. It counts only answers that state their cached tokens, so the engine needs the second option below. SGLang 0.5.17 leaves out a count of 0, so with it this rate is too high; the rate per replica is exact.
- The figures need these engine options:

  | Engine | For all figures of this section | For cached tokens in each answer |
  |---|---|---|
  | vLLM | on by default; `--disable-log-stats` switches them off | `--enable-prompt-tokens-details` |
  | SGLang | `--enable-metrics` | `--enable-cache-report` |

- Waiting requests with a KV cache near 1 mean that memory limits the replica. Waiting requests with a KV cache far below 1 mean that the engine's limit on parallel requests does.
- Preemptions cost work twice: the engine drops a request's KV cache and computes it again. More than a few in a probe mean that the KV cache is too small for the load.
- A figure without an answer is one the engine does not state. SGLang states no count of drafted tokens; the benchmark's `draft_acceptance_unavailable_reason` says the same.

## Engine options

The options most rounds change, in the two engines most profiles use. The research decides their order for one model.

| Order | vLLM | SGLang | What it changes |
|---|---|---|---|
| 1 | the engine booking (`runtime.engine_memory_booking_bytes_per_device` in `ai-deploy.yaml`) | `--mem-fraction-static` | how much GPU memory the engine takes; more leaves more room for the KV cache, too much fails at start or under load. For vLLM the deploy writes `--gpu-memory-utilization` from the engine booking, so change the booking, not the flag; keep the hardware booking above it by the overshoot measured under load ([measuring GPU memory](measuring-gpu-memory.md)) |
| 2 | `--max-model-len` | `--context-length` | the longest request; a shorter limit leaves room for more requests at once |
| 3 | `--kv-cache-dtype fp8` | `--kv-cache-dtype fp8_e4m3` | the KV cache's precision; FP8 by default ([Adding a new model](./adding-a-new-model.md), "Research"), it holds about twice the tokens |
| 4 | `--max-num-seqs` | `--max-running-requests` | how many requests run at once |
| 5 | `--max-num-batched-tokens` | `--chunked-prefill-size` | how many prompt tokens one step takes; higher helps time to first token, lower helps a steady token rate |
| 6 | speculative decoding (`--speculative-config`) | `--speculative-algorithm` | a draft model or the model's own extra heads guess tokens; on from the baseline when the model has it, and its length is tuned |

The engines' own guides explain every option: vLLM's [Optimization and Tuning](https://docs.vllm.ai/en/latest/configuration/optimization/) and [Engine Arguments](https://docs.vllm.ai/en/stable/configuration/engine_args/), and SGLang's [Hyperparameter Tuning](https://docs.sglang.io/docs/advanced_features/hyperparameter_tuning) and [Server Arguments](https://docs.sglang.io/docs/advanced_features/server_arguments).

The engine's log says what an option did. vLLM logs the KV cache size in tokens, and warns when it preempts requests for lack of KV cache. SGLang logs `max_total_num_tokens` and `available_gpu_mem` before it is ready: 5 to 8 GB left is a good value.

## Finish

1. Commit the chosen settings, redeploy them and run the full benchmark on exactly them ([Measuring model performance](./measuring-model-performance.md)), reading the replica's GPU memory every half minute ([Measuring GPU memory](./measuring-gpu-memory.md)). Before it, set the containers' CPU and memory reservations and limits from the last probe's highest level, and after it read the CPU and host memory of the start-up and the benchmark from the metrics store and check them against the limits ([Measuring CPU and host memory](./measuring-cpu-and-host-memory.md)); a limit is never left as a guess. Commit the run's benchmark file, and add `journal` naming the session's entry. The numbers belong to the compose file they are committed with, so measure the final settings, never an earlier round.
2. Set the model name back to the published one, in `ai-deploy.yaml` and in `compose.yaml`.
3. Undeploy the test service.
4. Publish the draft. The operator then redeploys the production service to run the new options.
5. When the profile came from a catalog that follows an upstream, propose the result there as a pull request ([Catalogs](./catalogs.md), "Propose a profile to an upstream repository"). Until it is merged, only your own catalog holds the faster settings.

Each committed setting is a revision of the profile. To compare or go back, deploy or move a model to any earlier revision ([Catalogs](./catalogs.md), "The revisions of a profile"). Keep one profile per model and GPU setup; never copy it to try a variant.

## The journal

Each tuning session is one file in the profile's `journal/` directory, named with its date (`2026-11-08-kv-cache-sweep.md`). Write the GPU model and count, the engine and its image, the precision of the weights, the KV cache and any drafter with the reason for each that is not FP8, how the probe measured, every round (option, value, result, what you saw), the measured CPU and host memory of every container with the reservations, limits and `host_bytes` set from them ([Measuring CPU and host memory](./measuring-cpu-and-host-memory.md), "The journal"), and what to try next. Failed rounds belong in it: they explain why a setting is what it is.
