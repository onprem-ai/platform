"""The /status page's reads: uptime aggregates from the series, failure events from the
failures table."""

from datetime import UTC, datetime, timedelta
from pathlib import Path
from zoneinfo import ZoneInfo

import pytest
import uuid
from httpx import ASGITransport, AsyncClient
from fastapi import FastAPI

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.models import (
    DesiredInferenceServiceRow,
    ControlPlaneSettingsRow,
    ModelCatalogDeployProfileRow,
    ModelCatalogRow,
    SmokeTestFailureRow,
)
from control_plane.service_uptime import _KV_CACHE_NO_METRICS_STORE as _KV_REASON
from control_plane.service_uptime import _OPERATOR_ACTIONS_NO_METRICS_STORE as _ACTIONS_REASON
from control_plane.service_uptime import router, segment_grid
from control_plane.smoke_test_checks import NO_METRICS_STORE_REASON
from tests.control_plane.smoke_test_series_fake import (
    FakeCheck,
    FakeClientTraffic,
    FakeSmokeTestMetricsStore,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role


@pytest.fixture
async def harness(tmp_path: Path):
    """The uptime routes over a per-test database, as an authenticated user."""
    engine, sessions = await create_sqlite_sessions(Path(tmp_path) / "uptime.sqlite")
    application = FastAPI()
    application.include_router(router)
    user = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: user

    async def override_session():
        async with sessions() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    store = FakeSmokeTestMetricsStore()
    application.state.victoria_metrics_queries = store
    try:
        async with AsyncClient(
            transport=ASGITransport(app=application), base_url="http://test"
        ) as client:
            yield client, sessions, store
    finally:
        await engine.dispose()


async def _seed(sessions, rows: list) -> None:
    async with sessions() as session:
        for row in rows:
            session.add(row)
        await session.commit()


_result = FakeCheck


def _failure(
    *,
    last_occurred_at: datetime,
    occurrence_count: int = 1,
    routing_model_id: str = "qwen3.8-27b",
    error_message: str = "HTTP 503: upstream connection refused",
) -> SmokeTestFailureRow:
    return SmokeTestFailureRow(
        inference_service_id="svc-1",
        routing_model_id=routing_model_id,
        request_target="default:openai",
        reason="model_not_available",
        status_code=503,
        error_message=error_message,
        occurred_at=last_occurred_at - timedelta(minutes=occurrence_count - 1),
        last_occurred_at=last_occurred_at,
        occurrence_count=occurrence_count,
        coalescing_key=uuid.uuid4().hex,
    )


def _segments_of(payload: dict, routing_model_id: str, request_target: str) -> list[dict]:
    """One surface's segments, flattened across the window's days."""
    for model in payload["models"]:
        if model["routing_model_id"] != routing_model_id:
            continue
        for surface in model["surfaces"]:
            if surface["request_target"] == request_target:
                return [
                    segment
                    for day in surface["days"]
                    for segment in day["segments"]
                ]
    return []


def _previous_segment_start(now: datetime, segment_minutes: int) -> datetime:
    """The wall-clock start of the segment before the one containing now, so seeded
    checks land in one known segment whatever the clock says during the test."""
    floored = now.replace(second=0, microsecond=0)
    floored = floored.replace(minute=(floored.minute // segment_minutes) * segment_minutes)
    return floored - timedelta(minutes=segment_minutes)


async def test_daily_uptime_classifies_each_segment(harness) -> None:
    client, sessions, store = harness
    now = datetime.now(UTC)
    segment_start = _previous_segment_start(now, 10)
    # The freshly deployed model's deploy, before its first check.
    await _seed(sessions, _deployed("freshly-deployed", requested_at=now - timedelta(minutes=30)))
    store.add(
        # A surface that served, then broke: its failing segment is an outage.
        _result(checked_at=now - timedelta(hours=1), ok=True),
        _result(checked_at=now - timedelta(minutes=25), ok=False, latency_ms=1),
        # A surface that has not served since its deploy: its failing segment is
        # the deploying window, stripes rather than red.
        _result(
            checked_at=now - timedelta(minutes=25),
            ok=False,
            routing_model_id="freshly-deployed",
            request_target="default:anthropic",
        ),
        # A segment with a pass and a failure is disrupted, with its share.
        _result(checked_at=segment_start + timedelta(minutes=1), ok=True, routing_model_id="flaky"),
        _result(checked_at=segment_start + timedelta(minutes=2), ok=False, latency_ms=200, routing_model_id="flaky"),
    )
    response = await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    assert response.status_code == 200, response.text
    payload = response.json()
    assert payload["timezone"] == "UTC"
    assert payload["segment_minutes"] == 10

    served = _segments_of(payload, "qwen3.8-27b", "default:openai")
    statuses = [segment["status"] for segment in served]
    assert "operational" in statuses
    assert "outage" in statuses
    assert "deploying" not in statuses
    operational = served[statuses.index("operational")]
    assert operational["checks"] == 1
    assert operational["passed"] == 1
    assert operational["uptime_percent"] == 100.0
    outage = served[statuses.index("outage")]
    assert outage["passed"] == 0
    assert outage["uptime_percent"] == 0.0
    assert outage["average_latency_ms"] == 1.0

    deploying_surface = _segments_of(payload, "freshly-deployed", "default:anthropic")
    deploying_statuses = [segment["status"] for segment in deploying_surface]
    assert "deploying" in deploying_statuses
    assert "outage" not in deploying_statuses
    deploying = deploying_surface[deploying_statuses.index("deploying")]
    assert deploying["message"] == "the model was being deployed: its engine did not answer yet"

    disrupted_surface = _segments_of(payload, "flaky", "default:openai")
    disrupted_statuses = [segment["status"] for segment in disrupted_surface]
    assert "disrupted" in disrupted_statuses
    disrupted = disrupted_surface[disrupted_statuses.index("disrupted")]
    assert disrupted["checks"] == 2
    assert disrupted["passed"] == 1
    assert disrupted["uptime_percent"] == 50.0
    assert disrupted["average_latency_ms"] == 160.0

    # Every empty slot in the window is a segment too: the bar is continuous, and a
    # model that was not there reads as not deployed, not as missing bars.
    assert "not_deployed" in statuses
    empty = served[statuses.index("not_deployed")]
    assert empty["checks"] == 0
    assert empty["uptime_percent"] is None


async def test_daily_uptime_groups_one_models_surfaces_under_one_card(harness) -> None:
    client, sessions, store = harness
    now = datetime.now(UTC)
    store.add(
        _result(checked_at=now, ok=True),
        _result(checked_at=now, ok=True, request_target="default:anthropic"),
    )
    response = await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    assert response.status_code == 200, response.text
    models = response.json()["models"]
    assert len(models) == 1, "one model, two bars -- not two cards"
    surfaces = {surface["request_target"]: surface for surface in models[0]["surfaces"]}
    assert surfaces["default:openai"]["label"] == "OpenAI API"
    assert surfaces["default:openai"]["sublabel"] == "POST /v1/chat/completions"
    assert surfaces["default:anthropic"]["label"] == "Anthropic API"


async def test_an_embedding_models_bar_names_the_embeddings_endpoint(harness) -> None:
    client, _sessions, store = harness
    store.add(
        _result(
            checked_at=datetime.now(UTC),
            ok=True,
            routing_model_id="qwen3-vl-embedding-2b",
            request_target="default:openai-embeddings",
        )
    )
    response = await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    assert response.status_code == 200, response.text
    (model,) = response.json()["models"]
    (surface,) = model["surfaces"]
    assert (surface["label"], surface["sublabel"]) == ("OpenAI API", "POST /v1/embeddings")


async def test_daily_uptime_is_empty_before_any_check(harness) -> None:
    client, _sessions, _store = harness
    response = await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 3})
    assert response.status_code == 200
    assert response.json() == {
        "models": [],
        "segment_minutes": 30,
        "timezone": "UTC",
        "kv_cache_capacity_unavailable_reason": None,
        "maintenance_unavailable_reason": None,
    }


async def test_without_a_metrics_store_the_page_says_so_instead_of_showing_nothing(
    harness,
) -> None:
    client, _sessions, _store = harness
    client._transport.app.state.victoria_metrics_queries = None
    response = await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    assert response.status_code == 503
    assert response.json()["detail"] == NO_METRICS_STORE_REASON
    assert _KV_REASON and _ACTIONS_REASON


async def test_an_unreadable_series_is_a_502_with_the_reason_not_an_empty_page(
    harness,
) -> None:
    client, _sessions, store = harness
    store.checks_error = RuntimeError("VictoriaMetrics answered HTTP 503: overloaded")
    response = await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    assert response.status_code == 502
    assert "HTTP 503: overloaded" in response.json()["detail"]


async def test_events_lists_distinct_failures_newest_first_with_the_message(harness) -> None:
    client, sessions, _store = harness
    now = datetime.now(UTC)
    await _seed(
        sessions,
        [
            _failure(last_occurred_at=now - timedelta(minutes=10), error_message="HTTP 503: older"),
            _failure(last_occurred_at=now, occurrence_count=42),
            # Outside the window: kept by the retention, not shown for this range.
            _failure(last_occurred_at=now - timedelta(days=3), error_message="HTTP 503: gone"),
        ],
    )
    response = await client.get("/api/v1/service-uptime/events", params={"days": 1})
    assert response.status_code == 200, response.text
    events = response.json()["events"]
    assert [event["error_message"] for event in events] == [
        "HTTP 503: upstream connection refused",
        "HTTP 503: older",
    ]
    newest = events[0]
    assert newest["occurrence_count"] == 42
    assert newest["occurred_at"] < newest["last_occurred_at"]
    assert newest["reason"] == "model_not_available"
    assert newest["status_code"] == 503
    assert newest["request_target"] == "default:openai"


async def test_events_are_capped_at_the_last_ten(harness) -> None:
    client, sessions, _store = harness
    now = datetime.now(UTC)
    await _seed(
        sessions,
        [
            _failure(last_occurred_at=now - timedelta(minutes=minute), error_message=f"m{minute}")
            for minute in range(12, 0, -1)
        ],
    )
    response = await client.get("/api/v1/service-uptime/events", params={"days": 1})
    assert response.status_code == 200, response.text
    events = response.json()["events"]
    assert len(events) == 10, "the list is the newest ten failures, not the whole wall"
    assert events[0]["error_message"] == "m1"


async def test_the_events_window_is_bounded(harness) -> None:
    client, _sessions, store = harness
    response = await client.get("/api/v1/service-uptime/events", params={"days": 400})
    assert response.status_code == 422


async def test_daily_uptime_refuses_a_day_range_with_no_segment_size(harness) -> None:
    client, _sessions, store = harness
    response = await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 7})
    assert response.status_code == 422
    assert "days must be one of" in response.json()["detail"]


