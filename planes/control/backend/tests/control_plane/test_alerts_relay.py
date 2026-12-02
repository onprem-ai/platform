"""The alerts relay: the two reads, the notification answer, and the two
failure classes.

Every test drives the real router over ASGI with the real AlertsRelay onto a
mocked vmalert/Alertmanager pair, because the value of the assertions is the
shaped answer the Alerts page receives: the compact-by-default catalog, the
expected-severity classification, the inference-node name label, and -- the
previous platform's incident lesson -- that an unreachable evaluation service
raises 502 with its complete reason instead of answering empty, while a
deployment that named no evaluation service is an earlier, different 503.
"""

from datetime import UTC, datetime
from pathlib import Path
from typing import Any
import uuid
from uuid import uuid4

import httpx
import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient

from control_plane.alerts import (
    AlertsRelay,
    count_active_error_alerts,
    router,
)
from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.models import InferenceNodeRow
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role

#: The node the mocked GpuTemperatureCritical instances fire on: one with a
#: nickname, one whose name falls back to its hostname, and one the
#: control plane has never seen (its instance must carry no name label).
NODE_WITH_NICKNAME = uuid4()
NODE_WITH_HOSTNAME_ONLY = uuid4()
UNKNOWN_NODE = uuid4()


def _vmalert_rules_payload() -> dict[str, Any]:
    """A catalog shaped like vmalert's /api/v1/rules: two alerting rules in
    one group (one firing critical, one inactive info heartbeat), one
    recording rule that must be dropped, and an empty group that must be
    dropped too."""
    return {
        "data": {
            "groups": [
                {
                    "name": "gpu-health",
                    "rules": [
                        {
                            "type": "alerting",
                            "name": "GpuTemperatureCritical",
                            "query": "onprem_ai_gpu_temperature_celsius >= 95",
                            "state": "firing",
                            "duration": 60,
                            "labels": {"severity": "critical"},
                            "annotations": {
                                "summary": "GPU hot",
                                "description": "The GPU is too hot.",
                            },
                            "alerts": [
                                {
                                    "labels": {
                                        "gpu_uuid": "GPU-1",
                                        "severity": "critical",
                                        "inference_node_id": str(NODE_WITH_NICKNAME),
                                    },
                                    "value": "96",
                                    "activeAt": "2026-09-17T12:00:00Z",
                                    "state": "firing",
                                    "annotations": {"summary": "GPU GPU-1 hot"},
                                },
                                {
                                    "labels": {
                                        "gpu_uuid": "GPU-2",
                                        "severity": "critical",
                                        "inference_node_id": str(NODE_WITH_HOSTNAME_ONLY),
                                    },
                                    "value": "94",
                                    "activeAt": "2026-09-17T12:05:00Z",
                                    "state": "firing",
                                    "annotations": {"summary": "GPU GPU-2 hot"},
                                },
                                {
                                    "labels": {
                                        "gpu_uuid": "GPU-3",
                                        "severity": "critical",
                                        "inference_node_id": str(UNKNOWN_NODE),
                                    },
                                    "value": "93",
                                    "activeAt": "2026-09-17T12:10:00Z",
                                    "state": "firing",
                                    "annotations": {"summary": "GPU GPU-3 hot"},
                                },
                            ],
                        },
                        {
                            "type": "alerting",
                            "name": "Watchdog",
                            "query": "vector(1)",
                            "state": "firing",
                            "duration": 0,
                            "labels": {"severity": "info"},
                            "annotations": {
                                "summary": "Alerting pipeline heartbeat",
                                "description": "Fires always, by design.",
                            },
                            "alerts": [],
                        },
                        {
                            "type": "recording",
                            "name": "gpu:temperature:max",
                            "query": "max(onprem_ai_gpu_temperature_celsius)",
                            "labels": {},
                            "annotations": {},
                        },
                    ],
                },
                {"name": "empty-group", "rules": []},
            ]
        }
    }


