# 2026-08-19 - Vast.ai H200 FP8 DFlash Deployment

**Goal:** Reproduce a fast, single-GPU Muse Glimmer deployment on a Vast.ai
H200 with persistent storage and DFlash multi-token speculative decoding.

## Important Hardware Difference

The catalog entry in the parent directory is the validated RTX PRO 6000
Blackwell deployment. Do not run that manifest unchanged on an H200.

- RTX PRO 6000 Blackwell is SM120 and supports native NVFP4/MXFP8 execution.
- H200 is Hopper SM90 and supports native FP8, but not native Blackwell NVFP4.
- The catalog checkpoint `RadixArk/Muse-Glimmer-NVFP4` and its narrow SM120
  SGLang source patch are therefore not the H200 deployment described here.
- The H200 deployment starts from the BF16 target checkpoint and applies
  SGLang online FP8 quantization while loading it.

This is a separate hardware profile, not evidence that the Blackwell catalog
manifest is portable to Hopper.

## Pinned Artifacts

The successful deployment used these immutable artifacts:

- Runtime image:
  `lmsysorg/sglang@sha256:b8022194176049aaa472943cf8ba9ecb0d8740a42442592327832b6887e622a7`
- Target repository: `meta-models/Muse-Glimmer-30B`
- Target revision: `a4e59da52a7bc87ae7251dd5545c0dd437c44b68`
- Target download size: approximately 59.6 GB
- DFlash repository: `meta-models/Muse-Glimmer-30B-assistant`
- DFlash revision: `e8192f3a8f617f74be2ce220360c89ef4789f39f`
- DFlash download size: approximately 5.1 GB

Do not replace revisions or the image digest with `main` or `latest`.

## Vast.ai Resources

The successful instance had:

- One NVIDIA H200 with 143,771 MiB VRAM and compute capability 9.0.
- NVIDIA driver 580.159.03 and host CUDA compatibility through 13.0.
- A verified host with approximately 99.8% reliability.
- A 400 GB persistent local volume mounted at `/data`.
- A 40 GB disposable container disk.
- One registered SSH key before instance creation.

After both repositories were downloaded, the persistent volume used about
61 GB. The 400 GB allocation leaves ample room for logs, caches, and future
artifacts.

Vast local volumes are tied to one physical machine. A volume can only attach
to instances on that same machine. Record the returned volume ID after
creation; do not try to infer or match a volume later.

## Find an Explicit Offer

Offer IDs, volume offer IDs, availability, and prices are transient. Search at
deployment time and inspect the selected result before creating anything:

```bash
vastai search offers \
  'gpu_name=H200 num_gpus=1 rentable=true disk_space>=40 static_ip=true direct_port_count>=2' \
  --storage 40 \
  --order dph_total \
  --limit 10 \
  --raw
```

Select an offer explicitly after checking all of these fields:

- `id`
- `gpu_name`
- `num_gpus`
- `compute_cap`
- `driver_version`
- `reliability`
- `dph_total`
- `inet_down_cost`
- `inet_up_cost`
- `avail_vol_ask_id`
- `avail_vol_size`

Do not automatically substitute an H200 NVL or H200 offer that lacks a volume
offer. Fail if any required field is absent.

## Create the Instance and Volume

Set the IDs from the explicitly selected offer:

```bash
OFFER_ID=<explicit-offer-id>
VOLUME_OFFER_ID=<explicit-volume-offer-id>

vastai create instance "$OFFER_ID" \
  --image 'lmsysorg/sglang@sha256:b8022194176049aaa472943cf8ba9ecb0d8740a42442592327832b6887e622a7' \
  --disk 40 \
  --ssh \
  --direct \
  --create-volume "$VOLUME_OFFER_ID" \
  --volume-size 400 \
  --mount-path /data \
  --label muse-glimmer-h200-fp8-dflash \
  --cancel-unavail \
  --raw
```

`--cancel-unavail` is intentional. If scheduling fails, do not create a
stopped instance on an unavailable offer while storage charges continue.

Poll `vastai show instance <instance-id> --raw` until `actual_status` is
`running`. Treat `exited`, `unknown`, or `offline` as terminal failures rather
than polling forever.

If the local SSH key was not the account default used at creation, attach its
public key explicitly:

