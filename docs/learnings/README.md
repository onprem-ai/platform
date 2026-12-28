# Learnings

Incident records: what broke, the root cause, and the fix — kept as the
evidence base for the GPU stability rules and the operator docs. A learning
describes one incident on real hardware. It is evidence, not a design: the
current design lives in `docs/architecture/`, and the alert rules built on
this evidence live in `planes/control/alert-rules/`.

The failure-mode reference that ties these together — every Xid class, the
early-warning thresholds, the recovery ladders — is served in the product
documentation:
[`GPU Alert Reference`](../concepts/gpu-alert-reference.md),
with the per-hardware coverage matrix in
[`Alert Coverage by Hardware`](../concepts/alert-coverage.md).

## GPU and host stability

| Learning | What it records |
|---|---|
| [260526-gpu-pcie-drop-recovery.md](260526-gpu-pcie-drop-recovery.md) | Xid 79, GPU fell off the bus: root cause (PCIe ASPM), the recovery ladder |
| [260524-gpu-requires-reset-nvml-error.md](260524-gpu-requires-reset-nvml-error.md) | GPU wedged, needs reset, all workloads blocked |
| [261114-gsp-rpc-timeout-xid175-idle-gpu.md](261114-gsp-rpc-timeout-xid175-idle-gpu.md) | GSP firmware hang on an idle GPU (Xid 175 → 154), NVIDIA bug 6819883: vLLM `/health` stayed 200, unalerted for 44 hours. The clock-lock workaround and the case for alerting on 175 and on reset-required |
| [260211-ssh-hang-pcie-gpu-errors.md](260211-ssh-hang-pcie-gpu-errors.md) | PCIe AER error flood hangs the whole machine (soft hang) |
| [pci_noaer_verification.md](pci_noaer_verification.md) | Verification of the `pci=noaer` workaround for the AER flood |
| [260521-nvidia-driver-version-mismatch.md](260521-nvidia-driver-version-mismatch.md) | Unattended-upgrades silently replaced the driver; every GPU container failed |
| [260216-rtl8127-pcie-power-state.md](260216-rtl8127-pcie-power-state.md) | A PCIe NIC's power-state bug on the same bus as the GPUs |
| [260720-gpu-fan-hub-alphacool-es-guardian.md](260720-gpu-fan-hub-alphacool-es-guardian.md) | Passive server-edition cards depend on chassis airflow; fan topology |

## Workload stability on GPU nodes

| Learning | What it records |
|---|---|
| [260610-sglang-scheduler-degradation.md](260610-sglang-scheduler-degradation.md) | Engine looked healthy, throughput collapsed 510 → 0.3 tok/s |
| [260713-paddleocr-vlm-ram-oom-vram-restart-deadlock.md](260713-paddleocr-vlm-ram-oom-vram-restart-deadlock.md) | RAM OOM kill, then a permanent VRAM restart deadlock |
| [260720-paddleocr-node-memory-eviction-cascade.md](260720-paddleocr-node-memory-eviction-cascade.md) | One OOM cascaded into node-wide memory eviction |
| [260718-amd-vi-iommu-nccl-p2p-hang.md](260718-amd-vi-iommu-nccl-p2p-hang.md) | AMD: IOMMU + NCCL peer-to-peer hang; `iommu=pt` fixes it (confirmed again on a four-GPU Ubuntu server, 2026-11-21) |
| [261109-engines-exceed-their-gpu-memory-budget.md](261109-engines-exceed-their-gpu-memory-budget.md) | vLLM told 83.58 GiB held 86.3 GiB under load, whatever the booking: the case for a hardware booking and an engine booking, measured at the peak |
| [261125-baked-kernel-cache-sigill-intel-core.md](261125-baked-kernel-cache-sigill-intel-core.md) | vLLM died at start with no traceback (`Failed core proc(s): {}`): SIGILL (`trap invalid opcode`) on an Intel Core node, most likely from kernel caches baked into the image on another CPU. Read the kernel log first; not memory, not the driver |

