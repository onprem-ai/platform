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
| GpuEccUncorrectable | critical | The GPU has counted uncorrectable memory errors. The GPU keeps the count over restarts | GPUs with ECC |
| GpuEccCorrectableRateHigh | warning | More than 5 correctable memory errors per hour, measured over the last hour, for 10 minutes | GPUs with ECC |
| GpuRowRemapFailure | critical | The GPU signals that the replacement of a faulty memory row failed | Ampere+ datacenter GPUs |
| GpuRowRemapPending | warning | A memory row remap pending for 30 minutes | Ampere+ datacenter GPUs |
| GpuThrottleSustained | warning | The GPU has given a reason for holding its clocks down for 30 minutes: a temperature limit, a power limit or a clock setting. An idle GPU does not count | Every NVIDIA GPU |
| GpuThermalRampRateHigh | critical | Above 70C, and more than 10C warmer within 5 minutes | Every GPU measuring temperature |
| GpuXidCritical | critical | The GPU's last Xid error code is one the GPU alert reference lists as a hardware fault | Every NVIDIA GPU |
| GpuXidWarning | warning | The GPU's last Xid error code is one the GPU alert reference lists as one to watch | Every NVIDIA GPU |
| GpuHealthMonitorSilent | critical | The inference node has got no health data for a GPU for 2 minutes. The state of the GPU itself is not measured | NVIDIA, where the health monitor runs |
| GpuHealthMonitoringDown | warning | The node gives the state of its GPU health monitoring as failed. While it does not run, Xid codes, PCIe replays, NVLink errors and memory temperatures are not collected. The Servers page shows the reason | NVIDIA, where the health monitor should run |
| GpuPcieReplayRateHigh | warning | More than 0.5 PCIe replays per second for 5 minutes | GPUs on a PCIe slot |
| GpuNvlinkErrorRateHigh | warning | New NVLink errors in every 10-minute window for 10 minutes | GPUs with NVLink |
| GpuNvlinkLinkDown | warning | Fewer NVLink links are active than the GPU had in the last 7 days | GPUs with NVLink |
| GpuNvlinkFabricNotReady | critical | The driver gives an NVLink fabric state other than completed for 10 minutes | NVSwitch systems (HGX, DGX) |
| GpuNvlinkFabricDegraded | warning | The driver gives the NVLink fabric health as unhealthy or limited capacity | NVSwitch systems (HGX, DGX) |
| GpuMemoryTemperatureSustained | warning | Memory temperature at 95C or more for 15 minutes | GPUs measuring memory temperature |

### inference-node-resources

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| InferenceNodeMemoryPressure | warning | More than 90% of the node's memory in use for 15 minutes | Every inference node |
| InferenceNodeCpuSaturated | warning | CPU above 95% for 30 minutes | Every inference node |
| InferenceNodeDiskSpaceLow | warning | A disk of the node has had less than 10% free for 15 minutes | Every inference node |
| InferenceNodeDiskSpaceCritical | critical | A disk of the node has less than 5% free | Every inference node |
| InferenceNodeDiskFilesExhausted | warning | A disk of the node has had less than 5% of its file entries (inodes) free for 15 minutes | Filesystems that count their files |

### inference-node-service

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| InferenceNodeLost | critical | The control plane has not heard from the node for 15 minutes. A restart for a software update you requested does not count until the node shows Update failed | Every node |
| InferenceNodeErrorLogRateHigh | warning | The node has logged more than 5 errors a minute for 15 minutes | Every node |
| InferenceNodeServiceRestartLoop | critical | The start time of the node's service changed three or more times in an hour | Every node |
| InferenceNodeMachineRestarted | critical | The machine of an inference node restarted without a shutdown, from the first restart of a streak. It fires until an hour passes without another restart. The Status page shows "Machine restarted ×N while loading <model>" on the inference nodes lane, linked to the error report of the restarts | Every node |

