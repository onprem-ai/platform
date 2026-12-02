# PaddleOCR-VL Sidecar: RAM OOM Kill, Then Permanent VRAM Restart Deadlock

> **Issue:** The `vlm-server` sidecar of `rtx6000bw--paddleocr-vl` was OOM-killed by the kernel
> after days of running pinned against its 6Gi memory limit, then entered a permanent
> CrashLoopBackOff (112+ restarts over ~10h) because vLLM's startup check demands more free VRAM
> than exists once the other GPU tenants hold their allocations.
>
> **Root Cause (two chained defects):**
> 1. **RAM:** the 6Gi limit is below the sidecar's real steady-state footprint (~5.0 GB anon +
>    1.37 GB `/dev/shm`, which counts against the same cgroup). The container thrashed at its
>    ceiling for days (cgroup failcnt 1.1 BILLION) before the OOM killer fired. No workload
>    spike — traffic was flat probe-only (120 req/h) the whole time.
> 2. **VRAM:** restart requires `gpu-memory-utilization (0.08) x 95 GiB = 7.6 GiB` free, but only
>    ~6 GiB was free. The original deploy only fit because of container start order (sidecar
>    allocates VRAM before the pipeline container loads its 5.2 GiB of models); a sidecar-only
>    restart inverts that order. Additionally, sglang (Gemma) had grown ~3.3 GiB past its
>    `--mem-fraction-static 0.83` budget during its first real speculative-decode generation
>    and never returned it.
>
> **Resolution:** Full pod restart required (restores start order). Not self-healing — the pod
> stays 1/2 NotReady indefinitely without operator action.

**Date:** 2026-07-13 (OOM kill at 01:13 node-local, +02:00)
**Node:** customer node
**Service:** `rtx6000bw--paddleocr-vl` (KServe ISVC, 2 containers: `kserve-container` paddlex pipeline + `vlm-server` vLLM sidecar)
**Co-tenant:** `rtx6000bw--gemma-4-31b-it-nvfp4-sglang-mtp` (sglang)
**Hardware:** NVIDIA RTX PRO 6000 Blackwell (97887 MiB VRAM)

---

## Timeline (node-local, +02:00)

| Time | Free VRAM (DCGM) | Event |
|------|-----------------|-------|
| Jul 01 22:22 | 6.7 GiB after | Pod deployed. Start order: `vlm-server` allocates ~5 GiB VRAM first, then `kserve-container` loads pipeline models (5.2 GiB) |
| Jul 02 08-11h | 5.2 GiB | Small VRAM growth (pipeline warmup); free VRAM now BELOW the 7.6 GiB the sidecar would need to restart -- **deadlock latent from day 2** |
| Jul 02 - Jul 11 | ~5.0 GiB | Steady. Only probe traffic (2 req/min, flat). `vlm-server` cgroup already thrashing at its 6Gi RAM ceiling (failcnt accumulates to 1.1e9) |
| Jul 11 16:38 | drops to 1.7 GiB | sglang serves its FIRST substantial generation (302-token prefill, ~1300-token speculative decode). torch caching allocator grows +3.3 GiB past the static fraction, never returns it |
| Jul 13 01:13 | -- | Kernel OOM killer (memcg, CONSTRAINT_MEMCG) kills `VLLM::EngineCore` in `vlm-server`: `usage 6291456kB, limit 6291456kB, failcnt 1102132167`. Fatal fault was a page-cache re-fault of executable code (`xfs_filemap_fault`) -- classic limit-thrash death |
| Jul 13 01:13+ | 6.7 GiB | Sidecar restart loop begins: vLLM startup check `free 5.9 GiB < desired 7.6 GiB` -> exit 1, forever. 112 restarts / 2533 backoff events in ~9.5h |

---

## Root Cause 1: RAM limit below real footprint (the trigger)

`vlm-server` runs `paddleocr genai_server --backend vllm` (PaddleOCR-VL-1.5-0.9B). Its
steady-state host-memory footprint under idle probe load:

```
anon   5.03 GB   (vLLM APIServer + EngineCore processes)
shmem  1.37 GB   (/dev/shm -- Memory-medium emptyDir, torch mp IPC)
       -------
       ~6.4 GB   vs limit 6Gi (6.44 GB)
```

Two things made this lethal rather than obvious:

1. **`/dev/shm` counts against the container memory limit.** The `dshm` emptyDir
   (`medium: Memory`, `sizeLimit: 2Gi`) is charged to the same cgroup. The limit was probably
   sized for the process alone.
2. **Linux memcg degrades gracefully until it doesn't.** With anon+shmem filling the limit,
   the kernel serviced the overage by continuously evicting the container's own file pages
   (executable code!) and re-faulting them. failcnt 1,102,132,167 means the container lived
   in this thrash state for days while looking "Running 1/1 healthy". The OOM kill happens
   only when reclaim finally fails -- days after the container was effectively out of memory.

**Signal we missed:** failcnt / working-set-vs-limit. See Detection Gaps.

## Root Cause 2: VRAM restart deadlock (why it never recovered)

vLLM refuses to start unless `free VRAM >= gpu-memory-utilization x total`:

```
ValueError: Free memory on device (5.9/94.97 GiB) on startup is less than desired
GPU memory utilization (0.08, 7.6 GiB).
```

Three interacting facts:

1. **Start-order dependency.** `kserve-container` deliberately waits for the sidecar's
   `/health` before starting paddlex (which loads PP-DocLayoutV3 etc., 5.2 GiB VRAM). So at
   pod creation the sidecar always sees a mostly-free card. When ONLY the sidecar restarts,
   the pipeline container keeps running and keeps its 5.2 GiB -- the fit that worked at pod
   creation is now impossible. Kubernetes has no "restart the whole pod when one container
   crashloops" semantics by default.
2. **sglang exceeds `--mem-fraction-static`.** Gemma's scheduler holds 84.4 GiB against a
   0.83 x 97.9 = 81.2 GiB static budget (+3.2 GiB). The overshoot happened during the first
   real speculative-decode generation (activation/workspace allocations outside the static
   pool; torch caching allocator retains them). `mem-fraction-static` is a floor plan, not a
   ceiling.
3. **vLLM's check is stricter than its usage.** The sidecar actually held only ~5.06 GiB
   (measured: DCGM free jumped 1658 -> 6717 MiB when it died), but the startup check demands
   the full utilization fraction (7.6 GiB) free. It would physically fit today; the check
   math blocks it.

Net: total VRAM plan on this card was `81.2 (gemma min_gi 79) + 7.6 (paddle min_gi 8) +
5.2 (paddle pipeline, unbudgeted!) = 94 GiB` of 95.6 usable -- near-zero slack, and the
pipeline container's own VRAM is not represented in any `min_gi` budget at all.

---

## Where these values come from (repo)

| Value | Source |
|-------|--------|
| `memory: 6Gi` limit on vlm-server | `app/backend/catalog/rtx6000bw/paddleocr-vl/inference.yaml:233` |
| `/dev/shm` 2Gi Memory emptyDir | `app/backend/catalog/rtx6000bw/paddleocr-vl/inference.yaml:238-243` |
| `gpu-memory-utilization: ${GPU_MEMORY_UTILIZATION}` | `app/backend/catalog/rtx6000bw/paddleocr-vl/inference.yaml:209` |
| `min_gi: 8` (-> 0.08 on this card) | `app/backend/catalog/rtx6000bw/paddleocr-vl/inference.yaml:89` |
| Utilization formula `min(0.95, memory_total_gi / system_gpu_gi)` | `app/backend/app/services/catalog_service.py:836` |
| Gemma `--mem-fraction-static ${GPU_MEMORY_UTILIZATION}` (min_gi 79 -> 0.83) | `app/backend/catalog/rtx6000bw/gemma-4-31b-it-nvfp4-sglang-mtp/inference.yaml:139,83-87` |
| VRAM annotations (`ai-node.io/vram-*-gi`) | `app/backend/app/services/catalog_service.py:1036-1051` |

---

## Key Diagnostic Signals

```bash
# 1. Which container is crashing, exit code, restart count
kubectl describe pod -n inference <pod> | grep -A8 "Last State"

# 2. The vLLM startup refusal (the loop, NOT the original death)
kubectl logs -n inference <pod> -c vlm-server --previous | grep "Free memory on device"

# 3. The original death: kernel memcg OOM report (survives container restarts)
sudo dmesg -T | grep -B5 -A60 "invoked oom-killer"
# Read: usage==limit, failcnt (chronic thrash if huge), anon vs shmem split,
# task_memcg pod UID identifies the victim container

# 4. Who holds the VRAM now
nvidia-smi --query-compute-apps=pid,process_name,used_memory --format=csv
cat /proc/<pid>/cgroup   # map PID -> pod/container

# 5. VRAM history (DCGM is scraped; per-GPU, not per-process)
# query vmsingle: DCGM_FI_DEV_FB_FREE over 12d, step 3h -> shows exactly when free
# memory stepped down, correlate with pod logs

# 6. Was there real traffic? (rule out workload spike)
kubectl logs -n inference <pod> -c kserve-container --timestamps \
  | grep -oE "^....-..-..T.." | sort | uniq -c   # requests per hour

# 7. Rotated logs survive kubectl log rotation
sudo ls /var/log/pods/<ns>_<pod>_<uid>/<container>/   # 0.log.<ts>.gz etc.
```

---

## Detection Gaps

1. **No cadvisor/kubelet container-memory metrics are scraped** on the node (only
   kube-state-metrics limits/requests exist in VictoriaMetrics). Days of memory thrash
   (working set == limit, failcnt climbing by ~thousands/sec) were invisible. Scraping
   `container_memory_working_set_bytes` + alerting at >90% of limit would have caught this
   ~10 days early.
2. **No alert on CrashLoopBackOff.** The pod sat 1/2 NotReady with 112 restarts for ~10h
   on a customer machine with nothing firing.
3. **No VRAM-slack alert.** DCGM free-memory data was in VictoriaMetrics the whole time;
   free < (any tenant's restart requirement) is a computable red flag.
4. **Related earlier learning:** `260610-sglang-scheduler-degradation.md` -- same theme:
   container-level health does not reflect service health, and restart semantics on
   multi-container GPU pods are footguns.

---

## Open Questions

1. Can the paddlex pipeline container's VRAM (5.2 GiB, currently unbudgeted) be represented
   in the catalog memory profile so the packing math sees it?
2. What slack should the utilization formula reserve for sglang static-fraction overshoot
   (observed +3.2 GiB on gemma-4-31b; is it bounded by model/config)?
3. Is vlm-server's ~5 GB anon footprint reducible (e.g. lower `max-num-seqs 32`), or is
   raising the limit the honest fix?
4. Should sidecar death restart the whole pod (liveness probe on kserve-container against
   `localhost:8090/health`), restoring the start-order guarantee automatically?
