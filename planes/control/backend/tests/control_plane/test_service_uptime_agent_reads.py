"""``service-uptime/overview`` and ``timeline/events``: the Status page's facts, short."""

import uuid
from collections import Counter
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.service_uptime import (
    ServiceUptimeModel,
    ServiceUptimeResponse,
    ServiceUptimeSurface,
    SurfaceStarts,
    UptimePeriod,
    _periods_not_operational,
    router as uptime_router,
)
from control_plane.service_uptime_agent_reads import (
    EVENTS_DEFAULT_LIMIT,
    TimelineEventsResponse,
    router,
    timeline_event_row,
    uptime_overview,
)
from control_plane.service_uptime_timeline import (
    TimelineAuditDetails,
    TimelineEvent,
    router as timeline_router,
)
from control_plane.smoke_test_checks import SmokeTestCheck
from control_plane.smoke_test_reasons import REASON_DEPLOYING

from tests.control_plane.accounts import operator
from tests.control_plane.smoke_test_series_fake import FakeCheck, FakeSmokeTestMetricsStore
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_mcp_endpoint import MAXIMUM_DEFAULT_ANSWER_CHARACTERS
from tests.control_plane.test_service_uptime_timeline import _audit_record

MODEL = "qwen3.8-27b"


class _Store(FakeSmokeTestMetricsStore):
    """The checks, and no alert that ever fired."""

    async def query_range(self, query: str, **window) -> list[dict]:
        return [] if query.startswith("ALERTS") else await super().query_range(query, **window)


