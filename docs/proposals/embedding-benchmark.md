# Embeddings benchmark file

Status: format approved; text workloads built (the load generator, the schema, the
replica benchmark answering the file, the checker); the image workloads follow once the
image set and the batch route are decided (J1, J2).

Scope: the embeddings workloads and their benchmark file (`embedding-benchmark.schema.json`
1.0.0). The file shares its envelope with the text and OCR benchmark files
([`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md), "The
benchmarks").

## Problem

An embedding model answers `POST /v1/embeddings` with one vector per input. It generates
no tokens, so the text benchmark's figures (decode tokens per second, time to first
token, inter-token latency) do not exist for it. An operator asks two things of it:

- **Query.** A search, or a chat with retrieval, embeds the user's input before it can
  search: one short input, one request, and its latency is the user's wait.
- **Indexing.** Loading documents into a vector store embeds many chunks in batches; no
  one waits on one request, and the figure is chunks per second.

Both depend on the input's length and on its modality, so each workload fixes both.

## The workloads

One workload id fixes everything about its requests, as the text workloads do: the
modality, the input's length or size, the inputs per request, the request's parameters,
and the ladder. A result carries the id and what was measured, nothing else. Results
compare when name and major version match.

| Workload | Represents | Input | Inputs per request | Ladder |
|---|---|---|---|---|
| `embed-text-query/1.0.0` | a user's search question | text, 32 tokens | 1 | 1 to 128 |
| `embed-text-indexing/1.1.0` | document chunks loaded into a vector store | text, 500 tokens | 32 | 1 to 64 |
| `embed-image-query/1.0.0` | a user's image to search with | one image, 512 px longest side | 1 | 1 to 128 |
| `embed-image-indexing/1.0.0` | document pages loaded into a vector store | page images, 1,024 px longest side | 16 | 1 to 64 |

Common to all four:

- `encoding_format: float` and no `dimensions`: the model's full vector as a JSON list,
  the API's default and what most clients send. A model trained for shorter vectors
  (Matryoshka) still computes the full vector and cuts it, so the GPU work is the same
  at every length; the full vector is the largest answer to encode and send, so it is
  the slowest case, and the one every model can answer. A shorter length, if ever
  measured, is a workload of its own outside the default run.
- No instruction prefix (`query:`, `passage:`) and no `input_type`: every model gets the
  same input.
- Every text input starts with text no other input sent, so no cache answers it; lengths
  are in the engine's own tokens, sized from one calibration request.
- A workload whose input does not fit the model (a text longer than
  `model.capabilities.max_context_length`, an image to a model whose
  `model.capabilities.input` has no `image`) is not run, and the run names it with the
  reason. Its inputs are never cut: a cut input is a different workload under the same
  id.
- The ladder, the window and the plateau rule are the text workloads' (WORKLOADS.md),
  with the plateau decided by `inputs_per_second`.

### Why these lengths

**Text query: 32 tokens.** A query is one or two sentences. Web search queries are short
(MS MARCO's average about 6 words,
[CoT-MoTE](https://arxiv.org/pdf/2304.10195v1.pdf)), but a question typed into a chat
with retrieval is a sentence or two, about 15 to 40 words. 32 tokens is one
sentence-length question; at this size the request's fixed cost dominates, which is what
a query measures.

**Text indexing: 500 tokens, 32 per request.**

- Published chunking studies converge on 256 to 1,024 tokens. NVIDIA tested 128 to
  2,048 and found the extremes worse, with 512 or 1,024 best by dataset, and page-level
  chunks most consistent
  ([NVIDIA](https://developer.nvidia.com/blog/finding-the-best-chunking-strategy-for-accurate-ai-responses/)).
  Other studies recommend 256 to 512 for technical documents and 512 to 1,024 for long
  articles, with retrieval precision falling above 1,024
  ([Chauzov](https://avchauzov.github.io/blog/2025/chunk-size-optimization-rag-systems/)).
- 512 is the most common setting in that range, and it is the context limit of many
  widely used embedding models (the BERT-based families). The chunks are 500 tokens, not
  512: the calibration sizes an input only to a few tokens, and the model's special
  tokens count against its context, so 512-token chunks came out longer than a 512-token
  context (`embed-text-indexing/1.0.0` reached 522 tokens on Nomic Embed v2 and was
  refused). At 500, `embed-text-indexing` runs on every text embedding model. 1,024 would
  refuse those.
- Overlap between chunks (10 to 20 percent is usual) changes how many chunks a document
  makes, not what one chunk costs, so it is no part of the workload.
- 32 inputs per request is a common client default for embedding batches.

**Image query: 512 px.** Common image embedding models take a fixed, small resolution
(SigLIP 384 x 384,
[model card](https://huggingface.co/google/siglip-so400m-patch14-384); jina-clip-v2
512 x 512, which tiles a larger image and multiplies its cost,
[model card](https://huggingface.co/jinaai/jina-clip-v2)). An image at the largest of
these native sizes measures the model, not its resize of an oversized photo.

**Image indexing: document pages at 1,024 px, 16 per request.** Image indexing in
retrieval is mostly visual document retrieval: page images embedded without OCR
(ColPali and its successors resize to 448 x 448 or work on larger, variable sizes,
[Qdrant](https://qdrant.tech/course/multi-vector-search/module-2/how-colpali-works/)).
1,024 px keeps a page's text legible for models that read at higher resolution. The
pages are the olmOCR-Bench pages the OCR benchmark already ships, so no second image
set is built (open question J1). An image costs far more than a 512-token chunk, so a
batch is 16, not 32.

## The file

```yaml
$schema: https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/embedding-benchmark.schema.json
measured_on: '2026-11-20T10:40:00Z'
measured_by: OnPrem AI
subject:
  hardware: {gpu: {product: nvidia-rtx-pro-6000-blackwell, count: 1}}
  engine: {image: vllm/vllm-openai:v0.28.0@sha256:...}
  compose_sha256: 8a4d...
run:
  load_generator: {image: platform.registry.onprem.ai/platform/control-plane/load-generator@sha256:..., version: 5.4.0}
results:
  - workload: embed-text-query/1.0.0       # 1 input of 32 tokens per request
    vector_dimensions: 1024
    stop_reason: plateau
    plateau_concurrency: 32
    levels:
      concurrency:                 [1, 2, 4, 8, 12, 16, 20, 24, 32, 40, 48]
      window_seconds:              [...]
      requests:                    [20, 20, 20, 20, 24, 32, 40, 48, 64, 80, 96]
      requests_failed:             [0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0]
      inputs_per_second:           [88, 170, 331, 640, 930, 1180, 1420, 1610, 1904, 1950, 1962]
      input_tokens_per_second:     [2816, 5440, 10592, 20480, 29760, 37760, 45440, 51520, 60928, 62400, 62784]
      request_latency_seconds_p50: [0.011, 0.012, 0.012, 0.013, 0.013, 0.014, 0.014, 0.015, 0.017, 0.021, 0.025]
      request_latency_seconds_p90: [...]
      request_latency_seconds_p95: [...]
  - workload: embed-text-indexing/1.0.0    # 32 inputs of 512 tokens per request
    vector_dimensions: 1024
    stop_reason: plateau
    plateau_concurrency: 8
    levels:
      concurrency:                 [1, 2, 4, 8, 12, 16, 20, 24, 32, 40, 48]
      window_seconds:              [...]
      requests:                    [20, 20, 20, 20, 24, 32, 40, 48, 64, 80, 96]
      requests_failed:             [0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0]
      inputs_per_second:           [610, 1150, 1980, 2390, 2450, 2470, 2480, 2480, 2490, 2495, 2492]
      input_tokens_per_second:     [312320, 588800, 1013760, 1223680, 1254400, 1264640, 1269760, 1269760, 1274880, 1277440, 1275904]
      request_latency_seconds_p50: [0.052, 0.056, 0.065, 0.107, 0.157, 0.207, 0.258, 0.310, 0.411, 0.513, 0.616]
      request_latency_seconds_p90: [...]
      request_latency_seconds_p95: [...]
not_run:
  - workload: embed-image-query/1.0.0
    reason: the profile's model.capabilities.input has no image
  - workload: embed-image-indexing/1.0.0
    reason: the profile's model.capabilities.input has no image
```

The fields:

- **`workload`**, **`stop_reason`**, **`plateau_concurrency`**, **`levels`**,
  `window_seconds`, `requests`, `requests_failed`, `request_latency_seconds_*` mean what
  they mean in the text benchmark file.
- **`inputs_per_second`**: inputs embedded per second inside the window, a batch counted
  input by input. With one input per request it is requests per second.
- **`input_tokens_per_second`**: the engine's own `usage.prompt_tokens` per second; for an
  image, the image's tokens as the engine reports them.
- **`vector_dimensions`**: the length of the vectors the engine answered, measured, not
  asked.
- **`not_run`**: every workload of the run that was not measured, and why, so a missing
  line on the chart is a stated fact.
- Left out on purpose: time to first token and every decode figure (an embedding has no
  tokens out), and a retrieval quality score (MTEB or ViDoRe; a later step, as accuracy
  is for OCR).

## What the card shows

From the backend, as `peak_rates` does for text: the query latency (`embed-text-query`,
p50 at concurrency 1, in milliseconds) and the indexing throughput
(`embed-text-indexing`, the highest `inputs_per_second`, with the concurrency that
reached it); the image figures beside them for a model that takes images. The overview
page draws `inputs_per_second` and `request_latency_seconds_p50` over concurrency, one
line per workload.

## As built

- The load generator (`planes/inference/load-generator`) measures `embed-text-query/1.0.0`
  and `embed-text-indexing/1.0.0` (`internal/ladder/embedding_workloads.go`, its
  `WORKLOADS.md`); its OpenAI client package is `internal/openai` (chat completions and
  embeddings). It runs through the same replica job as the text workloads: one image, one
  command line.
- The replica benchmark (`POST /api/v1/inference-services/replicas/benchmark/start`)
  takes the embeddings workload ids. A profile that declares
  `model.capabilities.embedding` runs them by default; one run measures one endpoint, and a
  start that names workloads of both is refused (422). The run answers `measured_endpoint`
  (`/v1/chat/completions` or `/v1/embeddings`), which decides the shape of `results` the
  way `$schema` decides it in a benchmark file (an OpenAPI `oneOf` with `measured_endpoint`
  as its discriminator), and `not_run`; its `benchmark_file` is an `embedperfbench` file.
- The schema is `json_schemas/ai-deploy-profiles/v1.0.0/embedding-benchmark.schema.json`
  (`EMBEDDING_BENCHMARK_SCHEMA_IDS_BY_VERSION`). A file's `$schema` decides its kind; the
  checker's `benchmark.file-schema` and `benchmark.series-length` read both kinds.
- The catalog listing carries `embedding_benchmarks` (each with its `peak_figures`:
  `query_latency`, `query_throughput`, `indexing_throughput`, computed once in
  `deploy_profile_benchmarks.embedding_peak_figures`), `shown_embedding_benchmark_path`,
  `embedding_query_latency_seconds` and `embedding_indexing_inputs_per_second`. An
  embedding model's card shows "Query: 11 ms / Index: 2,390/s" in place of tokens per
  second; its overview page shows query latency, query and indexing throughput, indexing
  per month, and the inputs/s and request latency charts.

## Open questions

- **J1 - The images.** The olmOCR-Bench pages serve `embed-image-indexing` well (they
  are documents). For `embed-image-query` they are the wrong content (a user searches
  with a photo, not a page): a small photo set under a license that allows
  redistribution (such as a fixed COCO validation subset, CC BY 4.0) is the alternative,
  at the cost of a second image set.
- **J2 - The image request.** The OpenAI `/v1/embeddings` takes text only. vLLM takes an
  image as chat-style `messages` on the same route, and that form carries one input per
  request, so `embed-image-indexing` cannot send a batch of 16 there (vLLM's `/v2/embed`
  takes a list). Decide: one image per request, or the batch route.
- **J3 - Units.** Inputs per second (88, 1,904); per minute would give six digits.

## The cold reads

Each candidate by its own fresh reader, shown only the `benchmark/get` response and the
422 of a start that names workloads of both endpoints.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| `kind: embeddings`, `results`, `embedding_results` | Right on the shape, but "`kind` names no subject: the model, the replica or the benchmark"; `results` sounds general and holds chat results only. | Fails on names. |
| `measured_api: embeddings`, same lists | Right; `results` again read as "all results". | Passes with gaps. |
| `measured_endpoint: /v1/embeddings`, same lists | Right; `results` again. | Passes with gaps. |
| `measured_endpoint: /v1/embeddings`, `chat_completions_results`, `embeddings_results` | Right: the endpoint the run tested decides which list is filled; one run, one endpoint; the 422 is the mix. Asked which run `get` answers, what `benchmark_file_path` is relative to and whether it is written, whether `not_run` holds failures. | Passes with gaps; `measured_endpoint` chosen, and the load generator's records name `endpoint`. Two lists of which one is always empty were then replaced, with the human, by one `results` whose shape `measured_endpoint` names, as the benchmark files do. The descriptions say the path is relative to the deploy profile and nothing is written, and that a failed workload is in `results`, never in `not_run`. |
