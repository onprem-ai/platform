"""The recorded measurements (results.jsonl) and the page made from them (results.md)."""

import dataclasses
import hashlib
import json
from collections import defaultdict
from collections.abc import Iterable, Sequence
from dataclasses import dataclass
from pathlib import Path

HERE = Path(__file__).resolve().parent.parent
DATA = HERE / "results.jsonl"
PAGE = HERE / "results.md"
KINDS = {
    "act": "change something, and leave it as the operator wants it",
    "explore": "find something out on the live platform",
    "explain": "know how the platform works, the same on every installation",
}
FIGURES = ("calls", "characters", "tokens", "seconds")


@dataclass(frozen=True)
class Optimization:
    """A change of the platform that was made so that agents do this task better."""

    date: str
    change: str
    what: str


@dataclass(frozen=True)
class Task:
    id: str
    #: act (change something), explore (find out on the live platform) or explain.
    kind: str
    question: str
    source: str
    #: The name of the file under tasks/ that holds it.
    group: str
    #: The function in tasks/<group>.py that reads the facts. A task that cannot run yet has none.
    facts: str = ""
    #: Changes with the code that decides what is right: results of another check do not compare.
    check_id: str = ""
    known_defect: str | None = None
    #: The state of the virtual machines the task starts from (machines/machines.sh), and the
    #: function in tasks/<group>.py that looks at them afterwards.
    machines: str | None = None
    check: str | None = None
    #: The seconds one run may take.
    time_limit: int = 300
    #: What is missing before this task can run.
    later: str | None = None
    #: An idea nobody has worked out yet: what is to do before it can run.
    todo: str | None = None
    #: The changes the agent may really make, each as "tool operation".
    allowed_changes: tuple[str, ...] = ()
    #: An act task whose answer is checked for the right steps: nothing is changed.
    steps_only: bool = False
    optimized: tuple[Optimization, ...] = ()

    @property
    def runnable(self) -> bool:
        return not self.later and not self.todo

    @property
    def question_id(self) -> str:
        """Changes with the question's words: results of another question do not compare."""
        return hashlib.sha256(" ".join(self.question.split()).encode()).hexdigest()[:8]


@dataclass(frozen=True)
class Measurement:
    """The runs of one task by one agent on one version. The figures are medians."""

    date: str
    platform: str
    task: str
    question_id: str
    check_id: str
    agent: str
    runs: int
    right: int
    #: Answers with every fact and something more, which nobody has judged yet.
    read: int
    refused: int
    calls: int
    characters: int
    tokens: int
    seconds: int


def load() -> list[Measurement]:
    lines = DATA.read_text().splitlines() if DATA.exists() else []
    return [Measurement(**json.loads(line)) for line in lines]


def append(measurements: Iterable[Measurement]) -> None:
    with DATA.open("a") as data:
        for one in measurements:
            data.write(json.dumps(dataclasses.asdict(one)) + "\n")


def keep_results(task: Task) -> int:
    """Moves the results of the task's question to its check as it is now, for a change of the
    check that changed nothing about what is right. Answers how many. Results of a check before
    the last one stay: what was right had changed since."""
    kept = load()
    asked = task.id, task.question_id
    last = [one.check_id for one in kept if (one.task, one.question_id) == asked][-1:]
    moved = [
        dataclasses.replace(one, check_id=task.check_id)
        if (one.task, one.question_id) == asked and one.check_id in last
        else one
        for one in kept
    ]
    DATA.write_text("".join(json.dumps(dataclasses.asdict(one)) + "\n" for one in moved))
    return sum(old != new for old, new in zip(kept, moved, strict=True))


def _table(head: Sequence[str], rows: Iterable[Sequence[str]]) -> str:
    lines = [head, ["---"] * len(head), *rows]
    return "\n".join(f"| {' | '.join(line)} |" for line in lines)


def _change(before: int, now: int) -> str:
    percent = f" ({(now - before) / before:+.0%})" if before else ""
    return f"{before:,} → {now:,}{percent}"


