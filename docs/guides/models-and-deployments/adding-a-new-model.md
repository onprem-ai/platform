---
title: Adding a new model
order: 18
description: Bring a model that no catalog holds yet into a catalog, from the research and a draft to work in, through a copy of the closest profile, the first start and the answer checks, to the measured profile and its pull request.
---

A model is deployed from a deploy profile in a catalog ([Catalogs](./catalogs.md)). To add a model, you write its profile in a draft of a catalog of your own, start it on the GPUs it is meant for, check its answers, measure it, and publish it. The steps below are in that order. Every step names the page in the browser and the call over the API or MCP.

**Agent skill:** `optimize-model` (the steps for an agent, in order). Installed version: `agent_skills_read`, operation `get`, `name` `optimize-model` (`POST /api/v1/agent-skills/get`). Source: [agent-skills/optimize-model/SKILL.md](https://github.com/onprem-ai/platform/blob/main/planes/control/backend/agent-skills/optimize-model/SKILL.md).

## Before you start

- **You change catalogs.** The steps need the `model-catalog:write` permission, which an Administrator holds. An API key needs that scope named: the default scope leaves it out.
- **API access.** An agent or a program needs a control plane API key, and an API gateway key to send the model test requests: [Automation via APIs and CLI](../automation/apis-and-cli.md), "API access for an agent".
- **Use the GPUs the model is meant for.** A profile is qualified on one GPU product and count. A start on another GPU model, or another number of GPUs, says nothing about it.
- **Agree on the plan with the operator first**: the model and its checkpoint, the GPUs, the goal (one user, many users, long context, or a balance) and the time budget. The first start downloads the weights and the image, and every later change redeploys the test service.

## Research

Most of the result is decided by reading, before any GPU time.

- **The checkpoint.** Read the model card and `config.json`: dense or mixture of experts, the active parameters, the attention (full, sliding window, linear, Mamba), the KV heads, the native context, the weight precision. Estimate the KV cache bytes per token (layers that keep the whole context x 2 x KV heads x head size x bytes per value): it tells you early whether memory, context or compute is the limit. Prefer the publisher's own checkpoint, then a well-known quantizer, then a community build only after checking its downloads, age and quantization config. Diff a repackaged checkpoint's chat template, generation config and tokenizer files against the publisher's, and write down where they differ. The first start uses the checkpoint as it is shipped; the publisher's file is tried later, as a change of its own ("The first start", step 5). Pin the weights by revision and the image by digest.
- **Precision: FP8 by default.** The weights, the KV cache and any drafter are FP8 (on NVIDIA Hopper), or a smaller format where the publisher or the engine recommends one for the GPU (NVFP4 on Blackwell). Without a trusted FP8 checkpoint, the engine can quantize the official 16-bit weights at load time (vLLM `--quantization fp8_per_block`). Quantize a drafter as well where the engine can (vLLM's `quantization` in `--speculative-config`, SGLang `--speculative-draft-model-quantization fp8`); it is read on every draft step. A checkpoint without calibrated KV scales runs with scale 1.0: check the answers, and do not stay at 16-bit for it. 16-bit is used only for a specific reason: an explicit recommendation against FP8 for this model by its publisher or the engine (model card, serving recipe, issue), or a quality loss the answer checks measured. Write the precision of all three into the journal, and each reason for 16-bit with a link to its source.
- **The baseline is a verified recipe, unchanged.** Start from the publisher's or the engine's verified recipe for this GPU: its engine command, with no option added or changed. This also applies to the KV cache: the engine chooses the KV cache's type from the checkpoint and the GPU, and the type it chooses is not always the model's 16-bit type. Read the type it chose from the start-up log ("The first start", step 3), and write it into the journal. Change the KV cache's type (`--kv-cache-dtype`) only as a round of its own, after the first start works, with the answer checks ([Optimizing model deployments](./optimizing-model-deployments.md), "One round"): an engine can refuse a type that you name, also the type it chose itself. While the command names no type, the profile check gives the hint `engine.kv-cache-dtype`. Clear it with a round that names the type the log shows. If the engine does not start with the type named, leave the option out and write the reason in the journal.
- **Speculative decoding.** Look, in this order, for built-in prediction heads (MTP, "nextn" layers: `num_nextn_predict_layers` or `mtp_*` in `config.json`, their tensors in the weight index), a drafter from the publisher (DFlash, EAGLE, an "assistant" or "draft" repository), a drafter from a trusted source, and a model-free method of the engine (n-gram, suffix matching). If one exists, deploy the baseline with it on, as the publisher recommends it. It is usually the largest gain for one user.
- **The engine.** Which engines support the architecture natively, and since which version: the engine's model registry and recipes, the publisher's own image or plugin. Confirm the support inside the exact image you pin. Use the reasoning and tool-call parsers the publisher names. Note a nightly image and the release that will replace it.
- **Missing pieces are built, not skipped.** When the best setting needs something the image lacks (a package, a plugin), build an image with it rather than take a weaker setting.

## A catalog and a draft to work in

A catalog that follows an upstream repository, such as the official catalog, takes no changes on the control plane. You work in a draft of a catalog without an upstream ([Catalogs](./catalogs.md), "Try changes in a draft"): everyone else keeps deploying what the catalogs hold while you work.

1. **Find a catalog without an upstream.** Under **Configuration → Catalogs**, it is a catalog with no repository address. Over the API or MCP: `GET /api/v1/model-catalog/catalogs/list` (`model_catalog_read`, operation `catalogs_list`); it is an entry whose `source_location` and `draft_of_model_catalog_id` are both null.
2. **Add one when there is none.** Choose **Add catalog** and leave the repository address empty. Over the API or MCP: `POST /api/v1/model-catalog/catalogs/add` (`model_catalog_change`, operation `catalogs_add`) with a `name` and no `source_location`. The answer names its `model_catalog_id`.
3. **Start a draft.** On the catalog's page, under **Drafts**. Over the API or MCP: `POST /api/v1/model-catalog/catalogs/drafts/create` (`model_catalog_change`, operation `catalogs_drafts_create`) with the catalog's `model_catalog_id` and a `draft_name`. The draft is listed as a catalog of its own: use the draft's `model_catalog_id` in every call from here on.

A catalog nothing was committed to yet has no drafts: the draft is refused with that reason. Do not copy the template into the catalog itself to get a first commit: the catalog would list an unchanged copy of another model as its own. Commit a file that is not a profile first, then start the draft:

1. Commit a `README.md` to the new catalog: `POST /api/v1/model-catalog/catalogs/files/commit` (`model_catalog_change`, operation `catalogs_files_commit`) with the catalog's `model_catalog_id`, `base_model_catalog_revision_id` set to `null` (the first commit of a catalog), one entry in `write_files` (the path `README.md`, with a line that says what the catalog is for) and a `message`. The catalog then holds one commit and no profile, so it lists no model.
2. Start the draft (step 3 above), and copy the template into the draft (the next section).

## Start from the closest profile

Do not write a profile from an empty file. Copy the closest existing one and change it.

1. **Choose the template.** List the profiles of every catalog on the **Models** page, or with `GET /api/v1/model-catalog/deploy-profiles/list` (`model_catalog_read`, operation `deploy_profiles_list`). The closest profile runs the same engine, a model of the same family or architecture, on the same GPU product and count. Read its `compose.yaml`, its `ai-deploy.yaml` and its `journal/`: the journal says why its settings are what they are.
2. **Copy it into the draft.** In the browser: **Duplicate** in the model page's menu. Over the API or MCP: `POST /api/v1/model-catalog/catalogs/files/duplicate-deploy-profile` (`model_catalog_change`, operation `catalogs_files_duplicate_deploy_profile`) with the template's `model_catalog_id` and `deploy_profile_path`, the draft's id as `target_model_catalog_id`, the draft's current revision as `target_base_model_catalog_revision_id` (`catalogs_files_list` answers it), and a `target_directory` that does not exist yet, below the directory of its GPU product. The copy is one commit, and a new profile.

When no profile is close, write the files from the format's specification: [the deploy profile format](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md), with examples for each section of `ai-deploy.yaml` beside it.

## Make it the new model's profile

Change the copy's files in the browser (open the model's page and edit them), or with `POST /api/v1/model-catalog/catalogs/files/commit` (`model_catalog_change`, operation `catalogs_files_commit`): one commit sets files with `write_files` and removes files or directories with `delete_paths`. The format's specification says what every field means.

- **Remove what belongs to the template's model**: its `journal/` entries, its `benchmarks/` files and the measured memory values in `ai-deploy.yaml`. A model's page shows the newest benchmark file of its profile, so a copied file would show another model's speed. The profile check hints that the measurement is missing until you write your own.
- **`ai-deploy.yaml`**: the name, subtitle and description people see; the model's facts (release date, parameters, license, capabilities, context length); the weights, pinned by revision with the list of their files; the hardware the profile is qualified on; `api.routing_model_id`, a model name no running service uses.
- **`compose.yaml`**: the image, pinned by digest; the engine's command from the research, with the publisher's parsers; the served model name, the same as `api.routing_model_id`.
- **The files beside them**: the model's logo under `assets/`, the license texts under `licenses/`, and a `README.md` that names the sources of what the profile states.

Then read the profile check: **Check results** in the model's menu, or `POST /api/v1/model-catalog/deploy-profiles/check` (`model_catalog_read`, operation `deploy_profiles_check`). Each finding names the file, the line and what to change ([Catalogs](./catalogs.md), "What the control plane checks in a profile"). Before the first start, correct each error and each warning, or review it and write in the journal why it stays. Some warnings cannot be corrected, only reviewed: for example a checkpoint whose engine needs the Python files that the checkpoint ships. A hint is a suggestion: read it, and decide.

## The first start

1. See what the deploy would run: deploy the profile from the draft with `dry_run` set to `true` (`inference_services_change`, operation `deploy`). Nothing is deployed, booked or downloaded.
2. Deploy it as a test service on the agreed GPUs, and wait until its replica is ready ([Deploying models](./deploying-models.md)). The first deploy downloads the weights and the image. While the replica downloads, the inference node's transfers show the progress of each download: `GET /api/v1/inference-nodes/model-artifacts/list` (`inference_nodes_model_artifacts_read`, operation `list`), with the node's `inference_node_id`, answers `transfers_by_id`, with the completed and total bytes, the bytes per second and the seconds left for each transfer. In the browser: the **Downloads** page.
3. Read the start-up log ([Model logs](./model-logs.md), "Searching a log over the API or MCP"): `logs_read`, operation `list`, with the replica's `inference_service_replica_id` names it, and operation `read` searches it with `pattern` and `tail_lines`. The log of a start is readable when the start has finished, with the replica ready or failed. Read the memory the weights took, the KV cache's type and its size in tokens, the kernels and backends chosen, and every warning.
4. A new model often does not start at the first try. Read the replica's log, write down why in the journal, change one thing in the draft, commit, and redeploy (`inference_services_change`, operation `redeploy`).
5. When the first start works with the checkpoint as it is shipped, try the publisher's chat template or tokenizer file where the research found a difference: one file per change, with the answer checks before and after. A profile carries such a file in its `container-files/` directory. The compose service mounts the directory with exactly `./container-files:<container path>:ro`, and the engine's own option names the file at that path (for a chat template, `--chat-template <container path>/<file>`). A file that no option of the engine names cannot be replaced this way: write the difference in the journal.

## Check the answers

A model that starts is not yet a model that answers correctly. Check through the path clients use, before any speed number, and again after every change that can change answers (precision, quantization, speculative settings that are not lossless):

- every reasoning mode the model offers, tool calls (parallel ones if the card claims them), an answer built from a tool result, every input type and every API the card lists;
- a fixed set of short questions with known answers in the model's languages and domain, each asked several times, compared with the baseline;
- a hidden fact at increasing context lengths up to the card's maximum.

Read the start-up log ([Model logs](./model-logs.md)): the memory the weights took, the KV cache's type and its size in tokens, the kernels and backends chosen, the time each phase took, and every warning; warnings often name the next lever.

## Measure it

A profile states what was measured, on exactly the `compose.yaml` it is committed with.

1. **Optimize it, when the plan asks for more than a working profile**: [Optimizing model deployments](./optimizing-model-deployments.md) changes one engine option per round and measures each with a short probe.
2. **Run the full benchmark once**, on the final settings, and commit its benchmark file: [Measuring model performance](./measuring-model-performance.md).
3. **Measure the GPU memory** while the benchmark runs, and write it into `ai-deploy.yaml`: [Measuring GPU memory](./measuring-gpu-memory.md).

## Finish

1. Write the journal entry of the bring-up in the profile's `journal/` directory, named with its date: the GPU model and count, the engine and its image, the precision of the weights, the KV cache and any drafter, every start that failed with its reason, and what to try next.
2. Read the profile check again: each error and each warning is corrected, or the journal says why it stays.
3. Undeploy the test service. Revoke the API gateway key that you made for the tests, and a control plane API key that an agent made for itself.
4. Publish the draft: **Publish** on the catalog's page, or `POST /api/v1/model-catalog/catalogs/drafts/publish` (`model_catalog_change`, operation `catalogs_drafts_publish`) with the draft's id as `draft_model_catalog_id`. The model is then in your catalog, for every deploy. Publishing is the operator's decision: an agent offers it, and runs it only when the operator says so.
5. To give the model to everyone who follows the upstream catalog, propose it there as a pull request ([Catalogs](./catalogs.md), "Propose a profile to an upstream repository").