### inference-node-events

An inference node keeps what happens on it as events on its own disk until the control plane has them: model events (a model changed phase, failed, or failed a health check), error reports, and software update notices. Each kind is delivered in order on its own, so these rules fire per kind.

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| InferenceNodeEventsDelayed | warning | A connected node's attempts to deliver its events of one kind fail, and the oldest has waited 10 minutes | Every node |
| InferenceNodeEventsStuck | critical | The same, and the oldest has waited over an hour | Every node |
| InferenceNodeEventSetAside | warning | The node set aside an event it classified as impossible to deliver and wrote an error report for it | Every node |

### api-gateway-connection

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| InferenceNodeApiGatewayConnectionUnstable | warning | The connection between the API gateway and a node ended twice or more in 30 minutes | Every node |
| InferenceNodeApiGatewayConnectionStalled | critical | Two or more reads of an engine's metrics page through the node's connection got no answer in time within 2 minutes | Every node |
| InferenceNodeApiGatewayDisconnected | critical | A connected node's own status has shown no connection to the API gateway for 2 minutes | Every node |
| ModelRequestsInterrupted | warning | Client requests were running when the connection ended, and failed with it | Every node |

### api-gateway

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| ApiGatewayConcurrentRequestLimitReached | warning | The API gateway has kept refusing requests for 15 minutes because an inference node already carried 2000 at once | Every node |
| ApiGatewayModelNotAvailable | warning | The API gateway has kept refusing requests for a deployed model for 15 minutes because no running replica could take them | Every node |
| ApiGatewayApiKeyChecksFailing | critical | The API gateway has kept refusing requests for 5 minutes because it could not check their API gateway keys | Every node |
| ApiGatewayFirstTokenDeadlinesSustained | warning | Requests keep producing no first token within the deadline | Every node |
| ApiGatewayMetricsPushFailures | warning | The API gateway's attempts to write its metrics to the metrics database have kept failing for 15 minutes | Every node |
| ApiGatewayReplicaSelectionFallback | warning | The API gateway has picked replicas at random for 5 minutes because its routing component gave no usable choice; an error report has the reason | Every node |

### model-serving

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| ModelNotRoutable | warning | A model has been running for 5 minutes but the API gateway does not route to it | Every node |
| ModelKvCacheUsageMissing | warning | The API gateway cannot read the model's KV cache usage | Every node |
| ModelStatusStale | warning | The newest status of a model from a connected node is more than 3 minutes old | Every node |
| ModelHealthCheckSlow | warning | The model's health check has taken over 5 seconds for 3 minutes | Every node |
| ModelRequestErrorsSustained | warning | More than 10% of the requests to a model, test requests included, ended with an HTTP 5xx status or broke off, for 10 minutes | Every node |
| ModelVramAboveAllocated | warning | A model has used more GPU memory on a GPU than it was allocated there for 10 minutes | Every node |
| ModelContainerOutOfMemory | warning | The kernel killed a process of the model's container because memory ran out, in the last 15 minutes | Every node running models in containers |
| ModelContainerMemoryNearLimit | warning | The model's container has used more than 90% of its memory limit for 10 minutes | Containers with a memory limit |
| ModelContainerRestarting | warning | The model's container restarted at least 3 times in the last hour | Every node running models in containers |
| ModelStoppedAfterMachineRestarts | critical | The machine restarted three times in a row while one model was in the same step of its start, so the inference node no longer starts it. The model shows the headline "Stopped: machine restarts" and the alert fires until you restart the model or deploy it again | Every node |

### model-test-requests

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| ModelTestRequestsFailing | critical | Under 70% of the test requests to a model succeeded over 5 minutes. It does not fire within 15 minutes after a restart or undeploy, for a model that is still deploying, or for a model whose clients got successful answers in the same 5 minutes | Every node — the test request walks the full serving path |

