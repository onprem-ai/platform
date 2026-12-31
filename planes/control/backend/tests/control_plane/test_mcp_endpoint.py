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
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import httpx2
import pytest
from fastapi import status
from fastapi.routing import iter_route_contexts
from httpx import ASGITransport, AsyncClient
from mcp import Client
from mcp.client.streamable_http import streamable_http_client
from sqlalchemy import select

from control_plane import socketio_server as socketio_module
from control_plane.auth import password_hash
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.models import ControlPlaneApiKeyRow, ControlPlaneAuditLogRow
from control_plane.permissions import Role
from tests.control_plane.accounts import store_account
from tests.control_plane.root_certificate_support import add_active_root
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
    main,
    control_plane_api_key: str | None,
    *,
    path: str = "/mcp",
    agent_address: tuple[str, int] = ("127.0.0.1", 123),
    dialled_origin: str = "http://test",
) -> AsyncIterator[Client]:
    """An MCP client connected to the application, with the endpoint's session
    managers running for the connection's lifetime -- entered and left in the test's
    own task, as the application lifespan does in production (an anyio task group
    must be left in the task that entered it). ``path`` picks the view: ``/mcp``
    the hierarchical one, ``/mcp/flat`` the flat one. ``agent_address`` is the address
    and port the agent's requests come from, ``dialled_origin`` the scheme, host and
    port it reaches the control plane at."""
    headers = (
        {"Authorization": f"Bearer {control_plane_api_key}"}
        if control_plane_api_key is not None
        else {}
    )
    http_client = httpx2.AsyncClient(
        transport=httpx2.ASGITransport(app=main.fastapi_app, client=agent_address),
        base_url=dialled_origin,
        headers=headers,
    )
    async with main.run_mcp_session_manager():
        async with Client(
            streamable_http_client(f"{dialled_origin}{path}", http_client=http_client)
        ) as client:
            yield client


def _text_of(result) -> str:
    return "".join(item.text for item in result.content if getattr(item, "type", "") == "text")


def _json_of(result):
    """The JSON block of a describe_operation answer: its last text block, after the
    procedure an operation with a skill starts with."""
    texts = [item.text for item in result.content if getattr(item, "type", "") == "text"]
    return json.loads(texts[-1])


def _instructions(*, hierarchical: bool) -> str:
    from control_plane.agent_skills import list_skill_placements
    from control_plane.mcp_endpoint import server_instructions

    return server_instructions(list_skill_placements(), hierarchical=hierarchical)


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
        listing = _text_of(
            await client.call_tool("describe_operation", {"area": "inference_services"})
        )

    # A few dozen tools, not one per operation.
    assert len(tools) < 60
    read = tools["inference_services_read"]
    change = tools["inference_services_change"]
    assert read.annotations.read_only_hint is True
    assert change.annotations.read_only_hint is False
    # undeploy is in the change tool, which is therefore destructive.
    assert change.annotations.destructive_hint is True
    assert "- undeploy (destructive):" in listing
    assert "list" in read.input_schema["properties"]["operation"]["enum"]
    assert "deploy" in change.input_schema["properties"]["operation"]["enum"]
    # The split area; no live channel, which serves the pages.
    assert "inference_nodes_model_artifacts_change" in tools
    assert not any(name.startswith("live_channels") for name in tools)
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


async def test_an_agent_on_mcp_reads_the_skills_and_the_documents_they_point_to(harness) -> None:
    """An agent connected to the MCP endpoint is equipped as the DevOps agent is: it
    lists the skills, reads one, and reads the documents it points to, with its control
    plane API key. The server's instructions name the tools."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    from control_plane.agent_skills import DOCUMENT_POINTER_PATTERN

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
    hierarchical, flat = _instructions(hierarchical=True), _instructions(hierarchical=False)
    assert "agent_skills_read" in hierarchical and "docs_read" in hierarchical
    assert "agent_skills_get" in flat and "docs_content" in flat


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

    described = _json_of(result)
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
        listing = _text_of(await client.call_tool("describe_operation", {"area": "logs"}))

    # The area's listing names the machine logs on the read operation's line.
    assert "logs_read" in tools
    read_line = next(line for line in listing.splitlines() if line.startswith("- read:"))
    assert "kernel" in read_line
    assert "out-of-memory daemon" in read_line
    described = _json_of(result)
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
    """One documented path under /api/, the prefix the edge forwards: the document a client reads, named in the guide the MCP server's instructions
    point to. The pages outside /api/ the edge never reached are not served."""
    main, browser = harness

    document = await browser.get("/api/v1/openapi.json")
    assert document.status_code == status.HTTP_200_OK
    assert "/api/v1/inference-services/deploy" in document.json()["paths"]
    for unreachable in ("/openapi.json", "/docs", "/redoc"):
        assert (await browser.get(unreachable)).status_code == status.HTTP_404_NOT_FOUND
    from control_plane.docs_content import DOCUMENTATION_DIRECTORY, read_document

    for hierarchical in (True, False):
        assert "OpenAPI" in _instructions(hierarchical=hierarchical)
        assert "(file apis-and-cli.md)" in _instructions(hierarchical=hierarchical)
    guide = read_document(DOCUMENTATION_DIRECTORY, "guides", "apis-and-cli.md", "automation")
    assert guide is not None and "GET /api/v1/openapi.json" in guide.content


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


async def test_an_operation_that_needs_no_body_takes_a_call_without_one(harness) -> None:
    """Its description says "send {} or no body", and an agent that sent none was told that
    'body' is required. Refused here by the route itself, for the account's role."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    call = {"operation": "outbound_proxy_check_destinations"}

    async with _mcp_client(main, control_plane_api_key) as client:
        for arguments in ({}, {"arguments": {}}, {"arguments": {"body": {}}}):
            result = await client.call_tool("config_change", {**call, **arguments})
            assert json.loads(_text_of(result))["status"] == 403, _text_of(result)