def _origin(source: str) -> str:
    """The source as a link, when it is an issue or a file of this repository."""
    if source.startswith("https://"):
        return _short(source)
    path, _, scenario = source.partition("#")
    if scenario:
        return f"[scenario]({'../../' + path}): {scenario.replace('-', ' ')}"
    if source.endswith(".md"):
        folder = source.split("/")[1] if source.startswith("docs/") else ""
        kind = {
            "learnings": "learning", "concepts": "concept", "architecture": "architecture",
            "proposals": "proposal", "": "skill",
        }.get(folder, "guide")  # fmt: skip
        return f"[{'README' if source == 'README.md' else kind}](../../{source})"
    return source


def _short(url: str) -> str:
    kind = "pull request" if "/pull/" in url else "issue"
    return f"[{kind} {url.rsplit('/', 1)[-1]}]({url})"


def page(tasks: Sequence[Task], measurements: Sequence[Measurement]) -> str:
    history: dict[tuple[str, str], list[Measurement]] = defaultdict(list)
    current = {(task.id, task.question_id, task.check_id) for task in tasks}
    for one in measurements:
        if (one.task, one.question_id, one.check_id) in current:
            history[one.task, one.agent].append(one)
    agents = sorted({agent for _, agent in history})
    runnable = [task for task in tasks if task.runnable]
    waiting = [task for task in tasks if task.later]
    ideas = [task for task in tasks if task.todo]
    optimized = [task for task in runnable if task.optimized]
    #: First and latest, where a measurement from before the first optimization exists.
    pairs = {
        (task.id, agent): (history[task.id, agent][0], history[task.id, agent][-1])
        for task in optimized
        for agent in agents
        if len(history[task.id, agent]) > 1
    }

    def latest(task: Task) -> list[Measurement]:
        return [history[task.id, agent][-1] for agent in agents if history[task.id, agent]]

    def worst_first(task: Task) -> tuple[float, int]:
        found = latest(task)
        runs = sum(one.runs for one in found)
        return (sum(one.right for one in found) / runs if runs else 0, -_tokens(found))

    parts = [
        "# How well agents work with this platform",
        ("Real agents do an operator's tasks with the platform's MCP endpoint and nothing else. "
        "A script checks their answers against the platform's own facts. On machines of their own "
        "they also get a shell there, and the script checks the machines "
        "([README.md](README.md)). This page is written by `runner/run.py --record` from "
        "[`results.jsonl`](results.jsonl), which keeps every recorded measurement."),
        (f"**{len(tasks)} tasks: {len(optimized)} optimized, "
        f"{len(runnable) - len(optimized)} not yet, {len(waiting)} waiting, "
        f"{len(ideas)} to do.** "
        "A task is optimized when the platform was changed so that agents do it better."),
        ("How to read the figures: each is the median of a few runs, usually two, so a small "
        "difference means nothing. Tokens are all tokens the model processed, cached ones "
        "included; the agents' programs count them differently, so compare them within one "
        "agent only. Nothing here compares the platform with working without it: that is "
        "https://github.com/onprem-ai/platform/issues/114."),
    ]
    kinds: list[list[str]] = []
    for kind, meaning in KINDS.items():
        of_kind = [task for task in tasks if task.kind == kind]
        can_run = [task for task in of_kind if task.runnable]
        kinds.append([
            f"**{kind}**: {meaning}", str(len(of_kind)), str(len(can_run)),
            str(sum(task.steps_only for task in can_run)),
            str(sum(bool(task.optimized) for task in can_run)),
            _right([one for task in can_run for one in latest(task)]) if can_run else "",
        ])  # fmt: skip
    parts += [
        "## By kind",
        _table(["Kind", "Tasks", "Can run", "Of these, steps only", "Optimized", "Right"], kinds),
        ("Steps only: the agent names the steps and a script checks those. Nothing is changed, so "
        "it is no proof yet that an agent can do the task. On machines of their own, the agent really "
        "changes them: "
        + (", ".join(f"`{task.id}`" for task in runnable if task.machines) or "none yet") + "."),
    ]
    if pairs:
        compared = len({task for task, _ in pairs})
        rows: list[list[str]] = []
        for agent in agents:
            both = [pair for (_, name), pair in pairs.items() if name == agent]
            if both:
                before, now = [b for b, _ in both], [n for _, n in both]
                rows.append([agent, _right(before), _right(now)] + [
                    _change(sum(getattr(b, f) for b in before), sum(getattr(n, f) for n in now))
                    for f in FIGURES
                ])  # fmt: skip
        parts += [
            "## Before and now",
            (f"The {compared} optimized tasks that were also measured before the change, with the "
            "same question. The figures are sums over these tasks."),
            _table(["Agent", "Right before", "Right now", "Calls", "Characters read", "Tokens", "Seconds"], rows),
        ]  # fmt: skip
    parts += [
        "## Optimize next",
        "Not optimized yet, the least right answers first, then the most tokens.",
        _table(
            ["Task", "Kind", "Group", "Right", "Calls", "Refused", "Tokens", "Known defect"],
            [
                [f"`{task.id}`", task.kind, task.group, _right(latest(task)),
                 str(sum(one.calls for one in latest(task))),
                 str(sum(one.refused for one in latest(task))), f"{_tokens(latest(task)):,}",
                 _short(task.known_defect) if task.known_defect else ""]
                for task in sorted((t for t in runnable if not t.optimized), key=worst_first)
            ],
        ),
        "Calls, refused calls and tokens are sums over the agents.",
        "## Optimized",
    ]  # fmt: skip
    for task in optimized:
        parts += [
            f"### `{task.id}`",
            f"> {' '.join(task.question.split())}",
            "\n".join(f"- {o.date}, {_short(o.change)}: {o.what.strip()}" for o in task.optimized),
        ]
        compared_rows = [
            [agent, f"{_right([pairs[key][0]])} → {_right([pairs[key][1]])}"]
            + [_change(getattr(pairs[key][0], f), getattr(pairs[key][1], f)) for f in FIGURES]
            for agent in agents
            if (key := (task.id, agent)) in pairs
        ]
        if compared_rows:
            head = ["Agent", "Right", "Calls", "Characters read", "Tokens", "Seconds"]
            parts.append(_table(head, compared_rows))
        else:
            parts.append("Not measured before the change with this question.")
    parts += [
        "## The latest results",
        ('"To read" counts answers that hold every fact and name something more, and that nobody '
        "has judged yet."),
        _table(
            ["Task", "Agent", "Right", "To read", "Calls", "Refused", "Characters read", "Tokens", "Seconds", "Platform", "Date"],
            [
                [f"`{one.task}`", one.agent, _right([one]), str(one.read), str(one.calls),
                 str(one.refused), f"{one.characters:,}", f"{one.tokens:,}", str(one.seconds),
                 one.platform, one.date]
                for task in runnable
                for one in latest(task)
            ],
        ),
    ]  # fmt: skip
    if waiting:
        rows = [[f"`{task.id}`", " ".join((task.later or "").split())] for task in waiting]
        parts += ["## Waiting", _table(["Task", "What is missing"], rows)]
    if ideas:
        rows = [
            [f"`{task.id}`", task.kind, task.group, " ".join(task.question.split()),
             ", ".join(_origin(one) for one in task.source.split(", ")),
             " ".join((task.todo or "").split())]
            for task in ideas
        ]  # fmt: skip
        parts += [
            "## To do",
            "Ideas for tasks that nobody has worked out yet.",
            _table(["Task", "Kind", "Group", "Question", "Origin", "What is to do"], rows),
        ]
    return "\n\n".join(parts) + "\n"


def _right(found: Sequence[Measurement]) -> str:
    if not found:
        return "not measured"
    return f"{sum(one.right for one in found)} of {sum(one.runs for one in found)}"


def _tokens(found: Sequence[Measurement]) -> int:
    return sum(one.tokens for one in found)


def write_page(tasks: Sequence[Task]) -> None:
    PAGE.write_text(page(tasks, load()))
