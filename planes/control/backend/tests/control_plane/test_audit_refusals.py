"""A refused or failed audited command leaves one audit record linked to its error report.

Pinned here, through the real exception handlers of the application:
- one refusal writes exactly one error report, and its id is the same in the 409 body,
  the audit record, and the stored report;
- a 5xx failure of an audited command is audited as failed, with the report's id;
- a 4xx that writes no report (the operator's own input) is audited with no link;
- an error report that could not be started leaves the audit record with no link --
  never an invented id -- and the refusal still reaches the caller;
- repeats that coalesce into one report share its id across their audit records;
- a route that declared no audit action writes no audit record;
- the route guard's own refusals (401, 403) are not attempts of the command;
- ``audited`` refuses an action outside the closed vocabulary where it is declared.
"""

import uuid
from datetime import UTC, datetime

import pytest
from fastapi import HTTPException, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select

from control_plane.audit_refusals import audited
from control_plane.config import settings
from control_plane.error_reports import http as http_module
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.error_reports.store import get_error_report, list_error_reports
from control_plane.models import ControlPlaneAuditLogRow
from control_plane.package_store import MemoryPackageStore
from control_plane.auth import permission_refusal
from control_plane.permissions import Permission, Role
from tests.control_plane.accounts import account, store_account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

NODE_ID = "0b6b7b2e-3a5c-4f0f-9c27-7c2b6d1e9a01"


@pytest.fixture
async def http(tmp_path, monkeypatch: pytest.MonkeyPatch):
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "audit-refusals.sqlite")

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
    routes_before = list(fastapi_app.router.routes)

    @fastapi_app.post("/api/v1/testing/audited/refuse", **audited("inference-node.restart"))
    async def _refuse(body: dict) -> dict:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail="the node is busy")

    @fastapi_app.post("/api/v1/testing/audited/fail", **audited("inference-node.restart"))
    async def _fail(body: dict) -> dict:
        try:
            raise TimeoutError("the node did not answer in 15s")
        except TimeoutError as error:
            raise HTTPException(status_code=500, detail="a defect") from error

    @fastapi_app.post("/api/v1/testing/audited/invalid", **audited("inference-node.restart"))
    async def _invalid(body: dict) -> dict:
        raise HTTPException(status_code=422, detail="Enter an absolute path, then retry.")

    @fastapi_app.post("/api/v1/testing/audited/forbidden", **audited("inference-node.restart"))
    async def _forbidden(body: dict) -> dict:
        raise permission_refusal(
            account("___probe___operator", Role.OPERATOR), Permission.INFERENCE_NODES_WRITE
        )

    @fastapi_app.post("/api/v1/testing/unaudited/refuse")
    async def _unaudited(body: dict) -> dict:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail="not audited")

    # Every call is a signed-in operator's (the page's own calls are), unless a test
    # clears the cookie: the error trace policy writes no report for an anonymous call.
    from tests.control_plane.test_error_report_http import (
        _signed_in_session,
        signed_session_cookie,
    )

    operator_id = uuid.uuid4()
    async with sessions() as session:
        await store_account(session, "___probe___operator", Role.ADMINISTRATOR, user_id=operator_id, created_at=datetime.now(UTC))
        await session.commit()
    async with AsyncClient(
        transport=ASGITransport(app=fastapi_app, raise_app_exceptions=False),
        base_url="http://test",
    ) as client:
        client.cookies.set(
            settings.session_cookie_name,
            signed_session_cookie(_signed_in_session(str(operator_id))),
        )
        yield client, sessions
    fastapi_app.router.routes[:] = routes_before
    fastapi_app.openapi_schema = None
    configure_error_reports()
    await engine.dispose()


async def _audit_rows(sessions) -> list[ControlPlaneAuditLogRow]:
    async with sessions() as session:
        return list(
            (
                await session.execute(
                    select(ControlPlaneAuditLogRow).order_by(ControlPlaneAuditLogRow.occurred_at)
                )
            ).scalars()
        )


