"""The error trace policy at every failure path, through the real application.

Each failure path -- a route's own 4xx, FastAPI's 422, the router's 404 and 405, a
409, a 5xx, the MCP endpoint's 401 and trailing-slash 404, an MCP tool call's refused
or failed route call, an authentication refusal -- is asserted for what it leaves:
the error report written or not, its id in the body exactly when one was written, the
audit event written or not (with the source address, and never a credential), and the
count in the refused-request series. Then the policy's own commands: read, replace,
validation, warnings, the audit of a change, and a stored rule above a default changing
the outcome (docs/architecture/error-trace-policy.md).
"""

import json
from collections.abc import AsyncIterator
from datetime import UTC, datetime
from pathlib import Path

import pytest
from fastapi import status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select

from control_plane.auth import password_hash
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.error_reports.store import get_error_report, list_error_reports
from control_plane.error_trace_policy import WARNING_NO_REPORT_FOR_PAGES
from control_plane.models import ControlPlaneAuditLogRow
from control_plane.package_store import MemoryPackageStore
from control_plane.refused_request_series import refused_request_counter
from control_plane.permissions import Role
from tests.control_plane.accounts import store_account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_mcp_endpoint import _mcp_client, _text_of

ADMIN_USERNAME = "___probe___admin"
ADMIN_PASSWORD = "___probe___-a-long-enough-password"
OPERATOR_USERNAME = "___probe___operator"
OPERATOR_PASSWORD = "___probe___-another-long-enough-password"
POLICY_GET = "/api/v1/settings/error-trace-policy/get"
POLICY_UPDATE = "/api/v1/settings/error-trace-policy/update"
_MCP_HEADERS = {"Accept": "application/json, text/event-stream"}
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


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[tuple]:
    """The real application on SQLite with error reports configured, a signed-in
    administrator's browser, and an operator who is not one."""
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane import main
    import control_plane.database as database_module

    engine, sessions = await create_sqlite_sessions(tmp_path / "traces.sqlite")
    monkeypatch.setattr(database_module, "session_factory", sessions)

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    async def _no_collection(error_report_id: str) -> None:
        del error_report_id

    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_no_collection,
    )
    refused_request_counter.clear()
    main.fastapi_app.dependency_overrides[get_session] = override_get_session
    async with AsyncClient(
        transport=ASGITransport(app=main.fastapi_app, raise_app_exceptions=False),
        base_url="http://test",
    ) as browser:
        setup = await browser.post(
            "/api/auth/setup", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert setup.status_code == status.HTTP_201_CREATED, setup.text
        async with sessions() as database_session:
            await store_account(database_session, OPERATOR_USERNAME, Role.OPERATOR, password_hash=password_hash.hash(OPERATOR_PASSWORD), created_at=datetime.now(UTC))
            await database_session.commit()
        await _clear_audit(sessions)
        yield main, browser, sessions
    main.fastapi_app.dependency_overrides.clear()
    configure_error_reports()
    refused_request_counter.clear()
    await engine.dispose()


async def _clear_audit(sessions) -> None:
    """Forget the setup's own records, so each test reads only what it caused."""
    async with sessions() as database_session:
        for row in (await database_session.scalars(select(ControlPlaneAuditLogRow))).all():
            await database_session.delete(row)
        await database_session.commit()


async def _audit_rows(sessions, action: str | None = None) -> list[ControlPlaneAuditLogRow]:
    async with sessions() as database_session:
        statement = select(ControlPlaneAuditLogRow).order_by(ControlPlaneAuditLogRow.occurred_at)
        if action is not None:
            statement = statement.where(ControlPlaneAuditLogRow.action == action)
        return list((await database_session.scalars(statement)).all())


async def _reports(sessions):
    async with sessions() as database_session:
        return await list_error_reports(database_session)


def _anonymous(main) -> AsyncClient:
    return AsyncClient(
        transport=ASGITransport(app=main.fastapi_app, raise_app_exceptions=False),
        base_url="http://test",
    )


async def _create_control_plane_api_key(main) -> str:
    async with _anonymous(main) as operator:
        signed_in = await operator.post(
            "/api/auth/login",
            json={"username": OPERATOR_USERNAME, "password": OPERATOR_PASSWORD},
        )
        assert signed_in.status_code == status.HTTP_200_OK, signed_in.text
        created = await operator.post("/api/v1/control-plane/api-keys/create", json={"name": "mcp"})
        assert created.status_code == status.HTTP_201_CREATED, created.text
        return created.json()["key"]


# ---------------------------------------------------------------------------
# The support email: a signed-in page's failure leaves a report it names
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("path", "body", "expected_status"),
    [
        # FastAPI's own 422: the body does not fit the command.
        ("/api/v1/error-reports/get", {"error_report_id": "not-a-uuid"}, 422),
        # A route's own 404.
        ("/api/v1/error-reports/get", {"error_report_id": "01a11636-0000-7000-8000-000000000000"}, 404),
    ],
)
async def test_a_signed_in_pages_failure_writes_a_report_and_names_it(
    harness, path, body, expected_status
) -> None:
    main, browser, sessions = harness

    response = await browser.post(path, json=body)
    await drain_seed_tasks()

    assert response.status_code == expected_status, response.text
    answered = response.json()
    async with sessions() as database_session:
        stored = await get_error_report(database_session, answered["error_report_id"])
    assert stored is not None
    assert stored.error.code == f"request-refused-{expected_status}"
    (record,) = await _audit_rows(sessions, "request.refused")
    assert record.error_report_id == answered["error_report_id"]
    assert record.parameters["caller"] == "ui"
    assert record.parameters["authentication"] == "authenticated"
    assert record.actor_username == ADMIN_USERNAME
    assert refused_request_counter.counts() == {
        ("ui", "authenticated", "4xx", "/api/v1/error-reports/get"): 1
    }