```bash
vastai attach ssh <instance-id> "$(cat ~/.ssh/id_ed25519.pub)" --raw
```

## Download the Pinned Models

Run these commands inside the instance:

```bash
mkdir -p /data/models /data/logs

hf download meta-models/Muse-Glimmer-30B \
  --revision a4e59da52a7bc87ae7251dd5545c0dd437c44b68 \
  --local-dir /data/models/muse-glimmer-30b-bf16

hf download meta-models/Muse-Glimmer-30B-assistant \
  --revision e8192f3a8f617f74be2ce220360c89ef4789f39f \
  --local-dir /data/models/muse-glimmer-30b-assistant
```

Verify the paths and available storage before starting SGLang:

```bash
du -sh /data/models/muse-glimmer-30b-bf16 \
       /data/models/muse-glimmer-30b-assistant
df -h /data
```

## Reproduction Launch Command

The localhost-only bring-up used the arguments below without `--api-key`.
Adding authentication does not alter model execution or the measured GPU
profile, and is required here so the documented procedure is safe to reuse
with an Internet-facing port.

Require an explicit API key before launch. Never put a real key in this
repository or shell history:

```bash
if [ -z "${SGLANG_API_KEY:-}" ]; then
  echo "SGLANG_API_KEY is required" >&2
  exit 1
fi

python3 -m sglang.launch_server \
  --model-path /data/models/muse-glimmer-30b-bf16 \
  --served-model-name muse-glimmer-30b \
  --host 0.0.0.0 \
  --port 8000 \
  --api-key "$SGLANG_API_KEY" \
  --enable-metrics \
  --quantization fp8 \
  --kv-cache-dtype fp8_e4m3 \
  --attention-backend fa3 \
  --context-length 131072 \
  --mem-fraction-static 0.85 \
  --max-running-requests 64 \
  --language-model-only \
  --reasoning-parser muse \
  --tool-call-parser muse \
  --speculative-algorithm DFLASH \
  --speculative-draft-model-path /data/models/muse-glimmer-30b-assistant \
  --speculative-draft-model-quantization fp8 \
  --speculative-draft-kv-cache-dtype fp8_e4m3 \
  --speculative-dflash-block-size 16
```

Precision is therefore:

- Target weights: online FP8 from the pinned BF16 checkpoint.
- DFlash assistant weights: online FP8.
- Target KV cache: FP8 E4M3.
- Draft KV cache: FP8 E4M3.
- Other operations: the precision selected by SGLang where FP8 is unsuitable.

SGLang logged that no calibrated KV scaling factors were supplied and used
scaling factors of 1.0. This deployment produced coherent output, but broader
accuracy evaluation is still required before treating online FP8 as equivalent
to a calibrated offline FP8 checkpoint.

## Why DFlash Block Size 16

The Blackwell catalog profile uses block size 5 because that was the validated
configuration for that checkpoint and hardware. The official assistant used
here declares a native block size of 16.

On H200, block size 16:

- Removed the startup block-size mismatch warning.
- Kept target and draft CUDA graphs enabled.
- Produced up to 5.28 accepted tokens per target verification step.
- Produced observed runtime decode windows up to 368.67 tokens/s.
- Completed one 1,024-token request in 4.12 seconds, approximately 249 output
  tokens/s end to end.

The prompts and generated lengths varied during bring-up, so these figures are
operational measurements, not a controlled benchmark comparison. Retain block
size 16 for reproduction, then use a fixed benchmark corpus and seed before
claiming one profile is faster than another.

DFlash is multi-token speculative decoding. It is not the same implementation
as a target model with a native MTP head, even though both reduce the number of
sequential target verification steps.

## Verification

Health check:

```bash
curl -fsS http://127.0.0.1:8000/health \
  -H "Authorization: Bearer $SGLANG_API_KEY"
```

OpenAI-compatible request:

```bash
curl -fsS http://127.0.0.1:8000/v1/chat/completions \
  -H "Authorization: Bearer $SGLANG_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "muse-glimmer-30b",
    "messages": [
      {"role": "user", "content": "Explain speculative decoding."}
    ],
    "temperature": 1.0,
    "top_p": 0.95,
    "max_tokens": 1024
  }'
```

