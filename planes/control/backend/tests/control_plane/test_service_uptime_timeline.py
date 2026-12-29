"""The /status page's events timeline and the GPU readings behind a GPU event."""

import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path
from zoneinfo import ZoneInfo

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.models import (
    ControlPlaneAuditLogRow,
    ControlPlaneSettingsRow,
    DesiredInferenceServiceRow,
    InferenceNodeRow,
)
from control_plane.service_uptime_timeline import (
    OUTAGE_CONSECUTIVE_FAILURES,
    alert_events_from_series,
    router,
)
from tests.control_plane.replica_deploy_record_test_support import deploy_record
from tests.control_plane.smoke_test_series_fake import FakeCheck, FakeSmokeTestMetricsStore
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import operator


class FakeVictoriaMetrics(FakeSmokeTestMetricsStore):
    """The smoke test checks and operator actions, the alert history's range query,
    and the GPU readings' instant query; ``error`` fails every read."""

    def __init__(
        self,
        series: list[dict] | None = None,
        error: Exception | None = None,
        actions: list[tuple[str, str, datetime]] | None = None,
        checks: list[FakeCheck] | None = None,
    ):
        super().__init__(
            checks,
            actions=actions,
            actions_error=error,
            checks_error=error,
            kv_cache_error=error,
        )
        self.series = series or []
        self.error = error

    @property
    def instant_results(self) -> list[dict]:
        return self.kv_cache_results

    @instant_results.setter
    def instant_results(self, value: list[dict]) -> None:
        self.kv_cache_results = value

    async def query_range(self, query, *, start, end, step, latency_offset, timeout=10.0):
        self.queries.append(query)
        if self.error is not None:
            raise self.error
        return self.series


@pytest.fixture
async def harness(tmp_path: Path):
    engine, sessions = await create_sqlite_sessions(Path(tmp_path) / "timeline.sqlite")
    application = FastAPI()
    application.include_router(router)
    application.dependency_overrides[require_user] = lambda: operator()

    async def override_session():
        async with sessions() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    try:
        async with AsyncClient(
            transport=ASGITransport(app=application), base_url="http://test"
        ) as client:
            yield client, application, sessions
    finally:
        await engine.dispose()


async def _seed(sessions, rows) -> None:
    async with sessions() as session:
        session.add_all(rows)
        await session.commit()


def _check(checked_at: datetime, ok: bool, routing_model_id: str = "qwen3.8-27b") -> FakeCheck:
    return FakeCheck(checked_at=checked_at, ok=ok, routing_model_id=routing_model_id)


def _deployed(routing_model_id: str, requested_at: datetime) -> DesiredInferenceServiceRow:
    return DesiredInferenceServiceRow(
        deployed_profile_snapshot_digest="tree-" + "0" * 64,
        deploy_profile_digest="tree-" + "0" * 64,
        inference_service_id=f"svc-{routing_model_id}",
        model_catalog_id="default",
        deploy_profile_path=f"profile-{routing_model_id}",
        routing_model_id=routing_model_id,
        model_catalog_revision_id=None,
        requested_at=requested_at,
        requested_by_user_id=None,
        deploy_request_id=uuid.uuid4(),
    )


def _audit_record(
    action: str,
    occurred_at: datetime,
    *,
    routing_model_id: str | None = "qwen3.8-27b",
    outcome: str = "succeeded",
    outcome_reason: str | None = None,
    error_report_id: str | None = None,
    inference_node_id: uuid.UUID | None = None,
    targets: list[dict] | None = None,
    parameters: dict | None = None,
) -> ControlPlaneAuditLogRow:
    return ControlPlaneAuditLogRow(
        audit_log_id=uuid.uuid4(),
        occurred_at=occurred_at,
        actor_kind="user",
        actor_user_id=uuid.uuid4(),
        actor_username="operator",
        client_ip="192.0.2.10",
        action=action,
        trigger_kind="api",
        trigger={"method": "POST", "route": "/api/v1/inference-services/test"},
        inference_node_id=inference_node_id,
        routing_model_id=routing_model_id,
        targets=targets or [],
        parameters=parameters,
        outcome=outcome,
        outcome_reason=outcome_reason,
        error_report_id=error_report_id,
    )