def _with_actions(store: FakeSmokeTestMetricsStore, *actions: tuple[str, str, datetime]) -> None:
    store.actions.extend(actions)


def _deployed(
    routing_model_id: str,
    context_length: int | None = None,
    requested_at: datetime | None = None,
) -> list:
    rows: list = [
        DesiredInferenceServiceRow(
            deployed_profile_snapshot_digest="tree-" + "0" * 64,
            deploy_profile_digest="tree-" + "0" * 64,
            inference_service_id=f"svc-{routing_model_id}",
            model_catalog_id="default",
            deploy_profile_path=f"profile-{routing_model_id}",
            routing_model_id=routing_model_id,
            model_catalog_revision_id=None,
            requested_at=requested_at or datetime.now(UTC) - timedelta(days=2),
            requested_by_user_id=None,
            deploy_request_id=uuid.uuid4(),
        )
    ]
    if context_length is not None:
        rows.append(
            ModelCatalogDeployProfileRow(
                model_catalog_id="default",
                deploy_profile_path=f"profile-{routing_model_id}",
                marker_path="x/inference.yaml",
                valid=True,
                error=None,
                summary={"context_length": context_length},
                model_catalog_revision_id="rev",
                deploy_profile_digest="tree-" + "0" * 64,
                imported_at=datetime.now(UTC),
            )
        )
    return rows


