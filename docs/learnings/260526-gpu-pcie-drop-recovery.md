# GPU PCIe Drop — Xid 79 Root Cause Analysis and Recovery

**Date:** 2026-05-26
**GPU:** NVIDIA RTX PRO 6000 Blackwell (PCI 01:00.0, device 0x2bb1, serial 1795125094817)
**Motherboard:** ASUS PRIME B760-PLUS D4 (Intel 700 series)
**Kernel:** 6.17.0-23-generic
**Driver:** 595.71.05 (open kernel module)
**Node:** Single-GPU node running K3s + gpu-operator

## Incident Timeline

| Time | Event |
|------|-------|
| ~17:00 | Inference workload running (`qwen3-coder-next-nvfp4` via vllm/kserve) |
| 17:08:03 | `Xid 79: GPU has fallen off the bus` — instantaneous, no precursor |
| 17:08:03 | `Xid 154: GPU recovery action → Node Reboot Required` |
| 17:08:03 | 495+ consecutive `rpcSendMessage failed` — GSP unresponsive |
| 17:08–17:36 | gpu-operator pods crash-loop, inference pod fails to start |
| 17:36 | Driver reload attempted — `NVRM: No NVIDIA GPU found` (repeated) |
| 17:36 | PCIe remove/rescan failed — GPU did not re-enumerate |
| ~17:49 | Node rebooted |
| ~17:50 | GPU recovered, all pods healthy, nvidia-smi working |

## Symptoms

1. `nvidia-smi` returns exit code 6: `Unable to determine the device handle for GPU0: Unknown Error`
2. GPU-operator pods crash-loop: `nvidia-container-cli.real: detection error: nvml error: unknown error`
3. GPU still visible on PCIe bus (`lspci` shows device), but driver can't communicate
4. No PCIe AER errors recorded (AER reporting is disabled via `pci=noaer`)

## Root Cause Analysis

### Primary suspect: PCIe ASPM during Gen1↔Gen5 link retrain

The GPU was under active inference load when it dropped. The crash was
instantaneous — no thermal events, no power events, no correctable error
precursors in the logs.

**Evidence pointing to PCIe link-layer failure:**

1. **ASPM is at "default" policy (not disabled).** Blackwell GPUs have a
   documented issue where PCIe Active State Power Management causes "Surprise
   Link Down" during link speed transitions between Gen1 (idle) and Gen5 (load).
   The root port suspends during link retrain, causing the GPU to become
   inaccessible. Source: `voipmonitor/rtx6kpro` troubleshooting documentation.

2. **RTX 6000 Blackwell PCIe Gen5 instability is known.** Multiple independent
   reports (OXMIQ multi-GPU build, NVIDIA Developer Forums) document PCIe Gen5
   instability on Blackwell GPUs. One builder had to force Gen4 to get stability
   with multiple cards.

3. **Kernel 6.17.0-23 is untested territory.** A confirmed kernel regression
   (Ubuntu bug 2152037) shows kernel 6.8.0-111 causes Xid 79 on RTX PRO 5000
   Blackwell under load — 6.8.0-110 was unaffected. The regression was in PCIe
   correctable error handling. Kernel 6.17 may have similar issues.

4. **`pci=noaer` masks diagnostics.** In the Ubuntu bug report, the crash
   sequence was: PCIe correctable RxErr → Xid 79 → Xid 154. With `noaer` on
   our system, we can't see whether correctable errors preceded the crash.

5. **Consumer motherboard.** The ASUS B760-PLUS D4 is a consumer board. PCIe
   Gen5 signal integrity may be marginal for a 600W GPU — server/workstation
   boards have better PCIe trace routing and retimer support.

### Not the cause: ACPI BIOS errors

The `ACPI BIOS Error: PEG1.PEGP._DSM.USRG AE_ALREADY_EXISTS` errors appear on
every boot. This is a **known cosmetic BIOS bug** affecting Intel 600/700/800
series motherboards with NVIDIA GPUs. The `_DSM` method (Device Specific Method)
for GPU power management has a bug in the ACPI tables where it tries to create
a buffer field that already exists. It does not affect GPU functionality.
Reported across ASUS ROG STRIX Z790-E, ASUS TUF B760M, Gentoo/Arch/Ubuntu
forums. Fix requires a BIOS update from ASUS.

