---
title: Checking the platform's state
order: 37
description: Read the state of the platform or one part of it, in a fixed order: alerts and error reports, inference nodes and GPUs, models and their replicas, the API gateway, and the control plane itself, in the browser or over the API and MCP.
---

This guide answers "what is the state of the platform?" before a change, as a regular health check, or when nothing is known to be broken yet. It reads the areas in a fixed order, because an area further down often explains a problem higher up: a model that does not serve can be the result of an inference node that is not connected. Every step only reads.

**Agent skill:** `check-state` (the steps for an agent, in order). Installed version: `agent_skills_read`, operation `get`, `name` `check-state` (`POST /api/v1/agent-skills/get`). Source: [agent-skills/check-state/SKILL.md](https://github.com/onprem-ai/platform/blob/main/planes/control/backend/agent-skills/check-state/SKILL.md).

## Before you start

- **Read only the areas the question needs.** For "is the model up?", steps 1 and 3 are enough.
- **An agent or a program needs a control plane API key**: [Automation via APIs and CLI](../automation/apis-and-cli.md), "API access for an agent". A key with read permissions only is enough.
- **The live snapshots are what the pages show now.** `live_channels_read`, operation `list`, answers which snapshots there are and what each one holds.

## 1. The overview

1. **Open alerts.** The **Alerts** page, or `GET /api/v1/alerts/active` (`alerts_read`, operation `active`). Each alert has its `name`, `state` (`firing` or `pending`), `labels` and `active_at`. The Watchdog alert always fires, with `is_expected` true: it shows that alerting itself works, and it is not a problem.
2. **Errors the control plane recorded.** The **Error reports** page, or `error_reports_read`, operation `list`. Operation `overview` answers one short row for each report, and `get` one report in full.

## 2. Inference nodes

1. **Every inference node, its connection, and its host and GPU use.** The **Servers** page, or `live_channels_read`, operation `snapshot_inference_node_inventory`.
2. **Whether a node's metrics arrive.** `time_series_read`, operation `inference_nodes_list_latest_sample_times`. A node that is connected and has no recent sample has a problem with its metrics, not with its models.
3. **Its software version, and an update it can take.** `software_updates_read`, operation `inference_nodes`.
4. **The address the inference nodes connect to.** `config_read`, operation `inference_node_endpoints`.

## 3. Models and their replicas

1. **Every deployed model, the stage and the reason of each replica, and the availability of each model name.** The **Servers** and **APIs** pages, or `live_channels_read`, operation `snapshot_inference_service_inventory`. What a stage or an availability means is in [Deploying models](../models-and-deployments/deploying-models.md), "After you deploy".
2. **Model weights and images on each node, with the downloads in progress.** The **Downloads** page, or `live_channels_read`, operation `snapshot_model_artifact_inventory`.
3. **The test requests over time.** The **Status** page ([Getting Started](../getting-started.md), "Check Service Health"), or `service_uptime_read`, operation `timeline`.

## 4. The API gateway and its traffic

1. **The addresses clients use.** `gateway_read`, operation `endpoints`.
2. **Requests for each model now.** `live_channels_read`, operation `snapshot_api_gateway_sparklines`.
3. **Requests the API gateway refused.** `usage_read`, operation `gateway_rejections_timeline`. What a refusal means is in [How the Gateway Refuses Work](../../concepts/concurrency-and-overload.md).

## 5. The control plane itself

1. **Its version, and an update it can take.** The **Updates** page, or `software_updates_read`, operation `control_plane_machines`.
2. **Its certificates, and when they expire.** **[Configuration → Security → Certificates](/config/security#certificates)**, or `certificates_read`, operation `list`.
3. **Whether a license key for model downloads is stored.** `config_read`, operation `license_key`.

## How to check the result

The state is complete when each area you read has one of two answers: healthy, or what is wrong, with the control plane's own name and id for it (the alert's name, the error report's id, the inference node, the replica). An area whose command did not answer is not healthy: it is not read. Say so.

## Finish

- Write one line for each area you read, with what needs action first.
- For a problem you found, continue with the guide that goes deeper: [Finding out why an alert fires](./finding-out-why-an-alert-fires.md) for an alert; [Deploying models](../models-and-deployments/deploying-models.md), "When a replica fails", and [Model logs](../models-and-deployments/model-logs.md) for a model. An agent follows the skills `triage-alert` and `investigate-failing-model`.
- This procedure changes nothing, so there is nothing to clean up.