def _model(payload: dict, routing_model_id: str) -> dict:
    return next(model for model in payload["models"] if model["routing_model_id"] == routing_model_id)


async def test_failures_after_a_restart_are_planned_maintenance_not_an_outage(harness) -> None:
    client, sessions, store = harness
    now = datetime.now(UTC)
    restart_at = now - timedelta(minutes=50)
    store.add(
        _result(checked_at=now - timedelta(hours=2), ok=True),
        # Inside the window: the restart's own failures.
        _result(checked_at=restart_at + timedelta(minutes=1), ok=False),
        _result(checked_at=restart_at + timedelta(minutes=2), ok=False),
        # The first pass closes the window.
        _result(checked_at=restart_at + timedelta(minutes=3), ok=True),
        # After the window closed: a real failure again.
        _result(checked_at=restart_at + timedelta(minutes=25), ok=False),
    )
    _with_actions(store, ("restart", "qwen3.8-27b", restart_at))
    response = await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    assert response.status_code == 200, response.text
    payload = response.json()
    segments = _segments_of(payload, "qwen3.8-27b", "default:openai")
    statuses = [segment["status"] for segment in segments]
    planned = [segment for segment in segments if segment["maintenance_checks"]]
    assert sum(segment["maintenance_checks"] for segment in planned) == 2
    assert "outage" in statuses, "a failure after the window closed is still an outage"
    for segment in planned:
        # A segment whose only failures were planned is maintenance; a mixed one keeps
        # its pass share over the unplanned checks only.
        if segment["passed"] == segment["checks"] - segment["maintenance_checks"]:
            assert segment["status"] == "maintenance"
            assert "planned maintenance" in segment["message"]
    # Planned failures count neither for nor against the uptime: 2 passes, 1 real failure.
    model = _model(payload, "qwen3.8-27b")
    assert model["uptime_percent"] == round(2 / 3 * 100, 2)
    assert model["surfaces"][0]["uptime_percent"] == round(2 / 3 * 100, 2)