### Not the cause: thermal or power

GPU was at 32°C after reboot (cool). No HW Thermal Slowdown or HW Power Brake
events. Power draw at 18W idle (600W cap). No thermal/power events logged
before the crash.

## Recovery Procedure

### Step 1: Try driver reload (usually fails for Xid 79)

```bash
# Undeploy inference workloads
kubectl delete inferenceservice <name> -n inference

# Force-delete ALL gpu-operator DaemonSet pods (each label = separate command)
kubectl delete pod -n gpu-operator -l app=nvidia-dcgm-exporter --grace-period=0 --force
kubectl delete pod -n gpu-operator -l app=nvidia-device-plugin-daemonset --grace-period=0 --force
kubectl delete pod -n gpu-operator -l app=gpu-feature-discovery --grace-period=0 --force
kubectl delete pod -n gpu-operator -l app=nvidia-operator-validator --grace-period=0 --force
kubectl delete pod -n gpu-operator -l app=nvidia-container-toolkit-daemonset --grace-period=0 --force

# Immediately unload modules
sleep 2
sudo rmmod nvidia_uvm nvidia_drm nvidia_modeset nvidia

# Reload
sudo modprobe nvidia && nvidia-smi
```

**Note:** `kubectl delete` with multiple `-l` flags uses AND logic. Each label
selector must be a separate command.

### Step 2: If modprobe fails — try PCIe rescan

```bash
echo 1 | sudo tee /sys/bus/pci/devices/0000:01:00.0/remove
sleep 2
echo 1 | sudo tee /sys/bus/pci/rescan
```

### Step 3: If rescan fails — reboot required

```bash
sudo reboot
```

After reboot:
- GPU-operator DaemonSet pods auto-start and re-discover the GPU
- Inference services must be manually redeployed via the UI

## Post-Reboot Verification

After reboot, verify GPU health:

```bash
# GPU detected and functional
nvidia-smi

# Check PCIe link (Gen1 at idle is NORMAL — GPU power-saves)
sudo lspci -vvv -s 01:00.0 | grep LnkSta
# Expected: Speed 2.5GT/s (downgraded), Width x16
# This is normal — GPU scales to Gen5 under load

# Verify via nvidia-smi
nvidia-smi -q | grep -A4 'PCIe Generation'
# Max: 5, Current: 1 (at idle — normal)

# Check for zero ECC/replay errors
nvidia-smi -q | grep -E 'Replays|Remapped|Retired'

# ACPI errors are cosmetic — ignore these
sudo dmesg | grep 'PEG1.PEGP._DSM'
# Known BIOS bug, not related to Xid 79
```

## Fix Applied: Disable PCIe ASPM in OS image

Added `pcie_aspm=off pcie_port_pm=off` to `os/lib/nvidia.sh` →
`/etc/kernel/cmdline.d/50-nvidia-blackwell.conf`. This matches the existing
AMD node config in `os/lib/amd.sh` which already had these parameters.

Full parameter set after fix:
```
pcie_aspm=off pcie_port_pm=off pci=noaer nvidia-drm.modeset=0
```

**To apply on the running node** (before next OS image build):
```bash
# Edit grub directly
sudo sed -i 's/^GRUB_CMDLINE_LINUX_DEFAULT=.*/GRUB_CMDLINE_LINUX_DEFAULT="pcie_aspm=off pcie_port_pm=off pci=noaer nvidia-drm.modeset=0 console=tty0 console=ttyS0,115200n8"/' /etc/default/grub
sudo update-grub
sudo reboot
```

## Comprehensive Cause List: GPU Xid 79 / "Fallen Off Bus"

Based on extensive research across NVIDIA forums, GitHub issues, kernel bug
reports, and hardware troubleshooting guides. Categorized by likelihood for
our specific setup (RTX PRO 6000 Blackwell, ASUS B760, single GPU, Linux).

### 1. PCIe Link Power Management (ASPM) — HIGH RISK ✓ APPLIES TO US

**What:** Active State Power Management causes the PCIe root port to suspend
during GPU link speed transitions (Gen1↔Gen5). If the GPU is transitioning
from idle (Gen1) to load (Gen5) when the root port enters low-power state,
the link drops and the GPU becomes inaccessible.

