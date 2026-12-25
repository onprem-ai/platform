"""The operator surface table: every operator operation, and which surfaces reach it.

Run over the real application, so the rows are the routes and channels the control
plane actually serves, and the MCP column is checked against the MCP endpoint's own
tool generation rather than a copy.
"""

from collections.abc import AsyncIterator
from pathlib import Path

import pytest
from fastapi import status
from httpx import ASGITransport, AsyncClient

from control_plane.config import settings
from control_plane.database import get_session
from control_plane.live_channels import EVENT_CHANNELS, SNAPSHOT_CHANNELS
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

ADMIN_USERNAME = "admin"
ADMIN_PASSWORD = "a-long-enough-password"


@pytest.fixture
async def signed_in(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[tuple]:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane import main
    import control_plane.database as database_module

    engine, sessions = await create_sqlite_sessions(tmp_path / "operator-surfaces.sqlite")
    monkeypatch.setattr(database_module, "session_factory", sessions)

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    main.fastapi_app.dependency_overrides[get_session] = override_get_session
    async with AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as browser:
        setup = await browser.post(
            "/api/auth/setup", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert setup.status_code == status.HTTP_201_CREATED, setup.text
        yield main, browser
    main.fastapi_app.dependency_overrides.clear()
    await engine.dispose()


async def _groups(browser: AsyncClient) -> list[dict]:
    response = await browser.get("/api/v1/operator-surfaces/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    return response.json()["groups"]


async def _rows(browser: AsyncClient) -> list[dict]:
    """Every row, in the order the table draws them."""
    return [
        row
        for group in await _groups(browser)
        for area in group["areas"]
        for row in area["operations"]
    ]


async def test_every_served_operator_route_is_one_http_row(signed_in) -> None:
    main, browser = signed_in
    rows = await _rows(browser)
    specification = main.fastapi_app.complete_openapi()
    public_paths = main.fastapi_app.openapi()["paths"]
    served = {
        f"{method.upper()} {path}"
        for path, operations in specification["paths"].items()
        for method in operations
        if path != "/health"
    }

    http_operations = [row["operation"] for row in rows if row["group"] == "http"]
    assert sorted(http_operations) == sorted(served)
    # A read made for agents is in no public document and is no command.
    for row in rows:
        if row["group"] == "http":
            public = row["operation"].split(" ", 1)[1] in public_paths
            assert (row["openapi"], row["cli"]) == (public, public), row["operation"]
    # `onprem-ai-ctl api METHOD PATH` sends any route; a live channel is a
    # subscription, not a route.
    assert not any(row["cli"] for row in rows if row["group"] == "websocket")


async def test_other_planes_connections_are_not_operator_operations(signed_in) -> None:
    _main, browser = signed_in
    operations = [row["operation"] for row in await _rows(browser)]

    assert "GET /health" not in operations
    assert not any(operation.startswith(("GET /mcp", "POST /mcp")) for operation in operations)
    assert not any("/v1/chat/completions" in operation for operation in operations)


async def test_the_mcp_column_is_the_mcp_endpoints_own_tool_list(signed_in) -> None:
    main, browser = signed_in
    from control_plane.mcp_endpoint import generate_mcp_catalog

    tools = {
        f"{operation.method} {operation.path}"
        for operation in generate_mcp_catalog(main.fastapi_app).operations
        if operation.method is not None
    }
    rows = await _rows(browser)

    assert {row["operation"] for row in rows if row["group"] == "http" and row["mcp"]} == tools
    # Nothing is browser-only: credential management is an MCP tool like every other
    # command, reached by a key whose scopes name its privileged permission.
    by_operation = {row["operation"]: row for row in rows}
    assert by_operation["POST /api/v1/control-plane/api-keys/create"]["mcp"] is True
    assert by_operation["POST /api/v1/control-plane/api-keys/create"]["admin_ui"] is True


async def test_the_websocket_group_is_the_live_channel_registry(signed_in) -> None:
    _main, browser = signed_in
    websocket_rows = {
        row["operation"]: row for row in await _rows(browser) if row["group"] == "websocket"
    }

    assert set(websocket_rows) == set(SNAPSHOT_CHANNELS) | set(EVENT_CHANNELS)
    for name in SNAPSHOT_CHANNELS:
        assert websocket_rows[name]["mcp"] is True
        assert websocket_rows[name]["openapi"] is True
    for name in EVENT_CHANNELS:
        assert websocket_rows[name]["mcp"] is False
        assert websocket_rows[name]["openapi"] is False
    assert all(row["admin_ui"] for row in websocket_rows.values())


async def test_routes_the_pages_do_not_call_say_so(signed_in) -> None:
    _main, browser = signed_in
    by_operation = {row["operation"]: row for row in await _rows(browser)}

    # Agent-facing reads the pages get over Socket.IO instead.
    assert by_operation["POST /api/v1/live-channels/get"]["admin_ui"] is False
    assert by_operation["GET /api/v1/operator-surfaces/list"]["admin_ui"] is True


async def test_the_table_requires_a_signed_in_user(signed_in) -> None:
    main, _browser = signed_in
    async with AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as anonymous:
        response = await anonymous.get("/api/v1/operator-surfaces/list")
    assert response.status_code == status.HTTP_401_UNAUTHORIZED


async def test_an_mcp_row_carries_what_the_agent_reads(signed_in) -> None:
    main, browser = signed_in
    from control_plane.mcp_endpoint import generate_mcp_catalog

    catalog = generate_mcp_catalog(main.fastapi_app)
    by_operation = {row["operation"]: row for row in await _rows(browser)}

    undeploy = by_operation["POST /api/v1/inference-services/undeploy"]["mcp_operation"]
    agent_reads = catalog.by_area["inference_services"]["undeploy"]
    assert undeploy["area"] == "inference_services"
    assert undeploy["area_title"] == "Inference services"
    assert undeploy["tool"] == "inference_services_change"
    assert undeploy["flat_tool"] == "inference_services_undeploy"
    assert undeploy["destructive"] is True
    assert undeploy["only_reads"] is False
    assert undeploy["description"] == agent_reads.summary
    argument = next(each for each in undeploy["arguments"] if each["name"] == "inference_service_id")
    assert argument["required"] is True
    assert argument["description"] == (
        agent_reads.input_schema["properties"]["inference_service_id"]["description"]
    )

    state = by_operation["POST /api/v1/inference-nodes/set-administrative-state"]["mcp_operation"]
    administrative_state = next(
        each for each in state["arguments"] if each["name"] == "administrative_state"
    )
    assert administrative_state["type"] == 'one of "active", "removed"'


async def test_rows_mcp_does_not_offer_carry_no_mcp_words(signed_in) -> None:
    _main, browser = signed_in
    rows = await _rows(browser)

    assert all((row["mcp_operation"] is None) == (not row["mcp"]) for row in rows)
    websocket = {row["operation"]: row for row in rows if row["group"] == "websocket"}
    for name in SNAPSHOT_CHANNELS:
        assert websocket[name]["mcp_operation"]["tool"] == "live_channels_read"
        assert websocket[name]["mcp_operation"]["operation"] == f"snapshot_{name}"


async def test_http_rows_come_grouped_by_mcp_area(signed_in) -> None:
    _main, browser = signed_in
    http_rows = [row for row in await _rows(browser) if row["group"] == "http"]

    offered = [row for row in http_rows if row["mcp_operation"] is not None]
    areas_in_order = [row["mcp_operation"]["area"] for row in offered]
    # Each area appears as one contiguous run, in area order.
    assert areas_in_order == sorted(areas_in_order)
    # The operations MCP does not offer come after every MCP area.
    first_not_offered = next(
        index for index, row in enumerate(http_rows) if row["mcp_operation"] is None
    )
    assert all(row["mcp_operation"] is None for row in http_rows[first_not_offered:])


async def test_every_http_row_says_what_running_it_does(signed_in) -> None:
    _main, browser = signed_in
    by_operation = {row["operation"]: row for row in await _rows(browser)}

    assert by_operation["GET /api/v1/inference-services/list"]["effect"] == "read_only"
    assert by_operation["POST /api/v1/inference-services/deploy"]["effect"] == "changes_state"
    assert by_operation["POST /api/v1/inference-services/undeploy"]["effect"] == "destructive"
    # Operations MCP does not offer carry it too.
    assert by_operation["POST /api/v1/control-plane/api-keys/revoke"]["effect"] == "destructive"
    assert by_operation["POST /api/auth/login"]["effect"] == "changes_state"
    # It agrees with what the MCP catalog tells an agent.
    for row in by_operation.values():
        if row["mcp_operation"] is None:
            continue
        expected = (
            "read_only"
            if row["mcp_operation"]["only_reads"]
            else "destructive"
            if row["mcp_operation"]["destructive"]
            else "changes_state"
        )
        if row["group"] == "http":
            assert row["effect"] == expected, row["operation"]
    assert all(row["effect"] is None for row in by_operation.values() if row["group"] == "websocket")


async def test_the_answer_comes_grouped_as_the_table_draws_it(signed_in) -> None:
    _main, browser = signed_in
    groups = await _groups(browser)

    assert [group["group"] for group in groups] == ["http", "websocket"]
    assert [group["title"] for group in groups] == ["HTTP", "WebSocket"]
    http_areas = groups[0]["areas"]
    # One area per MCP area, each named, and the operations MCP does not offer last.
    assert http_areas[-1]["area"] is None
    assert http_areas[-1]["title"] == "Not offered over MCP"
    named = [area["area"] for area in http_areas[:-1]]
    assert named == sorted(set(named))
    services = next(area for area in http_areas if area["area"] == "inference_services")
    assert services["title"] == "Inference services"
    assert all(
        row["mcp_operation"]["area"] == "inference_services" for row in services["operations"]
    )


async def test_the_answer_names_the_addresses_on_the_address_the_browser_used(signed_in) -> None:
    _main, browser = signed_in
    response = await browser.get(
        "/api/v1/operator-surfaces/list",
        headers={"host": "10.0.4.10:3443", "x-forwarded-proto": "https"},
    )
    assert response.status_code == status.HTTP_200_OK, response.text
    body = response.json()

    assert body["http_api_base_url"] == "https://10.0.4.10:3443"
    assert body["openapi_document_url"] == "https://10.0.4.10:3443/api/v1/openapi.json"
    assert body["mcp_endpoint_url"] == "https://10.0.4.10:3443/mcp"
