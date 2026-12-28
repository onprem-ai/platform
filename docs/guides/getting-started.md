---
title: Getting Started
order: 1
description: First steps: log in, deploy a model from a catalog, watch the download, and send your first request.
---

onprem.ai is a self-contained platform. It deploys and serves AI models on your own hardware. It runs fully on-premises. No cloud dependency. No data leaves your network.

## Log In

Open the address your administrator configured. Log in with your operator account.

An administrator sees every account under **Configuration → Access → Users**: how it signs in, whether it is an administrator, and when it last signed in. **Deactivate** stops an account at once: it is signed out, cannot sign in again, and its control plane API keys stop working. **Reactivate** undoes it. You cannot deactivate your own account, or the only active administrator. **Set password** gives a local account a new password, or its first one: an account made with the recovery commands has none. It signs the account out of every browser; its control plane API keys keep working.

To change your own password, open the account menu at the bottom of the navigation menu and choose **Change my password**. Enter your current password (an account without one yet skips it) and the new one twice: at least 12 characters. Your other browser sessions are signed out; this one stays signed in. An account that signs in with single sign-on changes its password at the identity provider.

## Deploy Your First Model

1. Open the **Configuration → Catalogs** tab.
2. Pick a model. The card shows the VRAM and disk space it needs.
3. Deploy the model: choose its replicas, on one or more inference nodes. See [Deploying models](models-and-deployments/deploying-models.md).
4. Open the **Downloads** page. The model weights stream to each node's disk. The page shows the progress.
5. When the service is ready, it appears on the **Models** page.

The deploy checks the GPUs you chose against the model's requirements and its GPU memory against what is free, and says what deserves a second look.

## Send Your First Request

1. Open the **APIs** page. It shows the endpoint URL, your API gateway keys, and a curl example for each model.
2. Or use the **Playground** page. It sends real requests through the same gateway.

Set `max_tokens` on every request. Keep it as small as your use case needs. A smaller declared value lets the model serve more requests in parallel. See [How the Gateway Refuses Work](../concepts/concurrency-and-overload.md).

## Check Service Health

Open the **Status** page. It shows each model's uptime, day by day, with the models that need attention first.

The control plane sends a small real test request through the gateway for every deployed model, once per minute. A green bar means the full chain serves: control plane, gateway, inference node, engine. A failed check shows its complete reason.

- **Blue** segments are planned maintenance. After a deploy, restart, or undeploy, failed checks until the model answers again (at most 30 minutes) do not count against its uptime.
- **Striped** segments are a model's first start, while it loads its weights.
- The **response time** bar under each model shows how long the test request took (p50, p80, p95).
- The **Events** rows line up with the bars: deploys, redeploys, restarts, outages, model failures, and GPU and inference node alerts. Click a segment with dots to see what happened. A GPU event can show the GPU's readings at that moment.

## Where to Go Next

- **Servers**: every inference node, its GPUs, and its live resource use.
- **Error reports**: failure packages the platform collected for you.
- **Usage**: request and token usage per model and per API gateway key.
- **Settings → MCP access**: control plane API keys for automation and agents, and **Copy instructions for my AI agent** to connect your own agent without creating a key; [Automation via APIs and CLI](automation/apis-and-cli.md) explains the HTTP API, its OpenAPI document (`/api/v1/openapi.json`), the MCP endpoint and the command line.
- **Documentation**: the rest of this manual.