**Evidence:** Documented by voipmonitor/rtx6kpro, multiple NVIDIA forum users,
and StackOverflow answers specifically for Blackwell GPUs. The fix
`pcie_aspm=off pcie_port_pm=off` is the most commonly cited solution.

**Our status:** ASPM was at "default" policy (not disabled). **Fixed in this
commit** by adding the kernel parameters.

Sources:
- voipmonitor/rtx6kpro troubleshooting (GitHub)
- StackOverflow: "NVRM: RmInitAdapter failed: Xid 79"
- NVIDIA/open-gpu-kernel-modules#1010 (Gen1 fallback on B760)
- Arch Linux Forums: "[Solved] Nvidia GPU has fallen off the bus"

### 2. Kernel Regression — HIGH RISK ✓ APPLIES TO US

**What:** Specific kernel versions introduce PCIe handling regressions that
cause Xid 79 under sustained GPU compute load. The crash sequence is:
PCIe correctable RxErr → Xid 79 → Xid 154.

**Evidence:** Ubuntu bug 2152037 confirms kernel 6.8.0-111 causes Xid 79 on
RTX PRO 5000 Blackwell under load; 6.8.0-110 is unaffected. Same driver,
same hardware, same workload. We're running kernel 6.17.0-23 which is
untested for this specific regression.

**Our status:** Running 6.17.0-23-generic. No known-good kernel baseline
established for this GPU. If crashes recur after ASPM fix, kernel downgrade
testing is the next step.

Sources:
- Ubuntu bug 2152037 (mail-archive.com)
- NVIDIA Developer Forums: RTX 4090 + 5090 Xid 79 across kernels 6.14, 6.17

### 3. PSU Power Delivery / Transient Spikes — MEDIUM RISK, MONITOR

**What:** High-end GPUs (600W TDP) draw transient spikes of 128–157% of TDP
(770–940W) during attention layers and matrix multiplications in LLM inference.
Multi-rail PSUs can trip per-rail Over-Current Protection (OCP) during these
spikes, causing instant power loss. OCP latches — the PSU enters permanent
shutdown and only recovers with a mains power cycle (not a soft reboot).

**Signature:** No kernel panic, no Xid error, no log entry at all. Complete
silence followed by total system death. Power button unresponsive (standby
voltage lost). Only PSU toggle switch recovers.

**Evidence:** checkfix.io documented this exact scenario with an RTX PRO 6000
Blackwell running LLM inference. The fix was switching the PSU from multi-rail
to single-rail mode.

**Our status:** PSU model/configuration not verified. If we ever see a total
system death with no log entries (not even Xid), this is the first suspect.

**Diagnostic:** Place a Kill-A-Watt meter between outlet and PSU. If wattage
drops to 0W during crash, OCP latch is confirmed.

Sources:
- checkfix.io: "In-house AI: GPU Crash Caused by Multi-Rail OCP"
- cr0x.net: "Power Supplies for Modern GPUs"
- NVIDIA Developer Forums: RTX PRO 6000 recurring full chip reset

### 4. GPU VBIOS / Firmware Bug — MEDIUM RISK, MONITOR

**What:** Early RTX PRO 6000 Blackwell units shipped with faulty VBIOS
(version 98.02.52.00.2) that causes unrecoverable GPU faults under sustained
compute load. The GPU registers return poison values (0xbadf3200), requiring
a full PSU power cycle (not just reboot).

**Evidence:** NVIDIA Developer Forums thread with multiple RTX PRO 6000 users
reporting identical behavior: stable for days/weeks, then sudden
unrecoverable fault at low temperature (28°C). Persists across driver
versions (580.x, 595.x). One user confirmed power-limiting to 500W prevents
the crash, suggesting the issue is triggered at high power draw.

**Our status:** Check VBIOS version:
```bash
nvidia-smi --query-gpu=vbios_version --format=csv
```
If version is 98.02.52.00.2, contact NVIDIA support for updated firmware.

Sources:
- NVIDIA Developer Forums: "RTX PRO 6000 Blackwell (GB202) — Recurring full
  chip reset during sustained LLM inference"
- NVIDIA/open-gpu-kernel-modules#1111: GSP firmware halt under sustained
  inference
- NVIDIA/open-gpu-kernel-modules#949: "Nvidia driver bug with blackwell"