async def test_a_model_that_never_comes_back_is_an_outage_after_the_cap(harness) -> None:
    client, sessions, store = harness
    now = datetime.now(UTC)
    restart_at = now - timedelta(minutes=55)
    store.add(
        _result(checked_at=now - timedelta(hours=2), ok=True),
        _result(checked_at=restart_at + timedelta(minutes=5), ok=False),
        _result(checked_at=restart_at + timedelta(minutes=45), ok=False),
    )
    _with_actions(store, ("restart", "qwen3.8-27b", restart_at))
    payload = (
        await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    ).json()
    segments = _segments_of(payload, "qwen3.8-27b", "default:openai")
    assert sum(segment["maintenance_checks"] for segment in segments) == 1
    # Past the cap a restart that never came back is an outage: a restart is not a
    # deploy, so its failures are never read as a start-up window.
    assert "outage" in [segment["status"] for segment in segments]


async def test_current_state_and_card_order_come_from_the_backend(harness) -> None:
    client, sessions, store = harness
    now = datetime.now(UTC)
    await _seed(
        sessions,
        [
            ModelCatalogRow(
                source_location="https://192.0.2.10/___probe___/catalog.git",
                git_ref="main",
                model_catalog_id="default",
                created_at=now,
            ),
        ],
    )
    await _seed(
        sessions,
        [
            *_deployed("a-healthy", context_length=131072),
            *_deployed("b-broken"),
            *_deployed("c-quiet"),
        ],
    )
    store.add(
        _result(checked_at=now - timedelta(minutes=1), ok=True, routing_model_id="a-healthy"),
        _result(checked_at=now - timedelta(hours=1), ok=True, routing_model_id="b-broken"),
        _result(checked_at=now - timedelta(minutes=2), ok=False, routing_model_id="b-broken"),
        _result(checked_at=now - timedelta(minutes=1), ok=False, routing_model_id="b-broken"),
        # Deployed, but its last check is older than the freshness bound.
        _result(checked_at=now - timedelta(minutes=20), ok=True, routing_model_id="c-quiet"),
        # Checked in the window, no longer deployed.
        _result(checked_at=now - timedelta(hours=3), ok=True, routing_model_id="d-gone"),
    )
    payload = (
        await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    ).json()
    order = [model["routing_model_id"] for model in payload["models"]]
    assert order == ["b-broken", "c-quiet", "a-healthy", "d-gone"]
    states = {model["routing_model_id"]: model for model in payload["models"]}
    assert states["b-broken"]["current_status"] == "outage"
    assert states["b-broken"]["current_status_label"] == "Outage"
    assert states["c-quiet"]["current_status"] == "unchecked"
    assert states["c-quiet"]["current_status_label"] == "Not checked recently"
    assert states["a-healthy"]["current_status"] == "operational"
    assert states["d-gone"]["current_status"] == "not_deployed"
    assert states["a-healthy"]["max_context_tokens"] == 131072
    assert states["b-broken"]["max_context_tokens"] is None
    assert states["d-gone"]["max_context_tokens"] is None


