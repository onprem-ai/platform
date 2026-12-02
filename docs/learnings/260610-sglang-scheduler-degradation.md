# SGLang Scheduler Degradation — Silent Throughput Collapse

> **Issue:** SGLang inference pod appeared healthy (Running 1/1, Ready, 0 restarts) but decode
> throughput collapsed from ~510 tok/s to 0.3 tok/s. The scheduler process was alive but
> effectively frozen, producing near-zero GPU utilization despite 77 GiB VRAM allocated.
>
> **Root Cause:** The sglang scheduler entered a degenerate internal state from which it never
> recovered. The process continued running, health checks eventually passed (with 13-60s delays),
> and Kubernetes never restarted the pod because there is no liveness probe — only a readiness
> probe with a very high failureThreshold (70).
>
> **Resolution:** Pod restart required. The scheduler state is unrecoverable without process restart.

**Date:** 2026-06-10
**Service:** `rtx6000bw--qwen36-35b-a3b-sglang-1m`
**Image:** `onpremai/sglang-blackwell:v0.5.11`
**Hardware:** NVIDIA RTX PRO 6000 Blackwell (98 GiB VRAM)

---

## Timeline (UTC)

| Time | Decode tok/s | Event |
|------|-------------|-------|
| 04:05 | ~510 | Healthy. Generating with 160K+ context tokens, 2 concurrent requests |
| 05:05 | ~250-530 | Still healthy. Multiple conversations being served |
| 05:11:09 | — | Prefill: 2240 new + 8128 cached tokens |
| 05:11:12 | **10** | First throughput drop |
| 05:11:47 | — | Prefill: 192 new + 48704 cached tokens (follow-up to ~49K conversation) |
| 05:11:51 | **6** | Degraded. 59K tokens across 2 running requests |
| 05:12-05:18 | 3-15 | Continues degrading |
| 05:30 | **0.5** | Severely degraded |
| 05:48+ | **0.3** | Essentially frozen. Never recovers |

Input throughput (prefill) also collapsed: from 85K tok/s to 1-5 tok/s.

---

## Why Kubernetes Didn't Restart the Pod

The inference.yaml configures only a **readiness probe**, no liveness probe:

```yaml
readinessProbe:
  httpGet:
    path: /health
    port: 8080
  initialDelaySeconds: 15
  periodSeconds: 10
  timeoutSeconds: 5
  failureThreshold: 70   # tolerates 700s of consecutive failures before marking NotReady
```

The sglang `/health` endpoint eventually responds (after 13-60s) because the server IS alive —
the scheduler is just extremely slow. So the readiness probe oscillates between passing and
failing (5s timeout vs 13-60s response time), but never hits 70 consecutive failures. Without
a liveness probe, Kubernetes has no mechanism to restart the pod.

---

## What the Monitoring Stack Saw

### Status probe (detected the issue)

The status-probe runs 3 probes per cycle (60s interval) with a 30s timeout:

| Probe target | Result | Why |
|---|---|---|
| **pod** (direct to pod IP:8080) | **Timeout every cycle** | `/v1/chat/completions` hangs >30s because scheduler processes at 0.3 tok/s |
| **lan** (via ai-gateway LoadBalancer) | Success | Gateway routes to sglang; the tiny canary request eventually completes within timeout |
| **public** (via public URL) | Success | Same path as LAN |

Result: **2/3 successful** every cycle. The `LlmPodFailure` VMRule (fires at <70% pod success
over 5m) should trigger, correctly identifying the pod as unhealthy.

### AI gateway metrics (had the data, no alert)

The output-token counter (`onprem_ai_api_gateway_tokens_total{token_type="output"}`) captured the
throughput collapse in real traffic. `onprem_ai_api_gateway_time_to_first_token_seconds` captured
the TTFT spike. But **no VMRule exists** for throughput
degradation or latency spikes — only the binary up/down probe success rules.

### SGLang native metrics (not available)

SGLang exposes `/metrics` with scheduler queue depth, running request count, KV cache stats —
but `--enable-metrics` is not passed in the launch command, and no VMPodScrape exists to
collect it.

---

## Key Diagnostic Signals

When investigating a suspected scheduler degradation, these are the signals to check:

