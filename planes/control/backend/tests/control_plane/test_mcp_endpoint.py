"""The MCP endpoint: the control plane's command routes as tools, behind control plane API keys.

The protocol is exercised with the official MCP SDK's own client, in process over
the real application, so the handshake, the tool listing, and the calls are the
ones a real agent client makes. Authentication is the real one -- a control plane
API key minted through the commands a signed-in user uses.
"""

import json
import re
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from datetime import UTC, datetime
from pathlib import Path

import httpx2
import pytest
from fastapi import status
from fastapi.routing import iter_route_contexts
from httpx import ASGITransport, AsyncClient
from mcp import Client
from mcp.client.streamable_http import streamable_http_client

from control_plane import socketio_server as socketio_module
from control_plane.auth import password_hash
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.live_channels import SNAPSHOT_CHANNELS
from control_plane.permissions import Role
from tests.control_plane.accounts import store_account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

ADMIN_USERNAME = "admin"
ADMIN_PASSWORD = "a-long-enough-password"
OPERATOR_USERNAME = "operator"
OPERATOR_PASSWORD = "another-long-enough-password"


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[tuple]:
    """The real application with a SQLite database, its MCP session manager
    running, a signed-in administrator, and an operator who is not one -- whose
    control plane API key the tests call the tools with."""
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane import main
    import control_plane.database as database_module

    engine, sessions = await create_sqlite_sessions(tmp_path / "mcp.sqlite")
    monkeypatch.setattr(database_module, "session_factory", sessions)

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    main.fastapi_app.dependency_overrides[get_session] = override_get_session
    async with AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as browser:
        setup = await browser.post(
            "/api/auth/setup",
            json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD},
        )
        assert setup.status_code == status.HTTP_201_CREATED, setup.text
        async with sessions() as database_session:
            await store_account(database_session, OPERATOR_USERNAME, Role.OPERATOR, password_hash=password_hash.hash(OPERATOR_PASSWORD), created_at=datetime.now(UTC))
            await database_session.commit()
        yield main, browser
    main.fastapi_app.dependency_overrides.clear()
    await engine.dispose()


async def _create_control_plane_api_key(main) -> str:
    """A control plane API key of the operator who is not an administrator,
    minted in the operator's own signed-in browser session."""
    async with AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as operator:
        signed_in = await operator.post(
            "/api/auth/login",
            json={"username": OPERATOR_USERNAME, "password": OPERATOR_PASSWORD},
        )
        assert signed_in.status_code == status.HTTP_200_OK, signed_in.text
        created = await operator.post(
            "/api/v1/control-plane/api-keys/create", json={"name": "mcp"}
        )
        assert created.status_code == status.HTTP_201_CREATED, created.text
        return created.json()["key"]


@asynccontextmanager
async def _mcp_client(
    main, control_plane_api_key: str | None, *, path: str = "/mcp"
) -> AsyncIterator[Client]:
    """An MCP client connected to the application, with the endpoint's session
    managers running for the connection's lifetime -- entered and left in the test's
    own task, as the application lifespan does in production (an anyio task group
    must be left in the task that entered it). ``path`` picks the view: ``/mcp``
    the hierarchical one, ``/mcp/flat`` the flat one."""
    headers = (
        {"Authorization": f"Bearer {control_plane_api_key}"}
        if control_plane_api_key is not None
        else {}
    )
    http_client = httpx2.AsyncClient(
        transport=httpx2.ASGITransport(app=main.fastapi_app),
        base_url="http://test",
        headers=headers,
    )
    async with main.run_mcp_session_manager():
        async with Client(
            streamable_http_client(f"http://test{path}", http_client=http_client)
        ) as client:
            yield client


def _text_of(result) -> str:
    return "".join(item.text for item in result.content if getattr(item, "type", "") == "text")


async def test_a_call_without_a_control_plane_api_key_is_refused_with_a_challenge(harness) -> None:
    main, _browser = harness
    async with main.run_mcp_session_manager(), AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as anonymous:
        for path in ("/mcp", "/mcp/flat"):
            response = await anonymous.post(
                path,
                json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
                headers={"Accept": "application/json, text/event-stream"},
            )
            assert response.status_code == status.HTTP_401_UNAUTHORIZED, path
            assert response.headers["www-authenticate"] == "Bearer"
            assert "MCP access" in response.json()["detail"]


# ---------------------------------------------------------------------------
# Exactly /mcp and /mcp/flat, and no redirect anywhere
# ---------------------------------------------------------------------------

_MCP_INITIALIZE = {
    "jsonrpc": "2.0",
    "id": 1,
    "method": "initialize",
    "params": {
        "protocolVersion": "2025-06-18",
        "capabilities": {},
        "clientInfo": {"name": "___probe___", "version": "0"},
    },
}
_MCP_HEADERS = {"Accept": "application/json, text/event-stream"}