async def test_latency_percentiles_are_per_segment_across_surfaces(harness) -> None:
    client, sessions, store = harness
    now = datetime.now(UTC)
    segment_start = _previous_segment_start(now, 10)
    store.add(
        *[
            _result(checked_at=segment_start + timedelta(minutes=minute), ok=True, latency_ms=latency)
            for minute, latency in enumerate([100, 200, 300, 400, 1000])
        ]
    )
    payload = (
        await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    ).json()
    model = _model(payload, "qwen3.8-27b")
    measured = [
        segment
        for day in model["latency_days"]
        for segment in day["segments"]
        if segment["samples"]
    ]
    assert len(measured) == 1
    assert measured[0] == {"p50_ms": 300.0, "p80_ms": 400.0, "p95_ms": 1000.0, "samples": 5}
    assert model["average_latency_ms"] == 400.0
    empty = next(
        segment
        for day in model["latency_days"]
        for segment in day["segments"]
        if not segment["samples"]
    )
    assert empty["p50_ms"] is None, "no answered check is no value, never zero"
    # The latency grid is the uptime grid: the page lines them up by index.
    assert [len(day["segments"]) for day in model["latency_days"]] == [
        len(day["segments"]) for day in model["surfaces"][0]["days"]
    ]


async def test_the_kv_cache_size_is_the_smallest_replicas(harness) -> None:
    client, sessions, store = harness
    store.add(_result(checked_at=datetime.now(UTC), ok=True))
    store.kv_cache_results = [
        {"metric": {"routing_model_id": "qwen3.8-27b"}, "value": [0, "524288"]}
    ]
    payload = (
        await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    ).json()
    assert _model(payload, "qwen3.8-27b")["kv_cache_capacity_tokens"] == 524288
    assert payload["kv_cache_capacity_unavailable_reason"] is None
    assert any(query.startswith("min by (routing_model_id)") for query in store.queries)


async def test_a_failed_kv_cache_read_says_why_rather_than_showing_nothing(harness) -> None:
    client, sessions, store = harness
    store.add(_result(checked_at=datetime.now(UTC), ok=True))
    store.kv_cache_error = RuntimeError("VictoriaMetrics query failed: HTTP 503 overloaded")
    response = await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    assert response.status_code == 200, "one missing fact never costs the whole page"
    payload = response.json()
    assert _model(payload, "qwen3.8-27b")["kv_cache_capacity_tokens"] is None
    assert "HTTP 503 overloaded" in payload["kv_cache_capacity_unavailable_reason"]


async def test_unreadable_operator_actions_show_failures_as_they_are_and_say_why(harness) -> None:
    client, sessions, store = harness
    now = datetime.now(UTC)
    store.add(
        _result(checked_at=now - timedelta(hours=2), ok=True),
        _result(checked_at=now - timedelta(minutes=30), ok=False),
    )
    store.actions_error = RuntimeError("VictoriaMetrics answered HTTP 503: overloaded")
    payload = (
        await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    ).json()
    assert "HTTP 503: overloaded" in payload["maintenance_unavailable_reason"]
    segments = _segments_of(payload, "qwen3.8-27b", "default:openai")
    assert "outage" in [segment["status"] for segment in segments], (
        "an unreadable action history never hides a failure as maintenance"
    )


