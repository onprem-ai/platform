---
title: Private fine-tuned models
order: 24
description: Serve a LoRA adapter or merged weights you fine-tuned from a private Hugging Face repository: one repository with every version a commit, a token that reads only it, the deploy profile, and the next version without a gap.
---

Weights in a private Hugging Face repository, read with a token that reads nothing else; a
profile in a catalog of your own pins the commit. Never build the adapter into an image: such an
image runs only where it was built, and publishing it publishes the adapter.

Merged weights (adapter folded into the base): the same, as the profile's only weights entry.

## Needs

- Adapter files: `adapter_config.json`, `adapter_model.safetensors`, a changed chat template or
  tokenizer if training made one. Only `.safetensors`: `.bin`/`.pt` run code when loaded.
- A profile of the base model that runs on your GPUs ([Adding a new model](./adding-a-new-model.md)).
  Base = `base_model_name_or_path` in `adapter_config.json`; a quantized copy works if the engine
  applies the LoRA to it.
- Engine that loads a LoRA at start: vLLM `--enable-lora`. It must support the adapter's
  `target_modules` for that architecture.
- Hugging Face organization; Administrator role on the control plane to store the token.

## 1. Repository: one per adapter, every version a commit

- Private model repository `<organization>/<model>-<purpose>-lora`. No version in the name.
- Upload with a write token: `hf upload <organization>/<name> <folder>`, files at the root.
- Tag each upload for people: `hf repo tag create <organization>/<name> v20261228`.
- The profile pins the upload's 40-character commit (from `hf upload` or **Files and versions**).
  A tag or branch is refused: it can move.

## 2. Token: reads this repository only

The control plane holds one Hugging Face token; every inference node uses it for every Hugging
Face download.

- Fine-grained token, **Read access to contents of selected repos**, this repository only.
  Prefilled form (the repository must exist first, else it is left out silently):
  `https://huggingface.co/settings/tokens/new?tokenType=fineGrained&displayName=control-plane-read&repos=model:<organization>/<name>&repoPermissions=repo.content.read`
- A profile downloads a public gated model: add `&canReadGatedRepos=true`. Without it those
  downloads are refused once the token is stored.
- The token belongs to the account that made it; it stops working when that account leaves the
  organization. A machine account avoids that.
- Team and Enterprise organizations can hold new tokens for approval (refused with `403` until
  approved; tokens of the organization's administrators are approved at once), and can refuse
  read/write tokens.
- Next adapter repository: edit the token, select it too.

Store it under **Configuration → Providers**, **Access token…** in the Hugging Face row
([Catalogs](./catalogs.md)). Store it yourself in the browser. Never give a token to an agent or
paste it into a chat.

## 3. Profile

Start from the base model's profile in a catalog of your own. Example with a public adapter: the
official catalog's `nvidia-rtx-pro-6000-blackwell/qwen38-27b-nvfp4-pi-adapted`.

`ai-deploy.yaml`: the adapter is a weights role of its own; `routing_model_id` = the LoRA
module's name.

```yaml
api:
  routing_model_id: <model>-<purpose>
model:
  weights:
    main:
      provider: huggingface
      repository: <base organization>/<base model>
      revision: <commit>
      files: [...]
    adapter:
      provider: huggingface
      repository: <organization>/<name>
      revision: <commit of the upload>
      files: [adapter_config.json, adapter_model.safetensors]
```

`compose.yaml`: one volume per role, read-only; the engine's published image pinned by digest.

```yaml
services:
  inference:
    command:
      - |-
        exec vllm serve /models/model \
          --served-model-name <model>-<purpose>-base \
          --enable-lora --max-loras 1 \
          --max-lora-rank <adapter's r or more> \
          --lora-modules <model>-<purpose>=/models/adapter \
          ...
    volumes:
      - model:/models/model:ro
      - adapter:/models/adapter:ro
volumes:
  model:
    x-ai-deploy: {weights: main}
  adapter:
    x-ai-deploy: {weights: adapter}
```

- Requests for `routing_model_id` run with the adapter. The base answers under
  `--served-model-name`, not routed.
- `--max-lora-rank` below the adapter's `r`: the engine stops at start.
- Other chat template from training: `--chat-template /models/adapter/chat_template.jinja`, and
  list the file.

Check (`model_catalog_read`, operation `deploy_profiles_check`), commit, deploy. Then compare
answers with the base ([Capability tests](./capability-tests.md)): no difference = skipped
target modules, or clients call the base's name. Measure it as any profile
([Measuring GPU memory](./measuring-gpu-memory.md),
[Measuring CPU and host memory](./measuring-cpu-and-host-memory.md)).

The check does not read the repository: no token, a wrong commit or a missing file shows only when
the download fails.

## 4. Next version

1. Upload to the same repository, tag it. Token unchanged.
2. Profile: only the adapter's `revision` changes, so changed answers come from the adapter.
   Check, commit.
3. Download first: `inference_nodes_model_artifacts_change`, operation `request_download`;
   progress on **Downloads**. Lands beside the old version; the running model is untouched.
4. Switch. Usual case: every GPU the model fits on is in use. Ask the operator before you
   touch the running model: **Redeploy** on the new revision stops every replica before the new
   ones load, so the model is gone until they serve ([Deploying models](./deploying-models.md)).
   A GPU free, or a replica the operator lets you take: deploy the new revision there as a
   second service, same model name, test it, then undeploy the old service and set the new one
   to its replica count.
5. Test the new version: send the same request to an old and a new replica on their debug paths
   ([Requests to one service or replica](../inference-api/one-service-or-replica.md)); the
   model name `<name>-base` gives the base without the adapter. They need an API gateway key:
   create one with `store_secret_value`, so a lost secret can be revealed again, and revoke it
   after the test. Capability tests check the
   engine, not the adapter: they send the base's name.
6. Old adapter unused: remove only its row under **Downloads**
   (`POST /api/v1/inference-nodes/cached-file-sets/remove`; refused while a replica uses it).
   Not `deploy_profiles_remove`: it is for a whole profile, refused while the profile runs.

Back: deploy the profile's previous revision; nothing to re-pin ([Catalogs](./catalogs.md),
"The revisions of a profile"). One profile per adapter, every version a revision.

## When it does not work

| Seen | Meaning | Do |
|---|---|---|
| Download stops: `401`, `403`, repository not found | Token missing, repository not selected in it, or not approved | Fix the token on huggingface.co, store it again, retry under **Downloads** |
| Other models' downloads fail since the token was stored | Token cannot read public gated repositories | Edit token: **Read access to contents of all public gated repos you can access** |
| Engine stops at start, names the LoRA rank | `--max-lora-rank` below the adapter's `r` | Raise it |
| Engine stops at start, names an adapter module | Engine cannot apply a LoRA to that layer | Other engine version, or merge and serve the merged model |
| Answers like the base | Clients call the base's name, or the engine skipped modules | Check the model name; compare start log with `target_modules` |