## Monitoring-pipeline stability

| Learning | What it records |
|---|---|
| [260713-victoriametrics-label-limit-silent-metric-drop.md](260713-victoriametrics-label-limit-silent-metric-drop.md) | VictoriaMetrics silently dropped all container metrics for 12+ days; the alerts that caught it fired into a no-op receiver. The case for monitor-the-monitor rules |
| [260926-stuck-software-update-notice-blocked-node-reports.md](260926-stuck-software-update-notice-blocked-node-reports.md) | One report the node could never send held every error report behind it for 15 hours, logged every 5 seconds, alerted nowhere. The case for set-aside, per-kind streams, and the reporting alerts |

## Container engine and SELinux

| Learning | What it records |
|---|---|
| [261104-podman-update-blocked-by-selinux.md](261104-podman-update-blocked-by-selinux.md) | SELinux refused Podman's socket (`var_run_t`) to the container admission control, so an update from the UI on Podman failed at once. The case for testing every path a container takes to the engine, on each engine |
| [261120-selinux-nnp-transition-noise-control-plane-keeper.md](261120-selinux-nnp-transition-noise-control-plane-keeper.md) | The keeper's `NoNewPrivileges=yes` made SELinux log a `docker` denial every 30 seconds, while every service was healthy. How to tell a harmless `nnp_transition` denial from a fault, by the `SYSCALL` record with the same serial |
| [261228-control-plane-install-on-rocky-10-3-podman.md](261228-control-plane-install-on-rocky-10-3-podman.md) | The 5.10.8 install failed on Rocky Linux 10.3 with Podman and SELinux: the socket not started, secrets labelled `var_lib_t`, Rocky's own `/run/secrets` mount breaking read-only containers, health checks only in OCI images, and a firewalld reload cutting Podman's name server. Each fault hid the next |

## Releases and updates

| Learning | What it records |
|---|---|
| [261124-update-paths-cover-only-inference-nodes.md](261124-update-paths-cover-only-inference-nodes.md) | The update path records applied only to inference nodes, `update_through` had never held a rule, and a strict reader refused a whole record for one unknown field, so the first control plane step (5.7.0 to 5.7.1 to 5.8.0) could not be published. The case for the release server naming the next update |
| [261126-data-move-under-the-release-before.md](261126-data-move-under-the-release-before.md) | The 5.8.0 data move failed four times on a real machine (5.6.0 to 5.7.1 to 5.8.0) after green tests: a missing compose variable, the release before's keeper taking a moved lock, compose keeping containers whose secret files moved (`Could not find the file / in container`), and the new keeper in the old unit's sandbox. An update runs half under the release before; e2e from the same tree cannot show it |
| [261126-every-update-restarted-the-control-plane-a-minute-later.md](261126-every-update-restarted-the-control-plane-a-minute-later.md) | After every update from the pages said "healthy", the control plane stopped serving for about a minute: the update job brings the release up with its own compose program, the keeper's start ran `compose up` again with the machine's, and the two give six services another configuration digest, so they and their dependents were recreated. The keeper's start now keeps a control plane that runs |

## Connectivity between the planes

The first entry is research gathered before building, not an incident: it
records what others hit, so the design avoids it.

| Learning | What it records |
|---|---|
| [261010-websocket-tunnel-pitfalls.md](261010-websocket-tunnel-pitfalls.md) | What breaks a long-lived WebSocket tunnel with TLS inside: inspecting and stripping proxies, idle timeouts, edge reloads, library limits, missing TLS key updates in Go, reconnect storms. Each with our countermeasure |
| [261103-proxy-ban-reconnect-burst.md](261103-proxy-ban-reconnect-burst.md) | A customer's reverse proxy banned a node's IP for one hour: a shared per-IP rate limit, then 12 retries in one second that ignored the 429. The case for honoring `Retry-After` and one reconnect policy for every loop |