def test_the_segment_grid_follows_the_configured_timezone() -> None:
    now = datetime(2026, 9, 30, 22, 47, tzinfo=UTC)  # 00:47 on Oct 1 in Zurich

    grid = segment_grid(1, 10, now, "Europe/Zurich")

    # The window is Zurich's Sep 30 from 00:40 to Oct 1 00:47: local days, local slots.
    assert grid.days == [("2026-09-30", 4, 143), ("2026-10-01", 0, 4)]
    assert grid.timezone == "Europe/Zurich"
    # A moment lands in its local day's slot: 22:41 UTC is 00:41 Oct 1 in Zurich.
    assert grid.slot_of(datetime(2026, 9, 30, 22, 41, tzinfo=UTC)) == ("2026-10-01", 4)


def test_the_segment_grid_in_utc_keeps_utc_days() -> None:
    now = datetime(2026, 9, 30, 22, 47, tzinfo=UTC)

    grid = segment_grid(1, 10, now, "UTC")

    assert grid.days == [("2026-09-29", 136, 143), ("2026-09-30", 0, 136)]
    assert grid.slot_of(datetime(2026, 9, 30, 22, 41, tzinfo=UTC)) == ("2026-09-30", 136)


async def test_daily_uptime_aligns_to_the_stored_timezone(harness) -> None:
    client, sessions, store = harness
    await _seed(
        sessions,
        [
            ControlPlaneSettingsRow(
                singleton_key=1,
                timezone="Asia/Kolkata",
                api_gateway_lan_base_url_mode="automatic",
            )
        ],
    )
    now = datetime.now(UTC)
    checked_at = now - timedelta(minutes=30)
    store.add(_result(checked_at=checked_at, ok=True))

    response = await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})

    assert response.status_code == 200, response.text
    payload = response.json()
    assert payload["timezone"] == "Asia/Kolkata"
    surface = payload["models"][0]["surfaces"][0]
    local = checked_at.astimezone(ZoneInfo("Asia/Kolkata"))
    day = next(day for day in surface["days"] if day["date"] == local.date().isoformat())
    slot = (local.hour * 60 + local.minute) // 10
    assert day["segments"][slot - day["start_segment"]]["checks"] == 1


async def test_deploying_samples_are_a_deploying_segment_never_an_outage(harness) -> None:
    """A check the smoke test did not send, because the service had no replica ready,
    is recorded with the ``deploying`` reason: a deploying segment and a deploying
    current state, counted neither for nor against the uptime."""
    client, sessions, store = harness
    now = datetime.now(UTC)
    # Deployed long ago and served before: by deploy moments alone, a run of failures
    # would be an outage. The ``deploying`` reason says the checks were not sent.
    await _seed(sessions, _deployed("re-deploying", requested_at=now - timedelta(days=5)))
    store.add(
        _result(checked_at=now - timedelta(hours=2), ok=True, routing_model_id="re-deploying"),
        *[
            _result(
                checked_at=now - timedelta(minutes=minute),
                ok=False,
                routing_model_id="re-deploying",
                reason="deploying",
                latency_ms=None,
                status_code=None,
            )
            for minute in range(1, 40)
        ],
    )
    payload = (
        await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    ).json()
    (model,) = payload["models"]
    assert model["current_status"] == "deploying"
    assert model["current_status_label"] == "Deploying"
    statuses = [
        segment["status"] for segment in _segments_of(payload, "re-deploying", "default:openai")
    ]
    assert "deploying" in statuses
    assert "outage" not in statuses
    # The checks not sent count neither for nor against the uptime.
    assert model["uptime_percent"] == 100.0