async def test_post_to_the_exact_paths_is_answered_directly(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    async with main.run_mcp_session_manager(), AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as agent:
        for path in ("/mcp", "/mcp/flat"):
            response = await agent.post(
                path,
                json=_MCP_INITIALIZE,
                headers={**_MCP_HEADERS, "Authorization": f"Bearer {control_plane_api_key}"},
            )
            assert response.status_code == status.HTTP_200_OK, (path, response.text)
            assert response.json()["result"]["serverInfo"]["name"]


async def test_the_paths_with_a_trailing_slash_answer_404_naming_the_served_path(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    async with main.run_mcp_session_manager(), AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as agent:
        for path, detail in (
            ("/mcp/", "The MCP endpoint is /mcp, without a trailing slash."),
            (
                "/mcp/flat/",
                "The flat view of the MCP endpoint is /mcp/flat, without a trailing slash.",
            ),
        ):
            response = await agent.post(
                path,
                json=_MCP_INITIALIZE,
                headers={**_MCP_HEADERS, "Authorization": f"Bearer {control_plane_api_key}"},
            )
            assert response.status_code == status.HTTP_404_NOT_FOUND, path
            assert response.json() == {"detail": detail}


def _probe_path(route_path: str) -> str:
    """The route's path with every path parameter filled by an unmistakably unreal value."""
    return re.sub(r"\{[^}]+\}", "___probe___", route_path)


async def test_no_route_answers_with_a_redirect(harness) -> None:
    """Every route of the application, requested with a trailing slash added -- and the
    MCP paths as they are -- answers without a redirect: a path that is not a route
    answers 404, never a 3xx pointing at another spelling."""
    main, _browser = harness
    requests: list[tuple[str, str]] = []
    for route_context in iter_route_contexts(main.fastapi_app.router.routes):
        methods = sorted(route_context.methods or {"GET", "POST"})
        path = _probe_path(route_context.path)
        for method in methods:
            requests.append((method, f"{path}/"))
    for path in ("/mcp", "/mcp/flat", "/mcp/", "/mcp/flat/"):
        for method in ("GET", "POST", "DELETE"):
            requests.append((method, path))
    assert ("GET", "/api/v1/inference-services/list/") in requests
    async with main.run_mcp_session_manager(), AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as anonymous:
        redirected = []
        for method, path in requests:
            response = await anonymous.request(method, path, headers=_MCP_HEADERS)
            if response.is_redirect or 300 <= response.status_code < 400:
                redirected.append(
                    f"{method} {path}: {response.status_code} -> {response.headers.get('location')}"
                )
    assert redirected == []


# ---------------------------------------------------------------------------
# The hierarchical view, /mcp
# ---------------------------------------------------------------------------


async def test_each_area_is_a_read_tool_and_a_change_tool(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        tools = {tool.name: tool for tool in (await client.list_tools()).tools}

    # A few dozen tools, not one per operation.
    assert len(tools) < 60
    read = tools["inference_services_read"]
    change = tools["inference_services_change"]
    assert read.annotations.read_only_hint is True
    assert change.annotations.read_only_hint is False
    # undeploy is in the change tool, which is therefore destructive.
    assert change.annotations.destructive_hint is True
    assert "undeploy (destructive)" in (change.description or "")
    assert "list" in read.input_schema["properties"]["operation"]["enum"]
    assert "deploy" in change.input_schema["properties"]["operation"]["enum"]
    # The split area and the live channel snapshots.
    assert "inference_nodes_model_artifacts_change" in tools
    assert "live_channels_read" in tools
    assert "describe_operation" in tools


async def test_every_command_of_the_browser_is_an_operation(harness) -> None:
    """Everything is possible programmatically: key management, secret reveals,
    accounts, single sign-on and certificates are operations like every other; what a
    key may run is its scopes' decision, not the catalog's. Derived eligibility, never
    a list: sign-in and setup (no signed-in user) and the package download (a file,
    not JSON) are absent."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        tools = (await client.list_tools()).tools

    operations_by_tool = {
        tool.name: set(tool.input_schema["properties"]["operation"]["enum"])
        for tool in tools
        if "enum" in tool.input_schema.get("properties", {}).get("operation", {})
    }
    for tool_name, operation in (
        ("control_plane_change", "api_keys_create"),
        ("control_plane_change", "api_keys_reveal_key"),
        ("api_gateway_change", "keys_reveal_secret"),
        ("env_files_change", "reveal"),
        ("users_read", "list"),
        ("users_change", "add_role"),
        ("config_read", "single_sign_on"),
        ("config_change", "single_sign_on_put"),
        ("certificates_change", "rotate_root"),
        ("certificates_change", "set_source"),
    ):
        assert operation in operations_by_tool[tool_name], (tool_name, operation)
    listed = json.dumps([tool.model_dump(mode="json") for tool in tools])
    assert "auth_" not in listed
    assert "download_package" not in listed


async def test_an_area_tool_runs_the_named_operation(harness) -> None:
    main, browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    direct = await browser.get("/api/v1/inference-services/list")
    assert direct.status_code == status.HTTP_200_OK

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "inference_services_read", {"operation": "list", "arguments": {}}
        )
        without_arguments = await client.call_tool(
            "inference_services_read", {"operation": "list"}
        )

    assert not result.is_error, _text_of(result)
    assert json.loads(_text_of(result)) == direct.json()
    assert json.loads(_text_of(without_arguments)) == direct.json()


async def test_an_operation_answers_the_address_the_agent_reached_the_control_plane_at(harness) -> None:
    """A tool call runs its route in process. The route still answers the address the
    agent itself dialled (the Host of its MCP request and the scheme the edge proxy
    states), never the in-process connection's name: a catalog's git address an agent
    reads over MCP is one it can clone."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    import control_plane.database as database_module
    from control_plane.models import ModelCatalogRow

    model_catalog_id = "0199e1a2-0000-7000-8000-0000000000e1"
    async with database_module.session_factory() as database_session:
        database_session.add(
            ModelCatalogRow(model_catalog_id=model_catalog_id, git_ref="main", created_at=datetime.now(UTC))
        )
        await database_session.commit()
    http_client = httpx2.AsyncClient(
        transport=httpx2.ASGITransport(app=main.fastapi_app),
        base_url="http://test",
        headers={
            "Authorization": f"Bearer {control_plane_api_key}",
            "Host": "192.0.2.10:3443",
            "X-Forwarded-Proto": "https",
        },
    )

    async with main.run_mcp_session_manager():
        async with Client(streamable_http_client("http://test/mcp", http_client=http_client)) as client:
            result = await client.call_tool(
                "model_catalog_read",
                {"operation": "catalogs_git_access", "arguments": {"model_catalog_id": model_catalog_id}},
            )

    assert not result.is_error, _text_of(result)
    access = json.loads(_text_of(result))
    assert access["git_clone_url"] == f"https://192.0.2.10:3443/git/catalogs/{model_catalog_id}.git"
    assert "control-plane" not in _text_of(result)


async def test_an_agent_on_mcp_reads_the_skills_and_the_documents_they_point_to(harness) -> None:
    """An agent connected to the MCP endpoint is equipped as the DevOps agent is: it
    lists the skills, reads one, and reads the documents it points to, with its control
    plane API key. The server's instructions name the tools."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    from control_plane.agent_skills import DOCUMENT_POINTER_PATTERN
    from control_plane.mcp_endpoint import _INSTRUCTIONS_FLAT, _INSTRUCTIONS_HIERARCHICAL

    async with _mcp_client(main, control_plane_api_key) as client:
        listed = await client.call_tool("agent_skills_read", {"operation": "list"})
        assert not listed.is_error, _text_of(listed)
        names = [skill["name"] for skill in json.loads(_text_of(listed))["skills"]]
        assert "triage-alert" in names
        got = await client.call_tool(
            "agent_skills_read", {"operation": "get", "arguments": {"name": "triage-alert"}}
        )
        assert not got.is_error, _text_of(got)
        body = json.loads(_text_of(got))["skill"]["body"]
        group, topic, file = DOCUMENT_POINTER_PATTERN.findall(body)[0]
        arguments = {"group": group, "file": file} | ({"topic": topic} if topic else {})
        document = await client.call_tool(
            "docs_read", {"operation": "content", "arguments": arguments}
        )
        unknown = await client.call_tool(
            "agent_skills_read", {"operation": "get", "arguments": {"name": "no-such-skill"}}
        )

    assert not document.is_error, _text_of(document)
    assert json.loads(_text_of(document))["content"]
    assert unknown.is_error and "triage-alert" in _text_of(unknown)
    assert "agent_skills_read" in _INSTRUCTIONS_HIERARCHICAL and "docs_read" in _INSTRUCTIONS_HIERARCHICAL
    assert "agent_skills_list" in _INSTRUCTIONS_FLAT and "docs_content" in _INSTRUCTIONS_FLAT


async def test_describe_operation_answers_the_exact_arguments(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "describe_operation", {"area": "inference_services", "operation": "deploy"}
        )
        unknown = await client.call_tool(
            "describe_operation", {"area": "inference_services", "operation": "launch"}
        )

    described = json.loads(_text_of(result))
    assert described["tool"] == "inference_services_change"
    assert described["route"] == "POST /api/v1/inference-services/deploy"
    assert described["only_reads"] is False
    assert "deploy_profile_path" in described["input_schema"]["properties"]
    assert unknown.is_error
    assert "deploy" in json.loads(_text_of(unknown))["operations"]


async def test_an_agent_finds_the_machine_logs_of_an_inference_node_in_logs_read(
    harness,
) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        tools = {tool.name: tool for tool in (await client.list_tools()).tools}
        result = await client.call_tool(
            "describe_operation", {"area": "logs", "operation": "read"}
        )

    # The area's description names the machine logs on the read operation's line.
    listing = tools["logs_read"].description or ""
    read_line = next(line for line in listing.splitlines() if line.startswith("- read:"))
    assert "kernel" in read_line
    assert "out-of-memory daemon" in read_line
    described = json.loads(_text_of(result))
    assert described["only_reads"] is True
    schema = json.dumps(described["input_schema"])
    for word in ("host_log", "inference-node-service", "oom-daemon", "since", "until"):
        assert word in schema


async def test_a_missing_argument_is_named_with_the_values_it_takes(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "inference_nodes_cached_file_sets_change",
            {
                "operation": "retry",
                "arguments": {
                    "inference_node_id": "00000000-0000-4000-8000-000000000000",
                    "cache_key": "___probe___--model",
                },
            },
        )

    assert result.is_error
    answered = json.loads(_text_of(result))
    assert "nothing was run" in answered["error"]
    assert answered["problems"] == ["'provider' is required; it takes 'onprem-ai' or 'huggingface'"]
    assert answered["input_schema"]["properties"]["provider"]["enum"] == [
        "onprem-ai",
        "huggingface",
    ]


async def test_an_agent_makes_the_api_gateway_key_it_tests_a_model_with(harness) -> None:
    """An administrator's control plane API key makes an API gateway key over MCP, as
    the browser does: the loop from deploy to a gateway request closes without a
    person."""
    main, browser = harness
    created_key = await browser.post(
        "/api/v1/control-plane/api-keys/create", json={"name": "admin-agent"}
    )
    assert created_key.status_code == status.HTTP_201_CREATED, created_key.text

    async with _mcp_client(main, created_key.json()["key"]) as client:
        tools = {tool.name: tool for tool in (await client.list_tools()).tools}
        result = await client.call_tool(
            "api_gateway_change",
            {"operation": "keys_create", "arguments": {"name": "agent-model-test"}},
        )

    assert "keys_create" in tools["api_gateway_change"].input_schema["properties"]["operation"]["enum"]
    assert "keys_regenerate" in tools["api_gateway_change"].input_schema["properties"]["operation"]["enum"]
    assert not result.is_error, _text_of(result)
    made = json.loads(_text_of(result))
    assert made["name"] == "agent-model-test"
    assert made["key"].startswith("onprem-gw-")


async def test_the_openapi_document_is_served_under_api_and_named_to_agents(harness) -> None:
    """One documented path under /api/, the prefix the edge forwards (issue #154, item
    14): the document a client reads, named in the MCP server's instructions. The
    pages outside /api/ the edge never reached are not served."""
    main, browser = harness

    document = await browser.get("/api/v1/openapi.json")
    assert document.status_code == status.HTTP_200_OK
    assert "/api/v1/inference-services/deploy" in document.json()["paths"]
    for unreachable in ("/openapi.json", "/docs", "/redoc"):
        assert (await browser.get(unreachable)).status_code == status.HTTP_404_NOT_FOUND
    from control_plane.mcp_endpoint import _INSTRUCTIONS_FLAT, _INSTRUCTIONS_HIERARCHICAL

    for instructions in (_INSTRUCTIONS_HIERARCHICAL, _INSTRUCTIONS_FLAT):
        assert "GET /api/v1/openapi.json" in instructions


async def test_describe_operation_names_a_misnamed_argument(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "describe_operation", {"tool": "inference_services", "operation": "deploy"}
        )

    assert result.is_error
    answered = json.loads(_text_of(result))
    assert "None" not in answered["error"]
    assert "'tool' is not an argument of describe_operation" in answered["problems"]
    assert "'area' is required" in answered["problems"]
    assert "inference_services" in answered["areas"]


async def test_wrong_arguments_answer_the_operations_schema_and_run_nothing(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "inference_services_read",
            {"operation": "get", "arguments": {"service_id": "___probe___"}},
        )

    assert result.is_error
    answered = json.loads(_text_of(result))
    assert "nothing was run" in answered["error"]
    assert any(
        "'service_id' is not an argument" in problem and "inference_service_id" in problem
        for problem in answered["problems"]
    ), answered["problems"]
    assert "inference_service_id" in answered["input_schema"]["properties"]
    assert answered["tool"] == "inference_services_read"


async def test_an_operation_on_the_wrong_tool_names_the_right_one(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "inference_services_read", {"operation": "undeploy", "arguments": {}}
        )

    assert result.is_error
    assert "inference_services_change" in json.loads(_text_of(result))["error"]


async def test_arguments_outside_arguments_are_named(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "inference_services_read",
            {"operation": "get", "inference_service_id": "___probe___"},
        )

    assert result.is_error
    answered = json.loads(_text_of(result))
    assert "belong inside `arguments`" in answered["error"]
    assert "inference_service_id" in answered["input_schema"]["properties"]


async def test_a_tool_carries_the_routes_permissions_and_refusal_text(harness) -> None:
    """A control plane API key of an operator who is not an administrator reaches an
    administrator command as a refusal with the route's own status and reason -- the
    permission check is the route's."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "api_gateway_change",
            {"operation": "keys_revoke", "arguments": {"api_gateway_key_id": "___probe___"}},
        )

    assert result.is_error
    refusal = json.loads(_text_of(result))
    assert set(refusal) == {"status", "detail"}
    assert refusal["status"] == 403
    assert "api-gateway-keys:write" in refusal["detail"]
    assert "Administrator" in refusal["detail"]


async def test_a_snapshot_operation_answers_with_the_channels_payload(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    empty_inventory = socketio_module.InferenceServiceInventorySnapshot(
        generated_at=datetime(2026, 9, 26, tzinfo=UTC), inference_nodes_by_id={}, routing_models_by_id={}
    )

    async def fixed_inventory():
        return empty_inventory

    monkeypatch.setattr(socketio_module, "_build_inference_service_inventory", fixed_inventory)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "live_channels_read", {"operation": "snapshot_inference_service_inventory"}
        )

    assert not result.is_error, _text_of(result)
    answered = json.loads(_text_of(result))
    assert answered["channel"] == "inference_service_inventory"
    assert answered["payload"] == empty_inventory.model_dump(mode="json")


async def test_an_unknown_tool_is_refused_with_where_to_look(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool("no_such_tool", {})
        # A flat view's tool name, sent to the hierarchical view: found live, an agent
        # that read the other view's tool list.
        flat_name = await client.call_tool("inference_nodes_overview", {})

    assert result.is_error
    assert "tools/list" in _text_of(result)
    assert "<area>_read" in _text_of(result)
    assert flat_name.is_error
    assert "'inference_nodes_read' with {\"operation\": \"overview\"}" in _text_of(flat_name)


async def test_a_revoked_control_plane_api_key_cannot_call_a_tool(harness) -> None:
    main, browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    listed = await browser.get("/api/v1/control-plane/api-keys/list")
    control_plane_api_keys = listed.json()["control_plane_api_keys"]
    await browser.post(
        "/api/v1/control-plane/api-keys/revoke",
        json={"control_plane_api_key_id": control_plane_api_keys[0]["control_plane_api_key_id"]},
    )

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool("inference_services_read", {"operation": "list"})

    assert result.is_error
    assert json.loads(_text_of(result))["status"] == 401


# ---------------------------------------------------------------------------
# The flat view, /mcp/flat
# ---------------------------------------------------------------------------


async def test_the_flat_view_is_one_tool_per_operation_of_the_same_catalog(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    from control_plane.mcp_endpoint import generate_mcp_catalog

    catalog = generate_mcp_catalog(main.fastapi_app)

    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        tools = {tool.name: tool for tool in (await client.list_tools()).tools}

    assert set(tools) == {operation.flat_name for operation in catalog.operations} | {
        "describe_operation"
    }
    deploy = tools["inference_services_deploy"]
    assert "POST /api/v1/inference-services/deploy" in (deploy.description or "")
    assert "deploy_profile_path" in json.dumps(deploy.input_schema)
    for channel in SNAPSHOT_CHANNELS:
        assert f"live_channels_snapshot_{channel}" in tools


async def test_flat_annotations_tell_a_client_what_a_tool_does_before_it_runs(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        tools = {tool.name: tool for tool in (await client.list_tools()).tools}

    assert tools["inference_services_list"].annotations.read_only_hint is True
    assert tools["inference_services_get"].annotations.read_only_hint is True
    # A proposal books nothing: the deploy page's figures, read-only.
    assert tools["inference_services_propose_replica_placement"].annotations.read_only_hint is True
    # Minting a deploy request id writes nothing: read-only too.
    assert tools["inference_services_begin_deploy"].annotations.read_only_hint is True
    # Reading a log (whole, or like grep and tail), listing logs, or retrieving a
    # package only reads.
    assert tools["logs_read_archive"].annotations.read_only_hint is True
    assert tools["logs_read"].annotations.read_only_hint is True
    assert tools["logs_list"].annotations.read_only_hint is True
    assert tools["error_reports_retrieve_package"].annotations.read_only_hint is True
    assert tools["inference_services_deploy"].annotations.read_only_hint is False
    assert tools["inference_services_deploy"].annotations.destructive_hint is False
    assert tools["inference_services_undeploy"].annotations.destructive_hint is True


async def test_a_flat_tool_with_wrong_arguments_answers_its_schema(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        result = await client.call_tool("inference_nodes_list", {"include_removed": "maybe"})
        direct = await client.call_tool("inference_nodes_list", {})

    assert result.is_error
    answered = json.loads(_text_of(result))
    assert any("include_removed" in problem for problem in answered["problems"])
    assert answered["tool"] == "inference_nodes_list"
    assert "include_removed" in answered["input_schema"]["properties"]
    assert not direct.is_error, _text_of(direct)


def test_a_refusal_carries_its_stable_code_to_the_agent() -> None:
    """A route's X-Refusal-Code reaches the agent as refusal_code, beside the sentence,
    so it decides on the code and never parses the words."""
    import httpx

    from control_plane.mcp_endpoint import ControlPlaneMcpServer

    refused = httpx.Response(
        409,
        json={"detail": "___probe___ Nothing was changed."},
        headers={"X-Refusal-Code": "maintenance-consent-required"},
    )
    result = ControlPlaneMcpServer._result_of(refused)
    body = json.loads(_text_of(result))
    assert result.is_error
    assert body == {"status": 409, "detail": "___probe___ Nothing was changed.", "refusal_code": "maintenance-consent-required"}
    plain = json.loads(_text_of(ControlPlaneMcpServer._result_of(httpx.Response(409, json={"detail": "___probe___"}))))
    assert "refusal_code" not in plain


# ---------------------------------------------------------------------------
# Selecting part of an answer with jmespath (issue #455)
# ---------------------------------------------------------------------------


async def test_a_read_answers_only_what_its_jmespath_selects(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        whole = await client.call_tool("agent_skills_read", {"operation": "list"})
        selected = await client.call_tool(
            "agent_skills_read", {"operation": "list", "jmespath": "skills[].name"}
        )
    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        flat = await client.call_tool("agent_skills_list", {"jmespath": "skills[].name"})

    names = [skill["name"] for skill in json.loads(_text_of(whole))["skills"]]
    assert not selected.is_error, _text_of(selected)
    assert json.loads(_text_of(selected)) == names
    assert len(_text_of(selected)) < len(_text_of(whole))
    assert not flat.is_error, _text_of(flat)
    assert json.loads(_text_of(flat)) == names


async def test_only_read_tools_offer_jmespath(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        tools = {tool.name: tool for tool in (await client.list_tools()).tools}
    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        flat = {tool.name: tool for tool in (await client.list_tools()).tools}

    assert "jmespath" in tools["inference_services_read"].input_schema["properties"]
    assert "jmespath" not in tools["inference_services_change"].input_schema["properties"]
    assert "jmespath" in flat["inference_services_list"].input_schema["properties"]
    assert "jmespath" not in flat["inference_services_deploy"].input_schema["properties"]
    # No outputSchema: a client validates structured content against it, and a
    # selection is by design not the declared shape.
    assert flat["inference_services_list"].output_schema is None


async def test_a_wrong_jmespath_is_refused_before_the_operation_runs(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "agent_skills_read", {"operation": "list", "jmespath": "skills["}
        )

    assert result.is_error
    answered = json.loads(_text_of(result))
    assert "nothing was run" in answered["error"]
    assert any("not a valid JMESPath expression" in problem for problem in answered["problems"])


async def test_a_jmespath_that_fails_on_the_answer_answers_its_shape_not_the_answer(
    harness,
) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        failed = await client.call_tool(
            "agent_skills_read",
            {"operation": "list", "jmespath": "sort_by(skills, &no_such_field)"},
        )
        empty = await client.call_tool(
            "agent_skills_read",
            {"operation": "list", "jmespath": "skills[?name=='no-such-skill']"},
        )

    assert failed.is_error
    answered = json.loads(_text_of(failed))
    assert "sort_by" in answered["error"]
    assert "array_length" in answered["answer_shape"]["skills"]
    assert "skills" not in answered  # never the unfiltered answer
    assert not empty.is_error, _text_of(empty)
    nothing = json.loads(_text_of(empty))
    assert nothing["selected"] == []
    assert "selected nothing" in nothing["note"]
    assert "skills" in nothing["answer_shape"]


async def test_jmespath_on_a_change_tool_runs_nothing_and_says_why(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "inference_services_change",
            {"operation": "undeploy", "arguments": {}, "jmespath": "@"},
        )

    assert result.is_error
    assert "changes state, so nothing was run" in json.loads(_text_of(result))["error"]


async def test_describe_operation_answers_the_output_schema_to_select_from(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "describe_operation", {"area": "agent_skills", "operation": "list"}
        )

    described = json.loads(_text_of(result))
    assert described["selects_with_jmespath"] is True
    assert "skills" in described["output_schema"]["properties"]
    assert described["jmespath_example"].startswith("skills[].{")


# ---------------------------------------------------------------------------
# How visible reading little is to an agent: overview first, jmespath everywhere
# ---------------------------------------------------------------------------


async def test_the_area_tool_lists_the_overview_first_and_marks_where_to_start(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        tools = {tool.name: tool for tool in (await client.list_tools()).tools}
        initialized = client.initialize_result if hasattr(client, "initialize_result") else None

    listing = (tools["inference_nodes_read"].description or "").split("Operations:\n", 1)[1]
    first_line = listing.splitlines()[0]
    assert first_line.startswith("- overview: START HERE")
    # The answer's shape is named -- its list key, its row fields with their vocabularies,
    # one level of nesting -- so the first expression needs no lookup.
    assert "Answers {inference_nodes: [{inference_node_id, display_name," in first_line
    assert "connection_status (connected|disconnected|lost)" in first_line
    assert "administrative_state (active|removed)" in first_line
    assert "compute_devices[]{compute_device_id, kind (gpu|cpu|npu|" in first_line
    assert "maintenance_display_in_maintenance (bool)" in first_line
    assert "display_name, nickname," in first_line
    assert "}], total}." in first_line
    # Each area's jmespath example is over that area's own answers.
    catalog_jmespath = tools["model_catalog_read"].input_schema["properties"]["jmespath"]
    assert "for `deploy_profiles_list`" in catalog_jmespath["description"]
    assert "e.g. `deploy_profiles[].{" in catalog_jmespath["description"]
    list_line = next(line for line in listing.splitlines() if line.startswith("- list:"))
    assert "start with operation `overview`" in list_line
    # Each line names the operation's arguments, so a call needs no lookup either.
    get_line = next(line for line in listing.splitlines() if line.startswith("- get:"))
    assert get_line.endswith("Arguments: inference_node_id.")
    assert "Arguments: include_removed?, administrative_state?." in list_line
    services = (tools["inference_services_read"].description or "").split("Operations:\n")[1]
    assert "replicas[]{inference_service_replica_id," in services.splitlines()[0]
    assert "deploy_stage (" in services.splitlines()[0]
    errors = (tools["error_reports_read"].description or "").split("Operations:\n")[1]
    assert "Answers {error_reports: [{error_report_id," in errors.splitlines()[0]
    assert "next_cursor" in errors.splitlines()[0]
    description = tools["inference_nodes_read"].description or ""
    assert "Start with `overview`" in description and "jmespath" in description
    assert "the schema of its answer" in description
    # A list that declares short rows is where an agent starts, marked by its own name,
    # and points at no overview.
    catalog_listing = (tools["model_catalog_read"].description or "").split("Operations:\n")[1]
    assert catalog_listing.splitlines()[0].startswith("- deploy_profiles_list: START HERE")
    assert "deploy_profiles_overview" not in catalog_listing
    # An area without an overview names none.
    assert "Start with" not in (tools["agent_skills_read"].description or "")
    from control_plane.mcp_endpoint import _INSTRUCTIONS_FLAT, _INSTRUCTIONS_HIERARCHICAL

    for instructions in (_INSTRUCTIONS_HIERARCHICAL, _INSTRUCTIONS_FLAT):
        # Reading little comes before everything but the one sentence saying what the
        # tools are, so a client that shows only the start still shows it.
        assert instructions.index("Read little") < 600
        assert "jmespath" in instructions and "overview" in instructions
    del initialized


async def test_a_flat_read_tool_carries_a_jmespath_example_over_its_own_answer(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        tools = {tool.name: tool for tool in (await client.list_tools()).tools}
        described = await client.call_tool(
            "describe_operation", {"tool": "inference_nodes_list"}
        )
        unknown = await client.call_tool("describe_operation", {"tool": "no_such_tool"})

    jmespath_description = tools["inference_nodes_list"].input_schema["properties"]["jmespath"][
        "description"
    ]
    # The tool's own example over real field names, in two short sentences.
    assert "over this tool's answer" in jmespath_description
    assert (
        "e.g. `inference_nodes[].{inference_node_id: inference_node_id, display_name: "
        "display_name" in jmespath_description
    )
    assert len(jmespath_description) < 400
    assert (tools["inference_nodes_overview"].description or "").startswith(
        "START HERE: one short row per record. Answers {inference_nodes: [{inference_node_id,"
    )
    # What a tool does comes before its route.
    assert not (tools["inference_services_deploy"].description or "").startswith("POST ")
    assert (tools["inference_nodes_list"].description or "").startswith(
        "Full records, long: start with `inference_nodes_overview`."
    )
    assert (tools["inference_nodes_overview"].description or "").startswith("START HERE")
    assert not described.is_error, _text_of(described)
    answer = json.loads(_text_of(described))
    assert answer["tool"] == "inference_nodes_list"
    assert "inference_nodes" in answer["output_schema"]["properties"]
    assert answer["jmespath_example"].startswith("inference_nodes[].{inference_node_id")
    assert unknown.is_error and "no_such_tool" in _text_of(unknown)


async def test_a_long_read_says_how_to_read_less_next_time(harness) -> None:
    """Thirty plain nodes answer more than the long-answer threshold in full: the
    answer stays the route's JSON, and a second block names the overview and an
    expression over this answer's own fields, which works when passed back."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    import uuid

    import control_plane.database as database_module
    from tests.control_plane.model_weight_test_support import add_connected_inference_node

    for index in range(30):
        await add_connected_inference_node(
            database_module.session_factory, uuid.uuid4(), display_name=f"___probe___-{index:02}"
        )

    async with _mcp_client(main, control_plane_api_key) as client:
        listed = await client.call_tool("inference_nodes_read", {"operation": "list"})
        overview = await client.call_tool("inference_nodes_read", {"operation": "overview"})
        hint = listed.content[-1].text
        expression = hint.split('jmespath: "', 1)[1].rsplit('"', 1)[0]
        selected = await client.call_tool(
            "inference_nodes_read", {"operation": "list", "jmespath": expression}
        )

    assert len(listed.content) == 2
    assert len(json.loads(listed.content[0].text)["inference_nodes"]) == 30
    assert "To read less next time" in hint
    assert "operation `overview` of inference_nodes_read" in hint
    assert expression.startswith("inference_nodes[].{inference_node_id: inference_node_id")
    assert not selected.is_error, _text_of(selected)
    assert len(json.loads(_text_of(selected))) == 30
    # The overview is where the hint points, so on the overview itself a hint (when the
    # rows of many nodes are long) offers only jmespath, never the overview again.
    assert "operation `overview`" not in "".join(
        block.text for block in overview.content[1:]
    )
    assert len(json.dumps(json.loads(overview.content[0].text))) < len(listed.content[0].text)


def test_examples_come_from_the_schema_or_the_answer() -> None:
    from control_plane.mcp_endpoint import _example_from_answer, _example_from_schema

    schema = {
        "type": "object",
        "properties": {
            "total": {"type": "integer"},
            "replicas": {
                "type": "array",
                "items": {
                    "type": "object",
                    "properties": {
                        "phase": {}, "inference_service_replica_id": {}, "name": {}, "x": {}
                    },
                },
            },
        },
    }
    assert _example_from_schema(schema) == (
        "replicas[].{inference_service_replica_id: inference_service_replica_id, "
        "name: name, phase: phase}"
    )
    assert _example_from_schema(None) is None
    assert _example_from_answer([{"a": 1, "b": 2}]) == "[].{a: a, b: b}"
    assert _example_from_answer({"status": "ok", "count": 2}) == "{status: status, count: count}"
    assert _example_from_answer("text") is None


async def test_describe_operation_answers_either_views_form(harness) -> None:
    """Found live, twice: an agent calls describe_operation with the other view's
    arguments. Each form names one operation unambiguously, so both views answer both."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        by_tool = await client.call_tool("describe_operation", {"tool": "inference_nodes_overview"})
    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        by_area = await client.call_tool(
            "describe_operation", {"area": "inference_nodes", "operation": "overview"}
        )

    assert not by_tool.is_error, _text_of(by_tool)
    assert json.loads(_text_of(by_tool))["tool"] == "inference_nodes_read"
    assert not by_area.is_error, _text_of(by_area)
    assert json.loads(_text_of(by_area))["tool"] == "inference_nodes_overview"


async def test_the_common_slips_are_named_with_the_fix(harness) -> None:
    """Found by agents calling the live endpoint: an unquoted text value in a filter, and
    a name where an id belongs. Each answers what to write instead."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        unquoted = await client.call_tool(
            "agent_skills_read",
            {"operation": "list", "jmespath": "skills[?name==triage].name"},
        )
        # With a hyphen the same slip does not even parse: refused before anything runs,
        # with the same fix named.
        unparsed = await client.call_tool(
            "agent_skills_read",
            {"operation": "list", "jmespath": "skills[?name==triage-alert].name"},
        )
        by_name = await client.call_tool(
            "inference_nodes_read", {"operation": "get", "arguments": {"inference_node_id": "gpu-7"}}
        )

    assert not unquoted.is_error, _text_of(unquoted)
    answered = json.loads(_text_of(unquoted))
    assert answered["selected"] == []
    assert "name=='triage'" in answered["likely_cause"]
    assert unparsed.is_error
    assert "name=='triage-alert'" in _text_of(unparsed)
    assert by_name.is_error
    refused = json.loads(_text_of(by_name))
    assert "nothing was run" in refused["error"]
    assert any("'gpu-7' is not an id (a UUID)" in problem for problem in refused["problems"])
