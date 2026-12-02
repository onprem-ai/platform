# PaddleOCR-VL: Kubelet Node-Memory Eviction Cascade Under Sustained Batch Load

> **Issue:** During a sustained batch run (~9 docs/min), the `rtx6000bw--paddleocr-vl` predictor
> pod was killed and recreated 5 times in one evening, then kept dying overnight even while idle
> (~19 dead pod replicas piled up in 16h). Every replacement pod died again within ~40 minutes
> while batch traffic continued. Requests sent during the outage windows failed.
>
> **This is NOT the same failure as 260713** (cgroup OOM kill). The v2.13.7 fix (9Gi limit)
> successfully removed the container-level OOM -- the pressure moved up one level: the pods are
> now killed by **kubelet node-memory eviction** (`status: Evicted`, exit 137, no kernel OOM
> traces). The fix surface is different: request sizing + vLLM cache caps + node budget, not
> the container limit.
>
> **Root cause chain:**
> 1. **Driver:** vLLM 0.10.2 in the `vlm-server` sidecar grows ~8 MB of host RSS per processed
>    document (multimodal input cache + prefix cache, both unbounded-by-default for this budget),
>    from 3.9 GiB fresh baseline to a ~8.9 GiB plateau -- pinned just under its 9Gi limit.
>    For OCR these caches have ~0% hit rate (every image is unique): pure RAM cost, no benefit.
> 2. **Amplifier:** the same batch pipeline also calls Gemma; the sglang pod grew 14.4 -> 16.9 GiB
>    (request 12Gi) during the same window and never released the memory.
> 3. **No headroom:** node allocatable is 23.1 GiB with 98% already requested (limits 232%).
>    Kubelet counts ACTIVE page cache as used memory, so its `memory.available` was 2.0 GiB
>    while node_exporter `MemAvailable` showed 8.7 GiB -- this also explains idle overnight
>    evictions from slow active_file creep.
> 4. **Victim selection:** kubelet evicts the pod most above its request. `vlm-server` requests
>    2Gi and uses up to 8.9 GiB (+6.9); Gemma requests 12Gi and uses 16.9 (+4.9). PaddleOCR is
>    therefore always the sacrifice; Gemma kept 99.93% uptime through the whole incident.

**Date:** 2026-07-20, first eviction 18:29 node-local (+02:00)
**Node:** 32 GiB RAM, no swap, app v2.13.8
**Service:** `rtx6000bw--paddleocr-vl` (KServe ISVC, 2 containers: `kserve-container` paddlex pipeline + `vlm-server` vLLM sidecar)
**Co-tenant:** `rtx6000bw--gemma-4-31b-it-nvfp4-sglang-mtp` (sglang)

---

## What the batch run saw

The endpoint stopped answering after roughly one hour of sustained load at ~9 calls/min
(around the 700th document); the smoke-test documents before the run had passed. The
pattern (a fixed amount of work, then a dead endpoint, not one trigger document) pointed
to resource growth in the predictor pod, which the node-side evidence below confirmed.

## Timeline (node-local, +02:00, Jul 20-21)

| Time | Event |
|------|-------|
| until 17:30 | `vlm-server` (pod `pj7sn`) flat at 5.41 GiB working set (elevated from earlier smoke runs; fresh-start baseline is 3.87 GiB) |
| 17:35-17:55 | Batch load ramps: 5.55 -> 8.77 GiB, ~70 MiB/min at ~9 docs/min (~8 MB/doc retained) |
| 18:00-18:25 | Plateau 8.81-8.91 GiB, pinned under the 9Gi container limit |
| 18:29 | **Eviction #1**: kubelet `memory.available` below 2Gi hard threshold; message names `vlm-server` using 9341812Ki vs 2Gi request. The first outage window begins |
| 18:29-19:13 | Replacement pod `28zvz` becomes ready, re-inflates 5.0 -> 8.74 GiB under continued runner traffic, **evicted 19:13** |
| 18:00-19:00 | Gemma sglang pod grows 14.4 -> 16.9 GiB (its own batch-driven calls), never returns it |
| 20:20-20:30 | Pod `77rpx` evicted after 10 min at its 3.9 GiB **baseline** -- node was below threshold without any Paddle growth (Gemma + active page cache squeeze) |
| overnight | Two more idle evictions (~01:00 and 03:30) with `vlm-server` flat at 3.87 GiB; active_file cache had crept 5.5 -> 6.1 GiB and kubelet counts it as used |

## Key mechanics worth remembering