### 5. PCIe Gen5 Signal Integrity on Consumer Boards — MEDIUM RISK

**What:** PCIe Gen5 (32 GT/s) operates at the edge of signal integrity on
consumer/workstation motherboards. The B760 chipset was designed for Gen4
devices; Gen5 requires tighter trace routing, better impedance matching, and
retimers that consumer boards may lack.

**Evidence:** OXMIQ (4x Blackwell build) had to force Gen4 to get stability.
NVIDIA/open-gpu-kernel-modules#1010 documents Gen1 fallback on B760 boards
specifically. The open kernel module targets Gen5 during link negotiation;
when Gen5 fails, it falls to Gen1 instead of Gen4.

**Our status:** ASUS PRIME B760-PLUS D4 — consumer board. If ASPM fix doesn't
resolve crashes, forcing Gen4 in BIOS is the next step. Halves peak bandwidth
(32→16 GB/s) but eliminates signal integrity issues.

Sources:
- OXMIQ blog: "Four RTX 6000 Blackwell GPUs in One Machine"
- NVIDIA/open-gpu-kernel-modules#1010: B760 Gen1 fallback
- NVIDIA Developer Forums: RTX 4090 + 5090 link analysis

### 6. GSP Firmware Hang — MEDIUM RISK (Blackwell-specific)

**What:** Blackwell GPUs (GB202, sm_120) use GPU System Processor (GSP)
firmware for driver communication. Under sustained zero-gap LLM inference,
the GSP can hang — it stops responding to RPC calls, causing either Xid 119
(GSP timeout), Xid 79 (bus loss), or a silent hard hang with no Xid at all.