Do not use a tiny output budget as the only correctness test. Muse Glimmer may
spend the entire budget in `reasoning_content`, leaving final `content` empty.
The successful checks included a response with `finish_reason=stop`, parsed
reasoning, and non-empty final content.

Confirm DFlash is active in logs rather than assuming startup flags took
effect:

```bash
grep -E 'Initialized DFLASH|DFLASH draft runner ready|accept len|accept rate' \
  /data/logs/sglang.log
```

Expected evidence includes:

```text
Initialized DFLASH draft runner ... block_size=16
DFLASH draft runner ready
Decode batch ... accept len: 5.28 ... gen throughput (token/s): 368.67
```

## Mixed End-to-End Concurrency Benchmark

After bring-up, the running server was tested with the official SGLang online
serving benchmark from the same pinned container:

```text
python3 -m sglang.benchmark.serving
```

SGLang recommends `bench_serving` for realistic HTTP and scheduler testing and
requires at least five prompts per maximum concurrency for steady-state
measurement. The controlled workload used:

- Backend: SGLang native streaming `/generate` endpoint.
- Input length: exactly 256 tokens.
- Output length: exactly 256 tokens; EOS was ignored by the benchmark default.
- Arrival rate: unlimited, constrained by closed-loop maximum concurrency.
- Requests per point: at least `5 * concurrency` and at least 10.
- Fixed seed: `20260819`.
- Warmup requests: one batch at the tested concurrency, capped at 64.
- `--flush-cache`: enabled after warmup and before every measured run.
- Sampling: benchmark defaults, temperature 0 and top-p 1.
- Server configuration: unchanged FP8 target, FP8 assistant, FP8 E4M3 KV,
  FA3, DFlash block size 16, and `--max-running-requests 64`.

`--flush-cache` is essential. Source inspection of the exact pinned benchmark
showed that warmup reuses the first measured prompt and only clears the radix
cache when this flag is supplied. Reusing a fixed seed across sweep points
would otherwise also allow later runs to reuse prefixes from earlier points.
The table below contains only the corrected cache-flushed runs.

| Max concurrency | Successful | Output tok/s | Mean TTFT | P95 TTFT | Mean TPOT | Mean E2E | P95 E2E | Accept length |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | 10 | 367 | 38 ms | 38 ms | 2.58 ms | 0.69 s | 1.00 s | 5.70 |
| 2 | 10 | 649 | 50 ms | 57 ms | 2.68 ms | 0.73 s | 1.05 s | 5.58 |
| 4 | 20 | 981 | 57 ms | 82 ms | 3.37 ms | 0.92 s | 1.60 s | 4.86 |
| 8 | 40 | 1,631 | 72 ms | 130 ms | 3.92 ms | 1.07 s | 2.38 s | 4.94 |
| 16 | 80 | 2,200 | 104 ms | 233 ms | 6.19 ms | 1.68 s | 2.95 s | 4.69 |
| 24 | 120 | 2,066 | 150 ms | 343 ms | 9.90 ms | 2.67 s | 4.69 s | 4.70 |
| 32 | 160 | 2,660 | 171 ms | 451 ms | 10.40 ms | 2.82 s | 4.91 s | 4.68 |
| 40 | 200 | 2,476 | 215 ms | 570 ms | 14.19 ms | 3.83 s | 7.05 s | 4.84 |
| 48 | 240 | 2,718 | 236 ms | 688 ms | 14.98 ms | 4.06 s | 7.03 s | 4.63 |
| 64 | 320 | 2,993 | 421 ms | 894 ms | 18.17 ms | 5.05 s | 9.07 s | 4.61 |
| 80 | 400 | 3,029 | 1,554 ms | 2,340 ms | 18.28 ms | 6.21 s | 10.64 s | 4.66 |

All requests succeeded. The server remained healthy with no fatal errors, KV
retractions, or KV-pool exhaustion. The workload used only about one percent
of the allocated KV token pool while active. Saturation was compute and
admission limited, not memory limited.

### Saturation Interpretation

Peak observed throughput was 3,029 output tokens/s at concurrency 80.
Concurrency 64 reached 98.8% of that throughput. Increasing concurrency from
64 to 80 added only 1.2% throughput while mean TTFT increased from 421 ms to
1,554 ms and mean E2E latency increased from 5.05 s to 6.21 s. The server was
launched with `--max-running-requests 64`, so the extra clients at concurrency
80 waited for admission rather than increasing the active decode batch beyond
the configured ceiling.

