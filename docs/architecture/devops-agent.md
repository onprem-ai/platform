# The DevOps agent

## Scope

This document describes the DevOps agent: what it may do, how a run works, and how it finds the knowledge for a task without filling its context. The code is `planes/control/backend/control_plane/devops_agent/`. The agent is a beta feature (`devops_agent`), switched on under Configuration.

## What the agent is

The DevOps agent is a chat on the DevOps Agent page. Its model operates the control plane through the same commands the pages and the MCP endpoint use.

- **It acts as the signed-in operator, or as one of their keys.** Every tool call runs in process with the operator's browser session, or, when the operator chooses one of their own control plane API keys under **Acts with** on the page, with that key: the agent may then do only what the key's scopes allow, and the audit log names the key. The choice applies to each message. The first usable key is chosen by default, and the session is the last choice. Only a key created with **Store API key value** is usable, because the agent needs the key itself. Every route checks the permission and writes its audit record, exactly as for the page. The agent can do nothing its operator cannot.
- **Its model is one the operator chose.** The model is a model deployed on this control plane, reached through the API gateway with the control plane's `devops-agent` service key.
- **It knows the model it runs on.** Each run's prompt names the model, its inference services, their replicas and profile snapshot digests, and tells the agent to keep at least one replica of that model serving: without one, its next model call fails and its task stops halfway.
- **It asks before it changes something.** The instructions tell it to say what it is about to do and wait for the operator's confirmation. A skill may get one confirmation for a whole plan (the `optimize-model` skill does), and says so in its steps.
- **Its conversations are records.** `devops_agent_threads`, `devops_agent_messages` and `devops_agent_tool_calls` in PostgreSQL. A run reads the thread, runs the loop, and appends every completed step. Any control-plane backend instance can continue a thread.

## The tools

| Tool | What it does |
|---|---|
| `<area>_read`, `<area>_change`, `describe_operation` | The MCP endpoint's hierarchical tools: every command of the control plane, by area. |
| `live_channels_read` | What the operator's pages show now. |
| `docs_read` | The documentation: a group's index, or one document. |
| `read_skill` | One skill, whole: the same skills `GET /api/v1/agent-skills/list` answers. |
| `query_metrics`, `render_chart`, `list_time_series_names` | The metrics store. |
| `wait_seconds` | A wait between two checks of a long operation. |

A tool answers text. A failed call answers text that starts with `Error`, with the control plane's reason. One tool result carries at most 64,000 characters; a longer answer is cut, and the cut says how to narrow the call. An `<area>_read` call takes `jmespath` beside `arguments` (issue #455): a JMESPath expression applied to the answer before it reaches the model, so the agent reads only the fields it needs.

## Knowledge in three levels

The agent's context is small, and much of what it could know is not needed for a given task. So the agent reads its knowledge in three levels, and takes each level only when the task needs more detail:

| Level | What it holds | When the agent reads it |
|---|---|---|
| 1. The skill list | each skill's `name` and `description`, a line each | always: it is in the system prompt |
| 2. A skill | the steps for one kind of task, the decisions between them, and pointers to the documents that hold the detail | when a task matches the skill's description: `read_skill` |
| 3. The documents | the guides and concepts under `docs/`, the full detail | only for the step that needs it: `docs_read` |

Beside the three levels stands the data: what exists and what state it is in now. The agent reads data only from the control plane's APIs, at the moment it needs it: the inference nodes, the models and their replicas, error reports, the audit log, alerts, the metric names (`list_time_series_names`) and the metrics themselves.

The rules that keep the levels apart:

- **Documents explain, APIs answer.** A document describes concepts and gives guides: how something works, why, and what to do. It never holds data: no list of metrics, models, nodes, settings or ids, no table of values that changes when the system changes. Such a list goes out of date the day it is written, and someone has to keep it current by hand. A document or a skill that needs a list names the API that answers it. A list an API cannot answer yet is a gap in the API: add the read route, never a document.
- **A skill and its guide agree.** A skill holds the procedure for an agent: what to do, in which order, with which command, and what to ask the operator. A guide holds the same work for people: what, why and the background. They may overlap and never contradict each other; a change to one is made to the other in the same pull request. A skill names its guides at its top (`docs:<group>/<topic>/<file>.md`), and its guide names the skill (`writing-skills-and-guides.md`).
- **The system prompt stays short.** Every model call sends it whole, so each line of it costs time and attention on every step of every run, whatever the task. A short prompt keeps the agent fast and keeps its attention on the task. It holds level 1 only, never a skill's body: a skill costs one line until the agent needs it. Guidance that only some tasks need goes into a skill, not into the prompt; the prompt keeps only what every task needs.
- **The documents are the operators' documents.** The agent reads the same pages an operator reads on the Documentation page, so a correction reaches both.
- **A skill runs nothing of its own.** A skill is one file, `SKILL.md`. It has no scripts and no reference files: the agent acts only through the control plane's commands, and the reference material is the documentation.