async def test_an_areas_tool_answers_describe_operation_too(harness) -> None:
    """An agent took the tool describe_operation for an operation of every area's tool, and was
    refused in half of its tasks."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    named = {"operation": "upload"}

    async with _mcp_client(main, control_plane_api_key) as client:
        for arguments in (named, {"area": "certificates_change", **named}, {}):
            asked = await client.call_tool(
                "certificates_change", {"operation": "describe_operation", "arguments": arguments}
            )
            operation = {"operation": "upload"} if arguments else {}
            right = await client.call_tool(
                "describe_operation", {"area": "certificates", **operation}
            )
            assert not asked.is_error, _text_of(asked)
            assert _text_of(asked) == _text_of(right)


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


async def _list_tools_over_http(main, control_plane_api_key: str, path: str = "/mcp"):
    """One ``tools/list`` request as a client without the SDK sends it, so a refusal is
    read as the HTTP answer it is."""
    async with main.run_mcp_session_manager(), AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as agent:
        return await agent.post(
            path,
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
            headers={**_MCP_HEADERS, "Authorization": f"Bearer {control_plane_api_key}"},
        )


async def test_the_tool_list_is_refused_to_a_bearer_string_that_is_no_key(harness) -> None:
    main, _browser = harness

    for path in ("/mcp", "/mcp/flat"):
        response = await _list_tools_over_http(main, "x", path)

        assert response.status_code == status.HTTP_401_UNAUTHORIZED, path
        assert response.headers["www-authenticate"] == "Bearer"
        assert response.json() == {
            "detail": (
                "The control plane API key is not valid: it is unknown or has been "
                "revoked. Create a new one under Settings → MCP access."
            )
        }
        assert "tools" not in response.text


async def test_a_two_part_key_opens_the_endpoint_and_its_first_half_alone_does_not(
    harness,
) -> None:
    """Agent access by confirmation ends in an ordinary key row, so the gate takes the
    joined key as it takes any key: the agent's check after it got the code (one
    ``initialize``) answers 200, and the first half without the code is refused."""
    import hashlib
    import secrets

    import control_plane.database as database_module

    main, browser = harness
    # The instructions carry the root certificate.
    await add_active_root(database_module.session_factory)
    first_half = f"onprem-cp-{secrets.token_urlsafe(30)}"
    instructions = await browser.get(
        "/api/v1/control-plane/api-keys/agent-access-instructions/get"
    )
    assert instructions.status_code == status.HTTP_200_OK, instructions.text
    ticket = re.search(
        r"&ticket=([A-Za-z0-9_.\-]+)&name=", instructions.json()["instructions_markdown"]
    )
    assert ticket is not None
    created = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={
            "name": "agent-probe",
            "agent_key_half_digest": hashlib.sha256(first_half.encode("utf-8")).hexdigest(),
            "agent_access_ticket": ticket.group(1),
            "lifetime_hours": 8,
            # The browser's own address, which is the agent's here: no password asked.
            "allowed_source_ranges": ["127.0.0.1"],
        },
    )
    assert created.status_code == status.HTTP_201_CREATED, created.text
    assert created.json()["key"] is None
    control_plane_api_key = f"{first_half}.{created.json()['key_second_half']}"

    async with main.run_mcp_session_manager(), AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as agent:
        connected = await agent.post(
            "/mcp",
            json=_MCP_INITIALIZE,
            headers={**_MCP_HEADERS, "Authorization": f"Bearer {control_plane_api_key}"},
        )
        first_half_alone = await agent.post(
            "/mcp",
            json=_MCP_INITIALIZE,
            headers={**_MCP_HEADERS, "Authorization": f"Bearer {first_half}"},
        )
    async with _mcp_client(main, control_plane_api_key) as client:
        tools = (await client.list_tools()).tools

    assert connected.status_code == status.HTTP_200_OK, connected.text
    assert connected.json()["result"]["serverInfo"]["name"]
    assert first_half_alone.status_code == status.HTTP_401_UNAUTHORIZED
    assert "serverInfo" not in first_half_alone.text
    assert "unknown or has been revoked" in first_half_alone.json()["detail"]
    assert tools


async def test_initialize_is_refused_to_a_bearer_string_that_is_no_key(harness) -> None:
    main, _browser = harness
    async with main.run_mcp_session_manager(), AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as agent:
        response = await agent.post(
            "/mcp",
            json=_MCP_INITIALIZE,
            headers={**_MCP_HEADERS, "Authorization": "Bearer x"},
        )

    assert response.status_code == status.HTTP_401_UNAUTHORIZED
    assert "serverInfo" not in response.text
    assert "unknown or has been revoked" in response.json()["detail"]


async def test_a_credential_that_is_not_a_bearer_key_is_refused_with_the_form_it_takes(
    harness,
) -> None:
    main, _browser = harness
    async with main.run_mcp_session_manager(), AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as agent:
        response = await agent.post(
            "/mcp",
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
            headers={**_MCP_HEADERS, "Authorization": "Basic ___probe___"},
        )

    assert response.status_code == status.HTTP_401_UNAUTHORIZED
    assert response.headers["www-authenticate"] == "Bearer"
    assert "must be 'Bearer <control plane API key>'" in response.json()["detail"]


async def test_a_revoked_control_plane_api_key_is_refused_before_the_tool_list(harness) -> None:
    main, browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    listed = await browser.get("/api/v1/control-plane/api-keys/list")
    control_plane_api_keys = listed.json()["control_plane_api_keys"]
    revoked = await browser.post(
        "/api/v1/control-plane/api-keys/revoke",
        json={"control_plane_api_key_id": control_plane_api_keys[0]["control_plane_api_key_id"]},
    )
    assert revoked.status_code == status.HTTP_200_OK, revoked.text

    response = await _list_tools_over_http(main, control_plane_api_key)

    assert response.status_code == status.HTTP_401_UNAUTHORIZED
    assert response.headers["www-authenticate"] == "Bearer"
    assert "unknown or has been revoked" in response.json()["detail"]
    assert "tools" not in response.text


async def test_an_expired_control_plane_api_key_is_refused_with_its_date(harness) -> None:
    main, _browser = harness
    import control_plane.database as database_module

    control_plane_api_key = await _create_control_plane_api_key(main)
    expired_at = datetime.now(UTC) - timedelta(days=1)
    async with database_module.session_factory() as database_session:
        row = (
            await database_session.scalars(
                select(ControlPlaneApiKeyRow).where(ControlPlaneApiKeyRow.name == "mcp")
            )
        ).one()
        row.created_at = datetime.now(UTC) - timedelta(days=31)
        row.expires_at = expired_at
        await database_session.commit()

    response = await _list_tools_over_http(main, control_plane_api_key)

    assert response.status_code == status.HTTP_401_UNAUTHORIZED
    assert response.headers["www-authenticate"] == "Bearer"
    detail = response.json()["detail"]
    assert f"'mcp' expired on {expired_at.date().isoformat()}" in detail
    assert "Settings → MCP access" in detail
    assert "tools" not in response.text


async def test_a_valid_control_plane_api_key_lists_the_tools(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    for path in ("/mcp", "/mcp/flat"):
        async with _mcp_client(main, control_plane_api_key, path=path) as client:
            tools = (await client.list_tools()).tools

        assert tools, path


# ---------------------------------------------------------------------------
# Where a tool call came from
# ---------------------------------------------------------------------------


async def test_a_tool_calls_answer_names_the_url_the_agent_dialled(harness) -> None:
    """The route behind a tool runs in process, so its own Host header names this
    process: a URL in the answer is on the address the agent's request came to."""
    main, browser = harness
    created = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "key-manager", "scopes": ["control-plane-api-keys:write"]},
    )
    assert created.status_code == status.HTTP_201_CREATED, created.text

    async with _mcp_client(
        main, created.json()["key"], dialled_origin="https://192.0.2.20:3443"
    ) as client:
        result = await client.call_tool("control_plane_read", {"operation": "api_keys_list"})

    assert not result.is_error, _text_of(result)
    assert json.loads(_text_of(result))["mcp_endpoint_url"] == "https://192.0.2.20:3443/mcp"