For this 256-input/256-output synthetic workload:

- Latency-oriented operating range: concurrency 8 to 16.
- Throughput/latency knee: approximately concurrency 32 to 48.
- Practical saturation: concurrency 64.
- Concurrency above 64: avoid unless the additional queueing latency is
  explicitly acceptable; it produced negligible throughput gain.

The 24 and 40 points fell below adjacent points. DFlash acceptance length and
request-level scheduling vary with prompt content, and each point is one run,
so the curve is not expected to be perfectly monotonic. Use repeated runs with
confidence intervals before treating small differences as statistically
significant. The broad saturation conclusion is robust because concurrency 64
and 80 have nearly identical throughput with sharply different queueing
latency.

Raw JSONL results remain on the persistent Vast volume at:

```text
/data/benchmarks/h200-fp8-dflash-256x256/results-flushed.jsonl
```

The results in this section deliberately mix 256-token prefill and 256-token
generation. They characterize end-to-end serving only. They must not be cited
as isolated prefill or isolated generation throughput.

## Separate Prefill and Generation Metrics

The separate phase-focused measurements used the user-selected benchmark:

- Repository: `https://github.com/onprem-ai/llmapibenchmark`
- Fork revision: `2512cdd72601eca9c2c4c95af59db961d8990c25`
- Language: Go
- API: OpenAI-compatible streaming chat completions

### Reasoning TTFT Compatibility Fix

The selected fork predates upstream release v1.0.9. Its stream reader only
recognized `delta.content`, while Muse Glimmer emits reasoning tokens through
`delta.reasoning_content` before regular content. An unmodified smoke test
therefore returned TTFT zero and a negative prompt throughput. Those values
were rejected as invalid.

The benchmark binary used here applies the exact upstream fix from:

```text
Yoosu-L/llmapibenchmark@22c08d5b2fcdf353d3687601c0c36b8bb63f6663
```

That fix treats either reasoning content or regular content as a first token
and counts both in streamed progress. The patched source passed `go test
./...`. A second smoke test returned nonzero TTFT and positive prompt
throughput before the full measurements began.

### Tool Metric Definitions

Source inspection of the pinned fork confirmed these formulas:

```text
Prompt throughput = total prompt tokens / (maximum TTFT - measured HTTP latency)
Generation speed = total completion tokens / (burst wall time - measured HTTP latency)
```

At each concurrency the tool sends exactly that many requests as one burst. It
does not run the `5 * concurrency` steady-state workload used in the preceding
SGLang benchmark. Results from the two tools answer different questions and
must not be merged.

The generation denominator includes the small prefill portion of each request.
The profiles separate the phases operationally by making the irrelevant phase
minimal:

- Prefill profile: 3,760 input tokens and 1 output token per request.
- Generation profile: 72 input tokens and 1,024 output tokens per request.

The server radix cache was flushed before each profile. Random prefill text was
generated independently per request. All requests succeeded.

### Prefill Profile

Command shape:

```bash
llmapibenchmark \
  --base-url http://127.0.0.1:8000/v1 \
  --model muse-glimmer-30b \
  --concurrency 1,2,4,8,16,32,48,64,80 \
  --num-words 4096 \
  --max-tokens 1 \
  --format json
```

The tool's 4,096 random-word request produced 3,760 model input tokens.

| Concurrency | Prompt tok/s | Min TTFT | Max TTFT | Success |
|---:|---:|---:|---:|---:|
| 1 | 16,711 | 0.88 s | 0.88 s | 100% |
| 2 | 17,034 | 1.44 s | 1.72 s | 100% |
| 4 | 17,145 | 1.44 s | 3.44 s | 100% |
| 8 | **17,363** | 1.44 s | 6.75 s | 100% |
| 16 | 17,338 | 1.48 s | 13.52 s | 100% |
| 32 | 17,352 | 1.72 s | 27.06 s | 100% |
| 48 | 17,346 | 1.63 s | 40.56 s | 100% |
| 64 | 17,313 | 1.73 s | 54.18 s | 100% |
| 80 | 17,304 | 1.72 s | 67.77 s | 100% |

