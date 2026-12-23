---
title: Alert Coverage by Hardware
order: 5
description: Which alert rules exist, which hardware each applies to, and how coverage extends to new accelerator families.
---

## How coverage works

A rule fires only on a signal the hardware actually produces. There is no per-model configuration: a GPU without a capability never produces that signal, and its alerts simply never fire. No false alarms, nothing to turn off.

Three consequences worth knowing:

- **Absent never means zero.** A signal that does not exist for a GPU is missing entirely, not sent as zero. So "not supported" and "measured as healthy" can never be confused.
- **What only a client can correct raises no alert.** A client that closes its connection before the answer, or sends a wrong API gateway key, is counted (`onprem_ai_api_gateway_rejections_total`, by `reason`), but it is no fault of the platform.
- **Service-level alerts apply to every node**, whatever its GPUs: a test request walks the full serving path (control plane, API gateway, inference node, engine) for every deployed model, once per minute.

## Acknowledging and silencing an alert

An alert that is known and being handled need not keep showing as open. On the Alerts page, each active instance has two buttons (permission `alerts:write`, the Operator and Administrator roles):

- **Acknowledge**: "known, someone is on it". The instance sends no notifications and leaves the alert count while it is active. It ends by itself about 15 minutes after the alert resolves, so a new occurrence shows as new.
- **Silence**: no notifications for a fixed time (1 hour to 1 week), also when the alert resolves and fires again meanwhile.

Both carry the account and an optional note, show on the instance, and can be taken back at once. The expected alerts (the Watchdog) cannot be silenced: their notifications prove that alerting works. Agents do the same through MCP, `alerts_change` with the operations `acknowledge`, `silence` and `end_silence`.

## The matrix

| Alert family | GeForce 30xx / 40xx / 50xx | RTX 6000 Ada / RTX PRO 6000 | Datacenter (H100, H200, GH200, B200, B300, GB200, GB300) | DGX Spark | AMD / Apple today |
|---|---|---|---|---|---|
| Xid errors (fatal and watch tiers) | yes | yes | yes | yes | not applicable |
| ECC memory errors (fatal + early warning) | no (no ECC) | yes | yes | depends on the part | not applicable |
| Row remapping | no | varies by GPU | yes | no | not applicable |
| Temperature, thermal ramp, throttle | yes | yes | yes | yes | future |
| Memory (HBM) temperature | yes, where measured | yes | yes | yes, where measured | future |
| PCIe replay rate | yes | yes | yes | no (no PCIe slots) | future |
| NVLink early warning | bridged 3090 / 4090 only | no | yes | no | not applicable |
| Inference node memory pressure, CPU saturation, disk space | every inference node, every vendor | every | every | every (doubly: unified memory) | every |
| Model containers: out of memory, memory near its limit, restart loops | every node running models in containers | every | every | every | every |
| Model test requests, model serving, API gateway, silent node, silent GPU, alerting self-monitoring | every node | every | every | every | every |
| Undelivered or set-aside node events, error loops, restart loops | every node | every | every | every | every |
| Requests the control plane refused or failed | the control plane itself, whatever the hardware | | | | |

**Unified-memory note:** on DGX Spark, AMD AI Max, and Apple Silicon, the GPU's memory is the machine's memory. The inference node memory rule is the GPU-memory rule there, and it matters more than on a discrete-GPU node.

## The rule list

Every rule, by the group name the Alerts page shows. Each group is named for what to check when it fires, and every rule in it starts with that subject. "Hardware" says what can produce the signal.

### gpu-health

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| GpuTemperatureCritical | critical | Core temperature at or above 95C | Every GPU measuring temperature |
| GpuTemperatureWarning | warning | Core temperature at or above 90C | Every GPU measuring temperature |
| GpuEccUncorrectable | critical | Uncorrectable double-bit memory errors accumulated; the GPU must be serviced | GPUs with ECC |
| GpuEccCorrectableRateHigh | warning | Single-bit error rate sustained above 5/hour: cell degradation, predicts a double-bit error within days | GPUs with ECC |
| GpuRowRemapFailure | critical | The row remapper failed: no spare rows left, the GPU must be serviced | Ampere+ datacenter GPUs |
| GpuRowRemapPending | warning | A memory row remap pending for 30 minutes | Ampere+ datacenter GPUs |
| GpuThrottleSustained | warning | The GPU has been throttled for 30 minutes: thermal, power, or another hold reason | Every NVIDIA GPU |
| GpuThermalRampRateHigh | critical | Above 70C and rising more than 2C/minute: cooling failing or blocked | Every GPU measuring temperature |
| GpuXidCritical | critical | A hardware-fault Xid error code: the GPU needs a reset, some codes mean service or replacement | Every NVIDIA GPU |
| GpuXidWarning | warning | A watch-tier Xid code: not a dead GPU, a sign to act soon (a sustained single-bit rate predicts a double-bit error within days) | Every NVIDIA GPU |
| GpuHealthMonitorSilent | critical | The GPU health monitor stopped returning data for a GPU that still exists | NVIDIA, where the health monitor runs |
| GpuHealthMonitoringDown | warning | The GPU health monitoring should run on this node but does not: its exporter failed to start, and every signal it collects (Xid codes, PCIe replay, NVLink, memory temperature) is unwatched. The Servers page shows the reason; the node's error report carries the exporter's own error. Fix what the reason names and restart the node | NVIDIA, where the health monitor should run |
| GpuPcieReplayRateHigh | warning | The GPU-to-CPU link is retransmitting: reseat the GPU, check riser or backplane | GPUs on a PCIe slot |
| GpuNvlinkErrorRateHigh | warning | GPU-to-GPU link errors are growing — degradation before a link failure | GPUs with NVLink |
| GpuNvlinkLinkDown | warning | Fewer NVLink links are active than the GPU had in the last 7 days | GPUs with NVLink |
| GpuNvlinkFabricNotReady | critical | The NVLink fabric did not finish for 10 minutes: the fabric manager is not running or does not match the driver, and models cannot start on the GPU | NVSwitch systems (HGX, DGX) |
| GpuNvlinkFabricDegraded | warning | The NVLink fabric is unhealthy or has limited capacity | NVSwitch systems (HGX, DGX) |
| GpuMemoryTemperatureSustained | warning | Memory temperature held above 95C for 15 minutes | GPUs measuring memory temperature |

