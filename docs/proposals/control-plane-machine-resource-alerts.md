# Control plane machine resource alerts: memory, CPU, disk

Status: proposed, for discussion; not built. It adds new structures: a new compose
service, new scraped metric families, and a new alert group (CLAUDE.md, extend before
adding).

## Problem

The alert rules watch memory, CPU and disk only on inference nodes
(`alert-rules/inference-node-resources.yaml`). Nothing watches the control plane
machine itself. The control plane machine holds every durable state component:
PostgreSQL, object storage, VictoriaMetrics. When its disk fills, PostgreSQL stops
accepting writes, VictoriaMetrics goes read-only below its free-space limit (100 MB
by default) and stops recording the alert history, and object storage refuses error
report packages. When its memory runs out, the kernel's OOM killer picks a container,
which can be PostgreSQL. None of this raises an alert today, and the first sign is a
failed request.

The control plane also does not collect the data for such alerts.
`victoria-metrics-scrape.yaml` scrapes only VictoriaMetrics, vmalert and
Alertmanager. The control plane's own process measurements
(`onprem_ai_control_plane_resident_memory_bytes` and its family) are per process and
go only into error report packages, never into VictoriaMetrics.

## The facts, and where they live today

| Fact | Existing home | Why it does not fit |
|---|---|---|
| The machine's memory, CPU, filesystems | `onprem_ai_inference_node_*` | Written by the lifecycle manager, keyed by `inference_node_id`. A control plane machine is not an inference node, and a machine with both roles would answer only for the node role. |
| The backend process's memory and CPU | `onprem_ai_control_plane_resident_memory_bytes`, `..._cpu_seconds_total` | One process, not the machine. Written only into error report packages. |
| VictoriaMetrics' own free disk space | `vm_free_disk_space_bytes` (already scraped) | Covers only the VictoriaMetrics data volume. Read by the new rules where it is the same fact, see D4. |
| VictoriaMetrics' available memory | `vm_available_memory_bytes` (already scraped) | The memory limit the process may use, not the memory that is free. |
| The machine's identity | `control_plane_nodes` (`control_plane_node_id`, `hostname`) | A record, not a trend. The new series carry these as labels. |

So the measurement is new. The alert group is new too, because its subject (the
control plane machine) has no group yet.

## Decisions proposed

### D1. Who measures: three alternatives

**A1. The upstream Prometheus node exporter, as a compose service (recommended).**
`prom/node-exporter`, hash-pinned like every image, scraped by the existing
`onprem_ai_control_plane_self` job. This is the familiar pattern every operator and
developer knows, and it answers the cold read's questions (time span, MemAvailable,
`f_bavail`) by its own published semantics.

- Hardened like `machine-address-detector`: not root, `read_only: true`,
  `cap_drop: [ALL]`, `no-new-privileges`, no published port, on the internal network
  only. The render gate refuses the service without these settings.
- No host mounts. Inside a container, `/proc/meminfo`, `/proc/stat` and
  `/proc/pressure/*` show the whole machine (the control plane sets no container
  memory or CPU limit, and runs no lxcfs). The filesystems are seen through the state
  volumes, mounted read-only at `/holds/<volume>`: `postgres-data`,
  `object-storage-data` (or `garage-data`), `victoria-metrics-data`,
  `vmalertmanager-data`. `statfs` on a mount point reads no file in it.
- Only four collectors: `--collector.disable-defaults --collector.meminfo
  --collector.cpu --collector.filesystem --collector.pressure`, and
  `--collector.filesystem.mount-points-include=^/holds/`.
- Cost: one more image to pin and update under the 7-day rule. Its families are
  `node_*`, not `onprem_ai_*`, the same way the alerting group already reads `vm_*`,
  `vmalert_*` and `alertmanager_*`.

**A2. The control-plane backend measures, in its liveness push.** It reads
`/proc/meminfo` and `/proc/stat`, and `statfs` on the state volumes, and pushes
`onprem_ai_control_plane_machine_*` families once a minute. No new service and no new
image. Costs: the backend, which answers the network, must mount the database and
object storage volumes; every backend instance on a machine writes the same series;
the CPU percent is our own definition, and a minute-wide sample misses short peaks.

**A3. Our own small Go program**, built like `machine-address-detector`. Same shape
as A1, with `onprem_ai_*` names, but code that we write, test and keep, for what the
node exporter already does.

Recommendation: A1. A2 is the one to pick if a new image is not acceptable.

### D2. Which machine: labels set when the stack is rendered

Each control plane machine scrapes its own node exporter, so the static target
`node-exporter:9100` is the same on every machine. The compose renderer adds two
labels to that target from `machine.env`: `control_plane_node_id` (the identity, the
same id as `control_plane_nodes`) and `hostname` (the name an operator reads). A
renamed machine starts a new series at the next install or update; the id stays.

### D3. The alert group `control-plane-machine-resources`

