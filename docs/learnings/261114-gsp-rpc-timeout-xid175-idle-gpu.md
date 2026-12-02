# GPU Firmware Hang on an Idle GPU: Xid 175, Then "Requires Reset", Unnoticed for 44 Hours

> **Finding:** the GPU's firmware processor (GSP) stopped answering the driver while the
> GPU sat idle and cool. The driver raised **Xid 175** (GSP RPC timeout), then **Xid 154**
> (recovery action: GPU Reset Required). From then on every new GPU container failed
> with `nvml error: gpu requires reset`, and the running vLLM replicas hung on every
> real request while their `/health` kept answering 200. Nothing alerted: Xid 175 is in
> no alert rule, and Xid 154 is excluded on purpose. Inference was down about 44 hours
> before anyone looked.
>
> **Root cause:** a known, still-open GSP firmware bug on the RTX PRO 6000 Blackwell
> Workstation Edition (NVIDIA bug 6819883): the GSP hangs on an **idle** card as it steps
> down into a low P-state. Other operators report the same log line for line, one of them
> on our exact board and VBIOS. Our card stepped between P8 and P1 every 30 seconds for
> 31 days; the GSP died inside one of those steps. No driver up to 595.112.07 / 615.78.08
> fixes it.
>
> **Resolution:** a reboot cleared it; no PSU power cycle was needed. Prevention: lock the
> graphics clock (`nvidia-smi -pm 1` + `nvidia-smi -lgc 2300,2300`), so an idle card never
> leaves P1; another operator ran 50 days clean with the lock against a hang every ~3
> days without it. Detection: alert on Xid 175 and on the GPU's reset-required state, and
> judge a replica by a real completion, not by `/health`.

**Date:** 2026-11-14 14:38 UTC (fault), found and rebooted 2026-11-16
**Node:** `ai-9090fd` (single GPU, K3s + gpu-operator), ASUS Pro WS W680-ACE IPMI, BIOS 4101
**Hardware:** NVIDIA RTX PRO 6000 Blackwell Workstation Edition (PCI 01:00.0), VBIOS 98.02.81.00.07
**Software:** driver 595.71.05 (open kernel module), kernel 6.17.0-35-generic, NVIDIA
Container Toolkit 1.19.1, gpu-operator validator v25.3.4, GFD/device plugin v0.17.4
**Kernel command line:** `pcie_aspm=off pcie_port_pm=off pci=noaer nvidia-drm.modeset=0`
**Workloads:** vLLM `qwen38-27b-nvfp4`, `paddleocr-vl-1p6`; uptime 31 days at the fault

---

## Timeline (UTC)

| Time | Event |
|---|---|
| 2026-11-14 13:38–14:38 | GPU idle: 0 % use, at most 27 °C and 76 W (DCGM in VictoriaMetrics) |
| 14:38:38 | `NVRM: _kgspIsHeartbeatTimedOut: Heartbeat timed out ... diff 69170 timeout 5200` |
| 14:38:38 | Flood of `gpuHandleSanityCheckRegReadError_GH100: Possible bad register read: addr: 0xb830b0, regvalue: 0xbadf3200` |
| 14:39:04 | `watchdog: BUG: soft lockup - CPU#3 stuck for 26s! [cache_mgr_main]`: a `dcgm-exporter` thread, stuck in `osDevReadReg032` inside `nvidia.ko` |
| 14:39:08 | `NVRM: Xid (PCI:0000:01:00): 175, Timeout after 75s of waiting for RPC response from GPU0 GSP! Expected function 76 (GSP_RM_CONTROL)` |
| 14:39:12 | `NVRM: Xid (PCI:0000:01:00): 154, GPU recovery action changed from 0x0 (None) to 0x1 (GPU Reset Required)` |
| 14:39 → | `gpu-feature-discovery` enters CrashLoopBackOff (1,430 restarts by the reboot); vLLM replicas keep `Running` |
| 2026-11-16 ~10:00 | Found while investigating why the node's VIP looked down (it was not; see below) |
| 10:11 | `systemctl reboot`. Shutdown took 7.5 min: stopping workloads stuck on the dead GPU |
| 10:25 | Kernel up. NIC link only up at 10:30; node unreachable 10:11 → ~10:30 |
| after | `nvidia-smi` normal, 0 Xid, all gpu-operator and inference pods `Running`, a real chat completion in 0.12 s |