def _lane(payload: dict, lane_id: str) -> dict:
    return next(lane for lane in payload["lanes"] if lane["lane_id"] == lane_id)


async def test_an_outage_and_its_recovery_land_on_the_model_and_inference_lanes(harness) -> None:
    client, application, _sessions = harness
    now = datetime.now(UTC)
    start = now - timedelta(hours=2)
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        checks=[
            _check(start, True),
            *[
                _check(start + timedelta(minutes=1 + minute), False)
                for minute in range(OUTAGE_CONSECUTIVE_FAILURES)
            ],
            _check(start + timedelta(minutes=10), True),
        ]
    )
    response = await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    assert response.status_code == 200, response.text
    payload = response.json()
    titles = [event["title"] for event in payload["events"]]
    assert titles == ["Recovered", "Outage started"], "newest first"
    outage = payload["events"][1]
    assert outage["severity"] == "critical"
    assert outage["lane_ids"] == ["inference", "model:qwen3.8-27b"]
    assert "HTTP 503 (model_not_available)" in outage["message"]
    assert "failed checks list has the complete error message" in outage["message"]
    model_lane = _lane(payload, "model:qwen3.8-27b")
    assert model_lane["label"] == "Events"
    flagged = [
        (day["date"], day["start_segment"] + index)
        for day in model_lane["days"]
        for index, segment in enumerate(day["segments"])
        if segment["count"]
    ]
    assert (outage["date"], outage["segment_index"]) in flagged


async def test_failures_inside_a_restart_are_not_an_outage_but_the_restart_is_listed(harness) -> None:
    client, application, sessions = harness
    now = datetime.now(UTC)
    restart_at = now - timedelta(hours=1)
    await _seed(sessions, [_audit_record("inference-service-replica.restart", restart_at)])
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        actions=[("restart", "qwen3.8-27b", restart_at)],
        checks=[
            _check(restart_at - timedelta(minutes=5), True),
            *[_check(restart_at + timedelta(minutes=1 + minute), False) for minute in range(5)],
            _check(restart_at + timedelta(minutes=8), True),
        ],
    )
    payload = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()
    assert [event["title"] for event in payload["events"]] == ["Restarted"]
    assert payload["events"][0]["severity"] == "action"
    assert payload["events"][0]["lane_ids"] == ["inference", "model:qwen3.8-27b"]


async def test_a_new_deployment_that_has_not_served_yet_is_never_an_outage(harness) -> None:
    client, application, sessions = harness
    now = datetime.now(UTC)
    await _seed(sessions, [_deployed("qwen3.8-27b", now - timedelta(minutes=12))])
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        checks=[_check(now - timedelta(minutes=10 - minute), False) for minute in range(6)]
    )
    payload = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()
    assert payload["events"] == []


async def test_every_lane_is_drawn_and_says_why_when_the_alert_history_is_missing(harness) -> None:
    client, _application, _sessions = harness
    payload = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 3})
    ).json()
    assert payload["segment_minutes"] == 30
    lane_ids = [lane["lane_id"] for lane in payload["lanes"]]
    assert lane_ids[:3] == ["inference", "gpu", "inference-nodes"]
    gpu = _lane(payload, "gpu")
    assert "no metrics store configured" in gpu["unavailable_reason"]
    nodes = _lane(payload, "inference-nodes")
    assert nodes["unavailable_reason"] is None, "connections still come from the record"
    assert "no metrics store configured" in nodes["partial_reason"]
    inference = _lane(payload, "inference")
    assert inference["unavailable_reason"] is None, "failures still come from the record"
    assert "Outages are not shown" in inference["partial_reason"]
    assert "no metrics store configured" in inference["partial_reason"]


