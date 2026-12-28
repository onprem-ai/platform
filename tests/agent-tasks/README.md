# Agent tasks

What an agent must be able to find out on a running platform, in an operator's words. Real
agents do the tasks with the MCP endpoint and nothing else; a script compares their answers
with the platform's own facts. Tasks on machines of their own (below) add a shell, and the
script checks the machines. A test says what the code must do. A task says whether an
agent gets there, and what it costs: calls, characters read, tokens, seconds.

[`results.md`](results.md) shows which tasks the platform was optimized for, what that
brought, and which come next.

## Where what is

```
tasks/<group>.yaml      what an operator wants, where it comes from, what was optimized for it
tasks/<group>.py        the checks of these tasks: what a right answer or a right system is
results.jsonl           every recorded measurement
results.md              the overview, written from both
runner/                 starts the agents, records their calls, grades, writes the overview
machines/               builds the virtual machines
```

**A group is the part of the platform that a task is about**, such as `network` or `usage`:
never its kind, its state or how it is tested, which are fields of the task. A task that fits
two groups goes where the operator would look first. Moving it to another group keeps its
results: they belong to its `id`, so never change that.

A result compares only with results of the same question and the same check. Both are recorded
with it, as a short code: new words in the question, or new code in the check or in what builds
its machines, start a new history. Comments and layout do not count. When a change to a check
changed nothing about what is right, `runner/run.py --keep-results TASK` keeps the results.

## When to run them

A person starts them; CI never does. Run them:

- before and after a change to what agents read: an operation, its name, its description, a
  skill, an error;
- before a release;
- with one agent, for a task you add.

Agents vary. Two runs per task show a direction, not a figure. Compare two versions on the
same machine, with the same `--day`, and include a small model: it shows unclear names and
missing filters first.

## Run

Needs [uv](https://docs.astral.sh/uv/), the agents' programs (`claude` and
`codex`, signed in; `opencode`), and a platform with some activity: the development stack (`./dev/run-dev.sh`)
after a few deploys will do. A task that finds nothing to ask about is skipped.

```bash
# From the repository's root:
tests/agent-tasks/runner/run.py --list

# Each question with its facts, no agent started:
tests/agent-tasks/runner/run.py --dry-run --api-key-file KEY --ca-file ROOT.pem

tests/agent-tasks/runner/run.py --api-key-file KEY --ca-file ROOT.pem \
  --agent claude:claude-haiku-5-5 --agent codex:gpt-6-luna \
  --agent opencode:MODEL --gateway-key-file GATEWAY_KEY \
  --task failed-replicas-of-a-day --runs 2
```

- `--kind explore` runs one kind of task (see `kind` below).
- `--group failures` runs one group: the tasks of one file under `tasks/`. `--task` runs one
  task. Both can be repeated and combined, and so can `--agent`. Without a
  group or a task, all tasks run. `--runs` is 2 unless you say otherwise.
- `--day 2026-01-31` sets the UTC day that `{day}` stands for. Without it, each task takes the
  newest of the last 14 full days that has something to ask about.
- `KEY` is a file with a control plane API key; the development stack writes one to
  `.dev-runtime/tmp/control-plane-api-key`, and its root certificate to
  `.dev-runtime/tmp/control-plane-root.pem`.
- `opencode:MODEL` uses a model this platform serves, with an API gateway key.
- For a platform on another machine, add `--control-plane` and `--inference-api`.
- `--record` adds the results to `results.jsonl` and writes `results.md` from it. `--commit`
  names the platform's commit with them. Without `--record` nothing in the repository
  changes.

**It costs tokens.** One run of one task usually takes 5 to 40 seconds and 20,000 to 300,000
tokens. A small model that loses its way takes more.

