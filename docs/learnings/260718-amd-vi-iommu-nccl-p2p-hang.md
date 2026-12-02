# AMD-Vi IOMMU Blocks GPU Peer-to-Peer DMA: NCCL Hang on Dual RTX PRO 6000 Blackwell

**Date:** 2026-07-18
**Duration of Impact:** ~25 minutes of a stalled vLLM startup (no production impact; new deployment)
**Severity:** Blocking for multi-GPU tensor parallelism on this hardware
**Hardware:** 2x NVIDIA RTX PRO 6000 Blackwell Server Edition (96GB), AMD platform, driver 595.71.05

## Executive Summary

Bringing up a tensor-parallel (TP=2) vLLM server (DeepSeek-V4-Flash-DSpark via
`ghcr.io/ormandj/vllm-deepseek-v4-flash-sm120:dspark`) hung indefinitely at NCCL
initialization. Both workers spun at 100% CPU and 100% GPU utilization with no
forward progress: no log output, no VRAM growth, no kernel-cache files written.

Root cause: **AMD-Vi (the AMD IOMMU) intercepts and remaps PCIe peer-to-peer
DMA between the two GPUs. The remapped DMA write faults (`IO_PAGE_FAULT` in
dmesg) and silently completes with no data, so the first NCCL collective waits
forever on a completion event that never fires.**

Fix: add `iommu=pt` (IOMMU passthrough mode) to the kernel cmdline via the
ADR-017 drop-in flow and reboot. Passthrough keeps the IOMMU enabled but stops
DMA address remapping for host-owned devices, so GPU-to-GPU DMA goes through
untranslated.

## Symptom Checklist (how to recognize this again)

- vLLM/PyTorch multi-GPU startup freezes right after a line like
  `vLLM is using nccl==X.Y.Z` or at the first collective (all_reduce/broadcast)
- Worker processes pinned at 100% CPU each; `nvidia-smi` shows 100% GPU
  utilization but VRAM stays at the ~1GB context-only level
- No new log lines, no growth in compile/JIT cache directories
- `sudo dmesg | grep IO_PAGE_FAULT` shows `AMD-Vi: Event logged [IO_PAGE_FAULT
  domain=... address=... flags=...]` on a GPU PCI address, timestamped at the
  moment NCCL initialized
- `nvidia-smi topo -p2p r` misleadingly reports `OK` -- it reports capability,
  not whether the IOMMU actually lets the DMA writes through

## Why 100% Utilization Looked Like Progress (but wasn't)

The busy-wait is easy to misread as kernel compilation. Distinguish them:

| Signal | Compiling (healthy) | NCCL busy-wait (hung) |
|--------|---------------------|------------------------|
| Cache dirs (torchinductor, flashinfer, jit) | growing | empty |
| VRAM | grows as weights load | frozen |
| Log | eventually emits phase lines | frozen at NCCL init |
| dmesg | clean | IO_PAGE_FAULT entries |

## Root Cause Detail

AMD-Vi remaps every PCIe DMA address through I/O page tables by default
(translated mode). GPU P2P transfers (NCCL P2P transport, CUDA IPC) issue DMA
writes directly to the peer GPU's BAR addresses; under sustained P2P traffic
on this platform, the walker mishandles these requests, logs IO_PAGE_FAULT,
and the write is dropped. NVIDIA's NCCL troubleshooting guide states that
IOMMU DMA remapping "can cause a significant performance reduction or even a
hang" for PCIe P2P on bare metal and recommends passthrough/disabled IOMMU.

This is a known issue class on this exact GPU pair and NCCL version:
- https://forums.developer.nvidia.com/t/nccl-p2p-hang-on-dual-rtx-pro-6000-blackwell-workstation-edition-wrx90e-sage-se/365048
- https://github.com/NVIDIA/nccl/issues/1999
- https://docs.nvidia.com/deeplearning/nccl/user-guide/docs/troubleshooting/gpu_troubleshooting.html
- https://forums.developer.nvidia.com/t/nccl-hangs-on-l40s-gpus-pcie-resolved-via-iommu-passthrough/368169

## Fix Applied

Per ADR-017 (kernel cmdline management):

1. Source of truth: `os/lib/nvidia.sh` ->
   `configure_nvidia_blackwell_pcie_workaround()` now appends `iommu=pt` to
   `/etc/kernel/cmdline.d/50-nvidia-blackwell.conf`
2. Existing node: drop-in updated in place, `/etc/kernel/cmdline`
   re-aggregated, grub.cfg regenerated via
   `/etc/kernel/install.d/99-ainode-grub.install add <kver>`
3. Reboot required (cmdline is read once at boot)