async def test_a_failed_alert_read_carries_the_stores_reason(harness) -> None:
    client, application, _sessions = harness
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        error=RuntimeError("VictoriaMetrics query failed: HTTP 422 too many points")
    )
    response = await client.get("/api/v1/service-uptime/timeline", params={"days": 30})
    assert response.status_code == 200
    assert "HTTP 422 too many points" in _lane(response.json(), "gpu")["unavailable_reason"]


def test_an_alert_episode_becomes_a_start_and_a_resolution() -> None:
    now = datetime.now(UTC)
    start = now - timedelta(hours=2)
    samples = [[(start + timedelta(minutes=minute)).timestamp(), "1"] for minute in range(10)]
    events = alert_events_from_series(
        [
            {
                "metric": {
                    "alertname": "GpuTemperatureCritical",
                    "gpu_uuid": "GPU-abc",
                    "inference_node_id": "node-1",
                },
                "values": samples,
            },
            {"metric": {"alertname": "Watchdog"}, "values": samples},
        ],
        step_seconds=60,
        window_end=now,
    )
    assert [event.title for event in events] == [
        "GPU temperature critical",
        "GPU temperature back to normal",
    ]
    assert events[0].lane_ids == ["gpu"]
    assert events[0].gpu_uuid == "GPU-abc"
    assert events[0].severity == "critical"


def test_an_alert_still_firing_has_no_resolution() -> None:
    now = datetime.now(UTC)
    samples = [[(now - timedelta(minutes=minute)).timestamp(), "1"] for minute in range(5)]
    events = alert_events_from_series(
        [{"metric": {"alertname": "InferenceNodeLost", "inference_node_id": "n"}, "values": samples}],
        step_seconds=60,
        window_end=now,
    )
    assert [event.title for event in events] == ["Inference node lost"]
    assert events[0].lane_ids == ["inference-nodes"]


async def test_gpu_readings_carry_values_and_verdicts(harness) -> None:
    client, application, _sessions = harness
    fake = FakeVictoriaMetrics()
    fake.instant_results = [
        {"metric": {"__name__": "onprem_ai_gpu_temperature_celsius"}, "value": [0, "96"]},
        {"metric": {"__name__": "onprem_ai_gpu_power_usage_watts"}, "value": [0, "312.5"]},
    ]
    application.state.victoria_metrics_queries = fake
    response = await client.get(
        "/api/v1/service-uptime/timeline/gpu-sensors",
        params={
            "inference_node_id": "node-1",
            "gpu_uuid": 'GPU-"x',
            "at": datetime.now(UTC).isoformat(),
        },
    )
    assert response.status_code == 200, response.text
    readings = {reading["label"]: reading for reading in response.json()["readings"]}
    assert readings["GPU temperature"] == {"label": "GPU temperature", "value": 96.0, "unit": "°C", "verdict": "critical"}
    assert (readings["Power"]["value"], readings["Power"]["unit"]) == (312.5, "W")
    assert readings["Power"]["verdict"] is None
    # A reading the GPU does not expose is absent, never zero.
    assert readings["Memory temperature"] == {
        "label": "Memory temperature",
        "value": None,
        "unit": "°C",
        "verdict": None,
    }
    assert 'gpu_uuid="GPU-\\"x"' in fake.queries[0], "label values are escaped"


async def test_gpu_readings_without_a_metrics_store_say_so(harness) -> None:
    client, _application, _sessions = harness
    response = await client.get(
        "/api/v1/service-uptime/timeline/gpu-sensors",
        params={"inference_node_id": "n", "gpu_uuid": "g", "at": datetime.now(UTC).isoformat()},
    )
    assert response.status_code == 503
    assert "VICTORIA_METRICS_QUERY_URL" in response.json()["detail"]


async def test_a_failed_gpu_readings_query_is_a_502_with_the_reason(harness) -> None:
    client, application, _sessions = harness
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        error=RuntimeError("VictoriaMetrics query failed: connection refused")
    )
    response = await client.get(
        "/api/v1/service-uptime/timeline/gpu-sensors",
        params={"inference_node_id": "n", "gpu_uuid": "g", "at": datetime.now(UTC).isoformat()},
    )
    assert response.status_code == 502
    assert "connection refused" in response.json()["detail"]