## Symptoms

- `gpu-feature-discovery` in CrashLoopBackOff, state `StartError`, no application logs:
  ```
  nvidia-container-cli.real: detection error: nvml error: gpu requires reset: unknown
  ```
  GFD is a victim. It restarts every few minutes, so it is the first pod to show the
  fault; any GPU container started after 14:39 fails the same way.
- `nvidia-smi -q`: `Product Brand: GPU requires reset`, `GPU Recovery Action: Reset`,
  most fields `GPU requires reset`. `nvidia-smi` still exits 0 and still shows memory
  used (87 GB), which looks like a healthy loaded GPU at a glance.
- **The silent part:** the vLLM pods stayed `Running` and ready. `/health` answered 200
  and `/v1/models` listed the model for the whole 44 hours. A real chat completion hung:
  no answer after 90 s. Kubernetes probes, the pod list and the UI all showed a healthy
  replica.
- The 24 May symptom list ([`260524-gpu-requires-reset-nvml-error.md`](260524-gpu-requires-reset-nvml-error.md))
  matches exactly; there the stuck pod was the inference replica, here GFD.

## Root cause

**Direct cause, certain:** the GSP stopped answering. Its heartbeat was 69 s late
against a 5.2 s timeout; a `GSP_RM_CONTROL` call waited 75 s (Xid 175). The memory
subsystem check the driver ran next failed too (`_kgspCheckIfMemsysError: ... 0x72`),
because it needs the GSP. The driver gave up and set the recovery action to Reset
(Xid 154). Driver 595 has no in-place recovery from this; on the open module the GSP
cannot be disabled.

**Why the GSP hung: the idle P-state step-down (known NVIDIA bug, web research 2026-11-16).**

