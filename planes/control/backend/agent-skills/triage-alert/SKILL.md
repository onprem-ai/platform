---
name: triage-alert
description: >-
  Find out why an alert fires and what to do about it: the rule and its instances, the
  metrics and evidence behind it, the likely cause, and the next step for the operator.
  Use when the operator names a firing or pending alert, opens the agent from the Alerts
  page, or asks why a GPU, inference node or model is alerting.
metadata:
  task: a firing alert
  operations: alerts.active alerts.rules
---

## 1. Read the alert

- `alerts_read`, operation `rules`, limited to the firing rules and with their
  definitions (each rule's expression), or `alerts_read`, operation `active` for only
  the open instances.
- Note for each instance: the rule's group, its labels (inference node, GPU, inference
  service, replica) and since when it fires. The group name says what to check.
- The Watchdog alert always fires (the answer marks it as expected): it is the alerting
  heartbeat, never a problem.
- An instance that carries a silence is acknowledged or silenced: someone knows it. Say
  so, by whom, and with the note it carries.

## 2. Look up what the rule means

- Which rules exist and which hardware produces each signal:
  docs:concepts/alert-coverage.md. Find the rule under its group.
- For a GPU rule (Xid, ECC, row remapping, PCIe, NVLink, thermal, power): the matching
  section of docs:concepts/gpu-alert-reference.md. It holds the Xid decode table, the
  early-warning thresholds and the recovery ladder. Read only the section of this alert.
- For a slow or failing request (time to first token, timeouts, refusals):
  docs:concepts/long-requests-and-timeouts.md and docs:concepts/concurrency-and-overload.md.
  Which reason it is, and for which model or API gateway key: `usage_read`, operation
  `gateway_unsuccessful_requests_timeline`.

## 3. Collect the evidence

- Query the rule's expression over a window that starts before the alert began
  (`time_series_read`, operation `query_range`), and show the operator one chart of it
  when your client can draw one.
- Look for related failures in the same window: `error_reports_read`, operation
  `overview`, and the audit log (`audit_log_read`, operation `list`) for a change just
  before the alert (a deploy, a restart, a settings change).
- For one model: what the replica printed at the alert's time (`logs_read`, operation
  `read`, with the replica's id), its deployment log (`logs_read`, operation
  `list`), its containers (`inference_nodes_containers_read`, operation `inspect`) and
  the processes on its GPUs
  (`inference_nodes_compute_devices_read`, operation `inspect_processes`).
  docs:guides/models-and-deployments/model-logs.md says where each log is.

## 4. Answer

- What fires, where (by the control plane's ids and names), since when, and the
  evidence, in a few lines.
- The likely cause, and how sure you are. Say what would confirm it.
- The next step, and who does it. A step on the machine itself (a GPU reset, a reboot,
  a cable) is the operator's: give it as the reference document writes it, and never
  pretend you can run it. A step in the control plane (restart a replica, move a model
  to another GPU) is yours only after the operator confirms it.
- When the operator agrees the alert is known and handled, acknowledge it:
  `alerts_change`, operation `acknowledge`, with the instance's labels as the read answered
  them and a note that names the cause and the next step. Only after the operator confirms.