async def test_a_failed_connection_and_its_return_land_on_the_inference_nodes_lane(harness) -> None:
    from control_plane.models import InferenceNodeSessionRow
    from tests.control_plane.model_weight_test_support import add_connected_inference_node

    client, application, sessions = harness
    application.state.victoria_metrics_queries = FakeVictoriaMetrics()
    inference_node_id = uuid.uuid4()
    first_session_id = await add_connected_inference_node(
        sessions, inference_node_id, display_name="gpu-node-7"
    )
    now = datetime.now(UTC)
    async with sessions() as session:
        first = await session.get(InferenceNodeSessionRow, first_session_id)
        first.connected_at = now - timedelta(hours=3)
        first.ended_at = now - timedelta(hours=2)
        first.end_reason = "stream_failed"
        first.end_error_code = "management-stream-reset"
        first.end_error_report_id = "er-1234"
        session.add(
            InferenceNodeSessionRow(
                inference_node_session_id=uuid.uuid4(),
                inference_node_id=inference_node_id,
                control_plane_node_id=first.control_plane_node_id,
                cp_backend_instance_id=first.cp_backend_instance_id,
                inference_node_boot_id="boot",
                connected_at=now - timedelta(hours=1),
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                ended_at=None,
                end_reason=None,
            )
        )
        await session.commit()
    payload = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()
    events = payload["events"]
    assert [event["title"] for event in events] == ["Connection restored", "Connection lost"]
    lost = events[1]
    assert lost["lane_ids"] == ["inference-nodes"]
    assert lost["severity"] == "critical"
    assert lost["error_report_id"] == "er-1234"
    assert lost["inference_node_display_name"] == "gpu-node-7"
    assert "management-stream-reset" in lost["message"]


async def test_a_replica_that_failed_carries_the_nodes_error_report(harness) -> None:
    from control_plane.inference_service_replica_ingest import FAILED_REPLICA_PHASE
    from control_plane.models import ObservedInferenceServiceReplicaEventRow
    from tests.control_plane.model_weight_test_support import inference_node_row

    client, application, sessions = harness
    application.state.victoria_metrics_queries = FakeVictoriaMetrics()
    inference_node_id = uuid.uuid4()
    now = datetime.now(UTC)
    await _seed(sessions, [inference_node_row(inference_node_id)])
    await _seed(
        sessions,
        [
            ObservedInferenceServiceReplicaEventRow(
                event_id="event-1",
                inference_node_id=inference_node_id,
                inference_service_replica_id="replica-gone",
                event_sequence=1,
                desired_state_revision=1,
                spec_fingerprint="f",
                transition_id="t",
                occurred_at=now - timedelta(minutes=30),
                phase_from="INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING",
                phase_to=FAILED_REPLICA_PHASE,
                kind="phase-changed",
                error={"code": "engine-exited", "message": "the engine exited with code 1"},
                context={},
                error_report_id="er-5678",
                received_at=now,
            )
        ],
    )
    payload = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()
    [event] = payload["events"]
    assert event["title"] == "Model failed"
    assert event["error_report_id"] == "er-5678"
    assert "the engine exited with code 1" in event["message"]
    assert event["message"].startswith("Replica replica-gone (since removed) failed: ")
    assert event["routing_model_id"] is None
    unknown = {"model_catalog_id": None, "deploy_profile_path": None, "model_catalog_revision_id": None}
    assert event["failed_replica"] == {"inference_service_replica_id": "replica-gone", **unknown}

    # The deploy's audit record still names the model, also from before the window.
    await _seed(sessions, [deploy_record("replica-gone", model="___probe___-model")])
    payload = (await client.get("/api/v1/service-uptime/timeline", params={"days": 1})).json()
    [event] = payload["events"]
    assert event["message"].startswith("A replica of model ___probe___-model (since removed) failed: ")
    assert event["routing_model_id"] == "___probe___-model"
    assert event["failed_replica"]["deploy_profile_path"] == "___probe___-hardware/___probe___-model"
    assert event["lane_ids"] == ["inference", "model:___probe___-model"]
    assert "model:___probe___-model" in [lane["lane_id"] for lane in payload["lanes"]]


