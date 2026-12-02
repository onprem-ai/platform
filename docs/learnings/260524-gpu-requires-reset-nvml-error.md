# GPU "Requires Reset" NVML Error — Container Start Failure

**Date:** 2026-05-24
**Severity:** Critical (all GPU workloads blocked)
**Hardware:** NVIDIA RTX PRO 6000 Blackwell Workstation Edition (96 GB)
**Driver:** NVIDIA 595.71.05 / CUDA 13.2

## Executive Summary

The inference pod `rtx6000bw--gemma-4-31b-it-nvfp4-sglang-mtp-predictor` entered
`CrashLoopBackOff` with 0 application logs. The NVIDIA container runtime refused
to hand the GPU to the container because the GPU was in a hardware fault state
requiring a reset. No application code ever ran — the failure happened at the OCI
runtime level before container init.

This is the first occurrence of this error on this node.

## Symptoms

- Pod status: `CrashLoopBackOff`, restart count climbing
- Container state: `StartError` (not `OOMKilled`, not `Error`)
- **Zero application logs** — both current and previous logs empty
- `nvidia-smi` output shows the GPU in a degraded state:
  - Fan speed: `ERR!`
  - Power draw: `N/A / N/A`
  - MIG mode: `ERR!`
  - ECC errors: `[N/A]` (unqueryable)
  - GPU utilization: `N/A`
  - Memory usage: `0 MiB` (no processes)

## Root Cause

The GPU entered a fault state that sets the NVML `gpu requires reset` flag. The
exact trigger is unknown (could be ECC error accumulation, power event, PCIe
error, or driver bug). When this flag is set:

1. `nvidia-container-cli` (the OCI prestart hook) queries NVML
2. NVML returns `gpu requires reset`
3. The hook exits with status 1
4. `runc` reports: `nvidia-container-cli.real: detection error: nvml error: gpu requires reset: unknown`
5. kubelet sees container start failure → `CrashLoopBackOff`

### Key Error Message

```
failed to create containerd task: failed to create shim task: OCI runtime create
failed: runc create failed: unable to start container process: error during
container init: error running prestart hook #0: exit status 1, stdout: , stderr:
nvidia-container-cli.real: detection error: nvml error: gpu requires reset: unknown
```

## Why This Was Hard to Diagnose at First Glance

- The pod appears to be in normal `CrashLoopBackOff` — the same state as a code
  bug or OOM. Only reading the **Events** section of `kubectl describe` reveals
  the OCI-level failure.
- There are **no application logs** to inspect (the container never started).
- The control-plane UI shows the pod as errored but cannot distinguish "GPU
  hardware fault" from "application crash" — the error message is buried in K8s
  events.

## Resolution

GPU reset is required. In order of invasiveness:

1. `nvidia-smi --gpu-reset -i 0` (if driver supports it; may not work when GPU
   is in severe fault state)
2. Full node reboot

After GPU recovery, pods start normally — the inference config and image are fine.

## Related Incidents

- [260211-ssh-hang-pcie-gpu-errors.md](260211-ssh-hang-pcie-gpu-errors.md) —
  PCIe correctable errors on the same Blackwell GPU caused SSH hangs. Both
  incidents point to Blackwell-generation GPU stability issues. The PCIe `pci=noaer`
  workaround from that incident does not prevent this NVML-level fault.

## Detection Gap

Currently, the control-plane has **no mechanism to detect GPU hardware faults**:

- `GpuMonitor` queries DCGM Exporter for memory/utilization only
- DCGM Exporter itself may stop reporting metrics when the GPU is faulted
- `nvidia-smi` returns data but with `ERR!`/`N/A` in key fields
- The UI shows pod errors but cannot surface the root cause (GPU vs app)

### Signals That Could Be Monitored

| Signal | Source | What It Tells You |
|--------|--------|-------------------|
| `nvidia-smi` returns `ERR!` for fan/power/MIG | nvidia-smi CLI | GPU in fault state |
| `nvidia-smi --query-gpu=reset_status.reset_required` | nvidia-smi CLI | GPU needs reset (direct check) |
| DCGM Exporter goes silent (0 metrics) | DCGM HTTP endpoint | GPU or DCGM crashed |
| `DCGM_FI_DEV_XID_ERRORS` counter increments | DCGM Exporter | Xid error (precursor to faults) |
| `DCGM_FI_DEV_ROW_REMAP_FAILURE` | DCGM Exporter | Memory row remap failed |
| OCI prestart hook failure in K8s events | K8s Event API | Container can't access GPU |
| Pod `StartError` with `nvidia-container-cli` in message | K8s Pod status | GPU unavailable to containers |

### Recommended Detection Strategy

The most reliable approach combines two complementary checks:

1. **DCGM-level**: Monitor `DCGM_FI_DEV_XID_ERRORS` for early warning (Xid
   errors often precede a full fault). Also detect DCGM going silent.
2. **nvidia-smi-level**: Periodically run `nvidia-smi --query-gpu=reset_status.reset_required --format=csv,noheader`
   as a direct health check. This works even when DCGM is down.
3. **K8s event-level**: Watch for pod events containing `nvidia-container-cli`
   errors — this catches the symptom even if GPU monitoring is down.
