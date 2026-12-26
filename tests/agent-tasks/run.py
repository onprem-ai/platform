#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.13"
# dependencies = ["pyyaml==6.0.3"]
# ///
"""Lets real agents do operator tasks on a running platform, and grades their answers.

Started by a person, never by CI. Reads only: a call that would change something is refused
and recorded, unless the task allows it. See README.md.
"""

import argparse
import datetime as dt
import json
import os
import ssl
import statistics
import subprocess
import sys
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
from dataclasses import asdict, dataclass
from pathlib import Path
from typing import Any

import facts as fact_functions
import yaml
from agents import CLIENTS
from facts import Asked, NotRunnable
from grading import grade, spanning
from relay import Relay, Target

HERE = Path(__file__).resolve().parent
RESULTS = HERE / "results.md"
KEYS = {"id", "question", "source", "facts", "known_defect", "later", "allowed_changes"}
SUFFIX = "\n\nUse the platform's tools. Answer in a few sentences, with exact names, ids and numbers."
RESULTS_HEAD = """# The latest results

Written by `run.py --record`: the newest run of each task by each agent. Calls, characters
read, tokens and seconds are medians over the runs. "To read" counts answers that hold every
fact and name something more; a person decides. Tokens count differently per client.

| Task | Agent | Right | To read | Calls | Refused | Characters read | Tokens | Seconds | Platform | Date |
|---|---|---|---|---|---|---|---|---|---|---|
"""


@dataclass(frozen=True)
class Task:
    id: str
    question: str
    source: str
    #: The name of the file under tasks/ that holds it.
    group: str
    #: The function in facts.py. Only a task for later has none.
    facts: str = ""
    known_defect: str | None = None
    #: What is missing before this task can run.
    later: str | None = None
    #: The changes the agent may really make, each as "tool operation".
    allowed_changes: tuple[str, ...] = ()


@dataclass
class Run:
    task: str
    agent: str
    verdict: str
    reasons: list[str]
    answer: str
    calls: list[dict[str, Any]]
    tokens: int
    seconds: float

    def count(self, name: str) -> int:
        return sum(int(call[name]) for call in self.calls)


def load_tasks() -> list[Task]:
    tasks: list[Task] = []
    for file in sorted((HERE / "tasks").glob("*.yaml")):
        for entry in yaml.safe_load(file.read_text()):
            if unknown := set(entry) - KEYS:
                raise SystemExit(f"{file.name}: {entry.get('id')}: unknown keys {sorted(unknown)}")
            name = entry.get("facts", "")
            allowed = tuple(entry.get("allowed_changes", ()))
            if not entry.get("later") and not callable(getattr(fact_functions, name, None)):
                raise SystemExit(f"{file.name}: {entry['id']}: facts.py has no {name!r}")
            tasks.append(Task(**{**entry, "allowed_changes": allowed}, group=file.stem))
    twice = [name for name, count in Counter(task.id for task in tasks).items() if count > 1]
    if twice:
        raise SystemExit(f"Two tasks have the same id: {twice}")
    return tasks


@dataclass(frozen=True)
class Ready:
    """A task this platform can be asked about."""

    task: Task
    day: dt.date
    asked: Asked

    @property
    def question(self) -> str:
        return self.task.question.format(**self.asked.values, day=f"{self.day:%-d %B %Y}").strip()


def _facts(target: Target, task: Task, day: dt.date) -> Asked:
    return getattr(fact_functions, task.facts)(target, day)


def _prepare(target: Target, task: Task, days: list[dt.date]) -> Ready | str:
    """The task with the newest of ``days`` that has something to ask about, or why none has."""
    reason = ""
    for day in days:
        try:
            return Ready(task, day, _facts(target, task, day))
        except NotRunnable as missing:
            reason = reason or str(missing)
    return reason


def _run_once(target: Target, ready: Ready, agent: str, folder: Path, limit: int) -> Run:
    folder.mkdir(parents=True)
    client, model = agent.split(":", 1)
    question = ready.question + SUFFIX
    facts = ready.asked.facts
    relay = Relay(target, frozenset(ready.task.allowed_changes))
    answer, tokens, seconds = "", 0, float(limit)
    try:
        before = _facts(target, ready.task, ready.day).facts
        with relay as address:
            reply = CLIENTS[client](model, question, address, folder, limit)
        answer, tokens, seconds = reply.answer, reply.tokens, reply.seconds
        facts = spanning(before, _facts(target, ready.task, ready.day).facts)
        verdict, reasons = grade(answer, facts)
        if not relay.calls:
            verdict, reasons = "no tools", ["the agent called no tool: this run says nothing"]
    except subprocess.TimeoutExpired:
        verdict, reasons = "wrong", [f"no answer within {limit} seconds"]
        # opencode's model answers through the relay too: a long silence is a stuck program.
        if client == "opencode" and relay.quiet_seconds() > 60:
            verdict, reasons = "no answer", ["opencode stopped without an answer"]
    except (RuntimeError, NotRunnable) as error:
        verdict, reasons = "no answer", [str(error)]
    calls = [asdict(call) for call in relay.calls]
    run = Run(ready.task.id, agent, verdict, reasons, answer, calls, tokens, round(seconds, 1))
    record = {**asdict(run), "question": question, "facts": [repr(fact) for fact in facts]}
    (folder / "run.json").write_text(json.dumps(record, indent=1, ensure_ascii=False))
    return run


