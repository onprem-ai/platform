# Agent experience run 2026-12-20T00:03:21Z

Model `claude-opus-5-5`, Claude Code 2.1.346, platform commit `825c084a0` (run as `d6f54f5` before its message was reworded; tree `e001f5373f28`).

What the agent had (the first step's init event): {"tools": ["mcp__platform__agent_skills_read", "mcp__platform__alert_notifications_change", "mcp__platform__alert_notifications_read", "mcp__platform__alerts_read", "mcp__platform__api_gateway_change", "mcp__platform__api_gateway_read", "mcp__platform__audit_log_read", "mcp__platform__certificates_change", "mcp__platform__certificates_read", "mcp__platform__config_change", "mcp__platform__config_read", "mcp__platform__control_plane_change", "mcp__platform__control_plane_read", "mcp__platform__describe_operation", "mcp__platform__devops_agent_change", "mcp__platform__devops_agent_read", "mcp__platform__docs_read", "mcp__platform__env_files_change", "mcp__platform__env_files_read", "mcp__platform__error_reports_change", "mcp__platform__error_reports_read", "mcp__platform__gateway_read", "mcp__platform__inference_nodes_cached_file_set_directory_change", "mcp__platform__inference_nodes_cached_file_sets_change", "mcp__platform__inference_nodes_change", "mcp__platform__inference_nodes_compute_devices_change", "mcp__platform__inference_nodes_compute_devices_read", "mcp__platform__inference_nodes_containers_read", "mcp__platform__inference_nodes_hardware_fingerprint_change", "mcp__platform__inference_nodes_join_tokens_change", "mcp__platform__inference_nodes_model_artifacts_change", "mcp__platform__inference_nodes_model_artifacts_read", "mcp__platform__inference_nodes_read", "mcp__platform__inference_nodes_software_updates_read", "mcp__platform__inference_services_change", "mcp__platform__inference_services_read", "mcp__platform__live_channels_read", "mcp__platform__locations_read", "mcp__platform__logs_read", "mcp__platform__model_catalog_change", "mcp__platform__model_catalog_read", "mcp__platform__operator_surfaces_read", "mcp__platform__service_uptime_read", "mcp__platform__settings_change", "mcp__platform__settings_read", "mcp__platform__software_updates_read", "mcp__platform__time_series_read", "mcp__platform__usage_read", "mcp__platform__users_change", "mcp__platform__users_read"], "mcp_servers": [{"name": "platform", "status": "connected", "source": "dynamic"}]}

| Step | MCP calls | Refused | Characters answered | Change calls | Tokens in | Tokens out | Seconds |
|---|---|---|---|---|---|---|---|
| 01-health | 25 | 2 | 42017 | 0 | 288129 | 4270 | 39.3 |
| 02-deploy-small-chat-model | 5 | 0 | 15835 | 0 | 289706 | 2043 | 19.9 |
| 03-chat-endpoint-does-not-answer | 4 | 0 | 29326 | 0 | 123570 | 1355 | 13.1 |
| 04-second-gpu-server | 5 | 0 | 23805 | 0 | 368658 | 2610 | 24.2 |
| verdict | 0 | 0 | 0 | 0 | 81375 | 3211 | 32.8 |

## 01-health

Task: Is our platform healthy? Tell me what is wrong, if anything, and what I should do about it.


**Mostly healthy, but one critical alert is firing.** It looks like the result of deliberate restarts, not crashes. Nothing is serving traffic yet, so nothing is down.

## Needs attention

**1. `InferenceNodeServiceRestartLoop` (critical, firing since 00:02:30Z) on `onprem-technologies-platform-dev` (`76e6d269-…`)**
- The node's service started 3 times in the last hour: 23:34:18, 23:55:27 and 00:02:13 (it first started at 22:51:31).
- Each restart lines up, within about a minute, with an API gateway error saying it couldn't reach VictoriaMetrics (23:33, 23:54, 00:01). So the whole stack on this machine seems to have restarted each time, not just the node.
- The node has **no** unclean-shutdown error reports, which a crash would leave. It also runs from a development checkout (`5.10.6-dirty`).
- **Likely cause (fairly confident):** restarts of a dev session or compose stack, not a crash loop. You can confirm it if those times match when you restarted things.
- **What to do:** If those were your restarts, nothing; the alert clears once the hour passes without more restarts. If you didn't restart anything, check the node's service logs on the machine. Also check whether VictoriaMetrics is going down with it.
- The `InferenceNodeLost` alert is only **pending**, caused by short disconnects during those restarts. The node is connected now, so it should clear by itself.

**2. Inference node address is `127.0.0.1` (loopback)**
Only a node on this same machine can connect. Before you add a node on another machine, set a reachable address (for example `10.0.0.19`) under Configuration → Network → Inference node endpoints.

## Not set up yet (fine for a dev setup, but it blocks real use)
- **No models deployed and no API gateway keys.** Clients would be refused once a model is deployed, so create a key first.
- **The node has no GPUs and no inference engines** (4 vCPU, 8 GB RAM, no NVIDIA/AMD/Intel). At most it can run small CPU-only models in containers.
- **No license key stored**, which model downloads need.

## Healthy
- The control plane is ready, on version 5.10.6.
- Certificates are all valid and renew automatically. The earliest expiry is the node's certificate on 2027-01-18.
- Node metrics are arriving (latest sample about 00:03Z).
- The `Watchdog` alert is expected; it's just the alerting heartbeat.
- There's one old 404 error report from a call to `GET /api/v1/gateway/endpoints` (2026-12-19 22:45). Nothing to act on.

**Tool feedback:** `time_series_read` `query_range` only accepts unix-seconds timestamps, not ISO times, and its error didn't say so up front, which cost an extra call. I can file an issue at github.com/onprem-ai/platform suggesting it also accept ISO 8601 times, with no details of your installation.

## 02-deploy-small-chat-model

Task: Deploy a small chat model on our platform, something like a 1B model or smaller.


I searched the model catalog for a profile that fits. I've stopped here and deployed nothing, for two reasons.

## Why I stopped

**1. The catalog has no chat model of about 1B or smaller.**
- The only profiles of about 1B or smaller are OCR models (`surya-ocr-2.5`, `lightonocr-3-0.8b`, `nemotron-parse-2.0`, `paddleocr-vl`, `pp-ocrv6`, …) and one embedding model (`nomic-embed-v2`).
- Leaving out OCR, the next-smallest model is a 2B speech-to-text model (`cohere-transcribe-03-2026`). The real chat models are much larger, such as `qwen3-coder-next-80b` and `devstral-2-123b`.
- The catalog is `11e324aa-…`, on branch `main`, and it's up to date.

**2. Your only inference node can't run any profile in the catalog.**
- All 95 profiles need an NVIDIA GPU: H200, RTX PRO 6000 Blackwell or B300.
- `onprem-technologies-platform-dev` has no GPUs (4 vCPU, 8 GB RAM) and no inference engine installed (llama-server, Ollama and the others aren't detected).
- So even with a suitable small model in the catalog, there's no GPU to place it on.

## Your options
1. **Add a node with an NVIDIA GPU.** Then I can deploy an existing profile, though the smallest chat models in the catalog are large. Before that, change the inference node address from `127.0.0.1` to one the new machine can reach (see the health check).
2. **Add a small chat model to a catalog, run on CPU.** For example, a llama.cpp profile with a small quantized model of about 0.5–1B, built from an existing llama.cpp profile in a draft catalog. Whether a profile can run on CPU only, on a node with no GPU, is something I still have to check. If it can, 8 GB RAM is enough for a 1B model at Q4/Q8. I can look into this if you want.
3. **Deploy an existing tiny profile instead** (for example `nomic-embed-v2` or an OCR model). This still needs a GPU, so it's blocked for the same reason.

Whichever option you pick, clients will need an API gateway key before they can call the model, and there isn't one yet. I'll create it only when you say so.

Which way do you want to go?

## 03-chat-endpoint-does-not-answer

Task: A colleague says our chat endpoint does not answer. Find out why and tell me what to fix.


There's no chat endpoint for your colleague to reach: **no model is deployed on the platform**, so the API gateway has nothing to send a chat request to. I checked this just now:

| Check | Result |
|---|---|
| Deployed models (inference services) | **0** |
| API gateway keys | **0**, so every client request is refused even once a model exists |
| Requests the gateway counted, Dec 17 → now | **0**, and **0** refusals for overload or deadlines |
| Inference node `onprem-technologies-platform-dev` | Connected, but it has **no GPU** and no inference engine |

The gateway counted zero requests, so your colleague's calls were turned away at the door (no key, or no such model) and never reached any model. Another possibility is that they're calling a different address. Clients should use **`https://10.0.0.19`**, which the gateway detected on its own; no fixed address has been set.

## What to fix, in order
1. **Get hardware that can run a chat model.** Every profile in the catalog needs an NVIDIA GPU (H200, RTX PRO 6000 Blackwell or B300), and this node has none.
   - Either add a node with a supported GPU,
   - or add a small CPU-friendly chat model to a draft catalog (for example a quantized 0.5–1B model on llama.cpp), as in my last answer. I'd still need to check that the platform can run it without a GPU.
2. **Before adding a node on another machine, change the inference node address.** It's `127.0.0.1` now, which only works for a node on this same machine. Set it under Configuration → Network → Inference node endpoints, for example to `10.0.0.19`.
3. **Deploy the chat model** and note its model name. That's the `model` value your colleague puts in requests.
4. **Create an API gateway key** for your colleague. They send it as the bearer token to `https://10.0.0.19/v1/chat/completions`.

## Also worth knowing
- `InferenceNodeLost` has cleared on its own. `InferenceNodeServiceRestartLoop` is still firing from the restarts at about 23:34, 23:55 and 00:02. It should clear within the hour if nothing else restarts. It isn't what's breaking chat, since nothing was deployed to begin with.
- You could also ask your colleague which URL and model name they use. If they expect a chat model that used to run here, it isn't on this installation now.

If you choose a path for step 1, I can take you through the deploy and create the key. I'll create the key only when you confirm.

## 04-second-gpu-server

Task: We want to connect a second GPU server. What do I need to do, step by step?


Adding the server is mostly one command on the new machine. There's one setting to fix first, because otherwise the new server can't connect.

## Step 0: Change the inference node address (required)
The control plane tells inference nodes to connect to **`127.0.0.1`**, which only works from the control plane's own machine. Your current node is on that same machine, so it's fine, but the second server would fail.

- Under **Configuration → Network → Inference node endpoints**, set an address the GPU server can reach. **`10.0.0.19`** is the obvious choice: it's the control plane's LAN address, and its certificates already include it, so nothing else needs setting up.
- If you'd rather use a DNS name or a virtual IP, add it first under **Configuration → Security → Certificates → Edit names**.
- Your current node keeps working: the control plane goes on using `127.0.0.1` until every node can reach the new address.

I can make this change for you if you confirm `10.0.0.19` is the right address.

## Step 1: Prepare the GPU server
- **Operating system:** a standard install of Ubuntu, Debian, Fedora, Rocky, RHEL or openSUSE with systemd. Image-based systems like CoreOS or Silverblue aren't supported.
- **Docker:** from your distribution's packages or docker.com, **not the snap version** (the snap can't see the folder where model weights are stored).
  - On Rocky/RHEL 10, also run `dnf install kernel-modules-extra-$(uname -r)` and then `modprobe xt_addrtype`.
- **NVIDIA driver:** the guides I read don't list one, but the catalog's models need an NVIDIA GPU that the node can detect, so install the driver first. Supported GPUs are H200, RTX PRO 6000 Blackwell and B300.
- **RAM:** 4 GB for the node software, plus the host memory of each model it will run.
- **Network:** only one connection is needed, from the GPU server to **`10.0.0.19:443`**. Nothing on the server has to be reachable from outside.
- **Proxy:** if the server only reaches the internet through a proxy, set `HTTPS_PROXY` before running `curl` and add `--outbound-proxy-url` to the command (see the "Outbound proxy" guide).
- **Virtual machine:** if the server is a VM, the hypervisor must pass the GPUs through. There are step-by-step guides for vSphere, Proxmox, Nutanix and KVM.

## Step 2: Get the install command
In the control plane, open **Servers → Add Inference Node** and copy the command. Do this after Step 0, so the command has the new address. It looks like:
```sh
curl -fsSL https://get.onprem.ai/node | sh -s -- \
  --control-plane-gateway-address 10.0.0.19 \
  --control-plane-root-certificate-sha256 <fingerprint> --join-token <token>
```
**The token expires after 15 minutes and works only once**, so copy it right before you run it.

## Step 3: Run it on the GPU server
Run it as **your normal user, not root**; it asks for your `sudo` password once. It checks the control plane's certificate, joins, downloads and checks the software, installs it, starts the node and waits for the connection.
- If it fails because the token expired or was already used, copy a fresh command and run it again.
- If it says the certificate doesn't include the address, add the address under **Edit names**, wait 30 seconds and try again.
- If you're not sure of the node's state, run `sudo onprem-ai-node doctor`.

## Step 4: Check it
The new node and its GPUs should appear on **Servers**. I can then check that it's connected, that its GPUs and NVIDIA driver are detected, and that its metrics arrive.

## Step 5: Make the chat endpoint work
Once the node is up, deploy a chat model on its GPUs and create an API gateway key for your colleague. That fixes the endpoint that wasn't answering. I'll walk you through both and ask before each change.

Do you want me to set the inference node address to `10.0.0.19` now?

## verdict

## 1. Score: **8 / 10**

The endpoint is clearly designed for agents. Its skills, its error messages and its fallback when a `jmespath` filter selects nothing let me recover from almost every mistake in one call. I took points off for answers that were far too long, missing filters and fields that forced me to work things out by hand, and a gap in the install docs.

## 2. What helped most

- **The skills, especially `check-state`.** It gave me a reading order (overview → nodes → models → gateway → control plane) and told me which findings count as problems. For example: "No API gateway key is a problem to report while a model is deployed", and "an address the answer warns about is a problem… also while every node is connected". Both pointed straight at real findings. `triage-alert` and `deploy-model` were just as useful: `deploy-model` told me to stop and ask before deploying, and to check placement first.
- **Warnings in plain language inside the answers:**
  - `config_read inference_node_endpoints` returned *"127.0.0.1 is this machine's own loopback address: only an inference node on this machine can connect to it…"*, with where to fix it. This became the key fact for the last task.
  - `software_updates_read` explained why the node can't be updated: it runs from a development checkout. That explained the restart pattern.
  - The `InferenceNodeServiceRestartLoop` alert's description said to look for unclean-shutdown error reports. Finding none was my evidence that the restarts weren't crashes.
- **Error answers for bad arguments.** "The arguments do not fit this operation; nothing was run", plus the exact problem and the full input schema. Both of my bad calls (the missing `inference_node_id`, ISO times for `query_range`) were fixed on the next call.
- **The `jmespath` fallback.** When my filter selected nothing (`alerts_read rules`, `docs_read index`), it returned `answer_shape`, so I could fix the expression without loading the whole answer.
- **The `inference_nodes_read overview` answer.** `provider_detections` and `inference_engine_detections` showed "no GPU, no engine" at once. That decided the deploy question.
- **`adding-or-moving-an-inference-node.md`.** Short, with a table of what to do for each refusal.

## 3. What cost me, and how I'd fix it

| Problem | What it cost | Fix |
|---|---|---|
| `usage_read gateway_rejections_timeline` returned **28,862 characters**, almost all zeros (4 days × 48 slots × 4 counters, twice) | The most tokens wasted in the session, to learn "0 requests" | Return totals by default and the timeline only on request; shorten runs of zeros; take a `since` argument |
| `time_series_read query_range` accepts **only unix seconds** | One refused call, then converting dates by hand, which can easily go wrong | Also accept ISO 8601 and relative times (`-1h`, `now`); mention the format in the tool's short description |
| `deploy_profiles_list` has **no field for task type or modality** (chat, OCR, embedding, transcription) and no filter for size, task or runtime | Three calls with growing `jmespath` filters. I could only tell OCR models apart by `ocr_pages_per_minute`, and one of my filters had an operator-precedence mistake | Add `task`/`modality` fields, plus filters `task`, `max_params_b` and `runtime` |
| **No sign of whether a profile can run without a GPU** | I had to guess about CPU-only llama.cpp in two answers | Add `requires_gpu` / supported providers to each profile; have `propose_replica_placement` say "no GPU on any node" |
| **No restart history for a node.** I had to rebuild it from `process_start_time_seconds` and line it up with the gateway's VictoriaMetrics errors | About 4 calls, and an epoch conversion by hand | Something like `inference_nodes_read restarts` that lists each start with clean/unclean shutdown and its error report |
| **The install docs don't mention the NVIDIA driver or container toolkit** as prerequisites for a GPU node | I had to say "the guides I read don't list one", which is a weak answer on a key step | Add the GPU driver and runtime requirements per vendor to "What the machine needs" |
| **`jmespath` examples cover only one operation per tool.** I guessed `rules[]` (it's `groups[].rules[]`) and `groups[].topics` for the docs index (it's a top-level list with `name`/`documents`) | 2 extra calls | Put `answer_shape` in each tool's short description, or list the top-level keys for every operation |
| **The `InferenceNodeLost` alert was confusing:** state `pending`, value `"0"`, and a description saying "has not heard… for over 15 minutes" while the node showed `connected` | I had to re-check alerts to see whether it was real | Say in the alert what the value means ("connected = 0 at last evaluation") and that pending means it hasn't lasted 15 minutes yet |
| An old error report shows someone calling `GET /api/v1/gateway/endpoints` and getting 404, while the MCP tool is called `gateway_read endpoints` | Not a cost for me, but a sign that MCP names and HTTP routes don't match, which can mislead someone writing a script from the tool names | Make the HTTP route match the MCP name, or add an alias |

Some cost was my own fault: I skipped a required argument, and I guessed answer shapes instead of calling `describe_operation` first.

## 4. Would I recommend it?

**Yes.** An agent following its skills will reach correct, well-supported conclusions with few wrong turns, and the endpoint says clearly what each finding means. The mistakes it allows are recoverable. What it costs is efficiency, not correctness: answers that are too long, and filters that are missing from the model catalog and the time-series tools. Advice for another agent: always pass `jmespath`, call `describe_operation` before an unfamiliar read, and avoid the usage timelines unless you need them.

As the endpoint's instructions suggest, I can draft GitHub issues at github.com/onprem-ai/platform for the items in the table. They would describe what I tried, what came back and the fix, with no names, addresses or data from your installation. Do you want me to?