### inference-node-resources

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| InferenceNodeMemoryPressure | warning | More than 90% of the node's memory in use for 15 minutes | Every inference node |
| InferenceNodeCpuSaturated | warning | CPU above 95% for 30 minutes | Every inference node |
| InferenceNodeDiskSpaceLow | warning | A disk of the node has had less than 10% free for 15 minutes | Every inference node |
| InferenceNodeDiskSpaceCritical | critical | A disk of the node has less than 5% free | Every inference node |
| InferenceNodeDiskFilesExhausted | warning | A disk of the node has room for less than 5% more files for 15 minutes | Filesystems that count their files |

### inference-node-service

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| InferenceNodeLost | critical | The control plane has not heard from the node for 15 minutes. A restart for a software update you requested does not count until the node shows Update failed | Every node |
| InferenceNodeErrorLogRateHigh | warning | The node has logged more than 5 errors a minute for 15 minutes: something fails in a loop | Every node |
| InferenceNodeServiceRestartLoop | critical | The node's service started three or more times in an hour | Every node |
| InferenceNodeMachineRestarted | critical | The machine of an inference node restarted without a shutdown, from the first restart of a streak. It fires until an hour passes without another restart. The Status page shows "Machine restarted ×N while loading <model>" on the inference nodes lane, linked to the error report of the restarts | Every node |

### inference-node-events

An inference node keeps what happens on it as events on its own disk until the control plane has them: model events (a model changed phase, failed, or failed a health check), error reports, and software update notices. Each kind is delivered in order on its own, so these rules fire per kind.

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| InferenceNodeEventsDelayed | warning | A connected node says that it cannot deliver its events of one kind, and the oldest has waited 10 minutes to reach the control plane | Every node |
| InferenceNodeEventsStuck | critical | The same for over an hour: what happens on that node is not reaching the control plane, and it will not clear on its own | Every node |
| InferenceNodeEventSetAside | warning | The node found an event it can never send and set it aside so the rest keep flowing; an error report was generated for support | Every node |

### api-gateway-connection

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| InferenceNodeApiGatewayConnectionUnstable | warning | The connection between the API gateway and a node ended twice or more in 30 minutes | Every node |
| InferenceNodeApiGatewayConnectionStalled | critical | The connection is open but nothing answers over it | Every node |
| InferenceNodeApiGatewayDisconnected | critical | The node has had no connection to the API gateway for 2 minutes | Every node |
| ModelRequestsInterrupted | warning | Client requests failed because the connection ended under them | Every node |

### api-gateway

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| ApiGatewayConcurrentRequestLimitReached | warning | The API gateway has refused requests for 15+ minutes because an inference node already carries 2000 at once | Every node |
| ApiGatewayModelNotAvailable | warning | Clients have asked for a deployed model that no running replica can serve for 15+ minutes | Every node |
| ApiGatewayApiKeyChecksFailing | critical | The API gateway refuses requests because it cannot check their API gateway keys | Every node |
| ApiGatewayFirstTokenDeadlinesSustained | warning | Requests keep producing no first token within the deadline | Every node |
| ApiGatewayMetricsPushFailures | warning | The API gateway's metric samples are not reaching the metrics database | Every node |
| ApiGatewayReplicaSelectionFallback | warning | The API gateway is choosing replicas at random because its routing component cannot decide; an error report names the cause | Every node |

