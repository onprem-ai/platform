# Workloads

A workload is one versioned way of measuring an OpenAI-compatible endpoint:
its request shapes, its concurrency ladder and the size of each level's
sample. A workload sends its requests to one endpoint: `/v1/chat/completions` (the
text generation and OCR workloads), `/v1/embeddings` (the embeddings workloads) or
`/v1/decisions` (the decision workloads);
the workload and start records name it in `endpoint`. Run one with `onprem-ai-load-generator --base-url <url>/v1 --workload <id>`
(an OCR workload also takes `--pages <directory>`, its page images, and, when
it makes a full pass, `--ocr-checker <program>`, the checker that scores it; a
coding workload `--prompts <directory>`, its prompt set, and a decision
workload `--cases <directory>`, its case set);
`--list-workloads` writes every definition.
The definitions live in `internal/ladder/workloads.go` (the coding workloads'
prompt set in `internal/ladder/prompt_set.go`),
`internal/ladder/embedding_workloads.go`, `internal/ladder/ocr_workloads.go` and
`internal/ladder/decision_workloads.go`,
and a test pins each released definition: one never changes without its version.

## Comparability

Two results compare when their workloads share a name and a major version.

| Part | Changes when | Results |
|---|---|---|
| major | lengths, distribution, seed, sample size, a figure's definition, the measurement method | do not compare |
| minor | more levels on the ladder, a new series | compare at the levels and series both have |
| patch | a fix that changes no figure | compare |

## Text generation workloads

| Workload | Prompt tokens | Answer tokens | Plateau decided by |
|---|---|---|---|
| `max-prefill/1.0.0` | 8192 | 64 | prefill tokens per second |
| `max-decode/1.0.0` | 256 | 1024 | decode tokens per second |
| `mixed-load/1.0.0` | 128 to 8192, log-uniform, seed 1 | 64 to 1024, log-uniform, seed 1 | both |
| `max-decode/1.1.0` | 256 | 1024 | decode tokens per second |
| `mixed-load/1.1.0` | 128 to 8192, log-uniform, seed 1 | 64 to 1024, log-uniform, seed 1 | both |
| `max-decode/1.2.0` | 256 | 1024 | decode tokens per second |
| `mixed-load/1.2.0` | 128 to 8192, log-uniform, seed 1 | 64 to 1024, log-uniform, seed 1 | both |

A 1.1.0 workload is its 1.0.0 with the ladder continued to 1024, and a 1.2.0
workload is its 1.1.0 with the ladder continued to 4096; nothing else
differs.

The control plane runs `max-prefill/1.0.0`, `max-decode/1.1.0`,
`mixed-load/1.1.0` and `coding-greedy/1.0.0` by default, and the 1.2.0 workloads only when named.
`max-prefill` stays at 1.0.0: it reaches its plateau far below 128 on every
replica measured.

Common to the seven above (the coding workloads have their own section):

- Every prompt starts with text no other request sent, so no prefix cache
  answers it. Lengths are in the engine's own tokens, sized from one
  calibration request.
- Every request asks the engine to ignore the end of sequence
  (`ignore_eos`), so every answer has the length it asked for.
- The ladder of 1.0.0 is 1, 2, 4, 8, 12, 16, 20, 24, 32, 40, 48, 64, 80, 96,
  112, 128; version 1.1.0 continues it with 160, 192, 256, 384, 512, 768,
  1024, for replicas that still gain at 128, and version 1.2.0 with 1536,
  2048, 3072, 4096, for replicas that still gain at 1024. A result compares
  with one of an earlier minor version at the levels both have. Every level
  up to 32 is measured; after
  it, the workload stops when two levels in a row gained no more than 5
  percent over the best earlier level (its plateau measure), or at its last
  level, so a replica that saturates early still stops early.