**It changes no setting and no model.** The agents reach the platform through a relay on your machine
(`runner/relay.py`), which adds the keys, records each call and refuses every tool that changes
something, except what a task names in `allowed_changes`. A model asked through `opencode` does count as usage of the gateway key. The full
answers and calls go to `runs/`, which git ignores: they hold the names of your machines and
of your keys, not the keys.

## Tasks on machines of their own

A task of kind `act` with `machines` runs on virtual machines: a control plane and an inference
node, one set for each run. The agent gets the MCP endpoint of that control plane and a tool
`shell` that runs commands on these two machines, and may change everything there. A script then
checks the machines, not the answer. Every run starts from the same saved state, and the set is
removed after it.

The host is a Linux machine with Docker and `/dev/kvm`; nothing is installed on it. A set takes
9 GiB of memory, and up to 4 sets run at the same time. Once, and again for a new release:

```bash
scp -r tests/agent-tasks/machines me@host:agent-task-vms
ssh me@host bash agent-task-vms/machines.sh build
```

They run the newest release, not this checkout. To measure a change before it is released, copy
the folder a second time and give `build` the source tree of the change on that host: `bash
agent-task-branch/machines.sh build platform`. The run then takes `--machines-folder
agent-task-branch --machines-build <branch or commit>`, so the results say what they measured.

Then add `--machines-host 'ssh me@host'` to the run. The machines have no GPU. In the state
`models` a small language model runs on the CPU: enough to deploy, move, break and remove models,
not to measure one. In the state `overbooked` three such models need more RAM than the server has.
In the state `does-not-start` two of them fail with the same reason in their log, which is right for
one and wrong for the other: the pair of tasks shows whether an agent checks what it is told.
`bash agent-task-vms/machines.sh build-models <state>` makes one of these states alone again.

`machines/machines.sh` lists the states. To add a task: give it `machines: <state>` and
`check: <function>`, and write the function in `tasks/<group>.py`: it answers what is wrong with the
machines, and nothing when the task is done. Check what the operator wants, not the way to it,
and that nothing else was lost.

When the operator also wants to know something, add `facts`: they are read from the control plane on
these machines before the agent starts, and the answer has to hold them. A task with `facts` and no
`check` only asks: its agent gets no shell and may change nothing.

## Optimize a task

1. Take one from the top of "Optimize next" in `results.md`.
2. Measure it as it is, with `--record`. A task without a measurement from before the change
   can never show what the change brought.
