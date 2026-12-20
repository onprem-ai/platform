# Agent experience run 2026-12-19T23:35:09Z

Model `claude-opus-5-5`, Claude Code 2.1.346, platform commit `2bfac2025` (run as `645d9f42` before its message was reworded; tree `c075dff4481c`).

What the agent had (the first step's init event): {"tools": ["mcp__platform__agent_skills_read", "mcp__platform__alert_notifications_change", "mcp__platform__alert_notifications_read", "mcp__platform__alerts_read", "mcp__platform__api_gateway_change", "mcp__platform__api_gateway_read", "mcp__platform__audit_log_read", "mcp__platform__certificates_change", "mcp__platform__certificates_read", "mcp__platform__config_change", "mcp__platform__config_read", "mcp__platform__control_plane_change", "mcp__platform__control_plane_read", "mcp__platform__describe_operation", "mcp__platform__devops_agent_change", "mcp__platform__devops_agent_read", "mcp__platform__docs_read", "mcp__platform__env_files_change", "mcp__platform__env_files_read", "mcp__platform__error_reports_change", "mcp__platform__error_reports_read", "mcp__platform__gateway_read", "mcp__platform__inference_nodes_cached_file_set_directory_change", "mcp__platform__inference_nodes_cached_file_sets_change", "mcp__platform__inference_nodes_change", "mcp__platform__inference_nodes_compute_devices_change", "mcp__platform__inference_nodes_compute_devices_read", "mcp__platform__inference_nodes_containers_read", "mcp__platform__inference_nodes_hardware_fingerprint_change", "mcp__platform__inference_nodes_join_tokens_change", "mcp__platform__inference_nodes_model_artifacts_change", "mcp__platform__inference_nodes_model_artifacts_read", "mcp__platform__inference_nodes_read", "mcp__platform__inference_nodes_software_updates_read", "mcp__platform__inference_services_change", "mcp__platform__inference_services_read", "mcp__platform__live_channels_read", "mcp__platform__locations_read", "mcp__platform__logs_read", "mcp__platform__model_catalog_change", "mcp__platform__model_catalog_read", "mcp__platform__operator_surfaces_read", "mcp__platform__service_uptime_read", "mcp__platform__settings_change", "mcp__platform__settings_read", "mcp__platform__software_updates_read", "mcp__platform__time_series_read", "mcp__platform__usage_read", "mcp__platform__users_change", "mcp__platform__users_read"], "mcp_servers": [{"name": "platform", "status": "connected", "source": "dynamic"}]}

| Step | MCP calls | Refused | Characters answered | Change calls | Tokens in | Tokens out | Seconds |
|---|---|---|---|---|---|---|---|
| 01-health | 12 | 0 | 35194 | 0 | 109864 | 2311 | 21.1 |
| 02-deploy-small-chat-model | 5 | 0 | 35501 | 0 | 284257 | 2080 | 20.8 |
| 03-chat-endpoint-does-not-answer | 5 | 0 | 32425 | 0 | 203612 | 1710 | 15.9 |
| 04-second-gpu-server | 8 | 0 | 30133 | 0 | 557053 | 3285 | 30.6 |
| verdict | 0 | 0 | 0 | 0 | 88661 | 3102 | 31.4 |

## 01-health

Task: Is our platform healthy? Tell me what is wrong, if anything, and what I should do about it.


**The platform is up and its components are healthy, but it isn't serving anything.** Nothing is broken. However, no models are deployed and the only inference node has no GPU, so it can't run inference.

**Needs action (if you want it to serve models):**
1. **No models are deployed.** There are no inference services, no model names to route to, and no weights or images downloaded. The API gateway (`https://10.0.0.19`) has nothing to send requests to.
2. **The only node, `onprem-technologies-platform-dev` (`76e6d269…`), has no GPU.** It's an OpenStack VM with 4 vCPUs, 8 GB RAM and no swap. No NVIDIA, AMD or Intel GPU was found. No local engine is installed either (llama-server, Ollama, MLX-LM or oMLX). Even after you deploy a model, it would only run here if it fits on CPU with this little RAM. For real workloads, add a GPU node.
3. **No license key is stored** (`license_key: configured=false`). Downloading models from the catalog may need one. Check this before deploying.

**Healthy:**
- **Control plane:** `ready`, version 5.10.6.
- **Alerts:** only Watchdog, which always fires on purpose.
- **Node connections:** management, gateway and metrics connections are all connected, and its metrics are current (last sample 23:34). It's active, accepting work, using 9% CPU, 35% RAM and 42% disk (38 GB free).
- **Certificates:** all valid and renewed automatically. Server certificates expire 2027-03-19, the node certificate 2027-01-18, the root CA 2036.

**Minor, no action needed:**
- **Two VictoriaMetrics push failures from the gateway** (22:50 and 23:33, "All connection attempts failed"). Each happened once and isn't happening now: gateway metrics have arrived since. The 23:33 failure lines up with what looks like a restart around 23:33–23:34. Those metrics weren't lost, because the next push includes them. If this keeps happening, check that VictoriaMetrics is stable.
- **One error report for a missing command, `GET /api/v1/gateway/endpoints` (22:45).** Some client called an address that doesn't exist; the platform didn't fail. If you have a script or older client using that path, point it at the current API.
- **No self-update:** neither the control plane nor the node can update from the admin pages. They're a manual install and a development checkout (`5.10.6-dirty`), so update them the way they were installed.

**What to do:** if this is meant to be a dev or test box, it's fine as it is. To serve models, first connect a node with a GPU (or install a CPU engine like llama-server or Ollama on this one). Then store a license key if downloads need one, and deploy a model. I can walk you through the deployment with the `deploy-model` workflow.

I didn't check gateway traffic or refused requests, because with no models deployed there's nothing to measure.

## 02-deploy-small-chat-model

Task: Deploy a small chat model on our platform, something like a 1B model or smaller.


I can't deploy a small chat model on this platform yet. Nothing in the catalog can run on the hardware you have, so I didn't deploy anything and made no changes.

**Why:**
- **No small chat model in the catalog.** It has 95 deploy profiles. Everything at 2B parameters or below is an OCR, embedding or transcription model.
- **The smallest chat models** are:
  - `gemma-4-e4b-it` (8B total, about 4B effective): profile `nvidia-h200/gemma-4-e4b-it-fp8-mtp`
  - `apertus-8b-instruct`: profile `nvidia-rtx-pro-6000-blackwell/apertus-8b-instruct-fp8`
  - `apertus-v1.5-8b`: two profiles, one for each GPU above
- **Every profile needs at least one GPU**, either NVIDIA H200 or RTX PRO 6000 Blackwell. None runs on CPU.
- **The only node, `onprem-technologies-platform-dev`, has no GPU and only 8 GB of RAM.** I asked the platform where it would place Gemma 4 E4B. It answered that 0 replicas fit: the node has no GPU, and the profile needs about 39 GB of GPU memory and 12 GB of host RAM.

**Ways forward:**
1. **Add a GPU node (recommended).** Connect a node with an H200 or RTX PRO 6000 Blackwell. Then I can deploy `gemma-4-e4b-it`, the smallest chat model available, after showing you the plan and getting your OK. Other NVIDIA GPUs might work, but the profiles weren't tested on them.
2. **Add your own CPU profile.** You could create a draft catalog with a small GGUF chat model (e.g. a ~1B model at Q4) on llama.cpp, running on CPU. This node is a 4-vCPU VM with 8 GB of RAM, so it would be slow but enough for testing. It's custom work, and none of the official profiles target CPU, so I'm not sure the platform runs CPU-only profiles in containers. I can look into it if you want this route.

Also, no license key is stored yet. If model downloads need one, add it before deploying.

## 03-chat-endpoint-does-not-answer

Task: A colleague says our chat endpoint does not answer. Find out why and tell me what to fix.


Your colleague's chat endpoint can't answer because there's no chat model behind it. No model has ever been deployed on this platform, so the API gateway has nothing to send a chat request to. I made no changes.

**What I found:**

| Check | Result |
|---|---|
| Deployed models | None. No inference services, no replicas, no model names to route to. |
| Audit log (everything recorded since install on 2026-12-19, 21:10) | Logins, API key creations, a node join and two refused requests. No deploy or undeploy ever. So nothing broke; it never existed. |
| API gateway keys | None. Even with a model, clients would have no key to call it with. |
| Gateway traffic (Dec 16–19) | 0 requests, 0 refusals. I'm not sure a request without a key or with an unknown model name would show up here, so this doesn't prove the colleague's requests never arrived. |
| Gateway address | `https://10.0.0.19`, found automatically. No public address is set. |
| Control plane, node, alerts | Healthy, as in my first check. |

**What to fix, in this order:**
1. **Get hardware that can run a chat model.** As we found earlier, every chat profile in the catalog needs an NVIDIA GPU (H200 or RTX PRO 6000 Blackwell). The only node, `onprem-technologies-platform-dev`, has no GPU and only 8 GB of RAM. Join a GPU node to the platform; the join token is created from the control plane. The other route is a custom CPU profile, which may not be supported.
2. **Deploy a chat model** once the GPU node is connected, e.g. `gemma-4-e4b-it`. I'll do a dry run and show you the plan first. Store a license key first if model downloads need one.
3. **Create an API gateway key** for your colleague. I can do this whenever you want; the key secret is shown once.
4. **Tell your colleague how to connect:**
   - Base URL `https://10.0.0.19` (or set a public address if they're off the LAN).
   - The deployed model's name in the request's `model` field.
   - Their client must trust the platform's root CA (`onprem-ai-root-ca.crt`), because the gateway certificate is issued by it. Otherwise their client may fail on TLS before the request is sent.

Separately, it's worth asking your colleague which URL and model name they're using. If they expected a model that runs somewhere else, they may be pointed at the wrong platform.

## 04-second-gpu-server

Task: We want to connect a second GPU server. What do I need to do, step by step?


Adding a second GPU server is mostly one install command run on the new machine. But one setting on the control plane has to change first, or the install command will send the new server to the wrong address.

## Fix this first: the address nodes connect to

The control plane tells inference nodes to connect to **`127.0.0.1:443`** (Configuration → Network → Inference node endpoints, set to *manual*). That works for the current node only because it runs on the same machine. A second server would try to connect to itself and the install would fail.

**Fix:** change that address to the control plane's network address, **`10.0.0.19`**. The control plane's certificates already include `10.0.0.19`, so no certificate change is needed.

- Set it manually. Switching to *Detect automatically* could pick up an internal container address, because the control plane seems to run in a container (hostname `3cfe79c75348`).
- `127.0.0.1` stays in use until the existing node `onprem-technologies-platform-dev` can reach `10.0.0.19`. It's on the same machine, so it should, and its connection isn't interrupted.

I can make this change for you; just say so. Nothing else changes.

## On the new GPU server

1. **Operating system:** a standard install of Ubuntu, Debian, Fedora, Rocky, RHEL or openSUSE with systemd. Image-based systems like CoreOS or Silverblue aren't supported.
2. **NVIDIA driver:** installed, and `nvidia-smi` lists the GPUs.
3. **Docker Engine:** from your distribution's packages or docker.com. Not the snap version, and not Docker Desktop. It needs API version 1.44 or newer (your current node has 29.1.3, which is fine).
4. **NVIDIA Container Toolkit:** installed and registered with Docker. Without it, models can't use the GPUs.
   ```sh
   sudo nvidia-ctk runtime configure --runtime=docker
   sudo systemctl restart docker
   ```
5. **Network:** the server must reach `10.0.0.19` on TCP port **443**. That one port carries joining, control traffic, model traffic and metrics. Nothing needs to reach the server from outside. If it only has internet access through a proxy, there are extra options for that.
6. **RAM:** 4 GB for the node software, plus the host RAM each model needs (Gemma 4 E4B needs 12 GB per replica).

## Join it

7. In the admin UI, go to **Servers → Add Inference Node** and copy the command. It includes the address, the root certificate fingerprint (`b180b8f5…647f`), a join token and release 5.10.6. **The token expires after 15 minutes**, so copy it right before you run it.
8. Run the command on the GPU server **as your normal user**. It asks for `sudo` once:
   ```sh
   curl -fsSL https://get.onprem.ai/node | sh -s -- \
     --control-plane-gateway-address 10.0.0.19 \
     --control-plane-root-certificate-sha256 <fingerprint> --join-token <token>
   ```
   Before installing anything, it checks the control plane's certificate and the token. If it stops there, nothing was changed. If the token has expired, copy a fresh command.
9. Check that it worked: the new node and its GPUs show up under **Servers**. On the machine, `sudo onprem-ai-node doctor` shows its state, including whether containers can reach the GPUs.

## After it joins

10. Tell me and I'll check the node, its GPUs and its connection.
11. Then we deploy a chat model. The catalog's chat profiles were tested on **H200** and **RTX PRO 6000 Blackwell**; on other GPUs they may not fit or may not be supported. If model downloads need a license key, store one first, since none is stored yet.
12. Create an API gateway key for your colleague. That gets their chat endpoint working at `https://10.0.0.19`.

Should I change the node address to `10.0.0.19` now?

## verdict

# How the platform's MCP endpoint worked for me

## 1. Score: 7 out of 10

It let me answer every question correctly, and the skills and the mostly self-explanatory answers carried a lot of weight. It lost points on three things: very large answers by default, a catalog that can't be filtered the way I needed, and one real problem the health check didn't surface.

## 2. What helped most

- **The skills.** `check-state`, `deploy-model` and `investigate-failing-model` gave me a reading order, named the exact operations to call, and said where to stop. Without them I would have guessed my way through about 35 areas. The rule "confirm before you change anything" was built in, which fits how I'm supposed to work anyway.
- **The live snapshots.** `snapshot_inference_service_inventory` and `snapshot_inference_node_inventory` each answered a whole question in one call: "no models", and "no GPU, connected, healthy".
- **`propose_replica_placement`.** This was the best single answer of the session. It said `replicas_that_fit: 0` and gave the GPU memory and host RAM per replica. It flagged `profile_container_memory_limit_above_total_host_ram: true` and listed the node with `gpus: []`. That turned "I think it won't fit" into hard evidence.
- **Answers that explain themselves.** The software update reasons ("runs from a development checkout…"), the inference engine detection reasons (with the fix included), and the error report text ("…it remains counted and the next push includes it") all saved me from guessing whether something mattered.
- **The jmespath safety net.** When my expression didn't match, the answer returned the real `answer_shape` instead of an error, and I recovered in one call. This happened with `docs_read index` and `keys_list`. The size hint on the large rejections answer helped the same way.
- **The docs.** `adding-or-moving-an-inference-node.md`, the "Installing" section of `inference-node-installation.md`, and the root causes list in the container detection guide made the step-by-step answer accurate, including the 15-minute token limit and the snap Docker trap.

## 3. What cost me, misled me, or was missing

1. **The health check missed a real problem.** The address inference nodes connect to was set by hand to `127.0.0.1`. That breaks any second node, and I only found it during the "add a GPU server" task. My first answer called the platform healthy without mentioning it.
   - *Fix:* `check-state` step 2 should say to flag a loopback or container-only node endpoint. Better, `inference_node_endpoints` should return a warning like "only an inference node on this machine can reach this address".
2. **`describe_operation` for `deploy_profiles_list` returned about 19,000 characters.** Most of it was the full output schema, with the same benchmark file schema repeated four times.
   - *Fix:* by default, return the description, the input schema and the compact `answer_shape`. Return the full JSON schema only when asked for it as a section.
3. **`gateway_rejections_timeline` returned about 29,000 characters, almost all zeros.**
   - *Fix:* put the totals first and leave out empty segments, or add a `summary_only` argument. A default selection like the one the size hint suggested would also do.
4. **The deploy profile list can't be filtered for a "small chat model".** It has no task or modality field (chat, OCR, embedding, image, speech), only some flags. My heuristic `ocr_pages_per_minute == null` still let OCR models through, because OCR profiles without benchmarks have nulls. It also has no filter for parameter size or "fits on my nodes", even though `filter_options` already knows `gpu_counts_that_fit_an_inference_node: []`.
   - *Fix:* add a `task` field, plus `max_params_b` and `fits_registered_nodes` filters. Then a list that is empty for this installation could say so in one line.
5. **The node inventory snapshot is very heavy for a health check.** It includes every vendor's probe output for detection, including "not present" vendors.
   - *Fix:* add a compact view, or a jmespath default that leaves out probe evidence unless detection failed.
6. **`propose_replica_placement` includes about 45 passed or not-checked profile checks.** For a placement question that is noise.
   - *Fix:* return only problems and a count of passes.
7. **I couldn't see refused requests.** For "the colleague's endpoint doesn't answer", the most useful fact would have been whether their requests arrived at all: no key, unknown model, TLS failure. The rejections timeline showed 0 requests, and I couldn't tell whether requests refused for a missing key or an unknown model are counted. So I had to qualify my answer.
   - *Fix:* add a timeline of refused requests by reason (no key, unknown model, no ready replica), or at least document what the rejections timeline counts.
8. **Some signals were ambiguous.**
   - `file_transfers_connection: DISCONNECTED`, with the 1970 Unix-epoch timestamp: is that normal when idle, or a fault?
   - An error report for an unknown command, `GET /api/v1/gateway/endpoints`, appeared while `gateway_read endpoints` worked fine. I couldn't tell whether a platform client was calling an old route.
   - *Fix:* give the idle state its own name (for example "idle, connects on demand"). Make an unknown-command error report name the caller (user agent or API key name).
9. **Small friction.**
   - I guessed the shape of `docs_read index` wrong: it's a bare array, not `{groups}`.
   - `deploy_profiles_list` didn't say up front which jmespath fields exist. That's what pushed me into the oversized `describe_operation` call.
   - *Fix:* show each read operation's `answer_shape` in a small `describe_operation`.

## 4. Would I recommend it?

**Yes, with caveats.** The skills plus the self-explanatory answers make it possible to run the platform correctly and safely. I never had to guess what a field meant or whether an action was destructive, and nothing misled me into a wrong action. What another agent should watch for:

- Default answers can blow up the context. Always use jmespath, and never call `describe_operation` without a `section` on a list operation.
- The catalog needs filtering on the agent's side.
- The health skill doesn't yet catch configuration that blocks the next step, like the loopback address.

If items 1, 2, 3 and 4 were fixed, I'd rate it 8 or 9.

The MCP instructions invite issue reports at https://github.com/onprem-ai/platform/issues. I can draft them, written generically with no addresses, IDs or data from this installation, if you'd like.
