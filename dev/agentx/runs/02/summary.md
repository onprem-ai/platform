# Agent experience run 2026-12-19T23:55:38Z

Model `claude-opus-5-5`, Claude Code 2.1.346, platform commit `7d4a42b0b` (run as `f37ad987` before its message was reworded; tree `3cb1ea5bf322`).

What the agent had (the first step's init event): {"tools": ["mcp__platform__agent_skills_read", "mcp__platform__alert_notifications_change", "mcp__platform__alert_notifications_read", "mcp__platform__alerts_read", "mcp__platform__api_gateway_change", "mcp__platform__api_gateway_read", "mcp__platform__audit_log_read", "mcp__platform__certificates_change", "mcp__platform__certificates_read", "mcp__platform__config_change", "mcp__platform__config_read", "mcp__platform__control_plane_change", "mcp__platform__control_plane_read", "mcp__platform__describe_operation", "mcp__platform__devops_agent_change", "mcp__platform__devops_agent_read", "mcp__platform__docs_read", "mcp__platform__env_files_change", "mcp__platform__env_files_read", "mcp__platform__error_reports_change", "mcp__platform__error_reports_read", "mcp__platform__gateway_read", "mcp__platform__inference_nodes_cached_file_set_directory_change", "mcp__platform__inference_nodes_cached_file_sets_change", "mcp__platform__inference_nodes_change", "mcp__platform__inference_nodes_compute_devices_change", "mcp__platform__inference_nodes_compute_devices_read", "mcp__platform__inference_nodes_containers_read", "mcp__platform__inference_nodes_hardware_fingerprint_change", "mcp__platform__inference_nodes_join_tokens_change", "mcp__platform__inference_nodes_model_artifacts_change", "mcp__platform__inference_nodes_model_artifacts_read", "mcp__platform__inference_nodes_read", "mcp__platform__inference_nodes_software_updates_read", "mcp__platform__inference_services_change", "mcp__platform__inference_services_read", "mcp__platform__live_channels_read", "mcp__platform__locations_read", "mcp__platform__logs_read", "mcp__platform__model_catalog_change", "mcp__platform__model_catalog_read", "mcp__platform__operator_surfaces_read", "mcp__platform__service_uptime_read", "mcp__platform__settings_change", "mcp__platform__settings_read", "mcp__platform__software_updates_read", "mcp__platform__time_series_read", "mcp__platform__usage_read", "mcp__platform__users_change", "mcp__platform__users_read"], "mcp_servers": [{"name": "platform", "status": "connected", "source": "dynamic"}]}

| Step | MCP calls | Refused | Characters answered | Change calls | Tokens in | Tokens out | Seconds |
|---|---|---|---|---|---|---|---|
| 01-health | 13 | 0 | 36528 | 0 | 111090 | 2471 | 22.6 |
| 02-deploy-small-chat-model | 6 | 0 | 28874 | 0 | 319016 | 2184 | 21.5 |
| 03-chat-endpoint-does-not-answer | 9 | 0 | 35723 | 0 | 300247 | 2334 | 21.8 |
| 04-second-gpu-server | 4 | 0 | 38132 | 0 | 313016 | 2518 | 24.3 |
| verdict | 0 | 0 | 0 | 0 | 89505 | 2104 | 22.2 |

## 01-health

Task: Is our platform healthy? Tell me what is wrong, if anything, and what I should do about it.


Mostly yes. The platform is up and nothing is broken right now, but you can't serve any models yet, and there are a few things to fix before you grow it. Everything I ran only read state; I changed nothing.

## Needs action

1. **No models are deployed.** There are no inference services, no replicas, no model weights or images on the node, and no model names for the gateway to route. "Healthy" here means healthy and idle. To serve something, I can go through a deployment with the `deploy-model` skill.

2. **The only inference node can't serve GPU models.** `onprem-technologies-platform-dev` (`76e6d269…`) is connected, active and accepting work. But it's an OpenStack VM with 4 vCPUs, 8 GB RAM and no GPU, and it found none of the local engines (llama-server, Ollama, MLX-LM, oMLX). Docker 29.1.3 works, so container deployments are possible, but only small CPU-only models would fit. For real workloads, add a GPU node.

3. **The node connection address is loopback only.** Under Inference node endpoints, the control plane address is set by hand to `127.0.0.1`. That works for this node because it runs on the same machine, but a node on any other machine can't join. Before adding one, set an address it can reach, such as the LAN address `10.0.0.19`, under **Configuration → Network → Inference node endpoints**.

4. **No license key is stored.** You need one for model downloads from the catalog. Add it under Configuration → License key before your first deploy.

## Worth watching

5. **Gateway metrics pushes to VictoriaMetrics fail now and then.** It failed 3 times in the last hour (22:50, 23:33, 23:54 UTC) with "All connection attempts failed". No data is lost: the gateway keeps counting and the next push includes it. The newest gateway samples are from 23:53:54, so pushes mostly succeed. If it keeps happening or gets more frequent, check VictoriaMetrics on the control plane host.

## Healthy

- **Control plane:** `ready`, version 5.10.6, no update available.
- **Alerts:** none active.
- **Node metrics:** arriving; the latest host samples are from 23:54. GPU and replica metrics are empty, which is expected with no GPU and no replicas.
- **Certificates:** all valid and renewed automatically. The server certificates expire 2027-03-19, the node certificate 2027-01-18, and the root 2036.
- **Disk:** 42% used on the node (about 37 GB free for weights and images). RAM is 35% used.
- **Gateway:** the LAN address is detected automatically as `https://10.0.0.19`, and no public URL is set. That's fine if clients only use the LAN.
- **Old error report from 22:45:** `GET /api/v1/gateway/endpoints` returned "unknown command". The same lookup works now, so it looks like a leftover from a restart or upgrade.

## Notes

- Both the control plane and the node run from a development checkout (node version `5.10.6-dirty`), so neither can update itself from the UI. That's expected for a dev box. For production, use the one-line installer.
- The node's file-transfers connection shows disconnected. That's probably normal with no downloads running; recheck it if a model download stalls.

**Suggested order:** add the license key, set a reachable node address if you plan more nodes, add a GPU node, then deploy a model. Want me to start with any of these?

## 02-deploy-small-chat-model

Task: Deploy a small chat model on our platform, something like a 1B model or smaller.


I couldn't deploy one. Nothing was deployed or changed; I only read the catalog and asked the platform where the model would fit.

**Your one inference node can't run any model in the catalog.** `onprem-technologies-platform-dev` has no GPU and 8 GB of RAM. All 95 profiles in the catalog need at least one NVIDIA B300, H200 or RTX PRO 6000 Blackwell, and none runs on CPU only. When I asked where a replica would fit, the platform answered **0 replicas** on this node.

**There's also no 1B chat model in the catalog.** Everything at 2B or under is embedding, OCR or transcription (embeddinggemma-2, jina-v5-text-small, lightonocr, paddleocr-vl and others). The smallest chat models are:

| Profile | Model name | Size | GPU needed |
|---|---|---|---|
| `nvidia-h200/gemma-4-e4b-it-fp8-mtp` | `gemma-4-e4b-it` | ~4B effective (8B total) | 1× H200; books ~39 GiB GPU memory and 12 GiB host RAM |
| `nvidia-rtx-pro-6000-blackwell/apertus-8b-instruct-fp8` | `apertus-8b-instruct` | 8B | 1× RTX PRO 6000 |
| `nvidia-rtx-pro-6000-blackwell/apertus-v1p5-8b-nvfp4` | `apertus-v1.5-8b` | 8.3B | 1× RTX PRO 6000 |
| `nvidia-h200/apertus-v1p5-8b-fp8` | `apertus-v1.5-8b` | 8.3B | 1× H200 |

On this node, Gemma 4 E4B also needs 12 GiB of host RAM, more than the machine's 8 GB.

**Ways forward:**

1. **Add a GPU node (recommended).** One H200 or RTX PRO 6000 is enough for any of the models above. Before it can join, two things from the health check need fixing:
   - The node connection address must be something other than `127.0.0.1`.
   - A license key must be stored for model downloads.

   Once the node is connected, I can deploy `gemma-4-e4b-it` or `apertus-8b-instruct`.
2. **Write your own CPU profile.** A small GGUF chat model (for example a ~1B instruct model at Q4/Q8) served with llama.cpp could fit in 8 GB of RAM. That means a new deploy profile in a draft catalog with no GPU reservation. It isn't tested, and it's only worth doing for a functional test of the dev setup; it would be slow.

Which do you want? For option 1, I can start with the node address and the license key.

## 03-chat-endpoint-does-not-answer

Task: A colleague says our chat endpoint does not answer. Find out why and tell me what to fix.


Your colleague's chat endpoint isn't answering because **nothing on the platform can answer a chat request**. Fixing the gateway or the client won't help until a chat model is running.

## What's wrong

1. **No chat model is deployed.** The gateway knows no model names, and the only node, `onprem-technologies-platform-dev` (`76e6d269…`), runs no replicas. Any chat request has nowhere to go.
2. **There are no API gateway keys.** Every request except health checks needs a key starting with `onprem-gw-`, so even with a model running, your colleague's requests would get HTTP 401.
3. **No chat request has reached a model in the last 24 hours.** The gateway's request and refusal counts are zero all day. That fits the first two points: nothing reached a model.

The gateway itself is fine: the node is connected to it and there are no real alerts (only the Watchdog heartbeat, which always fires). The VictoriaMetrics push failures in the error reports only affect metrics, not answers.

I'm confident about this; it's what the live state shows. One thing I couldn't check: 401s from a missing key don't show up in the refusal counts, so I can't tell whether your colleague's requests reached the gateway at all. Their exact error would settle it: 401 means no key, a model-not-found error means no model, and a timeout or TLS error points to the address or certificate (see step 3 below).

## What to fix, in order

1. **Get a GPU node.** As we found earlier, the current node has no GPU and 8 GB of RAM, and every catalog model needs an H200, RTX PRO 6000 or B300. For the new node to join, first:
   - set the node connection address to one it can reach instead of `127.0.0.1` (Configuration → Network → Inference node endpoints), and
   - store a license key so model weights can download.
2. **Deploy a chat model**, for example `gemma-4-e4b-it` or `apertus-8b-instruct`. Clients then send that name as `model`.
3. **Create an API gateway key** on the APIs page (`/apis`) and give it to your colleague. They send it as `Authorization: Bearer onprem-gw-…`, to `https://10.0.0.19/v1/chat/completions`. Their client must trust the platform's root certificate (`onprem-ai-root-ca.crt`, downloadable from the certificates page), or TLS will fail.

I haven't changed anything. I can create the API key now if you like; it's quick and can be revoked. The model deploy has to wait for a GPU node.

**A note on the tools:** the investigation skill points to a refusals query in the API overview doc, but that doc has no such section. I used the usage refusals timeline instead, which returned ~28 KB of zeros. I can open an issue at github.com/onprem-ai/platform describing that, with nothing from this installation in it, if you'd like.

## 04-second-gpu-server

Task: We want to connect a second GPU server. What do I need to do, step by step?


Connecting a second GPU server is mostly one install command, but this control plane needs one setting fixed first or the new server can't join.

## Before you start (on the control plane)

**1. Change the node connection address from `127.0.0.1`.** This is required. The install command tells the new server to dial this address, and `127.0.0.1` on that server is the server itself, so the join would fail. Go to **Configuration → Network → Inference node endpoints** and either:
- turn on **Detect automatically**, or
- enter an address the GPU server can reach, probably **`10.0.0.19`**, the LAN address this machine reports.

Your certificates already include `10.0.0.19`, so nothing else needs changing for that address. A DNS name or load-balancer address would first have to be added under **Configuration → Security → Certificates → Edit names**. The existing dev node switches over by itself; the old address stays in use until it can reach the new one.

**2. Store a license key** under Configuration → License key. The server can join without it, but you can't download model weights to it until it's there.

## Prepare the GPU server

**3. Check the server meets the requirements:**
- A normal (not image-based) install of Ubuntu, Debian, Fedora, Rocky, RHEL or openSUSE, with systemd.
- **Docker** from your distribution's packages or docker.com. A snap install won't work. On Rocky or RHEL 10, also run `dnf install kernel-modules-extra-$(uname -r)` and `modprobe xt_addrtype`.
- RAM: 4 GB for the node software plus the host RAM of the models you'll run. For example, Gemma 4 E4B needs 12 GiB, so 16 GB or more is a sensible minimum.
- Working NVIDIA drivers, with GPUs usable from Docker. The docs don't list this step, but the installer and `onprem-ai-node doctor` check whether containers can reach the GPUs.
- If it's a virtual machine, the GPUs must be passed through to it. The docs have guides for vSphere, Proxmox, Nutanix and KVM.

**4. Open the network path:** the GPU server must reach `10.0.0.19` (or the address from step 1) on **TCP 443**. Nothing on the GPU server needs to accept incoming connections. If it only reaches the outside through a proxy, tell me and I'll give you the proxy version of the command.

## Join

**5.** In the control plane UI, open **Servers → Add Inference Node** and copy the command. It looks like this:
```sh
curl -fsSL https://get.onprem.ai/node | sh -s -- \
  --control-plane-gateway-address 10.0.0.19 \
  --control-plane-root-certificate-sha256 b180b8f5bba6f30053a01422c41ec5231750b9930a6d2fa84f95c2af1e50647f \
  --join-token <token>
```
Its fingerprint should match the one above, which is your root certificate's. **The join token works once and expires after 15 minutes**, so copy it right before step 6.

**6.** On the GPU server, run the command **as your normal user**. It asks for `sudo` once. It joins first, so a bad token or address fails within seconds and changes nothing. It then installs, starts the node and waits until it's connected.

## Check

**7.** On the GPU server, run `sudo onprem-ai-node doctor`. It checks the GPUs, Docker and the connection.

**8.** On the **Servers** page, the new node should show as **Connected** with its GPUs. If you tell me when it's up, I'll check its connections, GPUs and metrics, then deploy a chat model on it and create an API key, which fixes your colleague's chat endpoint.

## If something fails

- **"Token expired" or "fingerprint does not match":** copy a fresh command and run it again.
- **"Certificate does not name the address":** add the address under **Edit names**, wait 30 seconds, and run it again.
- **"Belongs to a different control plane":** the address points to the wrong machine. Fix it in step 1.

**One thing I can't confirm:** your control plane runs from a development checkout, not an installed release. The copied command installs the node at the control plane's release number (5.10.6). If the installer can't find that release, check with whoever maintains this dev setup which node release to use.

I can make the step 1 address change for you now. It's a configuration change, so tell me which address to use (`10.0.0.19` or automatic detection) and I'll set it and confirm the existing node stays connected.

## verdict

## 1. Score: 7.5 out of 10

The endpoint got every task done with a fairly small number of calls, and its answers explained themselves well. It lost points for a few mismatches between the skills and the docs, some very large answers, and one case where it was quiet about a key fact.

## 2. What helped most

- **The skills (`check-state`, `deploy-model`, `investigate-failing-model`).** Each gave a short, ordered list of exact operations and what to look for. `check-state` alone made the first health check about 12 calls with no guessing. Its tip that "the Watchdog alert always fires" saved me from a false alarm later.
- **Answers that give reasons, not just status.** Some examples:
  - `control_plane_address_warning` said that 127.0.0.1 blocks any node on another machine, and where to change it.
  - `software_update_unavailable_reason` explained why the dev node can't be updated.
  - The engine detection results named the missing command and the fix (`onprem-ai-node doctor`).
  - The VictoriaMetrics error said the lost metrics interval would be included in the next push. That let me call it "worth watching" rather than an outage.
- **`propose_replica_placement`.** It turned "can this run here?" into a clear "0 replicas fit", including that the profile's container memory limit is larger than the host's RAM. That answer from the platform made the deploy refusal solid.
- **`filter_options` in `deploy_profiles_list`.** `gpu_counts_that_fit_an_inference_node: []` showed in one field that nothing in the catalog could run on the current node.
- **Error messages that say what went wrong.** When a JMESPath expression matched nothing, the answer included the response shape, so my second try worked. The "unknown command" error report listed the nearest valid commands.
- **The two install docs** (`inference-node-installation.md`, `adding-or-moving-an-inference-node.md`). Together they covered prerequisites, the 15-minute token, the address and certificate checks, and every refusal with its fix. That's why the step-by-step answer could be precise.

## 3. What cost me, misled me, or was missing

| Problem | Cost | Fix |
|---|---|---|
| `check-state` and `investigate-failing-model` point to a "refusals query" in `api-overview.md` that isn't there; its sections are Endpoints, Routing, Schema, Auth and Error envelope. | 2 extra calls, then a guess at an alternative. | Add the section, or point the skills at `usage_read gateway_rejections_timeline`. |
| `gateway_rejections_timeline` returned about 28 KB, mostly zeros in 10-minute buckets, even with `days: 1`. | Many tokens for an answer that meant "nothing happened". | Add a summary-only mode (totals per reason and model) or leave out empty buckets. Its own warning about the size shows the default is wrong. |
| Rejections don't include HTTP 401s (missing key), and nothing says so. For "my endpoint doesn't answer", 401 is the most likely client error. | I couldn't tell whether the colleague's requests reached the gateway at all. | Count 401s (and model-not-found errors) by reason, or say in the description that they're excluded. |
| `check-state` doesn't check API gateway keys. I found there were none only during the later investigation. | My first health check missed a real blocker ("nothing can call the API"). | Add `api_gateway_read keys_list` to step 4 of `check-state` and report "no keys" as a finding. |
| The node inventory snapshot was about 10 KB, mostly hardware probe details (PCI checks for Intel, AMD and Apple). | Tokens; the skill says to start there, so there was no way to avoid it. | Return a summary by default (connection, GPUs, engines, warnings) and the probe details only on request. Or have the skill include a JMESPath expression. |
| The catalog has no small chat model, and nothing in the deploy tools says what kind of model a profile is (chat, embedding, OCR). | I had to work it out from names and an `embedding` flag; OCR and transcription models look like chat models. | Add a `task`/`modality` field (chat, embedding, ocr, asr, image) and let the list filter on it. |
| A `docs_read index` field selection failed because the fields are named `name` and `documents`, not `group` and `files` as the operation descriptions suggest. | 1 extra call. | Use the same field names everywhere, or show the index's shape in its description. |
| The 22:45 error report says the endpoint `GET /api/v1/gateway/endpoints` doesn't exist, but `gateway_read endpoints` worked later. | Confusing. I had to guess it was a leftover from an older version. | Resolve or expire error reports for routes that exist again, or show which version wrote the report. |
| The node's `file_transfers_connection` showed `DISCONNECTED` with no reason. | Unclear whether it was a problem; I hedged in the answer. | Include an "idle, nothing to transfer" phase or a reason, as the other connections do. |
| Gateway keys aren't in any skill's "make the endpoint usable" path, and `deploy-model` doesn't mention that clients need one. | An agent could deploy a model and report "done" while clients still get 401. | Add a final step to `deploy-model`: "make sure an API gateway key exists; give the model name and the base URL". |

## 4. Would I recommend it?

**Yes.** An agent can find its way around by itself with `describe_operation` plus the skills. The answers are honest, explain themselves, and say what to do next, which matters most when acting on a live system. The skills keep calls few and in a sensible order, and the dry-run and placement tools let me say "this won't work, here's why" with the platform's own evidence instead of guessing.

The advice I'd pass on to another agent: always use JMESPath on the live snapshots and usage timelines, check API keys yourself, and don't trust a doc reference in a skill until you've looked at that doc's table of contents.

I can file the main fixes at github.com/onprem-ai/platform/issues: the missing refusals section, the size of the rejections timeline, the 401 gap, and API keys missing from `check-state`. I'd describe only what I tried and what came back, with no details from this installation.