@pytest.fixture
async def uptime_api(tmp_path: Path) -> AsyncIterator[AsyncClient]:
    """A model that failed for a while two hours ago, and two operator actions."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "uptime-reads.sqlite")
    now = datetime.now(UTC)
    async with sessions() as session:
        session.add_all(
            [
                _audit_record("inference-service.deploy", now - timedelta(hours=9),
                              parameters={"deploy_profile_path": "example-gpu/example"}),
                _audit_record("inference-service.undeploy", now - timedelta(days=2)),
            ]
        )
        await session.commit()
    application = FastAPI()
    for each in (uptime_router, timeline_router, router):
        application.include_router(each)
    application.dependency_overrides[require_user] = lambda: operator()

    async def override_session():
        async with sessions() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    application.state.victoria_metrics_queries = _Store(
        [
            FakeCheck(
                checked_at=now - timedelta(minutes=minutes),
                ok=not 120 <= minutes < 180,
                routing_model_id=MODEL,
            )
            for minutes in range(2, 480, 5)
        ]
    )
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield client
    await engine.dispose()


async def _get(client: AsyncClient, path: str, **query) -> dict:
    response = await client.get(f"/api/v1/service-uptime/{path}", params=query)
    assert response.status_code == 200, response.text
    return response.json()


async def _events(client: AsyncClient, **arguments) -> dict:
    response = await client.post("/api/v1/service-uptime/timeline/events", json=arguments)
    assert response.status_code == 200, response.text
    return response.json()


async def test_the_overview_states_the_page_s_facts(uptime_api) -> None:
    full = (await _get(uptime_api, "daily-uptime"))["models"]
    overview = await _get(uptime_api, "overview", routing_model_id=MODEL)
    assert overview["total"] == len(overview["models"]) == len(full) == 1
    row, model = overview["models"][0], full[0]
    (short,), (surface,) = row.pop("surfaces"), model["surfaces"]
    assert row == {name: model[name] for name in row}
    assert short["uptime_percent"] == surface["uptime_percent"]
    segments = [segment for day in surface["days"] for segment in day["segments"]]
    failed = sum(segment["checks"] - segment["passed"] for segment in segments)
    # One outage is one period, however many of the page's segments it touches, and its
    # moments are those of the test requests.
    (period,) = short["periods_not_operational"]
    assert (period["status"], period["failed_checks"], short["period_count"]) == ("outage", failed, 1)
    first, last, passed = (
        datetime.fromisoformat(period[name])
        for name in ("first_seen_at", "last_seen_at", "passed_again_at")
    )
    assert (last - first, passed - last) == (timedelta(minutes=55), timedelta(minutes=5))
    assert "periods_not_operational" not in surface


async def test_a_model_without_checks_is_refused_with_the_models(uptime_api) -> None:
    refused = await uptime_api.get(
        "/api/v1/service-uptime/overview", params={"routing_model_id": "___probe___"}
    )
    assert refused.status_code == 404 and MODEL in refused.json()["detail"]


async def test_the_events_page_the_events_the_timeline_answers(uptime_api) -> None:
    events = (await _get(uptime_api, "timeline"))["events"]
    assert {event["severity"] for event in events} >= {"action", "critical"}
    for arguments, expected in (
        ({}, events),
        ({"severity": "action"}, [event for event in events if event["severity"] == "action"]),
        ({"routing_model_id": MODEL}, [event for event in events if event["routing_model_id"] == MODEL]),
        ({"query": "UNDEPLOYED"}, [event for event in events if event["title"] == "Undeployed"]),
        ({"occurred_after": "-1d"}, [
            event for event in events
            if datetime.fromisoformat(event["occurred_at"]) > datetime.now(UTC) - timedelta(days=1)
        ]),
    ):
        walked: list[dict] = []
        cursor = None
        while True:
            page = await _events(uptime_api, **arguments, limit=1, cursor=cursor)
            assert page["total"] == len(expected), arguments
            assert page["count_by_title"] == dict(Counter(event["title"] for event in expected))
            walked += page["events"]
            cursor = page["next_cursor"]
            if cursor is None:
                break
        for row, event in zip(walked, expected, strict=True):
            audit = event["audit"] or {}
            for name in ("audit_log_id", "actor_username", "deploy_profile_path"):
                assert row.pop(name) == audit.get(name)
            assert event["message"].startswith(row.pop("message").removesuffix("…"))
            assert row == {name: event[name] for name in row}


async def test_a_window_the_page_does_not_have_is_refused(uptime_api) -> None:
    url = "/api/v1/service-uptime/timeline/events"
    early = await uptime_api.post(url, json={"occurred_after": "-60d"})
    assert early.status_code == 422 and "-30d" in early.json()["detail"]
    lost = await uptime_api.post(url, json={"cursor": "___probe___"})
    assert lost.status_code == 422 and "without a cursor" in lost.json()["detail"]


def test_a_period_ends_where_the_test_requests_say_so() -> None:
    start = datetime(2026, 11, 9, 23, 58, tzinfo=UTC)

    def check(minute: int, ok: bool, service: str = "service-a", reason: str | None = None) -> SmokeTestCheck:
        return SmokeTestCheck(
            checked_at=start + timedelta(minutes=minute), inference_service_id=service,
            routing_model_id=MODEL, request_target="declared:/v1/chat/completions",
            ok=ok, reason=reason, latency_ms=None, status_code=None,
        )

    checks = [
        check(0, True), check(1, False), check(2, False), check(3, False), check(4, True),
        # Not sent while the model deploys, then sent and failed.
        check(5, False, reason=REASON_DEPLOYING), check(6, False),
        # Another service, then nobody checked for an hour.
        check(7, False, "service-b"), check(67, False, "service-b"),
    ]
    passes = [each.checked_at for each in checks if each.ok]
    periods = _periods_not_operational(
        checks[::-1], [], SurfaceStarts(starts=[], passes=passes), lambda _moment: False
    )
    minutes = [
        tuple(
            None if moment is None else int((moment - start).total_seconds() / 60)
            for moment in (period.first_seen_at, period.last_seen_at, period.passed_again_at)
        )
        for period in periods
    ]
    assert minutes == [(1, 3, 4), (5, 5, None), (6, 6, None), (7, 7, None), (67, 67, None)]
    assert [period.status for period in periods] == ["outage", "deploying", "outage", "outage", "outage"]


def _response(models: int, periods: list[UptimePeriod]) -> ServiceUptimeResponse:
    return ServiceUptimeResponse(
        models=[
            ServiceUptimeModel(
                routing_model_id="m" * 30,
                inference_service_ids=[str(uuid.uuid4())],
                current_status="operational",
                current_status_label="Operational",
                uptime_percent=99.99,
                average_latency_ms=1234.5,
                max_context_tokens=1048576,
                kv_cache_capacity_tokens=1048576,
                surfaces=[
                    ServiceUptimeSurface(
                        request_target="declared:/v1/chat/completions",
                        label="Chat", sublabel="", uptime_percent=99.99, days=[],
                        periods_not_operational=periods,
                    )
                ],
                latency_days=[],
            )
        ]
        * models,
        segment_minutes=30,
        timezone="UTC",
        kv_cache_capacity_unavailable_reason=None,
        maintenance_unavailable_reason=None,
    )


def test_the_default_answers_stay_short_with_heavy_records() -> None:
    moment = datetime(2026, 11, 9, 11, 32, 7, 123000, tzinfo=UTC)
    period = UptimePeriod(
        status="maintenance", first_seen_at=moment, last_seen_at=moment, passed_again_at=moment,
        failed_checks=1000, message="m" * 1000,
    )
    overview = uptime_overview(_response(30, [period] * 100))
    assert overview.total == 30
    assert len(overview.model_dump_json()) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS

    event = TimelineEvent(
        event_id="replica-failed:" + str(uuid.uuid4()),
        occurred_at=datetime(2026, 11, 9, tzinfo=UTC),
        lane_ids=["inference"], date="2026-11-09", segment_index=1,
        title="Inference node service keeps restarting", severity="critical", message="m" * 1000,
        routing_model_id="m" * 30, inference_node_id=str(uuid.uuid4()),
        inference_node_display_name="node-a", gpu_uuid=None, error_report_id=str(uuid.uuid4()),
        failed_replica=None,
        audit=TimelineAuditDetails(
            audit_log_id=str(uuid.uuid4()), actor_kind="user", actor_username="a" * 20,
            client_ip=None, outcome="failed", outcome_reason=None, deploy_profile_path="p" * 70,
            model_catalog_id=None, model_catalog_revision_id=None, deployed_profile_snapshot_digest=None,
            inference_service_id=None, replicas=[],
        ),
    )
    answer = TimelineEventsResponse(
        events=[timeline_event_row(event)] * EVENTS_DEFAULT_LIMIT,
        total=5000,
        count_by_title={f"{'t' * 50} {index}": 1000 for index in range(20)},
        next_cursor=event.event_id,
        unavailable_reasons=["r" * 200],
    )
    assert len(answer.model_dump_json()) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS
