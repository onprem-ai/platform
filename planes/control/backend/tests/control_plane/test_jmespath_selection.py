"""Selecting part of an answer with an agent's JMESPath expression (issue #455).

The search runs in a limited child interpreter; these tests run the real child.
"""

import sys
from pathlib import Path

import pytest

from control_plane import jmespath_selection
from control_plane.jmespath_selection import (
    MAXIMUM_EXPRESSION_CHARACTERS,
    JmespathSelectionError,
    JmespathSelectionInterrupted,
    compared_values_words,
    expression_problem,
    missing_fields_words,
    select,
    shape_of,
)

ANSWER = {
    "nodes": [
        {"name": "node-a", "state": "connected", "gpus": [{"model": "probe-gpu"}]},
        {"name": "node-b", "state": "lost", "gpus": []},
    ],
    "total": 2,
}


async def test_an_expression_selects_fields_and_filters_items() -> None:
    selection = await select(
        ANSWER, "nodes[?state=='connected'].{name: name, gpus: gpus[].model}",
        maximum_characters=10_000,
    )
    assert selection.selected == [{"name": "node-a", "gpus": ["probe-gpu"]}]
    assert selection.missing_fields == []


async def test_a_field_no_object_has_is_named_with_the_fields_there() -> None:
    selection = await select(
        ANSWER, "nodes[].{name: name, status: status}", maximum_characters=10_000
    )
    assert selection.selected == [
        {"name": "node-a", "status": None},
        {"name": "node-b", "status": None},
    ]
    (missing,) = selection.missing_fields
    assert missing.name == "status"
    assert missing.fields_there == ["name", "state", "gpus"]
    assert missing_fields_words([missing]) == (
        "No such field here: `status`. Fields there: name, state, gpus."
    )


async def test_a_filter_that_matches_nothing_names_the_values_there() -> None:
    selection = await select(ANSWER, "nodes[?state=='offline'].name", maximum_characters=10_000)
    assert selection.selected == []
    assert selection.compared_values == {"state": ["connected", "lost"]}
    assert compared_values_words(selection.compared_values) == (
        "Values of `state` here: connected, lost."
    )
    answer = {"rows": [{"on": True}, {"on": None}, {}]}
    flags = await select(answer, "rows[?on==`false`]", maximum_characters=10_000)
    assert flags.selected == []
    assert compared_values_words(flags.compared_values) == ""


@pytest.mark.parametrize(
    "expression",
    [
        # Null in one object, absent in the other: the field exists.
        "rows[].reason",
        # Looked up in null and in nothing: neither says that the field does not exist.
        "rows[].reason.code",
        "empty[].anything",
    ],
)
async def test_a_field_that_is_null_or_only_sometimes_there_is_not_missing(expression) -> None:
    answer = {"rows": [{"reason": None}, {"other": 1}], "empty": []}
    selection = await select(answer, expression, maximum_characters=10_000)
    assert selection.missing_fields == []


@pytest.mark.parametrize(
    ("expression", "named"),
    [
        (42, "must be a string"),
        ("  ", "is empty"),
        ("nodes[", "not a valid JMESPath expression"),
        ("a" * (MAXIMUM_EXPRESSION_CHARACTERS + 1), "more than the"),
    ],
)
def test_a_refused_expression_is_named_before_anything_runs(expression, named) -> None:
    problem = expression_problem(expression)
    assert problem is not None and named in problem


def test_a_valid_expression_has_no_problem() -> None:
    assert expression_problem("nodes[].name") is None


async def test_an_expression_that_fails_on_the_answer_says_why() -> None:
    with pytest.raises(JmespathSelectionError, match="sort_by"):
        await select(ANSWER, "sort_by(nodes, &no_such_field)", maximum_characters=10_000)


async def test_a_selection_larger_than_one_result_is_refused_with_its_size() -> None:
    with pytest.raises(JmespathSelectionError, match="more than the 10 one tool result carries"):
        await select(ANSWER, "nodes", maximum_characters=10)


async def test_a_search_past_its_time_is_stopped(monkeypatch: pytest.MonkeyPatch) -> None:
    # No time at all: the child cannot answer before the deadline, whatever it does.
    monkeypatch.setattr(jmespath_selection, "_CHILD_WALL_SECONDS", 0)
    with pytest.raises(JmespathSelectionError, match="was stopped"):
        await select(ANSWER, "nodes[].name", maximum_characters=10_000)


