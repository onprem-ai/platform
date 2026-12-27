---
name: check-state
description: >-
  Answer "what is the state of ..." for the platform or one part of it: the control
  plane, inference nodes and their connections, GPUs, models and their replicas,
  downloads, the API gateway and its traffic, alerts, errors, certificates and software
  versions. Use when the operator asks for an overview, a health check, or the state of
  one part, before any change and when nothing is known to be broken yet.
metadata:
  task: the state or health of the platform
---

Read only the areas the question needs, in this order: an area further down often
explains a problem higher up. Every command below only reads.

## 1. The overview

- Whether the control plane is ready: `control_plane_read`, operation `status`.
- Open alerts: `alerts_read`, operation `active`. The Watchdog alert always fires (the
  answer marks it as expected): it is not a problem.
- Errors the control plane recorded: `error_reports_read`, operation `overview`.

## 2. Inference nodes

- Every inference node, its connection, its GPUs and its inference engines:
  `inference_nodes_read`, operation `overview`.
- **Connected** proves only the connection a node holds. **Connection degraded**: its
  message names what fails and the fix. "Next control plane connection": the node is lost
  at its next restart, report it first. After a change of a certificate, an address or a
  port, read the overview again 2 minutes later.
- How busy they are now (CPU, memory, disk, each GPU, each model's containers):
  `inference_nodes_read`, operation `live_use`.
- Whether a node's metrics arrive: `time_series_read`, operation
  `inference_nodes_list_latest_sample_times`.
- Its software version and an update it can take: `software_updates_read`, operation
  `inference_nodes`.
- Where the inference nodes connect to (the control plane's address for them):
  `config_read`, operation `inference_node_endpoints`. An address the answer warns about
  is a problem to report, also while every node is connected: it blocks the next
  inference node.

## 3. Models and their replicas

- Every deployed model, each replica's stage and reason, and whether it serves:
  `inference_services_read`, operation `overview`.
- Model weights and images on each node, with downloads in progress:
  `inference_nodes_model_artifacts_read`, operation `overview`.
- Each model's uptime and when it was not operational: `service_uptime_read`, operation
  `overview`. What happened (outages, lost connections, alerts, deploys):
  `service_uptime_read`, operation `timeline_events`.
- What a stage or an availability means: docs:guides/models-and-deployments/deploying-models.md
  ("After you deploy").

## 4. The API gateway and its traffic

- The addresses clients use: `gateway_read`, operation `endpoints`.
- Whether clients can call it at all: `api_gateway_read`, operation `keys_list`. No
  API gateway key is a problem to report while a model is deployed or about to be:
  every client request is refused without one.
- Requests and tokens per model now: `usage_read`, operation `live_traffic`.
- Requests without a usable answer, by reason, model and API gateway key: `usage_read`, operation
  `gateway_unsuccessful_requests_timeline`. What each reason means and who acts on it:
  docs:guides/inference-api/api-overview.md ("Every request without a usable answer").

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
