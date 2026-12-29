---
title: Private fine-tuned models
order: 24
description: Serve a model you fine-tuned, a LoRA adapter or merged weights, from a private Hugging Face repository: the repository and its versions, a token that reads only that repository, the deploy profile that loads the adapter, and how to roll out the next version without a gap.
---

A model you fine-tuned stays private: its weights live in a private Hugging Face repository,
the control plane reads them with a token that can read nothing else, and a deploy profile in
a catalog of your own pins the exact version each deploy runs. Nothing of it goes into a
container image, so every inference node can deploy it, and a new version is a new pinned
commit.

This guide covers a LoRA adapter on a base model, the common case. Merged weights (the adapter
folded into the base, saved as a full model) work the same way with one weights entry instead of
two: put the merged model where this guide puts the adapter, and serve it as an ordinary model.

## What you need

- **The adapter's files** as the training wrote them: `adapter_config.json` and
  `adapter_model.safetensors`, and the chat template or tokenizer files when training changed
  them. Only `.safetensors` weights: a `.bin` or `.pt` file runs code when it is loaded.
- **Its base model** as a deploy profile that runs on your GPUs, from a catalog or one you added
  ([Adding a new model](./adding-a-new-model.md)). `adapter_config.json` names the base it was
  trained on (`base_model_name_or_path`). A quantized copy of that base works when the engine
  applies the LoRA to it; check the answers after the first start.
- **An engine that loads a LoRA at start-up.** vLLM does, with `--enable-lora`. The adapter's
  `target_modules` must be layers the engine can apply a LoRA to for that model's
  architecture: the engine refuses the adapter at start-up, or ignores a module, when it cannot.
- **A Hugging Face organization or account** to hold the private repository, and on the control
  plane the Administrator role to store the token.

## 1. One private repository, every version a commit

Create one private model repository for the adapter, under your organization:
`<organization>/<model>-<purpose>-lora`. Keep the version out of its name: each version you
upload is a commit of the same repository, and the profile pins the commit it runs.

- Create the repository on huggingface.co (**New model**, owner your organization, **Private**),
  or with `hf repo create <organization>/<name> --private`.
- Upload with a token that may write to it: `hf upload <organization>/<name> <folder>`. One
  folder, the adapter's files at its root.
- Tag each upload with a name people read, such as the training date:
  `hf repo tag create <organization>/<name> v20261228`. A tag is a label for people only: a
  profile pins the commit hash, because a tag can be moved.

The upload's commit hash is on the repository's **Files and versions** page, or in the answer of
`hf upload`. That 40-character hash is what the profile pins.

## 2. A token that reads only this repository

The control plane holds one Hugging Face token and gives it to every inference node, which uses
it for every download from Hugging Face. Make it a fine-grained token that can read this
repository and nothing else private:

1. On huggingface.co open **Settings → Access Tokens → Create new token**, type
   **Fine-grained**.
2. Under **Repositories permissions** select the repository, with **Read access to contents of
   selected repos** only. Leave every other permission off.
3. When a profile on this control plane downloads a public gated model (one whose terms you
   accepted on huggingface.co), also check **Read access to contents of all public gated repos
   you can access**. Without it, such downloads are refused as soon as the token is stored.
   Public repositories that are not gated download with any token.

A link fills in the form; you only review it and press **Create token**:

```
https://huggingface.co/settings/tokens/new?tokenType=fineGrained&displayName=control-plane-read&repos=model:<organization>/<name>&repoPermissions=repo.content.read
```

Add `&canReadGatedRepos=true` for step 3. The repository must exist before you open the link:
a repository the form cannot find is left out without a warning.

Things to know about the token:

- **It belongs to the account that made it.** When that account loses access to the
  organization, every download that needs the token stops. A separate account for the
  machines, a member of the organization, avoids that.
- **Organizations on Team and Enterprise plans can hold a new token for approval**, refuse read
  and write tokens, or require tokens scoped to repositories. A token made by an administrator
  of the organization is approved at once. A token waiting for approval is refused (`403`).
- **To add the next adapter repository**, edit the token and select that repository too.

Store it under **Configuration → Providers**: **Access token…** in the Hugging Face row
([Catalogs](./catalogs.md), "Model downloads, the license key and signatures"). The token is
stored encrypted and never shown again. Store it in the browser yourself: never give the token
to an agent or paste it into a chat.

## 3. The deploy profile

Write the profile in a catalog of your own, starting from the base model's profile
([Adding a new model](./adding-a-new-model.md), [Catalogs](./catalogs.md)). It adds a second
weights entry, the adapter, and loads it with the engine's LoRA options. The official catalog's
profile `nvidia-rtx-pro-6000-blackwell/qwen38-27b-nvfp4-pi-adapted` does this with a public
adapter; a private one differs only in the repository and the token.