async def test_an_audit_record_of_a_tool_call_carries_the_agents_address(harness) -> None:
    """The route behind a tool runs in process, so its own peer is this process: the
    audit record names the address the agent's request came from instead."""
    main, browser = harness
    import control_plane.database as database_module

    created = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={
            "name": "key-manager",
            "scopes": ["metrics:read", "control-plane-api-keys:write"],
        },
    )
    assert created.status_code == status.HTTP_201_CREATED, created.text

    async with _mcp_client(
        main, created.json()["key"], agent_address=("203.0.113.9", 40000)
    ) as client:
        result = await client.call_tool(
            "control_plane_change",
            {
                "operation": "api_keys_create",
                "arguments": {
                    "name": "made-by-the-agent",
                    "scopes": ["metrics:read"],
                    "lifetime_days": 1,
                },
            },
        )

    assert not result.is_error, _text_of(result)
    async with database_module.session_factory() as database_session:
        records = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "control-plane-api-key.create"
                )
            )
        ).all()
    address_by_key_name = {record.parameters["name"]: record.client_ip for record in records}
    assert address_by_key_name == {
        "key-manager": "127.0.0.1",
        "made-by-the-agent": "203.0.113.9",
    }


async def test_an_action_through_the_mcp_endpoint_is_recorded_as_mcp_and_one_over_the_api_as_api(
    harness,
) -> None:
    """The same route, the same key: the record of a tool call an agent made through
    the MCP endpoint carries the trigger kind ``mcp``, the record of a plain API request
    ``api``. Both name the user and the key, and the audit log's list answers the key's
    name and finds the agent's record by its kind."""
    main, browser = harness
    import control_plane.database as database_module

    created = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={
            "name": "key-manager",
            "scopes": ["metrics:read", "control-plane-api-keys:write"],
        },
    )
    assert created.status_code == status.HTTP_201_CREATED, created.text
    control_plane_api_key = created.json()["key"]
    control_plane_api_key_id = created.json()["control_plane_api_key_id"]

    for path, name in (("/mcp", "made-through-mcp"), ("/mcp/flat", "made-through-mcp-flat")):
        async with _mcp_client(main, control_plane_api_key, path=path) as client:
            # The requesting key works 30 days, so the key it makes is given less.
            arguments = {"name": name, "scopes": ["metrics:read"], "lifetime_days": 1}
            if path == "/mcp":
                result = await client.call_tool(
                    "control_plane_change",
                    {"operation": "api_keys_create", "arguments": arguments},
                )
            else:
                result = await client.call_tool("control_plane_api_keys_create", arguments)
        assert not result.is_error, _text_of(result)
    async with AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as script:
        over_the_api = await script.post(
            "/api/v1/control-plane/api-keys/create",
            json={"name": "made-over-the-api", "scopes": ["metrics:read"], "lifetime_days": 1},
            headers={"Authorization": f"Bearer {control_plane_api_key}"},
        )
    assert over_the_api.status_code == status.HTTP_201_CREATED, over_the_api.text

    async with database_module.session_factory() as database_session:
        records = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "control-plane-api-key.create"
                )
            )
        ).all()
    by_key_name = {record.parameters["name"]: record for record in records}
    assert {name: record.trigger_kind for name, record in by_key_name.items()} == {
        "key-manager": "api",
        "made-through-mcp": "mcp",
        "made-through-mcp-flat": "mcp",
        "made-over-the-api": "api",
    }
    # The trigger of a tool call names the route the tool ran, as an API request's does.
    assert by_key_name["made-through-mcp"].trigger["route"] == (
        "/api/v1/control-plane/api-keys/create"
    )
    assert by_key_name["key-manager"].actor_control_plane_api_key_id is None
    for name in ("made-through-mcp", "made-through-mcp-flat", "made-over-the-api"):
        assert str(by_key_name[name].actor_control_plane_api_key_id) == control_plane_api_key_id
        assert by_key_name[name].actor_username == ADMIN_USERNAME

    listed = await browser.post(
        "/api/v1/audit-log/list",
        json={
            "trigger_kind": "mcp",
            "action": "control-plane-api-key.create",
        },
    )
    assert listed.status_code == status.HTTP_200_OK, listed.text
    listed_records = listed.json()["records"]
    assert sorted(record["parameters"]["name"] for record in listed_records) == [
        "made-through-mcp",
        "made-through-mcp-flat",
    ]
    for record in listed_records:
        assert record["trigger_kind"] == "mcp"
        assert record["actor_control_plane_api_key_id"] == control_plane_api_key_id
        assert record["actor_control_plane_api_key_name"] == "key-manager"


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
    assert "Skill: deploy-model." in (deploy.description or "")
    assert "deploy_profile_path" in json.dumps(deploy.input_schema)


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
        result = await client.call_tool("inference_nodes_overview", {"include_removed": "maybe"})
        direct = await client.call_tool("inference_nodes_overview", {})

    assert result.is_error
    answered = json.loads(_text_of(result))
    assert any("include_removed" in problem for problem in answered["problems"])
    assert answered["tool"] == "inference_nodes_overview"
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
# Selecting part of an answer with jmespath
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
        partly = await client.call_tool(
            "agent_skills_read",
            {"operation": "list", "jmespath": "skills[].{name: name, status: status}"},
        )

    # The selected JSON stays a block of its own; the note names the field beside it.
    selected, note = partly.content
    assert all(row["name"] and row["status"] is None for row in json.loads(selected.text))
    assert note.text.startswith("No such field here: `status`. Fields there: ")
    assert "name" in note.text.partition("Fields there: ")[2]
    assert not partly.is_error
    assert failed.is_error
    answered = json.loads(_text_of(failed))
    assert "sort_by" in answered["error"]
    assert "array_length" in answered["answer_shape"]["skills"]
    assert "skills" not in answered  # never the unfiltered answer
    assert not empty.is_error, _text_of(empty)
    nothing = json.loads(_text_of(empty))
    assert nothing["selected"] == []
    assert "selected nothing" in nothing["note"]
    assert "Every field it looked up exists: no item matched." in nothing["note"]
    assert "Values of `name` here: " in nothing["note"]
    assert "skills" in nothing["answer_shape"]