### model-serving

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| ModelNotRoutable | warning | A model has been running for 5 minutes but the API gateway does not route to it | Every node |
| ModelKvCacheUsageMissing | warning | The API gateway cannot read the model's KV cache usage | Every node |
| ModelStatusStale | warning | The node has not sent the model's status for 3 minutes | Every node |
| ModelHealthCheckSlow | warning | The model's health check has taken over 5 seconds for 3 minutes | Every node |
| ModelRequestErrorsSustained | warning | Over 10% of client requests to a model failed for 10 minutes | Every node |
| ModelVramAboveAllocated | warning | A model has used more GPU memory on a GPU than it was allocated there for 10 minutes | Every node |
| ModelContainerOutOfMemory | warning | A process of the model's container was killed for running out of memory in the last 15 minutes | Every node running models in containers |
| ModelContainerMemoryNearLimit | warning | The model's container has used more than 90% of its memory limit for 10 minutes | Containers with a memory limit |
| ModelContainerRestarting | warning | The model's container restarted at least 3 times in the last hour | Every node running models in containers |
| ModelStoppedAfterMachineRestarts | critical | The machine restarted three times in a row while one model was in the same step of its start, so the inference node no longer starts it. The model shows the headline "Stopped: machine restarts" and the alert fires until you restart the model or deploy it again | Every node |

### model-test-requests

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| ModelTestRequestsFailing | critical | Under 70% of the test requests to a model succeeded over 5 minutes, outside the 15 minutes after a restart or undeploy. A model that is still deploying gets no test request and stays quiet, however long its download takes. A model whose clients got answers in the same 5 minutes is busy, not down, and stays quiet too | Every node — the test request walks the full serving path |

### metrics-delivery

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| InferenceNodeMetricsSilent | critical | A node that sent metrics within the last hour has sent nothing for 5 minutes | Every node |
| GpuMetricsSilent | critical | One GPU stopped sending metrics while its node keeps sending them: the GPU fell off the bus or the driver lost it | Every node |

### alerting

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| Watchdog | info (expected) | Fires always, by design: the alerting heartbeat. Route it to a dead-man's-switch service that alarms when it stops | Alerting itself |
| MetricSamplesDropped | warning | The metrics database refused samples: alerts over the dropped metrics are blind | Alerting itself |
| AlertEvaluationErrors | warning | A rule failed to evaluate and can never fire until fixed | Alerting itself |
| AlertDeliveryFailures | warning | Firing alerts are not being sent as notifications | Alerting itself |
| AlertHistoryWriteFailures | warning | The alert history is losing entries | Alerting itself |

### control-plane-requests

Requests the control plane itself refused or failed, counted by who sent them (the control plane's own pages, a control plane API key, an agent through the MCP endpoint) and whether they signed in. Which requests are counted is the error trace policy, under **Configuration → Diagnostics → Error trace policy**; every built-in rule counts.

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| ControlPlaneRequestsRefusedForApiKey | warning | 5 or more requests with a control plane API key were refused on one command in 15 minutes: an integration keeps sending a request the control plane does not accept. Check the client that uses the key; each refusal has an error report | The control plane |
| ControlPlaneRequestsFailing | warning | The control plane failed a request from its own pages or from a control plane API key in the last 10 minutes. A defect: send the newest error report for that command to support | The control plane |
| ControlPlaneRequestsFailingSustained | critical | The same, without a break for 30 minutes: whatever depends on that command does not work | The control plane |
| ControlPlaneRequestsRefusedForAgent | info | 30 or more of an agent's calls were refused on one command in 15 minutes. Agents correct their calls from the refusal, so this is information, not a problem | The control plane |
| ControlPlaneRequestsRefusedForAgentSustained | warning | 100 or more of an agent's calls refused on one command in 15 minutes, for 15 minutes: an agent is stuck repeating a refused call. Stop it and read the refusal reasons in the audit log | The control plane |
| ControlPlaneRequestsFailingForAgent | warning | The control plane failed an agent's call in the last 10 minutes. A defect, not the agent's mistake: send the newest error report to support | The control plane |
| ControlPlaneRequestsAnonymous | info | 50 or more requests without a credential in 15 minutes: someone on the network is trying the control plane's addresses. The audit log names each source address | The control plane |
| ControlPlaneRequestsAnonymousHigh | warning | 500 or more in 15 minutes: the control plane is being scanned. Block the source addresses, or limit who can reach the control plane | The control plane |
| ControlPlaneRequestsRejectedCredentials | warning | 10 or more requests with a revoked, expired or unknown control plane API key, a wrong password or an ended session in 15 minutes: a client still uses an old key, or someone is guessing. The audit log names each source address | The control plane |
| ControlPlaneRequestsRejectedCredentialsHigh | critical | 200 or more in 15 minutes: someone may be guessing keys or passwords. Block the source addresses now | The control plane |

## What is not covered yet

Honest gaps, each with its reason:

- **AMD GPUs** — no hardware provider in the node yet. The design basis exists (the previous implementation read Vulkan and sysfs; the recorded AMD incidents are in the learnings). Until it lands, an AMD node gets every service-level, inference node, and alerting alert, and no GPU-specific ones.
- **Apple Silicon GPUs** — detection works; telemetry sampling is not implemented. Same coverage shape as AMD meanwhile.
- **Restarts of a model run without a container** (a direct-process engine) — restarts are statuses and error reports, not a series a rule can watch; containers are covered by ModelContainerRestarting.
- **Power draw against the GPU's limit** — power is measured, the limit is not.

See [the GPU alert reference](./gpu-alert-reference.md) for every Xid code, the early-warning thresholds, and the recovery ladders.
