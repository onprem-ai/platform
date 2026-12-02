# NVIDIA Driver/Library Version Mismatch — Silent Upgrade Without Reboot

> **Issue:** KServe inference pod stuck in CrashLoopBackOff — container never starts
>
> **Root Cause:** Ubuntu's `unattended-upgrades` service (`/usr/bin/unattended-upgrade`) ran at 2026-05-21 06:53 and silently upgraded all NVIDIA packages from 595.58.03 to 595.71.05. DKMS rebuilt the kernel module on disk, but the old 595.58.03 kernel module remained loaded in memory. The NVIDIA Container Toolkit prestart hook (`nvidia-container-cli`) fails immediately when kernel module and userspace library versions don't match exactly.
>
> **Solution:** Reboot to load the matching kernel module. Pin NVIDIA packages to prevent silent upgrades.

**Date:** 2026-05-21  
**Impact:** All GPU workloads — no container with `runtimeClassName: nvidia` can start

---

## Symptoms

1. Inference pod shows `CrashLoopBackOff` with `StartError` (not `OOMKilled`, not application crash)
2. Pod events show OCI prestart hook failure:
   ```
   nvidia-container-cli.real: initialization error: nvml error: driver/library version mismatch
   ```
3. `nvidia-smi` on the host also fails:
   ```
   Failed to initialize NVML: Driver/library version mismatch
   NVML library version: 595.71
   ```
4. The container image and InferenceService spec are correct — the problem is at the host driver level

## Diagnosis

```bash
# Loaded kernel module version (in memory since last boot)
cat /proc/driver/nvidia/version
# → 595.58.03

# Installed userspace library version (on disk)
modinfo nvidia | head -5
# → 595.71.05

# These MUST match exactly. Any mismatch = all GPU containers fail.
```

## What Happened

**Trigger: `/usr/bin/unattended-upgrade` at 2026-05-21 06:53:56** (confirmed via `/var/log/apt/history.log`)

```
Start-Date: 2026-05-21  06:53:56
Commandline: /usr/bin/unattended-upgrade
Upgrade: libnvidia-common-595 (595.58.03 → 595.71.05), nvidia-dkms-595-open (595.58.03 → 595.71.05), ... [15 packages total]
```

Timeline:
1. 2026-05-15: Initial driver install via `apt-get install -y nvidia-driver-590-open` — APT resolved to 595.58.03 packages (590 metapackage pulled 595 dependencies). No holds or pins were set.
2. 2026-05-21 06:53: `unattended-upgrades` ran automatically, found 595.71.05 in Ubuntu's `noble-security` pocket, upgraded all 15 NVIDIA 595 packages. DKMS rebuilt the kernel module on disk.
3. The **running** kernel still had the old 595.58.03 module loaded in memory — no reboot was triggered.
4. ~8 hours later: KServe inference pod was created, triggering the NVIDIA container runtime prestart hook, which detected the mismatch and refused to start.
5. Old 590 metapackages (`nvidia-dkms-590-open`, `nvidia-driver-590-open`) were also still installed — leftover from the initial install.

## Resolution

### Immediate: Reboot

Reboot loads the 595.71.05 kernel module from disk, resolving the mismatch.

### Preventive: Pin NVIDIA, Kernel, and CUDA Packages (applied 2026-05-21)

Five measures applied to prevent recurrence. The approach follows the industry consensus
for GPU inference servers: **keep `unattended-upgrades` enabled for OS security patches,
but blacklist all GPU-critical packages** (driver, kernel, CUDA).

**1. `apt-mark hold` on all NVIDIA packages** ✅ Done

```bash
sudo apt-mark hold nvidia-driver-595-open nvidia-dkms-595-open \
  nvidia-kernel-source-595-open nvidia-kernel-common-595 \
  libnvidia-compute-595 libnvidia-gl-595 nvidia-utils-595 \
  libnvidia-cfg1-595 libnvidia-common-595 libnvidia-decode-595 \
  libnvidia-encode-595 libnvidia-extra-595 libnvidia-fbc1-595 \
  nvidia-compute-utils-595 nvidia-firmware-595-595.71.05 \
  nvidia-settings xserver-xorg-video-nvidia-595
```

**2. `apt-mark hold` on kernel packages** ✅ Done

