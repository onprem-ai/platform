"""Select part of a JSON answer with a JMESPath expression an agent wrote (issue #455).

An MCP read operation takes an optional ``jmespath`` argument: the expression is
applied to the route's answer before it becomes the tool result, so only what the
agent asked for enters its context. The HTTP API is unchanged.

The expression comes from an agent, so it is untrusted input. JMESPath cannot loop,
recurse, define functions or reach anything but the answer, but its pipes and
multiselects compose: ``[@,@,@] | [@,@,@] | ...`` followed by flattens, or
``to_string(@)`` over such a result, grows as 3^n within a short expression, and no
Python thread running that can be stopped. So:

- the expression is checked here, in process, before the route runs: a string, at
  most ``MAXIMUM_EXPRESSION_CHARACTERS``, and valid JMESPath (parsing is linear in the
  expression, so this is cheap);
- the search itself runs in a short-lived child interpreter (``python -I``) with a
  CPU limit, an address-space limit and a wall-clock timeout, and the child answers
  at most ``maximum_characters`` of JSON. A runaway expression costs one killed
  child, never the control plane's event loop.

The library is ``jmespath`` (jmespath/jmespath.py), the JMESPath reference
implementation that boto3 and the AWS CLI use; it was already locked through botocore.
"""

import asyncio
import json
import re
import signal
import sys
from typing import Any

import jmespath
from jmespath.exceptions import JMESPathError
from pydantic import BaseModel, ConfigDict

#: The longest expression accepted. A useful selection is a line, not a program.
MAXIMUM_EXPRESSION_CHARACTERS = 1_000

#: The CPU seconds one search may use in its child.
_CHILD_CPU_SECONDS = 2

#: The wall-clock seconds one search may take, start-up of the child included.
_CHILD_WALL_SECONDS = 10.0

#: The address space of one search's child: the interpreter, the answer, and room for
#: a selection, never the control plane's memory.
_CHILD_ADDRESS_SPACE_BYTES = 768 * 1024 * 1024

#: The keys of one object a shape names; the rest are counted.
_SHAPE_KEYS_SHOWN = 40

#: How many items of a list a shape merges: enough to see past a first item whose
#: optional fields are null, few enough to stay cheap.
_SHAPE_ITEMS_MERGED = 20

#: The missing fields one answer names; an expression rarely has more.
_MISSING_FIELDS_NAMED = 10

#: The values one compared field names when nothing matched.
_COMPARED_VALUES_NAMED = 10

#: How often one search is started: a child that ended before it read the answer said
#: nothing about the expression, so it is started once more.
_CHILD_STARTS = 2

#: How many searches run at once; one more waits for a free slot.
_CONCURRENT_SEARCHES = asyncio.Semaphore(4)

