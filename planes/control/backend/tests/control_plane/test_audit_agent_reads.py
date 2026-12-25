"""``audit-log/search`` and ``audit-log/detail``: the records ``list`` answers, in short rows
and one in full."""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient

from control_plane.audit import AuditRecord
from control_plane.audit_agent_reads import (
    SEARCH_DEFAULT_LIMIT,
    AuditLogSearchResponse,
    audit_log_search_row,
    router as agent_router,
)
from control_plane.audit_routes import router
from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.models import ControlPlaneAuditLogRow
from control_plane.permissions import Role

from tests.control_plane.accounts import account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_mcp_endpoint import MAXIMUM_DEFAULT_ANSWER_CHARACTERS

DEPLOYED_AT = datetime(2026, 11, 9, 12, 0, tzinfo=UTC)
SERVICE_ID = "7c3b5144-fcae-4951-9217-07e3f15ebc97"
PROFILE = "example-gpu/example-model-nvfp4"


def _row(action: str, minutes: int, **facts) -> ControlPlaneAuditLogRow:
    return ControlPlaneAuditLogRow(
        **{
            "audit_log_id": uuid.uuid4(),
            "occurred_at": DEPLOYED_AT + timedelta(minutes=minutes),
            "actor_kind": "user",
            "actor_user_id": uuid.uuid4(),
            "actor_username": "operator",
            "client_ip": "192.0.2.10",
            "action": action,
            "trigger_kind": "mcp",
            "trigger": {"method": "POST", "route": "/api/v1/example"},
            "inference_node_id": None,
            "routing_model_id": None,
            "targets": [],
            "parameters": None,
            "outcome": "succeeded",
            "outcome_reason": None,
            "error_report_id": None,
        }
        | facts
    )


@pytest.fixture
async def audit_api(tmp_path: Path) -> AsyncIterator[AsyncClient]:
    engine, sessions = await create_sqlite_sessions(tmp_path / "audit.sqlite")
    service = [{"kind": "inference-service", "id": SERVICE_ID}]
    async with sessions() as session:
        session.add_all(
            [
                _row("inference-service.deploy", 0, routing_model_id="example-model",
                     targets=service, parameters={"deploy_profile_path": PROFILE}),
                _row("inference-service.undeploy", 30, routing_model_id="example-model",
                     targets=service, actor_username="second"),
                _row("api-gateway-key.create", 30, targets=[{"kind": "api-gateway-key", "id": str(uuid.uuid4())}]),
                _row("inference-service.deploy", 40, routing_model_id="other", outcome="failed",
                     outcome_reason="r" * 900),
                *[
                    _row("request.refused", 50 + index, outcome="refused", outcome_reason="not deployed")
                    for index in range(3)
                ],
            ]
        )
        await session.commit()
    application = FastAPI()
    application.include_router(router)
    application.include_router(agent_router)
    user = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: user

    async def override_session():
        async with sessions() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield client
    await engine.dispose()


async def _answer(client: AsyncClient, method: str, **arguments) -> dict:
    response = await client.post(f"/api/v1/audit-log/{method}", json=arguments)
    assert response.status_code == 200, response.text
    return response.json()


async def test_the_search_pages_the_records_the_list_answers(audit_api) -> None:
    listed = (await _answer(audit_api, "list", include_details=True))["records"]
    walked: list[dict] = []
    cursor = None
    while True:
        page = await _answer(
            audit_api, "search", include_refused_requests=True, limit=1, cursor=cursor
        )
        assert (page["total"], page["refused_requests_left_out"]) == (len(listed), 0)
        walked += page["records"]
        cursor = page["next_cursor"]
        if cursor is None:
            break
    by_id = {record["audit_log_id"]: record for record in listed}
    assert len(walked) == len(by_id) and {row["audit_log_id"] for row in walked} == set(by_id)
    for row in walked:
        record = by_id[row["audit_log_id"]]
        assert row.pop("target_count") == len(record["targets"])
        assert row.pop("deploy_profile_path") == (record["parameters"] or {}).get("deploy_profile_path")
        reason = row.pop("outcome_reason")
        assert reason == record["outcome_reason"] or record["outcome_reason"].startswith(reason[:-1])
        assert row == {name: record[name] for name in row}
        assert await _answer(audit_api, "detail", audit_log_id=row["audit_log_id"]) == record


async def test_refused_requests_are_counted_and_left_out(audit_api) -> None:
    default = await _answer(audit_api, "search")
    assert (default["total"], default["refused_requests_left_out"]) == (4, 3)
    asked = await _answer(audit_api, "search", action="request.refused")
    assert (asked["total"], asked["refused_requests_left_out"]) == (3, 0)


async def test_the_filters_find_what_a_removed_model_ran(audit_api) -> None:
    for filters, total in (
        ({"query": "deploy example"}, 2),
        ({"query": "nvfp4"}, 1),
        ({"query": "100%"}, 0),
        ({"target_id": SERVICE_ID}, 2),
        ({"routing_model_id": "example-model", "action": "inference-service.deploy"}, 1),
        ({"actor_username": "second"}, 1),
        ({"outcome": "failed"}, 1),
        ({"occurred_after": (DEPLOYED_AT + timedelta(minutes=30)).isoformat()}, 1),
        ({"occurred_before": (DEPLOYED_AT + timedelta(minutes=30)).isoformat()}, 1),
    ):
        assert (await _answer(audit_api, "search", **filters))["total"] == total, filters


async def test_an_id_that_names_no_record_says_what_to_do(audit_api) -> None:
    missing = str(uuid.uuid4())
    cursor = await audit_api.post("/api/v1/audit-log/search", json={"cursor": missing})
    assert cursor.status_code == 422 and "without a cursor" in cursor.json()["detail"]
    detail = await audit_api.post("/api/v1/audit-log/detail", json={"audit_log_id": missing})
    assert detail.status_code == 404 and "search" in detail.json()["detail"]


def test_the_search_s_default_answer_stays_short_with_heavy_records() -> None:
    record = AuditRecord.model_validate(
        {
            "audit_log_id": uuid.uuid4(),
            "occurred_at": DEPLOYED_AT,
            "actor_kind": "user",
            "actor_username": "a" * 20,
            "actor_control_plane_api_key_name": "k" * 30,
            "client_ip": "2001:db8:ffff:ffff:ffff:ffff:ffff:ffff",
            "action": "inference-service-replica.undeploy",
            "trigger_kind": "internal",
            "inference_node_id": uuid.uuid4(),
            "routing_model_id": "m" * 30,
            "targets": [{"kind": "inference-service-replica", "id": str(uuid.uuid4())}] * 16,
            "parameters": {"deploy_profile_path": "p" * 70, "warnings": ["w" * 4000]},
            "outcome": "succeeded",
            "outcome_reason": "r" * 1000,
            "error_report_id": str(uuid.uuid4()),
        }
    )
    answer = AuditLogSearchResponse(
        records=[audit_log_search_row(record)] * SEARCH_DEFAULT_LIMIT,
        total=5000,
        refused_requests_left_out=5000,
        next_cursor=uuid.uuid4(),
    )
    assert len(answer.model_dump_json()) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS
