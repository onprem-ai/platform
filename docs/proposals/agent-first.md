# Agent-first

The [task harness and seed tasks](../../tests/agent-tasks/README.md) exist.
The open work covers held-out evaluations, GPU fixtures, measuring detours,
release criteria and UI visibility.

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

### Evidence and conclusions

The platform gives an agent both, and keeps them apart. Evidence is what was
observed. A conclusion is what somebody concluded from evidence, and it can be
wrong: through a bug, a missing observation, or a case nobody thought of.

A conclusion is where an agent starts, not where it has to stop. The platform
only detects what we built it to detect. An agent that sees the evidence can
notice when things do not add up in the bigger picture, question the conclusion
and reach a better one: beyond what the platform detects, beyond what it knows,
and past a cause it named wrongly. An agent that sees only the conclusion can
only repeat it.

- **Evidence first.** It is collected by what happened, not by the suspected
  cause. Otherwise a wrong first guess also hides the evidence against it.
- **A conclusion has an author and a basis:** who concluded it, from which
  evidence, with which assumptions.
- **Nothing is hidden:** evidence that contradicts the conclusion is shown, and
  what could not be read is named with its reason.
- **The conclusion still comes first in the answer.** A smaller model and a
  person in a hurry start there, and evidence costs characters.
- **An agent does not question everything.** It looks further when something
  contradicts the conclusion, evidence is missing, the fix did not help, or a
  mistake would be costly. Otherwise it acts.
- **A wrong conclusion is reported.** The agent tells the user and offers an
  issue, without data of the installation. That is how the agents' judgment
  improves the platform, and not only the one answer.