async def test_a_signed_in_operators_403_writes_a_report_and_names_it(harness) -> None:
    main, _browser, sessions = harness
    async with _anonymous(main) as operator:
        await operator.post(
            "/api/auth/login", json={"username": OPERATOR_USERNAME, "password": OPERATOR_PASSWORD}
        )
        await _clear_audit(sessions)
        response = await operator.post("/api/v1/error-reports/list", json={})
    await drain_seed_tasks()

    assert response.status_code == 403
    answered = response.json()
    assert "error-reports:read" in answered["detail"]
    assert set(answered) == {"detail", "error_report_id"}
    (report,) = await _reports(sessions)
    assert report.error_report_id == answered["error_report_id"]
    (record,) = await _audit_rows(sessions, "request.refused")
    assert record.actor_username == OPERATOR_USERNAME
    assert record.parameters["status_code"] == 403


async def test_the_router_404_and_405_of_a_signed_in_page_are_reported(harness) -> None:
    main, browser, sessions = harness

    not_found = await browser.post("/api/v1/no-such-area/no-such-command", json={})
    wrong_method = await browser.get(POLICY_GET)
    await drain_seed_tasks()

    assert not_found.status_code == 404
    assert "contact support with the error report id" in not_found.json()["detail"]
    assert wrong_method.status_code == 405
    ids = {not_found.json()["error_report_id"], wrong_method.json()["error_report_id"]}
    assert {report.error_report_id for report in await _reports(sessions)} == ids
    assert refused_request_counter.counts()[("ui", "authenticated", "4xx", "unrouted")] == 1
    assert refused_request_counter.counts()[("ui", "authenticated", "4xx", POLICY_GET)] == 1


# ---------------------------------------------------------------------------
# Unauthenticated and rejected: an audit event with the source address, no report
# ---------------------------------------------------------------------------


async def test_an_unauthenticated_request_is_audited_with_its_source_and_writes_no_report(
    harness,
) -> None:
    main, _browser, sessions = harness
    async with _anonymous(main) as anonymous:
        refused = await anonymous.post("/api/v1/error-reports/list", json={})
        unrouted = await anonymous.post("/api/v1/no-such-area/no-such-command", json={})
    await drain_seed_tasks()

    assert refused.status_code == 401
    assert refused.json() == {"detail": "Not authenticated"}
    assert unrouted.status_code == 404
    assert "error_report_id" not in unrouted.json()
    # No report was written, so the sentence promises none.
    assert "error report" not in unrouted.json()["detail"]
    assert await _reports(sessions) == []
    records = await _audit_rows(sessions, "request.refused")
    assert len(records) == 2
    for record in records:
        assert record.client_ip == "127.0.0.1"
        assert record.actor_user_id is None and record.actor_username is None
        assert record.parameters["caller"] == "api"
        assert record.parameters["authentication"] == "unauthenticated"
        assert record.outcome == "refused"
    assert {record.parameters["status_code"] for record in records} == {401, 404}
    assert refused_request_counter.counts() == {
        ("api", "unauthenticated", "4xx", "/api/v1/error-reports/list"): 1,
        ("api", "unauthenticated", "4xx", "unrouted"): 1,
    }