### metrics-delivery

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| InferenceNodeMetricsSilent | critical | The metrics database has no CPU sample of a node from the last 5 minutes, but has one from the hour before. The cause is not measured | Every node |
| GpuMetricsSilent | critical | The metrics database has no temperature sample of a GPU from the last 5 minutes, but has one from the hour before. The cause is not measured, and neither is whether the node's other samples arrive | Every node |

### alerting

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| Watchdog | info (expected) | Fires always, by design: it shows that alert rules are evaluated. Route it to a dead-man's-switch service that alarms when it stops | Alerting itself |
| MetricSamplesDropped | warning | The metrics database refused samples. They are missing in charts and in the alerts that read them | Alerting itself |
| AlertEvaluationErrors | warning | The evaluation of a rule failed. A failed evaluation gives no result | Alerting itself |
| AlertDeliveryFailures | warning | Attempts to hand firing alerts on for notification failed | Alerting itself |
| AlertHistoryWriteFailures | warning | Entries of the alert history could not be written and were dropped | Alerting itself |

### control-plane-requests

Requests the control plane itself refused or failed, counted by who sent them (the control plane's own pages, a control plane API key, an agent through the MCP endpoint) and whether they signed in. Which requests are counted is the error trace policy, under **Configuration → Diagnostics → Error trace policy**; every built-in rule counts.

| Rule | Severity | What it means | Hardware |
|---|---|---|---|
| ControlPlaneRequestsRefusedForApiKey | warning | 5 or more requests with a control plane API key were refused on one command in 15 minutes. Each answer contains the reason | The control plane |
| ControlPlaneRequestsFailing | warning | A request from the control plane's own pages or with a control plane API key ended with an HTTP 5xx status in the last 10 minutes. Send the newest error report for that command to support | The control plane |
| ControlPlaneRequestsFailingSustained | critical | The same in every 10-minute window for 30 minutes | The control plane |
| ControlPlaneRequestsRefusedForAgent | info | 30 or more calls through the MCP endpoint were refused on one command in 15 minutes. This is information | The control plane |
| ControlPlaneRequestsRefusedForAgentSustained | warning | 100 or more calls through the MCP endpoint refused on one command in 15 minutes, for 15 minutes. The audit log has the refusal reasons | The control plane |
| ControlPlaneRequestsFailingForAgent | warning | A call through the MCP endpoint ended with an HTTP 5xx status in the last 10 minutes. Send the newest error report to support | The control plane |
| ControlPlaneRequestsAnonymous | info | 50 or more requests without a credential in 15 minutes. The audit log names each source address | The control plane |
| ControlPlaneRequestsAnonymousHigh | warning | 500 or more in 15 minutes. If you do not know a source address, block it, or limit who can reach the control plane | The control plane |
| ControlPlaneRequestsRejectedCredentials | warning | 10 or more requests with a revoked, expired or unknown control plane API key, a wrong password or an ended session in 15 minutes. The audit log names each source address | The control plane |
| ControlPlaneRequestsRejectedCredentialsHigh | critical | 200 or more in 15 minutes. Look up the source addresses in the audit log now | The control plane |

## What is not covered yet

Honest gaps, each with its reason:

- **AMD GPUs** — no hardware provider in the node yet. The design basis exists (the previous implementation read Vulkan and sysfs; the recorded AMD incidents are in the learnings). Until it lands, an AMD node gets every service-level, inference node, and alerting alert, and no GPU-specific ones.
- **Apple Silicon GPUs** — detection works; telemetry sampling is not implemented. Same coverage shape as AMD meanwhile.
- **Restarts of a model run without a container** (a direct-process engine) — restarts are statuses and error reports, not a series a rule can watch; containers are covered by ModelContainerRestarting.
- **Power draw against the GPU's limit** — power is measured, the limit is not.

See [the GPU alert reference](./gpu-alert-reference.md) for every Xid code, the early-warning thresholds, and the recovery ladders.
