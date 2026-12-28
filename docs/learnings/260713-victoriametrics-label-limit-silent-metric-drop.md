# VictoriaMetrics Silently Dropped ALL Container Metrics on GPU Nodes (Label Limit)

> **Issue:** No `container_memory_*` / `container_cpu_*` (cadvisor) or kubelet metrics ever
> existed on GPU fleet nodes. Nobody noticed for 12+ days: the scrape targets showed `up`
> with no errors, while `KubeletDown` and `RowsRejectedOnIngestion` alerts -- which correctly
> identified the problem -- fired into a no-op Alertmanager receiver, buried among permanent
> k3s false positives. The blindness was discovered only while investigating an incident
> (a container thrashed at its memory limit for ~10 days with zero metric visibility).
>
> **Root Cause:** The victoria-metrics-k8s-stack chart's default kubelet/cadvisor
> `VMNodeScrape` contains `action: labelmap, regex: __meta_kubernetes_node_label_(.+)`,
> which copies EVERY node label onto EVERY scraped series. GPU nodes carry **114 labels**
> (node-feature-discovery `cpu-cpuid.*` + NVIDIA GPU feature discovery `nvidia.com/*`).
> VictoriaMetrics (>= v1.108.0) DROPS any incoming series with more than
> `-maxLabelsPerTimeseries` (default 40) labels -- silently from the writer's perspective,
> counted only in `vm_rows_ignored_total{reason="too_many_labels"}` (2.6e9 rows on the
> observed node).
>
> **Resolution:** Override the kubelet scrape's `relabelConfigs` to stop the labelmap
> (keep `node`, `metrics_path`, `job`). Keep the 40-label limit -- it is a legitimate
> cardinality guardrail and raising it would have masked the bug. Also disable the
> k3s-impossible control-plane scrape jobs that generated the alert noise.

**Date:** 2026-07-13 (discovered while investigating `260713-paddleocr-vlm-ram-oom-vram-restart-deadlock.md`)
**Node observed:** customer node (behavior is fleet-wide: every GPU node)
**Stack:** victoria-metrics-k8s-stack 0.69.0, VictoriaMetrics v1.134.0, k3s
**Fix:** `zarf/values/victoria-metrics.yaml` (kubelet relabel override + k3s scrape disables),
`ContainerMemoryNearLimit` VMRule. Alert *delivery* is a separate change (`docs/architecture/metrics-and-observability.md`).

---

## The Failure Chain

```
node-feature-discovery + GPU feature discovery
  -> node has 114 labels (cpu-cpuid.AVX2, nvidia.com/cuda.driver.major, ...)
    -> chart-default VMNodeScrape labelmap copies ALL of them onto every
       kubelet/cadvisor series
      -> every series has ~120 labels > -maxLabelsPerTimeseries (40)
        -> vmsingle drops every row at ingestion (too_many_labels)
          -> zero kubelet/cadvisor series in storage
            -> KubeletDown + RowsRejectedOnIngestion fire (CORRECT!)
              -> Alertmanager routes to `blackhole` receiver -> nobody notified
                -> alerts page unusable anyway: KubeSchedulerDown,
                   KubeControllerManagerDown, ScrapePoolHasNoTargets fire
                   permanently (k3s runs these in-process; jobs can never succeed)
```

Every step is individually reasonable. The combination produced 12 days of total
container-metrics blindness that *looked healthy from every dashboard*.

## Why It Was Hard to See

1. **The scrape layer reported success.** `vmagent /api/v1/targets` showed the cadvisor
   target `up`, `lastError: ""`. The scrape DID succeed -- rows died later, at ingestion
   into vmsingle. Lesson: "target is up" only proves collection, not storage. The gap
   between the two is visible only in `vm_rows_ignored_total`.
2. **Drop-at-ingestion is silent by design at the source.** Since VictoriaMetrics
   v1.108.0, over-limit series are dropped whole (before that: labels were truncated,
   causing silent collisions -- arguably worse). The only signals are the ingestion
   counter and vmsingle logs.
3. **The correct alerts were indistinguishable from noise.** `KubeletDown` firing since
   day one reads as "yet another k3s false positive" right next to `KubeSchedulerDown`
   and `KubeControllerManagerDown`, which really are false positives on k3s. Permanent
   false alarms train operators (and engineers reading the alert page) to ignore the page.

## Diagnostic Signals (fast path for next time)

```bash
# Is storage rejecting rows? THE key counter -- nonzero and growing = investigate now
curl -s http://<vmsingle>:8428/metrics | grep vm_rows_ignored_total

# Does the metric exist at all? (instant query, not just dashboards)
curl -sG http://<vmsingle>:8428/api/v1/query \
  --data-urlencode 'query=count(container_memory_working_set_bytes)'

# Scrape layer vs storage layer: target can be 'up' while all its rows are dropped
curl -s http://<vmagent>:8429/api/v1/targets | <filter for pool/health/lastError>

# How many labels does the node carry? (>40 = labelmap will poison every series)
kubectl get node <node> -o jsonpath='{.metadata.labels}' | python3 -c \
  "import json,sys; print(len(json.load(sys.stdin)))"
```

## Decisions Worth Remembering

- **Fix the sender, keep the guardrail.** The 40-label limit caught a real config bug.
  Raising `-maxLabelsPerTimeseries` would have "restored" metrics while baking 114 junk
  labels into every stored series (index bloat, and the next node with more hardware
  labels breaks again). Node identity belongs in ONE label (`node`), not 114.
- **Chart defaults assume small label counts.** Any cluster running node-feature-discovery
  or GPU feature discovery exceeds 40 node labels easily. When adopting a
  kube-prometheus-stack-style chart on such nodes, audit every `labelmap` relabel rule.
- **Detection is worthless without delivery.** This is the second incident where
  the alert pipeline technically worked and nobody was told. Air-gapped fleet means
  external receivers are not the answer; alerts must surface in the app UI.
- **A permanently-firing alert is a bug, not a shrug.** k3s-impossible scrape jobs should
  be disabled, not tolerated. Target state: zero firing alerts on a healthy node, so that
  one red line MEANS something.

## References

- Incident that exposed this: `docs/learnings/260713-paddleocr-vlm-ram-oom-vram-restart-deadlock.md`
- Alert delivery: `docs/architecture/metrics-and-observability.md`
- VictoriaMetrics label-limit behavior: https://docs.victoriametrics.com/victoriametrics/keyconcepts/
  (limit + drop semantics), https://github.com/VictoriaMetrics/VictoriaMetrics/issues/7661
  (default raised 30 -> 40 because "default k8s monitoring can easily exceed" 30),
  v1.108.0 changelog (drop whole series + `vm_rows_ignored_total` reasons)
- Fix: `zarf/values/victoria-metrics.yaml`,
  `zarf/manifests/infrastructure/victoria-metrics/vmrule-container-memory.yaml`