The system prompt also holds what every task needs, and nothing more: how to call the commands, how to show data, how to answer, and the documentation groups. How to investigate a problem is in the skills that need it (`investigate-failing-model`, `triage-alert`). It names no metric: when the agent decides it needs one, it looks the name up with `list_time_series_names` first.

## The skill format

A skill is a directory `planes/control/backend/agent-skills/<name>/` that holds one file, `SKILL.md`. The tree ships in the control plane's image, as the documentation does, because skills belong to the control plane, not to one agent. The file is in the open Agent Skills format (https://agentskills.io/specification): YAML frontmatter with `name` and `description`, then the markdown body.

| Rule | Why |
|---|---|
| `name` is the directory's name: lowercase letters, digits, single hyphens, at most 64 characters | the format's rule; the agent names a skill by it |
| `description` is at most 1024 characters, and says what the skill does and when to use it | the agent chooses a skill by this text alone |
| no frontmatter fields other than `name` and `description` | nothing reads them; an unread field is a promise nobody keeps |
| the body is at most 12,000 characters | a longer body holds detail that belongs in a document; well below the tool result limit, so a skill is never cut |
| every `docs:<group>/<file>.md` pointer names a document that exists | a broken pointer sends the agent to an error |
| only `SKILL.md` in the directory | the detail lives in the documents, and the agent runs no scripts |

`control_plane/agent_skills.py` reads the skills and refuses one that breaks a rule, with the reason. The test suite reads every skill that ships (`tests/control_plane/test_devops_agent_skills.py`), so a broken skill never reaches an operator. How to write a skill and a guide, and the words both use, is [writing skills and guides](writing-skills-and-guides.md).

### We do not load skills through a framework's middleware