async def test_a_rejected_control_plane_api_key_is_audited_without_the_key(harness) -> None:
    main, _browser, sessions = harness
    unknown_key = "___probe___-not-a-real-control-plane-api-key"
    async with _anonymous(main) as client:
        response = await client.post(
            "/api/v1/error-reports/list",
            json={},
            headers={"Authorization": f"Bearer {unknown_key}"},
        )
    await drain_seed_tasks()

    assert response.status_code == 401
    assert "error_report_id" not in response.json()
    assert await _reports(sessions) == []
    (record,) = await _audit_rows(sessions, "request.refused")
    assert record.parameters["authentication"] == "rejected"
    assert record.parameters["caller"] == "api"
    assert record.client_ip == "127.0.0.1"
    assert record.trigger_kind == "api"
    stored = json.dumps(
        [record.parameters, record.trigger, record.outcome_reason, record.targets]
    )
    assert unknown_key not in stored
    assert refused_request_counter.counts() == {
        ("api", "rejected", "4xx", "/api/v1/error-reports/list"): 1
    }


async def test_a_refused_sign_in_is_audited_once_as_its_own_action(harness) -> None:
    main, _browser, sessions = harness
    async with _anonymous(main) as client:
        response = await client.post(
            "/api/auth/login",
            json={"username": ADMIN_USERNAME, "password": "___probe___-wrong-password"},
        )
    await drain_seed_tasks()

    assert response.status_code == 401
    assert await _reports(sessions) == []
    actions = [record.action for record in await _audit_rows(sessions)]
    assert actions == ["auth.login-failed"]
    assert refused_request_counter.counts() == {
        ("api", "rejected", "4xx", "/api/auth/login"): 1
    }


# ---------------------------------------------------------------------------
# The MCP endpoint: its own refusals, and a tool call's route call
# ---------------------------------------------------------------------------


async def test_the_mcp_401_is_audited_and_writes_no_report(harness) -> None:
    main, _browser, sessions = harness
    async with main.run_mcp_session_manager(), _anonymous(main) as anonymous:
        response = await anonymous.post(
            "/mcp", json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, headers=_MCP_HEADERS
        )
    await drain_seed_tasks()

    assert response.status_code == 401
    assert response.headers["www-authenticate"] == "Bearer"
    assert "error_report_id" not in response.json()
    assert await _reports(sessions) == []
    (record,) = await _audit_rows(sessions, "request.refused")
    assert record.parameters["caller"] == "mcp"
    assert record.parameters["authentication"] == "unauthenticated"
    assert refused_request_counter.counts() == {("mcp", "unauthenticated", "4xx", "/mcp"): 1}


async def test_a_rejected_key_at_the_mcp_endpoint_is_audited_once_without_the_key(harness) -> None:
    """The endpoint's own gate refuses a key that does not verify, before the protocol
    layer: one audit record, as a rejected ``mcp`` caller, and no report."""
    main, _browser, sessions = harness
    unknown_key = "___probe___-not-a-real-control-plane-api-key"
    async with main.run_mcp_session_manager(), _anonymous(main) as agent:
        response = await agent.post(
            "/mcp",
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
            headers={**_MCP_HEADERS, "Authorization": f"Bearer {unknown_key}"},
        )
    await drain_seed_tasks()

    assert response.status_code == 401
    assert response.headers["www-authenticate"] == "Bearer"
    assert response.json() == {
        "detail": (
            "The control plane API key is not valid: it is unknown or has been "
            "revoked. Create a new one under Settings → MCP access."
        )
    }
    assert await _reports(sessions) == []
    (record,) = await _audit_rows(sessions, "request.refused")
    assert record.parameters["caller"] == "mcp"
    assert record.parameters["authentication"] == "rejected"
    assert record.parameters["path"] == "/mcp"
    assert record.client_ip == "127.0.0.1"
    # Refused at the endpoint's own gate, before any tool call: still through MCP.
    assert record.trigger_kind == "mcp"
    assert record.actor_user_id is None and record.actor_username is None
    stored = json.dumps(
        [record.parameters, record.trigger, record.outcome_reason, record.targets]
    )
    assert unknown_key not in stored
    assert refused_request_counter.counts() == {("mcp", "rejected", "4xx", "/mcp"): 1}