async def test_describe_operation_says_which_permission_is_needed_and_whether_the_key_has_it(
    harness,
) -> None:
    """A missing permission shows before the work, the conditional one too."""
    main, _ = harness
    key = await _create_control_plane_api_key(main)
    async with _mcp_client(main, key) as client:
        deploy = await client.call_tool(
            "describe_operation", {"area": "inference_services", "operation": "deploy"}
        )
        own = await client.call_tool("control_plane_read", {"operation": "api_keys_get_own"})
        keys = await client.call_tool(
            "describe_operation", {"area": "control_plane", "operation": "api_keys_get_own"}
        )
    described = json.loads(deploy.content[-1].text)
    assert described["needs_permission"] == "inference-services:write"
    assert described["you_have_it"] is True
    assert described["some_calls_also_need"]["permission"] == "model-catalog:write"
    assert described["some_calls_also_need"]["you_have_it"] is False
    assert "model-catalog:write" in json.loads(_text_of(own))["permissions_missing"] or (
        "model-catalog:write" not in json.loads(_text_of(own))["permissions"]
    )
    unneeded = json.loads(keys.content[-1].text)
    assert unneeded["needs_permission"] is None and unneeded["you_have_it"] is True


async def test_every_operation_but_the_own_key_ones_names_its_permission(harness) -> None:
    main, _ = harness
    from control_plane.mcp_endpoint import generate_mcp_catalog

    without = {
        operation.flat_name
        for operation in generate_mcp_catalog(main.fastapi_app).operations
        if operation.required_permission is None
    }
    assert without == {"control_plane_api_keys_get_own", "control_plane_api_keys_revoke_own"}


