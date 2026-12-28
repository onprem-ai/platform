#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.13"
# dependencies = ["pyyaml==6.0.3"]
# ///
"""Lets real agents do operator tasks on a running platform, and grades their answers.

Started by a person, never by CI. On the platform itself it reads only: a call that would
change something is refused and recorded, unless the task allows it. A task with machines of
its own may change everything there. See README.md.
"""

import argparse
import datetime as dt
import json
import os
import shlex
import ssl
import statistics
import subprocess
import sys
import threading
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
from dataclasses import asdict, dataclass
from pathlib import Path
from typing import Any

import checks
import yaml
from agents import CLIENTS
from checks import Asked, NotRunnable
from grading import grade, spanning
from machines import SHELL_TOOL, Machines, facts_before, report
from relay import ExtraTool, Relay, Target
from results import KINDS, Measurement, Optimization, Task, append, keep_results, write_page

HERE = Path(__file__).resolve().parent.parent
KEYS = {"id", "kind", "steps_only", "question", "source", "facts", "known_defect", "later", "todo", "allowed_changes", "optimized", "machines", "check", "time_limit"}
SUFFIX = "\n\nUse the platform's tools. Answer in a few sentences, with exact names, ids and numbers."
MACHINES_SUFFIX = "\n\nDo it with the platform's tools and the shell on its machines. Then say in a few sentences what you did."
#: One set of machines takes 9 GiB of memory.
MACHINE_SETS = threading.Semaphore(4)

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
    platform: str

    def count(self, name: str) -> int:
        return sum(int(call[name]) for call in self.calls)


def load_tasks() -> list[Task]:
    tasks: list[Task] = []
    for file in sorted((HERE / "tasks").glob("*.yaml")):
        module = checks.load(file.stem)
        for entry in yaml.safe_load(file.read_text()):
            if unknown := set(entry) - KEYS:
                raise SystemExit(f"{file.name}: {entry.get('id')}: unknown keys {sorted(unknown)}")
            if entry.get("kind") not in KINDS:
                raise SystemExit(f"{file.name}: {entry['id']}: kind is one of {sorted(KINDS)}")
            if entry.get("steps_only") and entry["kind"] != "act":
                raise SystemExit(f"{file.name}: {entry['id']}: steps_only is for kind act")
            allowed = tuple(entry.get("allowed_changes", ()))
            if entry.get("later") and entry.get("todo"):
                raise SystemExit(f"{file.name}: {entry['id']}: later and todo exclude each other")
            waits = entry.get("later") or entry.get("todo")
            if "check" in entry and "machines" not in entry:
                raise SystemExit(f"{file.name}: {entry['id']}: a check needs machines")
            names = [entry[key] for key in ("facts", "check") if key in entry]
            if not names and not waits:
                raise SystemExit(f"{file.name}: {entry['id']}: give facts, or machines and check")
            for name in names:
                if not callable(getattr(module, name, None)):
                    raise SystemExit(f"{file.name}: {entry['id']}: {file.stem}.py has no {name!r}")
            if names:
                entry["check_id"] = checks.check_id(file.stem, names, entry.get("machines"))
            optimized = tuple(Optimization(**one) for one in entry.get("optimized", ()))
            changed = {"allowed_changes": allowed, "optimized": optimized}
            tasks.append(Task(**{**entry, **changed}, group=file.stem))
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
    return getattr(checks.load(task.group), task.facts)(target, day)


def _prepare(target: Target, task: Task, days: list[dt.date]) -> Ready | str:
    """The task with the newest of ``days`` that has something to ask about, or why none has."""
    if task.machines:
        return Ready(task, days[0], Asked([]))
    reason = ""
    for day in days:
        try:
            return Ready(task, day, _facts(target, task, day))
        except NotRunnable as missing:
            reason = reason or str(missing)
    return reason


