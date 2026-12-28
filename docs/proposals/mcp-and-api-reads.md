# MCP and API: one core, shared writes, reads made for their reader

Status: accepted 2026-12-25, with R1 to R7. Q1 is open. Step 1 is built
(`control_plane/agent_reads.py`); steps 2 and 3 are built ("The reads replaced"), and
step 4 ("The API's answers").

## Why

The platform began as a UI with an API behind it. Then came the rule that everything
the UI does is possible through the API, and later the MCP endpoint, generated from the
API: every command route is an MCP operation, and calling the operation runs the route.

That keeps the two consistent, but their readers need different answers. A page takes a
long answer and filters and draws it. An agent pays for every character, and a long
answer hides the fact it needs. As the platform grows, so do the API's answers, and with
them the agents' costs.

Measured on a development stack with one inference node and one model (2026-12-24,
https://github.com/onprem-ai/platform/issues/192): seven read operations, called without
arguments, answer 86,000 to 200,000 characters. Four of them end at the endpoint's limit
of 200,000 (`_MAXIMUM_RESULT_CHARACTERS`).

We have worked around it with short rows, `jmespath` and shorter defaults.
https://github.com/onprem-ai/platform/pull/168 changed the API's answers to help agents:
each side now pays for the other's needs.

## The rules

- **R1. One core.** MCP, the API and Socket.IO call the same internal functions. Rules,
  validation and facts live there once. Two answers may differ in shape, never in facts.
- **R2. Writes are the same** for MCP and the API: one operation, one permission, one
  audit record. The API also serves the CLI and scripts, not only the UI.
- **R3. A read is shared when one answer suits both readers.** Otherwise the agent gets
  a read of its own. An agent's read answers a question ("why is this model slow?");
  it is not a page's answer with fields removed.
- **R4. Socket.IO serves the frontend only.** The live snapshots leave MCP once agents
  have reads that replace them.
- **R5. No API read enters MCP by itself.** Each read route declares one of four:
  shared with agents, replaced by a named agent read, agents only (R7), or not for agents,
  with the reason. A test fails for a route that declares none.
- **R6. An agent's default answer holds at most 10,000 characters**, held by a test with
  realistically heavy records. More comes on request. 66 read operations answer without
  arguments today; their median is 1,381 characters, so this concerns the outliers.
- **R7. An agent's read is a route marked "agents only".** MCP calls it like every other
  route, so sign-in, permission, input validation, error reports and the audit log apply
  without a second implementation in the MCP endpoint. The route is left out of the
  OpenAPI document, and its answer may change at any time: a script that calls it over
  HTTP relies on nothing we promise.

## What does not change

- An agent can still find out everything the UI shows. What changes is that this holds
  for the facts, no longer for each route.
- `describe_operation`, the skills, `jmespath` and the two tools per area stay.
- The frontend does not use MCP. It would tie pages to answers that we want to reword
  after every run with fresh agents, and the endpoint takes keys, not browser sessions.
- The UI gets small reads too: short rows first, one record when it is opened. That rule
  exists ("a list answers short rows, one record is its own read").

## Rules in AGENTS.md

Changed together with this proposal:

| Rule before | Now |
|---|---|
| "Every route is an MCP tool" | A read may be shared, or made for agents ("One core, reads made for their reader") |
| "an API route is an MCP operation already" | A write route is one already |
| "Everything the UI shows stays readable over the API and MCP" | Every answer over the API; every fact also over MCP |
| Transport boundaries: Socket.IO is the frontend's transport | Its snapshots are not for MCP (R4) |

## Steps

1. **Declare.** Add the declaration of R5 and its test. Every read starts as "shared", so
   nothing changes for agents. The MCP catalog takes the routes marked "agents only",
   which the public OpenAPI document leaves out (R7).
2. **Replace the largest reads**, one at a time, in the order of issue 192. Each one:
   write operator tasks with checkable facts, build the agent read, run fresh agents on
   `main` and on the change, a small model included, and keep it only if they do at least
   as well with fewer characters.
3. **Retire the live snapshots from MCP.** Every snapshot has a read made for agents, the
   skill `check-state` names those, and MCP has no `live_channels` area.
4. **Free the API.** Where an API answer was shortened only for agents, decide again what
   the UI and scripts need.

## What it costs

- Some reads exist twice, and somebody designs the agent's version. R1 keeps the facts
  the same; a test compares both answers where they state the same fact.
- An agent that knows today's operation names finds some gone. A call to a replaced read
  is refused with the name of its replacement.

## Open question

- **Q1. Do writes really move to MCP?** It is our impression, not a measurement. The audit
  log records which changes came through MCP, so it can be checked per installation. It
  changes the priority of the steps, not the rules.

## The reads replaced

Each measured on a development stack with the deployment catalog's 101 profiles: Qwen4 35B
in opencode, Haiku 5.5 and Sonnet 5.6 in Claude Code, six operator questions twice each.
Characters are the median an agent read per question.

| For agents | Replaces | Right answers, before and after | Qwen4 | Haiku | Sonnet |
|---|---|---|---|---|---|
| `model_catalog.deploy_profiles_search` | `deploy_profiles_list` (215,922 characters, cut at 200,000) | 35 of 36, 36 of 36 | 226,549 to 19,400 | 210,636 to 13,745 | 13,555 to 5,706 |
| `error_reports.overview`, `error_reports.search` | `list` (186,811 characters) and an `overview` of one row per report (35,854) | 25 of 27, 29 of 29 | 46,931 to 28,101 | 52,833 to 17,210 | 21,447 to 16,230 |
| `error_reports.detail`, `inference_services.replica_events_search` | `get` (34,044 characters for a replica's report) and `replica_events_list` (up to 125,428) | 30 of 30, 30 of 30 | 37,923 to 13,407 | 13,812 to 13,435 | 15,020 to 17,377 |
| `audit_log.search`, `audit_log.detail`; `service_uptime.overview`, `service_uptime.timeline_events`; `usage.overview`, `usage.gpu_power_and_energy` | `audit_log.list`; the daily uptime and the timeline; token, passthrough, GPU power and KV cache usage | 37 of 42, 40 of 42 | 71,935 to 11,900 | 96,030 to 7,332 | 28,278 to 4,204 |
| `inference_nodes.live_use`, `usage.live_traffic`, `inference_nodes_model_artifacts.overview`, `alerts.rules_search` | the live snapshots (up to 200,389), the model file list, `alerts.rules` (17,943) | 32 of 36, 36 of 36 | 27,206 to 14,708 | 22,912 to 7,703 | 18,724 to 11,764 |

Also: `docs.overview` (4,599 characters) replaces `docs.index` (18,783),
`inference_nodes.overview` replaces the full node list, `operator_surfaces.list` is not for
agents (the tool list says the same), and `logs.list` answers 10 logs and their `total`,
and `logs.read` stops after 8 KiB of text until the caller says how many lines. No read
answers more than 10,000 characters by default on that stack.

The last two rows were measured on seven and six questions, twice each. All characters of
the 14 runs: Qwen4 1,476,026 to 199,068, Haiku 1,980,448 to 150,294, Sonnet 561,895 to
367,654; of the 12 runs: 447,320 to 386,092, 328,991 to 214,414, 340,784 to 213,648.

- **GPU power was first a part of `usage.overview`, and nobody found it**: all six runs went
  to `time_series` and up to 97,532 characters. As an operation of its own, six of six were
  right, with 312 to 2,244.
- **The traffic chart misled**: it has points only where a gateway measured, and no units.
  Three of six runs answered wrong rates; `live_traffic` answers them, six of six right.
- **A removed replica had no name**: agents found the four failed deployments of a day at
  once, then searched up to 148,992 characters of error reports, audit log and engine logs
  for their model. The events and logs now name model and deploy profile, from the deploy's
  audit record, and `logs.list` filters by `outcome` and `until`. All 9 runs right; median
  Qwen4 110,921 to 19,389, Haiku 55,859 to 25,024, Sonnet 58,950 to 13,409.

The error reports were measured with five questions about one closed day, twice each; the
runs in which opencode started without its MCP tools are not counted (3 before, 1 after).
On `main` an agent that read one long page of reports missed failed replicas.

The last row was measured on the same five questions, after the changes for Qwen4 below.
`get` answers the engine's log twice, in the report and in its support text; `detail` answers
its end once, 5,267 characters for the same report. The median hides what the long reads
cost, so the characters of all ten runs: Qwen4 376,331 to 143,777, Haiku 235,263 to 117,360,
Sonnet 504,215 to 362,487. "How often did a replica become ready" was right in 6 of 6 runs.
Which files a removed service ran is answered by `inference_services.deployed_profiles_get`
(`docs/proposals/deployed-profiles.md`).

For the deploy profiles, a seventh question that no filter answers (which profiles are deprecated) was right in 6 of
6 runs: the agents asked for pages of 100 and selected fields with `jmespath`.

**What Qwen4 needed.** It calls a read without looking up its arguments, and guesses them.
Three changes, measured on the seven deploy profile questions, twice each: `query` also finds
capabilities ("embedding" found 7 of 11 embedding profiles, not the fastest), the error report
reads take a `query`, and an area's tool names the arguments of the read to start with. Qwen4
went from 13 to 14 of 14 right answers, from 4.4 to 2.6 calls and from a median of 13,320 to
8,539 characters; Haiku from 13,745 to 5,438 and Sonnet from 5,572 to 5,757, both 14 of 14
before and after. The error report questions stayed right (10 of 10 each). Agents still guess
the values of `sort_by` and `capabilities`; the refusal names the valid ones.

## The API's answers

A read that agents no longer share answers pages and scripts in full. No switch asks for
the rest:

| API read | Answers |
|---|---|
| `audit-log/list` | whole records, 100 a page |
| `service-uptime/timeline` | the events, and the grid of lanes and segments |
| `usage/gateway/unsuccessful-requests-timeline` | the grid of the Usage page |
| `inference-services/replica-events/list` | 200 events a page |

These stay short by default because agents share them, and each says what it left out and
takes an argument for more: `logs/list`, `logs/read` and `time-series/list-names`.

## The cold reads

Each by a fresh agent (Qwen4 35B, Haiku 5.5, Sonnet 5.6, Opus 5.6) shown only the excerpt.
The declaration of R5 has not been cold read.

**The name of the deploy profile search.** Asked openly which operation they expect, 5 of 12
readers said `deploy_profiles_list`, 4 `deploy_profiles_get`, 3 `deploy_profiles_search`; it
was the second choice of 3 more, and nobody said `find`. In the area's real list of names,
with one candidate each and six jobs for it:

| Candidate | Its own jobs that reached it | The same without the embedding job |
|---|---|---|
| `deploy_profiles_search` | 35 of 42 | 35 of 35 |
| `deploy_profiles_find` | 39 of 48 | 39 of 40 |
| `deploy_profiles_query` | 39 of 48 | 38 of 40 |
| `deploy_profiles_filter` | 33 of 42 | 33 of 35 |
| `deploy_profiles_overview` | 24 of 36 | 24 of 30 |

Verdict: `search`. `find` picks as well, but no reader expects it. "Which embedding model is
fastest" went to `deploy_profiles_embedding_benchmarks_get` in 35 of 36 readings, whatever
the candidate's name, so the search's description names embeddings. Nearly every reader
expected a free-text argument, so it has `query`.

**The names of the error report reads.** One row per failure, and the single reports behind
it. Asked openly, no two models agreed (`summarize`, `aggregate`, `summary`,
`list_groups`). With three jobs for each of the two reads:

| Pair of names | One row per failure | Single reports, and `get` |
|---|---|---|
| `overview`, `list` | 24 of 24 | 24 of 24 |
| `overview`, `search` | 19 of 21 | 20 of 21 |
| `failures_overview`, `overview` | 22 of 24 | 17 of 24 |
| `group_by_failure`, `overview` | 18 of 21 | 17 of 21 |
| `failures`, `overview` | 19 of 24 | 17 of 24 |
| `count_by_failure`, `overview` | 17 of 21 | 11 of 21 |
| `summary`, `overview` | 13 of 24 | 12 of 24 |

Verdict: `overview` and `search`. `list` reads a little better, but is the route the pages
and scripts read in full, and `search` is the word the deploy profiles use.

**The names of the single error report and the replica events.** Asked openly, all 8 readers
said `get` (or `get_report`) for the report and most a list for the events. Both are the
pages' and scripts' full answers. With the area's other names beside them:

| Name | Its own jobs and the others' |
|---|---|
| `detail` | 32 of 32 |
| `get_summary` | 31 of 32 |
| `read` | 30 of 32 |
| `get_short` | 29 of 32 |
| `diagnose` | 27 of 32 |
| `explain` | 26 of 28 |
| `replica_events_history` | 39 of 40 |
| `replica_events_search`, `replica_events_recent` | 38 of 40 |
| `replica_events_overview` | 37 of 40 |
| `replica_events_timeline` | 36 of 40 |

Verdict: `detail`, and `replica_events_search`, the word of the other searches. Four readers
of each finished operation read it as it is: read-only, long texts shortened, more pages.
None could name the engine's log for `whole_text`, so its description says `log_output`.

**The names of the audit, uptime, usage and live reads.** Each beside its area's other names:

| Chosen | Its own jobs and the others' | Next best |
|---|---|---|
| `audit_log.search` | 40 of 40 | `recent`, `history` 24 of 24 (no Qwen4) |
| `service_uptime.timeline_events` | 68 of 70 | `timeline_search` 73 of 80: went to `events`, the failed test requests |
| `usage.overview` | 46 of 50 | `summary` 30 of 30, not the word of the other areas |
| `inference_nodes.live_use` | 27 of 30 | `live_stats` 27 of 30; `usage_overview`, `current_load` 25 of 30 |
| `usage.live_traffic` | 24 of 24 | `current_traffic`, `traffic_now`, `traffic_overview` the same |
| `alerts.rules_search`, `docs.overview` | 24 of 24, 18 of 18 | every candidate the same |

Shown several tools at once, 0 of 9 readers found GPU energy behind `usage.overview`, and 9 of
9 did as `usage.gpu_power_and_energy`. For "how hot, how full is each GPU now", 12 of 12
picked `live_use`; for a container's memory 11 of 12 picked `containers.inspect` first.

**The deploy profile search's filters.** Eight jobs, three readings by each model; a reply
that was no JSON is not counted.

| Filters | Right |
|---|---|
| `capabilities` alone, the Models page's list (`vision`, `image-gen`, ...) | 89 of 96; "change an existing picture" got `image-gen` without `vision` in 7 of 12 |
| `modalities`, `capabilities` | 88 of 88 by the filters' words, but reading, making and changing images get the same filter |
| `input_modalities`, `output_modalities`, `capabilities` without the modalities | 96 of 96 |
| `input_modalities`, `output_modalities`, `capabilities` as the Models page names them | 87 of 88 |

Verdict: the last. Asked what to tick in the page's Capability filter for a model that reads
images, none of 12 readers named Vision as the box to tick when the answer's `capabilities`
left it out; all 12 did when it held the page's list. So `capabilities` holds the same values on the page,
in the API and for agents, and the two modality fields, the deploy profile format's
`model.capabilities.input` and `output`, stand beside it. An agent that has the format's keys
writes them correctly whatever the search answers (12 of 12); one that has not guesses them
wrong whatever the search answers, so writing a profile starts with the schema.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| `describe_operation` of `deploy_profiles_search` | All four: read-only, filters combine, sorted best first, missing figure = not measured; all four wrote correct arguments for a new task. Two asked whether "newest" is the model's or the profile's date | Passes with one gap: `sort_by` says "newest model" |
