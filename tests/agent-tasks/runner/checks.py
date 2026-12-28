"""What the checks of the tasks share, and how a task finds its own.

The checks of tasks/<group>.yaml are in tasks/<group>.py. There are two sorts:

- A task's ``facts`` names a function that reads the right answer from the platform's API, at
  the time of the run. It gets the platform and a closed UTC day, and answers the values its
  question names and the facts a right answer holds. It raises ``NotRunnable`` when this
  platform holds nothing to ask about. It reads the full API answers, never the reads made for
  agents, so a mistake in one of those does not hide; only live figures have no other source.
- A task's ``check`` names a function that looks at the task's machines after the agent worked
  on them, and answers what is wrong with them. Nothing: the task is done.

A task on machines of its own may have both: then the answer and the machines have to be right.
"""

import ast
import datetime as dt
import functools
import hashlib
import importlib.util
import io
import time
import tokenize
from collections.abc import Callable
from dataclasses import dataclass, field
from pathlib import Path
from types import ModuleType
from typing import Any, Protocol

from grading import Fact, Text

HERE = Path(__file__).resolve().parent
TASKS = HERE.parent / "tasks"
MACHINES = HERE.parent / "machines"


class NotRunnable(Exception):
    """This platform lacks what the task asks about."""


class Platform(Protocol):
    def get(self, path: str, /, **query: Any) -> Any: ...
    def get_unversioned(self, path: str, /) -> Any: ...
    def post(self, path: str, /, **body: Any) -> Any: ...


@dataclass(frozen=True)
class Asked:
    facts: list[Fact]
    values: dict[str, str] = field(default_factory=dict)


FactFunction = Callable[[Platform, dt.date], Asked]


def need[T](found: T, what: str) -> T:
    if not found:
        raise NotRunnable(what)
    return found


def day_window(day: dt.date) -> dict[str, str]:
    return {
        "occurred_from": f"{day}T00:00:00Z",
        "occurred_until": f"{day + dt.timedelta(days=1)}T00:00:00Z",
    }


def clock(moment: str) -> str:
    """The hour and minute of an ISO 8601 moment, as an answer writes them."""
    return moment[11:16]


def changes(platform: Platform, action: str, **filters: Any) -> list[dict]:
    records = platform.post("audit-log/list", action=action, limit=500, **filters)["records"]
    return [record for record in records if record["outcome"] == "succeeded"]


def says(what: str, *any_of: str) -> Text:
    """A step of the operator, for tasks with steps_only: the answer holds what the operator
    guides under docs/guides name. A change to one of those steps changes the fact too."""
    return Text(what, list(any_of))


def nodes(platform: Platform) -> list[dict[str, Any]]:
    return platform.get("inference-nodes/overview")["inference_nodes"]


def connected_within(platform: Platform, node: str, seconds: float) -> bool:
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        states = {one["inference_node_id"]: one["connection_status"] for one in nodes(platform)}
        if states.get(node) == "connected":
            return True
        time.sleep(1)
    return False


# How a task finds its check


@functools.cache
def load(group: str) -> ModuleType | None:
    """tasks/<group>.py. A group whose tasks are all still to do has none."""
    file = TASKS / f"{group}.py"
    if not file.exists():
        return None
    spec = importlib.util.spec_from_file_location(f"checks_of_{group}", file)
    assert spec and spec.loader
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _definitions(file: Path) -> dict[str, tuple[ast.AST, str]]:
    """The functions and constants of a file, each with its code."""
    source = file.read_text()
    found: dict[str, tuple[ast.AST, str]] = {}
    for node in ast.parse(source).body:
        if isinstance(node, ast.FunctionDef):
            found[node.name] = node, ast.get_source_segment(source, node) or ""
        elif isinstance(node, ast.Assign) and isinstance(node.targets[0], ast.Name):
            found[node.targets[0].id] = node, ast.get_source_segment(source, node) or ""
    return found


def _code(source: str) -> str:
    """The code without its comments and layout."""
    layout = (tokenize.COMMENT, tokenize.NL, tokenize.NEWLINE, tokenize.INDENT, tokenize.DEDENT)
    tokens = tokenize.generate_tokens(io.StringIO(source).readline)
    return " ".join(token.string for token in tokens if token.type not in layout)


def check_id(group: str, names: list[str], machines: str | None) -> str:
    """Changes with the code of the check, with every function and constant of tasks/<group>.py
    and of this file that it uses, and with what builds the machines it starts from."""
    known = {**_definitions(HERE / "checks.py"), **_definitions(TASKS / f"{group}.py")}
    used: set[str] = set()
    todo = list(names)
    while todo:
        one = todo.pop()
        if one in known and one not in used:
            used.add(one)
            todo += [node.id for node in ast.walk(known[one][0]) if isinstance(node, ast.Name)]
    parts = [_code(known[one][1]) for one in sorted(used)]
    if machines:
        parts.append(machines)
        for file in sorted(MACHINES.iterdir()):
            if not file.is_file():
                continue
            lines = file.read_text().splitlines()
            parts += [line.strip() for line in lines if line.strip() and line.strip()[0] != "#"]
    return hashlib.sha256("\n".join(parts).encode()).hexdigest()[:8]
