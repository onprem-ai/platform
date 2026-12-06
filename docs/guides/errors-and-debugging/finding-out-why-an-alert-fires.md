---
title: Finding out why an alert fires
order: 38
description: Work on a firing or pending alert, from the rule and its instances, through what the rule means and the evidence behind it, to the likely cause and the next step, in the browser or over the API and MCP.
---

An alert says that a rule's condition holds for an inference node, a GPU, a model or the platform itself. This guide goes from the alert to its likely cause and the next step. It does not repeat what each rule means: that is in the concepts, which step 2 names. Where an alert is sent (Teams, email, a webhook) is in [Alert notifications](../integrations/alert-notifications.md).

**Agent skill:** `triage-alert` (the steps for an agent, in order). Installed version: `agent_skills_read`, operation `get`, `name` `triage-alert` (`POST /api/v1/agent-skills/get`). Source: [agent-skills/triage-alert/SKILL.md](https://github.com/onprem-ai/platform/blob/main/planes/control/backend/agent-skills/triage-alert/SKILL.md).

## Before you start

- **You know which alert you work on**: its name, or the inference node, GPU or model it is about.
- **An agent or a program needs a control plane API key**: [Automation via APIs and CLI](../automation/apis-and-cli.md), "API access for an agent". Every step below only reads.
- **The Watchdog alert always fires**, with `is_expected` true. It shows that alerting itself works. It is never a problem.

## 1. Read the alert

1. Open the **Alerts** page. Over the API or MCP: `GET /api/v1/alerts/rules` (`alerts_read`, operation `rules`) with `state` set to `firing`, and `include_definitions` set to `true` for each rule's `expression` and `description`. Operation `active` answers only the open instances.
2. Write down, for each instance of the rule: the rule's group, the instance's `labels` (the inference node, the GPU, the inference service, the replica) and `active_at`, the time since which it is active. The group's name says what to check.

## 2. Look up what the rule means

1. Find the rule under its group in [Alert Coverage by Hardware](../../concepts/alert-coverage.md): which rules exist, and which hardware produces each signal.
2. For a GPU rule (Xid, ECC, row remapping, PCIe, NVLink, temperature, power), read the section of this alert in the [GPU Alert Reference](../../concepts/gpu-alert-reference.md): the Xid table, the early-warning thresholds and the steps to recover.
3. For a slow or failing request (time to first token, time limits, refusals), read [Long Requests and Timeouts](../../concepts/long-requests-and-timeouts.md) and [How the Gateway Refuses Work](../../concepts/concurrency-and-overload.md).

## 3. Collect the evidence

1. **The rule's expression over time.** Query the `expression` from step 1 over a window that starts before `active_at`: `time_series_read`, operation `query_range`. Operation `list_names` answers the metric names. The curve shows whether the value rose slowly, jumped, or comes and goes.
2. **Related failures in the same window.** The **Error reports** page, or `error_reports_read`, operation `list`.
3. **A change just before the alert** (a deploy, a restart, a changed setting). The **Audit** log, or `audit_log_read`, operation `list`.
4. **For an alert about one model**: the replica's log ([Model logs](../models-and-deployments/model-logs.md)), and the processes on its GPUs: `inference_nodes_compute_devices_read`, operation `inspect_processes`.

## How to check the result

- You can say what fires, where (with the control plane's names and ids), since when, and which evidence shows it.
- You can name the likely cause, how sure you are, and what would confirm it.
- After the cause is removed, the alert leaves the answer of `alerts_read`, operation `active`. An alert that stays is not solved, or has a second cause.

## Finish

- **Name the next step, and who does it.** A step in the control plane (restart a replica, move a model to another GPU) is done on its page or with its command. An agent does it only after the operator confirms it.
- **A step on the machine itself** (a GPU reset, a reboot, a cable, a driver) is the system administrator's work. Give it as the reference writes it. An agent never says that it can do such a step.
- This procedure changes nothing, so there is nothing to clean up.
