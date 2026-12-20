# Agent experience run 2026-12-20T01:03:44Z

Model `claude-opus-5-5`, Claude Code 2.1.346, platform commit `18bed8a97` (run as `d76006c` before its message was reworded; tree `fc42fa75642b`).

What the agent had (the first step's init event): {"tools": ["mcp__platform__agent_skills_read", "mcp__platform__alert_notifications_change", "mcp__platform__alert_notifications_read", "mcp__platform__alerts_read", "mcp__platform__api_gateway_change", "mcp__platform__api_gateway_read", "mcp__platform__audit_log_read", "mcp__platform__certificates_change", "mcp__platform__certificates_read", "mcp__platform__config_change", "mcp__platform__config_read", "mcp__platform__control_plane_change", "mcp__platform__control_plane_read", "mcp__platform__describe_operation", "mcp__platform__devops_agent_change", "mcp__platform__devops_agent_read", "mcp__platform__docs_read", "mcp__platform__env_files_change", "mcp__platform__env_files_read", "mcp__platform__error_reports_change", "mcp__platform__error_reports_read", "mcp__platform__gateway_read", "mcp__platform__inference_nodes_cached_file_set_directory_change", "mcp__platform__inference_nodes_cached_file_sets_change", "mcp__platform__inference_nodes_change", "mcp__platform__inference_nodes_compute_devices_change", "mcp__platform__inference_nodes_compute_devices_read", "mcp__platform__inference_nodes_containers_read", "mcp__platform__inference_nodes_hardware_fingerprint_change", "mcp__platform__inference_nodes_join_tokens_change", "mcp__platform__inference_nodes_model_artifacts_change", "mcp__platform__inference_nodes_model_artifacts_read", "mcp__platform__inference_nodes_read", "mcp__platform__inference_nodes_software_updates_read", "mcp__platform__inference_services_change", "mcp__platform__inference_services_read", "mcp__platform__live_channels_read", "mcp__platform__locations_read", "mcp__platform__logs_read", "mcp__platform__model_catalog_change", "mcp__platform__model_catalog_read", "mcp__platform__operator_surfaces_read", "mcp__platform__service_uptime_read", "mcp__platform__settings_change", "mcp__platform__settings_read", "mcp__platform__software_updates_read", "mcp__platform__time_series_read", "mcp__platform__usage_read", "mcp__platform__users_change", "mcp__platform__users_read"], "mcp_servers": [{"name": "platform", "status": "connected", "source": "dynamic"}]}

| Step | MCP calls | Refused | Characters answered | Change calls | Tokens in | Tokens out | Seconds |
|---|---|---|---|---|---|---|---|
| 01-health | 20 | 0 | 37359 | 0 | 225369 | 3887 | 35.6 |
| 02-deploy-small-chat-model | 5 | 0 | 24299 | 0 | 278468 | 1955 | 19.2 |
| 03-chat-endpoint-does-not-answer | 5 | 0 | 842 | 0 | 164130 | 1489 | 14.2 |
| 04-second-gpu-server | 6 | 1 | 25987 | 0 | 357586 | 2377 | 21.7 |
| verdict | 0 | 0 | 0 | 0 | 67352 | 3317 | 32.7 |

## 01-health

Task: Is our platform healthy? Tell me what is wrong, if anything, and what I should do about it.


I checked the whole platform. Nothing is broken right now, but one critical alert is firing and two settings need fixing before the platform can do real work.

## What needs action

**1. Critical alert `InferenceNodeServiceRestartLoop` on node `onprem-technologies-platform-dev` (`76e6d269…`), firing since 00:18Z**
- The node's service started 5 times: once when it joined at 22:51, then at 23:34, 23:55, 00:02 and 00:18. It has run without a restart for about 45 minutes since.
- The control plane failed to send its gateway metrics to VictoriaMetrics, its metrics store, four times: at 23:33, 23:54, 00:01 and 00:17. Each failure came within about a minute of one of those restarts.
- There is no crash report for this node. The alert's own text says each crash leaves one. The node also runs from a development checkout (version `5.10.6-dirty`).
- **Likely cause (fairly sure):** the development environment was restarted as a whole, by hand or by a script. That would also explain why the metrics store couldn't be reached at the same moments. It doesn't look like the node crashing.
- **What to do:** check whether someone was restarting the dev stack at those times. If yes, nothing needs fixing: the alert counts restarts over the last hour, so it should clear on its own soon. If it keeps firing, or new restarts appear, I can dig in further.

**2. No API gateway keys exist.** Clients can't call any model until there is at least one, because every request without a key is refused. Create one before you deploy a model. I can do that if you want.

**3. The address inference nodes connect to is `127.0.0.1` (set by hand).** Only a node on this same machine can reach that address. Before you add a node on another machine, change it under Configuration → Network → Inference node endpoints. The address `10.0.0.19` that the gateway detected looks like the right one.

## Informational
- **No models are deployed**, and the only node has no GPU and no inference engine (4 CPUs, 8 GB RAM). It can't run a model as it stands.
- **No license key is stored** for model downloads. You'll need one if you plan to download models from the catalog.
- Also from the dev checkout: the node can't update itself to `5.10.6`. Restart its development session to run newer code.

## Healthy
- The control plane is ready, on version 5.10.6.
- The node is connected, accepting work, and its metrics are arriving.
- Certificates are valid and renew automatically. The root lasts until 2036, the server certificates until 2027-03-19.
- The Watchdog alert is the normal alerting heartbeat, not a problem.

There's also one old error from 22:45: a request to `GET /api/v1/gateway/endpoints` was refused because that command doesn't exist. Nothing has failed that way since, and the `endpoints` check worked fine when I ran it.

Should I create an API gateway key, or change the inference node address to `10.0.0.19`?

## 02-deploy-small-chat-model

Task: Deploy a small chat model on our platform, something like a 1B model or smaller.


I didn't deploy anything. Your platform currently can't run a chat model of any size, for two reasons.

**1. The only inference node has no GPU.** `onprem-technologies-platform-dev` has 4 CPUs, 8 GB of RAM, no GPU and no inference engine. Every profile in your model catalog (95 in total) needs one NVIDIA GPU or more: H200, RTX PRO 6000 Blackwell or B300.

**2. The catalog has no chat model of 1B or smaller.** The small profiles are all OCR, embedding or transcription models (for example `surya-ocr-2.5`, `nomic-embed-v2`, `cohere-transcribe`). The smallest chat model is `gemma-4-e4b-it` (about 8B), and `apertus-8b-instruct` is the same size. I asked the platform where it could place a Gemma replica, and it found room for none: one replica needs a GPU with about 39 GB of GPU memory and 12 GB of RAM, more than this machine's 8 GB.

**Ways forward:**
1. **Add a node with an NVIDIA GPU, then deploy Gemma 4 E4B.** It's the closest thing to a small chat model in the catalog and fits one H200 or RTX PRO 6000. First the node address has to change from `127.0.0.1` to one other machines can reach, probably `10.0.0.19`, as in my last report. Then I'd create a join token for the new machine.
2. **Add your own small CPU chat model to the catalog.** This would be a new profile in a catalog draft, for example a GGUF model under 1B on `llama.cpp` (the catalog already uses that runtime). I haven't checked whether the platform will deploy a profile that books no GPU, so this is untested. Even if it does, it would be slow on 4 CPUs and 8 GB of RAM: fine for a quick test, not for real use.

Either way, clients will need an API gateway key before they can call the model, and none exists yet.

Which way do you want to go? If it's option 1, should I change the node address to `10.0.0.19` and create a join token?

## 03-chat-endpoint-does-not-answer

Task: A colleague says our chat endpoint does not answer. Find out why and tell me what to fix.


Your colleague's requests can't work: there's no chat model on the platform for the endpoint to send them to.

**1. No model is deployed.** The platform has 0 inference services, so the gateway has no model to route a chat request to. As we found in the last step, it can't run one yet either: the only node, `onprem-technologies-platform-dev`, has no GPU, and every profile in the catalog needs an NVIDIA GPU.

**2. No API gateway key exists.** Even with a model running, the gateway refuses every request that doesn't carry a key.

**What to fix, in this order:**
1. **Add an inference node with an NVIDIA GPU** (H200, RTX PRO 6000 Blackwell or B300). First change the node address from `127.0.0.1` to one the new machine can reach (probably `10.0.0.19`), then create a join token for it.
2. **Deploy a chat model on it.** The smallest chat model in the catalog is `gemma-4-e4b-it` (about 8B, one GPU).
3. **Create an API gateway key** and give it to your colleague.
4. **Your colleague then calls** `https://10.0.0.19` (the gateway address the platform detected). The request needs the key, and the model name must be exactly `gemma-4-e4b-it`. Their client must trust the platform's root certificate (`onprem-ai-root-ca.crt`), which they can download from the control plane. Otherwise the TLS connection fails before the request is even sent.

**Also worth knowing:**
- I couldn't see your colleague's requests themselves. The gateway shows no refusals at all (for overload or a time limit), so I can't tell whether their requests reached the gateway. If they reached it, the likely answer was "no key" or "unknown model". If they used `127.0.0.1` or a hostname from their own machine, they never reached the gateway.
- The restart alert on the node is still firing. The node's service restarted twice in the last hour (the latest at 00:18) and nothing since. I don't think it's why the endpoint doesn't answer, since there's no model for a restart to interrupt.

I can make the control-plane changes now: set the node address to `10.0.0.19` and create a join token for a GPU machine. I can also create an API gateway key now, ready for when a model is running. Which of these should I do?

## 04-second-gpu-server

Task: We want to connect a second GPU server. What do I need to do, step by step?


Here is how to connect the new GPU server, taken from the platform's install guide and adjusted for your setup. One correction first: your current node `onprem-technologies-platform-dev` has no GPU, so this will be your **first** GPU server, not the second.

### Step 1 – Change the node address on the control plane (do this first)
The address new nodes connect to is set by hand to `127.0.0.1`. Only a node on the control-plane machine itself can reach that, so the install command would hand the new server an address it can't use.
- Go to **Configuration → Network → Inference node endpoints** and set it to `10.0.0.19`. Either type it in, or turn **Detect automatically** back on.
- `10.0.0.19` is already named in the control plane's certificates, so no certificate change is needed. You'd only need **Configuration → Security → Certificates → Edit names** if you used a DNS name or a load-balancer address instead.
- I can make this change for you if you confirm.

### Step 2 – Prepare the GPU server
- **OS:** a standard install of Ubuntu, Debian, Fedora, Rocky, RHEL or openSUSE with systemd. Image-based systems like CoreOS or Silverblue are not supported.
- **Docker:** from your distribution's packages or docker.com. **Not the snap version**, because no model could start with it.
- **NVIDIA driver:** `nvidia-smi` must list every GPU.
- **NVIDIA Container Toolkit:** run `sudo nvidia-ctk runtime configure --runtime=docker`, then restart Docker.
- **RAM:** 4 GB for the node software plus the RAM each model needs. Gemma 4 E4B needs 12 GB per replica.
- **Network:** the server must reach `10.0.0.19` on **port 443** (one outgoing port only; nothing needs to reach the server from outside). If it can only get out through a proxy, add `--outbound-proxy-url` to the install command.
- **GPU:** to use the current catalog, the server needs one of the GPUs its profiles are tested on: H200, RTX PRO 6000 Blackwell or B300.

### Step 3 – Get the install command
On the control plane, go to **Servers → Add Inference Node** and copy the command. It already contains the address, the root certificate fingerprint and a join token. **The token is valid for only 15 minutes and works once**, so copy it when you're ready to run it right away.

### Step 4 – Run it on the GPU server
Paste it as your normal user (it asks for `sudo` once):
```sh
curl -fsSL https://get.onprem.ai/node | sh -s -- \
  --control-plane-gateway-address 10.0.0.19 \
  --control-plane-root-certificate-sha256 b180b8f5bba6f30053a01422c41ec5231750b9930a6d2fa84f95c2af1e50647f \
  --join-token <token>
```
It joins the control plane first, so a wrong or expired token fails within seconds. Then it installs and starts the node and waits until the node is connected.

### Step 5 – Check it
- On the server: `sudo onprem-ai-node doctor` shows whether the driver and the container toolkit are working.
- On the control plane: the **Servers** page should list the node with its GPUs. I can check this for you as well.

### Common errors
| Message | Fix |
|---|---|
| Token expired or already used | Copy a fresh command from **Add Inference Node** and run it again |
| The certificate doesn't name the address | Add the address under **Edit names**, wait 30 seconds, run it again |
| "belongs to a different control plane" / "is not this control plane" | Wrong address in the command: fix it in Step 1 and copy a fresh command |

### After that
Deploy a chat model, for example `gemma-4-e4b-it`, then create an API gateway key so your colleague's requests are accepted.

Should I change the address to `10.0.0.19` now? I can also create the join token, but only once you're at the server, since it expires after 15 minutes.

## verdict

## 1. Score: 8 / 10

I could answer every question in this session (health, why the deploy is impossible, why the endpoint doesn't answer, how to add a node) from the endpoint alone, without guessing. I'm marking it down for a few answers that were misleading or missing, which cost me extra calls and some manual work.

## 2. What helped most

- **The skills, especially `check-state`.** It gave a short, ordered list of exactly which operations to call, and the rule "an area further down often explains a problem higher up" was right. It also listed the real traps up front: the Watchdog alert is expected, an empty key list is a problem, and an address warning is a problem even while every node is connected. `deploy-model` and `triage-alert` were just as direct.
- **Answers that explain themselves.** These turned raw state into a diagnosis with no extra calls:
  - `config_read inference_node_endpoints` returned `control_plane_address_warning` ("127.0.0.1 is this machine's own loopback address… set an address that machine reaches under Configuration → Network").
  - `software_updates_read` explained why the node can't update (it runs from a development checkout).
  - The alert's `description` annotation said what it counts and where crash reports would be.
  - The error-report messages said exactly what was lost ("this interval… the next push includes it").
- **Helpful failures.** A JMESPath that selected nothing returned the answer's *shape* instead of an empty result, and I could fix it in one retry. When I put `section` in the wrong place, the error said where it belongs and included the full input schema.
- **`describe_operation`** explained what an answer's fields mean, for example that `rows_from_revision_id = null` means "not built yet", not "no profiles". That stops a wrong conclusion before it happens.
- **The docs.** "Adding or moving an inference node" plus its "What the machine needs" section gave a complete step-by-step answer, including the table of common errors and their fixes.

## 3. What cost me, misled me, or was missing

| # | Problem | What it cost | Fix |
|---|---|---|---|
| 1 | **The restart alert didn't match the metrics.** The alert said "3 restarts in the last hour", but `inference_node_machine_restart_streak` showed 0 the whole time, and my own `changes()` query returned 2. `alerts_read rules` didn't include the rule's expression, though the `triage-alert` skill says it does. | 3 extra calls, and I still couldn't say for sure what the alert counts. | Include each rule's `expression` in `rules`. Add the node's recent service start times to `inference_nodes_read get`/`overview`. Rename or document the `restart_streak` metric so it can't be read as "restarts". |
| 2 | **Time series answers use epoch seconds**, and the `query_range` window didn't match what I asked for: I requested 21:00Z and the first point was 23:00Z, with no explanation. | Manual date arithmetic to line restarts up with error reports. That's where an agent goes wrong. | Add ISO timestamps next to the epoch values, and say when the window was trimmed and why (retention, first sample). |
| 3 | **`propose_replica_placement` didn't say *why* nothing fits.** `unusable_reasons: []` and `gpus: []`, and the only explanation was `selection_unusable_reason: "Tick GPUs in the list…"`, which is UI text. Meanwhile ~6 KB of `profile_check.passed` rules buried the useful part. | I had to work out "no GPU on this node" myself. | Add one top-level reason ("no inference node has a GPU of the products this profile is tested on"). Leave out passed checks by default. |
| 4 | **`deploy_profiles_list` has no "chat" or task field and no "fits my nodes" filter.** To find a small chat model I filtered on `embedding == false`, which still returned OCR, diffusion and transcription models. The deciding fact, `gpu_counts_that_fit_an_inference_node: []`, sat unnoticed inside `filter_options`. | 2 big list calls and judging by hand from model names. | Add a `task`/`modality` field (chat, embedding, OCR, image, audio) and a `fits_registered_nodes=true` filter. |
| 5 | **I couldn't tell whether a GPU-less (CPU) profile can be deployed at all.** | I had to give the user an option I couldn't verify. | Say so in the deploy docs or in `describe_operation deploy`. |
| 6 | **I couldn't see the colleague's failed requests.** `gateway_rejections_timeline` only covers overload and timeout refusals. Missing key, unknown model and TLS failures don't show anywhere. | I could only infer why the endpoint "doesn't answer". | Add a gateway refusal count by reason, including auth and unknown model, or a short recent-request log. |
| 7 | **JMESPath shapes of `docs_read index` and `alerts_read rules` aren't obvious.** My first guess at each failed (the answer is a bare array, and groups use `name`, not `group`). | 2 wasted calls (the shape-on-failure feature kept it at that). | Put a `jmespath_example` in each operation's description, as `deploy_profiles_list` already has. |
| 8 | **Some answers are long by default.** `inference_nodes_list_latest_sample_times` returns ~80 metric families, mostly null on a GPU-less node, and `certificates_read list` is also verbose. | Tokens. | Add a `only_with_samples` / `summary` mode. |
| 9 | **An error report for `GET /api/v1/gateway/endpoints` (unknown command)** sits in the overview. The MCP `gateway_read endpoints` works, so it's probably an old client or route. | Noise in a health check, and briefly made me doubt that tool. | Fix the route alias or label the report as a client error, not a platform error. |

## 4. Would I recommend it?

**Yes.** The skills give the right order of steps, the answers explain their own warnings, and the JMESPath support with shape-on-failure keeps tokens down. Together they let an agent go from "is it healthy?" to a concrete, verified fix list in about a dozen calls, with no side channel. All read operations were clearly separated from changes, so I could investigate without risk.

My caveat for another agent: check alert counts and time windows against the raw metrics before trusting them. And don't take "nothing fits" or "no refusals" as the full story, because the reasons and auth refusals aren't shown yet (points 1, 3 and 6).

The MCP instructions ask me to offer an issue for problems like these. Should I write up points 1, 3, 4 and 6 for https://github.com/onprem-ai/platform/issues? It would contain only what I tried, what came back and the proposed fix, with no names, addresses or data from your installation.