async def test_one_refusal_is_one_report_named_in_the_body_and_the_audit_record(http) -> None:
    client, sessions = http

    response = await client.post(
        "/api/v1/testing/audited/refuse", json={"inference_node_id": NODE_ID}
    )
    await drain_seed_tasks()

    assert response.status_code == 409
    error_report_id = response.json()["error_report_id"]
    async with sessions() as session:
        (report,) = await list_error_reports(session)
        assert await get_error_report(session, error_report_id) is not None
    assert report.error_report_id == error_report_id
    (record,) = await _audit_rows(sessions)
    assert record.action == "inference-node.restart"
    assert record.outcome == "refused"
    assert record.error_report_id == error_report_id
    assert record.outcome_reason == "the node is busy"
    assert str(record.inference_node_id) == NODE_ID
    assert {"kind": "inference-node", "id": NODE_ID} in record.targets


async def test_a_failed_command_is_audited_as_failed_with_its_report(http) -> None:
    client, sessions = http

    response = await client.post("/api/v1/testing/audited/fail", json={})
    await drain_seed_tasks()

    assert response.status_code == 500
    (record,) = await _audit_rows(sessions)
    assert record.outcome == "failed"
    assert record.error_report_id == response.json()["error_report_id"]
    # The technical cause, not only the operator's sentence.
    assert record.outcome_reason == "TimeoutError: the node did not answer in 15s"


async def test_a_refusal_that_writes_no_report_is_audited_with_no_link(http) -> None:
    """An anonymous call writes no report by default; its attempt is still audited."""
    client, sessions = http
    client.cookies.clear()

    response = await client.post("/api/v1/testing/audited/invalid", json={})
    await drain_seed_tasks()

    assert response.status_code == 422
    assert "error_report_id" not in response.json()
    (record,) = await _audit_rows(sessions)
    assert record.outcome == "refused"
    assert record.error_report_id is None


async def test_a_report_that_could_not_be_started_leaves_no_invented_link(
    http, monkeypatch: pytest.MonkeyPatch
) -> None:
    client, sessions = http

    async def _explode(**_keywords: object) -> str:
        raise OSError("the error report database is unreachable")

    monkeypatch.setattr(http_module, "record_error_report", _explode)

    response = await client.post("/api/v1/testing/audited/refuse", json={})
    await drain_seed_tasks()

    # The refusal still reaches the caller, and the attempt is still on the trail.
    assert response.status_code == 409
    assert response.json() == {"detail": "the node is busy"}
    (record,) = await _audit_rows(sessions)
    assert record.outcome == "refused"
    assert record.error_report_id is None


async def test_an_audit_write_that_fails_never_turns_the_refusal_into_a_500(
    http, monkeypatch: pytest.MonkeyPatch, caplog
) -> None:
    client, _sessions = http
    from control_plane import audit_refusals

    async def _explode(*_arguments: object, **_keywords: object) -> None:
        raise OSError("the audit table is locked")

    monkeypatch.setattr(audit_refusals, "record_audit", _explode)

    response = await client.post("/api/v1/testing/audited/refuse", json={})
    await drain_seed_tasks()

    assert response.status_code == 409
    assert response.json()["detail"] == "the node is busy"
    assert "the audit table is locked" in caplog.text


async def test_coalesced_repeats_share_one_report_across_their_records(http) -> None:
    client, sessions = http

    first = await client.post("/api/v1/testing/audited/refuse", json={})
    await drain_seed_tasks()
    second = await client.post("/api/v1/testing/audited/refuse", json={})
    await drain_seed_tasks()

    shared = first.json()["error_report_id"]
    assert second.json()["error_report_id"] == shared
    records = await _audit_rows(sessions)
    # Each attempt is its own record; both name the one report they joined.
    assert len(records) == 2
    assert {record.error_report_id for record in records} == {shared}