async def _create_limited_control_plane_api_key(main, allowed_source_ranges: list[str]) -> str:
    """A key of the operator that works only from ``allowed_source_ranges``."""
    async with _anonymous(main) as operator:
        signed_in = await operator.post(
            "/api/auth/login",
            json={"username": OPERATOR_USERNAME, "password": OPERATOR_PASSWORD},
        )
        assert signed_in.status_code == status.HTTP_200_OK, signed_in.text
        created = await operator.post(
            "/api/v1/control-plane/api-keys/create",
            json={"name": "limited", "allowed_source_ranges": allowed_source_ranges},
        )
        assert created.status_code == status.HTTP_201_CREATED, created.text
        return created.json()["key"]


async def test_a_key_from_outside_its_address_limit_is_audited_once_as_a_rejected_credential(
    harness,
) -> None:
    """The address refusal takes the path of an expired key: no report, one
    ``request.refused`` record with the reason and the address the request came from,
    and never the addresses the key works from."""
    main, _browser, sessions = harness
    control_plane_api_key = await _create_limited_control_plane_api_key(main, ["203.0.113.0/24"])
    await _clear_audit(sessions)
    async with _anonymous(main) as client:
        response = await client.post(
            "/api/v1/error-reports/list",
            json={},
            headers={"Authorization": f"Bearer {control_plane_api_key}"},
        )
    await drain_seed_tasks()

    assert response.status_code == 401
    assert response.headers["www-authenticate"] == "Bearer"
    assert "error_report_id" not in response.json()
    assert "'limited' does not work from 127.0.0.1" in response.json()["detail"]
    assert await _reports(sessions) == []
    (record,) = await _audit_rows(sessions)
    assert record.action == "request.refused"
    assert record.parameters["authentication"] == "rejected"
    assert record.parameters["caller"] == "api"
    assert record.parameters["status_code"] == 401
    assert record.client_ip == "127.0.0.1"
    assert record.trigger_kind == "api"
    assert record.outcome == "refused"
    assert "'limited' does not work from 127.0.0.1" in record.outcome_reason
    assert record.actor_user_id is None and record.actor_username is None
    stored = json.dumps(
        [record.parameters, record.trigger, record.outcome_reason, record.targets]
    )
    assert control_plane_api_key not in stored
    assert "203.0.113" not in stored
    assert refused_request_counter.counts() == {
        ("api", "rejected", "4xx", "/api/v1/error-reports/list"): 1
    }


async def test_a_key_from_outside_its_address_limit_is_refused_at_the_mcp_endpoint(
    harness,
) -> None:
    """The limit holds on both doors: the MCP endpoint's gate uses the same verifier,
    and answers nothing of the protocol."""
    main, _browser, sessions = harness
    control_plane_api_key = await _create_limited_control_plane_api_key(main, ["203.0.113.0/24"])
    await _clear_audit(sessions)
    async with main.run_mcp_session_manager(), _anonymous(main) as agent:
        response = await agent.post(
            "/mcp",
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
            headers={**_MCP_HEADERS, "Authorization": f"Bearer {control_plane_api_key}"},
        )
    await drain_seed_tasks()

    assert response.status_code == 401
    assert response.headers["www-authenticate"] == "Bearer"
    assert "'limited' does not work from 127.0.0.1" in response.json()["detail"]
    assert "tools" not in response.text
    assert await _reports(sessions) == []
    (record,) = await _audit_rows(sessions)
    assert record.action == "request.refused"
    assert record.parameters["caller"] == "mcp"
    assert record.parameters["authentication"] == "rejected"
    assert record.client_ip == "127.0.0.1"
    assert record.trigger_kind == "mcp"
    assert refused_request_counter.counts() == {("mcp", "rejected", "4xx", "/mcp"): 1}


async def test_the_mcp_trailing_slash_404_of_an_agent_writes_no_report(harness) -> None:
    main, _browser, sessions = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    await _clear_audit(sessions)
    async with main.run_mcp_session_manager(), _anonymous(main) as agent:
        response = await agent.post(
            "/mcp/",
            json=_MCP_INITIALIZE,
            headers={**_MCP_HEADERS, "Authorization": f"Bearer {control_plane_api_key}"},
        )
    await drain_seed_tasks()

    assert response.status_code == 404
    assert response.json() == {"detail": "The MCP endpoint is /mcp, without a trailing slash."}
    assert await _reports(sessions) == []
    (record,) = await _audit_rows(sessions, "request.refused")
    assert record.parameters["caller"] == "mcp"
    assert record.parameters["authentication"] == "authenticated"
    assert record.actor_username == OPERATOR_USERNAME
    assert refused_request_counter.counts() == {("mcp", "authenticated", "4xx", "/mcp/"): 1}


