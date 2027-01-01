---
title: Adding a new model
order: 18
description: Bring a model that no catalog holds yet into a catalog, from the research and a draft to work in, through a copy of the closest profile, the first start and the answer checks, to the measured profile and its pull request.
---

A model is deployed from a deploy profile in a catalog ([Catalogs](./catalogs.md)). To add a model, you write its profile in a draft of a catalog of your own, start it on the GPUs it is meant for, check its answers, measure it, and publish it. The steps below are in that order. Every step names the page in the browser and the call over the API or MCP.

## Before you start

- **You change catalogs.** The steps need the `model-catalog:write` permission, which an Administrator holds. An API key needs that scope named: the default scope leaves it out.
- **Use the GPUs the model is meant for.** A profile is qualified on one GPU product and count. A start on another GPU model, or another number of GPUs, says nothing about it.
- **Agree on the plan with the operator first**: the model and its checkpoint, the GPUs, the goal (one user, many users, long context, or a balance) and the time budget. The first start downloads the weights and the image, and every later change redeploys the test service.

## Research

Most of the result is decided by reading, before any GPU time.

- **The checkpoint.** Read the model card and `config.json`: dense or mixture of experts, the active parameters, the attention (full, sliding window, linear, Mamba), the KV heads, the native context, the weight precision. Estimate the KV cache bytes per token (layers that keep the whole context x 2 x KV heads x head size x bytes per value): it tells you early whether memory, context or compute is the limit. Prefer the publisher's own checkpoint, then a well-known quantizer, then a community build only after checking its downloads, age and quantization config. Diff a repackaged checkpoint's chat template, generation config and tokenizer files against the publisher's, and take the publisher's where they differ. Pin the weights by revision and the image by digest.
- **Precision: FP8 by default.** The weights, the KV cache and any drafter are FP8 (on NVIDIA Hopper), or a smaller format where the publisher or the engine recommends one for the GPU (NVFP4 on Blackwell). Without a trusted FP8 checkpoint, the engine can quantize the official 16-bit weights at load time (vLLM `--quantization fp8_per_block`). Name the KV cache's type in the engine command (vLLM `--kv-cache-dtype fp8`, SGLang `--kv-cache-dtype fp8_e4m3`), and never write `auto` or leave the option out: the engine then chooses the type, its choice can change with the engine version, the model or the GPU, and the profile check gives the hint `engine.kv-cache-dtype`. Where 16-bit is right (see below), name that type too (`--kv-cache-dtype bfloat16`) with a comment naming the reason. Quantize a drafter as well where the engine can (vLLM's `quantization` in `--speculative-config`, SGLang `--speculative-draft-model-quantization fp8`); it is read on every draft step. A checkpoint without calibrated KV scales runs with scale 1.0: check the answers, and do not stay at 16-bit for it. 16-bit is used only for a specific reason: an explicit recommendation against FP8 for this model by its publisher or the engine (model card, serving recipe, issue), or a quality loss the answer checks measured. Write the precision of all three into the journal, and each reason for 16-bit with a link to its source.
- **Speculative decoding.** Look, in this order, for built-in prediction heads (MTP, "nextn" layers: `num_nextn_predict_layers` or `mtp_*` in `config.json`, their tensors in the weight index), a drafter from the publisher (DFlash, EAGLE, an "assistant" or "draft" repository), a drafter from a trusted source, and a model-free method of the engine (n-gram, suffix matching). If one exists, deploy the baseline with it on, as the publisher recommends it. It is usually the largest gain for one user.
- **The engine.** Which engines support the architecture natively, and since which version: the engine's model registry and recipes, the publisher's own image or plugin. Confirm the support inside the exact image you pin. Use the reasoning and tool-call parsers the publisher names. Note a nightly image and the release that will replace it.
- **Missing pieces are built, not skipped.** When the best setting needs something the image lacks (a package, a plugin), build an image with it rather than take a weaker setting, and never install it at start ([Where to store what](#where-to-store-what)).

## A catalog and a draft to work in

A catalog that follows an upstream repository, such as the official catalog, takes no changes on the control plane. You work in a draft of a catalog without an upstream ([Catalogs](./catalogs.md), "Try changes in a draft"): everyone else keeps deploying what the catalogs hold while you work.

1. **Find a catalog without an upstream.** Under **Configuration → Catalogs**, it is a catalog with no repository address. Over the API or MCP: `GET /api/v1/model-catalog/catalogs/list` (`model_catalog_read`, operation `catalogs_list`); it is an entry whose `source_location` and `draft_of_model_catalog_id` are both null.
2. **Add one when there is none.** Choose **Add catalog** and leave the repository address empty. Over the API or MCP: `POST /api/v1/model-catalog/catalogs/add` (`model_catalog_change`, operation `catalogs_add`) with a `name` and no `source_location`. The answer names its `model_catalog_id`.
3. **Start a draft.** On the catalog's page, under **Drafts**. Over the API or MCP: `POST /api/v1/model-catalog/catalogs/drafts/create` (`model_catalog_change`, operation `catalogs_drafts_create`) with the catalog's `model_catalog_id` and a `draft_name`. The draft is listed as a catalog of its own: use the draft's `model_catalog_id` in every call from here on.

A catalog nothing was committed to yet has no drafts: the draft is refused with that reason. Copy the first profile into the catalog itself (the next section), then start the draft. Nobody deploys from an empty catalog, so nothing is disturbed.

## Start from the closest profile

Do not write a profile from an empty file. Copy the closest existing one and change it.

1. **Choose the template.** List the profiles of every catalog on the **Models** page, or with `GET /api/v1/model-catalog/deploy-profiles/list` (`model_catalog_read`, operation `deploy_profiles_search`). The closest profile runs the same engine, a model of the same family or architecture, on the same GPU product and count. Read its `compose.yaml`, its `ai-deploy.yaml` and its `journal/`: the journal says why its settings are what they are.
2. **Copy it into the draft.** In the browser: **Duplicate** in the model page's menu. Over the API or MCP: `POST /api/v1/model-catalog/catalogs/files/duplicate-deploy-profile` (`model_catalog_change`, operation `catalogs_files_duplicate_deploy_profile`) with the template's `model_catalog_id` and `deploy_profile_path`, the draft's id as `target_model_catalog_id`, the draft's current revision as `target_base_model_catalog_revision_id` (`catalogs_files_list` answers it), and a `target_directory` that does not exist yet, below the directory of its GPU product. The copy is one commit, and a new profile.

When no profile is close, write the files from the format's specification: [the deploy profile format](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md), with examples for each section of `ai-deploy.yaml` beside it.

## Make it the new model's profile

Change the copy's files in the browser (open the model's page and edit them), or with `POST /api/v1/model-catalog/catalogs/files/commit` (`model_catalog_change`, operation `catalogs_files_commit`): one commit sets files with `write_files` and removes files or directories with `delete_paths`. Send a binary file, such as a logo, in `content_base64`; in the browser, choose it under **More actions → New file**. The format's specification says what every field means.

- **Remove what belongs to the template's model**: its `journal/` entries, its `benchmarks/` files and the measured memory values in `ai-deploy.yaml`. A model's page shows the newest benchmark file of its profile, so a copied file would show another model's speed. The profile check hints that the measurement is missing until you write your own.
- **`ai-deploy.yaml`**: the name, subtitle and description people see (written by [Writing profile texts](https://github.com/onprem-ai/deployment-catalog/blob/main/docs/writing-profile-texts.md)); the model's facts (release date, parameters, license, capabilities, context length); the weights, pinned by revision with the list of their files; the hardware the profile is qualified on; `api.routing_model_id`, a model name no running service uses.
- **Capabilities are what the Models page filters by.** Its Capability filter reads only what `ai-deploy.yaml` declares: `model.capabilities.input` and `output` (image or video in is Vision, audio in is Audio, image, video or audio out is Image Gen, Video Gen or Audio Gen), `tool_use`, `embedding`, `decisions`, `ocr` (a model made to read documents; format 1.2.0), and the standard endpoints the APIs declare (`POST /v1/audio/transcriptions`, `POST /v1/images/generations`, `POST /v1/rerank`). The name and the description place a model in no filter.
- **`compose.yaml`**: the image, pinned by digest, with all software in it: the command downloads and installs nothing; the engine's command from the research, with the publisher's parsers; the served model name, the same as `api.routing_model_id`.
- **The files beside them**: the model's logo under `assets/`, the license texts under `licenses/`, and a `README.md` in the form [Writing profile texts](https://github.com/onprem-ai/deployment-catalog/blob/main/docs/writing-profile-texts.md#the-readme) sets: its sections in its order, each fact with its source. Before the first start it has the title, the opening paragraph, "The model" and "License"; the sections that summarise measurements ("This profile", "Does it fit", "Speed", "Settings that differ from the recipe", "How we deployed it") are written once the profile is benchmarked.

Then read the profile check: **Check results** in the model's menu, or `POST /api/v1/model-catalog/deploy-profiles/check` (`model_catalog_read`, operation `deploy_profiles_check`). Correct every error and every warning before the first start; each finding names the file, the line and what to change ([Catalogs](./catalogs.md), "What the control plane checks in a profile").

## Where to store what

Nothing is downloaded when a model starts, without exception. A deployed model starts, and starts again, without access to any outside source: the platform must run air-gapped, and every start must run the same files. Everything a replica needs is stored before it starts, in one of three places:

| Place | What belongs there | When it is fetched |
|---|---|---|
| The deploy profile: its `container-files/` directory, mounted read-only | scripts, templates, patches and overlays of engine files, less than 3 MB together | when the catalog is pulled |
| The container image, pinned by digest | the engine, and what is larger: forks, packages, data | when the image is pulled |
| The cached file sets, pinned by revision | what is too large for an image: model weights, drafters, large data | when the files are downloaded |

The size decides between the first two:

- **Less than 3 MB together: put the files into `container-files/`.** They are quick to change from round to round, and nobody has to build an image.
- **3 MB or more: ask the operator.** Suggest an image when there is a registry you can push to. Without one, the files still go into `container-files/`.
- **The catalog's own rules come first.** A catalog can set a lower limit in its `AGENTS.md` or `README.md`; read them before you choose.
- **The control plane's limit is fixed**: at most 1 MiB for each file and 4 MiB together. It refuses a deploy above that, so larger files need an image.

What this means for a profile:

- **Outside sources are read in these three steps only.** The `entrypoint`, the `command` and every script they run fetch nothing: no `pip install`, `apt-get`, `git clone`, `curl`, `wget` or `urlopen` of an outside address, and no engine option or library that downloads a model, a tokenizer or code at start. Set `HF_HUB_OFFLINE: "1"` where the engine uses the Hugging Face libraries.
- **A pinned version or a checksum does not make a download at start acceptable.** It proves which file arrived, not that it arrives: one dropped connection, a firewall or a deleted repository stops the model, also at a restart months later.
- **When the files need an image and it cannot be built or pushed, stop and tell the operator what is missing** (a registry token, a machine to build on). Do not move the install into the start command, not as an interim step and not in an experimental profile. A profile that downloads at start is not published.

## An engine that needs io_uring or locked memory

A replica's container runs under the container engine's default permissions. They refuse the io_uring system calls and limit how much memory a container may lock, so an engine that reads its tables from disk with io_uring stops at its start. Two fields of the service in `compose.yaml` give its container both; they are Compose's own keys, so the profile also runs as written under plain Docker Compose:

```yaml
    security_opt:
      - seccomp=./container-files/seccomp-io-uring.json
    ulimits:
      memlock: -1
```

- **The filter file is a published one, copied unchanged** into the profile's `container-files/`, under any name: [the published seccomp filters](https://github.com/onprem-ai/deployment-catalog/tree/main/spec/seccomp). It is the container engine's default filter with the three io_uring calls allowed beside it. The platform compares the file byte for byte: a changed copy, any other filter and every other `security_opt` value (`seccomp=unconfined`, an apparmor or label option, a second entry) are refused, at the profile check, at the deploy, and again by the inference node.
- **Never type the file.** It has about 18,000 characters, and one changed character is refused. Start from a profile that has it: the copy of a profile's directory carries the file as it is (`model_catalog_change`, operation `catalogs_files_duplicate_deploy_profile`). Without such a profile, fetch the file from the address above and commit it unchanged.
- **`memlock: -1` sets no limit on locked memory**; a number of bytes sets one. No other `ulimits` entry is accepted.
- **The server must allow io_uring**: `kernel.io_uring_disabled` must be 0 there. Where it is not, the replica fails at its start, and its error names the setting and the fix ([Inference node installation](../installation/inference-node-installation.md), "What is on the machine").
- **The profile check names each field** in a hint of the rule `compose.container-permissions`, so whoever deploys the profile sees what its container gets. A hint changes nothing; a filter file the platform does not admit is an error there.
- **The inference node needs software that knows the two fields.** A deploy to an older one is refused with the next step: update the inference node's software, then deploy again.
- **Where SELinux confines the containers, the server needs one policy rule.** That is Podman on a Red Hat family system, and Docker started with `selinux-enabled`: SELinux refuses io_uring to a container whatever its seccomp filter. The replica fails at its start, and its error names the rule and the command with which the server's administrator loads it ([Inference node installation](../installation/inference-node-installation.md), "What is on the machine"). Docker without SELinux labels needs nothing.

## The first start

1. See what the deploy would run: deploy the profile from the draft with `dry_run` set to `true` (`inference_services_change`, operation `deploy`). Nothing is deployed, booked or downloaded. A profile that is in no catalog yet can be sent with the deploy instead ([Deploying models](./deploying-models.md), "Deploy a profile that is in no catalog").
2. Deploy it as a test service on the agreed GPUs, and wait until its replica is ready ([Deploying models](./deploying-models.md)). The first deploy downloads the weights and the image.
3. Read the start-up log ([Model logs](./model-logs.md)): the memory the weights took, the KV cache size in tokens, the kernels and backends chosen, and every warning.
4. A new model often does not start at the first try. Read the replica's log, write down why in the journal, change one thing in the draft, commit, and redeploy (`inference_services_change`, operation `redeploy`).

## Check the answers

A model that starts is not yet a model that answers correctly. A newly released model often has a defect in exactly what the capability tests check: its engine support, its parsers and its chat template are as new as the model. Check through the path clients use, before any speed number, and again after every change that can change answers (precision, quantization, speculative settings that are not lossless):

- the capability tests (`inference_services_change`, operation `capability_tests_run`), once per reasoning mode the model offers: tool calls under every `tool_choice`, parallel and streamed calls, an answer built from a tool result, pictures, text free of parser markup ([Capability tests](./capability-tests.md)). Write every failed case into the journal, and fix it before you measure: "When a case fails" in that guide says where to look;
- every other input type and every API the card lists, which the capability tests do not cover;
- a fixed set of short questions with known answers in the model's languages and domain, each asked several times, compared with the baseline;
- a hidden fact at increasing context lengths up to the card's maximum.

When one of these other checks finds a defect of the serving stack that the capability tests passed over, report it so the set gains a case: [Capability tests](./capability-tests.md), "When the set misses a defect".

Read the start-up log ([Model logs](./model-logs.md)): the memory the weights took, the KV cache size in tokens, the kernels and backends chosen, the time each phase took, and every warning; warnings often name the next lever.

## Measure it

A profile states what was measured, on exactly the `compose.yaml` it is committed with.

1. **Optimize it, when the plan asks for more than a working profile**: [Optimizing model deployments](./optimizing-model-deployments.md) changes one engine option per round and measures each with a short probe.
2. **Run the full benchmark once**, on the final settings, and commit its benchmark file: [Measuring model performance](./measuring-model-performance.md).
3. **Measure the GPU memory** while the benchmark runs, and write it into `ai-deploy.yaml`: [Measuring GPU memory](./measuring-gpu-memory.md).
4. **Measure the CPU and host memory** of the start-up and the benchmark from the metrics store, set the containers' reservations and limits and `hardware.memory.host_bytes` from them, and write the measurement in the journal: [Measuring CPU and host memory](./measuring-cpu-and-host-memory.md). The values copied from the closest profile are a guess until then.

## Finish

1. Write the journal entry of the bring-up in the profile's `journal/` directory, named with its date: the GPU model and count, the engine and its image, the precision of the weights, the KV cache and any drafter, the measured CPU and host memory with the limits set from them, every start that failed with its reason, and what to try next.
2. Read the profile check again: no error and no warning is left. Then read `compose.yaml` and every script it runs once more, and the start-up log: nothing is downloaded or installed at start. The profile check does not find this for you.
3. Undeploy the test service.
4. Publish the draft: **Publish** on the catalog's page, or `POST /api/v1/model-catalog/catalogs/drafts/publish` (`model_catalog_change`, operation `catalogs_drafts_publish`) with the draft's id as `draft_model_catalog_id`. The model is then in your catalog, for every deploy.
5. To give the model to everyone who follows the upstream catalog, propose it there as a pull request ([Catalogs](./catalogs.md), "Propose a profile to an upstream repository").
