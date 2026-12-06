---
name: check-state
description: >-
  Answer "what is the state of ..." for the platform or one part of it: the control
  plane, inference nodes and their connections, GPUs, models and their replicas,
  downloads, the API gateway and its traffic, alerts, errors, certificates and software
  versions. Use when the operator asks for an overview, a health check, or the state of
  one part, before any change and when nothing is known to be broken yet.
---

What the Status page shows for people is in docs:guides/getting-started.md ("Check Service
Health"); what the agent may do is in docs:guides/devops-agent/using-the-devops-agent.md.

Read only the areas the question needs, in this order: an area further down often
explains a problem higher up. Every command below only reads. Start with the live
snapshot of an area: it is what the operator's pages show now.

## 1. The overview

- Open alerts: `alerts_read`, operation `active`. The Watchdog alert always fires
  (`is_expected` true): it is not a problem.
- Errors the control plane recorded: `error_reports_read`, operation `list`.
- What each live snapshot holds: `live_channels_read`, operation `list`.

## 2. Inference nodes

- Every inference node, its connection and its live host and GPU use:
  `live_channels_read`, operation `snapshot_inference_node_inventory`.
- Whether a node's metrics arrive: `time_series_read`, operation
  `inference_nodes_list_latest_sample_times`.
- Its software version and an update it can take: `software_updates_read`, operation
  `inference_nodes`.
- Where the inference nodes connect to (the control plane's address for them):
  `config_read`, operation `inference_node_endpoints`.

## 3. Models and their replicas

- Every deployed model, each replica's stage and reason, and each model name's
  availability: `live_channels_read`, operation `snapshot_inference_service_inventory`.
- Model weights and images on each node, with downloads in progress:
  `live_channels_read`, operation `snapshot_model_artifact_inventory`.
- The test requests over time: `service_uptime_read`, operation `timeline`.
- What a stage or an availability means: docs:guides/models-and-deployments/deploying-models.md
  ("After you deploy").

## 4. The API gateway and its traffic

- The addresses clients use: `gateway_read`, operation `endpoints`.
- Requests per model now: `live_channels_read`, operation
  `snapshot_api_gateway_sparklines`.
- Requests the gateway refused: `usage_read`, operation `gateway_rejections_timeline`.
  What a refusal means: docs:concepts/concurrency-and-overload.md.

## 5. The control plane itself

- Its version and an update it can take: `software_updates_read`, operation
  `control_plane_machines`.
- Its certificates and when they expire: `certificates_read`, operation `list`.
- Whether a license key for model downloads is stored: `config_read`, operation
  `license_key`.

## 6. Answer

- One line per area you read: healthy, or what is wrong, by the control plane's names
  and ids. Put what needs action first.
- For a problem you found, name the skill that goes deeper: `investigate-failing-model`
  for a model, `triage-alert` for an alert.
