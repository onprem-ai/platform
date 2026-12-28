"""Every MCP operation says what it does, and every argument says what it is.

An agent has only the text of a tool: no page around the button, no label beside
the field. The catalog's descriptions come from the routes themselves -- the
route's docstring, and the ``Field(description=...)`` / ``Query(description=...)``
of each request field and query parameter -- so this test holds every route an
agent can call to that bar. A new route or a new argument without its words fails
here, naming it.
"""

import json
import re
from pathlib import Path

import pytest
from fastapi.routing import APIRoute, iter_route_contexts

from control_plane.config import settings

#: A description shorter than this says what the route is called, not what it does.
_MINIMUM_DESCRIPTION_CHARACTERS = 60

#: A replacement field left as text: a constant's name or a call inside braces.
#: ``{NAME}`` alone is not one: the alert notification secrets are written that way.
_UNFILLED_PYTHON = re.compile(r"\{(?:[A-Z]+_[A-Z0-9_]+|[^{}]*\.join\([^{}]*)\}")


@pytest.fixture
def catalog(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane import main
    from control_plane.mcp_endpoint import generate_mcp_catalog

    return generate_mcp_catalog(main.fastapi_app)


def test_every_operation_describes_what_it_does(catalog) -> None:
    # The text is the route's own docstring.
    undescribed = [
        f"{operation.flat_name} ({operation.method} {operation.path}): {operation.summary!r}"
        for operation in catalog.operations
        if len(operation.summary) < _MINIMUM_DESCRIPTION_CHARACTERS
    ]
    assert undescribed == [], (
        "These MCP operations have no description an agent can act on; write the "
        "route's docstring (what it does, what it changes, when it is refused, where "
        "its ids come from):\n" + "\n".join(undescribed)
    )


def test_every_argument_describes_what_it_is(catalog) -> None:
    undescribed = [
        f"{operation.flat_name}.{name}"
        for operation in catalog.operations
        for name, schema in (operation.input_schema.get("properties") or {}).items()
        if not schema.get("description")
    ]
    assert undescribed == [], (
        "These MCP arguments have no description; give the request field a "
        "Field(description=...) or the query parameter a Query(description=...) "
        "(what it is, where its value comes from, what each allowed value means):\n"
        + "\n".join(undescribed)
    )


def test_no_text_an_agent_reads_holds_unfilled_python(catalog) -> None:
    """Issue #46: a string that lost its ``f`` shows ``{', '.join(...)}`` to the agent."""
    unfilled = [
        f"{operation.flat_name}: {found}"
        for operation in catalog.operations
        for found in _UNFILLED_PYTHON.findall(
            json.dumps([operation.summary, operation.input_schema, operation.output_schema])
        )
    ]
    assert unfilled == [], "These texts miss their f prefix:\n" + "\n".join(unfilled)


def _text_fields(schema: object, name: str = "") -> set[str]:
    """The names of the fields a schema answers as text."""
    if isinstance(schema, list):
        return {found for each in schema for found in _text_fields(each, name)}
    if not isinstance(schema, dict):
        return set()
    found = {name} if schema.get("type") == "string" else set()
    for key, value in schema.items():
        if key in ("properties", "$defs"):
            found |= {each for field in value for each in _text_fields(value[field], field)}
        elif key in ("anyOf", "items"):
            found |= _text_fields(value, name)
    return found


def test_agents_get_a_measurement_as_a_number(catalog) -> None:
    """An agent cannot calculate with "1h30m" or "85 °C"; the web app formats numbers for people."""
    as_text = {
        f"{operation.flat_name}: {name}"
        for operation in catalog.operations
        for name in _text_fields(operation.output_schema)
        if re.search(r"(duration|seconds|minutes|percent|bytes|celsius|watts)$", name)
    }
    assert as_text == set()


def test_only_reads_an_agent_could_call_declare_who_they_answer(catalog) -> None:
    """The catalog refuses a read that declares nothing; this finds a declaration without
    effect, on a route no agent can call (sign-in, health, a file)."""
    from control_plane import main
    from control_plane.agent_reads import AgentsOnly, SharedWithAgents, agent_read_declaration

    offered = {operation.path for operation in catalog.operations}
    without_effect = [
        context.path
        for context in iter_route_contexts(main.fastapi_app.router.routes)
        if isinstance(context.route, APIRoute)
        and isinstance(
            agent_read_declaration(context.route.openapi_extra), (SharedWithAgents, AgentsOnly)
        )
        and context.path not in offered
    ]
    assert without_effect == []