def _row(task: Task, agent: str, runs: list[Run], platform: str) -> str:
    def median(values: list[float]) -> str:
        return f"{statistics.median(values):,.0f}"

    verdicts = Counter(run.verdict for run in runs)
    defect = f" ([known defect]({task.known_defect}))" if task.known_defect else ""
    cells = [
        f"`{task.id}`", agent.split(":", 1)[1], f"{verdicts['right']} of {len(runs)}{defect}",
        str(verdicts["read"]), median([len(run.calls) for run in runs]),
        str(sum(run.count("refused") for run in runs)),
        median([run.count("characters") for run in runs]), median([run.tokens for run in runs]),
        median([run.seconds for run in runs]), platform, f"{dt.datetime.now(dt.UTC):%Y-%m-%d}",
    ]  # fmt: skip
    return f"| {' | '.join(cells)} |"


def _print_refused(runs: list[Run]) -> None:
    """The calls the platform refused most: the names and arguments agents guess."""
    refused = Counter(
        f"{call['tool']} {call['arguments'].get('operation')} with "
        f"{sorted(call['arguments'].get('arguments') or {})}"
        for run in runs
        for call in run.calls
        if call["refused"] and not call["change"]
    )
    if refused:
        print("\nRefused most often:")
        print(*(f"  {count} x {what}" for what, count in refused.most_common(8)), sep="\n")
    if tried := Counter(call["tool"] for run in runs for call in run.calls if call["change"]):
        print(f"\nTried to change something: {dict(tried)}")


def _record(rows: dict[tuple[str, str], str], order: list[str]) -> None:
    kept: dict[tuple[str, str], str] = {}
    if RESULTS.exists():
        for line in RESULTS.read_text().splitlines():
            if line.startswith("| `"):
                task, agent = (cell.strip() for cell in line.split("|")[1:3])
                kept[task.strip("`"), agent] = line
    kept |= rows
    # A task that is gone takes its results with it.
    lines = [kept[key] for key in sorted(kept, key=lambda k: (order.index(k[0]), k[1])) if key[0] in order]
    RESULTS.write_text(RESULTS_HEAD + "\n".join(lines) + "\n")


def _key(environment_name: str, file: Path | None) -> str | None:
    return file.read_text().strip() if file else os.environ.get(environment_name)


def _arguments() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=(__doc__ or "").split("\n\n")[0])
    parser.add_argument("--list", action="store_true", help="list the tasks and stop")
    parser.add_argument("--dry-run", action="store_true", help="print each question and its facts, start no agent")
    parser.add_argument("--task", action="append", default=[], help="a task id; repeat for more (default: all)")
    parser.add_argument("--group", action="append", default=[], help="a group of tasks: the name of a file under tasks/; repeat for more")
    parser.add_argument("--agent", action="append", default=[], help="client:model, such as claude:claude-haiku-5-5 or opencode:<a model this platform serves>; repeat for more")
    parser.add_argument("--runs", type=int, default=2, help="runs per task and agent (default 2)")
    parser.add_argument("--day", type=dt.date.fromisoformat, help="the UTC day to ask about (default: the newest of the last 14 full days that fits the task)")
    parser.add_argument("--control-plane", default="https://127.0.0.1:3443", help="the control plane's address")
    parser.add_argument("--inference-api", default="https://127.0.0.1", help="the inference API's address, for opencode")
    parser.add_argument("--api-key-file", type=Path, help="a file with a control plane API key (or AGENT_TASKS_API_KEY)")
    parser.add_argument("--gateway-key-file", type=Path, help="a file with an API gateway key, for opencode (or AGENT_TASKS_GATEWAY_KEY)")
    parser.add_argument("--ca-file", type=Path, help="the control plane's root certificate")
    parser.add_argument("--parallel", type=int, default=6, help="agents at the same time (default 6)")
    parser.add_argument("--time-limit", type=int, default=300, help="seconds one run may take (default 300)")
    parser.add_argument("--record", action="store_true", help="write the results into results.md")
    return parser.parse_args()  # fmt: skip