Prefill throughput is already 96.3% of peak at concurrency 1 and 98.1% at
concurrency 2. Higher concurrency does not materially increase aggregate
prompt throughput; it increases the slowest request's TTFT almost linearly.
For this 3,760-token prompt shape, prefill compute is saturated at about
concurrency 1 to 2.

### Generation Profile

Command shape:

```bash
llmapibenchmark \
  --base-url http://127.0.0.1:8000/v1 \
  --model muse-glimmer-30b \
  --concurrency 1,2,4,8,16,32,48,64,80 \
  --prompt 'Write a detailed technical explanation of speculative decoding, continuing until the token limit.' \
  --max-tokens 1024 \
  --format json
```

The fixed prompt produced 72 model input tokens. Each request generated 1,024
completion tokens.

| Concurrency | Generation tok/s | Min TTFT | Max TTFT | Duration | Success |
|---:|---:|---:|---:|---:|---:|
| 1 | 159 | 0.06 s | 0.06 s | 6.43 s | 100% |
| 2 | 288 | 0.05 s | 0.05 s | 7.12 s | 100% |
| 4 | 600 | 0.09 s | 0.09 s | 6.83 s | 100% |
| 8 | 1,030 | 0.07 s | 0.07 s | 7.96 s | 100% |
| 16 | 1,445 | 0.12 s | 0.12 s | 11.34 s | 100% |
| 32 | 1,704 | 0.16 s | 0.17 s | 19.24 s | 100% |
| 48 | 1,836 | 0.22 s | 0.22 s | 26.77 s | 100% |
| 64 | **1,931** | 0.25 s | 0.49 s | 33.93 s | 100% |
| 80 | 1,819 | 0.27 s | 32.23 s | 45.04 s | 100% |

Generation throughput peaks at concurrency 64. Concurrency 48 reaches 95.1%
of that peak. At concurrency 80, throughput falls 5.8% and maximum TTFT jumps
to 32.23 seconds because the server admits at most 64 running requests.
Generation saturation is therefore concurrency 64, with a practical
throughput/latency knee around concurrency 32 to 48.

Raw requested-tool results remain on the persistent volume:

```text
/data/benchmarks/llmapibenchmark/prefill-4096words-1out.json
/data/benchmarks/llmapibenchmark/generation-shortprompt-1024out.json
```

## Exposing the API on the Internet

Yes, the application port must be requested when the Vast container is
created. Binding SGLang to `0.0.0.0:8000` is necessary but does not add a Vast
port mapping to an already-created container.

For a future instance, add this exact Docker port request to the create command:

```bash
--env '-p 8000:8000'
```

Vast maps internal port 8000 to a random external port on the host public IP.
Do not assume the public port is also 8000. After the instance reaches
`running`, obtain the actual `public-ip:external-port -> 8000/tcp` mapping from
the Vast IP Port Info view or the instance metadata.

Also retain these offer requirements:

```text
static_ip=true direct_port_count>=2
```

At least two direct ports are needed when using both direct SSH and the API.

Never expose an unauthenticated SGLang server. The successful bring-up instance
was created without an application port mapping and was tested only over SSH
on localhost. For an Internet-facing recreation:

1. Generate a strong, unique API key outside this repository.
2. Pass it to SGLang with `--api-key "$SGLANG_API_KEY"`.
3. Send `Authorization: Bearer <key>` on client requests.
4. Use TLS before sending credentials over an untrusted network. A raw Vast
   TCP mapping does not itself add HTTPS to SGLang.
5. Prefer an authenticated TLS reverse proxy or private tunnel over exposing
   raw HTTP directly.
6. Do not publish `/metrics`, `/docs`, or native administrative endpoints
   without an authenticated boundary.

For temporary access to the current instance, an SSH tunnel is safer and does
not require recreating it:

```bash
ssh -L 8000:127.0.0.1:8000 -p <ssh-port> root@<ssh-host>
```

Then access `http://127.0.0.1:8000/v1` locally. The current instance cannot gain
a new Vast Docker port mapping without recreation.

## H200 KV Cache Capacity and Concurrency Follow-up

A follow-up run on 2026-08-20 measured the physical GPU KV cache capacity
reported by the pinned SGLang runtime. It used the same pinned target, pinned
assistant, online FP8 weights, FP8 E4M3 target and draft KV caches, FA3, DFlash
block size 16, 131,072-token context, and maximum 64 running requests.