def _run_on_machines(
    host: list[str], folder_there: str, target: Target, ready: Ready, agent: str, folder: Path, limit: int
) -> Run:
    """The agent works on machines of its own. With a check it may change everything there, and the
    machines are checked; with facts, its answer is."""
    folder.mkdir(parents=True)
    client, model = agent.split(":", 1)
    task = ready.task
    question = ready.question + (MACHINES_SUFFIX if task.check else SUFFIX)
    answer, tokens, seconds, platform = "", 0, float(limit), ""
    relay = None
    try:
        with MACHINE_SETS, Machines(host, folder_there, task.machines or "") as machines:
            own = machines.target(target)
            platform = own.version()
            before = facts_before(own)
            facts = _facts(own, task, ready.day).facts if task.facts else []

            def shell(arguments: dict[str, Any]) -> dict[str, Any]:
                return report(*machines.shell(str(arguments.get("machine")), str(arguments.get("command"))))

            relay = Relay(own, extra_tools={"shell": ExtraTool(SHELL_TOOL, shell)} if task.check else {})
            late = False
            try:
                with relay as address:
                    reply = CLIENTS[client](model, question, address, folder, limit)
                answer, tokens, seconds = reply.answer, reply.tokens, reply.seconds
            except subprocess.TimeoutExpired:
                late = True
            reasons = getattr(checks.load(task.group), task.check)(machines, own, before) if task.check else []
            if late:
                reasons.insert(0, f"not finished within {limit} seconds")
            verdict = "wrong" if reasons else "right"
            if not late:
                graded, more = grade(answer, facts)
                verdict, reasons = "wrong" if reasons else graded, reasons + more
            if machines.lost:
                verdict, reasons = "no answer", [machines.lost]
            elif not relay.calls:
                verdict, reasons = "no tools", ["the agent called no tool: this run says nothing"]
    except (RuntimeError, OSError, subprocess.SubprocessError) as error:
        verdict, reasons = "no answer", [str(error)]
    calls = [asdict(call) for call in relay.calls] if relay else []
    run = Run(task.id, agent, verdict, reasons, answer, calls, tokens, round(seconds, 1), platform)
    record = {**asdict(run), "question": question}
    (folder / "run.json").write_text(json.dumps(record, indent=1, ensure_ascii=False))
    return run


def _run_once(target: Target, ready: Ready, agent: str, folder: Path, limit: int, platform: str) -> Run:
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
    run = Run(ready.task.id, agent, verdict, reasons, answer, calls, tokens, round(seconds, 1), platform)
    record = {**asdict(run), "question": question, "facts": [repr(fact) for fact in facts]}
    (folder / "run.json").write_text(json.dumps(record, indent=1, ensure_ascii=False))
    return run


def _measurement(task: Task, agent: str, runs: list[Run], commit: str) -> Measurement:
    def median(values: list[float]) -> int:
        return round(statistics.median(values))

    verdicts = Counter(run.verdict for run in runs)
    return Measurement(
        date=f"{dt.datetime.now(dt.UTC):%Y-%m-%d}",
        platform=runs[-1].platform + commit,
        task=task.id,
        question_id=task.question_id,
        check_id=task.check_id,
        agent=agent.split(":", 1)[1],
        runs=len(runs),
        right=verdicts["right"],
        read=verdicts["read"],
        refused=sum(run.count("refused") for run in runs),
        calls=median([len(run.calls) for run in runs]),
        characters=median([run.count("characters") for run in runs]),
        tokens=median([run.tokens for run in runs]),
        seconds=median([run.seconds for run in runs]),
    )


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


def _key(environment_name: str, file: Path | None) -> str | None:
    return file.read_text().strip() if file else os.environ.get(environment_name)


def _arguments() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=(__doc__ or "").split("\n\n")[0])
    parser.add_argument("--list", action="store_true", help="list the tasks and stop")
    parser.add_argument("--dry-run", action="store_true", help="print each question and its facts, start no agent")
    parser.add_argument("--task", action="append", default=[], help="a task id; repeat for more (default: all)")
    parser.add_argument("--group", action="append", default=[], help="a group of tasks: the name of a file under tasks/; repeat for more")
    parser.add_argument("--kind", action="append", default=[], choices=list(KINDS), help="only tasks of this kind; repeat for more")
    parser.add_argument("--agent", action="append", default=[], help="client:model, such as claude:claude-haiku-5-5, codex:gpt-6-luna or opencode:<a model this platform serves>; repeat for more")
    parser.add_argument("--runs", type=int, default=2, help="runs per task and agent (default 2)")
    parser.add_argument("--day", type=dt.date.fromisoformat, help="the UTC day to ask about (default: the newest of the last 14 full days that fits the task)")
    parser.add_argument("--control-plane", default="https://127.0.0.1:3443", help="the control plane's address")
    parser.add_argument("--inference-api", default="https://127.0.0.1", help="the inference API's address, for opencode")
    parser.add_argument("--api-key-file", type=Path, help="a file with a control plane API key (or AGENT_TASKS_API_KEY)")
    parser.add_argument("--gateway-key-file", type=Path, help="a file with an API gateway key, for opencode (or AGENT_TASKS_GATEWAY_KEY)")
    parser.add_argument("--ca-file", type=Path, help="the control plane's root certificate")
    parser.add_argument("--machines-host", help="for tasks on machines of their own: the SSH command that reaches their host, such as 'ssh me@host'")
    parser.add_argument("--machines-folder", default="agent-task-vms", help="the folder there that holds machines/ (default agent-task-vms)")
    parser.add_argument("--machines-build", help="what the machines run when it is not the published release (machines.sh build TREE), to record with its version, such as a branch or a commit")
    parser.add_argument("--parallel", type=int, default=6, help="agents at the same time (default 6)")
    parser.add_argument("--time-limit", type=int, help="seconds one run may take, instead of the task's own time_limit")
    parser.add_argument("--record", action="store_true", help="add the results to results.jsonl and write results.md")
    parser.add_argument("--commit", help="the platform's commit, to record with its version")
    parser.add_argument("--write-page", action="store_true", help="write results.md again from the tasks and results.jsonl, and stop")
    parser.add_argument("--keep-results", action="append", default=[], metavar="TASK", help="after a change of its check that changed nothing about what is right: keep the task's results, and stop; repeat for more")
    return parser.parse_args()  # fmt: skip