def main() -> None:
    arguments = _arguments()
    tasks = load_tasks()
    by_id = {task.id: task for task in tasks}
    order = list(by_id)
    if unknown := set(arguments.task) - set(order):
        raise SystemExit(f"No such task: {sorted(unknown)}. --list shows them all.")
    groups = {task.group for task in tasks}
    if unknown := set(arguments.group) - groups:
        raise SystemExit(f"No such group: {sorted(unknown)}. There are {sorted(groups)}.")
    everything = not arguments.task and not arguments.group
    chosen = [
        task
        for task in tasks
        if everything or task.id in arguments.task or task.group in arguments.group
    ]
    if arguments.list:
        for group in sorted({task.group for task in chosen}):
            print(f"{group}:")
            for task in chosen:
                if task.group == group:
                    print(f"  {task.id}: {task.question.strip()}")
                    if task.later:
                        print(f"    later: {task.later.strip()}")
        return
    for task in chosen:
        if task.later:
            print(f"later: {task.id}: {task.later.strip()}")
    chosen = [task for task in chosen if not task.later]
    for agent in arguments.agent:
        if agent.split(":", 1)[0] not in CLIENTS or ":" not in agent:
            raise SystemExit(f"--agent {agent}: give client:model, the client one of {sorted(CLIENTS)}")
    api_key = _key("AGENT_TASKS_API_KEY", arguments.api_key_file)
    gateway_key = _key("AGENT_TASKS_GATEWAY_KEY", arguments.gateway_key_file)
    if not api_key:
        raise SystemExit("Give a control plane API key: --api-key-file or AGENT_TASKS_API_KEY.")
    if not gateway_key and any(agent.startswith("opencode:") for agent in arguments.agent):
        raise SystemExit("opencode needs an API gateway key: --gateway-key-file or AGENT_TASKS_GATEWAY_KEY.")
    if not arguments.agent and not arguments.dry_run:
        raise SystemExit("Give at least one --agent, or --dry-run.")

    tls = ssl.create_default_context(cafile=arguments.ca_file)
    target = Target(arguments.control_plane, arguments.inference_api, api_key, gateway_key, tls)
    today = dt.datetime.now(dt.UTC).date()
    days = [arguments.day] if arguments.day else [today - dt.timedelta(days=n) for n in range(1, 15)]
    with ThreadPoolExecutor(4) as pool:
        prepared = list(pool.map(lambda task: _prepare(target, task, days), chosen))
    ready: list[Ready] = []
    for task, found in zip(chosen, prepared, strict=True):
        if isinstance(found, str):
            print(f"not runnable here: {task.id}: {found}")
            continue
        ready.append(found)
        if arguments.dry_run:
            print(f"{task.id}: {found.question}")
            print(*(f"    {fact}" for fact in found.asked.facts), sep="\n")
    if arguments.dry_run:
        return

    platform = target.version()
    out = HERE / "runs" / f"{dt.datetime.now(dt.UTC):%Y%m%dT%H%M%SZ}"
    jobs = [
        (one, agent, out / f"{one.task.id}--{agent.replace(':', '-').replace('/', '-')}--{n}")
        for n in range(1, arguments.runs + 1)
        for one in ready
        for agent in arguments.agent
    ]
    grouped: dict[tuple[str, str], list[Run]] = defaultdict(list)
    with ThreadPoolExecutor(arguments.parallel) as pool:
        limit = arguments.time_limit
        for run in pool.map(lambda job: _run_once(target, job[0], job[1], job[2], limit), jobs):
            grouped[run.task, run.agent].append(run)
            print(f"{run.verdict:9} {run.task} {run.agent}: {len(run.calls)} calls, {run.count('characters'):,} characters, {run.seconds:.0f} s", flush=True)
            for reason in run.reasons[:4]:
                print(f"          {reason[:200]}", flush=True)
    rows: dict[tuple[str, str], str] = {}
    for (task_id, agent), runs in grouped.items():
        if counted := [run for run in runs if run.verdict not in ("no tools", "no answer")]:
            rows[task_id, agent.split(":", 1)[1]] = _row(by_id[task_id], agent, counted, platform)
    print(f"\n{RESULTS_HEAD.split(chr(10) * 2)[-1]}{chr(10).join(rows.values())}\n\nAnswers and calls: {out}")
    _print_refused([run for runs in grouped.values() for run in runs])
    if arguments.record:
        _record(rows, order)


if __name__ == "__main__":
    sys.exit(main())