async def test_an_agents_refused_tool_call_writes_no_report(harness) -> None:
    main, _browser, sessions = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    await _clear_audit(sessions)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "error_reports_read", {"operation": "search", "arguments": {}}
        )
    await drain_seed_tasks()

    assert result.is_error
    refusal = json.loads(_text_of(result))
    assert set(refusal) == {"status", "detail"}
    assert refusal["status"] == 403
    assert "error-reports:read" in refusal["detail"]
    assert await _reports(sessions) == []
    (record,) = await _audit_rows(sessions, "request.refused")
    assert record.parameters["caller"] == "mcp"
    assert record.parameters["path"] == "/api/v1/error-reports/search"
    # The agent's tool call: through MCP, as this user, with this key.
    assert record.trigger_kind == "mcp"
    assert record.actor_username == OPERATOR_USERNAME
    assert record.actor_control_plane_api_key_id is not None
    assert refused_request_counter.counts() == {
        ("mcp", "authenticated", "4xx", "/api/v1/error-reports/search"): 1
    }


async def test_an_agents_failed_tool_call_is_reported_and_the_result_names_it(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    main, _browser, sessions = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    from control_plane import error_trace_policy_api

    async def _explode(_session):
        raise RuntimeError("___probe___ the policy could not be read")

    monkeypatch.setattr(error_trace_policy_api, "read_stored_rules", _explode)

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "settings_read", {"operation": "error_trace_policy_get", "arguments": {}}
        )
    await drain_seed_tasks()

    assert result.is_error
    answered = json.loads(_text_of(result))
    assert answered["status"] == 500
    (report,) = await _reports(sessions)
    assert answered["error_report_id"] == report.error_report_id
    assert refused_request_counter.counts() == {
        ("mcp", "authenticated", "5xx", POLICY_GET): 1
    }


async def test_the_mcp_endpoint_offers_the_policy_commands(harness) -> None:
    main, _browser, _sessions = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    async with _mcp_client(main, control_plane_api_key) as client:
        tools = {tool.name: tool for tool in (await client.list_tools()).tools}
    assert "error_trace_policy_get" in tools["settings_read"].input_schema["properties"][
        "operation"
    ]["enum"]
    assert "error_trace_policy_update" in tools["settings_change"].input_schema["properties"][
        "operation"
    ]["enum"]


# ---------------------------------------------------------------------------
# The policy's commands
# ---------------------------------------------------------------------------


async def test_the_policy_answers_the_shipped_defaults_after_the_stored_rules(harness) -> None:
    main, browser, _sessions = harness
    response = await browser.post(POLICY_GET, json={})
    assert response.status_code == 200, response.text
    rules = response.json()["rules"]
    assert [rule["source"] for rule in rules] == ["shipped_default"] * 4
    assert [rule["position"] for rule in rules] == [1, 2, 3, 4]
    assert all(rule["warnings"] == [] for rule in rules)


async def test_an_update_replaces_the_list_answers_warnings_and_is_audited(harness) -> None:
    main, browser, sessions = harness
    stored = {
        "caller": "ui",
        "authentication": "authenticated",
        "status": "404",
        "path": "/api/v1/inference-nodes/*",
        "error_report": False,
        "audit": True,
        "metric": True,
        "log_level": "info",
    }

    updated = await browser.post(POLICY_UPDATE, json={"rules": [stored]})
    assert updated.status_code == 200, updated.text
    first = updated.json()["rules"][0]
    assert first["source"] == "stored"
    assert first["warnings"] == [WARNING_NO_REPORT_FOR_PAGES]
    read = await browser.post(POLICY_GET, json={})
    assert read.json() == updated.json()
    assert len(read.json()["rules"]) == 5

    replaced = await browser.post(POLICY_UPDATE, json={"rules": []})
    assert [rule["source"] for rule in replaced.json()["rules"]] == ["shipped_default"] * 4

    records = await _audit_rows(sessions, "settings.error-trace-policy.update")
    assert len(records) == 2
    assert records[0].parameters["rules_before"] == []
    assert records[0].parameters["rules_after"] == [stored]
    assert records[1].parameters["rules_before"] == [stored]
    assert records[1].parameters["rules_after"] == []
    assert records[0].actor_username == ADMIN_USERNAME


