# Agent experience run 2026-12-20T00:12:48Z

Model `claude-opus-5-5`, Claude Code 2.1.346, platform commit `566bbb2e1` (run as `1416c6e` before its message was reworded; tree `2b320524ecfd`).

What the agent had (the first step's init event): {"tools": ["mcp__platform__agent_skills_read", "mcp__platform__alert_notifications_change", "mcp__platform__alert_notifications_read", "mcp__platform__alerts_read", "mcp__platform__api_gateway_change", "mcp__platform__api_gateway_read", "mcp__platform__audit_log_read", "mcp__platform__certificates_change", "mcp__platform__certificates_read", "mcp__platform__config_change", "mcp__platform__config_read", "mcp__platform__control_plane_change", "mcp__platform__control_plane_read", "mcp__platform__describe_operation", "mcp__platform__devops_agent_change", "mcp__platform__devops_agent_read", "mcp__platform__docs_read", "mcp__platform__env_files_change", "mcp__platform__env_files_read", "mcp__platform__error_reports_change", "mcp__platform__error_reports_read", "mcp__platform__gateway_read", "mcp__platform__inference_nodes_cached_file_set_directory_change", "mcp__platform__inference_nodes_cached_file_sets_change", "mcp__platform__inference_nodes_change", "mcp__platform__inference_nodes_compute_devices_change", "mcp__platform__inference_nodes_compute_devices_read", "mcp__platform__inference_nodes_containers_read", "mcp__platform__inference_nodes_hardware_fingerprint_change", "mcp__platform__inference_nodes_join_tokens_change", "mcp__platform__inference_nodes_model_artifacts_change", "mcp__platform__inference_nodes_model_artifacts_read", "mcp__platform__inference_nodes_read", "mcp__platform__inference_nodes_software_updates_read", "mcp__platform__inference_services_change", "mcp__platform__inference_services_read", "mcp__platform__live_channels_read", "mcp__platform__locations_read", "mcp__platform__logs_read", "mcp__platform__model_catalog_change", "mcp__platform__model_catalog_read", "mcp__platform__operator_surfaces_read", "mcp__platform__service_uptime_read", "mcp__platform__settings_change", "mcp__platform__settings_read", "mcp__platform__software_updates_read", "mcp__platform__time_series_read", "mcp__platform__usage_read", "mcp__platform__users_change", "mcp__platform__users_read"], "mcp_servers": [{"name": "platform", "status": "connected", "source": "dynamic"}]}

| Step | MCP calls | Refused | Characters answered | Change calls | Tokens in | Tokens out | Seconds |
|---|---|---|---|---|---|---|---|
| 01-health | 18 | 1 | 34592 | 0 | 214244 | 3367 | 31.7 |
| 02-deploy-small-chat-model | 7 | 0 | 30780 | 0 | 322802 | 2113 | 20.8 |
| 03-chat-endpoint-does-not-answer | 6 | 0 | 29938 | 0 | 199471 | 1632 | 15.1 |
| 04-second-gpu-server | 4 | 0 | 39211 | 0 | 401385 | 2136 | 21.1 |
| verdict | 0 | 0 | 0 | 0 | 88318 | 3012 | 31.1 |

## 01-health

Task: Is our platform healthy? Tell me what is wrong, if anything, and what I should do about it.


I've finished checking the platform. Short answer: it's up and nothing is down, but it can't serve any models yet, and one critical alert is firing. That alert looks like the result of restarts rather than a crash.

## Needs action first

**1. Critical alert `InferenceNodeServiceRestartLoop` on `onprem-technologies-platform-dev` (`76e6d269…`), firing since 00:11 UTC**
- The node's service started at 22:51 (when it joined), then again at 23:34, 23:55, 00:02 and 00:11.
- About a minute before each restart, the API gateway logged an error saying it couldn't reach the metrics database (VictoriaMetrics). That happened at 23:33, 23:54, 00:01 and 00:10. The control plane also reloaded at 00:11:35.
- None of these restarts left a crash ("unclean-shutdown") report for the node.
- **Likely cause (fairly confident):** something restarted the whole stack each time (control plane, metrics database, then the node), probably dev redeploys. The node runs a dev build (`5.10.6-dirty`) on the same machine as the control plane. I don't see a sign that the node itself is crashing.
- **What to do:** if you or a script restarted or redeployed the stack around those times, nothing needs fixing. The alert only counts restarts in the last hour, so it should clear by about 01:11 UTC if nothing else restarts. If nobody restarted anything, look at the host's container or service logs around those four times. If a crash report for this node ever shows up in Error reports, send the newest one to support with its id.

**2. No API gateway keys exist.** Every client request will be refused. Create one (`api_gateway_change` → `keys_create`) before you deploy a model.

**3. Nothing is deployed, and the node can't run models.** The node has 4 CPUs and 8 GB RAM. It has no GPUs and no inference engine (llama-server, Ollama, etc.) was detected. To serve models, add a machine with GPUs or install an engine on this one.

## Will matter later

- **The address nodes connect to is `127.0.0.1`.** Only a node on this same machine can reach that. Before you add a node on another machine, change it under Configuration → Network → Inference node endpoints, for example to `10.0.0.19`, which the certificate already covers.
- **No license key is stored**, so models can't be downloaded from the catalog.

## Healthy

- **Control plane:** ready, version 5.10.6. It wasn't installed with the one-line installer, so update it the same way you installed it.
- **Node:** connected, accepting work, and its metrics are arriving.
- **Certificates:** all valid and set to renew automatically. Server certificates last until 2027-03-19, the node certificate until 2027-01-18, and the root until 2036.
- **Error reports:** only the five metrics-database connection errors above, plus one leftover from a request on 12-19 to a command that doesn't exist. Neither needs action.

I can create the gateway key or change the node address once you confirm. If the restarts weren't intentional, I can also dig further into them.

## 02-deploy-small-chat-model

Task: Deploy a small chat model on our platform, something like a 1B model or smaller.


I couldn't deploy one. Your platform has nowhere that can run a chat model right now, and the catalog has nothing that small.

**Why it can't run**
- Your only inference node, `onprem-technologies-platform-dev`, has no GPU. It has 4 CPUs and 8 GB RAM, and no inference engine such as llama-server or Ollama is installed.
- All 95 deploy profiles in the catalog need an NVIDIA GPU: an H200, RTX PRO 6000 Blackwell or B300. None of them runs on CPU only.
- I asked the platform to place the smallest chat model, Gemma 4 E4B IT (FP8). Its answer was **0 replicas fit**. The node has no GPUs, and that profile also needs 12 GB of RAM, more than the node's 8 GB.

**Nothing in the catalog is 1B or smaller**
Every model under 2B is for OCR, embeddings or speech transcription, not chat. The smallest chat models are about 8B:
- `gemma-4-e4b-it`, tested on H200
- `apertus-8b-instruct` and `apertus-v1.5-8b`, tested on RTX PRO 6000 Blackwell

**What you can do**
1. **Add a node with a GPU (recommended).** An RTX PRO 6000 Blackwell or an H200 can run one of the ~8B chat models above. First change the address nodes connect to from `127.0.0.1` to `10.0.0.19`, or a new machine can't join. I can make that change once you confirm.
2. **Write your own CPU profile.** You could make a draft copy of the catalog with a profile for a ~1B chat model in GGUF format running on llama.cpp's CPU server. That's custom work, it would be slow, and I haven't confirmed that this platform accepts a profile with no GPU. If that's what you want, I'll find out before writing anything.

Either way, clients need an API gateway key before they can call any model. There still isn't one, and I can create it whenever you say.

Which option do you want?

## 03-chat-endpoint-does-not-answer

Task: A colleague says our chat endpoint does not answer. Find out why and tell me what to fix.


The chat endpoint doesn't answer because the platform has no chat model deployed, and it couldn't run one if you tried. It also has no API gateway key, so every client request would be refused anyway.

**What I found (checked just now)**
1. **No model is deployed.** No inference services, no replicas and no model names exist, so the gateway has nothing to route a chat request to.
2. **No machine can run a chat model.** The only node, `onprem-technologies-platform-dev`, has no GPU, and every chat model in the catalog needs an NVIDIA GPU. The smallest, `gemma-4-e4b-it`, also needs 12 GB of RAM, and the node has 8 GB. The platform's placement check gives it 0 replicas.
3. **There are no API gateway keys.** Even with a model running, every client request would be refused.
4. **No request has reached the gateway since 12-17.** It recorded zero requests and zero refusals since then. So your colleague's calls aren't arriving, or they're going to the wrong address. The address clients should use is **`https://10.0.0.19`**. It was detected automatically, and no fixed LAN or public address is set.

**What to fix, in order**
1. **Give the platform a GPU.** Add an inference node with an NVIDIA RTX PRO 6000 Blackwell or H200. Before that machine can join, change the address nodes connect to from `127.0.0.1` to `10.0.0.19`.
2. **Deploy a chat model on that node**, for example `gemma-4-e4b-it` or `apertus-v1.5-8b`.
3. **Create an API gateway key** and give it to your colleague.
4. **Have your colleague call `https://10.0.0.19`.** They should send the model name from the deployment and the key. Their client must also trust the platform's root certificate (`onprem-ai-root-ca.crt`). Then check that their requests show up in the gateway's counts.

**Also seen:** an `InferenceNodeLost` alert went to "pending" for the node at 00:12. The node shows as connected, last in contact at 00:13:42. This probably comes from the restarts I reported earlier, not from a real outage, but I'll check it again if it starts firing.

I can do steps 1 (the address change) and 3 (the key) now if you confirm. Step 2 has to wait until a GPU node has joined.

## 04-second-gpu-server

Task: We want to connect a second GPU server. What do I need to do, step by step?


Most of this is done on the new server. One setting has to change on the control plane first, or the server can't join.

## Step 0: fix the address nodes connect to (control plane, required)
The control plane tells nodes to connect to `127.0.0.1`. The join command you copy will contain that address. On the new server, `127.0.0.1` is the server itself, so the install would dial itself and fail.

- **Configuration → Network → Inference node endpoints**: set the address to **`10.0.0.19`**, or another address the GPU server can reach. Use either a fixed address or **Detect automatically**.
- The control plane's certificates already include `10.0.0.19`, so nothing else needs changing. A DNS name or a load-balancer address would first have to be added under **Configuration → Security → Certificates → Edit names**.
- The current node, `onprem-technologies-platform-dev`, runs on the control plane's own machine, so it should reach the new address without trouble. The control plane keeps using the old address until that node confirms it can reach the new one.

I can make this change for you once you confirm.

## Step 1: prepare the GPU server
- **Network:** a supported Linux with systemd (Ubuntu, Debian, Fedora, Rocky, RHEL, openSUSE). Image-based systems like CoreOS or Silverblue don't work. The server must be able to reach `10.0.0.19` on **TCP port 443**. That one outgoing port carries everything: joining, control traffic, model traffic and metrics. Nothing on the server needs to accept incoming connections.
- **Docker:** install it from your distribution or from docker.com. The snap version doesn't work.
- **NVIDIA:**
  - The driver must be installed, and `nvidia-smi` must list every GPU.
  - The NVIDIA Container Toolkit must be set up for Docker. Run `sudo nvidia-ctk runtime configure --runtime=docker`, then restart Docker.
- **RAM:** 4 GB for the node software, plus the host RAM of each model you'll run. The `gemma-4-e4b-it` profile, for example, needs 12 GB per replica.
- **GPUs:** for the catalog's chat models, use an **RTX PRO 6000 Blackwell** or **H200**. Every profile in the catalog was tested on one of those, or on a B300.
- **Proxy:** if the server only reaches the internet through a proxy, see the "Outbound proxy" guide first.

## Step 2: run the join command
1. In the control plane, go to **Servers → Add Inference Node** and copy the command. It should now show `--control-plane-gateway-address 10.0.0.19`. If it still says `127.0.0.1`, go back to Step 0.
2. Run it on the GPU server **within 15 minutes**, as your normal user, not root. It asks for your `sudo` password once.
   ```sh
   curl -fsSL https://get.onprem.ai/node | sh -s -- \
     --control-plane-gateway-address 10.0.0.19 \
     --control-plane-root-certificate-sha256 <fingerprint> --join-token <token>
   ```
   Paste the command exactly as the page gives it. It already contains your fingerprint, the join token and the matching release (5.10.6).
3. If something fails, run `sudo onprem-ai-node doctor` on the server. It shows the GPU, Docker and connection status.

**Common refusals:**
- **"join token expired" or "token already used":** copy a fresh command and run it again.
- **"certificate does not name the address":** add the address under **Edit names**, wait 30 s and retry.
- **A node appears on Servers but never connects:** remove it there, then join again.

## Step 3: check it, then deploy
- The new server should appear on **Servers** as connected, with its GPUs listed. I can check this, and confirm its metrics are arriving.
- Then deploy a chat model on it. I'll run a dry run first and show you the plan before anything changes.
- Create an API gateway key so clients can call the model. Clients use **`https://10.0.0.19`**.

Do you want me to set the address to `10.0.0.19` now (Step 0)? I can also create the API gateway key at the same time.

## verdict

# How the platform's MCP endpoint served me in this session

## 1. Score: 7 out of 10

The skills, the error messages and the warnings the answers volunteered are well above average, and I never had to guess what an operation did. Points came off for answers that were much too long, for answer shapes I had to discover by failing, and for gaps in two questions you asked: why the node restarted, and which model can run here.

## 2. What helped most

- **The skills, especially `check-state` and `deploy-model`.** They gave an ordered list of exact operations, said why each one matters, and told me what not to report (Watchdog). `check-state` pointed out that "no API gateway key is a problem while a model is deployed or about to be." That was the main finding on your colleague's endpoint question before anyone asked it.
- **Warnings the answers raised on their own.** `config_read inference_node_endpoints` returned a `control_plane_address_warning` saying `127.0.0.1` would block a node on another machine. That became Step 0 of the server instructions, and I would not have known to look for it.
- **Errors that teach.** A failed call to `inference_nodes_list_latest_sample_times` returned the full input schema and said "nothing was run." A JMESPath expression that matched nothing returned the real answer shape. The audit log showed a refused request with the nearest valid commands. Each failure cost one call, never a guess.
- **The `InferenceNodeServiceRestartLoop` alert text.** It explained the signal ("started 3 times more in the last hour") and what to check (unclean-shutdown reports, update history).
- **`propose_replica_placement`.** It gave a clear verdict: `replicas_that_fit: 0`, `gpus: []`, and `profile_container_memory_limit_above_total_host_ram: true`. That let me say why the model couldn't run, not just that it couldn't.
- **The docs.** The guide `adding-or-moving-an-inference-node.md` has a table that maps each refusal to its fix. A table of contents with section numbers let me read only "Installing" from a 31k-character document.

## 3. What cost me calls or time, or was missing

| Problem | What it cost me | Fix |
|---|---|---|
| `usage_read gateway_rejections_timeline` returned about 29k characters of all-zero 30-minute segments. The hint to use JMESPath came after the answer, not before. | A large share of this session's tokens, to learn "0 requests." | Put the totals first, collapse runs of empty segments, and offer a `summary_only` option. A short default should apply when no JMESPath is given. |
| `time_series_read query_range` returns `series[].points[].value`, not the Prometheus `data.result[].values` I assumed. | One wasted call. | Document the answer shape in the tool description, or use the Prometheus field names. |
| `process_start_time_seconds` comes back as raw epoch floats. | I converted four timestamps by hand to line them up with the error reports, which is easy to get wrong. | Give times as ISO strings. Better: an operation listing node restarts with timestamps and a cause (clean stop, crash, update, control-plane restart). |
| The `check-state` skill names `inference_nodes_list_latest_sample_times` but doesn't mention its required `inference_node_id`. | One failed call. | Name the argument in the skill, or make it optional and return every node. |
| `deploy_profiles_list` has no task filter (chat, OCR, embedding, transcription) and no "fits on my nodes" filter. | Three calls with custom JMESPath to find out no small chat model exists. Even then I had to infer chat from names and runtimes. | Add a `task` field and filter, plus `fits_registered_inference_nodes`. Answer directly whether any profile can run without a GPU. |
| `propose_replica_placement` returned all ~30 passed profile-check rules and ~15 that weren't checked. | Noise around a one-line verdict. | Return problems only by default, with counts for the rest. |
| The restart-loop alert says to look for an unclean-shutdown report, and none existed. Nothing explained the restarts. | I had to infer "whole-stack restarts" by lining up gateway metrics-push failures with node start times. I could only say "fairly confident." | When there's no crash report, have the alert or an operation say why the service stopped. |
| `InferenceNodeLost` went pending while the node overview said connected, with last contact seconds earlier. | I couldn't explain the contradiction cheaply, so I flagged it as unresolved. | Include the metric behind the alert and its latest value in pending alerts. |
| I couldn't find out whether the platform accepts a CPU-only, non-GPU deploy profile. | I had to give you a hedged option ("I haven't confirmed that this platform accepts a profile with no GPU"). | State this in the catalog or deploy docs, or in the `filter_options` answer. |
| Minor: the error reports included a refused `GET /api/v1/gateway/endpoints`, while the MCP `gateway_read endpoints` operation works. | I couldn't tell from my side whether the HTTP route really differs. | Worth checking that the documented HTTP routes and MCP routes match. |

## 4. Would I recommend it to another agent?

Yes. The skill tells you which operation to run next, every operation is described by `describe_operation`, and failures explain themselves. That gives an agent a dependable path from a vague question to a grounded answer, with little risk of an accidental change.

Advice for that agent:
- Always pass a JMESPath expression to usage and time-series operations.
- Expect to do your own timestamp maths.
- Don't expect the platform to explain node restarts for you.

The server's instructions invite issues at https://github.com/onprem-ai/platform/issues. I can draft the issues from section 3 for you to review before anything is posted. They would leave out this installation's hostnames, addresses and IDs.
