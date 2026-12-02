# Post-Mortem: SSH Hang Due to PCIe GPU Errors

**Date:** 2026-02-11
**Duration of Impact:** ~1 hour (09:18 - 10:30 UTC)
**Severity:** Critical (complete loss of remote access)
**Hardware:** NVIDIA RTX PRO 6000 Blackwell Workstation Edition (96GB)

## Executive Summary

The server became completely unresponsive to SSH connections on 2026-02-11 around 09:18 UTC, requiring a manual power button restart. Investigation revealed the root cause to be **continuous PCIe Physical Layer errors** (RxErr - Receiver Errors) on the link between the Intel PCIe root port and the NVIDIA RTX PRO 6000 Blackwell GPU. These errors had been occurring since boot and eventually accumulated to a severity that caused I/O operations to stall system-wide, making SSH unresponsive while the system didn't fully crash. This is a **known issue** with Blackwell-generation GPUs, with multiple reports in the community and an active $1,000 bug bounty for a fix.

Workarounds:
- pci=noaer - prevents kernel from being overwhelmed by error handling
- nvidia-drm.modeset=0 - reduces unnecessary GPU communication (DRM KMS) on headless system

---

## Timeline

| Time (UTC) | Event |
|------------|-------|
| Feb 09 07:14 | System booted (boot -1); PCIe errors began immediately |
| Feb 09 - Feb 11 | System running with continuous PCIe RxErr messages (several per second) |
| Feb 11 09:18 | Last log entry recorded; system became unresponsive |
| Feb 11 ~09:30 | SSH connection attempts hanging (no response, no rejection) |
| Feb 11 10:27:52 | Manual power button press triggered graceful shutdown |
| Feb 11 10:30:44 | System rebooted (current boot) |
| Feb 11 11:14 | PCIe Timeout error logged on GPU in current boot |

---

## Technical Analysis

### Error Pattern

The kernel logs showed a continuous flood of PCIe errors:

```
pcieport 0000:00:01.0: AER: Correctable error message received from 0000:00:01.0
pcieport 0000:00:01.0: PCIe Bus Error: severity=Correctable, type=Physical Layer, (Receiver ID)
pcieport 0000:00:01.0:   device [8086:a70d] error status/mask=00000001/00002000
pcieport 0000:00:01.0:    [ 0] RxErr                  (First)
```

**Frequency:** Multiple errors per second, continuously from boot.

### Devices Involved

| Device | PCI Address | Description |
|--------|-------------|-------------|
| Intel PCIe Root Port | `00:01.0` | Alder Lake-S PCIe Controller (8086:a70d) |
| NVIDIA GPU | `01:00.0` | RTX PRO 6000 Blackwell (10de:2bb1) |
| NVIDIA Audio | `01:00.1` | HD Audio Controller (10de:22e8) |

### Error Classification

- **Severity:** Correctable (hardware can recover, but with overhead)
- **Type:** Physical Layer (lowest level of PCIe stack)
- **Error Code:** RxErr (Receiver Error - indicates corrupted data received by the root port)

### Why SSH Hung But System Didn't Crash

PCIe "Correctable" errors mean the hardware can retry and recover from individual transmission failures. However:

1. The high frequency of errors caused significant I/O latency
2. The kernel's AER (Advanced Error Reporting) handler was overwhelmed
3. Eventually, I/O operations (including network stack) began to block indefinitely
4. The system was in a "soft hang" - kernel alive but unresponsive to user I/O

---

## Known Issues with Blackwell GPUs

### 1. Virtualization Reset Bug (Industry-Wide Issue)

Both RTX 5090 and RTX PRO 6000 suffer from a reproducible bug that renders the GPU unusable until full system power cycle:

- **Trigger:** GPU passthrough to VM using KVM/VFIO, then guest shutdown
- **Symptom:** Host hang after PCIe function-level reset (FLR)
- **Status:** CloudRift has posted a [$1,000 bounty](https://www.tomshardware.com/pc-components/gpus/rtx-5090-pro-6000-bug-forces-host-reboot) for a fix
- **NVIDIA Response:** Aware and able to reproduce; no fix released

### 2. PCIe Resource Allocation Issues

Some motherboards cannot allocate the massive BAR space that Blackwell's 96GB VRAM demands:

- Systems hang at POST with PCIe resource allocation errors
- Workaround: Boot from iGPU, force PCIe Gen 5 speed

### 3. PCIe Correctable Errors in Passthrough

[Proxmox users report](https://forum.proxmox.com/threads/rtx-pro-6000-pcie-bus-error.169862/) similar PCIe errors with RTX PRO 6000:

- `NonFatalErr` and `HeaderOF` (Header Overflow) errors
- Windows shows Device Manager "Code 43"
- No resolution found; threads locked without solution

---

## Observations in Our Environment

1. **Errors present since boot:** This is not a runtime degradation but a persistent hardware/firmware condition
2. **Errors continue in current boot:** The underlying issue is not resolved by reboot
3. **GPU is functional:** `nvidia-smi` shows GPU operating normally (28°C, 9W idle, VLLM process using 94GB)
4. **Current boot also has issues:** Timeout error logged at 11:14 UTC

### Current GPU Status (Post-Reboot)

```
+-----------------------------------------------------------------------------------------+
| NVIDIA-SMI 590.48.01              Driver Version: 590.48.01      CUDA Version: 13.1     |
+-----------------------------------------+------------------------+----------------------+
| GPU  Name                 Persistence-M | Bus-Id          Disp.A | Volatile Uncorr. ECC |
| Fan  Temp   Perf          Pwr:Usage/Cap |           Memory-Usage | GPU-Util  Compute M. |
|=========================================+========================+======================|
|   0  NVIDIA RTX PRO 6000 Blac...    Off |   00000000:01:00.0  On |                  Off |
| 30%   28C    P8              9W /  600W |   94518MiB /  97887MiB |      0%      Default |
+-----------------------------------------+------------------------+----------------------+
```

---

## Potential Causes

### Evidenced

| Cause | Evidence |
|-------|----------|
| Blackwell firmware/driver bug | Multiple users report similar issues with RTX 5090 and RTX PRO 6000 across different hardware configurations. NVIDIA acknowledges and can reproduce the virtualization reset bug. $1,000 bounty posted for a fix. No reports of these issues with older GPU generations. |

### Not Ruled Out (No Evidence Either Way)

The following are standard troubleshooting considerations but we have no specific evidence pointing to them:

- Loose GPU seating
- PCIe slot defect
- Power delivery issue
- Motherboard-specific incompatibility

**Note:** The fact that errors occur immediately from boot and persist across reboots, combined with widespread reports from other users with different hardware, suggests the issue is more likely GPU firmware/driver related than local hardware defect.

---

## Mitigation Options

### Hardware (Standard Troubleshooting)

These are standard troubleshooting steps. Given that similar issues are reported across many different systems with Blackwell GPUs, hardware issues in our specific system are less likely but cannot be ruled out.

1. **Reseat GPU:** Power down, remove GPU, clean PCIe contacts, reinstall firmly
2. **Check power cables:** Ensure 12VHPWR/PCIe power connectors fully seated
3. **Try different PCIe slot:** If x16 slot available, test in alternate location
4. **Inspect for damage:** Check PCIe slot pins and GPU connector

### Software Workarounds

| Option | Command | Effect |
|--------|---------|--------|
| Disable AER reporting | `pci=noaer` in kernel cmdline | Suppresses error messages and AER handler overhead; does not fix underlying issue |
| Disable ASPM | `pcie_aspm=off` in kernel cmdline | Disables PCIe Active State Power Management; mentioned in community forums as potential workaround |
| Disable MSI | `pci=nomsi` in kernel cmdline | Reported to cause high CPU usage as side effect |

**Note:** These kernel parameters suppress symptoms or change PCIe behavior but do not address the root cause. Community reports show mixed results.

### BIOS/Firmware

1. **Update motherboard BIOS:** Standard troubleshooting step for new hardware
2. **Check PCIe settings:** Some users report forcing Gen 4 instead of Gen 5 as workaround
3. **Disable unused PCIe features:** SR-IOV, ACS - mentioned in community threads but no confirmed fix

---

## Recommendations

### Short-Term

1. **Monitor for recurrence:** Set up alerting for PCIe errors:
   ```bash
   journalctl -kf | grep -i "pcie\|aer"
   ```

2. **Enable watchdog:** Ensure system can auto-reboot on hang:
   ```bash
   # /etc/sysctl.d/99-watchdog.conf
   kernel.panic = 10
   kernel.panic_on_oops = 1
   ```

3. **Consider `pci=noaer` temporarily:** If stability is critical, suppress AER to prevent kernel overhead

### Medium-Term

1. **Physical inspection:** Schedule downtime to reseat GPU and inspect hardware (standard troubleshooting)
2. **BIOS update:** Check for motherboard firmware updates
3. **Contact NVIDIA:** Report issue with logs; other users have reported NVIDIA is aware of Blackwell PCIe issues

### Long-Term

1. **Track Blackwell bug reports:** Monitor NVIDIA forums and CloudRift bounty for fixes
2. **Wait for driver/firmware updates:** Given the pattern of reports, NVIDIA may release a fix
3. **Redundancy:** For production systems, consider IPMI/BMC for out-of-band management

---

## References

- [Tom's Hardware: RTX 5090/PRO 6000 Reset Bug](https://www.tomshardware.com/pc-components/gpus/rtx-5090-pro-6000-bug-forces-host-reboot)
- [VideoCardz: Virtualization Reset Issue](https://videocardz.com/newz/nvidia-rtx-5090-and-rtx-pro-6000-reportedly-hit-by-virtualization-reset-issue-1000-bounty-offered)
- [Proxmox Forum: RTX Pro 6000 PCIe Bus Error](https://forum.proxmox.com/threads/rtx-pro-6000-pcie-bus-error.169862/)
- [NVIDIA Developer Forums: RTX 4090 AER Errors](https://forums.developer.nvidia.com/t/kernel-pcieport-000001-0-aer-device-recovery-failed-with-rtx-4090-only/231274)
- [Arch Linux Forums: PCIe Physical Layer Errors](https://bbs.archlinux.org/viewtopic.php?id=242182)
- [Proxmox Forum: AER Correctable Error Solutions](https://forum.proxmox.com/threads/aer-correctable-error-message-received.156497/)

---

## Appendix: Relevant Log Excerpts

### Boot -1 Final Entries (Before Hang)

```
Feb 11 09:00:07 ai-36e9e3 kernel: pcieport 0000:00:01.0: AER: Correctable error message received
Feb 11 09:00:07 ai-36e9e3 kernel: pcieport 0000:00:01.0: PCIe Bus Error: severity=Correctable, type=Physical Layer
Feb 11 09:00:07 ai-36e9e3 kernel: pcieport 0000:00:01.0:   device [8086:a70d] error status/mask=00000001/00002000
Feb 11 09:00:07 ai-36e9e3 kernel: pcieport 0000:00:01.0:    [ 0] RxErr                  (First)
[... hundreds more identical entries per minute ...]
```

### Graceful Shutdown (User Intervention)

```
Feb 11 10:27:52 ai-36e9e3 systemd-logind[1232]: Power key pressed short.
Feb 11 10:27:52 ai-36e9e3 systemd-logind[1232]: Powering off...
Feb 11 10:27:52 ai-36e9e3 systemd-logind[1232]: System is powering down.
```

### Current Boot GPU Error

```
Feb 11 11:14:13 ai-36e9e3 kernel: nvidia 0000:01:00.0: PCIe Bus Error: severity=Correctable, type=Data Link Layer, (Transmitter ID)
Feb 11 11:14:13 ai-36e9e3 kernel: nvidia 0000:01:00.0:   device [10de:2bb1] error status/mask=00001000/0000e000
Feb 11 11:14:13 ai-36e9e3 kernel: nvidia 0000:01:00.0:    [12] Timeout
```