**Evidence:** Multiple GitHub issues (NVIDIA/open-gpu-kernel-modules#1111, NVIDIA/open-gpu-kernel-modules#942,
NVIDIA/open-gpu-kernel-modules#949) document GSP hangs
on RTX PRO 6000 Blackwell. The proprietary driver is not an option (doesn't
support sm_120). Disabling GSP firmware (`NVreg_EnableGpuFirmware=0`) is only
possible on the proprietary driver, not the open module.

**Workaround:** Power-limiting the GPU (`nvidia-smi -pl <watts>`) below the
threshold that triggers the bug. One user reports 320W prevents the crash on
a 600W card. Another reports 500W is sufficient.

**Our status:** Running open kernel module 595.71.05. GSP cannot be disabled.
If crashes recur, power-limiting is the available workaround.

Sources:
- NVIDIA/open-gpu-kernel-modules#1111: GSP firmware halt on sm_120
- NVIDIA/open-gpu-kernel-modules#942: System freeze on 580.82.07
- NVIDIA Developer Forums: RTX PRO 6000 no Xid, cold boot only

### 7. Physical Seating / Connector Issues — LOW RISK, VERIFY ONCE

**What:** GPU not fully seated in PCIe slot, or power connectors not fully
inserted. Mechanical vibration from fans/storage can gradually work the card
loose. Thermal cycling can also cause connector creep.

**Evidence:** NVIDIA's official response to Xid 79 always includes "reseat
the card and power connectors" as step 1. One user on open-gpu-kernel-modules
NVIDIA/open-gpu-kernel-modules#949 fixed Xid 79 by moving the GPU to a different PCIe slot.

**Our status:** Should be verified during next physical maintenance window.
Check: card bracket screwed in, PCIe latch engaged, power cable latch
clicked.

Sources:
- NVIDIA Developer Forums: Official Xid 79 troubleshooting
- NVIDIA/open-gpu-kernel-modules#507, NVIDIA/open-gpu-kernel-modules#949

### 8. Thermal Throttling / Overheating — LOW RISK (ruled out here)

**What:** GPU exceeding thermal limits causes shutdown or bus drop.

**Evidence:** NVIDIA GPUs have thermal caps (typically 83–90°C) that trigger
throttling before damage. However, Xid 79 from thermal causes is rare —
the GPU usually throttles gracefully. Our GPU was at 32°C after reboot.

**Our status:** Not the cause this time. Monitor with `nvidia-smi -q | grep
Temperature` during sustained load.

### 9. IOMMU / DMA Configuration — LOW RISK

**What:** Incorrect IOMMU settings can cause DMA translation overhead (1-3%
GPU utilization under load on Intel systems) or DMA contention. On AMD
platforms, `iommu=pt` is recommended for Blackwell multi-GPU.

**Evidence:** Exxact Corporation troubleshooting guide documents GPU slowdown
from IOMMU on Intel systems. Some users report `iommu=soft idle=nomwait`
fixed Xid 79.

**Our status:** Intel platform, not currently setting iommu parameters.
Consider adding `iommu=pt` if crashes persist after ASPM fix.

### 10. Resizable BAR / MMIO Conflicts — LOW RISK (single GPU)

**What:** Enabling Resizable BAR on Blackwell GPUs requests 128GB of MMIO
address space. Multi-GPU systems can exceed the motherboard's MMIO limit
(typically 256GB on consumer boards), causing PCI Resource Allocation Error.
Conversely, keeping ReBAR disabled on Blackwell can cause BAR1→BAR3 mapping
boundary issues under sustained workload.

**Evidence:** NVIDIA Developer Forums: dual RTX 6000 Blackwell on W680 failed
until ReBAR was disabled. NVIDIA/open-gpu-kernel-modules#1132: RTX 5070
ReBAR disabled causes GPU lock after long uptime.

**Our status:** Single GPU — MMIO conflict unlikely. Check ReBAR status:
```bash
cat /proc/driver/nvidia/params | grep EnableResizableBar
```

### 11. Outdated System BIOS — LOW RISK, VERIFY

**What:** BIOS firmware updates often include PCIe retimer fixes, power
management improvements, and ACPI table corrections. Dell documented Xid 79
caused by PCIe retimer firmware on XE9680 servers.

**Evidence:** Dell KB000230721 — GPU retimer firmware update resolved Xid 79.
The ACPI PEG1.PEGP._DSM bug on our board may be fixable with a BIOS update.

**Our status:** Check current BIOS version against ASUS support page for
PRIME B760-PLUS D4. The ACPI errors are cosmetic but indicate the BIOS is
not fully polished for this GPU.

### 12. Driver Version Incompatibility — LOW RISK (current driver is latest)

**What:** NVIDIA driver may have bugs for specific GPU + kernel combinations.
Blackwell requires open kernel modules — proprietary driver doesn't support
sm_120.

**Our status:** Running 595.71.05, which is current. Monitor NVIDIA release
notes for Blackwell-specific fixes.

## Monitoring Checklist

After applying the ASPM fix, monitor for recurrence:

```bash
# Quick health check
nvidia-smi

# PCIe replay counter (rising = marginal link)
nvidia-smi -q | grep 'Replays Since Reset'

# GPU temperature under load
nvidia-smi -q | grep 'GPU Current Temp'

# Power draw under load (compare to TDP cap)
nvidia-smi -q | grep 'Power Draw'

# VBIOS version (check against known-bad versions)
nvidia-smi --query-gpu=vbios_version --format=csv

# Kernel messages for any GPU warnings
sudo dmesg | grep -iE 'NVRM|Xid|AER|pci.*error'
```

If crash recurs, escalation ladder:
1. ~~Disable ASPM~~ (done)
2. Force PCIe Gen4 in BIOS
3. Power-limit GPU: `nvidia-smi -pl 500`
4. Kernel downgrade test
5. Check VBIOS version, contact NVIDIA if early firmware
6. File NVIDIA bug via `nvidia-bug-report.sh` (run immediately after crash)

## Related

- [260211-ssh-hang-pcie-gpu-errors.md](260211-ssh-hang-pcie-gpu-errors.md) — Earlier PCIe GPU issue
- Ubuntu bug 2152037 — kernel 6.8.0-111 Xid 79 regression on Blackwell
- Dell KB000230721 — Xid 79 caused by PCIe retimer firmware
- voipmonitor/rtx6kpro — Blackwell PCIe ASPM fix documentation
- NVIDIA/open-gpu-kernel-modules#1010 — B760 Gen1 fallback
- NVIDIA/open-gpu-kernel-modules#1111 — GSP firmware halt on Blackwell
- NVIDIA Developer Forums: RTX PRO 6000 recurring full chip reset
- checkfix.io — Multi-rail PSU OCP causing silent GPU death
- cr0x.net — GPU reset bug ecosystem, PSU guide, PCIe lanes guide
- OXMIQ blog — 4x Blackwell Gen5 instability, forced Gen4 fix