async def test_maintenance_samples_are_planned_maintenance_never_an_outage(harness) -> None:
    """A check not sent because the model's inference node is in maintenance is planned
    maintenance: a blue segment and a maintenance state, outside the uptime, for as long
    as the maintenance lasts."""
    client, sessions, store = harness
    now = datetime.now(UTC)
    await _seed(sessions, _deployed("in-maintenance", requested_at=now - timedelta(days=5)))
    store.add(
        _result(checked_at=now - timedelta(hours=3), ok=True, routing_model_id="in-maintenance"),
        *[
            _result(
                checked_at=now - timedelta(minutes=minute),
                ok=False,
                routing_model_id="in-maintenance",
                reason="maintenance",
                latency_ms=None,
                status_code=None,
            )
            for minute in range(1, 120)
        ],
    )
    payload = (
        await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    ).json()
    (model,) = payload["models"]
    assert model["current_status"] == "maintenance"
    assert model["current_status_label"] == "Planned maintenance"
    segments = _segments_of(payload, "in-maintenance", "default:openai")
    statuses = [segment["status"] for segment in segments]
    assert "maintenance" in statuses
    assert "outage" not in statuses
    held = next(segment for segment in segments if segment["status"] == "maintenance")
    assert "inference node of the model was in maintenance" in held["message"]
    assert model["uptime_percent"] == 100.0


async def test_load_failures_while_clients_are_answered_are_saturated_not_downtime(
    harness,
) -> None:
    """Under load the test request is turned away while clients get answers: the model
    is busy, not down. The segment and the model's state say Saturated, and the
    failures count neither for nor against the uptime."""
    client, sessions, store = harness
    now = datetime.now(UTC)
    await _seed(sessions, _deployed("busy-model", requested_at=now - timedelta(days=5)))
    store.add(
        _result(checked_at=now - timedelta(hours=2), ok=True, routing_model_id="busy-model"),
        *[
            _result(
                checked_at=now - timedelta(minutes=minute),
                ok=False,
                routing_model_id="busy-model",
                reason="concurrency_budget",
            )
            for minute in (3, 2, 1)
        ],
    )
    store.traffic.extend(
        FakeClientTraffic(
            routing_model_id="busy-model", successful_responses=40, at=now - timedelta(minutes=minute)
        )
        for minute in (3, 2, 1)
    )
    payload = (
        await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    ).json()
    (model,) = payload["models"]
    assert model["current_status"] == "saturated"
    assert model["current_status_label"] == "Saturated"
    statuses = [
        segment["status"] for segment in _segments_of(payload, "busy-model", "default:openai")
    ]
    assert "saturated" in statuses
    assert "outage" not in statuses
    assert model["uptime_percent"] == 100.0


async def test_load_failures_with_no_client_answer_are_an_outage(harness) -> None:
    client, sessions, store = harness
    now = datetime.now(UTC)
    await _seed(sessions, _deployed("stuck-model", requested_at=now - timedelta(days=5)))
    store.add(
        _result(checked_at=now - timedelta(hours=2), ok=True, routing_model_id="stuck-model"),
        *[
            _result(
                checked_at=now - timedelta(minutes=minute),
                ok=False,
                routing_model_id="stuck-model",
                reason="timeout",
                status_code=None,
                latency_ms=None,
            )
            for minute in (3, 2, 1)
        ],
    )
    payload = (
        await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    ).json()
    (model,) = payload["models"]
    assert model["current_status"] == "outage"


async def test_unreadable_client_answers_show_load_failures_as_they_are(harness) -> None:
    client, sessions, store = harness
    now = datetime.now(UTC)
    await _seed(sessions, _deployed("busy-model", requested_at=now - timedelta(days=5)))
    store.add(
        _result(checked_at=now - timedelta(hours=2), ok=True, routing_model_id="busy-model"),
        _result(
            checked_at=now - timedelta(minutes=1),
            ok=False,
            routing_model_id="busy-model",
            reason="concurrency_budget",
        ),
    )
    store.traffic.append(
        FakeClientTraffic(routing_model_id="busy-model", successful_responses=40, at=now)
    )
    store.traffic_error = RuntimeError("VictoriaMetrics answered HTTP 503: overloaded")
    payload = (
        await client.get("/api/v1/service-uptime/daily-uptime", params={"days": 1})
    ).json()
    (model,) = payload["models"]
    assert model["current_status"] == "outage"
