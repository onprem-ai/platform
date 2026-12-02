"""Selecting part of an answer with an agent's JMESPath expression (issue #455).

The search runs in a limited child interpreter; these tests run the real child.
"""

import sys

import pytest

from control_plane import jmespath_selection
from control_plane.jmespath_selection import (
    MAXIMUM_EXPRESSION_CHARACTERS,
    JmespathSelectionError,
    expression_problem,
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
    selected = await select(
        ANSWER, "nodes[?state=='connected'].{name: name, gpus: gpus[].model}",
        maximum_characters=10_000,
    )
    assert selected == [{"name": "node-a", "gpus": ["probe-gpu"]}]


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


async def test_a_child_that_dies_without_an_answer_is_reported(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    # What a child killed by its CPU or memory limit leaves: no output at all.
    monkeypatch.setattr(jmespath_selection, "_CHILD_PROGRAM", "import os; os._exit(9)")
    with pytest.raises(JmespathSelectionError, match="was stopped"):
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
