"""What a read route declares about agents, and what the MCP catalog makes of it.

A small application of its own, because the control plane's reads all start as shared: each
of the four declarations is one route here.
"""

import json

import httpx
import pytest
from fastapi import Depends, HTTPException
from pydantic import BaseModel

from control_plane.admin_ui import admin_ui
from control_plane.agent_reads import (
    agents_only,
    not_for_agents,
    replaced_for_agents,
    shared_with_agents,
)
from control_plane.application import ControlPlaneApplication
from control_plane.auth import require_user
from control_plane.mcp_endpoint import ControlPlaneMcpServer, generate_mcp_catalog

CREDENTIAL = {"Authorization": "Bearer ___probe___"}


class EveryRow(BaseModel):
    rows: list[str]


class Verdict(BaseModel):
    slowest_model: str


def _application() -> ControlPlaneApplication:
    application = ControlPlaneApplication(title="probe", version="1")
    application.dependency_overrides[require_user] = lambda: None

    @application.get("/api/v1/usage/totals", **admin_ui(shared_with_agents()))
    async def totals(_user=Depends(require_user)) -> EveryRow:
        """The totals. Every row: GET /api/v1/usage/everything; not /everything-else."""
        return EveryRow(rows=["total"])

    @application.get("/api/v1/usage/everything", **admin_ui(replaced_for_agents("usage.verdict")))
    async def everything(_user=Depends(require_user)) -> EveryRow:
        """Every row the page draws."""
        return EveryRow(rows=["a", "b"])

    @application.get("/api/v1/usage/verdict", **agents_only())
    async def verdict(_user=Depends(require_user)) -> Verdict:
        """Which model is slowest."""
        return Verdict(slowest_model="b")

    @application.get("/api/v1/usage/layout", **admin_ui(not_for_agents("column widths")))
    async def layout(_user=Depends(require_user)) -> EveryRow:
        """The page's column widths."""
        return EveryRow(rows=[])

    @application.post("/api/v1/usage/reset")
    async def reset(_user=Depends(require_user)) -> EveryRow:
        """Start the totals again. Before: GET /api/v1/usage/totals, and
        /api/v1/usage/verdict. Not offered: GET /api/v1/usage/layout or POST /api/v1/usage/totals."""
        raise HTTPException(status_code=409, detail="Read /api/v1/usage/totals first.")

    @application.get("/api/auth/me")
    async def me() -> dict[str, list[str]]:
        """What the caller may do."""
        return {"permissions": []}

    return application


def _server(application: ControlPlaneApplication, *, hierarchical: bool) -> ControlPlaneMcpServer:
    client = httpx.AsyncClient(  # noqa: TID251 -- in process over ASGI
        transport=httpx.ASGITransport(app=application), base_url="http://test"
    )
    return ControlPlaneMcpServer(application, hierarchical=hierarchical, client=client)


@pytest.fixture(autouse=True)
def no_skills(monkeypatch: pytest.MonkeyPatch) -> None:
    """The shipped skills name operations this small application does not have."""
    monkeypatch.setattr("control_plane.mcp_endpoint.list_skill_placements", lambda: [])


def test_agents_get_the_shared_reads_and_the_ones_made_for_them() -> None:
    catalog = generate_mcp_catalog(_application())
    reads = {name for name, each in catalog.by_area["usage"].items() if each.kind == "read"}
    assert reads == {"totals", "verdict"}
    # Described like every other operation, though no public document holds it.
    verdict = catalog.by_area["usage"]["verdict"]
    assert verdict.summary == "Which model is slowest."
    assert verdict.output_schema is not None
    assert set(verdict.output_schema["properties"]) == {"slowest_model"}