LangChain's Deep Agents ships a `SkillsMiddleware` that implements the same format. We do not use it, because it reads skills and their files through its own file-system tool, outside the control plane's commands and their permission checks and audit records, and it needs the agent rebuilt on its middleware stack. The parts of it that matter (frontmatter in the prompt, the body on demand, the format's limits) are the few lines of `skills.py`. Its other features are not built yet: pinning a skill the operator names (`/triage-alert`), and tools that appear only after their skill is read. Skills that operators add are described below.

## Which skills exist

`GET /api/v1/agent-skills/list` answers them, with what each does and when to use it (`agent_skills_read`, operation `list`). This document keeps no list of its own.

## Every agent is equipped the same way

An agent connected to the MCP endpoint gets what the DevOps agent gets, with its control plane API key and that key's permissions:

| The DevOps agent | An agent on the MCP endpoint |
|---|---|
| the skill list in its system prompt | `agent_skills_read`, operation `list` (`GET /api/v1/agent-skills/list`) |
| `read_skill` | `agent_skills_read`, operation `get` (`POST /api/v1/agent-skills/get`) |
| `docs_read` | `docs_read`, operations `index` and `content` (`/api/docs/...`) |
| the control plane's commands | the same tools: they are generated from the same routes |
| the rest of its system prompt (how to call the commands, how to answer) | the MCP server's instructions, which also name the skills and the documentation |

The skill and documentation routes need `documentation:read`, so every role that reads the documentation reads the skills that point to it. One module (`agent_skills.py`) serves both: the in-process `read_skill` tool and the routes read the same files, and both answers say how to follow a skill (`HOW_TO_FOLLOW_A_SKILL`). A skill names its commands as MCP tools and its documents as `docs:<group>/<file>.md`, so its text works unchanged for either agent. Each skill is a directory of its own in the open format, so an agent that reads Agent Skills from files reads them as they are.

What the DevOps agent has and an MCP client does not: the metric names in its prompt (an MCP client reads them with `time_series_read`, operation `list_names`), and the charts it draws in the chat page.

## Skills that operators add (not built)

Today every skill ships with the control plane. Skills that operators add are planned:

- **Where they live**: one skills repository on the catalog git server, beside the catalogs. A skill is a document, as a deploy profile is, and the repository gives changes in the browser, over the API and MCP, and with `git push`, the history of who changed what, and drafts, with no new kind of storage.
- **Rules**: a user skill passes the same checks as a built-in one, at the commit; it cannot take a built-in skill's name; changing one needs a privileged permission of its own; their number is bounded, so they cannot fill the system prompt; the prompt names each skill's source.

We do not keep user skills in a `skills/` directory of a catalog, because a catalog is a collection of deploy profiles and a catalog that follows an upstream takes no local change. We do not keep them as objects in object storage with a table of their own, because that is two new data structures for what the catalog git server already does, without history, drafts or git access.

## A run

A run is LangGraph's tool-calling loop: the model answers or asks for tool calls, the tool node runs them, and the loop goes back to the model until it answers without a tool call. Its events reach the page over the page's one Socket.IO connection (`devops_agent_chat`, `devops_agent_stop`, and the `devops_agent_event` answers). The system prompt is built once per run, so a changed skill or document takes effect at the next message. The current time is appended to every model call, so a long run never reasons from a stale clock.

A model call that fails with a retryable error is made again: HTTP 502, 503 or 504, a connection failure, or a 5xx whose error body says `retryable: true`; never a 4xx. At most 2 retries per call, after 1 and then 2 seconds (`MODEL_CALL_MAXIMUM_RETRIES`, `MODEL_CALL_RETRY_BACKOFF_SECONDS` in `runner.py`). Only a call that showed the operator nothing is made again: a stream that already showed text ends the run with its error, because running it again would show the text twice. Each retry is one line in the conversation (the `model_call_retried` event: the attempt, the maximum and the reason). When every attempt failed, the run ends with `devops-agent-model-unavailable`, and its message and error report name every attempt. We do not use the OpenAI client's own retries (`max_retries`), because they would run a stream again after it showed text, and the operator would not see that a call was retried.

## Compaction

A conversation is sent to the model on every model call, and a model refuses a request that is longer than its context. A compaction makes the conversation shorter for the model: the model writes a summary of the older answers and tool results, and reads that summary in their place from then on. The code is `control_plane/devops_agent/compaction.py`.

**Nothing is deleted.** The summary is one more row of `devops_agent_messages` with the role `compaction_summary`. Its `first_kept_position` is the position of the oldest earlier message the model still reads in full (the summary's own position when it reads none). The page, `threads/get` and the Markdown export keep every message, and show the summary at the place where the conversation was compacted. Only the newest summary counts: a later compaction continues the summary before it.

**What the model reads after a compaction** (`conversation_for_model` in `threads.py`), as one user message followed by the kept messages:

| Part | Content |
|---|---|
| The summary | Under fixed headings: goal, done and found, changes made, waiting for the operator, failed approaches, next step |
| The operator's earlier messages | Word for word, never summarized. Each is cropped at 2 000 characters; above 20 000 characters in total, the first message and the newest ones are sent |
| Skills read earlier | Their names, with the instruction to call `read_skill` again before using one |
| The kept messages | The newest messages, word for word: 20 percent of the model's context, 20 000 tokens when the context is not known. The kept part never starts at a tool result |

The operator's messages are sent word for word because a summary loses limits ("do not restart anything until I say so") more easily than facts. The summary instructions tell the model to record what is done as done, and to record a proposal as a proposal, so a compacted run does not repeat finished work or start work that nobody asked for.

**When a conversation is compacted:**

| Trigger | Condition |
|---|---|
| A run, before a model call | The context is above 80 percent of the model's context (`COMPACTION_TRIGGER_FRACTION`). The model's context is `context_length` of the model's deploy profile. The size is the token count the model reported for its last call, plus an estimate (3 characters per token) of what was added since |
| A run, after a refused model call | The model answered HTTP 400 and said the request is longer than its context. The run compacts one time and makes the call again. This also covers a model whose context is not declared |
| The operator | The message `/compact`, optionally followed by what the summary must keep (`/compact keep the replica ids`), or `POST /api/v1/devops-agent/threads/compact`. Both summarize everything, and both are refused while the agent works in the conversation |

A run compacts at most one time per model call. A compaction by threshold that failed or found nothing to summarize is not tried again in the same run. A call that is still too long after its compaction ends the run with a message that says so and names the two ways out: a new conversation, or a model with a larger context.

A failed compaction does not end a run: the conversation stays as it was, the failure is shown in the conversation with its error report (`devops-agent-compaction-failed`), and the run goes on. A summary is written only when no message was added to the conversation while the model wrote it.

The events on `devops_agent_event` are `compaction_started` (`trigger`: `automatic` or `operator`), then `compaction_finished` (`outcome`: `compacted` or `nothing-to-compact`, with the summary and its positions) or `compaction_failed` (the message and the error report id). A compaction started over `threads/compact` sends only `compaction_finished` to the pages that show the conversation, and a page at rest reads the conversation again.

### We do not clear old tool results separately

Some agents first replace old tool results with a placeholder and summarize only later. Here the summary replaces old tool results in one step: one mechanism, and one place where the operator sees that the model reads less. We do not count tokens with a tokenizer of our own either, because the served model's tokenizer differs per model; the model's reported count is the measurement.