#: The child: reads {"expression", "answer", "limit"} as JSON on standard input and
#: writes one JSON object: {"missing_fields": [...], "compared_values": {...},
#: "selected": ...}, {"too_large": n} or {"problem": "..."}. It imports nothing but the standard library and jmespath.
#:
#: JMESPath answers null both for a field that is null and for one that does not exist.
#: The interpreter below also notes each field of the expression that was looked up in
#: at least one object and was a key of none of them, and the values it met of each
#: field a filter compares with a text: a wrong text matches nothing, like a right one
#: that no item has.
#:
#: The child caps its own CPU time and address space as its first act. We do not set
#: the limits with ``preexec_fn``: that runs Python in the forked copy of the control
#: plane between fork and exec, where the gRPC threads' state can abort the copy
#: (exit status -6, issue #86). Ruff's PLW1509 refuses ``preexec_fn``.
_CHILD_PROGRAM = f"""
import resource
resource.setrlimit(resource.RLIMIT_CPU, ({_CHILD_CPU_SECONDS}, {_CHILD_CPU_SECONDS}))
resource.setrlimit(
    resource.RLIMIT_AS, ({_CHILD_ADDRESS_SPACE_BYTES}, {_CHILD_ADDRESS_SPACE_BYTES})
)
import json, sys
import jmespath
from jmespath.exceptions import JMESPathError
from jmespath.visitor import TreeInterpreter
request = json.load(sys.stdin)
found, missed, compared = set(), {{}}, {{}}
class NotingInterpreter(TreeInterpreter):
    def visit_field(self, node, value):
        if isinstance(value, dict):
            if node["value"] in value:
                found.add(id(node))
            elif value and id(node) not in missed:
                missed[id(node)] = (node["value"], list(value)[:{_SHAPE_KEYS_SHOWN}])
        return super().visit_field(node, value)
    def visit_comparator(self, node, value):
        left, right = node["children"]
        if node["value"] == "eq" and left["type"] == "field" and right["type"] == "literal":
            there = value.get(left["value"]) if isinstance(value, dict) else None
            values = compared.setdefault(left["value"], [])
            there = there[:80] if isinstance(there, str) else there
            is_named = isinstance(there, (str, int, float)) and not isinstance(there, bool)
            if is_named and there not in values and len(values) < {_COMPARED_VALUES_NAMED}:
                values.append(there)
        return super().visit_comparator(node, value)
try:
    parsed = jmespath.compile(request["expression"]).parsed
    selected = NotingInterpreter().visit(parsed, request["answer"])
    text = json.dumps(selected, separators=(",", ":"))
except JMESPathError as error:
    sys.stdout.write(json.dumps({{"problem": str(error)}}))
except RecursionError:
    sys.stdout.write(json.dumps({{"problem": "the expression nests too deeply"}}))
except MemoryError:
    sys.stdout.write(json.dumps({{"problem": "the selection needs more memory than one selection may use"}}))
else:
    if len(text) > request["limit"]:
        sys.stdout.write(json.dumps({{"too_large": len(text)}}))
    else:
        missing = {{}}
        for node_id, (name, fields_there) in missed.items():
            if node_id not in found:
                missing.setdefault(name, fields_there)
        named = [
            {{"name": name, "fields_there": fields_there}}
            for name, fields_there in list(missing.items())[:{_MISSING_FIELDS_NAMED}]
        ]
        sys.stdout.write(
            '{{"missing_fields":' + json.dumps(named)
            + ',"compared_values":' + json.dumps(compared)
            + ',"selected":' + text + "}}"
        )
"""


class MissingField(BaseModel):
    """A field the expression names that no object it was looked up in has."""

    model_config = ConfigDict(extra="forbid", strict=True)

    name: str
    #: The keys of the first object it was looked up in.
    fields_there: list[str]


class Selection(BaseModel):
    """What an expression selected, and the fields it names that are not there."""

    model_config = ConfigDict(extra="forbid", strict=True)

    selected: Any
    missing_fields: list[MissingField]
    #: By field compared with ``==``: the values the answer has there.
    compared_values: dict[str, list[str | int | float]]


def missing_fields_words(missing_fields: list[MissingField]) -> str:
    """The missing fields as one sentence each, naming what is there instead."""
    by_fields_there: dict[tuple[str, ...], list[str]] = {}
    for field in missing_fields:
        by_fields_there.setdefault(tuple(field.fields_there), []).append(field.name)
    return " ".join(
        f"No such field here: {', '.join(f'`{name}`' for name in names)}. "
        f"Fields there: {', '.join(fields_there)}."
        for fields_there, names in by_fields_there.items()
    )


def compared_values_words(compared_values: dict[str, list[str | int | float]]) -> str:
    """The values the answer has where a filter that matched nothing compared."""
    return " ".join(
        f"Values of `{field}` here: {', '.join(str(value) for value in values)}"
        + (", ..." if len(values) >= _COMPARED_VALUES_NAMED else "")
        + "."
        for field, values in compared_values.items()
        if values
    )


class JmespathSelectionError(Exception):
    """The expression cannot be applied; the message says why, in the agent's terms."""