async def test_a_route_without_an_audit_action_is_audited_as_a_refused_request(http) -> None:
    """A route that declared no command action audits its refusal as ``request.refused``,
    linked to the same report."""
    client, sessions = http

    response = await client.post("/api/v1/testing/unaudited/refuse", json={})
    await drain_seed_tasks()

    assert response.status_code == 409
    error_report_id = response.json()["error_report_id"]
    (record,) = await _audit_rows(sessions)
    assert record.action == "request.refused"
    assert record.outcome == "refused"
    assert record.error_report_id == error_report_id
    assert record.actor_username == "___probe___operator"
    assert record.parameters["caller"] == "ui"
    assert record.parameters["authentication"] == "authenticated"
    assert record.parameters["status_code"] == 409


async def test_the_route_guards_refusal_is_not_an_attempt_of_the_command(http) -> None:
    """A 403 is the route guard's, not the command's attempt: it is audited as a
    refused request, never under the command's action."""
    client, sessions = http

    response = await client.post("/api/v1/testing/audited/forbidden", json={})
    await drain_seed_tasks()

    assert response.status_code == 403
    (record,) = await _audit_rows(sessions)
    assert record.action == "request.refused"
    assert record.parameters["status_code"] == 403


def test_an_action_outside_the_vocabulary_fails_where_it_is_declared() -> None:
    with pytest.raises(ValueError, match="is not an audit action"):
        audited("inference-node.teleport")


def test_every_route_that_audits_a_command_declares_it() -> None:
    """Each audited command route carries its action, so its refusals are audited: a
    route whose success is audited and whose refusals vanish is the gap this closes."""
    import ast
    import inspect

    from fastapi.routing import APIRoute

    from control_plane.audit_refusals import AUDIT_ACTION_KEY
    from control_plane.main import fastapi_app

    routes = []

    def walk(candidates) -> None:
        for route in candidates:
            included = getattr(route, "original_router", None)
            if included is not None:
                walk(included.routes)
            elif isinstance(route, APIRoute):
                # The command routes; the MCP endpoint's raw ASGI routes declare no
                # command of their own -- each tool call runs one of these routes.
                routes.append(route)

    walk(fastapi_app.routes)
    # Authentication records its own refusals (auth.login-failed): not this mechanism.
    # The single sign-on callback answers with a redirect, never a 409, so it records
    # its refusals itself too.
    self_auditing = {
        "/api/auth/setup",
        "/api/auth/login",
        "/api/auth/logout",
        "/api/auth/oidc/callback",
        "/api/auth/recovery/check",
        "/api/auth/recovery/set-password",
        "/api/auth/recovery/sign-in",
    }
    undeclared = []
    for route in routes:
        if route.path in self_auditing:
            continue
        source = inspect.getsource(route.endpoint)
        tree = ast.parse("if True:\n" + source if source.startswith(" ") else source)
        writes_audit = any(
            isinstance(node, ast.keyword)
            and node.arg == "action"
            and isinstance(node.value, (ast.Constant, ast.Name))
            for node in ast.walk(tree)
        )
        declared = (getattr(route, "openapi_extra", None) or {}).get(AUDIT_ACTION_KEY)
        if writes_audit and declared is None:
            undeclared.append(route.path)
    assert undeclared == []


async def test_the_record_says_why_it_links_no_report(http) -> None:
    """The /audit page shows N/A with the control plane's reason; the browser invents none."""
    from control_plane.audit import audit_record_of_row

    client, sessions = http
    await client.post("/api/v1/testing/audited/refuse", json={})
    await drain_seed_tasks()
    client.cookies.clear()
    await client.post("/api/v1/testing/audited/invalid", json={})
    await drain_seed_tasks()

    linked, unlinked = [audit_record_of_row(row) for row in await _audit_rows(sessions)]
    assert linked.error_report_id is not None
    assert linked.error_report_absent_reason is None
    assert unlinked.error_report_id is None
    assert "No error report is linked" in (unlinked.error_report_absent_reason or "")