NVIDIA developer forum thread
[376750](https://forums.developer.nvidia.com/t/deterministic-xid-120-gsp-kernel-panic-on-rtx-pro-6000-blackwell-under-sustained-cublas-workload-595-84/376750)
holds two reports that match ours line for line: heartbeat timeout, the `0xb830b0 /
0xbadf3200` flood, `kgmmuInvalidateTlb ... 0x65`, `_kgspCheckIfMemsysError 0x72`, Xid 175
after 75 s, Xid 154.

| | Ours (14 Nov) | simon328 (8 hangs, Aug–Nov) | pavelklymenko (2 hangs, Oct) |
|---|---|---|---|
| Board / VBIOS | 900-5G144-2200-000 / 98.02.81.00.07 | 900-5G144-0100-000 (Dell) / 98.02.52.00.03 | **900-5G144-2200-000 / 98.02.81.00.07** |
| State at onset | idle, 27 °C | idle every time, 37–46 °C | idle, 38 °C, 23 days uptime |
| GPU clients | dcgm-exporter, device plugin | one NVML poller | dcgm-exporter, device plugin, a CUDA probe |
| Drivers | 595.71.05 | 595.84, 610.57.04, 615.71.10 | 595.71.05, 595.91.07 |

simon328 found every hang about 20 s after the card's last piece of work: the moment an
idle card steps down out of P1. Our DCGM data shows the card doing exactly that every
30 seconds before the fault, about 2,900 times a day for 31 days:

```
14:36:15  180 MHz  10 W   (P8)
14:36:45 2610 MHz  75 W   (woken)
14:37:15  180 MHz  10 W
14:37:45 2610 MHz  74 W
~14:37:29 GSP stops answering
```

NVIDIA tracks it as internal bug 6819883 (related: 6818900, 6821987, 6699452); as of
October 2026 they could not reproduce it in the lab. No release notes up to 595.112.07 and
615.78.08 list a fix. In simon328's case the fault followed one physical board through slot
and chassis swaps; his second board never failed.

What our own evidence rules out:

| Candidate | Verdict | Evidence |
|---|---|---|
| Heat | Ruled out | 27 °C max in the hour before; 30-day max 76 °C |
| Power transients | Ruled out | 76 W max in the hour before; 30-day max 500 W |
| Sustained inference load (the NVIDIA/open-gpu-kernel-modules#1111 pattern) | Ruled out | 0 % use. The call that timed out was a control call, most likely DCGM's metrics poll, not compute |
| PCIe ASPM | Ruled out | `pcie_aspm=off pcie_port_pm=off` active |
| Known-bad early VBIOS | Ruled out | 98.02.81.00.07, not 98.02.52.00.2 |
| Consumer board signal integrity | Less likely | W680 workstation board, not the B760 of 26 May |
| ECC / memory fault | No evidence | No ECC Xid; the memsys check failed only because the GSP was gone |
| PCIe link error | **Cannot be ruled out** | `pci=noaer`: AER is not logged. After the fault `lspci` showed no error bits, link at 5 GT/s idle (Gen5 capable) |
| GSP firmware bug at the idle P-state step-down | **Root cause** | Line-for-line match with NVIDIA bug 6819883 reports, one on our exact board and VBIOS; the card stepped P8 ↔ P1 every 30 s |

The register value `0xbadf3200` is the same poison value named in the VBIOS entry of
`260526`: the GPU's internals stopped responding to register reads.

## Why it took 44 hours to notice

1. **Xid 175 is in no alert rule.** `GpuXidCritical` in
   `planes/control/alert-rules/gpu-health.yaml` lists the GSP codes 62, 119 and 120.
   Xid 175 is the code driver 595 raises for the same GSP RPC timeout, and it is not in
   the list. The GPU alert reference does not know it either.
2. **Xid 154 is excluded on purpose**, as "a symptom that follows the primary code".
   That holds only when the primary code is alerted. Here it was the only signal after
   an unalerted 175.
3. **The reset-required state itself is not checked.** `260524` recommended a periodic
   `nvidia-smi --query-gpu=reset_status.reset_required` check. It was not built.
4. **A replica's health is judged by `/health`.** vLLM's `/health` does not touch the
   GPU. A hung engine answered 200 for 44 hours.
5. The node's own `runtime-health` timer logged only "4 systemd unit(s) in failed
   state" every minute: no GPU check, no alert. Those four units (apply- and
   validate-host-config, boot-status, time-wait-sync) are unrelated to this incident.

## Recovery

A reboot was enough; the "WPR2 already up" state, where only a PSU power cycle helps
(GPU alert reference), did not occur.

- `nvidia-smi --gpu-reset` was not tried: it refuses while vLLM holds the GPU, and a
  reboot also restarts the stuck pods cleanly.
- Plan for a slow cycle: the shutdown took 7.5 minutes (processes stuck in the driver),
  and on this node the NIC link came up 5 minutes after the kernel. Total unreachable
  time about 19 minutes.
- After the reboot no redeploy was needed: the replicas came back by themselves.
  Verify with a real completion, not `/health`.

## Quick recognition

```bash
nvidia-smi --query-gpu=reset_status.reset_required --format=csv,noheader   # Yes = this incident
nvidia-smi -q | grep -E 'Product Brand|Recovery Action'                      # "GPU requires reset" / Reset
sudo grep -h 'NVRM: Xid' /var/log/kern.log*                                  # 175 then 154
kubectl -n gpu-operator get pods                                            # gpu-feature-discovery CrashLoopBackOff
kubectl get events -A | grep 'gpu requires reset'
```

## Prevention: lock the graphics clock

Applied on `ai-9090fd` on 2026-11-16 as `gpu-clock-lock.service` (source kept in
`/persistent/ops-notes/workarounds/`):

```bash
nvidia-smi -pm 1               # persistence mode; it was Disabled
nvidia-smi -lgc 2300,2300      # an idle card stays in P1, never steps down to P5/P8
```

- After: idle at P1, 2295 MHz, about 69 W (before: P8, 180 MHz, about 10 W). About 60 W
  more at idle; no cost under load, where the power cap limits the clock anyway.
- Evidence: simon328's card ran 50 days clean with the lock, against a hang every ~3 days
  without it. With the lock removed and nothing else changed, it hung again after 18.5 days.
  One operator's A/B, not proof, but the only workaround with data behind it.
- `-lgc` does not survive a reboot: it has to run from a unit at boot.

### Applying it on a node

The unit, as installed on `ai-9090fd`:

```ini
# /etc/systemd/system/gpu-clock-lock.service
[Unit]
Description=Lock GPU graphics clock (workaround: Blackwell GSP idle hang, NVIDIA bug 6819883)
After=nvidia-persistenced.service
Wants=nvidia-persistenced.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/bin/nvidia-smi -pm 1
ExecStart=/usr/bin/nvidia-smi -lgc 2300,2300
ExecStop=/usr/bin/nvidia-smi -rgc

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now gpu-clock-lock.service

# Check: an idle card must read P1, ~2295 MHz, persistence Enabled
nvidia-smi --query-gpu=pstate,clocks.gr,power.draw,persistence_mode --format=csv
# P8 / 180 MHz at idle means the lock is not active
```

The lock applies to the running GPU at once; the replicas keep serving. 2300 MHz is the
value from the forum A/B; the card's maximum is 3090 MHz, and under load the power cap
holds the clock below the lock anyway.

To undo: `ExecStop` releases the clock, but persistence mode stays on.

```bash
sudo systemctl disable --now gpu-clock-lock.service   # runs nvidia-smi -rgc
sudo nvidia-smi -pm 0
sudo rm /etc/systemd/system/gpu-clock-lock.service && sudo systemctl daemon-reload
```

On `ai-9090fd` the unit's source is kept in `/persistent/ops-notes/workarounds/`, which
survives an OS re-image; `/etc` does not. Until the OS image ships it, a re-imaged node
needs the unit installed again.

Did not help other operators: a lower power limit (300/400 W), cutting NVML polling to
almost nothing, another slot, PCIe Gen3, ASPM off, newer drivers (610, 615). GSP cannot be
disabled on Blackwell.

If it hangs again with the lock active, suspect the board (RMA), as in simon328's case.

## What follows

- **OS image:** ship the clock lock for RTX PRO 6000 Workstation nodes from
  `os/lib/nvidia.sh`, next to the Blackwell kernel settings.
- **Alerts:** add Xid 175 to `GpuXidCritical`. Alert on reset-required directly
  (`reset_status.reset_required`, or Xid 154 when no primary code fired), so the
  state is caught even when the primary code is a new one again.
- **Replica health:** a synthetic completion (one token, short timeout) per replica.
  `/health` stays the liveness probe; it does not prove the engine can answer.
- **GPU alert reference:** add Xid 175 to the GSP table, next to 119 and 120. Add this
  idle variant to the cascade: 175 → 154, no 62 or 79.
- **Evidence for next time:** `pci=noaer` leaves PCIe link errors unseen. Consider
  logging AER again on nodes with the flood behind them, or reading the root port's
  error counters periodically. Check the IPMI event log (SEL) at the time of a fault.
- **If it recurs:** run `nvidia-bug-report.sh` before rebooting (it can take 15 minutes
  against a dead GPU), check the clock lock was active, and post to thread 376750 for bug
  6819883. The power limit of the `260526` ladder did not help other operators with this
  idle variant. If a warm reboot leaves the GPU dead (`WPR2 already up`, `GSP-FMC 0xaff`),
  power-cycle through IPMI.

## Related

- [`260524-gpu-requires-reset-nvml-error.md`](260524-gpu-requires-reset-nvml-error.md):
  the same symptom, trigger unknown; its detection gap is still open
- [`260526-gpu-pcie-drop-recovery.md`](260526-gpu-pcie-drop-recovery.md): Xid 79 → 154 →
  GSP unresponsive; cause 6 (GSP firmware hang) and the escalation ladder
- [`260211-ssh-hang-pcie-gpu-errors.md`](260211-ssh-hang-pcie-gpu-errors.md): why
  `pci=noaer` is set
- [`260610-sglang-scheduler-degradation.md`](260610-sglang-scheduler-degradation.md):
  another engine that looked healthy while it was not
- GPU alert reference: `planes/control/backend/docs_content/concepts/gpu-alert-reference.md`
- NVIDIA forum thread 376750 (bug 6819883):
  https://forums.developer.nvidia.com/t/deterministic-xid-120-gsp-kernel-panic-on-rtx-pro-6000-blackwell-under-sustained-cublas-workload-595-84/376750
- NVIDIA/open-gpu-kernel-modules#1353 (idle GSP hang; FLR recovers), NVIDIA/open-gpu-kernel-modules#1242 (Xid 175)
- Node-local record: `/persistent/ops-notes/incidents/2026-11-14-gpu-gsp-timeout-xid175.md` on `ai-9090fd`