The original stopped instance could not restart because its offer was no
longer available. Instance `48181014` was therefore created on another verified
H200 from the same Saudi host fleet with a fresh 400 GB persistent volume. This
resource identity is operational evidence only; offer and instance IDs are
transient and must not be reused as inferred parameters.

### Measured 0.95 Profile

With `--mem-fraction-static 0.95`, startup reported:

```text
Target weight memory: 28.77 GB
Assistant weight memory: 3.11 GB
full_layer_tokens=3277042
swa_layer_tokens=2621633
max_total_num_tokens=3277042
available_gpu_mem=3.20 GB
```

The idle Prometheus metrics independently reported 3,277,027 available KV
slots and 15 evictable slots, matching the 3,277,042-token configured pool.
After lazy kernel loading, `nvidia-smi` generally showed about 0.4-0.5 GiB free
while requests were running.

A 24,062-prompt-token plus 32-completion-token request succeeded. A separate
64-request generation burst also completed with 100% success. Finally, a
64-request long-prefill stress run drove `sglang:kv_available_tokens` down to
29 slots without an OOM, while the server remained healthy. This confirms that
the reported pool is usable under pressure rather than merely an optimistic
startup calculation.

For planning, the hard aggregate KV budget is 3,277,042 tokens across active
and radix-cached requests. At 90% occupancy, the practical budget is about
2,949,338 tokens. Approximate KV-limited concurrency is therefore:

| Tokens per active request | Hard pool limit | 90% planning limit |
|---:|---:|---:|
| 131,072 | 25 | 22 |
| 64,000 | 51 | 46 |
| 32,000 | 102 | 92 |
| 24,000 | 136 | 122 |
| 16,000 | 204 | 184 |

The configured `--max-running-requests 64` remains the effective cap whenever
the KV-derived limit is above 64. Tokens per active request means prompt tokens
plus retained generated tokens. Radix-cached prefixes also occupy physical KV
slots until evicted, so operators must use the raw available, evictable, and
used token metrics rather than `sglang:token_usage` alone.

### Rejected 0.97 Profile

With `--mem-fraction-static 0.97`, startup reported:

```text
full_layer_tokens=3367980
swa_layer_tokens=2694384
max_total_num_tokens=3367980
available_gpu_mem=0.56 GB
```

This added only 90,938 full-layer slots, a 2.8% increase over 0.95. Idle free
VRAM fell to roughly 0.4 GiB after lazy kernel loading. A 24,062-token prompt
then crashed the scheduler with a real CUDA OOM while PyTorch attempted a 64
MiB allocation; only 14.31 MiB was free at the failure point. Startup success
at 0.97 is therefore not evidence of a usable serving profile.

Use `--mem-fraction-static 0.95` for this H200 configuration. Do not use 0.97
for production concurrency planning: its small KV gain does not justify the
observed request-time OOM risk.

Raw follow-up artifacts remain on the new persistent Vast volume under:

```text
/data/logs/sglang-0.95.log
/data/logs/sglang-0.95-retest.log
/data/logs/sglang-0.97.log
/data/logs/kv-single-095-response.json
/data/logs/kv-concurrency-095-c64.json
/data/logs/kv-prefill-095-samples.tsv
```

## Sources

- SGLang Muse Glimmer cookbook:
  https://docs.sglang.io/cookbook/autoregressive/Meta/MuseGlimmer
- SGLang quantized KV cache:
  https://docs.sglang.io/docs/advanced_features/quantized_kv_cache
- SGLang attention backend matrix:
  https://docs.sglang.io/docs/advanced_features/attention_backend
- SGLang server arguments:
  https://docs.sglang.io/docs/advanced_features/server_arguments
- Vast networking and port mapping:
  https://docs.vast.ai/guides/instances/connect/networking
- Vast instance creation:
  https://docs.vast.ai/cli/reference/create-instance

## Outcome

A single Vast.ai H200 served the pinned Muse Glimmer target with online FP8,
FP8 KV cache, and the pinned FP8 DFlash assistant. The retained block-size-16
profile returned coherent OpenAI-compatible responses and logged multi-token
acceptance above five tokens per target verification step. Recreate with an
explicit port mapping and authenticated TLS boundary if Internet access is
required.