### 1. Eviction != OOM kill, and the telemetry differs

- `kubectl get pod` shows `Evicted` / `ContainerStatusUnknown` / even `Completed` (graceful
  termination during soft eviction gives exit 0). Exit code 137 appears for hard kills.
- **No kernel OOM traces** (`dmesg` clean) -- the decision is kubelet's, based on its own
  `memory.available` signal.
- Node config: `eviction-hard=memory.available<2Gi`, `eviction-soft=<3Gi` (30s grace),
  `system-reserved=memory=6Gi` (`/etc/rancher/k3s/config.yaml`).

### 2. Kubelet's memory math is not `free -h`

Kubelet computes `memory.available = capacity - workingSet(root cgroup)` where working set
counts **active file pages as used**. During the 03:30 idle eviction, node_exporter showed
8.7 GiB `MemAvailable` while kubelet saw 2.0 GiB. When reasoning about evictions, query
`node_memory_Active_file_bytes` too, not just `MemAvailable`.

### 3. vLLM multimodal host-RAM growth is a known, documented behavior

The sidecar runs `paddleocr genai_server --backend vllm` (vLLM **0.10.2**) with only
`gpu-memory-utilization` and `max-num-seqs` configured -- no CPU-side cache controls:

- Multimodal input cache: `VLLM_MM_INPUT_CACHE_GIB` unset -> default 4 GiB, and the cache is
  held **in both** the APIServer and EngineCore processes.
- Prefix caching: on by default.
- Upstream references: vllm-project/vllm#12973 (multimodal CPU-RAM growth; mitigations
  `VLLM_MM_INPUT_CACHE_GIB`, `--disable-mm-preprocessor-cache`), vllm-project/vllm#28726 (0.10.x grows then
  plateaus once caches fill -- exactly the observed 3.87 -> ~8.9 shape; 0.11.1+ grows without
  bound, fixed upstream Feb 2026 by vllm-project/vllm#34183).

For an OCR workload every image is unique, so both caches are ~0% hit rate. The growth is
"designed" caching, not a classic leak -- but it is indistinguishable from one at node level.

### 4. Evicted pods leave no logs retrievable via the K8s API

After eviction, containers are garbage-collected. `kubectl logs` returns
`unable to retrieve container logs for containerd://...`. Our `GET /api/pods/logs`
(including `previous=true`) reads through the same API, so the UI log view is empty --
`previous` only helps for in-place container restarts, not pod replacement. The signals that
DO survive: pod `status.reason=Evicted` + message (which container, how much over request),
events (`GET /api/pods/events`), and `last_state.terminated` in `GET /api/pods/detail`.
Only root-readable `/var/log/pods/` files on the node may retain the actual log text.

### 5. Restarting the container by hand

Yes: `POST /api/inference-services/restart` (deletes predictor pods for recreation) and
`POST /api/pods/restart` are operator-accessible from the UI. But during this incident a
manual restart would not have helped: the ReplicaSet recreated pods automatically anyway;
each needed ~10 min to become ready and then died again under the continuing batch load.

## Detection gaps

- The 260713 follow-up alert (`ContainerMemoryNearLimit`) watches container limits -- it does
  not cover node-pressure evictions. A node-level `memory.available` (kubelet semantics,
  i.e. including active_file) alert is missing.
- Nothing surfaced "pod was evicted N times" to the operator; the status page showed red
  windows but no cause. The eviction reason string (which container, usage vs request) is
  available in the pod status and would have answered the operator's question directly.

## Prevention candidates (evaluated, NOT yet implemented)

1. **Cap/disable the useless caches** in the catalog vLLM config
   (`app/backend/catalog/rtx6000bw/paddleocr-vl/inference.yaml`, vlm-server backend config):
   `VLLM_MM_INPUT_CACHE_GIB` small or `--disable-mm-preprocessor-cache`, plus
   `--no-enable-prefix-caching` for OCR. Attacks the growth itself; likely makes the pod fit
   permanently.
2. **Raise `vlm-server` memory request** toward real steady state (fresh baseline alone is
   3.9 GiB vs the 2Gi request) so it stops being the automatic eviction victim. Requires (1)
   first on this node's budget, or the request will not schedule.
3. **Node budget review:** 98% requested / 232% limits with kubelet's active-file accounting
   means even idle drift can evict.
4. **Evicted-pod log retention** and an eviction/node-pressure alert.
5. A circuit breaker and throttling in the client are sound but insufficient alone: at ~8 MB/doc
   retained, no restart cadence saves an unfixed pod over a long batch run.