```bash
# 1. Decode throughput from pod logs (most direct signal)
kubectl logs <pod> -n inference --tail=500 | grep "Decode batch" | tail -10
# Look for: gen throughput (token/s) — healthy is 200-500+, degraded is <10

# 2. Detokenizer heartbeat failures
kubectl logs <pod> -n inference --tail=500 | grep -c "Health check failed"
# Occasional failures are normal; continuous (every 10s) = scheduler stuck

# 3. GPU utilization
nvidia-smi
# 0% GPU-Util with high VRAM allocated = scheduler not scheduling work

# 4. Direct health endpoint timing
timeout 60 curl -s -w "\nTIME: %{time_total}s\n" "http://<pod-ip>:8080/health"
# Healthy: <1s. Degraded: 13-60s. Frozen: timeout

# 5. Status probe metrics in VictoriaMetrics
# llm_probe_success{endpoint_type="pod"} = 0 while {endpoint_type="lan"} = 1
# = pod is partially responsive but too slow for direct probes
```

---

## Detection Gaps and Improvements

### Gap 1: No alert on latency / throughput degradation

The existing `LlmPodFailure` VMRule catches binary probe failures but cannot distinguish
"pod is down" from "pod is alive but degraded." A throughput-collapse alert would surface
this faster and more specifically.

**Proposed VMRule — probe TTFT spike (no code changes needed):**

```yaml
# Alert when pod-level probe TTFT exceeds 15s for 2+ minutes
# The status probe already pushes llm_probe_ttft_ms every 60s
- alert: LlmPodTtftDegraded
  expr: llm_probe_ttft_ms{endpoint_type="pod"} > 15000
  for: 2m
  labels:
    severity: warning
  annotations:
    summary: "Pod TTFT degraded for {{ $labels.model_id }}"
```

**Proposed VMRule — gateway throughput collapse (no code changes needed):**

```yaml
# Alert when real-traffic output TPS drops below threshold while requests flow
- alert: LlmThroughputCollapse
  expr: |
    sum by (routing_model_id) (rate(onprem_ai_api_gateway_tokens_total{token_type="output"}[5m])) < 5
    and sum by (routing_model_id) (rate(onprem_ai_api_gateway_requests_total[5m])) > 0
  for: 3m
  labels:
    severity: critical
```

### Gap 2: No liveness probe → no auto-restart

A liveness probe would make Kubernetes restart the pod automatically when the scheduler freezes.

**Proposed addition to inference.yaml:**

```yaml
livenessProbe:
  httpGet:
    path: /health
    port: 8080
  initialDelaySeconds: 900   # allow full startup (model loading)
  periodSeconds: 30
  timeoutSeconds: 60          # longer than readiness to avoid false positives
  failureThreshold: 3         # restart after 3 consecutive failures (90s)
```

Trade-off: during legitimate heavy long-context generation (e.g. 1M context), the health
endpoint may be slow. The 60s timeout accommodates this — the degraded state we observed
had 13-60s health response times, but a healthy server under load responds in <1s.

### Gap 3: SGLang native metrics not collected

Enabling `--enable-metrics` and deploying the VMPodScrape (already designed in the
status-page proposal but never deployed) would give direct visibility into scheduler
internals: queue depth, running request count, KV cache utilization. This would enable
alerts like "running requests > 0 but output tokens near zero = scheduler stuck."

---

## Configuration at Time of Failure

```
--model-path /model
--served-model-name qwen36-35b-a3b
--context-length 1048576
--max-running-requests 4
--quantization compressed-tensors
--kv-cache-dtype fp8_e5m2
--mem-fraction-static 0.71
--mamba-scheduler-strategy extra_buffer
--page-size 64
--speculative-algorithm EAGLE
--speculative-num-steps 3
--speculative-eagle-topk 1
--speculative-num-draft-tokens 4
```

This is a complex configuration combining: hybrid Mamba/Transformer architecture (Qwen 3.6),
EAGLE speculative decoding, 1M context length, and the `extra_buffer` mamba scheduler strategy.
Any of these could contribute to scheduler instability under concurrent load.

---

## Open Questions

1. Is `extra_buffer` mamba scheduler + EAGLE speculative decoding a known unstable combination
   in sglang v0.5.11? Check sglang GitHub issues.
2. Would upgrading to a newer sglang version fix the underlying scheduler bug?
3. Should `--max-running-requests` be reduced from 4 to 2 to lower scheduler contention?
4. Could the 1M context-length with page-size 64 cause memory fragmentation that triggers
   the degradation?

---

## References

- Journal entry: `app/backend/catalog/rtx6000bw/qwen36-35b-a3b-sglang-1m/journal/2026-06-10_scheduler_degradation_investigation.md`
- Existing alert rules: `zarf/manifests/infrastructure/victoria-metrics/vmrule-llm-probe-outage.yaml`
- Status probe code: `app/backend/app/status_probe/`