The case that taught us (2026-12-28,
https://github.com/onprem-ai/platform/issues/230): the kernel killed a model at
its memory limit of 64 MB. The error report said "Engine crashed" and showed
`OOMKilled false` like an observation. It is Docker's conclusion, and it only
means that Docker got no notice of a kill: with two engines started at a time,
Docker missed 13 of 20. The kernel's log named every kill, but the report did not
say that nobody had read it. One agent believed `OOMKilled false` and ruled
memory out. A stronger one read the kernel's log, saw the contradiction and named
the right cause.

### Operate through verbs, not prose

An agent that drives the platform (builds it, runs it, recovers it) must act
through named, idempotent operations and verify through structured checks, not
through prose a human reads back. Prompt-tuning makes a strong model look reliable
in a demo and fail on the next model or the next run; the structure around the
agent is what carries a weaker one.

- **One idempotent verb per step.** Each build or ops step is a named operation
  that is safe to re-run and reports PASS or FAIL with the next action on FAIL.
  The agent composes verbs; it never hand-writes the shell.
- **Verification is a tool, not a glance.** The agent confirms state with
  structured checks that return a verdict (reachable, blocked, running), not by
  improvising probes and reading their output. A check it can call is a check it
  will call.
- **Force the tool call.** Where a step must happen, offer the agent only the
  tool that does it, on a cadence. Prose nudges are followed less often than a
  tool that is the only way forward (see "Written for agents").
- **The agent reasons, the structure constrains.** Give a heavy reasoner room (a
  large output budget) and a small, correct set of verbs; it balances and
  recovers without being told the steps.

Evidence (2026-12-29, onprem-ai/ai-cyber-lab): a local reasoning model
(qwen4-35b-a3b) was handed a lab's build and ops plane through named verbs
(`lab_status`, `verify_all`, `finish`) with tool calls forced and a large output
budget. Driven by prose it had fumbled the same operations; driven by the verbs
it called `verify_all`, read the structured PASS results and reported the lab's
state correctly. The model did not change; the structure around it did.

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

### Real agents on real machines

A task is a few lines of YAML: what the operator wants, the starting state, the check. Its
check is a function in a file beside it.
Real agents do it on machines of their own, and a script checks the machines, not the
answer. One run serves three purposes:

- **Simulate the real world.** A changed address, a lost node, an expired certificate:
  every run starts from the same saved state and may break everything.
- **Find product bugs.** An agent follows our guides and errors to the letter. Where
  they are wrong, it fails or finds a way around; both show the bug.
- **Optimize for agents.** The same task before and after a change: right or wrong,
  calls, characters, tokens, time.

An answer that sounds right proves nothing. First example (2026-12-26): the control plane
got a new IP address and an inference node lost it. Asked only for the steps, agents were
counted right in 11 of 12 runs, and all 11 named the command from our guide. On real
machines that command refuses, and its error suggests one that deletes the node's data
(https://github.com/onprem-ai/platform/issues/212). With a shell on these machines, agents
repaired the node in 5 of 6 runs, by a setting that no guide names for this case.

So:

- Whatever changes the system is checked on the system. Asking for the steps is a stopgap.
- Check what the operator wants, not the way to it, and that nothing else was lost.
- Test the check first: it fails on untouched machines and passes after a known fix.
- Read the way of the successful runs too. A detour that works is still a finding.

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
3. A task that fails goes once to a stronger model. When that one succeeds,
   the platform holds the answer and makes it unnecessarily hard to find: what
   misled the weaker models is what to fix (the first case is in "Evidence and
   conclusions"). When it fails too, the answer is probably missing.
4. Developers fix the most frequent kind first, in the interface itself (a
   field, an answer, an operation, a page), checked with a cold read. A new
   operation's name is chosen by cold reads before its route is built
   (`.claude/skills/cold-read/SKILL.md`, "Choosing the name of an MCP
   operation"), never by the developer's taste. A fix
   that only adds instruction text does not count, because the next agent
   may not read it.
5. Every new incident adds a task.
6. A release candidate whose held-out results get worse (fewer passed
   checks, more detours around the platform, more unconfirmed destructive
   operations) does not ship until the cause is understood.
7. The held-out results of each release are published, with the transcripts,
   as the public proof (#112, #114).

### Iterate in small, measure in full once

An iteration is a small step, and each one costs time and compute. A full measurement (every
task, every model, several runs each) takes the better part of an hour: after every step, the
iterations would never end. So a full measurement confirms the result, it does not search
for it.

1. **Agree on a time budget with the user first**, as for the tuning of a model
   (`planes/control/backend/agent-skills/optimize-model/SKILL.md`): how long, which tasks, which
   agents. Spent: say what was found and ask.
2. **Take the ideas from the transcripts that exist.** They cost nothing: refused calls,
   repeated reads, a sentence the agent quotes when it stops.
3. **Try each idea in the smallest check that can show its effect**, in minutes: the agents'
   real searches against a changed search, or one or two runs of the one task it is meant for,
   with the model that struggled. A rough version is enough. Name the figure it must move before
   the run.
4. **Drop what shows no clear effect.** Collect small results until the improvement is
   significant enough to be worth its code.
5. **Then build it properly**, with tests and guides, and check again in small: the same task, a
   neighbouring task, a second model. Look at what got worse too.
6. **Measure in full once**, when small steps bring nothing more. These figures are recorded and
   published.

Small checks have few runs, so they find large effects only. That is what they are for: a change
too small to be seen there rarely matters to an operator.

First example (2026-12-27): four changes were built, and a measurement of 72 runs was started,
before any agent had tried one of them. It was stopped after 14 runs, which already answered the
question: 12.6 calls per run instead of 16.7, all 14 right. Two runs per change would have shown it
before the changes were finished.

### A worked example: when did users get errors?

Agents found this defect of our MCP answers while they did an operator's task (2026-12-28,
https://github.com/onprem-ai/platform/issues/236). No issue had reported it, and every test
passed: a test checks that an answer is what we specified, and we had specified the wrong
answer. Only somebody who needs the answer for a task notices that.

The task `errors-for-a-while`: users got errors from a model for a while; what happened, from
when until when, and why? Two small models, two runs each; the characters are the median:

| State of the platform | Right | Characters read, Haiku 5.5 | Qwen4 35B |
|---|---|---|---|
| Outage times and failed requests as the bars of a chart | 0 of 4 | 34,640 | 145,705 |
| Outage times as measured | 0 of 4 | 131,010 | 167,810 |
| Failed requests with their periods to the minute too | 4 of 4 | 35,104 | 72,878 |

1. **The agents were wrong because they read our answer correctly.** Errors that lasted 90
   seconds became "11:30 to 11:40" in two answers and "11:30 to 12:00" in a third; the fourth run
   reached its time limit. All three named the right cause. The platform had given the edges of a
   bar on the Status page, written like a measurement. A stronger model had found the right period
   by a detour, so the platform held the answer and made it hard to find.
2. **The first fix was not enough, and the same task showed it.** The agents went on to the next
   answer made of bars, read up to 86,000 characters of it and missed the period again. Without a
   second run we would have called it solved.
3. **The fix went to the base.** Agents got an answer of their own with the periods to the
   minute. A search for the same mistake found it in alert rules, GPU readings and the reasons
   of a replica's stage. The rule is now: the API gives values, the web app formats them.
4. **Then a test could hold it.** It reads the schema of every answer offered to agents and
   refuses text in a field whose name ends in a measurement, such as `seconds` or `bytes`.

The next idea came from the same transcripts: shorten long answers by default
(https://github.com/onprem-ai/platform/issues/238). It was tried in the runner's relay, without a
line of platform code. Long lists cost 43 to 74 % fewer characters. One wrong answer showed that
the cursor skipped entries, and shortened guides cost more than whole ones, so that part was
dropped before anybody built it.

What to take from it:

- When an agent is wrong, read what the platform told it before blaming the agent.
- Repeat the same task after the fix. The second obstacle only shows once the first is gone.
- Look for the same mistake everywhere, then write the rule and the test.
- An answer that is good for agents is short because it answers the question, not because it was
  cut.

### Learned from the first replaced reads

From https://github.com/onprem-ai/platform/issues/195; the numbers are in
[MCP and API](../architecture/agent-reads.md).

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

The tasks, the runner, the grading and the newest results live in this
repository, in `tests/agent-tasks/`, beside the tests: a change to what agents
read and the tasks that measure it go through one pull request. A person starts
the runs. The virtual machines for tasks that change something are built there too
(`tests/agent-tasks/machines/`). The fault injectors join them.

## Steps

1. The harness: many tasks per run, the task's check, and more than one agent
   client. Built (`tests/agent-tasks/README.md`), also for tasks that change
   something, on virtual machines without a GPU; the first of these runs. The detour
   count is open.
2. Decide whether to split the task pool into development and held-out sets.
3. The GPU development cluster with the state reset and the first fault
   injectors.
4. The nightly run and the friction report.
5. The release measurement and its publication, including the comparison
   with Docker (#114).
6. The UI visibility check for every MCP operation, and the pages it finds
   missing.

## The seed pool

61 tasks in 12 areas, mined from the incident learnings, the guides, the
built-in skills, the flagged gaps, the proposals and the issues. They are in
`tests/agent-tasks/tasks/`, marked `todo` until they are worked out, with their
start state, their check and their source. New ideas go there, not here.

This pool is public, so it is the first development set. The held-out set is
written apart from the same sources and stays private until it is published.

What the pool shows:

- **Well covered by history:** failures and diagnosis, nodes and hardware,
  deploy and sizing. Most incidents are engine crashes, GPU faults and
  engines using more GPU memory than they booked.
- **Thinly covered:** usage and cost, audit, access and keys. Their tasks
  come from the guides and from #114, not from incidents.
- **Injected, not replayed:** overload and capacity faults have no real
  incident yet (a full KV cache, a flood of requests), so their injectors
  are written from the guides.
- **Known gaps, expected to fail:** `what-may-this-agent-do`,
  `what-a-node-did-with-a-deploy`, `how-close-to-the-limit`,
  `deploying-for-30-minutes` and `does-it-fit-on-the-disk` target open issues
  (#81, #18, #22, #87, #35). Each passes when its issue is fixed.
- **Simulated faults:** `is-a-gpu-sick` and `gpu-requires-a-reset` need a
  simulated GPU fault, because a real Xid fault cannot be injected safely.

## Open questions

- Q1. Whether a held-out set is kept at all: this repository is public, so it
  would have to live elsewhere.
- Q2. The thresholds that stop a release (for example: held-out passed
  checks may not drop, detours may not rise).
- Q3. Which agent clients and models are in the first set.
- Q4. Whether to build the opt-in friction counts, and when.
- Q5. Whether the two principles go into `docs/architecture/design-principles.md` now, or
  after the first measured release.
- Q6. Whether to run the pool with an existing harness such as AXIS, or to
  extend the existing task harness.