3. Read the answers and calls in `runs/`: which calls were refused, repeated or not needed?
4. Change the platform: a read, a name, a description, a skill, a guide. Try each idea in small
   first, one or two runs of this task without `--record`, before you build it properly
   ([Iterate in small, measure in full once](../../docs/proposals/agent-first.md#iterate-in-small-measure-in-full-once)).
5. When small steps bring nothing more, measure again with `--record`, the same agents and the
   same `--day`.
6. Add the change to the task's `optimized` list and run `runner/run.py --write-page`.

`results.jsonl` keeps every recorded measurement: add lines, never change the figures of an old
one, also when a change made things worse. When a person has judged the answers "to read", move
them to `right` in its line, or leave them out of both.

## Verdicts

| Verdict | Meaning |
|---|---|
| `right` | The answer holds every fact. |
| `wrong` | A fact is missing or differs, or no answer came in time (the task's `time_limit`). Read the answer before you blame the agent: the check may be too strict. |
| `read` | It holds every fact and names something more. That is wrong when it is offered as an answer, and right when it says "not this one, because". A person decides; `results.md` counts it apart. |
| `no tools`, `no answer` | The agent's program failed or got stuck. Not counted in `results.md`. |
| `not runnable here` | This platform holds nothing to ask about, such as a failed replica. No agent starts. |

## A task

One entry in `tasks/<group>.yaml`:

```yaml
- id: failed-replicas-of-a-day
  kind: explore
  question: Which model replicas failed on {day} (UTC), how many were there, and why?
  source: https://github.com/onprem-ai/platform/issues/195
  facts: failed_replicas_of_a_day
```

- `kind`: `act`, `explore` or `explain`. When the operator wants something changed, it is `act`.
  Otherwise ask: would the right answer differ on another installation? Yes: `explore`, and the
  live platform decides what is right. No: `explain`, and the documentation does.
- `steps_only` (optional, for `act`): `true` when the agent only names the steps and its answer
  is checked for them. An `act` task proves something only when the system is checked after the
  agent changed it.
- `machines`, with `check` (what the agent changed), `facts` (what it answers) or both: see "Tasks on machines of their own".
- `time_limit` (optional): the seconds one run may take, 300 when it is not given. When the
  platform itself takes minutes to finish the change, add them: an agent that waits and checks
  the end is not slow.
- `question`: what an operator would ask. Never name a tool, an operation or where to look.
- `source`: where it comes from: the URL of an issue, a file of this repository (such as a
  learning, a guide or a proposal), a scenario test as `<file>#<scenario>`, or `a user`; several
  are separated by a comma and a space. This repository is public: no names of customers, users or machines.
- `facts`: the function in `tasks/<group>.py`, named like the task, that reads the right answer from the platform when the
  task runs. So a task runs on any platform that has something to ask about. It reads the
  full answers of the REST API (`/api/v1/`), not the shorter reads that the MCP tools give
  agents, whose mistakes it would repeat. It returns `Asked(facts, values)`: the facts, of the
  types in `runner/grading.py` (`Names`, `Number`, `Text`), and the values for the question's `{...}`.
  The runner fills in `{day}`. It raises `NotRunnable` when there is nothing to ask about, or
  no single answer, such as a tie.
- `allowed_changes` (optional): the changes the agent may really make, each as
  `<tool> <operation>`. Only what does no harm on any platform and needs no cleaning up, such as
  a join token. All other changes stay refused.
- `optimized` (optional): the changes of the platform made so that agents do this task better,
  each with `date`, `change` (the pull request) and `what`. Without it the task counts as not
  optimized yet.
- `later` (optional): what is missing before the task can run: a ticket's URL, a guide, a part
  of the runner. Such a task is listed and never run, and needs no `facts`. Whoever adds the
  missing part removes the key and writes the facts.
- `todo` (optional, not together with `later`): an idea that nobody has worked out yet, with
  what is to do before it can run. It is listed and never run, and needs no `facts`; its
  question may still change. Whoever works it out removes the key and writes the facts.
- `known_defect` (optional): the URL of the issue that makes the task fail today. The task
  still runs, and `results.md` links the issue. The change that fixes the issue removes the key.

To add one: write the entry and its function, look at `--dry-run`, run it with one agent, and
read the answer yourself once.

- **Ask about a closed day where you can.** The truth about "now" or "the last 3 days" moves
  between runs; the runner reads such facts again after each run and accepts both.
- **For work on the machines, give the task machines of its own.** Where that is not possible,
  ask for the steps (`steps_only`): the agent has no shell on the platform you test. The facts are
  then the settings and commands that the operator guides name. Say that the question is
  about another installation, or the agent argues with the state of the one it sees.
- **Ask one thing that has one answer.** If two readings are right, change the question.
- **A wrong record stays unseen.** When the platform stores a wrong value, the facts and the
  agent both repeat it. The other tests must find that.
- **Add a task after an incident** whose cause an agent could have read from the platform.

The grading and the task files have tests of their own:

```bash
uv run --no-project --with pytest --with pyyaml --python 3.13 pytest tests/agent-tasks
uv run --no-project --with pyright --with pytest --with pyyaml --python 3.13 pyright -p tests/agent-tasks
uv run --no-project --with ruff ruff check --line-length 110 tests/agent-tasks
```

## Not possible yet

Tasks that change something and need cleaning up, and tasks that need a fault first (a full GPU,
a lost node). They are here with `todo`, which names their start state and their check where
they are known.