```bash
sudo apt-mark hold \
  linux-image-6.17.0-23-generic linux-headers-6.17.0-23-generic \
  linux-image-6.17.0-29-generic linux-headers-6.17.0-29-generic \
  linux-image-generic-hwe-24.04 linux-headers-generic-hwe-24.04
```

Kernel upgrades trigger DKMS rebuilds that can fail silently or produce a module that
doesn't match the pinned driver. The HWE metapackage must also be held — otherwise APT
pulls new `linux-image-*` versions through the metapackage dependency chain.

**3. Blacklist NVIDIA, kernel, and CUDA in unattended-upgrades** ✅ Done

Added to `/etc/apt/apt.conf.d/50unattended-upgrades` `Package-Blacklist` section:
```
    "nvidia-.*";
    "libnvidia-.*";
    "linux-image-.*";
    "linux-headers-.*";
    "cuda-.*";
```

Defense-in-depth: prevents automatic upgrades even if holds are accidentally removed.

**4. Purged old 590 driver generation** ✅ Done

```bash
sudo apt purge nvidia-dkms-590-open nvidia-driver-590-open
```

Having two driver generations installed increases the chance of version confusion.

**5. `unattended-upgrades` kept enabled** ✅ Intentional

Do NOT disable `unattended-upgrades` entirely. OS-level security patches (glibc, openssl,
openssh, etc.) should still auto-install. The blacklist approach keeps the node patched
while preventing the specific packages that require coordinated reboots from upgrading
silently.

### Manual Upgrade Procedure

When you want to upgrade the driver or kernel, follow this sequence:

```bash
# 1. Unhold everything
sudo apt-mark unhold nvidia-* libnvidia-* linux-image-* linux-headers-*

# 2. Upgrade
sudo apt update && sudo apt upgrade

# 3. Reboot — REQUIRED for kernel module and new kernel
sudo reboot

# 4. Verify after reboot
nvidia-smi
cat /proc/driver/nvidia/version
uname -r

# 5. Re-hold everything
sudo apt-mark hold nvidia-* libnvidia-* linux-image-* linux-headers-*
```

## Version Context

| Version | Release | Key Changes |
|---------|---------|-------------|
| 595.58.03 | 2026-03-24 | First stable R595: DRI3 v1.2, `modeset=1` default, Vulkan extensions, VRAM-to-RAM fallback |
| 595.71.05 | 2026-04-28 | Patch: OpenGL suspend/resume fix (Wayland), Fabric Manager crash detection, device memory leak fix |

Both are in the same R595 branch. The 595.71.05 update is minor but the kernel module and userspace must match exactly — even patch-level differences cause a hard failure.

## Key Takeaways

1. **NVIDIA driver upgrades must be deliberate and rebooted.** A running kernel module cannot be hot-swapped — the old version stays in memory until reboot. A silent upgrade without reboot takes down all GPU containers.

2. **Kernel upgrades are equally dangerous.** A new kernel triggers a DKMS rebuild of the NVIDIA module. If the rebuild fails (missing headers, incompatible API), the node reboots into a kernel with no GPU driver at all.

3. **Don't disable `unattended-upgrades` — blacklist selectively.** OS security patches (glibc, openssl, openssh) should still auto-install. Only driver, kernel, and CUDA packages need manual control.

4. **Two layers of protection are needed.** `apt-mark hold` prevents `apt upgrade` from touching packages. The `Package-Blacklist` in `unattended-upgrades` is defense-in-depth — it catches the case where holds are accidentally removed.

## References

- [NVIDIA Driver Installation Guide — Version Locking](https://docs.nvidia.com/datacenter/tesla/driver-installation-guide/version-locking.html)
- [Stop NVIDIA Drivers from Breaking: A GPU Server Guide (Ubuntu)](https://www.gpu-mart.com/blog/stop-nvidia-drivers-from-breaking-on-ubuntu)
- [Ubuntu "unattended-upgrades" for CUDA drivers — NVIDIA Forums](https://forums.developer.nvidia.com/t/ubuntu-unattended-upgrades-for-cuda-drivers/332449)
- [Disabling unattended upgrades of CUDA toolkit — Ateliere](https://help.ateliere.com/live/docs/installation/base-platform/unattended-upgrades/)
- [NVIDIA Driver Installation Best Practices — Exxact](https://support.exxactcorp.com/hc/en-us/articles/33236574432023-NVIDIA-Driver-Installation-Best-Practices-Guide)
