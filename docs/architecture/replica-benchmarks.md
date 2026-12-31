# Replica benchmarks

## Scope

This document defines how the control plane measures one deployed inference service
replica: which part knows what, how a benchmark's data set reaches the inference node,
what the control plane checks before a run, and where the figures go. The workloads
themselves (their requests, ladders and figures) are defined in
[`planes/inference/load-generator/WORKLOADS.md`](../../planes/inference/load-generator/WORKLOADS.md);
the benchmark files a run writes are defined in the deploy profile format
([`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md), "The benchmarks").

## The kinds of benchmark

A run measures one kind of workload and writes one benchmark file of that kind:

| Kind | Workloads | Endpoint | Data set | Benchmark file |
|---|---|---|---|---|
| text generation | `max-prefill`, `max-decode`, `mixed-load` | `/v1/chat/completions` | none: generated words | `...-llmperfbench.yaml` |
| text generation, coding | `coding-greedy/1.0.0`, `coding-sampled/1.0.0` | `/v1/chat/completions` | `onprem-ai--coding-prompts--v1` (`--prompts`) | `...-llmperfbench.yaml` |
| embeddings | `embed-text-query`, `embed-text-indexing` | `/v1/embeddings` | none: generated words | `...-embedperfbench.yaml` |
| OCR | `ocr-pages/1.0.0`, `ocr-pages/1.1.0` | `/v1/chat/completions` | `onprem-ai--olmOCR-bench--pages-200dpi` (`--pages`) | `...-ocrperfbench.yaml` |
| decisions | `decide-text/1.0.1`, `decide-image/1.0.1` | `/v1/decisions` | `onprem-ai--decision-cases--v1` (`--cases`) | `...-decisionperfbench.yaml` |

The default for a text generation model is `max-prefill`, `max-decode`, `mixed-load` and
`coding-greedy` in one run: the model card shows one benchmark file, and random words alone
do not show what speculative decoding gains. The embeddings workloads are the default for a
profile that declares `model.capabilities.embedding`. The other workloads run only when a
start names them.

The OCR and decision workloads also make a **full pass**: after the levels, every item
of the set once at the plateau concurrency, scored for accuracy in the same job. An
accuracy is always written inside the pass it came from (`full_pass.accuracy`), never
without the concurrency and the failed requests behind it.

So a run's level figures are performance figures, and a full pass adds an accuracy figure. The
agentic benchmark files a deploy profile also keeps are accuracy figures that no replica benchmark
makes: they come from runs outside the platform, and the control plane only reads, checks and shows
them ([Performance and Accuracy Benchmarks](../concepts/performance-and-accuracy-benchmarks.md)).

The coding workloads' own level figures (`completion_tokens_per_stream_event`,
`draft_acceptance_rate`, `draft_acceptance_length`, `prompt_tokens_cached`,
`prompts_reused`, `answers_truncated`) reach the run's job output only; the benchmark
file keeps the text generation series of `benchmark.schema.json`.

## Who knows what a benchmark is

The meaning of "benchmark" lives on one side only. This is a rule of the design:

| Part | Knows | Does not know |
|---|---|---|
| Inference node | How to run one job next to a replica: fetch and verify its plan, start its one container on the replica's network, mount the cached file sets the job names read-only, keep its output lines and how it ended. | What the job does, what a workload or a benchmark is, what the files are used for, how to read the output. |
| Load generator (`onprem-ai-load-generator`, the program inside the job) | What each workload sends and measures, and the result lines it writes. | Which replica, node or catalog the run is for. |
| Control plane (`control_plane/replica_benchmarks/`) | Which workloads exist, the load generator's command line, which file set a workload needs, how the output lines become results, the benchmark file it writes. | How the node runs a container. |

So the inference node has nothing that names a benchmark. Its one generic capability is
a replica job (`StartInferenceServiceReplicaJob`) whose plan may mount named cached file
sets read-only (job plan format 7, see
[`inference-mesh-connectivity.md`](inference-mesh-connectivity.md)). A cached file set's
content kind `benchmarks` only says in which list an operator sees the files; the node
does not read it to decide what a job may mount, and the control plane decides which
sets a job names.

The job layer is generic on both planes: the inference node runs any job plan, and the control
plane renders and sends job plans in `control_plane/replica_jobs/` without knowing what a job does.
Its one user today is the replica benchmark: no API route starts a job of the caller's own, so each
new kind of job needs a route of its own, as `replicas/benchmark` is. A generic route would start any
container on a replica's network; it needs a privileged permission of its own and images pinned by
digest.

The job layer has these limits, which any later kind of job meets too:

- **One job per replica.** The node keeps each replica's latest job and refuses a start
  while one runs (`replica-job-already-running`); a start replaces the earlier job's
  result.
- **The result is output lines.** The node keeps lines, not a structured result; the
  control plane reads the load generator's JSON lines and stores nothing of them. A
  finished job's output lives until the job is replaced or the node restarts.

## Data sets: published once, pinned by content

A workload's data set is built once by a script in the repository
(`planes/inference/load-generator/coding-prompts/build.py`, `ocr-pages/render.py`,
`decision-cases/build.py`), with its sources at pinned revisions and an
`ATTRIBUTION.txt` naming each source's license. A case carries the license its
source's own authors state: where a copy the build reads carries another label, the
authors' license wins (`ORIGINAL_SOURCES` in `decision-cases/build.py`), and
`ATTRIBUTION.txt` quotes their statement (the two ScienceQA groups are CC BY-NC-SA 4.0,
which does not allow commercial use). A person confirms the licenses and
publishes the result in OnPrem AI model storage with its signed `SHA256SUMS`, the way
model weights are published: nodes already download signed repositories from there, and
a site without internet access mirrors them like weights. Nothing is built or rendered
on a node or during a run.

A repository in OnPrem AI model storage has no revision, so each workload pins its data
by content: the sha256 of the set's `SHA256SUMS` (the coding prompts, the OCR pages), or
of its case file (the decision cases, whose build gives the same bytes every time). A
copy whose digest differs stops the run before any request, naming both digests. New
data is a new workload version, never a change under a released one.

## Starting a run

`POST /api/v1/inference-services/replicas/benchmark/start` (the MCP operation of the
same name), then `.../benchmark/get` and `.../benchmark/cancel`.

- **The data set.** A start of a workload that needs a data set adds the set to the
  replica's inference node's desired cached file sets when it is not there (content kind
  `benchmarks`, retention RETAIN, with who asked and when), so the node downloads it once
  and later runs reuse it. The job plan mounts it read-only at `/benchmark-files`, and
  the job waits until the set is downloaded; its output says so. An operator sees the
  set on the inference node's page, in the list "Cached benchmark files".
- **The plan format.** A job that mounts nothing is a format 6 plan, so a node of an
  earlier release keeps running the benchmarks without a data set; a start that needs a
  mount on a node that does not report format 7 is refused (409) with the next step,
  update the node.
- **The image.** The release publishes the load generator as an on-demand image (in the
  release manifest, never in the compose file), and an OCR run runs a second one,
  `load-generator-ocr`: the same program with the olmOCR-Bench checker and the headless
  browser its math tests need (about 1.5 GB against a few megabytes). An operator may set
  either image (`replica_benchmark_image`, `replica_ocr_benchmark_image`,
  `PUT /api/config/replica-benchmark`; each field is stored when it is in the body and
  left as it is when it is left out). The other benchmarks never pull the OCR image.
- **An OCR answer converter.** A deploy profile whose model answers a page in a format of
  its own may hold `benchmarks/ocr-answer-to-markdown.py`. A job mounts cached file sets
  only, so the control plane reads the file from the profile as it was deployed and
  passes its text on the load generator's command line
  (`--ocr-answer-converter-source`); the limit is 64 KiB, because one command argument
  carries it. It runs in the job's container, on the page texts only, and adds no power a
  deploy profile does not already have.
- **An OCR prompt.** `ocr-pages` sends a page image and no text, and a model that reads a
  page only after its own task tokens (NVIDIA Nemotron Parse 2.0 refuses an empty prompt)
  cannot answer it. Its deploy profile may hold `benchmarks/ocr-prompt.txt`: the text sent
  after every page image, in the levels and in the full pass. The words are the model's
  own, so they are a file of the profile, not a field of the format. The control plane
  reads it from the profile as it was deployed and passes it on the command line
  (`--ocr-prompt`, at most 4 KiB, because every request carries it); the run's result names
  the text it sent (`prompt`). The workload's version stays the same: a model without the
  file gets the same requests as before. The benchmark file does not record the prompt.
- **Refused (422)** with the reason: an unknown workload, workloads of two kinds in one
  run, an OCR or image decision workload for a model whose `model.capabilities.input`
  has no `image`, a decision workload for a model that does not declare
  `model.capabilities.decisions`, an OCR answer converter over 64 KiB, not UTF-8 or
  empty, an OCR prompt that cannot be used, and `decide-text/1.0.0` or
  `decide-image/1.0.0`: release 5.10.0 shipped them pinned to case files that were never
  published, so nothing can run them; the refusal names the 1.0.1 workload, which sends
  the same requests.
- **Refused (409)** while the replica is not ready, while clients use it (unless the
  start allows it): the API gateway's request counter shows requests to this replica in
  the last 15 minutes, the control plane's own service keys left out. The refusal names
  how many and when; a counter that cannot be read refuses too, with the reason. Also while another job of it runs, while its node is not connected, and
  when its node runs a release too old for the run.

## The answer

`.../benchmark/get` answers a finished run as a deploy profile benchmark file
(`benchmark_file`, to commit at `benchmark_file_path` in the profile's `benchmarks/`).
`benchmark_file_schema` names the kind of file the run writes (its `$schema`, an
identifier, never fetched), and so the shape of `results`: the endpoint cannot tell an
OCR run from a text generation run, because both call `/v1/chat/completions`. A result's
`first_failure` is the request that ended the levels; `full_pass.first_failure` is the
first request that failed during the pass, and `full_pass.accuracy_failure` says why the
scoring gave no accuracy. The figures are kept only in the committed benchmark file; the
catalog listing reads them from there (`benchmarks`, `ocr_benchmarks`,
`decision_benchmarks`).
