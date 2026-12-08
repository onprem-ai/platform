# Agentic accuracy benchmarks: coding and office

Status: the coding bundle runs from `dev/agentic-benchmarks/` (first comparison of six
deploy profiles, 2026-11-28; results in the profiles' journals). The control plane reads a
profile's agentic benchmark files, checks them against their schema
(`benchmark.file-schema`), and the profile page shows, for each suite, the newest result of
each of its benchmarks below the performance view (`shown_agentic_results_by_suite` of the
catalog listing): a later run of one benchmark replaces only that benchmark's result, and a
section whose results come from more than one run names each result's run. The office
bundle is planned, without a judge model (OfficeQA Pro in place of GDP.pdf, 2026-12-08).

## Why

The platform benchmark (`max-prefill`, `max-decode`, `mixed-load`, `coding-greedy`)
measures speed. It does not say whether a model does the work: fix a repository, edit a
spreadsheet, find the clause a question needs. Two deploy profiles of the same model can
serve at the same speed and differ in what they get right (a pruned profile keeps fewer
experts; an abliterated profile changes the attention outputs). The accuracy benchmarks
measure that, with the same harness and settings for every profile.

Both bundles measure **skills with the files and tools a task gives the model**, not
knowledge stored in the weights. A model that looks up the current law and cites it is
the goal; a model that answers a legal question from memory is not measured as good.

## The two bundles

### Coding

| Benchmark | Benchmark id | Tasks | What it measures | Grading |
|---|---|---|---|---|
| Terminal-Bench (a fixed subset) | `terminal-bench-subset40/1.0.0` | 40 | terminal work in a container through a shell: install, build, script, debug, administer | the task's test suite, pass/fail |
| SWE-bench polyglot | `swe-bench-polyglot60/1.0.0` | 60 | real GitHub issues in real repositories in five languages: read, change, run the tests | SWE-bench's own evaluation |
| Aider Polyglot | `aider-polyglot-pass1/1.0.0` | 225 | editing exercises in six languages | the exercise's tests, first attempt only (pass@1) |

About 3 to 4 hours per deploy profile (the three run in parallel on two harness machines).
The first comparison ran SWE-bench Verified Mini (`swe-bench-verified-mini/1.0.0`, 50 tasks
in two repositories) in its place; the files of those runs keep their results, and the
profile page shows them without a radar.

Each benchmark is scored as a whole and by group; the profile page draws one radar per
benchmark with the pass rate of each group and its number of tasks:

| Benchmark | Radar axes |
|---|---|
| Terminal-Bench | 5 topic groups |
| SWE-bench polyglot | 5 languages: Python, JavaScript, Rust, Go, Java (12 tasks each) |
| Aider Polyglot | 6 languages: C++, Go, Java, JavaScript, Python, Rust |

**Terminal-Bench topic groups.** The benchmark file keeps each task's own Terminal-Bench
category; the control plane maps the categories to five topic groups with a fixed table
for `terminal-bench-subset40/1.0.0` (a category missing from the table is a check problem
that names it; there is no catch-all group):

| Topic group | Terminal-Bench categories | Tasks |
|---|---|---|
| Software engineering | software-engineering, debugging, games | 15 |
| Data processing | data-processing, data-querying, file-operations | 7 |
| Data science & ML | data-science, model-training | 4 |
| Science & math | scientific-computing, mathematics | 8 |
| Systems & security | security, system-administration, personal-assistant | 6 |

Shell work (Bash) is measured here: the agent works only through a shell, so the data
processing and systems groups are mostly shell scripting. SWE-bench has no shell
repositories.

**SWE-bench polyglot.** 12 tasks per language, spread over as many repositories as the
language has: Python from SWE-bench Verified (one task from each of its 12 repositories),
JavaScript, Rust, Go and Java from SWE-bench Multilingual (5 to 7 repositories each). The
selection is fixed by the benchmark id: within a repository the tasks are ordered by
`sha256(<benchmark id>:<instance id>)`, and one task is taken per repository in turn until a
language has 12; a task whose reference solution does not pass the harness's own check is
replaced by the next one of the same repository. Both datasets are pinned by revision in
each benchmark file. Twelve tasks per language make an axis move by about 8 points per
task: the radar shows where a model is weak, the totals compare models.

### Office

| Benchmark | Tasks | What it measures | Grading |
|---|---|---|---|
| SpreadsheetBench | 150 of SpreadsheetBench Verified (400) | editing real `.xlsx` files: formulas, restructuring, cleanup | the result cells against the answer file, after LibreOffice recalculates the formulas |
| OfficeBench | 100 of 300 | multi-step tasks across Word, Excel, PDF, email and calendar with the benchmark's app tools | the benchmark's own checks on the result files: contains, does not contain, file exists, cell value, exact match |
| LegalBench-RAG | 100 of 6,889 | finding and citing the passages of a legal corpus (714 contracts, NDAs, merger agreements, privacy policies) that answer a question, with a search tool | precision and recall of the cited characters against the gold passages |
| OfficeQA Pro | 133 | an agent finds and combines figures in 697 U.S. Treasury Bulletins (1939 to 2025, 89,000 pages, nested tables, footnotes, scans) with file and code tools | the benchmark's `reward.py`: exact match after normalization (0.0 % relative error); 0.1, 1 and 5 % recorded beside it |

No benchmark of the bundle needs a judge model: every grade is computed by code from the
result files or the answer. A judge would have to be the same model for every profile ever
compared, kept and recorded beside the results; the bundle avoids that.

Every benchmark is pinned by dataset revision. A subset is chosen like SWE-bench polyglot's:
ordered by `sha256(<benchmark id>:<instance id>)` within each group, taken in turn from the
groups. Radar axes, where the benchmark defines groups:

| Benchmark | Radar axes |
|---|---|
| SpreadsheetBench | none: two instruction types (cell level, sheet level), shown as numbers |
| OfficeBench | 3: one, two and three apps per task |
| LegalBench-RAG | 4: the source corpora (CUAD, MAUD, ContractNLI, PrivacyQA), 25 questions each |
| OfficeQA Pro | none defined by the dataset (every question is labelled hard) |

**Settings that keep the bundle about the documents.**

- OfficeQA Pro reads the parsed text Databricks ships with the benchmark (460 MB), not the
  4 GB of PDFs: the model works with the text and tables, and a text-only profile runs it.
  The agent has no web access. About 22 % of the questions need an outside figure (for
  example a historical exchange rate); they stay in the 133 and fail without it, the same
  for every profile.
- OfficeBench offers its agent an `llm` app that calls OpenAI by default. The harness points
  it at the profile being measured, so no document leaves the platform and no other model
  helps.
- LegalBench-RAG's MAUD merger agreements reach 1M characters (about 250k tokens), more
  than many profiles' context: the agent reads through the search tool, never the whole
  corpus at once.
- SpreadsheetBench Verified grades identically with LibreOffice and Excel (0 differences on
  its 400 tasks); the full 912 have a few tasks with Excel 365 functions LibreOffice cannot
  compute.

**What it needs on the harness host** (estimates from the datasets; the first run measures
them): about 0.6 GB of data, 5 to 8 GB of container images (OfficeBench's Ubuntu image
with LibreOffice and Tesseract, SpreadsheetBench's code runner, the OfficeQA agent sandbox),
8 to 16 GB of RAM for 8 agents at once, about 20 GB of disk with the logs. Time per profile
is not measured yet; Databricks reports 3 to 5 minutes per OfficeQA question on parsed text
for frontier agents.

**Published reference.** DeepSeek V4.1 Flash 1017 is reported at 62.4 % on OfficeQA Pro
(Moonshot's comparison column in the Kimi K3.1 Pro release: the corpus as page images,
Claude Code as harness, maximum effort); frontier agents in Databricks' own runs reach
about 61 %. These settings differ from the bundle's, so the numbers are a plausibility check
for the harness, not a target. The same model is reported up to 8 points apart by
different labs.

**Tasks the bundle leaves unused.** The rest of each dataset (SpreadsheetBench's other 762
of 912, OfficeBench's other 200, LegalBench-RAG's other 6,789, OfficeQA Full's 113 easy
questions) is never graded by the bundle. Work that needs office traffic, for example the
routing statistics an expert-pruned profile is ranked by, takes it from there, so a profile
is never measured on the tasks it was built from.

**Considered and not taken.**

- GDP.pdf (Surge AI, 100 expert tasks over long professional PDFs): every task is graded by
  a model against a rubric of yes/no criteria. A keyword match cannot replace the judge
  (negations, paraphrases, exclusions, "the document does not say"), and the model being
  measured cannot judge itself: its judging changes with the profile, and models prefer
  their own answers. OfficeQA Pro takes its place.
- MMLongBench-Doc (NeurIPS 2024, 1,082 questions over 135 PDFs of about 48 pages): graded by
  rules, but one call with the document in the prompt (no tools), a third of the evidence in
  images, and the best models at its human baseline (about 66 %). Worth adding with
  vision-capable profiles.

## What every run records

Accuracy alone hides what a result costs. Two profiles with the same pass rate can differ
by a factor of five in tokens and time per task, and a customer pays for both. Every run
records, per task and per profile:

| Value | Why |
|---|---|
| passed or failed, and the failure kind | the accuracy and why it fails |
| input tokens, output tokens, reasoning tokens | the cost of the result; a model that thinks long passes more tasks and costs more |
| steps (model calls) | how directly the agent works |
| agent time and trial time | how long a user waits for the result |
| time waiting in the engine's queue | separates a slow model from a busy replica |
| client parallelism and what else shared the replica | the time values mean nothing without them |

The report puts the efficiency next to the accuracy: tokens and agent time per task, and
tokens and time per **solved** task.

How the values are collected:

- From the API gateway's usage record of each request, matched to the task, not from the
  harness logs. Harness logs miss values: a task that ends in a timeout writes no token
  line in some harnesses, and none of them records reasoning tokens apart from the rest of
  the output.
- Reasoning tokens apart from the answer's tokens, where the engine reports them; where it
  does not, the record says "not reported", never zero.
- "Steps" means one thing for every benchmark: the number of model calls of the task.
- Time per task, not only the wall time of a benchmark: the wall time depends on the
  parallelism and on other jobs on the same replica.

## The benchmark file

Every run writes one file into the profile's `benchmarks/` directory, next to the
performance benchmarks: `<YYYY-MM-DD>-<HHMM>Z-agentbench-<suite>.yaml` after the UTC start
of the run, written against
[`agentic-benchmark.schema.json`](../../planes/control/backend/control_plane/json_schemas/ai-deploy-profiles/v1.0.0/agentic-benchmark.schema.json)
1.0.0 (an example: [`agentic-benchmark.example.yaml`](agentic-benchmark.example.yaml)). It
follows the performance benchmark file (`benchmark.schema.json`) where the two mean the
same: `measured_on`, `measured_by`, `subject` (taken from it unchanged) and `journal`.

- `model`: the profile's `routing_model_id` and catalog path.
- `run`: the sampling settings, the concurrency (the agents configured, the agents observed
  on the replica, and its request limit; counts, not a verdict), the retry policy, and where
  the token counts come from.
- `results`: one entry per benchmark: its versioned id (`swe-bench-polyglot60/1.0.0`;
  results compare when name and major version match), the harness with its limits, the
  dataset revision, `tasks_total` and `attempts_per_task` (the benchmark's facts), when it
  started and ended, and `tasks`: one line per attempt (YAML flow style) with its outcome,
  times, model calls and tokens.

The file holds measurements and facts only. Every figure that follows from the task lines
is computed by the control plane when it reads the file, the way it computes a performance
benchmark's peak rates: per benchmark the passed attempts, the pass rate over
`tasks_total` x `attempts_per_task`, the outcomes by kind, and for each of the tokens,
cached and reasoning tokens, model calls, agent time, engine queue time and each attempt's
whole time the mean per task, the total and the total per passed task. All three are taken
over the lines that have the value, with the count of those lines and of the passed ones
among them: the total per passed task is that total over those passed lines, so a passed
attempt without the value neither adds to the total nor divides it. With no line the
figure is absent, never 0; nothing is rounded before it is shown. Also computed: the
benchmark's wall time, and how many of the run's attempts ran at once (from their start
and end times).

The checker compares the task lines with `tasks_total` and `attempts_per_task` and names an
attempt without a line, a line beyond them, or a line written twice
(`benchmark.agentic-task-lines`, a warning). An attempt without a line counts as not
passed; the figures count those attempts, and the page marks the result "incomplete (N of
M task lines)". A task whose line names no group stays in every total and the pass rate,
in no group; the page says how many there are next to the benchmark's radar. The catalog
listing carries these problems beside the file's figures, worded as the checker reports
them, and the page shows them in the section.

The per-task list stays in the same file: one document, one schema, and a diff shows each
task on its own line.

Each task may carry its `group` within the benchmark, of the kind the result's `grouped_by`
names: the task category (Terminal-Bench), the language (SWE-bench polyglot, Aider
Polyglot), the repository (SWE-bench Verified Mini). The file keeps the group as the benchmark's task definition states it. The
catalog listing answers, for every file and benchmark, the pass rate of each task group and
the benchmark's own radar (`figures.results[].radar_axes`), each axis with its passed
attempts and tasks:

- Terminal-Bench is drawn by its five topic groups, from the fixed table keyed by the
  benchmark id ("Terminal-Bench topic groups" under "Coding"). There is no "other" group: a
  category the table does not name is an axis of its own, and the checker names it
  (`benchmark.agentic-task-groups`, a warning).
- Any other benchmark is drawn by its task groups, one axis each: Aider Polyglot by its six
  languages, SWE-bench polyglot (`swe-bench-polyglot60/1.0.0`, 60 tasks, 12 in each of
  Python, JavaScript, Rust, Go and Java) by its five.
- A benchmark with fewer than three groups has no radar, since two axes make a line: its
  line on the page shows its groups' figures as numbers (SWE-bench Verified Mini, two
  repositories, in the files that have it).

The profile page draws one radar per benchmark, with the same numbers in a table for screen
readers; the Details dialog lists each group with the task groups of the file it takes.

The profile's overview page has one section per benchmark kind beyond text generation,
each drawn only when the profile has a file of that kind: "OCR" and "Decisions" (the peak
figures of the control plane in a line, each workload's full pass, the accuracy by group as
a radar, every level and group in a dialog) and "Agentic benchmarks" (one block per suite,
as above). Every section has the same layout: the figures in a line, a chart, the depth in
a dialog.

## Rules for a fair comparison

- Every deploy profile runs as published: no tuning for the benchmark. Temperature and
  reasoning settings follow the model's own recommendation, are recorded once per run, and
  every benchmark of the run sends exactly these: a harness that sends its own defaults
  is configured to pass them (Aider: its model settings file). A result whose requests
  still differed says so in `settings_deviation` and does not compare with the others.
- The same harness version, dataset version, task subset and task order for every
  profile; every version is pinned and recorded.
- The harnesses and their task containers run on a machine other than the inference node:
  the agents run code the model wrote. The models are reached only through the API
  gateway.
- At most 4 or 8 agents run at once against one replica, counted across every benchmark
  that uses it at the same time, and never more than the profile's request limit. More
  agents make them wait for each other: the time values then measure the queue, not the
  model, and a benchmark with an agent timeout (Terminal-Bench) fails tasks for waiting.
  The API gateway's first-token deadline also counts the wait in the engine's queue
  too, so a request that waits too long fails before the model sees it.
- A harness error (the gateway, the container engine, the network) is repeated once, for
  every profile alike. A model error (a wrong answer, a timeout, a tool call that does
  not parse) is never repeated.
- Every failure is counted by kind: wrong answer, timeout, context exceeded, tool-call
  parse error, compile error, harness error.
- One attempt per task gives about plus or minus 7 points on 40 to 50 tasks: a difference
  of one to three tasks is noise. Three attempts per task (as the Artificial Analysis
  indexes use) make small differences reliable and cost three times the time.

## Relation to public indexes

The Artificial Analysis Coding Agent Index combines FrontierCode (not public),
Terminal-Bench 4.1 (66 tasks, three attempts) and SWE-Atlas-QnA. The coding bundle uses
public benchmarks of the same kinds; its numbers compare deploy profiles with each other,
not with published leaderboards (Aider runs here as pass@1, the leaderboard uses two
attempts).

## Not decided

- Office: LegalBench-RAG grades by precision and recall, and OfficeQA Pro at four
  tolerances, while a task line records one outcome. Either a task line gets a score field
  beside `outcome`, or each benchmark fixes the bar for `passed` (for example recall of at
  least 0.8; 0.0 % for OfficeQA) and the other values go into the line's details.
- Office: one attempt per task or three. OfficeQA Pro's 133 tasks move a score by 0.75
  points per task; three attempts for the baseline pair of a comparison (for example a
  profile and its pruned variant) would show how large the run-to-run spread is.
- Office: OfficeQA Pro as page images (as the published 62.4 % was measured) once a
  profile's vision path is measured, beside the text run.

- Whether the bundles become workloads of the platform's replica benchmark (a run from
  the control plane, a benchmark file in the profile) or stay in `dev/`.