def _vmalert_active_payload() -> dict[str, Any]:
    return {
        "data": {
            "alerts": [
                {
                    "name": "GpuTemperatureCritical",
                    "state": "firing",
                    "labels": {
                        "severity": "critical",
                        "gpu_uuid": "GPU-1",
                        "inference_node_id": str(NODE_WITH_NICKNAME),
                    },
                    "annotations": {"summary": "GPU GPU-1 hot"},
                    "activeAt": "2026-09-17T12:00:00Z",
                    "value": "96",
                },
                {
                    "name": "Watchdog",
                    "state": "firing",
                    "labels": {"severity": "info"},
                    "annotations": {"summary": "Alerting pipeline heartbeat"},
                    "activeAt": "2026-09-17T12:00:00Z",
                    "value": "1",
                },
            ]
        }
    }


def _alertmanager_status_payload(receiver_names: list[str]) -> dict[str, Any]:
    """The status shape Alertmanager v0.28 serves: the effective
    configuration as YAML text under config.original, no structured array."""
    receivers_yaml = "\n".join(f"  - name: {name}" for name in receiver_names)
    original = f"route:\n  receiver: {receiver_names[0]}\nreceivers:\n{receivers_yaml}\n"
    return {"config": {"original": original}}


class _EvaluationServices:
    """The mocked vmalert/Alertmanager pair, with recorded requests."""

    def __init__(self, *, alertmanager_receivers: list[str]) -> None:
        self.requests: list[httpx.Request] = []
        self.alertmanager_receivers = alertmanager_receivers
        self.structured_receivers: list[str] | None = None
        self.vmalert_status = 200
        self.refuse_all = False
        self.transport = httpx.MockTransport(self._delegate)

    def _delegate(self, request: httpx.Request) -> httpx.Response:
        if self.refuse_all:
            raise httpx.ConnectError("connection refused by the evaluation service")
        return self._handle(request)

    def _alertmanager_status(self) -> dict[str, Any]:
        if self.structured_receivers is not None:
            return {
                "config": {
                    "original": "",
                    "receivers": [{"name": name} for name in self.structured_receivers],
                }
            }
        return _alertmanager_status_payload(self.alertmanager_receivers)

    def _handle(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        if request.url.host == "vmalert":
            if self.vmalert_status != 200:
                return httpx.Response(self.vmalert_status, text="broken evaluation")
            if request.url.path == "/api/v1/rules":
                return httpx.Response(200, json=_vmalert_rules_payload())
            if request.url.path == "/api/v1/alerts":
                return httpx.Response(200, json=_vmalert_active_payload())
            return httpx.Response(404, text="unexpected path")
        if request.url.host == "alertmanager":
            if request.url.path == "/api/v2/status":
                return httpx.Response(200, json=self._alertmanager_status())
            return httpx.Response(404, text="unexpected path")
        return httpx.Response(404, text="unexpected host")


@pytest.fixture
async def harness(tmp_path: Path):
    """The alerts routes over a mocked evaluation pair and a per-test
    database holding the two nodes the mocked instances fire on, as an
    authenticated user."""
    engine, sessions = await create_sqlite_sessions(Path(tmp_path) / "alerts.sqlite")
    async with sessions() as session:
        session.add_all(
            [
                InferenceNodeRow(
                    inference_node_id=NODE_WITH_NICKNAME,
                    nickname="gpu-node-3",
                    hostname="host-ignored-when-nickname-set",
                    latest_boot_id="boot-1",
                    lifecycle_manager_version="1.0.0",
                    execution_class="container",
                    container_runtime="docker",
                    container_runtime_version="27",
                    first_seen_at=datetime.now(UTC),
                ),
                InferenceNodeRow(
                    inference_node_id=NODE_WITH_HOSTNAME_ONLY,
                    nickname=None,
                    hostname="backup-node",
                    latest_boot_id="boot-2",
                    lifecycle_manager_version="1.0.0",
                    execution_class="container",
                    container_runtime="docker",
                    container_runtime_version="27",
                    first_seen_at=datetime.now(UTC),
                ),
            ]
        )
        await session.commit()

    services = _EvaluationServices(alertmanager_receivers=["blackhole"])
    application = FastAPI()
    application.include_router(router)
    user = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: user

    async def override_session():
        async with sessions() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    application.state.alerts_relay = AlertsRelay(
        vmalert_url="http://vmalert:8080",
        alertmanager_url="http://alertmanager:9093",
        client=httpx.AsyncClient(transport=services.transport),
    )
    try:
        async with AsyncClient(
            transport=ASGITransport(app=application), base_url="http://test"
        ) as client:
            yield client, services
    finally:
        await application.state.alerts_relay.aclose()
        await engine.dispose()


class TestRulesRead:
    async def test_the_catalog_is_compact_by_default(self, harness) -> None:
        client, _services = harness
        response = await client.get("/api/v1/alerts/rules")
        assert response.status_code == 200
        body = response.json()
        assert [group["name"] for group in body["groups"]] == ["gpu-health"]
        rules = body["groups"][0]["rules"]
        assert [rule["name"] for rule in rules] == [
            "GpuTemperatureCritical",
            "Watchdog",
        ]
        critical = rules[0]
        assert critical["state"] == "firing"
        assert critical["for_duration"] == "1m"
        assert critical["severity"] == "critical"
        assert critical["is_expected"] is False
        assert critical["summary"] == "GPU hot"
        assert critical["active_alerts"][0]["labels"]["gpu_uuid"] == "GPU-1"
        # exclude_none drops the definition keys instead of rendering nulls
        assert "expression" not in critical
        assert "description" not in critical

    async def test_expected_severity_is_classified_not_counted_as_error(self, harness) -> None:
        client, _services = harness
        body = (await client.get("/api/v1/alerts/rules")).json()
        watchdog = body["groups"][0]["rules"][1]
        assert watchdog["severity"] == "info"
        assert watchdog["is_expected"] is True
        assert watchdog["for_duration"] == "0s"

    async def test_include_definitions_adds_expression_and_description(self, harness) -> None:
        client, _services = harness
        body = (
            await client.get("/api/v1/alerts/rules", params={"include_definitions": True})
        ).json()
        rule = body["groups"][0]["rules"][0]
        assert rule["expression"] == "onprem_ai_gpu_temperature_celsius >= 95"
        assert rule["description"] == "The GPU is too hot."

    async def test_state_filter_keeps_rules_and_drops_empty_groups(self, harness) -> None:
        client, _services = harness
        body = (await client.get("/api/v1/alerts/rules", params={"state": "firing"})).json()
        assert [rule["name"] for group in body["groups"] for rule in group["rules"]] == [
            "GpuTemperatureCritical",
            "Watchdog",
        ]
        body = (await client.get("/api/v1/alerts/rules", params={"state": "inactive"})).json()
        assert body["groups"] == []

    async def test_the_notification_answer_is_reported_with_the_catalog(
        self, harness
    ) -> None:
        client, _services = harness
        body = (await client.get("/api/v1/alerts/rules")).json()
        assert body["notification_configured"] is False


class TestActiveRead:
    async def test_active_instances_come_back_classified(self, harness) -> None:
        client, _services = harness
        response = await client.get("/api/v1/alerts/active")
        assert response.status_code == 200
        alerts = response.json()["alerts"]
        assert [alert["name"] for alert in alerts] == [
            "GpuTemperatureCritical",
            "Watchdog",
        ]
        assert alerts[0]["is_expected"] is False
        assert alerts[1]["is_expected"] is True
        assert alerts[1]["severity"] == "info"


class TestInferenceNodeNames:
    """The relay adds the node's NAME beside its id, so the page can show and
    filter by something an operator reads; the id label stays as the join
    key."""

    def _instances(self, body: dict) -> list[dict]:
        return [
            alert
            for group in body["groups"]
            for rule in group["rules"]
            for alert in rule["active_alerts"]
        ]

    async def test_every_known_node_gets_its_name_label(self, harness) -> None:
        client, _services = harness
        body = (await client.get("/api/v1/alerts/rules")).json()
        by_gpu = {alert["labels"]["gpu_uuid"]: alert["labels"] for alert in self._instances(body)}
        assert by_gpu["GPU-1"]["inference_node"] == "gpu-node-3"
        # No nickname: the name falls back to the hostname.
        assert by_gpu["GPU-2"]["inference_node"] == "backup-node"
        # A node the control plane has never seen keeps its id only: no
        # invented name, and the id still identifies it.
        assert "inference_node" not in by_gpu["GPU-3"]
        assert by_gpu["GPU-3"]["inference_node_id"] == str(UNKNOWN_NODE)

    async def test_the_active_read_carries_the_name_label_too(self, harness) -> None:
        client, _services = harness
        body = (await client.get("/api/v1/alerts/active")).json()
        named = next(
            alert for alert in body["alerts"] if alert["name"] == "GpuTemperatureCritical"
        )
        assert named["labels"]["inference_node"] == "gpu-node-3"


class TestAlertCountSummary:
    """The navigation bar's count: alert rules with an active error instance,
    with the expected heartbeat excluded -- a healthy pipeline shows nothing,
    and a rule firing for several inference nodes counts once, as the Alerts
    page counts it."""

    @staticmethod
    def _instance(name: str, severity: str, expected: bool = False) -> Any:
        return {
            "name": name,
            "state": "firing",
            "severity": severity,
            "is_expected": expected,
            "summary": name,
            "labels": {"severity": severity},
            "active_at": "2026-09-17T12:00:00Z",
            "value": "1",
        }

    async def test_counts_rules_with_active_errors_and_excludes_the_expected(self) -> None:
        from control_plane.alerts import ActiveAlertInstance

        alerts = [
            ActiveAlertInstance(**self._instance("GpuTemperatureCritical", "critical")),
            ActiveAlertInstance(**self._instance("GpuThrottleSustained", "warning")),
            ActiveAlertInstance(**self._instance("GpuThrottleSustained", "warning")),
            ActiveAlertInstance(**self._instance("ModelContainerMemoryNearLimit", "warning")),
            ActiveAlertInstance(**self._instance("Watchdog", "info", expected=True)),
        ]
        summary = count_active_error_alerts(
            alerts, updated_at=datetime.now(UTC), evaluation_reachable=True
        )
        # GpuThrottleSustained fires twice (two GPUs) and counts once: three rules,
        # one critical and two warnings, the numbers the Alerts page shows.
        assert (summary.total, summary.critical, summary.warning) == (3, 1, 2)
        assert summary.evaluation_reachable is True

    async def test_a_rule_without_a_severity_label_has_none_and_still_counts_as_an_error(
        self,
    ) -> None:
        """The no-invented-values rule: absence is None, never a word such as "none"
        that a rule could also declare on purpose (and that would mark it expected)."""
        from control_plane.alerts import ActiveAlertInstance, AlertsRelay

        relay = AlertsRelay.__new__(AlertsRelay)

        async def vmalert_get(path: str) -> dict[str, Any]:
            assert path == "/api/v1/alerts"
            return {
                "data": {
                    "alerts": [
                        {
                            "name": "UnlabeledRule",
                            "state": "firing",
                            "labels": {},
                            "annotations": {"summary": "no severity label"},
                            "activeAt": "2026-09-17T12:00:00Z",
                            "value": "1",
                        }
                    ]
                }
            }

        relay._vmalert_get = vmalert_get  # type: ignore[method-assign]
        (alert,) = await relay.fetch_active_alerts()
        assert isinstance(alert, ActiveAlertInstance)
        assert alert.severity is None
        assert alert.is_expected is False
        summary = count_active_error_alerts(
            [alert], updated_at=datetime.now(UTC), evaluation_reachable=True
        )
        assert (summary.total, summary.critical, summary.warning) == (1, 0, 0)

    async def test_an_unreachable_evaluation_keeps_the_last_counts_never_zero(
        self,
    ) -> None:
        from control_plane.alerts import AlertCountSummary

        previous = AlertCountSummary(
            total=2,
            critical=1,
            warning=1,
            updated_at=datetime(2026, 9, 17, 12, 0, tzinfo=UTC),
            evaluation_reachable=True,
        )
        summary = count_active_error_alerts(
            [], updated_at=datetime.now(UTC), evaluation_reachable=False, previous=previous
        )
        # Zero would say "all quiet" at the exact moment nobody can know.
        assert (summary.total, summary.critical, summary.warning) == (2, 1, 1)
        assert summary.evaluation_reachable is False
        assert summary.updated_at == previous.updated_at

    async def test_the_stream_summarizes_the_relay_and_carries_the_reason(
        self,
    ) -> None:
        """The stream method asks the relay, summarizes, and on failure
        returns the previous count with the complete reason instead of
        raising -- a failure is a payload state on an always-running stream."""
        services = _EvaluationServices(alertmanager_receivers=["blackhole"])
        relay = AlertsRelay(
            vmalert_url="http://vmalert:8080",
            alertmanager_url="http://alertmanager:9093",
            client=httpx.AsyncClient(transport=services.transport),
        )
        try:
            summary, failure_reason = await relay.fetch_count_summary(None)
            # The mocked active payload: one firing critical instance
            # (GpuTemperatureCritical), the Watchdog expected and excluded.
            assert failure_reason is None
            assert (summary.total, summary.critical, summary.warning) == (1, 1, 0)
            assert summary.evaluation_reachable is True

            services.refuse_all = True
            unreachable, failure_reason = await relay.fetch_count_summary(summary)
            assert failure_reason is not None
            assert "ConnectError" in failure_reason
            assert unreachable.evaluation_reachable is False
            # The last known counts, kept -- never zeroed.
            assert (unreachable.total, unreachable.critical, unreachable.warning) == (1, 1, 0)
        finally:
            await relay.aclose()


class TestNotificationConfigured:
    async def test_a_named_receiver_means_configured(self, harness) -> None:
        client, services = harness
        services.alertmanager_receivers = ["blackhole", "email-ops"]
        body = (await client.get("/api/v1/alerts/rules")).json()
        assert body["notification_configured"] is True

    async def test_only_the_default_receivers_means_not_configured(
        self, harness
    ) -> None:
        client, _services = harness
        body = (await client.get("/api/v1/alerts/rules")).json()
        assert body["notification_configured"] is False

    async def test_a_structured_receivers_array_is_also_accepted(
        self, harness
    ) -> None:
        """Older Alertmanager builds serve the receivers as a structured array
        beside the YAML; the relay reads either shape."""
        client, services = harness
        services.structured_receivers = ["blackhole", "slack-ops"]
        body = (await client.get("/api/v1/alerts/rules")).json()
        assert body["notification_configured"] is True

    async def test_an_unreachable_notification_router_reads_as_not_configured(
        self, harness
    ) -> None:
        client, services = harness
        services.alertmanager_receivers = ["blackhole"]
        # The catalog read must survive a broken notification side.
        body = (await client.get("/api/v1/alerts/rules")).json()
        assert body["notification_configured"] is False
        assert [group["name"] for group in body["groups"]] == ["gpu-health"]


class TestFailureClasses:
    async def test_an_unreachable_evaluation_service_is_502_with_the_reason(
        self, harness
    ) -> None:
        client, services = harness
        services.refuse_all = True
        response = await client.get("/api/v1/alerts/active")
        assert response.status_code == 502
        assert "ConnectError" in response.json()["detail"]
        assert "connection refused" in response.json()["detail"]

    async def test_an_error_status_from_the_evaluation_service_is_502_with_status_and_body(
        self, harness
    ) -> None:
        client, services = harness
        services.vmalert_status = 500
        response = await client.get("/api/v1/alerts/rules")
        assert response.status_code == 502
        detail = response.json()["detail"]
        assert "HTTP 500" in detail
        assert "broken evaluation" in detail

    async def test_a_deployment_without_an_evaluation_service_is_503(self) -> None:
        application = FastAPI()
        application.include_router(router)
        user = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
        application.dependency_overrides[require_user] = lambda: user
        transport = ASGITransport(app=application)
        async with AsyncClient(transport=transport, base_url="http://test") as client:
            response = await client.get("/api/v1/alerts/rules")
            assert response.status_code == 503
            assert "not configured" in response.json()["detail"]