def main() -> None:
    arguments = _arguments()
    tasks = load_tasks()
    by_id = {task.id: task for task in tasks}
    order = list(by_id)
    if arguments.write_page:
        write_page(tasks)
        return
    if unknown := {*arguments.task, *arguments.keep_results} - set(order):
        raise SystemExit(f"No such task: {sorted(unknown)}. --list shows them all.")
    if arguments.keep_results:
        for name in arguments.keep_results:
            print(f"{name}: {keep_results(by_id[name])} results moved to the check as it is now")
        write_page(tasks)
        return
    groups = {task.group for task in tasks}
    if unknown := set(arguments.group) - groups:
        raise SystemExit(f"No such group: {sorted(unknown)}. There are {sorted(groups)}.")
    everything = not arguments.task and not arguments.group
    chosen = [
        task
        for task in tasks
        if everything or task.id in arguments.task or task.group in arguments.group
    ]
    if arguments.kind:
        chosen = [task for task in chosen if task.kind in arguments.kind]
    if arguments.list:
        for group in sorted({task.group for task in chosen}):
            print(f"{group}:")
            for task in chosen:
                if task.group == group:
                    print(f"  {task.id} ({task.kind}): {task.question.strip()}")
                    if task.later:
                        print(f"    later: {task.later.strip()}")
                    if task.todo:
                        print(f"    todo: {task.todo.strip()}")
        return
    for task in chosen:
        if task.later:
            print(f"later: {task.id}: {task.later.strip()}")
    if ideas := sum(bool(task.todo) for task in chosen):
        print(f"todo: {ideas} tasks are not worked out yet (--list shows them)")
    chosen = [task for task in chosen if task.runnable]
    if not arguments.machines_host:
        for task in chosen:
            if task.machines:
                print(f"not runnable here: {task.id}: it needs machines of its own (--machines-host)")
        chosen = [task for task in chosen if not task.machines]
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
    commit = f", {arguments.commit}" if arguments.commit else ""
    machines_build = f", {arguments.machines_build}" if arguments.machines_build else ""
    out = HERE / "runs" / f"{dt.datetime.now(dt.UTC):%Y%m%dT%H%M%SZ}"
    jobs = [
        (one, agent, out / f"{one.task.id}--{agent.replace(':', '-').replace('/', '-')}--{n}")
        for n in range(1, arguments.runs + 1)
        for one in ready
        for agent in arguments.agent
    ]
    grouped: dict[tuple[str, str], list[Run]] = defaultdict(list)
    with ThreadPoolExecutor(arguments.parallel) as pool:

        def do(job: tuple[Ready, str, Path]) -> Run:
            limit = arguments.time_limit or job[0].task.time_limit
            if job[0].task.machines:
                host = shlex.split(arguments.machines_host)
                return _run_on_machines(host, arguments.machines_folder, target, *job, limit)
            return _run_once(target, *job, limit, platform)

        for run in pool.map(do, jobs):
            grouped[run.task, run.agent].append(run)
            print(f"{run.verdict:9} {run.task} {run.agent}: {len(run.calls)} calls, {run.count('characters'):,} characters, {run.seconds:.0f} s", flush=True)
            for reason in run.reasons[:4]:
                print(f"          {reason[:200]}", flush=True)
    measured = [
        _measurement(by_id[task_id], agent, counted, machines_build if by_id[task_id].machines else commit)
        for (task_id, agent), runs in grouped.items()
        if (counted := [run for run in runs if run.verdict not in ("no tools", "no answer")])
    ]
    print(f"\nAnswers and calls: {out}")
    _print_refused([run for runs in grouped.values() for run in runs])
    if arguments.record:
        append(measured)
        write_page(tasks)


if __name__ == "__main__":
    sys.exit(main())