async def test_a_failing_model_with_no_known_deploy_is_an_outage_not_a_start(harness) -> None:
    """A model the records know no deploy for is never read as deploying: a failure is
    not hidden for want of a record."""
    client, application, _sessions = harness
    now = datetime.now(UTC)
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        checks=[_check(now - timedelta(minutes=10 - minute), False) for minute in range(4)]
    )
    payload = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()
    assert [event["title"] for event in payload["events"]] == ["Outage started"]


async def test_a_deploy_before_the_window_that_served_since_makes_later_failures_an_outage(
    harness,
) -> None:
    """The deploy and the model's first pass are both older than the window: the pass
    before the window, read from the series, is what says the model served."""
    client, application, sessions = harness
    now = datetime.now(UTC)
    await _seed(sessions, [_deployed("qwen3.8-27b", now - timedelta(days=5))])
    failures = [_check(now - timedelta(minutes=10 - minute), False) for minute in range(4)]
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(checks=failures)
    deploying = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()
    assert deploying["events"] == [], "never served since the deploy: its start-up window"

    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        checks=[_check(now - timedelta(days=4), True), *failures]
    )
    served = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()
    assert [event["title"] for event in served["events"]] == ["Outage started"]


async def test_the_timeline_aligns_to_the_stored_timezone(harness) -> None:
    client, application, sessions = harness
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
    start = now - timedelta(hours=2)
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        checks=[
            _check(start, True),
            *[
                _check(start + timedelta(minutes=1 + minute), False)
                for minute in range(OUTAGE_CONSECUTIVE_FAILURES)
            ],
        ]
    )

    response = await client.get("/api/v1/service-uptime/timeline", params={"days": 1})

    assert response.status_code == 200, response.text
    payload = response.json()
    assert payload["timezone"] == "Asia/Kolkata"
    outage = next(event for event in payload["events"] if event["title"] == "Outage started")
    local = datetime.fromisoformat(outage["occurred_at"]).astimezone(ZoneInfo("Asia/Kolkata"))
    assert outage["date"] == local.date().isoformat()
    assert outage["segment_index"] == (local.hour * 60 + local.minute) // 10


async def test_a_deploy_marker_carries_its_audit_record(harness) -> None:
    client, _application, sessions = harness
    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    record = _audit_record(
        "inference-service.deploy",
        now - timedelta(hours=1),
        inference_node_id=inference_node_id,
        targets=[
            {"kind": "inference-service", "id": "svc-1"},
            {"kind": "inference-service-replica", "id": "replica-1"},
        ],
        parameters={
            "deploy_profile_path": "rtx6k/qwen38-27b",
            "model_catalog_id": "onprem-ai",
            "model_catalog_revision_id": "c" * 40,
            "deployed_profile_snapshot_digest": "tree-___probe___",
            "replicas": [
                {
                    "inference_service_replica_id": "replica-1",
                    "inference_node_id": str(inference_node_id),
                    "gpu_uuids": ["GPU-0001", "GPU-0002"],
                }
            ],
        },
    )
    await _seed(
        sessions,
        [
            InferenceNodeRow(
                inference_node_id=inference_node_id,
                nickname=None,
                hostname="gpu-box-1",
                latest_boot_id="boot-1",
                lifecycle_manager_version="1.0.0",
                execution_class="container",
                container_runtime="docker",
                container_runtime_version="27",
                first_seen_at=now,
            ),
            record,
        ],
    )

    payload = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()

    [event] = payload["events"]
    assert event["title"] == "Deployed"
    assert event["severity"] == "action"
    assert event["lane_ids"] == ["inference", "model:qwen3.8-27b"]
    assert "by operator" in event["message"]
    assert event["inference_node_display_name"] == "gpu-box-1"
    assert event["audit"] == {
        "audit_log_id": str(record.audit_log_id),
        "actor_kind": "user",
        "actor_username": "operator",
        "client_ip": "192.0.2.10",
        "outcome": "succeeded",
        "outcome_reason": None,
        "deploy_profile_path": "rtx6k/qwen38-27b",
        "model_catalog_id": "onprem-ai",
        "model_catalog_revision_id": "c" * 40,
        "deployed_profile_snapshot_digest": "tree-___probe___",
        "inference_service_id": "svc-1",
        "replicas": [
            {
                "inference_service_replica_id": "replica-1",
                "inference_node_id": str(inference_node_id),
                "inference_node_display_name": "gpu-box-1",
                "gpu_uuids": ["GPU-0001", "GPU-0002"],
            }
        ],
    }