- Terminal-Bench 4.1 with all 66 tasks and three attempts, for numbers next to the public
  index.


## The cold reads

Each by a fresh agent shown only the example benchmark file, without the schema.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| First draft: `concurrency: {agents_max, max_agents_on_replica, within_rule}` | `max_agents_on_replica` read as the replica's rated limit from the profile, not the observed maximum; `agents_max` configured or observed unclear; which rule `within_rule` means unclear | Fails. Split into `agents_configured`, `agents_observed_max`, `replica_agents_observed_max`, `replica_request_limit`, and `timing_comparable` with its threshold. |
| First draft: `per_solved` | Right only from the arithmetic; could be the mean of the solved tasks | Passes with a gap. Renamed `total_per_passed`. |
| First draft: `queue_seconds`, `attempt` | Which queue unclear; `attempt` mixed independent attempts and repeats after a harness error | Passes with gaps. `engine_queue_seconds`; `harness_retries` beside `attempt`. |
| First draft: missing fields | No model identity, cached prompt tokens unknown, timeouts and step limits not recorded | Gaps. Added `model`, `cached_input_tokens`, `harness.agent_timeout_seconds` and `harness.max_model_calls`. |
| Reshaped file | All fields read as meant; the threshold field `agents_limit` unclear; `agent_seconds` and `engine_queue_seconds` without a total; whether a retried attempt's numbers include the failed start | Passes with gaps. The verdict field and its threshold were then removed: the file holds the concurrency facts only, and the rule for runs stays in this document; added `total`; the field says the entry holds only the last start. |
| Derived fields in the file: `passed`, `outcomes`, `efficiency`, `duration.wall_seconds`, `tasks[].trial_seconds`, `run.concurrency.agents_observed_max` | A file that states both the task lines and the figures from them can contradict itself, and a reader cannot tell which one is true | Removed at the human's decision: the file keeps the measurements and facts; the control plane computes these figures on read (`figures` in the catalog listing), and the checker compares the task lines with `tasks_total` and `attempts_per_task`. |
| The computed figures (`tasks_counted`, `total_per_passed`, `agents_observed_max`, `task_groups`, per-benchmark `radar_axes`) and the two checker rules | Right in most; the total per passed task read as the counted total over all passed attempts; a total of 28,125 s over 107 passed read as 264 s; a missing line, a task without a group and the checker's problems not visible next to the figures | Passes with gaps, closed: the total per passed task is over the passed lines among the counted ones (`passed_counted`); the totals are unrounded (the run's total is 28,226.9 s, 263.8 s per solved task); `attempts_without_line` and "incomplete (N of M task lines)"; `tasks_without_group` beside the radar; `figures.problems` in the listing, shown in the section. |
