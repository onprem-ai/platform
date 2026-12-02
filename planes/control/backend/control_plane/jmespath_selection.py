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
import sys
from typing import Any

import jmespath
from jmespath.exceptions import JMESPathError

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

#: How many searches run at once; one more waits for a free slot.
_CONCURRENT_SEARCHES = asyncio.Semaphore(4)

#: The child: reads {"expression", "answer", "limit"} as JSON on standard input and
#: writes one JSON object: {"selected": ...}, {"too_large": n} or {"problem": "..."}.
#: It imports nothing but the standard library and jmespath.
_CHILD_PROGRAM = """
import json, sys
import jmespath
from jmespath.exceptions import JMESPathError
request = json.load(sys.stdin)
try:
    selected = jmespath.search(request["expression"], request["answer"])
    text = json.dumps(selected, separators=(",", ":"))
except JMESPathError as error:
    sys.stdout.write(json.dumps({"problem": str(error)}))
except RecursionError:
    sys.stdout.write(json.dumps({"problem": "the expression nests too deeply"}))
except MemoryError:
    sys.stdout.write(json.dumps({"problem": "the selection needs more memory than one selection may use"}))
else:
    if len(text) > request["limit"]:
        sys.stdout.write(json.dumps({"too_large": len(text)}))
    else:
        sys.stdout.write('{"selected":' + text + "}")
"""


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


def _limit_child() -> None:
    """Run in the child between fork and exec: cap its CPU time and address space."""
    import resource

    resource.setrlimit(resource.RLIMIT_CPU, (_CHILD_CPU_SECONDS, _CHILD_CPU_SECONDS))
    try:
        resource.setrlimit(
            resource.RLIMIT_AS, (_CHILD_ADDRESS_SPACE_BYTES, _CHILD_ADDRESS_SPACE_BYTES)
        )
    except (ValueError, OSError):
        # macOS (a development machine) does not enforce RLIMIT_AS; the CPU limit
        # and the timeout still hold. The control plane runs on Linux, where it does.
        pass


async def select(answer: Any, expression: str, *, maximum_characters: int) -> Any:
    """The part of ``answer`` that ``expression`` selects.

    Raises `JmespathSelectionError` when the expression fails on this answer, its
    selection is larger than ``maximum_characters`` of compact JSON, or it uses more
    time or memory than one selection may.
    """
    request = json.dumps(
        {"expression": expression, "answer": answer, "limit": maximum_characters},
        default=str,
    ).encode("utf-8")
    async with _CONCURRENT_SEARCHES:
        child = await asyncio.create_subprocess_exec(
            sys.executable,
            "-I",
            "-c",
            _CHILD_PROGRAM,
            env={},
            stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.DEVNULL,
            preexec_fn=_limit_child,  # noqa: PLW1509 -- setrlimit only; no locks or threads touched
        )
        try:
            stdout, _ = await asyncio.wait_for(
                child.communicate(request), timeout=_CHILD_WALL_SECONDS
            )
        except TimeoutError:
            child.kill()
            await child.wait()
            raise JmespathSelectionError(
                f"the expression took longer than {_CHILD_WALL_SECONDS:.0f} seconds on this "
                "answer and was stopped; select fewer fields or items"
            ) from None
    try:
        outcome = json.loads(stdout) if stdout else None
    except ValueError:
        outcome = None
    if not isinstance(outcome, dict):
        raise JmespathSelectionError(
            f"the expression used more than {_CHILD_CPU_SECONDS} seconds of CPU or more "
            "memory than one selection may, and was stopped; select fewer fields or items"
        )
    if "problem" in outcome:
        raise JmespathSelectionError(f"the expression failed on this answer: {outcome['problem']}")
    if "too_large" in outcome:
        raise JmespathSelectionError(
            f"the selection is {outcome['too_large']} characters, more than the "
            f"{maximum_characters} one tool result carries; select fewer fields or items"
        )
    return outcome["selected"]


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