async def test_a_refused_restart_is_drawn_with_its_reason_and_error_report(harness) -> None:
    client, _application, sessions = harness
    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    await _seed(
        sessions,
        [
            _audit_record(
                "inference-service-replica.restart",
                now - timedelta(minutes=30),
                outcome="refused",
                outcome_reason="The inference node is not connected.",
                error_report_id="er-0001",
                inference_node_id=inference_node_id,
                targets=[{"kind": "inference-service-replica", "id": "replica-7"}],
            )
        ],
    )

    payload = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()

    [event] = payload["events"]
    assert event["title"] == "Restart refused"
    assert event["severity"] == "warning"
    assert event["error_report_id"] == "er-0001"
    assert "The inference node is not connected." in event["message"]
    assert event["audit"]["outcome"] == "refused"
    assert event["audit"]["replicas"] == [
        {
            "inference_service_replica_id": "replica-7",
            "inference_node_id": str(inference_node_id),
            "inference_node_display_name": None,
            "gpu_uuids": [],
        }
    ]


async def test_a_redeploy_is_drawn_with_the_revisions_it_moved_between(harness) -> None:
    client, _application, sessions = harness
    now = datetime.now(UTC)
    redeploy = _audit_record(
        "inference-service.redeploy",
        now - timedelta(hours=2),
        parameters={
            "deploy_profile_path": "rtx6k/qwen38-27b",
            "previous_model_catalog_revision_id": "a" * 40,
            "model_catalog_revision_id": "b" * 40,
            "added_replicas": [
                {"inference_service_replica_id": "replica-2", "inference_node_id": None, "gpu_uuids": []}
            ],
        },
    )
    scaled = _audit_record("inference-service.set-replicas", now - timedelta(hours=1), parameters={"model_catalog_revision_id": "b" * 40})
    await _seed(sessions, [redeploy, scaled])

    payload = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()

    by_title = {event["title"]: event for event in payload["events"]}
    assert by_title["Redeployed"]["message"] == (
        "Redeployed: model qwen3.8-27b, by operator. "
        f"From revision {'a' * 12} to {'b' * 12}."
    )
    (placement,) = by_title["Redeployed"]["audit"]["replicas"]
    assert placement["inference_service_replica_id"] == "replica-2"
    assert by_title["Replicas changed"]["message"] == "Replicas changed: model qwen3.8-27b, by operator."


async def test_an_audit_record_without_a_model_and_other_actions_are_not_drawn(harness) -> None:
    client, _application, sessions = harness
    now = datetime.now(UTC)
    await _seed(
        sessions,
        [
            _audit_record("inference-service.deploy", now - timedelta(hours=1), routing_model_id=None),
            _audit_record("api-gateway-key.create", now - timedelta(hours=1)),
            _audit_record("inference-service.undeploy", now - timedelta(days=2)),
        ],
    )

    payload = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()

    assert payload["events"] == []


async def test_an_undeploy_marker_needs_no_metrics_store(harness) -> None:
    client, application, sessions = harness
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        error=RuntimeError("VictoriaMetrics is down")
    )
    await _seed(
        sessions,
        [_audit_record("inference-service.undeploy", datetime.now(UTC) - timedelta(hours=2))],
    )

    payload = (
        await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
    ).json()

    assert [event["title"] for event in payload["events"]] == ["Undeployed"]
    assert payload["events"][0]["audit"]["replicas"] == []