async def test_a_call_the_control_plane_fails_to_answer_says_so_and_names_its_report(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Never a Python object's text with the code 0; a read says it may be
    repeated, a change says to look first."""
    main, _ = harness
    key = await _create_control_plane_api_key(main)
    from control_plane import mcp_endpoint

    async def broken(self, *_args: object, **_options: object):
        raise RuntimeError("unable to perform operation on <WriteUnixTransport closed=True>")

    monkeypatch.setattr(mcp_endpoint.ControlPlaneMcpServer, "_run", broken)
    async with _mcp_client(main, key) as client:
        read = await client.call_tool("agent_skills_read", {"operation": "list"})
        change = await client.call_tool("inference_services_change", {"operation": "undeploy"})
    assert read.is_error and change.is_error
    read_answer, change_answer = json.loads(_text_of(read)), json.loads(_text_of(change))
    assert "nothing was changed: repeat it" in read_answer["error"]
    assert "read the state before you repeat it" in change_answer["error"]
    for answer in (read_answer, change_answer):
        assert answer["error_report_id"]
        assert "Transport" not in answer["error"]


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


async def test_the_area_listing_names_the_overview_first_and_marks_where_to_start(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        tools = {tool.name: tool for tool in (await client.list_tools()).tools}

        async def listing_of(area: str) -> str:
            # The read tool's section: section 1, after the area's skills when it has any.
            whole = _text_of(await client.call_tool("describe_operation", {"area": area}))
            return whole.split(f"## {area}_read\n\n", 1)[1].split("\n\n## ", 1)[0]

        listing = await listing_of("inference_nodes")
        services = await listing_of("inference_services")
        errors = await listing_of("error_reports")
        catalog_listing = await listing_of("model_catalog")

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
    assert "for deploy_profiles_search" in catalog_jmespath["description"]
    assert ": deploy_profiles[].{" in catalog_jmespath["description"]
    list_line = next(line for line in services.splitlines() if line.startswith("- list:"))
    assert "start with operation `overview`" in list_line
    # Each line names the operation's arguments, so a call needs no lookup either.
    get_line = next(line for line in listing.splitlines() if line.startswith("- get:"))
    assert get_line.endswith("Arguments: inference_node_id.")
    assert "Arguments: include_removed?, administrative_state?." in first_line
    assert "replicas[]{inference_service_replica_id," in services.splitlines()[0]
    assert "deploy_stage (" in services.splitlines()[0]
    assert "Answers {failures: [{plane, domain," in errors.splitlines()[0]
    assert "older_reports_not_counted" in errors.splitlines()[0]
    # The tool's own short description names where to start.
    assert "Start: overview." in (tools["inference_nodes_read"].description or "")
    # A list that declares short rows is where an agent starts, marked by its own name,
    # and points at no overview.
    assert catalog_listing.splitlines()[0].startswith("- deploy_profiles_search: START HERE")
    assert "deploy_profiles_overview" not in catalog_listing
    # An area without an overview names none.
    assert "Start" not in (tools["agent_skills_read"].description or "")
    for hierarchical in (True, False):
        instructions = _instructions(hierarchical=hierarchical)
        assert "Read little" in instructions
        assert "jmespath" in instructions and "overview" in instructions


async def _described_flat(main, control_plane_api_key: str, tool: str) -> dict:
    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        return _json_of(await client.call_tool("describe_operation", {"tool": tool}))


async def test_a_flat_read_tool_carries_a_jmespath_example_over_its_own_answer(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        tools = {tool.name: tool for tool in (await client.list_tools()).tools}
        described = await client.call_tool(
            "describe_operation", {"tool": "inference_services_list"}
        )
        unknown = await client.call_tool("describe_operation", {"tool": "no_such_tool"})

    jmespath_description = tools["inference_services_list"].input_schema["properties"]["jmespath"][
        "description"
    ]
    # The tool's own example over real field names, in two short sentences.
    assert (
        "JMESPath: inference_services[].{inference_service_id: inference_service_id, "
        "deploy_profile_path" in jmespath_description
    )
    assert len(jmespath_description) < 400
    assert (tools["inference_services_overview"].description or "").startswith("START HERE. ")
    assert (tools["inference_services_list"].description or "").startswith(
        "Long: start with inference_services_overview."
    )
    assert not described.is_error, _text_of(described)
    overview = await _described_flat(main, control_plane_api_key, "inference_services_overview")
    # The overview's row fields, which its short description has no room for.
    assert overview["answer_shape"].startswith("{inference_services: [{inference_service_id,")
    answer = _json_of(described)
    assert answer["tool"] == "inference_services_list"
    # The full records' schema is long: its fields are in the shape, the schema a section.
    assert answer["answer_shape"].startswith("{inference_services[]{inference_service_id, ")
    assert "`section` " in answer["output_schema"]
    assert answer["jmespath_example"].startswith("inference_services[].{inference_service_id")
    assert unknown.is_error and "no_such_tool" in _text_of(unknown)


async def test_describe_operation_answers_a_long_output_schema_as_its_own_section(
    harness,
) -> None:
    """An output schema whose definitions repeat once inlined runs to tens of thousands
    of characters (a fresh agent read 19,000 for one list): the default answer names
    the answer's fields in one line and points at the schema, which one more call reads."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        short = await client.call_tool(
            "describe_operation", {"area": "inference_services", "operation": "list"}
        )
        pointer = _json_of(short)["output_schema"]
        number = int(re.search(r"`section` (\d+)", pointer).group(1))
        whole = await client.call_tool(
            "describe_operation",
            {"area": "inference_services", "operation": "list", "section": number},
        )

    assert len(_text_of(short)) < 12_000, len(_text_of(short))
    assert "inference_services" in _json_of(whole)["output_schema"]["properties"]


def test_an_answer_that_is_a_list_is_shaped_by_its_items() -> None:
    """A fresh agent guesses a list's fields from the description and misses; the shape
    names them."""
    from control_plane.mcp_endpoint import McpOperation, _schema_shape

    operation = McpOperation(
        area="___probe___", operation="list", flat_name="___probe____list", title="", summary="",
        description="", kind="read", destructive=False, method="GET", path="/___probe___",
        input_schema={}, query_parameter_names=[], has_body=False,
        output_schema={
            "type": "array",
            "items": {"type": "object", "properties": {"name": {"type": "string"}}},
        },
    )
    assert (_schema_shape(operation) or "").startswith("[{name")


