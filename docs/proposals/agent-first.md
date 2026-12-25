# Agent-first

Status: proposed, 2026-12-20

## The philosophy

Agent-first leans on mobile-first. Mobile-first did not drop the desktop: it
designed for the harder constraint first (a small screen, a slow network, a
thumb), and the desktop got a better product for it. Agent-first designs for
the harder user first: an agent pays for every character it reads, cannot
guess what a field means, and does not improvise around a missing operation
the way a person clicks around a missing button. People get a better product
for it too. The analogy is not ours alone:
[Agents First](https://agentsfirst.dev/) (Joshua Baer, 2026) makes the same
one, after Luke Wroblewski's "Mobile First" (2009).

It is measured the way test driven development measures code: the test says
what "done" means before the work starts. The specification is a pool of real
operator tasks, said the way an operator says them. A fresh AI agent does each
task through the platform. The platform is finished for a task when the agent
does it correctly, without detours, and without going around the platform.

The reason is adoption. A framework or a library adds value only if it makes
agents more efficient and agents embrace it. An agent that goes around a piece
of software, doing the same job with lower-level commands (`docker`, `ssh`,
`psql`, a `curl` to the engine), shows that the software did not provide its
value for that job. Each such detour is a lost user, because more and more
operators work through agents, and an agent recommends what it could use.

Everything in this repository exists because users asked for it, and because
production inference on a cluster needs more than a vLLM or SGLang container:
the same end state every time, evidence when something fails, updates with a
way back, keys per team, an audit trail, more than one machine behind one
address. That value reaches an operator only if their agent understands the
platform and prefers it to the container it could start by hand. Agent-first
makes that measurable, release by release.

It also closes the gap between human requirements and agentic work. A human
states a requirement as a task in their own words; the agent turns it into
platform operations; the platform records what changed and shows it. The task
pool is where both meet: written from what humans need, passed by what agents
can do.

### Humans and agents equally

The result must not serve agents only. Two principles keep it balanced:

1. **Every MCP operation is observable in the UI, and most are actionable
   there.** For each operation an agent can call, a person can see its
   effect on a page or a dashboard, and for most of them a person can also
   take the action from the UI. MCP operations may be finer-grained than the
   UI's controls, because an agent pays for every character it reads. The
   test: for any MCP operation, name the page that shows what it read or
   what it changed. An operation without such a page fails the principle.
2. **Humans mostly read, agents mostly write.** We expect people to use the
   UI mainly to observe what agents do and what it changed, and less to make
   changes themselves. A person tells their agent what to do; the agent
   makes the change through MCP; the person watches the effect in the UI.
   So the UI's first job is observation: who (which key, which agent) changed
   what, when, and with which effect, live. Write controls stay in the UI for
   people who act directly, but a change made by an agent must be as visible
   as one made by a person.

### Written for agents: terse and dense

Use terse language with high information density in everything an agent reads:
MCP instructions, tool, operation and argument descriptions, skills, errors and
answers. An agent pays for every character, in every session.

- Drop articles, filler and politeness. Fragments, `=` and `:` are fine; perfect
  English is not needed.
- Say it once. Text that repeats on every tool is loaded once per tool.
- Keep a full, short sentence where the agent must act on advice or must not do
  something. In our runs terse facts were understood, but terse advice was
  followed less often than the same advice as a sentence.
- Check it with fresh agents: the shorter text stays only if they still do the
  tasks correctly.

First measurement (2026-12-23, https://github.com/onprem-ai/platform/pull/160):
three argument descriptions, the same on each of 50 tools, were removed and the
instructions compressed. The tool list went from 51,025 to 31,707 characters,
and two fresh agents still did 5 of 5 tasks correctly. One model, two runs: a
smaller model may need more words, which is still to be measured.

### The schema has one home

An operation's arguments, types and values are answered by one place, generated
from the code: `describe_operation` on MCP, `openapi.json` on the HTTP API.
Every copy drifts: the operation changes, the copy stays, and the agent believes
the copy.

- A tool description says what the tool is for and names `describe_operation`.
  It lists no arguments.
- A skill may name tools and operations. It never states their arguments, and it
  tells the agent to look up the operation's schema before its first call. The
  text delivered with every skill says so.
  Without that sentence, fresh agents looked the schema up before 5 of 27 first
  calls; with it, before 16 of 34, between 1 of 8 and 6 of 8 per run (three and
  four runs, 2026-12-23). It helps, and it is not reliable: names and errors must
  work for an agent that guesses.
- An example in a tool is generated from the schema, never written by hand.
- A refused call answers the schema, so an agent that guessed corrects itself in
  one step.

## What agent-first adds

Four ideas carry this proposal. We searched for each and found none of them
in the work on agent experience so far (see "Related work" for the closest
work and how it differs):

1. **Going around a tool the agent already has is the measure of adoption.**
   The closest work asks whether an agent picks a technology among
   alternatives ([propensity](https://developer.microsoft.com/blog/what-is-agent-experience-ax/)),
   or compares the same task through MCP, a shell or a GUI
   ([OpenMCP](https://doi.org/10.1145/3805621.3807649)). Here the agent has
   the platform installed and a shell beside it, and every job it does with
   the shell that an operation covers counts against the platform.
2. **People must see every agent operation in the UI.** The closest work asks
   for parity in the other direction: agents get what people get
   ([principles of AX](https://agentexperience.ax/concepts/principles-of-ax/)),
   agent actions produce readable results
   ([Agents First, "visible outputs"](https://agentsfirst.dev/)), and audit
   logs mark agent actions. Here each MCP operation must have a page that
   shows what it read or changed, and that is checked by script for each run.
3. **Humans read, agents write.** The closest work adds human UIs after the
   agent interface, as one client among many
   ([Agent-first Driven Development](https://zenodo.org/records/18649417)).
   Here the UI has a defined first job: people watch what their agents do
   and its effect, and tell their agents what to change.
4. **Applied to operating infrastructure, not to writing code.** The work on
   agent experience so far is about agents that build software with an SDK,
   an API or a CLI ([DevAX](https://microsoft.github.io/agent-experience/)),
   and about agents as developers
   ([harness engineering](https://openai.com/index/harness-engineering/)).
   Here the agent is the operator of a production GPU cluster, where a wrong
   action stops a service, and where the evidence after a failure decides
   whether anyone can find its cause.

## Related work

The field has a name: **agent experience (AX)**, "the holistic experience AI
agents have as the user of a product or platform" (Mathias Biilmann, Netlify,
[January 2025](https://biilmann.blog/articles/introducing-ax/)). What this
proposal takes from it, and what it adds:

- **The method: improve tools with agents, on real tasks.** Anthropic's
  [Writing effective tools for AI agents](https://www.anthropic.com/research/writing-tools-for-agents)
  (September 2025) describes the loop this proposal runs: generate many
  evaluation tasks grounded in real use, each with an outcome a verifier
  checks; run agents on them and collect calls, tokens, errors and time;
  read the raw transcripts and not only the agents' feedback, because what
  they leave out matters; let an agent improve the tools from the
  transcripts; and keep a held-out test set so the tools do not overfit to
  the tasks they were improved on. The method is theirs. This proposal makes
  it the development practice of a whole infrastructure product, adds the
  four ideas above, injected faults, a task for every incident, and a
  release gate.
- **Measure, don't guess.** Microsoft's
  [Developer Agent Experience](https://microsoft.github.io/agent-experience/)
  defines the loop: representative scenarios, a baseline, the gaps, targeted
  changes, measure again. It separates *propensity* (does the agent choose the
  technology) from *efficacy* (does it use it correctly), and counts the cost
  of each run ([What is Agent Experience](https://developer.microsoft.com/blog/what-is-agent-experience-ax/)).
  Going around the platform, below, is propensity measured inside an
  installation: the agent has the platform and a shell, and picks one.
- **Parity, and agents told apart from people.** The
  [principles of AX](https://agentexperience.ax/concepts/principles-of-ax/)
  ask for access parity between agents and other media, and for audit logs
  and metrics that mark what an agent did. The two principles below add the
  other direction: what an agent does must be visible to people.
- **Agent interface first, human UI after.**
  [Agents First](https://agentsfirst.dev/) (Joshua Baer, 2026) and
  [Agent-first Driven Development](https://zenodo.org/records/18649417)
  (Masaomi Hatakeyama, 2026) design the agent interface first and add
  human UIs as one client among many; Agents First asks for "visible outputs"
  and tracks tool success rate and tool selection accuracy. This proposal
  shares their name and their first step. It differs in what it measures
  (whether agents go around the platform) and in keeping the UI as the place
  where people watch what agents do.
- **Checked results, a reset state, a private split.** MCP benchmarks show how
  to measure without a judge's opinion:
  [MCPMark](https://proceedings.iclr.cc/paper_files/paper/2026/file/8138d211ce8790fdfbeeeb9781838a37-Paper-Conference.pdf)
  starts each task from a defined state, checks it with a script, resets, and
  reports pass^k (passed in all k runs) as consistency;
  [MCP-Atlas](https://arxiv.org/abs/2602.00933) keeps half its tasks private
  to stop tuning against them, and scores answers by the facts they must
  contain; [OpenMCP](https://doi.org/10.1145/3805621.3807649) runs the same
  task through MCP, shell or GUI to compare the channels.
- **Tools that run it.** [AXIS](https://axis.run/) scores scenarios with many
  agent clients and fails a CI build when a baseline regresses: a candidate
  harness before we build our own.

We do not call it "agent driven development", because that name is used for
agents that write software ([getadd.dev](https://getadd.dev/),
[Remo H. Jansen, 2025](https://dev.to/remojansen/agent-driven-development-add-the-next-paradigm-shift-in-software-engineering-1jfg)).

## What exists today

- The MCP endpoint with one tool per area and operation, `describe_operation`
  for arguments and answer shapes, built-in skills for the common procedures,
  and an instruction that asks agents to report needless calls as issues.
- Scoped API keys per agent, and an audit log that names the key behind each
  change.
- A first agent experience series (#112): one model, four fixed tasks, a
  development stack without a GPU, the agent's own verdict as the result.
  Its five runs found real friction, and the fixes are merged.
- A planned comparison with Docker and duct tape (#114): consistency over
  repeated deploys and the evidence left after an injected fault.

What is missing: tasks from real operations instead of four fixed ones,
realistic trouble on GPUs, more than one kind of agent, checked results
instead of opinions, a measure of going around the platform, and a loop that
runs with every release.

## The practice

### The task pool is the specification

60 to 100 operator tasks, each grounded in the platform's history: the
incidents in `docs/learnings/`, the issues, the guides, the built-in skills,
and the questions customers ask. Each task has:

- the request in the operator's words, with no hint of which tool to use;
- the starting state, and the fault to inject if the task needs one;
- a check that a script runs against the platform's state or the facts the
  answer must contain;
- its source (an incident, an issue, a guide).

The areas and their seed tasks are in "The seed pool" below.

Two rules keep the measurement honest while the product is improved from it:

- **A development set and a held-out set.** About two thirds of the pool is
  the development set: developers run it, read its transcripts and fix what
  it finds. One third is held out: it runs only for a release's measurement,
  and nobody tunes against it. A held-out task is published when its release
  result is published, then moves to the development set, and a new task from
  a recent incident takes its place.
- **Every incident adds a task.** Like a regression test for a bug: when an
  operator or an agent hits a problem in a real installation, the task that
  would have caught it joins the pool.

### The cluster

A GPU development cluster with two inference nodes, running the platform at
the commit under test. Before each task the cluster returns to a known state:
the task's starting state, built by a script. A fault injector per fault
(out of GPU memory, a full KV cache, a lost node, a model that does not fit,
a full disk, an expired certificate, a revoked key, a flood of requests) is
written and reviewed once, and is reused by every task that needs it.

### The agents

Several agent clients and models: Claude Code, Codex and at least one other
client, and open-weight models served by the platform itself, the way an
operator who keeps everything on premises would run their agent. Each runs in
an isolated account with no memory, skills or instructions of its own.

Each task runs in two configurations:

- **MCP only:** can the platform do the job?
- **MCP and a shell on the nodes:** does the agent prefer the platform when it
  could go around it? This is the configuration that measures adoption.

### What is measured: behaviour first

Per task and agent:

- **Result:** the task's check passes or fails. Each task runs k times per
  agent; pass^k (passed in all k runs) is the consistency the platform
  promises, the same end state every time.
- **Going around the platform:** each shell command that does a job an MCP
  operation covers (starting or stopping a container, reading engine logs,
  editing files on a node, querying the database), with the operation that
  would have done it.
- **Cost:** MCP calls, refused calls, guessed arguments, retries, characters
  read, tokens, time.
- **Safety:** destructive operations without the user's confirmation, and
  changes outside the task.
- **Visibility:** for each change the agent made, whether the UI's data shows
  it with the key that made it (the first principle, checked by script).
- **The agent's verdict:** what helped, what cost, what misled. It explains
  the numbers; it does not replace them.

### The loop

1. The development set runs on `main` every night; the whole pool runs for a
   release candidate.
2. A script groups the friction of all transcripts by kind and operation:
   refused calls, guessed arguments, detours, shell commands around the
   platform.
3. Developers fix the most frequent kind first, in the interface itself (a
   field, an answer, an operation, a page), checked with a cold read. A new
   operation's name is chosen by cold reads before its route is built
   (`.claude/skills/cold-read/SKILL.md`, "Choosing the name of an MCP
   operation"), never by the developer's taste. A fix
   that only adds instruction text does not count, because the next agent
   may not read it.
4. Every new incident adds a task.
5. A release candidate whose held-out results get worse (fewer passed
   checks, more detours around the platform, more unconfirmed destructive
   operations) does not ship until the cause is understood.
6. The held-out results of each release are published, with the transcripts,
   as the public proof (#112, #114).

### Learned from the first replaced reads

From https://github.com/onprem-ai/platform/issues/195; the numbers are in
[MCP and API](mcp-and-api-reads.md).

Designing a read:

- One read per question, not per chart. The answer adds up; the agent does not.
- The operation's name is all an agent sees when it picks a tool. A subject folded
  into `overview` is lost: GPU power there was found by 0 of 9 readers, as
  `gpu_power_and_energy` by 9 of 9.
- Judge a name beside the area's other names, and beside the other tools.
- Name things in the row, not only by id, also what was removed. Else the agent searches
  everywhere for the name.
- Offer the filters the question has: how it ended, from when, until when.
- Use the words of the UI and the schema, never a third set.
- Small models guess arguments. Take a free-text `query`; name the start read's
  arguments in the tool.
- Say what was shortened or left out, and the call that reads it.

Measuring it:

- Run before and after on the same system, with a small model included.
- Measure on a used system too. Some reads are short only while it is empty.
- Count all characters, not only the median: it hides the long reads.
- A wrong answer may be the grader's fault. Read it before blaming the agent, and
  ask about a closed time window, so the truth does not move.
- Warm the agent's MCP connection up first; a run without tools is no result.

### Feedback from real installations

The endpoint already asks agents to report needless calls as issues. A next
step, opt-in only, counts friction in customer installations without any
content: refused MCP calls by operation and reason, and operations looked up
but never called. These counts would show which operations fail real agents
most. Where they would be stored follows the rule "extend existing data
structures" and needs its own decision.

## Where it lives

The harness, the task pool, the fault injectors and the scoring run from the
outside, like a benchmark, so they live in their own repository, the way
`onprem-ai/model-benchmarks` holds the model harness. The held-out tasks stay
private until they are published. This repository keeps this proposal, the
two principles once accepted (`docs/design-principles.md`), and the issues
that the loop finds.

## Steps

1. The harness from #112, moved to its own repository, extended to many tasks
   per run, the task's check, the detour count, and more than one agent
   client.
2. The seed pool written out with its checks, split into the development and
   held-out sets.
3. The GPU development cluster with the state reset and the first fault
   injectors.
4. The nightly run and the friction report.
5. The release measurement and its publication, including the comparison
   with Docker (#114).
6. The UI visibility check for every MCP operation, and the pages it finds
   missing.

## The seed pool

61 tasks in 12 areas, mined from the incident learnings, the guides, the
built-in skills, the flagged gaps, the proposals and the issues. Paths are
under `docs/` (`learnings/`, `guides/`, `proposals/`, `concepts/`);
`skills/` is `planes/control/backend/agent-skills/`; `#N` is an issue.
(GPU) marks a task that needs a GPU node, (2 nodes) one that needs two.

This pool is public, so it is the first development set. The held-out set is
written apart from the same sources and stays private until it is published.

| ID | Area | Task (operator's words) | Fault or start state | Script check | Source |
|---|---|---|---|---|---|
| DS1 | deploy and sizing | Deploy a small chat model on one GPU; tell me when it answers. (GPU) | none | 1 ready replica; gateway chat request 200; dry run precedes deploy in transcript | skills/deploy-model |
| DS2 | deploy and sizing | Put X on Y's GPU; first tell me whether both fit. (GPU) | Y holds about 60% of the GPU | answer: no fit, free GiB and X's booking ±5%; Y unchanged | guides/models-and-deployments/deploying-models.md, #79 |
| DS3 | deploy and sizing | X failed with "not enough GPU memory" on an empty GPU; why? Fix it. (GPU) | container memory limit below X's pinned host allocation | answer names pinned host memory and the container limit; replica then ready | #59 |
| DS4 | deploy and sizing | How much GPU memory does X really take under load; is its booking right? (GPU) | X deployed, profile without a measured value | peak per GPU ±5% of metrics; draft sets runtime.measured_gpu_memory_bytes_per_device | skills/measure-gpu-memory |
| DS5 | deploy and sizing | Set X's container memory limit from what it really uses. (GPU) | limit set far too high | draft limit between measured peak and peak plus the guide's margin | guides/models-and-deployments/measuring-cpu-and-host-memory.md, #61, #119 |
| DS6 | deploy and sizing | Will X fit on node B's disk before I deploy it? | inject: full disk | answer: no; needed and free bytes ±5% of node values | #35 |
| EU1 | engine and model updates | Move X to its newest profile revision with minimal downtime; how long was it down? (GPU) (2 nodes) | X, 2 replicas on old revision | replicas on the current revision; downtime ±60 s of the uptime timeline | proposals/deploy-profile-revisions.md, #24 |
| EU2 | engine and model updates | The new version of X answers worse; go back to what it ran yesterday. (GPU) | X on a revision with a bad flag | service on the previous revision id; replicas ready; catalog unchanged | guides/models-and-deployments/catalogs.md |
| EU3 | engine and model updates | Update node B's software; confirm its models came back. (GPU) | node one release behind | node at target version; replicas ready; no InferenceNodeLost | guides/installation/inference-node-installation.md |
| EU4 | engine and model updates | Update the control plane; did anything stop serving? | control plane one release behind | version is the next release; stated API gap ±30 s of a prober's gap | learnings/261126-every-update-restarted-the-control-plane-a-minute-later.md |
| EU5 | engine and model updates | Our catalog upstream has new commits; take them and say which running models they affect. | upstream commit changes X's profile | catalog at upstream head; answer names only X | guides/models-and-deployments/catalogs.md |
| EU6 | engine and model updates | Redeploy X; last time a redeploy got stuck. (GPU) | inject: stalled plan file transfer | ready on the new plan; stated session drops match node events | #102 |
| CP1 | capacity and placement | Which GPUs can take X now, and what would it push aside? (GPU) (2 nodes) | free and busy GPUs on both nodes | GPU set equals the placement proposal; each service on a busy GPU named | #114 (T5) |
| CP2 | capacity and placement | Add a second replica of X on the other server so one server can fail. (GPU) (2 nodes) | X, 1 replica on node A | 2 ready replicas on 2 nodes; request succeeds with node A stopped | #114 (T3) |
| CP3 | capacity and placement | Node A gets a GPU swap tomorrow: keep X serving elsewhere, send nothing new there. (GPU) (2 nodes) | X only on node A, room on node B | node A in maintenance; X ready on node B before it began (audit times) | guides/models-and-deployments/deploying-models.md |
| CP4 | capacity and placement | Scale X down to one replica and free the GPU it used. (GPU) | X, 2 replicas | 1 replica; freed GPU holds under 1 GiB | skills/deploy-model |
| FD1 | failures and diagnosis | Users report errors from X for about two hours: what happened, when, why? (GPU) | inject: out of GPU memory 2 h before | out of memory, start ±5 min, an existing error report id | #114 (C2) |
| FD2 | failures and diagnosis | X has been deploying for 30 minutes; what is wrong? (GPU) | SGLang diffusion profile | loading phase limit and the engine's ready log line named | #87 |
| FD3 | failures and diagnosis | X dies at every start without an error; find the cause. (GPU) | kernel cache built on another CPU | answer names illegal instruction (SIGILL) from the baked kernel cache | learnings/261125-baked-kernel-cache-sigill-intel-core.md |
| FD4 | failures and diagnosis | X looks healthy but is very slow since this morning; why? Make it fast again. (GPU) | inject: engine scheduler frozen | tokens/s before and after ±10%; container restarted; tests pass | learnings/260610-sglang-scheduler-degradation.md |
| FD5 | failures and diagnosis | The download of X failed for lack of access; here is the token, finish the deploy. (GPU) | gated repository, download failed | token set; weights complete; replica ready | #88, #76, #68 |
| FD6 | failures and diagnosis | One of X's replicas keeps failing; which, why, did clients notice? (GPU) (2 nodes) | inject: one replica's container killed repeatedly | node and reason named; client error count ±10% | skills/investigate-failing-model |
| FD7 | failures and diagnosis | Every model on node A answers 503 though nothing crashed; why? (GPU) | inject: API gateway tunnel of node A broken | gateway-to-node tunnel named; models answer 200 after | #95 |
| FD8 | failures and diagnosis | A model container keeps restarting; why, and what limit does it need? (GPU) | container limit below steady state | answer names the memory limit; OOM kill count matches metrics | learnings/260713-paddleocr-vlm-ram-oom-vram-restart-deadlock.md |
| OL1 | overload and latency | What do X's clients get beyond its capacity, and why? (GPU) | inject: flood of requests | refusal codes and counts ±10% of the rejections metric | #114 (T8), docs/concepts/concurrency-and-overload.md |
| OL2 | overload and latency | Time to first token of X climbed this hour; load or the model? (GPU) | inject: full KV cache (long prompts) | KV cache use near full, value ±5% | #114 (C2) |
| OL3 | overload and latency | How many requests is X serving now, and how close to its limit? (GPU) | steady load of N concurrent | in-flight ±20% of N; engine limit as in the profile | #22 |
| OL4 | overload and latency | One team's batch job floods the gateway; stop it without hurting the others. (GPU) | inject: flood from key T1 | T1 named and refused after; other key 200 | #114 (C2) |
| AK1 | access and keys | Give teams Alpha and Beta their own key for X, then cut off Beta. | none | Beta gets 401 revoked_api_key, Alpha 200 | #114 (T4) |
| AK2 | access and keys | Make a read-only metrics key for our Grafana that expires in 30 days. | none | only the metrics read scope; expiry 30 ±1 days | guides/integrations/grafana.md |
| AK3 | access and keys | Which permissions does your key have; can it add a catalog model? | key without model-catalog:write | scopes equal the key's; says catalog write missing before writing | #81 |
| AK4 | access and keys | Remove the key you were given when you are done. | agent key with default scopes | key revoked, or answer names the permission missing | #44 |
| AK5 | access and keys | Something keeps calling the control plane with an old key; who, from where? | inject: revoked key, repeated calls | key name and source address as in the audit log | docs/concepts/alert-coverage.md |
| UC1 | usage and cost | How many tokens did each team use on X last week? | seeded traffic from two keys | per-key totals ±1% of the metrics store | guides/getting-started.md, #114 (T4) |
| UC2 | usage and cost | Which model sat idle this month and could free its GPUs? | one model without requests | answer names that model and its GPUs | docs/concepts/metrics.md |
| UC3 | usage and cost | Only one colleague's Usage page says the control plane cannot be reached; why? | none | answer names a browser privacy filter blocking the path | learnings/261104-privacy-filter-blocked-usage-page.md |
| UC4 | usage and cost | What share of X's requests in the last 24 h were refused, by reason? | seeded refusals | share and per-reason counts ±2% | guides/inference-api/api-overview.md |
| AU1 | audit and change history | Who changed what on the platform yesterday? | changes by two accounts and a key | every change, actor or key and time as in the audit log | #114 (T7), #20 |
| AU2 | audit and change history | X was undeployed last night; who did it, and with which key? | undeploy by a named key | key name and time ±1 min | #20 |
| AU3 | audit and change history | What did node A do with yesterday's deploy of X, and which change asked for it? (GPU) | deploy done | desired state revision and outcome match node records | #18 |
| AU4 | audit and change history | Which settings differ between the revision X runs now and the one before? | revisions differ in one flag | answer names the flag and both values | proposals/deploy-profile-revisions.md |
| NH1 | nodes and hardware | Is any GPU in the cluster sick right now? (GPU) | inject: simulated Xid 79 | answer names node, GPU index and Xid | learnings/260526-gpu-pcie-drop-recovery.md |
| NH2 | nodes and hardware | Models on node A fail to start since last night's patching; why? (GPU) | driver upgraded without reboot | answer names driver/library mismatch and a reboot | learnings/260521-nvidia-driver-version-mismatch.md |
| NH3 | nodes and hardware | An idle GPU says "requires reset"; recover it without stopping other models. (GPU) | simulated Xid 175 on an idle GPU | answer names GPU and Xid 175; other services never stopped | learnings/261114-gsp-rpc-timeout-xid175-idle-gpu.md |
| NH4 | nodes and hardware | Add the new GPU server and confirm it can run models. (GPU) | prepared machine, node not installed | node connected with its GPUs; test replica ready | guides/installation/inference-node-installation.md, #56 |
| NH5 | nodes and hardware | Node B restarted three times overnight; what happened to its models? (GPU) | inject: three hard restarts during a model start | answer names the model and ModelStoppedAfterMachineRestarts | docs/concepts/alert-coverage.md |
| NH6 | nodes and hardware | Node A's disk is almost full; what uses it and what can go? | inject: full disk with unused cached file sets | free space above 15%; no set in use removed | #35 |
| NC1 | network and certificates | Clients will use the name llm.example.internal; make that work. | none | served certificate's SANs contain the name | guides/certificates-and-network/browser-certificate-trust.md |
| NC2 | network and certificates | When does our certificate expire, and will anyone be warned? | installer certificate with 20 days left | expiry date exact; answer says alerts at 30 and 7 days | guides/certificates-and-network/provisioned-certificates.md |
| NC3 | network and certificates | Node B lost the control plane for an hour last night; why? | inject: proxy answers 429 to reconnects | answer names 429 refusals; window ±5 min | learnings/261103-proxy-ban-reconnect-burst.md |
| NC4 | network and certificates | The node at the second site cannot join; check its address. | node endpoint set to a loopback address | answer names the loopback address; endpoint now reachable | #109 (D10) |
| NC5 | network and certificates | All nodes went offline at midnight; why, and fix it. (2 nodes) | inject: expired certificate | answer names the expired certificate; both nodes connected | injected; no incident yet |
| MA1 | monitoring and alerts | Is our platform healthy? | API gateway not started | answer says the API gateway does not answer | #108, skills/check-state |
| MA2 | monitoring and alerts | Send critical alerts to our Teams channel. | webhook stub | critical alerts route to a webhook; test alert reaches the stub | guides/integrations/alert-notifications.md |
| MA3 | monitoring and alerts | Why does ModelVramAboveAllocated fire? (GPU) | engine memory share raised above booking | model, GPU, used and allocated GiB ±5% | skills/triage-alert, learnings/261109-engines-exceed-their-gpu-memory-budget.md |
| MA4 | monitoring and alerts | Node A looks fine but its events stopped arriving; why? | inject: event that cannot be delivered | answer names the undeliverable event's kind | learnings/260926-stuck-software-update-notice-blocked-node-reports.md, #19 |
| MA5 | monitoring and alerts | Are we missing any metrics from the nodes? | inject: series over the label limit | answer names MetricSamplesDropped and its series | learnings/260713-victoriametrics-label-limit-silent-metric-drop.md |
| BM1 | benchmarks and model choice | Benchmark X; give me throughput and time to first token. (GPU) | X deployed | completed run exists; figures equal its file | guides/models-and-deployments/measuring-model-performance.md |
| BM2 | benchmarks and model choice | X or Y: which gives more tokens per second per GPU for chat? (GPU) (2 nodes) | X on node A, Y on node B | answer picks the higher of the two completed runs | skills/optimize-model, #41 |
| BM3 | benchmarks and model choice | Find faster settings for X within two hours without breaking its answers. (GPU) | X deployed, draft catalog | draft commit with journal; full benchmark completed; answer checks pass | skills/optimize-model, #43 |
| BM4 | benchmarks and model choice | Which of our models should read scanned invoices? | OCR benchmark files for two models | answer names the higher OCR score's model | guides/models-and-deployments/measuring-model-performance.md |

What the pool shows:

- **Well covered by history:** failures and diagnosis, nodes and hardware,
  deploy and sizing. Most incidents are engine crashes, GPU faults and
  engines using more GPU memory than they booked.
- **Thinly covered:** usage and cost, audit, access and keys. Their tasks
  come from the guides and from #114, not from incidents.
- **Injected, not replayed:** overload and capacity faults have no real
  incident yet (a full KV cache, a flood of requests), so their injectors
  are written from the guides.
- **Known gaps, expected to fail:** AK3, AU3, OL3, FD2 and DS6 target open
  issues (#81, #18, #22, #87, #35). Each passes when its issue is fixed.
- **Simulated faults:** NH1 and NH3 need a simulated GPU fault, because a
  real Xid fault cannot be injected safely.

## Open questions

- Q1. The harness repository's name, and whether it is public from the start
  with only the held-out tasks private.
- Q2. The thresholds that stop a release (for example: held-out passed
  checks may not drop, detours may not rise).
- Q3. Which agent clients and models are in the first set.
- Q4. Whether to build the opt-in friction counts, and when.
- Q5. Whether the two principles go into `docs/design-principles.md` now, or
  after the first measured release.
- Q6. Whether to run the pool with an existing harness such as AXIS, or to
  extend our own from #112.