Post-reboot verification:

```bash
grep -o "iommu=pt" /proc/cmdline           # param active
sudo dmesg | grep -c IO_PAGE_FAULT         # must stay 0 under TP load
# then start the TP=2 workload; NCCL init should pass in seconds
```

## Why iommu=pt (and not the alternatives)

| Option | Verdict |
|--------|---------|
| `iommu=pt` | CHOSEN. IOMMU stays enabled (interrupt remapping, VFIO still work); only default DMA translation for host-owned devices is skipped. Documented fix for this failure class. |
| `NCCL_P2P_DISABLE=1` | Works around NCCL only. FlashInfer TRT-LLM all-reduce and CUDA IPC still fault; degrades TP performance; two deviations from the tuned image config. |
| `amd_iommu=off` | Heavier hammer: kills interrupt remapping and VFIO entirely. Not needed; pt is sufficient. |
| BIOS IOMMU/ACS disable | Same effect but not scriptable/reproducible via provisioner. |

## Single-GPU Node Impact Assessment

`iommu=pt` ships in the shared Blackwell drop-in, so single-GPU NVIDIA nodes
get it too. Assessment: neutral-to-positive.

- Single-GPU workloads never issue P2P DMA, so the fixed failure mode cannot
  occur there; the param neither helps nor hurts GPU correctness
- DMA mapping overhead for host devices (NVMe, NIC) is slightly reduced --
  passthrough is widely described as the modern default for bare-metal
  performance hosts
- The IOMMU remains enabled: interrupt remapping is unaffected, and any
  future VFIO/SR-IOV use still gets strict translated mappings per device
- Trade-off is security posture only: a malicious or buggy PCIe device could
  DMA into host memory that translated mode would have blocked. Our nodes are
  single-tenant bare-metal appliances with a fixed device inventory and no
  hotplug/Thunderbolt exposure, so this is acceptable
- Residual risk: rare chipset/ATS quirks behave differently in passthrough
  mode -- covered by the post-reboot verification above on each node type

## Follow-up Incident (same day): Host RAM Exhaustion During Compile Phase

After iommu=pt fixed the NCCL hang, the very next startup attempt killed the
node a second time -- this time a repeat of the documented 2026-04-26 memory
incident class, NOT an IOMMU problem (zero IO_PAGE_FAULT in the crashed boot).

- NCCL init passed in seconds; 48 shards loaded (79.3 GiB VRAM per GPU)
- The first-boot kernel-compile phase (parallel TileLang/DeepGEMM/
  torch.compile across 2 TP workers, CUDA graph capture for a 1,032,192-token
  context) exhausted the 32 GiB host RAM
- The container ran via bare `docker run` with NO --memory cap: invisible to
  kubelet eviction (which only protects pods), and with no swap (ADR-015) the
  OOM killer never fired -- journald logged only "Under memory pressure,
  flushing caches" for 15 minutes until a manual power cycle
- Lesson: "supervised test" is not a mitigation. The node hangs faster than
  any human can react. A bare docker run for GPU workloads MUST carry
  --memory/--memory-swap caps, full stop.

Mitigations applied on retry (all three compose):

1. `--memory=20g --memory-swap=20g` on the container -- recurrence kills the
   container, never the node
2. `MAX_JOBS=2` in the container env -- bounds parallel compiler processes,
   the main RAM driver; compile is slower but bounded
3. `MAX_MODEL_LEN=262144`, `MAX_NUM_SEQS=8` -- far fewer/smaller CUDA graphs;
   can be raised later against warm kernel caches

## Second Follow-up: FlashInfer MoE Autotuner Illegal Instruction (SM120)

After the memory mitigations, startup crashed reproducibly with "CUDA error:
an illegal instruction was encountered" inside FlashInfer's MoE autotuner
(cutlass_fused_moe -> tuner.choose_one -> random dummy-input initializer).
Known bug class: flashinfer-ai/flashinfer#3558 -- the tuner feeds random bits
into packed scale-factor tensors on SM120/121. The kernels themselves are
healthy; only the tuning pass is broken.

Fix (upstream, ormandj/vllm-deepseek-v4-flash-sm120 commit 9c2aa03): set
VLLM_FLASHINFER_AUTOTUNE_SKIP_OPS=trtllm::fused_moe::gemm1,trtllm::fused_moe::gemm2
AND a vLLM patch that forwards the skip list into the DSv4 sparse-MLA warmup
autotune context (which opens earlier than vLLM's general autotune warmup and
did not honor the env). Requires the rebuilt :dspark image. Note: fully
disabling autotune (--no-enable-flashinfer-autotune) got past warmup but then
crashed on the first request in the sparse-MLA decode path (reshape of 0
elements) -- keep autotune ON with exclusions rather than off.