async def test_a_long_read_says_how_to_read_less_next_time(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The answer stays the route's JSON, and a second block names the overview and an
    expression, which works when passed back."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    monkeypatch.setattr("control_plane.mcp_endpoint._LARGE_ANSWER_CHARACTERS", 10)

    async with _mcp_client(main, control_plane_api_key) as client:
        listed = await client.call_tool("inference_services_read", {"operation": "list"})
        overview = await client.call_tool("inference_services_read", {"operation": "overview"})
        hint = listed.content[-1].text
        expression = hint.split('jmespath: "', 1)[1].rsplit('"', 1)[0]
        selected = await client.call_tool(
            "inference_services_read", {"operation": "list", "jmespath": expression}
        )

    assert json.loads(listed.content[0].text) == {"inference_services": []}
    assert "To read less next time" in hint
    assert "operation `overview` of inference_services_read" in hint
    assert expression.startswith("{inference_services: ")
    assert not selected.is_error, _text_of(selected)
    # The overview is where the hint points, so its own hint offers only jmespath.
    assert "operation `overview`" not in "".join(
        block.text for block in overview.content[1:]
    )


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


# ---------------------------------------------------------------------------
# Short where an agent looks first, the skills where it acts
# ---------------------------------------------------------------------------


async def test_the_initialize_answer_fits_into_1500_characters_with_the_skills_rule_first(
    harness,
) -> None:
    """Agents read an answer of unknown length through `head -c 1500`: the whole
    initialize answer, as served, fits, and the skills rule stands in its first 500."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    from control_plane.agent_skills import IMPROVEMENT_ISSUES_URL
    from control_plane.mcp_endpoint import MAXIMUM_INITIALIZE_CHARACTERS

    async with main.run_mcp_session_manager(), AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as agent:
        for path, read_skill in (("/mcp", "agent_skills_read"), ("/mcp/flat", "agent_skills_get")):
            answer = await agent.post(
                path,
                headers={
                    "Authorization": f"Bearer {control_plane_api_key}",
                    "Accept": "application/json, text/event-stream",
                },
                json={
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "initialize",
                    "params": {
                        "protocolVersion": "2025-06-18",
                        "capabilities": {},
                        "clientInfo": {"name": "curl", "version": "8"},
                    },
                },
            )
            assert answer.status_code == status.HTTP_200_OK, answer.text
            text = answer.text
            assert len(text) <= MAXIMUM_INITIALIZE_CHARACTERS, (path, len(text))
            assert text.index(read_skill) < 500, path
            assert "deploy, download, scale or redeploy a model: deploy-model" in text
            assert IMPROVEMENT_ISSUES_URL in text
            assert "Source of each release: that repo, tag v<version>." in text
            assert "These tools, not SSH." in text and "no shell = give it to the user" in text
            assert "no names, addresses or data of this installation" in text


#: The budget of one area tool in ``tools/list``, on average.
MAXIMUM_TOOL_LIST_CHARACTERS_PER_TOOL = 650


async def test_the_tool_list_stays_small(harness) -> None:
    """Every session of every agent loads the whole tool list, so a text that is the same
    on each tool is said once, in the instructions."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    async with _mcp_client(main, control_plane_api_key) as client:
        tools = (await client.list_tools()).tools
    # Agents call the read to start with without a lookup: its argument names are here.
    named = {tool.name: tool.input_schema["properties"].get("arguments", {}).get("description") for tool in tools}
    assert named["model_catalog_read"].startswith("For deploy_profiles_search: query?, gpu_product?")
    assert named["model_catalog_change"] is None
    size = sum(len(tool.model_dump_json(by_alias=True, exclude_none=True)) for tool in tools)
    assert size / len(tools) <= MAXIMUM_TOOL_LIST_CHARACTERS_PER_TOOL, size


#: What a read answers an agent that passes no arguments (docs/architecture/agent-reads.md,
#: R6). More comes on request.
MAXIMUM_DEFAULT_ANSWER_CHARACTERS = 10_000



async def test_a_reads_default_answer_stays_short(harness) -> None:
    """Every read that needs no argument, over this test's nearly empty control plane: it
    finds an answer that is long by itself. A read that grows with its records is held by
    a test of its own, with heavy records."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    from control_plane.mcp_endpoint import generate_mcp_catalog

    reads = {
        operation.flat_name
        for operation in generate_mcp_catalog(main.fastapi_app).operations
        if operation.kind == "read"
        and operation.alias_of is None
        and not operation.input_schema.get("required")
    }

    lengths: dict[str, int] = {}
    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        for name in sorted(reads):
            result = await client.call_tool(name, {})
            if not result.is_error:
                lengths[name] = len(_text_of(result))
    assert len(lengths) >= 30, f"too few reads answered to prove anything: {sorted(lengths)}"
    too_long = {
        name: length
        for name, length in lengths.items()
        if length > MAXIMUM_DEFAULT_ANSWER_CHARACTERS
    }
    assert too_long == {}, "answer less by default, or give agents a read of their own"


async def test_every_tool_description_is_at_most_100_characters_and_names_its_skill(
    harness,
) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    from control_plane.mcp_endpoint import MAXIMUM_TOOL_DESCRIPTION_CHARACTERS

    async with _mcp_client(main, control_plane_api_key) as client:
        hierarchical = {tool.name: tool.description or "" for tool in (await client.list_tools()).tools}
    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        flat = {tool.name: tool.description or "" for tool in (await client.list_tools()).tools}

    too_long = {
        name: len(description)
        for name, description in (hierarchical | flat).items()
        if len(description) > MAXIMUM_TOOL_DESCRIPTION_CHARACTERS
    }
    assert too_long == {}
    assert all(description for description in (hierarchical | flat).values())
    assert "describe_operation" in hierarchical["inference_services_read"]
    assert "deploy-model" in hierarchical["inference_services_change"]
    assert "Skill: triage-alert." in hierarchical["alerts_read"]
    assert "Skill: deploy-model." in flat["inference_services_deploy"]
    assert flat["inference_services_replicas_benchmark_start"].endswith(
        "Skills: measure-gpu-memory, optimize-model."
    )


async def test_describe_operation_starts_with_the_skill_of_the_operation(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    from control_plane.agent_skills import read_skill

    async with _mcp_client(main, control_plane_api_key) as client:
        deploy = await client.call_tool(
            "describe_operation", {"area": "inference_services", "operation": "deploy"}
        )
        benchmark = await client.call_tool(
            "describe_operation",
            {"area": "inference_services", "operation": "replicas_benchmark_start"},
        )
        first_part = await client.call_tool(
            "describe_operation",
            {"area": "inference_services", "operation": "deploy", "section": 1},
        )
        no_part = await client.call_tool(
            "describe_operation",
            {"area": "inference_services", "operation": "deploy", "section": 99},
        )

    procedure = deploy.content[0].text
    assert procedure.startswith("Procedure: skill `deploy-model` (deploy, download, scale or redeploy")
    skill = read_skill("deploy-model")
    assert skill is not None and skill.body in procedure
    assert "Deploy only after the operator confirms" in procedure
    # The skill's table of contents stands within the first 500 characters.
    assert procedure.index("The skill: ") < 500
    # The description after it is long, so it starts with its own table of contents.
    described = _json_of(deploy)
    assert list(described)[0] == "table_of_contents"
    assert "input_schema @" in described["table_of_contents"]
    assert json.loads(_text_of(first_part)) == {"area": "inference_services"}
    assert no_part.is_error
    several = benchmark.content[0].text
    assert "`measure-gpu-memory`" in several and "`optimize-model`" in several
    assert "operation `how_to` of inference_services_read" in several


async def test_describe_operation_with_only_an_area_lists_its_operations_by_tool(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        whole = _text_of(
            await client.call_tool("describe_operation", {"area": "inference_services"})
        )
        change = _text_of(
            await client.call_tool(
                "describe_operation", {"area": "inference_services", "section": 2}
            )
        )

    # Long: its length and table of contents first, then the skills, then each tool.
    assert re.match(r"^\d+ characters, 3 sections \(## headings, ", whole)
    assert whole.index("2 inference_services_change @") < 500
    assert "deploy-model (deploy, download, scale or redeploy a model)" in whole
    assert change.startswith("## inference_services_change")
    assert "- deploy:" in change and "Skill: deploy-model." in change


async def test_how_to_answers_the_skill_from_its_source_in_the_tool_the_agent_uses(
    harness,
) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    from control_plane.agent_skills import read_skill

    async with _mcp_client(main, control_plane_api_key) as client:
        deploy = await client.call_tool(
            "inference_services_read",
            {"operation": "how_to", "arguments": {"name": "deploy-model"}},
        )
        alerts = await client.call_tool("alerts_read", {"operation": "how_to"})
        unnamed = await client.call_tool("inference_services_read", {"operation": "how_to"})
    async with _mcp_client(main, control_plane_api_key, path="/mcp/flat") as client:
        flat = await client.call_tool("alerts_how_to", {})

    assert not deploy.is_error, _text_of(deploy)
    skill = read_skill("deploy-model")
    assert skill is not None
    assert json.loads(_text_of(deploy))["skill"]["body"] == skill.body
    # An area with one skill answers it without a name.
    assert json.loads(_text_of(alerts))["skill"]["name"] == "triage-alert"
    assert json.loads(_text_of(flat))["skill"]["name"] == "triage-alert"
    # An area with several asks which one, naming them.
    assert unnamed.is_error and "'name' is required" in _text_of(unnamed)


async def test_a_successful_change_ends_with_the_skills_next_step(harness) -> None:
    main, _browser = harness
    import httpx

    from control_plane.mcp_endpoint import ControlPlaneMcpServer, _text_result

    async with httpx.AsyncClient() as unused_client:  # noqa: TID251 -- never sends a request
        server = ControlPlaneMcpServer(main.fastapi_app, hierarchical=True, client=unused_client)
    deploy = server.catalog().by_area["inference_services"]["deploy"]
    undeploy = server.catalog().by_area["inference_services"]["undeploy"]
    answer = _text_result({"inference_service_id": "s"})

    def last(result) -> str:
        return result.content[-1].text

    dry_run = server._with_next_step(answer, httpx.Response(200), deploy, {"dry_run": True})
    deployed = server._with_next_step(answer, httpx.Response(200), deploy, {})
    refused = server._with_next_step(
        _text_result({"status": 409}, is_error=True), httpx.Response(409), deploy, {}
    )

    assert last(dry_run).startswith("Next (skill deploy-model): Show the operator")
    assert "Deploy only after the operator confirms." in last(dry_run)
    assert last(deployed).startswith("Next (skill deploy-model): Follow each replica")
    assert len(refused.content) == 1
    assert server._with_next_step(answer, httpx.Response(200), undeploy, {}) is answer


async def test_a_skill_naming_an_operation_the_catalog_lacks_stops_the_catalog(harness) -> None:
    main, _browser = harness
    from control_plane.agent_skills import SkillPlacement
    from control_plane.mcp_endpoint import generate_mcp_catalog

    wrong = SkillPlacement(
        name="wrong", task="t", operations=("inference_services.launch",), next_steps={}
    )
    with pytest.raises(RuntimeError, match="wrong: inference_services.launch"):
        generate_mcp_catalog(main.fastapi_app, skills=[wrong])


async def test_a_long_skill_or_document_is_read_one_section_at_a_time(harness) -> None:
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        whole = await client.call_tool(
            "agent_skills_read", {"operation": "get", "arguments": {"name": "deploy-model"}}
        )
        step = await client.call_tool(
            "agent_skills_read",
            {"operation": "get", "arguments": {"name": "deploy-model", "section": 2}},
        )
        document = await client.call_tool(
            "docs_read",
            {
                "operation": "content",
                "arguments": {
                    "group": "guides", "topic": "authentication", "file": "keycloak.md", "section": 1
                },
            },
        )
        missing = await client.call_tool(
            "docs_read",
            {
                "operation": "content",
                "arguments": {
                    "group": "guides", "topic": "authentication", "file": "keycloak.md", "section": 99
                },
            },
        )

    text = _text_of(whole)
    assert text.startswith('{"table_of_contents":"')
    assert text.index('","skill":') < 500
    assert json.loads(_text_of(step))["skill"]["body"].startswith("## 2. Check, then ask")
    assert json.loads(_text_of(document))["content"].startswith("## What this guide sets up")
    assert missing.is_error and "has no section 99" in _text_of(missing)


def test_every_long_skill_and_published_document_starts_with_its_table_of_contents() -> None:
    from control_plane.agent_skills import (
        HOW_TO_FOLLOW_A_SKILL,
        AgentSkillGetResponse,
        list_skills,
        read_skill,
    )
    from control_plane.docs_content import DOCUMENTATION_DIRECTORY, PUBLISHED_GROUPS, read_document
    from control_plane.text_sections import LONG_ANSWER_CHARACTERS, table_of_contents

    answers: dict[str, tuple[str, str]] = {}
    for summary in list_skills():
        skill = read_skill(summary.name)
        assert skill is not None
        answer = AgentSkillGetResponse(
            table_of_contents=table_of_contents(skill.body),
            skill=skill,
            how_to_follow=HOW_TO_FOLLOW_A_SKILL,
        )
        answers[f"skill {skill.name}"] = (skill.body, answer.model_dump_json())
    for group in PUBLISHED_GROUPS:
        for path in sorted((DOCUMENTATION_DIRECTORY / group).rglob("*.md")):
            if path.name == "README.md":
                continue
            topic = path.parent.name if path.parent.name != group else None
            document = read_document(DOCUMENTATION_DIRECTORY, group, path.name, topic)
            assert document is not None, path
            answers[f"{group}/{path.name}"] = (document.content, document.model_dump_json())

    missing = [
        name
        for name, (body, served) in answers.items()
        if len(body) > LONG_ANSWER_CHARACTERS
        and not (
            served.startswith('{"table_of_contents":"')
            and served.index('",', len('{"table_of_contents":"')) < 500
        )
    ]
    assert missing == []


#: The names in the skills whose source is outside this repository's API, checks and
#: deploy profile format, so no test can read them from it. Each says where it comes
#: from. An entry no skill uses any more fails the test, so the list cannot go stale.
_SKILL_NAMES_FROM_ELSEWHERE = {
    "ai-deploy.yaml": "the deploy profile's own file (the format's file layout)",
    "compose.yaml": "the deploy profile's Compose file (the format's file layout)",
    "README.md": "the deploy profile's README (the catalog's Writing profile texts)",
    "config.json": "a Hugging Face checkpoint's configuration file",
    "num_nextn_predict_layers": "a field of a Hugging Face checkpoint's config.json",
    "--gpu-memory-utilization": "a vLLM option",
    "--max-num-seqs": "a vLLM option",
    "per_process_memory_fraction": "a PyTorch setting",
    "--mem-fraction-static": "an SGLang option",
    "--max-running-requests": "an SGLang option",
    "Desired GPU memory utilization is (…, … GiB)": "a line vLLM prints at start-up",
}


def _schema_has_field(schema: dict, dotted: str) -> bool:
    """Whether ``dotted`` (``runtime.engine``) is a field of the JSON schema, following
    ``$ref`` and the subschemas of ``allOf``, ``anyOf`` and ``oneOf``."""

    def resolved(node: dict) -> dict:
        while "$ref" in node and node["$ref"].startswith("#/"):
            target: Any = schema
            for part in node["$ref"][2:].split("/"):
                target = target[part]
            node = target
        return node

    def children(node: dict) -> list[dict]:
        node = resolved(node)
        found = [node]
        for key in ("allOf", "anyOf", "oneOf"):
            for each in node.get(key, []):
                found.extend(children(each))
        return found

    nodes = [schema]
    for part in dotted.split("."):
        nodes = [
            each["properties"][part]
            for node in nodes
            for each in children(node)
            if part in each.get("properties", {})
        ]
        if not nodes:
            return False
    return True


async def test_every_name_a_skill_writes_comes_from_its_source(harness) -> None:
    """A skill is a procedure: it names what to call and in which order, and leaves every
    other fact to its one source, so the API changing never leaves a skill behind. Each
    name a skill writes in backticks is read from that source here:

    - a tool and its operation, written together ("`<area>_<read|change>`, operation
      `<name>`"): the operation catalog (a fresh agent met `deploy_profiles_detail`);
    - another skill: the skills;
    - a deploy profile check's rule id: the checker's registry;
    - a field of `ai-deploy.yaml` (`runtime.engine`): the format's schema;
    - a name from outside (an engine option): ``_SKILL_NAMES_FROM_ELSEWHERE``.

    An argument or an answer field is never named: the operation's schema is its one
    source (`describe_operation`), and a skill says what to do in words ("as a dry run").
    """
    main, _browser = harness
    from control_plane.agent_skills import list_skill_placements, read_skill
    from control_plane.ai_deploy_schema import AI_DEPLOY_SCHEMA_ID, bundled_schema
    from control_plane.deploy_profile_checks.registry import registered_rules
    from control_plane.mcp_endpoint import DESCRIBE_OPERATION_TOOL, generate_mcp_catalog

    catalog = generate_mcp_catalog(main.fastapi_app)
    tools = {f"{each.area}_{each.kind}" for each in catalog.operations} | {
        DESCRIBE_OPERATION_TOOL
    }
    operation_names = {each.operation for each in catalog.operations}
    placements = list_skill_placements()
    skill_names = {placement.name for placement in placements}
    rule_ids = {each.rule_id for each in registered_rules()}
    format_schema = bundled_schema(AI_DEPLOY_SCHEMA_ID)
    assert format_schema is not None
    pair = re.compile(r"`([a-z_]+)_(read|change)`,?\s+operations?\s+`([a-z_]+)`")
    name = re.compile(r"`([^`]+)`")

    wrong: list[str] = []
    used_from_elsewhere: set[str] = set()
    pairs_checked = 0
    for placement in placements:
        skill = read_skill(placement.name)
        assert skill is not None
        in_pairs: set[int] = set()
        for match in pair.finditer(skill.body):
            pairs_checked += 1
            in_pairs.add(match.start(3) - 1)
            area, kind, operation_name = match.groups()
            operation = catalog.by_area.get(area, {}).get(operation_name)
            if operation is None or operation.kind != kind:
                wrong.append(
                    f"{placement.name}: `{area}_{kind}`, operation `{operation_name}` "
                    "is no operation of that tool"
                )
        for match in name.finditer(skill.body):
            text = match.group(1)
            if match.start() in in_pairs or text in tools or text in skill_names:
                continue
            if text in rule_ids:
                continue
            if text in _SKILL_NAMES_FROM_ELSEWHERE:
                used_from_elsewhere.add(text)
                continue
            if _schema_has_field(format_schema, text):
                continue
            if text in operation_names:
                wrong.append(
                    f"{placement.name}: `{text}` is an operation named without its tool; "
                    "write `<area>_<read|change>`, operation `name`"
                )
                continue
            wrong.append(
                f"{placement.name}: `{text}` is no tool, operation, skill, check rule or "
                "ai-deploy.yaml field; an argument or answer field is the schema's to "
                "name (describe it in words), and a name from elsewhere goes into "
                "_SKILL_NAMES_FROM_ELSEWHERE with its source"
            )

    assert pairs_checked > 20, "the pattern no longer matches how the skills name operations"
    assert not wrong, "\n".join(wrong)
    unused = sorted(set(_SKILL_NAMES_FROM_ELSEWHERE) - used_from_elsewhere)
    assert not unused, f"No skill uses these names any more; remove them: {unused}"


async def test_describe_operation_takes_a_tool_name_as_the_area(harness) -> None:
    """The skills and the tool list write `model_catalog_read`, so an agent passes that
    as the area; it is answered as the area `model_catalog`, not refused."""
    main, _browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        one = await client.call_tool(
            "describe_operation",
            {"area": "model_catalog_read", "operation": "deploy_profiles_search"},
        )
        listing = await client.call_tool(
            "describe_operation", {"area": "inference_services_change"}
        )
        unknown = await client.call_tool("describe_operation", {"area": "no_such_read"})

    assert not one.is_error, _text_of(one)
    assert "deploy_profiles_search" in _text_of(one)
    assert not listing.is_error, _text_of(listing)
    assert "deploy" in _text_of(listing)
    assert unknown.is_error
    assert "model_catalog" in json.loads(_text_of(unknown))["areas"]