`ai-deploy.yaml`: the base stays `main`, the adapter gets its own role, pinned to the commit of
its upload, with its files listed:

```yaml
api:
  # The LoRA module's name: a request for this model runs with the adapter.
  routing_model_id: <model>-<purpose>

model:
  weights:
    main:
      provider: huggingface
      repository: <base organization>/<base model>
      revision: <40-character commit of the base>
      files: [...]
    adapter:
      provider: huggingface
      repository: <organization>/<name>
      revision: <40-character commit of this adapter's upload>
      files:
      - adapter_config.json
      - adapter_model.safetensors
```

`compose.yaml`: each role is a volume, mounted read-only, and the engine names the LoRA module
as the model clients call. With vLLM:

```yaml
services:
  inference:
    command:
      - |-
        exec vllm serve /models/model \
          --served-model-name <model>-<purpose>-base \
          --enable-lora \
          --max-loras 1 \
          --max-lora-rank <the adapter's r, or more> \
          --lora-modules <model>-<purpose>=/models/adapter \
          ...
    volumes:
      - model:/models/model:ro
      - adapter:/models/adapter:ro

volumes:
  model:
    x-ai-deploy:
      weights: main
  adapter:
    x-ai-deploy:
      weights: adapter
```

- The LoRA module's name is the profile's `routing_model_id`: requests for that name run with
  the adapter. The base alone answers under `--served-model-name`, which the API gateway does not
  route.
- `--max-lora-rank` is at least the adapter's `r` from `adapter_config.json`. A smaller value
  stops the engine at start-up.
- When training used another chat template, pass the adapter's file:
  `--chat-template /models/adapter/chat_template.jinja`, and list it in the adapter's `files`.
- The image stays the engine's published image, pinned by digest. An image with the adapter
  built in runs only on the machine that built it, unless you publish it, and publishing it
  publishes the adapter.

Check the profile (**Check** on the profile page; `model_catalog_read`, operation
`deploy_profiles_check`), commit it, and deploy it. Then check its answers
([Capability tests](./capability-tests.md)) and compare them with the base: an adapter that loaded
but changed nothing points to target modules the engine skipped. Measure the profile as any
other ([Measuring GPU memory](./measuring-gpu-memory.md),
[Measuring CPU and host memory](./measuring-cpu-and-host-memory.md)): an adapter adds little
memory, but the LoRA options change what the engine reserves.

## 4. The next version

1. Upload the new adapter to the same repository and tag it. The token needs no change.
2. In the profile, set the adapter's `revision` to the new commit. Change nothing else, so a
   change in the answers comes from the adapter alone. Check and commit the profile.
3. Download it before you deploy (`inference_nodes_model_artifacts_change`, operation
   `request_download`); the **Downloads** page shows its progress. The new version is downloaded
   beside the old one, and the running model is not touched. A deploy downloads what is missing
   too, but then the model waits for the download.
4. Roll it out without a gap: deploy the new revision as a second service beside the running one.
   Both serve the same model name, and the API gateway sends requests to both. Once the new one
   serves and its answers are right, undeploy the old one. **Redeploy** also works, but it stops
   every replica before the new ones load, and the model answers nothing until then
   ([Deploying models](./deploying-models.md)).
5. Remove the old version's weights from the node when nothing uses them any more
   (**Downloads**, or `inference_nodes_model_artifacts_change`, operation
   `deploy_profiles_remove`).

To go back, pin the previous commit again and deploy it the same way: every version stays in the
repository.

## When it does not work

| What you see | What it means | What to do |
|---|---|---|
| The download stops with `401`, `403` or "repository not found" | Hugging Face refused the token for this repository: no token stored, the repository not selected in it, or the organization has not approved it | Check the token's repositories and approval on huggingface.co, store it again, then retry the download under **Downloads** |
| Downloads of other models fail since the token was stored | The token cannot read public gated repositories | Edit the token: **Read access to contents of all public gated repos you can access** |
| The download refuses the revision | The profile pins a tag or a branch, or a commit of another repository | Pin the 40-character commit of the upload |
| The engine stops at start-up naming the LoRA rank | `--max-lora-rank` is below the adapter's `r` | Raise it to the adapter's `r` |
| The engine stops at start-up naming a module of the adapter | The engine cannot apply a LoRA to that layer of this architecture | Use an engine version that supports it, or merge the adapter into the base and serve the merged model |
| The model answers like the base | The requests reach the base, or the adapter changed layers the engine skipped | Check that clients call the LoRA module's name, then compare the engine's start-up log with the adapter's `target_modules` |