One file, `planes/control/alert-rules/control-plane-machine-resources.yaml`, subject prefix
`ControlPlaneMachine` (added to `GROUP_ALERT_PREFIXES` in `test_alert_rules.py`).
Thresholds follow the inference node rules where the signal is the same.

| Alert | Severity | Expression (shortened) | For |
|---|---|---|---|
| ControlPlaneMachineMemoryPressure | warning | `node_memory_MemAvailable_bytes / node_memory_MemTotal_bytes < 0.10` | 15m |
| ControlPlaneMachineMemoryCritical | critical | same, `< 0.05` | 5m |
| ControlPlaneMachineCpuSaturated | warning | `1 - avg by (control_plane_node_id, hostname) (rate(node_cpu_seconds_total{mode="idle"}[5m])) > 0.95` | 30m |
| ControlPlaneMachineDiskSpaceLow | warning | `node_filesystem_avail_bytes / node_filesystem_size_bytes < 0.10` | 15m |
| ControlPlaneMachineDiskSpaceCritical | critical | same, `< 0.05`, or `vm_free_disk_space_bytes < 2 * vm_free_disk_space_limit_bytes` | 5m |
| ControlPlaneMachineDiskFilesExhausted | warning | `node_filesystem_files_free / node_filesystem_files < 0.05` | 15m |
| ControlPlaneMachineMetricsSilent | warning | `up{service="node-exporter"} == 0`, or the series absent | 10m |

- Memory reads MemAvailable, not "used": page cache the kernel can free is not
  pressure (`docs/learnings/260720-paddleocr-node-memory-eviction-cascade.md`).
- CPU is the busy share of all cores over 5 minutes, held for 30 minutes: a long
  backup or a database vacuum must not page.
- A disk alert fires per state volume, and its text names what the volume holds
  (the database, object storage, the metrics database, alert notifications), from
  the mount point. When several volumes share one disk, several instances fire, and
  the Alerts page counts the rule once.
- `MetricsSilent` closes the gap the cold read named: a measurement that stopped
  must not look healthy. The Watchdog covers the case where VictoriaMetrics or vmalert
  itself is down.

The operator text names the machine by `{{ $labels.hostname }}`, and the next step:
for disk, the error report and metrics retention settings on the Configuration page,
then more storage; for memory and CPU, the container list of the machine
(`docker stats`, since the control plane has no page for its own containers; see
Open questions).

### D4. Documents and tests in the same change

- `victoria-metrics-scrape.yaml`: the node exporter target, with its labels.
- `planes/control/compose.yaml` and `deploy/compose.template.yaml`: the service.
- `contracts/metrics.md`: a section "Scraped from third-party exporters" that lists
  the `node_*` families the rules read, beside the `vm_*` ones.
- `docs/architecture/metrics-and-observability.md`: the group in the rule set list.
- `docs_content/concepts/alert-coverage.md`: the group's rules.
- `test_alert_rules.py`: the file, the prefix, and a test that every rule in the group
  joins nothing and names `hostname`.

## The cold reads

Excerpts tested: the metric families of A2 (`onprem_ai_control_plane_machine_*` with
labels `control_plane_node_id`, `hostname`, `device`, `holds`), and the six alert
names of D3 without `MetricsSilent`. Each went to a fresh agent.

- Families: read correctly as the whole machine, MemAvailable, `f_bavail`, and as read
  only. Gaps: the CPU time span and scale, whether the values come from the container
  or the host, duplicate series from two backend instances on one machine, and a
  stopped writer that looks healthy. A1 answers the first two by the node exporter's
  published semantics, D2 removes the duplicates, `MetricsSilent` answers the last.
  The `holds` label was read as a role, maybe with several values in one string; D1
  uses one mount point per volume instead.
- Alert names: every job (RAM almost full, CPU 100% for 30 minutes, database disk 97%
  full, no free inodes) went to the right alert. Misreadings: "Files" as file
  descriptors, "Pressure" as Linux PSI. Both names are the inference node group's own
  (`InferenceNodeMemoryPressure`, `InferenceNodeDiskFilesExhausted`); see Open
  questions. "ControlPlane" was read once as a Kubernetes control plane; the product
  vocabulary keeps it.

## Costs and risks

- One more container on the control plane machine (about 15 MB of memory).
- One more image under the supply-chain policy (A1).
- A machine with both roles gets alerts from both groups for the same disk. They
  name different subjects and different next steps, so both stay.
- Kubernetes: a cluster has its own node monitoring; there the service is left out
  and the rules see no series. `MetricsSilent` then fires only if the target is
  configured, so the target is configured only where the service runs.

## Open questions

- E1. Rename "Files" to "Inodes" in both groups
  (`InferenceNodeDiskInodesExhausted`, `ControlPlaneMachineDiskInodesExhausted`), or
  keep the existing word for consistency.
- E2. Add PSI-based memory and CPU rules (`node_pressure_*`, collected anyway), which
  measure stalls directly, beside or instead of the percentage rules.
- E3. A Servers-page card for the control plane machine (memory, CPU, disk), read from
  the same series. A UI change, open.