def expression_problem(expression: Any) -> str | None:
    """Why ``expression`` is refused before the operation runs, or None when it is a
    valid JMESPath expression of an accepted length."""
    if not isinstance(expression, str):
        return f"`jmespath` must be a string, not {type(expression).__name__}"
    if not expression.strip():
        return "`jmespath` is empty; leave it out to receive the whole answer"
    if len(expression) > MAXIMUM_EXPRESSION_CHARACTERS:
        return (
            f"`jmespath` is {len(expression)} characters, more than the "
            f"{MAXIMUM_EXPRESSION_CHARACTERS} accepted; select with a shorter expression"
        )
    try:
        jmespath.compile(expression)
    except JMESPathError as error:
        # An unquoted text with a hyphen (state==not-ready) does not even parse; the
        # parser's words do not say why, the hint does.
        hint = unquoted_value_hint(expression)
        return f"`jmespath` is not a valid JMESPath expression: {error}" + (
            f" Likely cause: {hint}" if hint is not None else ""
        )
    except RecursionError:
        return "`jmespath` nests too deeply"
    return None


class JmespathSelectionInterrupted(Exception):
    """The selection could not run, through no fault of the expression: its process ended
    without an answer each time it was started. A defect or a machine out of resources."""


#: The exit statuses of a child its CPU limit ended.
_STOPPED_BY_A_LIMIT = frozenset({-signal.SIGKILL, -signal.SIGXCPU})

#: The most characters of a child's error output that its reason keeps: the last ones,
#: where Python names the exception.
_CHILD_ERROR_CHARACTERS = 500


class _EndedSearch(BaseModel):
    """How one search's child ended: its answer, or its exit status and why."""

    model_config = ConfigDict(extra="forbid", strict=True)

    outcome: dict[str, Any] | None
    return_code: int
    reason: str

    @property
    def stopped_by_a_limit(self) -> bool:
        """Its CPU limit killed it, or its memory limit struck where the child's own
        program does not answer it (while it read the request)."""
        return self.return_code in _STOPPED_BY_A_LIMIT or "MemoryError" in self.reason


async def _search_in_child(request: bytes) -> _EndedSearch:
    """Run one search in a child of its own.

    A child can end before it has read the request (killed by the machine, or failing at
    its start). Writing to it then fails: ``BrokenPipeError`` or ``ConnectionResetError``,
    and under uvloop a ``RuntimeError`` about a closed transport. The child's own end is
    the fact that counts, so it is read and answered, with the write's error beside it.
    """
    child = await asyncio.create_subprocess_exec(
        sys.executable,
        "-I",
        "-c",
        _CHILD_PROGRAM,
        env={},
        stdin=asyncio.subprocess.PIPE,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
    )
    stdout, stderr, write_error = b"", b"", ""
    try:
        async with asyncio.timeout(_CHILD_WALL_SECONDS):
            try:
                stdout, stderr = await child.communicate(request)
            except (OSError, RuntimeError) as error:
                write_error = f"{type(error).__name__}: {error}"
                if child.returncode is None:
                    child.kill()
                await child.wait()
    except TimeoutError:
        if child.returncode is None:
            child.kill()
        await child.wait()
        raise JmespathSelectionError(
            f"the expression took longer than {_CHILD_WALL_SECONDS:.0f} seconds on this "
            "answer and was stopped; select fewer fields or items"
        ) from None
    try:
        outcome = json.loads(stdout) if stdout else None
    except ValueError as error:
        outcome, write_error = None, f"its answer is not JSON: {error}"
    said = stderr.decode("utf-8", errors="replace").strip()[-_CHILD_ERROR_CHARACTERS:]
    return _EndedSearch(
        outcome=outcome if isinstance(outcome, dict) else None,
        return_code=await child.wait(),
        reason=said or write_error or "it wrote no error",
    )


