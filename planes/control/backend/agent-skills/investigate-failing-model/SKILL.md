---
name: investigate-failing-model
description: >-
  Find out why a deployed model does not serve, fails requests, or is slow: its
  replicas' stages and reasons, error reports, logs, containers, GPU processes and
  metrics, then the likely cause and the next step. Use when the operator says a model
  is down, unavailable, degraded, failing, stuck deploying, slow, or giving errors.
---

What each replica stage and availability means is in docs:guides/models-and-deployments/deploying-models.md
("After you deploy"). Read it first when a stage is unclear. Which log holds what is in
docs:guides/models-and-deployments/model-logs.md.

## 1. Where it stands

- `inference_services_read`, operation `list` (or `get` for one service): each
  replica's stage, its reason, and its error report id when it has one.
- The model's test requests over time: `service_uptime_read`, operation `timeline`.
- Open alerts on its inference nodes and GPUs: `alerts_read`, operation `active`. For a
  firing alert, follow the skill `triage-alert`.

## 2. What the control plane recorded

- Error reports for the model's service and replicas: `error_reports_read`, operation
  `list`, then `get` by id.
- What changed just before it broke (a deploy, a restart, a settings change):
  `audit_log_read`, operation `list`.

## 3. The replica itself

- Its log: the deployment log and the model's own output
  (docs:guides/models-and-deployments/model-logs.md says which is which). Find the deployment log with
  `logs_read`, operation `list`, and search it with operation `read`, like grep:
  `pattern` (for example `error|Traceback|out of memory`), `ignore_case`,
  `context_lines`, `tail_lines`. Never read a long log whole. The log of a start is
  readable when the start has finished; until then `list` answers `readable` false
  with the reason.
- Its containers: `inference_nodes_containers_read`, operation `inspect`: state, exit
  code, out of memory, restarts.
- What runs on its GPUs: `inference_nodes_compute_devices_read`, operation
  `inspect_processes`. A process that is not the replica's may hold the GPU memory.
- Its load: query its metrics (`time_series_read`, operation `list_names` for the names,
  then `query`).

## 4. Slow, not down

- Requests that wait or are refused: docs:concepts/concurrency-and-overload.md.
- Long requests and time limits: docs:concepts/long-requests-and-timeouts.md.
- Which replica a request reached: docs:concepts/replica-routing.md.
- To measure speed, or to make it faster: the skill `optimize-model`.

## 5. Answer

- What fails, where (by the control plane's ids), since when, and the evidence.
- The likely cause, how sure you are, and what would confirm it.
- The next step. A step in the control plane (retry or restart a replica, redeploy,
  move the model to other GPUs) runs only after the operator confirms. A step on the
  machine itself is the operator's: say so.