async def test_a_child_its_cpu_limit_killed_is_reported_as_the_limit(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(
        jmespath_selection, "_CHILD_PROGRAM", "import os, signal; os.kill(os.getpid(), signal.SIGKILL)"
    )
    with pytest.raises(JmespathSelectionError, match="seconds of CPU or more memory"):
        await select(ANSWER, "nodes[].name", maximum_characters=10_000)


async def test_a_child_that_ends_early_once_is_started_again(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    """Issue #39: a child gone before it read the answer said nothing about the call."""
    marker = tmp_path / "started-once"
    monkeypatch.setattr(
        jmespath_selection,
        "_CHILD_PROGRAM",
        f"import os\nif not os.path.exists({str(marker)!r}):\n"
        f"    open({str(marker)!r}, 'w').close()\n    os._exit(3)\n"
        + jmespath_selection._CHILD_PROGRAM,
    )
    # An answer larger than a pipe holds, so writing it meets the closed pipe.
    large = {**ANSWER, "padding": "x" * 1_000_000}
    selection = await select(large, "nodes[].name", maximum_characters=10_000)
    assert selection.selected == ["node-a", "node-b"]


async def test_a_child_that_never_answers_is_a_defect_with_its_reason(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(jmespath_selection, "_CHILD_PROGRAM", "raise SystemExit('___probe___ broken start')")
    with pytest.raises(JmespathSelectionInterrupted, match="exit status 1: ___probe___ broken start"):
        await select(ANSWER, "nodes[].name", maximum_characters=10_000)


async def test_a_write_to_a_child_already_gone_never_reaches_the_caller_as_a_transport(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """What uvloop raises when the child ended before the request was written."""

    class GoneChild:
        returncode = 3

        async def communicate(self, _request: bytes) -> tuple[bytes, bytes]:
            raise RuntimeError("unable to perform operation on <WriteUnixTransport closed=True>")

        async def wait(self) -> int:
            return 3

    async def start(*_args: object, **_options: object) -> GoneChild:
        return GoneChild()

    monkeypatch.setattr(jmespath_selection.asyncio, "create_subprocess_exec", start)
    with pytest.raises(JmespathSelectionInterrupted, match="ended without an answer 2 times"):
        await select(ANSWER, "nodes[].name", maximum_characters=10_000)


@pytest.mark.skipif(
    sys.platform != "linux", reason="RLIMIT_AS is enforced on Linux, where the control plane runs"
)
async def test_an_expression_that_grows_exponentially_is_stopped_by_the_childs_limits() -> None:
    """Each pipe stage triples the answer; serializing 3^25 copies cannot finish
    within one selection's memory or CPU."""
    expression = " | ".join(["[@,@,@]"] * 25) + " | to_string(@)"
    with pytest.raises(JmespathSelectionError):
        await select(ANSWER, expression, maximum_characters=10_000)


def test_the_shape_names_keys_and_the_items_of_a_list() -> None:
    assert shape_of(ANSWER) == {
        "nodes": {
            "array_length": 2,
            "items": {
                "name": "string",
                "state": "string",
                # node-b has no GPU; node-a's list says what one holds.
                "gpus": {"array_length": 1, "items": "object (1 keys)"},
            },
        },
        "total": "number",
    }


def test_a_field_null_in_the_first_item_is_named_with_its_kind() -> None:
    shape = shape_of([{"nickname": None, "x": 1}, {"nickname": "gpu-7", "x": 2, "late": True}])
    assert shape["items"] == {"nickname": "string|null", "x": "number", "late": "boolean"}


def test_a_comparison_with_a_bare_word_is_named_with_its_quoted_form() -> None:
    from control_plane.jmespath_selection import unquoted_value_hint

    hint = unquoted_value_hint("inference_nodes[?connection_status==connected].display_name")
    assert hint is not None
    assert "connection_status=='connected'" in hint
    assert unquoted_value_hint("inference_nodes[?connection_status=='connected']") is None


def test_the_shape_of_an_object_keyed_by_ids_stays_short() -> None:
    shape = shape_of({f"id-{index}": index for index in range(100)})
    assert len(shape) == 41
    assert shape["..."] == "60 more keys"