async def select(answer: Any, expression: str, *, maximum_characters: int) -> Selection:
    """The part of ``answer`` that ``expression`` selects, with the fields it misses.

    Raises `JmespathSelectionError` when the expression fails on this answer, its
    selection is larger than ``maximum_characters`` of compact JSON, or it uses more
    time or memory than one selection may; `JmespathSelectionInterrupted` when the
    search itself could not run.
    """
    request = json.dumps(
        {"expression": expression, "answer": answer, "limit": maximum_characters},
        default=str,
    ).encode("utf-8")
    async with _CONCURRENT_SEARCHES:
        ended = await _search_in_child(request)
        for _ in range(_CHILD_STARTS - 1):
            if ended.outcome is not None or ended.stopped_by_a_limit:
                break
            ended = await _search_in_child(request)
    outcome = ended.outcome
    if outcome is None:
        if ended.stopped_by_a_limit:
            raise JmespathSelectionError(
                f"the expression used more than {_CHILD_CPU_SECONDS} seconds of CPU or more "
                "memory than one selection may, and was stopped; select fewer fields or items"
            )
        raise JmespathSelectionInterrupted(
            f"the process that applies the expression ended without an answer {_CHILD_STARTS} "
            f"times (exit status {ended.return_code}: {ended.reason})"
        )
    if "problem" in outcome:
        raise JmespathSelectionError(f"the expression failed on this answer: {outcome['problem']}")
    if "too_large" in outcome:
        raise JmespathSelectionError(
            f"the selection is {outcome['too_large']} characters, more than the "
            f"{maximum_characters} one tool result carries; select fewer fields or items"
        )
    return Selection.model_validate(outcome)


#: A comparison with a bare word: in JMESPath a bare word is a field, so
#: ``state==running`` compares with the field ``running`` (null) and matches nothing.
_COMPARED_WITH_A_BARE_WORD = re.compile(
    r"(?P<field>[A-Za-z_][A-Za-z0-9_.]*)\s*(?P<operator>==|!=)\s*(?P<word>[A-Za-z_][A-Za-z0-9_-]*)"
)


def unquoted_value_hint(expression: str) -> str | None:
    """The likely reason an expression selected nothing when it compares a field with a
    bare word, as a sentence with the quoted form; None when it does not."""
    found = _COMPARED_WITH_A_BARE_WORD.search(expression)
    if found is None:
        return None
    field, operator, word = found["field"], found["operator"], found["word"]
    return (
        f"`{field}{operator}{word}` compares with a field named `{word}`, not the text "
        f"{word!r}: write a text value in single quotes, `{field}{operator}'{word}'` "
        "(true, false and null in backticks: `true`)."
    )


def _merged_shape(first: Any, second: Any) -> Any:
    """Two items' shapes as one: an object's keys from both, and a value's kinds joined
    ("string|null"), null last."""
    if first == second:
        return first
    if isinstance(first, dict) and isinstance(second, dict):
        merged = dict(first)
        for key, shape in second.items():
            merged[key] = _merged_shape(merged[key], shape) if key in merged else shape
        return merged
    if isinstance(first, str) and isinstance(second, str):
        kinds = set(first.split("|")) | set(second.split("|"))
        named = sorted(kind for kind in kinds if kind != "null")
        return "|".join(named + (["null"] if "null" in kinds else []))
    if isinstance(first, (int, float)) and isinstance(second, (int, float)):
        return max(first, second)
    # An object in one item and a plain value (null, mostly) in another: the object
    # says more about what to select.
    return first if isinstance(first, dict) else second


def shape_of(value: Any, depth: int = 2) -> Any:
    """What ``value`` looks like, small enough to answer beside a refusal: the keys of
    an object with the kind of each value, two objects deep, and for a list its length
    and the shape of its items. An agent writes its next expression from this."""
    if isinstance(value, dict):
        if depth == 0:
            return f"object ({len(value)} keys)"
        shown = dict(list(value.items())[:_SHAPE_KEYS_SHOWN])
        shape = {key: shape_of(item, depth - 1) for key, item in shown.items()}
        if len(value) > _SHAPE_KEYS_SHOWN:
            # An object keyed by ids would otherwise be as long as the answer.
            shape["..."] = f"{len(value) - _SHAPE_KEYS_SHOWN} more keys"
        return shape
    if isinstance(value, list):
        if not value:
            return "array (empty)"
        # A list does not use up depth: its items are what the agent selects from. The
        # shape of several items merged, so a field null in the first is still named
        # with its kind ("string|null"), not as "null".
        merged = shape_of(value[0], depth)
        for item in value[1:_SHAPE_ITEMS_MERGED]:
            merged = _merged_shape(merged, shape_of(item, depth))
        return {"array_length": len(value), "items": merged}
    if isinstance(value, bool):
        return "boolean"
    if isinstance(value, (int, float)):
        return "number"
    if isinstance(value, str):
        return "string"
    return "null"