- A level's sample is max(20, 2 x concurrency) requests: 2,048 at 1024 and
  8,192 at 4096, so a replica that climbs to 1024 adds about 15 to 25
  minutes, and only one that has not reached its plateau climbs further. The load
  generator keeps one connection open per request in flight, so a level
  never opens connections inside its window. The plateau concurrency is the lowest
  level that reached 95 percent of the best (for "both", the later of the
  two measures' levels).
- A prompt that would not fit the model's context with the longest answer is
  shortened (`--max-context-tokens`).

## Chosen levels

`--concurrency 1,16,64,256` measures exactly these levels, increasing, from 1
to 4096, instead of every workload's ladder, for a quick comparison of engine
settings. Every level is measured the way the ladder measures it, and no rule
but a failed request ends the workload: no plateau, no always-measured levels,
no time to first token limit. The end record's stop reason is
`requested-levels` and names no plateau concurrency.
`--requests-per-level <n>` (at least 4, only with `--concurrency`) makes every
level's sample n requests instead of max(20, 2 x concurrency).

The start record repeats both: `ladder` is the chosen levels,
`levels_chosen` is true, and `requests_per_level` the chosen sample. The
workload's version does not change, but the results do not stand for it: a
probe measures fewer levels, and in `mixed-load` the seeded length draw runs
across the levels, so a probe that skips levels gives each level other lengths
than the full ladder does (the same distribution, not the same requests).
Compare probes with probes; the control plane writes no benchmark file for a
run at chosen levels.

## How a level is measured

- Exactly `concurrency` requests are in flight: a new one starts the moment
  one ends.
- The window starts once every slot finished its first request (the
  warm-up). The level's sample is the first max(20, 2 x concurrency)
  requests sent after it; the window ends when the last of them ends.
- Throughput counts what the replica did inside the window: a request's
  prompt tokens at its first token, its generated tokens after the first
  spread evenly over its generation, divided by the window's length.
- Latencies and lengths come from the sample's requests.

## Figures of a level

| Field | Meaning |
|---|---|
| `window_seconds` | the window's length |
| `requests`, `requests_failed` | the sample |
| `requests_per_second` | requests completed inside the window per second |
| `prefill_tokens_per_second` | prompt tokens processed inside the window per second |
| `decode_tokens_per_second` | tokens generated inside the window per second |
| `decode_tokens_per_second_cv` | coefficient of variation of decode throughput over the window's four quarters |
| `time_to_first_token_seconds_p50/p90/p95` | from sending a request to its first token |
| `inter_token_latency_seconds_p50/p90/p95` | a request's generation time divided by its tokens after the first |
| `request_latency_seconds_p50/p90/p95` | from sending a request to its last token |
| `prompt_tokens_mean/stddev`, `completion_tokens_mean/stddev` | the lengths served, in the engine's tokens |

Percentiles are nearest-rank. A figure a level could not measure is null.

## Coding workloads

| Workload | Represents | Prompts | Answer | Ladder |
|---|---|---|---|---|
| `coding-greedy/1.0.0` | a coding assistant: real requests to edit a file, write code or discuss pasted code; the workload for choosing speculative decoding settings | the 10,000 prompts of `onprem-ai--coding-prompts--v1` | `temperature` 0, `top_p` 1, at most 4,096 tokens | 1 to 1024 |
| `coding-sampled/1.0.0` | the same prompts, sampled as clients usually ask | the same | `temperature` 0.7, `top_p` 0.95, at most 4,096 tokens | 1 to 1024 |

Random words answered past their end (the workloads above) tell nothing about
speculative decoding: how many drafted tokens a model accepts depends on
what it writes, and gibberish or a loop past the end of sequence is accepted
either far too rarely or far too often. These workloads send real prompts
and let every answer end where the model ends it. Code is predictable text,
so they show speculative decoding at its best: a model tuned on them is
labelled as tuned for coding.

- **The prompts.** 10,000 user messages, built once by
  `coding-prompts/build.py` from two public datasets at pinned revisions and
  published as the OnPrem AI model storage repository
  `onprem-ai--coding-prompts--v1` (`prompts.jsonl`, `ATTRIBUTION.txt`,
  `.provenance.json`, and the license server's signed `SHA256SUMS`):
  - `edit-file` (4,000): a real GitHub commit of CommitPackFT
    (`bigcode/commitpackft` at `fc56fe33c030c6daa414c2b112c932b8eed085e6`,
    permissively licensed repositories only) in 15 programming languages: the
    file before the commit, then the commit's subject, then "Output the
    complete updated file only, without explanation." The code comes before
    the instruction and the answer copies most of it, the case where drafting
    from the prompt (n-gram) gains most. CommitPackFT's files are short: the
    chosen prompts are about 1,400 characters long at the median.
  - `write-code` (4,000) and `discuss-code` (2,000): the first message of a
    real conversation of WildChat-4.8M (`allenai/WildChat-4.8M` at
    `c827c6df8fcf008219ffaffa4d1dd77491099367`, ODC-BY), English, neither
    toxic nor redacted, whose first answer held code and was 1,000 to 7,000
    characters long; `discuss-code` messages hold code themselves (explain,
    fix, review).
  A prompt that looks like it carries a secret or a person's e-mail address
  is dropped, never edited, and duplicates are kept once.
- **Pinned by content.** The workloads pin the sha256 of the set's
  `SHA256SUMS` (`820d91eeaf92bd1570908176b27a78ee04466c1787e31fb7816dc67854d3ade1`)
  and read only its `prompts.jsonl` line, whose sha256 the file must have; a
  set whose `SHA256SUMS` differs, or another prompt count, stops the run
  before any request. New prompts are a new workload version.
- **The order.** The prompts shuffled once with seed 1; each request takes
  the run's next prompt, so a run sends every prompt once before it sends
  any again. A full climb to 1024 sends about 8,000 requests. A level counts
  the prompts the run had sent before in `prompts_reused`: a drafter that
  remembers earlier answers across requests (n-gram or suffix speculation)
  predicts a reused prompt's answer, so such a level's acceptance is too
  good. Such a drafter also remembers an earlier run on the same replica;
  restart the replica between runs to compare it.
- **No prefix cache.** Every request starts with a sentence unique to its
  sequence number in the run ("Ticket DEV-10001, opened by Mira from the
  billing team on Monday."), a blank line, and the prompt, all in one user
  message: no system message, which some chat templates refuse and which
  would replace a model's own. It also carries a random `cache_salt`, so
  vLLM and SGLang reuse no cached prefix across requests, also from an
  earlier run. The same sequence number gives the same sentence in every
  run, so at temperature 0 two runs send the same text, and every
  speculative decoding setting of one model answers the same tokens.
- **The request.** `max_tokens` 4,096 and no `ignore_eos`. A model whose
  context is below 12,288 tokens (the longest prompt, about 4,100 tokens,
  with the longest answer) does not run the workload: a not-run record says
  why. Prompts are never shortened.
- **The sample, the window and the plateau** are the text workloads', the
  plateau decided by `decode_tokens_per_second`. No calibration record: the
  prompts are sent as they are.

A level reports every text generation figure, and these:

| Field | Meaning |
|---|---|
| `answers_truncated` | the sample's answers that stopped at `max_tokens` (`finish_reason: length`); many of them shift the lengths served |
| `prompts_reused` | the sample's prompts the run had sent before (above) |
| `completion_tokens_per_stream_event` | the sample's completion tokens per stream event that carried output. An engine streams once per decoding step, so it is about 1 without speculative decoding and about the draft acceptance length with it, on every engine, from the load generator's own requests only |
| `prompt_tokens_cached` | the sample's prompt tokens the engine answered from its prefix cache (`usage.prompt_tokens_details.cached_tokens`), null when the engine reports none (vLLM reports it with `--enable-prompt-tokens-details`). Near 0 shows the cache was bypassed |
| `draft_acceptance_rate`, `draft_acceptance_length` | from the engine's speculative decoding counters on its `/metrics`, read when the window opens and when it closes: the share of drafted tokens the model accepted, and the tokens one verification step produced (1 plus the accepted tokens per step). vLLM only: SGLang publishes its acceptance as gauges of the latest batch, which give no window. They count every request the engine served in the window |
| `draft_acceptance_unavailable_reason` | why the two figures above are null: no `/metrics`, no speculative decoding counters, no draft checked in the window |

`short_answers` is null: an answer ends where the model ends it. The start
record adds `prompts_sha256sums_digest`, `prompts`, `prompt_kinds` (the
prompts of each kind), `prompt_order_seed`, `temperature` and `top_p`, and
leaves out `prompt_tokens_target`.

## Embeddings workloads

| Workload | Represents | Input | Inputs per request | Ladder |
|---|---|---|---|---|
| `embed-text-query/1.0.0` | a user's search question, embedded before the search | text, 32 tokens | 1 | 1 to 128 |
| `embed-text-indexing/1.1.0` | documents loaded into a vector store | text, 500 tokens | 32 | 1 to 64 |
| `embed-text-indexing/1.0.0` | the same, with 512-token chunks; still measurable by name | text, 512 tokens | 32 | 1 to 64 |

One id fixes every input, so results of one id compare across models,
engines and GPUs:

- **32 tokens** is a question of one or two sentences. **500 tokens** is
  near the most common chunk size in published chunking studies (256 to
  1,024 tokens, most often 512) and fits a 512-token context, the limit of
  many embedding models, so the workload runs on all of them. 32 inputs per
  request is a common client batch.
- `embed-text-indexing/1.1.0` replaces 1.0.0's 512-token chunks: the
  calibration sizes the inputs only to a few tokens, so 512-token chunks came
  out longer than a 512-token context (522 tokens on llama.cpp's Nomic Embed
  v2, refused). The chunks differ by 2 percent, so 1.1.0 results compare with
  1.0.0 results.
- Every request asks for the model's full vector as a JSON list of floats:
  no `dimensions`, `encoding_format: float`. A model trained for shorter
  vectors still computes the full one and cuts it, so the full vector is the
  largest answer to encode and send, and the one every model gives.
- No input carries an instruction prefix (`query:`, `passage:`).
- Every input starts with text no other input sent, so no cache answers it.
  Lengths are in the engine's own tokens: two calibration requests (8 and 64
  random words) give the tokens per word and the tokens every input carries
  whatever its length (its special tokens, its unique start); a third
  confirms the length (the calibration record's `input_tokens`).
- An input longer than `--max-context-tokens` is never cut: the workload is
  not run, and a `not-run` record names it and the reason.
- The ladder, the window and the plateau rule are the text workloads', with
  the plateau decided by `inputs_per_second`.

An embeddings answer arrives whole, so a request's inputs and tokens count
when it is answered: the window counts the requests answered inside it.

| Field | Meaning |
|---|---|
| `window_seconds` | the window's length |
| `requests`, `requests_failed` | the sample |
| `inputs_per_second` | inputs answered inside the window per second, a batch counted input by input |
| `input_tokens_per_second` | those inputs' tokens as the engine counted them (`usage.prompt_tokens`) per second |
| `request_latency_seconds_p50/p90/p95` | from sending a request to its whole answer, all of its inputs |

The end record adds `vector_dimensions`, the length of the vectors the
engine answered.

## OCR workloads

| Workload | Represents | Pages | Ladder |
|---|---|---|---|
| `ocr-pages/1.1.0` | documents read page by page: concurrency 1 is one user waiting for one document, the plateau a batch job; then every page once, scored by the olmOCR-Bench checker | the 1,403 pages of olmOCR-Bench | 1 to 512 |
| `ocr-pages/1.0.0` | the same levels, with no full pass and no accuracy | the 1,403 pages of olmOCR-Bench | 1 to 512 |

An OCR model takes one page image and answers its text, so the request is
the page and the speed is pages per minute and seconds per page. Version
1.1.0 is 1.0.0's requests and ladder plus the full pass, so the levels of the
two compare.

- **The pages.** The 1,403 single-page PDFs of olmOCR-Bench
  (`allenai/olmOCR-bench`, ODC-BY) at commit
  `54a96a6fb6a2bd3b297e59869491db4d3625b711` (`bench_data/pdfs/`), in seven
  categories: arXiv math, headers and footers, long tiny text, multi-column,
  old scans, old scans with math, tables. They are rendered once by
  `ocr-pages/render.py` (pypdfium2, 200 DPI, the longest side at most 1,540
  px with Lanczos, JPEG quality 95 without chroma subsampling) and published
  as the OnPrem AI model storage repository
  `onprem-ai--olmOCR-bench--pages-200dpi`: one JPEG per page under its
  category's directory, `ATTRIBUTION.txt`, and `SHA256SUMS`.
- **Pinned by content.** The workload pins the sha256 of the set's
  `SHA256SUMS` (`97926d11fd2870d608d69adcd524383521353cad7de8a5afc3b3579f815ff23a`). The published `SHA256SUMS` also lists the set's
  `ATTRIBUTION.txt` and `.provenance.json`; they are not pages, and the workload
  reads only the page lines.
  `--pages` names the directory the set is in; a set whose `SHA256SUMS`
  differs, a page whose sha256 differs from its line, or another page count
  stops the run before any request, with the reason. New pages are a new
  workload version, never a change under this one.
- **The request.** One user message with the page as an `image_url` data URL
  (base64 JPEG) and no text; `max_tokens` 3,100, `temperature` 0.2, `top_p`
  0.9, no `ignore_eos`: an answer ends where its page ends.
- **A model that must be asked in its own words.** Some models answer a page
  only after a text of their own: task tokens, or a sentence. NVIDIA Nemotron
  Parse 2.0 refuses a page image alone (`The decoder prompt cannot be
  empty`). `--ocr-prompt <text>` sends that text in the same user message,
  after the page image, in every request of the levels and of the full pass.
  The start record repeats it as `prompt`, and has no `prompt` when the run
  sent the page image alone. The pages, the sampling and the ladder stay the
  workload's; the prompt is the model's way of being asked and is recorded
  with the run, so two runs with different prompts are read as two ways of
  asking. The control plane passes a deploy profile's
  `benchmarks/ocr-prompt.txt` this way, so a run started there needs no
  option.
- **The page order.** The pages sorted by path, shuffled once with seed 1;
  each request takes the next page, wrapping after the last, so every level
  draws from every category, the same way in every run.
- **The sample.** max(100, 2 x concurrency) requests per level: page lengths
  vary from a few words to thousands of tokens. The ladder, the window and
  the plateau rule are the text workloads', the plateau decided by
  `pages_per_minute`.

| Field | Meaning |
|---|---|
| `window_seconds` | the window's length |
| `requests`, `requests_failed` | the sample; one request is one page |
| `pages_truncated` | the sample's answers that stopped at `max_tokens` (`finish_reason: length`): finished pages, counted in `pages_per_minute`, whose text may be cut. Many of them make the figure too good. |
| `pages_per_minute` | pages answered inside the window per minute |
| `seconds_per_page_p50/p90/p95` | from sending a page to its whole answer |
| `time_to_first_token_seconds_p50/p95` | from sending a page to the first token of its answer: the cost of reading the image |
| `prompt_tokens_mean`, `completion_tokens_mean` | the lengths served, in the engine's tokens; the prompt is almost all the page image |

The start record adds `pages_sha256sums_digest`, `pages` and
`page_categories` (the page set's directories).

### The OCR full pass and its accuracy (`ocr-pages/1.1.0`)

After the ladder ends at its plateau or at its last level, the workload reads
every page of the set once, at the plateau concurrency, keeps every answer's
text, and has the olmOCR-Bench checker score the texts. It writes one
`full-pass` record before the end record. A run at chosen levels
(`--concurrency`) and a ladder that ended for a failed request make no full
pass.

- **The checker.** The official one: the test classes of `olmocr/bench`
  (github.com/allenai/olmocr, release 0.4.27, Apache-2.0) and the test
  definitions of olmOCR-Bench at the commit the pages are rendered from
  (7,019 tests in seven files). Its math tests render formulas with KaTeX in
  headless Chromium and compare what is drawn, so the checker needs a browser.
- **The OCR load generator image.** The checker, its packages and the browser
  are in a second image, built from `Dockerfile.ocr` (about 1.5 GB): the same
  program, and beside it `/opt/ocr-checker` (`score.py`, the checker's source,
  the test definitions). Only an OCR benchmark runs it; the other workloads
  run the small image. `--ocr-checker /opt/ocr-checker/score.py` names the
  checker; `ocr-pages/1.1.0` without it stops before any request, with the
  reason.
- **How it is started.** Once, after the pass, in the same job:
  `<checker> --answers <directory> --result <file>`. The directory is under
  the system temporary directory and holds `pages.txt` (every page of the
  set, as the test definitions name it) and one text per answered page,
  `<category>/<name>_pg1_repeat1.md`, the name the checker's own runner
  reads. The texts are removed when the checker ends.
- **The score.** As the checker's runner computes it: one group per test
  definition file, and the group `baseline` (one baseline test for every page
  whose file defines none); a group's score is the share of its tests that
  pass; the score is the mean of the groups' scores. It is the score
  olmOCR-Bench publishes (there as a percentage), so it compares with
  published results. It is not the share of all tests that pass.
- **A model with an answer format of its own.** The checker reads Markdown:
  formulas between `$` or `$$`, tables as Markdown or HTML tables, no page
  headers or footers. A model that answers in another format (layout HTML,
  formulas in tags) is scored on what the checker can read of it, which is
  little. `--ocr-answer-converter <file>` names a Python file of that model's
  deploy profile that defines `to_markdown(answer: str) -> str`; the checker
  calls it once for every answered page and scores its answer in place of the
  page's text. A converter that cannot be loaded, or fails on a page, gives no
  score: `accuracy_failure` names the page and the reason.
  `--ocr-answer-converter-source <text>` gives the same file as its text, for
  a run that cannot mount it: the control plane passes a deploy profile's
  `benchmarks/ocr-answer-to-markdown.py` this way, and the program writes it
  to a file under the system temporary directory for the checker.
- **A failed request** does not end the pass: its page has no text, so every
  test of it fails. **A checker that cannot score** (it does not start, exits
  with an error, writes no result) leaves `accuracy` null and its reason, with
  the end of its output, in `accuracy_failure`; the levels and the pass's
  speed stand.

| Field | Meaning |
|---|---|
| `concurrency` | the requests in flight during the pass |
| `window_seconds` | from the first page sent to the last answered |
| `requests`, `requests_failed` | every page of the set, and those whose request failed |
| `pages_truncated` | the pass's answers that stopped at `max_tokens`: their text may be cut, and the checker scores what is there |
| `pages_per_minute` | the pass's answered pages per minute of it, its start and its end included: below the best level's figure |
| `first_failure` | the first failed request's reason, with its page; null when none failed |
| `accuracy.groups` | per group, sorted by name: `name`, `tests` and `score`, the share of the group's tests that pass |
| `accuracy.score` | the mean of the groups' scores, from 0 to 1 |
| `accuracy_failure` | why the checker gave no accuracy; null when it scored |

The start record adds `full_pass`: whether the workload makes one.

## Decision workloads

| Workload | Represents | Cases | Ladder |
|---|---|---|---|
| `decide-text/1.0.1` | typed decisions about text: concurrency 1 is one decision in a request path, the plateau a batch job | 7,516 text cases | 1 to 512 |
| `decide-image/1.0.1` | typed decisions about an image with its text | 751 image cases | 1 to 512 |

We do not use the ids `decide-text/1.0.0` and `decide-image/1.0.0`, because release
5.10.0 shipped them pinned to case files that were never published: nothing can run
them, and an id never means two definitions. The 1.0.1 workloads send the same
requests; only the license label inside the case files differs, so the files have
another sha256.

A decision model answers a typed question about an input with a probability
for every allowed answer, in one pass and without writing text. Its speed is
decisions per second and seconds per decision; tokens per second say nothing
about it. Every case has a gold answer, so a run also says how many answers
were right.

- **The cases.** JevBench (the Hugging Face dataset `Leanmcp/jevbench`) at
  revision `ed50fe0381714d1c0273cbe03cece755b25d586b`: typed decision cases
  built from public datasets, each with its gold answer, its source's pinned
  revision and its source's license. `decision-cases/build.py` turns them into
  requests of the Decisions API and writes `text-cases.jsonl` (11 groups:
  content safety, agent safety, prompt injection, banking intent, medicine,
  examinations) and `image-cases.jsonl` (2 groups: science questions with a
  figure, radiology images), with `ATTRIBUTION.txt`. They are published as the
  OnPrem AI model storage repository `onprem-ai--decision-cases--v1`.
  - A case's state (a JSON object) is the request's `input`, as JSON text.
  - A yes/no question is a `predicate`; a multiple-choice question is a
    `choice` whose values are the option keys, each with the option's text as
    its description.
  - BANKING77 has 77 options, and a decision model takes a limited number (16
    for the smallest limit we serve): each of its cases keeps the gold option
    and 15 others, drawn with a fixed seed. The group is named `banking77-16`,
    because its scores do not compare with BANKING77 at 77 options.
  - Left out: SST-5, the only slice of `score` questions, because its source
    states no license. No workload asks a `score` question yet.
  - Every case carries the license its source's own authors state. The two
    ScienceQA groups (`scienceqa_text`, `scienceqa_image`, 1,500 cases) are
    CC BY-NC-SA 4.0: the Hugging Face copy JevBench read is labelled CC BY-SA
    4.0, and the authors state the non-commercial license. The set's
    `ATTRIBUTION.txt` names the original source and says that this license
    does not allow commercial use; every other group is MIT, Apache-2.0,
    CC BY 4.0 or CC0.
- **Pinned by content.** Each workload pins the sha256 of its case file
  (`text-cases.jsonl`
  `ecaab2944b5179e40f96f5810ac736054c4131db6b2c33ec1b78c7ccfe1105e7`,
  `image-cases.jsonl`
  `2d8bb06ef5f8398d82a6f3878400fee98aefd05650fbc8e54661abe080c815b5`): the
  build gives the same bytes every time. `--cases` names the directory the set
  is in; a file whose sha256 differs, or another case count, stops the run
  before any request, with the reason. New cases are a new workload version,
  never a change under this one.
- **The request.** `POST /v1/decisions` with the `model`, the case's `input`
  (for an image case, one user message with the text and then the image as a
  data URL) and one question. The gold answer is never sent.
- **The case order.** The cases in the file's order (sorted by id), shuffled
  once with seed 1; each request takes the next case, wrapping after the
  last, so every level draws from every group, the same way in every run.
- **The sample.** max(200, 2 x concurrency) requests per level: a decision
  takes a fraction of a second, so a smaller sample gives a rough figure.
  The ladder, the window and the plateau rule are the text workloads', the
  plateau decided by `decisions_per_second`.
- **A correct answer.** A predicate is correct when its probability is above
  one half exactly when the gold answer is yes; a choice is correct when it
  selected the gold value. A refusal is an answer that is not correct.

| Field | Meaning |
|---|---|
| `window_seconds` | the window's length |
| `requests`, `requests_failed` | the sample; one request is one decision |
| `decisions_correct` | the sample's answers that equal their gold answer. A level whose share falls below the others' answered fast and wrong: the engine does not serve that concurrency correctly. |
| `decisions_per_second` | decisions answered inside the window per second |
| `seconds_per_decision_p50/p90/p95` | from sending a decision to its answer |
| `prompt_tokens_mean` | the mean length of a request in the engine's tokens (`usage.input_tokens`); null when the engine reported none |

The start record adds `cases_file`, `cases_sha256`, `cases`, `case_groups`
and `image_input`.

### The full pass and its accuracy

After the ladder ends at its plateau or at its last level, the workload sends
every case of its set once, at the plateau concurrency (the lowest level that
reached 95 percent of the best `decisions_per_second`), and writes one
`full-pass` record before the end record. A run at chosen levels
(`--concurrency`) and a ladder that ended for a failed request make no full
pass.

| Field | Meaning |
|---|---|
| `concurrency` | the requests in flight during the pass |
| `window_seconds` | from the first case sent to the last answered |
| `requests`, `requests_failed` | every case of the set, and those whose request failed. A failed request does not end the pass: its case counts as not correct. |
| `decisions_per_second` | the pass's answered decisions per second of it, its start and its end included: below the best level's figure |
| `first_failure` | the first failed request's reason, with its case; null when none failed |
| `accuracy.groups` | per group, sorted by name: `name`, `cases` (answered or not) and `score`, the share of the group's cases answered with their gold answer |
| `accuracy.score` | the share of the set's cases answered with their gold answer, from 0 to 1: the same kind of figure as a level's `decisions_correct` over its `requests` |
| `accuracy.expected_calibration_error` | how far the answers' stated probability for their own selection is from their share of correct answers, over all cases together in 10 equal-width bins: 0 when a stated 80 percent is right 80 percent of the time. Null when no answer stated one. |

`accuracy` is null when no case was answered.