def test_the_openapi_document_leaves_out_the_reads_made_for_agents() -> None:
    application = _application()
    document = application.openapi()
    assert {path for path in document["paths"] if "/usage/" in path} == {
        "/api/v1/usage/totals",
        "/api/v1/usage/everything",
        "/api/v1/usage/layout",
        "/api/v1/usage/reset",
    }
    assert "Verdict" not in document["components"]["schemas"]
    assert application.openapi() is document

    # A route added later is in the next document, as FastAPI does it.
    @application.get("/api/v1/usage/later")
    async def later() -> EveryRow:
        return EveryRow(rows=[])

    assert "/api/v1/usage/later" in application.openapi()["paths"]


def test_a_description_names_the_replacement_of_a_replaced_route() -> None:
    summary = generate_mcp_catalog(_application()).by_area["usage"]["totals"].summary
    assert summary == "The totals. Every row: usage.verdict; not /everything-else."


def test_a_description_names_the_operation_of_every_route_agents_can_call() -> None:
    reset = generate_mcp_catalog(_application()).by_area["usage"]["reset"]
    assert reset.summary == (
        "Start the totals again. Before: usage.totals, and\nusage.verdict. Not offered: "
        "GET /api/v1/usage/layout or POST /api/v1/usage/totals."
    )
    assert reset.description.endswith("\n\nPOST /api/v1/usage/reset")


async def test_a_refusal_names_the_operation_of_a_route_it_names() -> None:
    result = await _server(_application(), hierarchical=True).call_tool_with_credential(
        "usage_change", {"operation": "reset"}, CREDENTIAL
    )
    assert result.is_error
    assert json.loads(result.content[0].text)["detail"] == "Read usage.totals first."


async def test_an_agent_calls_a_read_made_for_it() -> None:
    result = await _server(_application(), hierarchical=True).call_tool_with_credential(
        "usage_read", {"operation": "verdict"}, CREDENTIAL
    )
    assert not result.is_error
    assert json.loads(result.content[0].text) == {"slowest_model": "b"}


@pytest.mark.parametrize(
    ("hierarchical", "tool", "arguments", "instead"),
    [
        (True, "usage_read", {"operation": "everything"}, 'usage_read {"operation": "verdict"}'),
        (
            True,
            "describe_operation",
            {"area": "usage", "operation": "everything"},
            'usage_read {"operation": "verdict"}',
        ),
        (False, "usage_everything", {}, "usage_verdict"),
        (False, "describe_operation", {"tool": "usage_everything"}, "usage_verdict"),
    ],
)
async def test_a_replaced_read_is_refused_with_the_name_of_its_replacement(
    hierarchical: bool, tool: str, arguments: dict, instead: str
) -> None:
    result = await _server(_application(), hierarchical=hierarchical).call_tool_with_credential(
        tool, arguments, CREDENTIAL
    )
    assert result.is_error
    assert result.content[0].text == f"Replaced: call {instead}. Nothing was run."


def test_a_read_that_declares_nothing_stops_the_catalog() -> None:
    application = _application()

    @application.get("/api/v1/usage/forgotten")
    async def forgotten(_user=Depends(require_user)) -> EveryRow:
        return EveryRow(rows=[])

    with pytest.raises(RuntimeError, match="GET /api/v1/usage/forgotten reads and does not"):
        generate_mcp_catalog(application)


def test_a_change_that_declares_an_agent_read_stops_the_catalog() -> None:
    application = _application()

    @application.post("/api/v1/usage/erase", **shared_with_agents())
    async def erase(_user=Depends(require_user)) -> EveryRow:
        return EveryRow(rows=[])

    with pytest.raises(RuntimeError, match="POST /api/v1/usage/erase changes state"):
        generate_mcp_catalog(application)


def test_a_replacement_that_does_not_exist_stops_the_catalog() -> None:
    application = _application()

    @application.get("/api/v1/usage/old", **replaced_for_agents("usage.no_such_read"))
    async def old(_user=Depends(require_user)) -> EveryRow:
        return EveryRow(rows=[])

    with pytest.raises(RuntimeError, match="usage.old declares the replacement"):
        generate_mcp_catalog(application)