async def test_an_update_refuses_each_problem_by_its_rule(harness) -> None:
    main, browser, _sessions = harness
    base = {
        "caller": "*",
        "authentication": "authenticated",
        "path": "*",
        "error_report": True,
        "audit": True,
        "metric": True,
        "log_level": "warning",
    }
    response = await browser.post(
        POLICY_UPDATE,
        json={
            "rules": [
                {**base, "status": "4xx"},
                {**base, "status": "404"},
                {**base, "status": "4x"},
            ]
        },
    )
    assert response.status_code == 422
    problems = response.json()["detail"]
    assert [problem["loc"] for problem in problems] == [
        ["body", "rules", 2, "status"],
        ["body", "rules", 1],
    ]
    assert "can never match" in problems[1]["msg"]
    # The refusal is itself a signed-in page's failure: a report, named beside it.
    assert response.json()["error_report_id"]
    read = await browser.post(POLICY_GET, json={})
    assert len(read.json()["rules"]) == 4


async def test_only_an_administrator_may_update(harness) -> None:
    main, _browser, _sessions = harness
    async with _anonymous(main) as operator:
        await operator.post(
            "/api/auth/login", json={"username": OPERATOR_USERNAME, "password": OPERATOR_PASSWORD}
        )
        assert (await operator.post(POLICY_GET, json={})).status_code == 200
        refused = await operator.post(POLICY_UPDATE, json={"rules": []})
    assert refused.status_code == 403


async def test_a_stored_rule_above_a_default_changes_the_outcome(harness) -> None:
    """A rule that reports anonymous refusals and counts nothing: the next anonymous
    refusal writes a report and is not counted."""
    main, browser, sessions = harness
    updated = await browser.post(
        POLICY_UPDATE,
        json={
            "rules": [
                {
                    "caller": "api",
                    "authentication": "unauthenticated",
                    "status": "401",
                    "path": "/api/v1/error-reports/*",
                    "error_report": True,
                    "audit": False,
                    "metric": False,
                    "log_level": "off",
                }
            ]
        },
    )
    assert updated.status_code == 200, updated.text
    assert len(updated.json()["rules"][0]["warnings"]) == 1
    await _clear_audit(sessions)
    refused_request_counter.clear()

    async with _anonymous(main) as anonymous:
        response = await anonymous.post("/api/v1/error-reports/list", json={})
        default = await anonymous.post("/api/v1/inference-nodes/list", json={})
    await drain_seed_tasks()

    assert response.status_code == 401
    (report,) = await _reports(sessions)
    assert response.json()["error_report_id"] == report.error_report_id
    assert "error_report_id" not in default.json()
    # The default still decides the other path: audited and counted.
    assert len(await _audit_rows(sessions, "request.refused")) == 1
    assert refused_request_counter.counts() == {
        ("api", "unauthenticated", "4xx", "/api/v1/inference-nodes/list"): 1
    }


async def test_a_program_calling_a_wrong_command_is_told_what_this_control_plane_accepts(
    harness,
) -> None:
    """A script or an agent with a control plane API key: its wrong path or method is
    its to correct (#184). The answer names the methods the path accepts (and the Allow
    header), or the nearest commands, and the OpenAPI document; never "this page is
    newer than the control plane"."""
    main, _browser, sessions = harness
    key = await _create_control_plane_api_key(main)
    async with _anonymous(main) as program:
        program.headers["Authorization"] = f"Bearer {key}"
        wrong_method = await program.get("/api/v1/audit-log/list")
        wrong_path = await program.post("/api/v1/audit/list", json={"limit": 5})
    await drain_seed_tasks()

    assert wrong_method.status_code == 405
    assert wrong_method.headers["allow"] == "POST"
    method_detail = wrong_method.json()["detail"]
    assert "It accepts POST /api/v1/audit-log/list" in method_detail
    assert "older version than this page" not in method_detail
    assert wrong_method.json()["error"]["code"] == "unknown-command"

    assert wrong_path.status_code == 404
    path_detail = wrong_path.json()["detail"]
    assert "The control plane has no POST /api/v1/audit/list command." in path_detail
    assert "POST /api/v1/audit-log/list" in path_detail
    assert "GET /api/v1/openapi.json" in path_detail