This matches an established in-house pattern of FlashInfer sub-component
quirks on SM120 (see catalog): qwen3-coder-next-nvfp4-redhat pins
VLLM_FLASHINFER_MOE_BACKEND=latency ("throughput has SM120 issues") and bumps
VLLM_FLASHINFER_WORKSPACE_BUFFER_SIZE; the vllm-blackwell base image disables
the FlashInfer sampler (VLLM_USE_FLASHINFER_SAMPLER=0). When a FlashInfer
component misbehaves on SM120: disable or steer that one component, keep the
rest.

## RESOLVED (2026-07-19): First-Inference Crash Was Upstream Bug vllm-project/vllm#49059

The empty-batch reshape crash was a real bug, not stale cache or our config:
full CUDA-graph padding can produce all-padding request chunks, and the SM120
sparse-MLA prefill path called FlashInfer with a zero-token query. The repo
author hit the same live crash and fixed it hours after us
(ormandj/vllm-deepseek-v4-flash-sm120 commit 11d619b, carried patch
vllm-49059-sm120-empty-prefill.patch, upstream vLLM PR vllm-project/vllm#49059). With the
2026-07-19 rebuilt :dspark image the server starts AND serves: "17*25" chat
test returns 425; 831-token generation at ~219 tok/s (README benchmark: 227);
DSpark draft acceptance 51.7%. Lesson: on a day-zero stack, re-check the
upstream repo for new commits BEFORE deep local debugging -- both of our
"impossible" bugs were fixed upstream within hours.

## Historical (2026-07-18 end of day): First-Inference Crash notes (pre-resolution)

State when we stopped: server STARTS cleanly (IOMMU fixed, memory contained,
autotuner exclusions active via the rebuilt :dspark image), but the FIRST chat
completion request kills the engine every time:
`RuntimeError: cannot reshape tensor of 0 elements into shape [0, -1]` in
flashinfer/mla/_core.py `_normalize_sparse_mla_indices_and_lens` -- the DSpark
sparse-MLA decode path invoked with an empty batch during breakable-cudagraph
replay. Reproduced identically with MAX_NUM_SEQS=8, =32, and the author's
exact full defaults, so launch config is exonerated.

Last untested hypothesis: poisoned persistent cache. Earlier runs on the OLD
(pre-fix) image wrote into CACHE_DIR, and the sparse-MLA warmup loads its
autotune cache file from there on every boot. A fresh-cache cold start was
~15 min in when we stopped for the day.

**CONTINUE HERE TOMORROW:**
1. Node state to restore first: k3s is STOPPED (systemctl; will auto-start on
   boot after the shutdown, so nothing to do); the 24G swapfile
   /persistent/swapfile-temp is NOT in fstab (re-enable before any compile:
   `sudo swapon /persistent/swapfile-temp`); k3s should be STOPPED again
   during the compile to free RAM (`sudo systemctl stop k3s` + kill
   containerd-shim procs with k8s.io in cmdline).
2. Resume the fresh-cache cold start (cache at
   /persistent/runtime-state/vllm-dspark-cache is CLEAN -- built only by the
   fixed image; do NOT wipe it again; the partial ~50MB is resumable):
   `tmux new-session -d -s dsv4 "MODEL_DIR=/persistent/models/deepseek-ai--DeepSeek-V4-Flash-DSpark--model CACHE_DIR=/persistent/runtime-state/vllm-dspark-cache MAX_MODEL_LEN=262144 MAX_NUM_SEQS=8 /persistent/vllm-deepseek-v4-flash-sm120/examples/serve-dspark.sh 2>&1 | tee /persistent/runtime-state/vllm-dspark-serve.log"`
3. After "Application startup complete", test:
   `curl -s http://localhost:8000/v1/chat/completions -H 'Content-Type: application/json' -d '{"model":"DeepSeek-V4-Flash","messages":[{"role":"user","content":"Return only the result of 17 * 25."}],"temperature":0,"max_tokens":512}'`
4. If it WORKS: culprit was the stale cache. Cleanup: swapoff + rm swapfile,
   restore serve script memory cap to fit alongside k3s (or keep 18g if it
   fits at runtime), sync cache dir + model to NFS for other nodes, commit
   repo changes (os/lib/nvidia.sh iommu=pt -- pending the single-GPU
   smoke test: run a small single-GPU workload, confirm no IO_PAGE_FAULT).
5. If it STILL CRASHES: novel upstream bug; file against
   ormandj/vllm-deepseek-v4-flash-sm120 with the clean repro (author fixed
   ormandj/vllm-deepseek-v4-flash-sm120#17 same-day; we already confirmed contact on that PR). Optional plan C:
   :mtp image + deepseek-ai/DeepSeek-V4-Flash (non-DSpark) checkpoint --
   needs a ~150G download first.
6. Old (suspect) cache preserved at
   /persistent/runtime-state/vllm-dspark-cache.old-* for comparison; delete
   once resolved.

## Second occurrence (2026-11-21): a four-GPU Ubuntu server installed with the platform, same cause, same fix

The same failure appeared on a different machine class: four RTX PRO 6000 Blackwell Server Edition cards (driver 595.71.05) on an
AMD platform, Ubuntu 26.04 (kernel 7.0.0-28) with GRUB, control plane and inference node on the one machine. It was not installed
by the provisioner of this document, so nothing had added `iommu=pt`.

**Symptom.** Two tensor-parallel (TP=2) replicas stayed in `MODEL_LOADING` until the 1,800 s limit, then expired. Both containers stayed
`Up`. The container log ended at `vLLM is using nccl==2.30.7` and nothing was logged in the four hours that followed. All four GPUs
showed 100 % utilization at about 107 W with only 1.1 GB of VRAM in use (no weights loaded), and each replica container used about two
CPU cores. `nvidia-smi topo` showed every GPU pair as `SYS` (each GPU on its own NUMA node, no NVLink), and the deployment forced
`NCCL_P2P_LEVEL=SYS`. The kernel had booted with `iommu: Default domain type: Translated` and no `iommu=pt`. This is the symptom
checklist above, unchanged.

**Fix.** `iommu=pt` appended to `GRUB_CMDLINE_LINUX` in `/etc/default/grub` (the other parameters of the line are kept), `/etc/default/grub`
and `/boot/grub/grub.cfg` copied aside first, `update-grub`, one reboot. On a host without the provisioner's drop-in flow this is the whole
change. Before rebooting a remote machine, check that everything that must come back is enabled: the platform's two systemd units, Docker,
the remote-access path (here Tailscale and the bastion tunnel) and SSH. The platform's containers use the `on-failure` restart policy, so
they come back through the platform's own units, not through Docker.

**Result.** The machine was reachable again about four minutes after the reboot, and the control plane, inference node and all four GPUs
came back by themselves, with no GPU or IOMMU errors in the boot log.

- `/proc/cmdline` contains `iommu=pt`; `dmesg` says `iommu: Default domain type: Passthrough (set via kernel command line)`.
- All 129 IOMMU groups report type `identity` (before the change they were `DMA-FQ`, the translated mode).
- A throwaway NCCL test with default NCCL settings (no `NCCL_P2P_DISABLE`), `all_reduce` of a 256 MB tensor, three warm-up and 20 timed
  rounds, on GPU pairs 0+1, 2+3 and 0+2 across the NUMA nodes: every pair finished in 0.15 to 0.19 s, with the expected value. No
  `IO_PAGE_FAULT` or Xid lines in `dmesg`.
- Not measured in this record: the TP=2 profile itself on the fixed host, and a before-the-fix run of the same NCCL test. The test above
  shows that the collective now completes; the earlier hang is the evidence of the failure.

**What this adds to the first occurrence.**

- It is not specific to one GPU count or one provisioner: a stock Ubuntu install on an AMD multi-GPU host with all GPU pairs `SYS` hits it
  the same way, and a platform install does not set the parameter.
- The cause was first only "likely": the hang was recognized from the signature (100 % GPU, no VRAM growth, log frozen at NCCL
  initialization, translated IOMMU) before any test. A short NCCL test in a throwaway container on a GPU pair, then the same test after
  the reboot, separates this from a slow load without waiting for the 1,800 s limit.
- The flaw to remove is in the platform's host preparation: a multi-GPU AMD host with a translated IOMMU should be flagged (or the
  parameter set) before a tensor-parallel profile is started. Not built.

## Prevention

- This doc; symptom checklist above is grep-able for the next occurrence
- The param is in the provisioner source, so fresh installs cannot regress
- A host that was not installed by the provisioner (a platform install on stock Ubuntu) has no such parameter: check
  `/proc/cmdline` on every multi-GPU AMD host before the first TP=2 deployment (second occurrence above)
- Post-reboot check (`iommu=pt` in /proc/cmdline, zero IO_PAGE_FAULT) belongs
  in any future node health-check script that validates multi-GPU readiness
- When a "compiling" phase shows 100% util, check the cache-dir/VRAM/dmesg
  signals before trusting it (see table above)
