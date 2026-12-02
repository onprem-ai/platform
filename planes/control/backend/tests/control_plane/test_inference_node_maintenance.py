"""An inference node's maintenance from the control plane: the broker, the routes and
the snapshot ingest.

The start's request id is both what the node records as who asked and what the audit
record's trigger carries, so the audit log names the account behind a node's maintenance.
Every refusal an operator can resolve is a 409 in operator words; a code this control
plane does not know is a 500 naming its error report.
"""

import uuid
from collections.abc import AsyncIterator, Callable
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from google.protobuf.timestamp_pb2 import Timestamp
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports
from control_plane.inference_node_maintenance.broker import InferenceNodeMaintenanceBroker
from control_plane.inference_node_maintenance.observed import record_observed_maintenance
from control_plane.models import (
    ControlPlaneAuditLogRow,
    InferenceNodeRow,
    ObservedInferenceNodeMaintenanceRow,
)
from control_plane.package_store import MemoryPackageStore
from control_plane.permissions import Role
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.accounts import account
from tests.control_plane.authenticated_override import authenticated_as
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

START_PATH = "/api/v1/inference-nodes/start-maintenance"
END_PATH = "/api/v1/inference-nodes/end-maintenance"
#: A release with maintenance: a newer one than the release that brought it.
NODE_RELEASE = "99.0.0"
NODE_NAME = "___probe___-gpu-1"

#: Engineering vocabulary that must never reach an operator (CLAUDE.md).
INTERNAL_VOCABULARY = ("management stream", "lifecycle manager", "reconciler", "backend instance", "broker")

Answer = Callable[[pb.MaintenanceRequest], pb.InferenceNodeMessage]


def _timestamp(moment: datetime) -> Timestamp:
    stamp = Timestamp()
    stamp.FromDatetime(moment)
    return stamp


def node_answer(request: pb.MaintenanceRequest) -> pb.InferenceNodeMessage:
    """What a node of this release answers: the maintenance after the command."""
    now = datetime.now(UTC)
    if request.WhichOneof("command") == "start":
        maintenance = pb.NodeMaintenance(
            phase=pb.MAINTENANCE_PHASE_ENTERING_MAINTENANCE,
            reason=pb.MAINTENANCE_REASON_OPERATOR_REQUESTED,
            note=request.start.note,
            requester=pb.MaintenanceRequester(
                control_plane_request=pb.ControlPlaneMaintenanceRequest(request_id=request.request_id)
            ),
            grace_period_ends_at=_timestamp(now),
            changed_at=_timestamp(now),
        )
    else:
        maintenance = pb.NodeMaintenance(phase=pb.MAINTENANCE_PHASE_ACCEPTING_WORK)
    return pb.InferenceNodeMessage(
        maintenance_result=pb.MaintenanceResult(request_id=request.request_id, maintenance=maintenance)
    )


def refusal(code: str, message: str) -> Answer:
    def answer(request: pb.MaintenanceRequest) -> pb.InferenceNodeMessage:
        return pb.InferenceNodeMessage(
            maintenance_result=pb.MaintenanceResult(
                request_id=request.request_id,
                maintenance=pb.NodeMaintenance(phase=pb.MAINTENANCE_PHASE_IN_MAINTENANCE),
                error=pb.ErrorDetail(code=code, message=message),
            )
        )

    return answer


class FakeManagementService:
    """Answers from inside the send, as the inbound loop delivers an answer."""

    def __init__(self, broker: InferenceNodeMaintenanceBroker, *, answer: Answer | None, accepts: bool) -> None:
        self._broker = broker
        self._answer = answer
        self._accepts = accepts
        self.requests: list[pb.MaintenanceRequest] = []

    def send_maintenance_request(self, inference_node_id: uuid.UUID, maintenance_request: pb.MaintenanceRequest) -> bool:
        del inference_node_id
        if not self._accepts:
            return False
        self.requests.append(maintenance_request)
        if self._answer is not None:
            self._broker.resolve(self._answer(maintenance_request))
        return True


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[tuple]:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "inference-node-maintenance.sqlite")

    async def no_collection(error_report_id: str) -> None:
        del error_report_id

    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=no_collection,
    )
    inference_node_id = uuid.uuid4()
    now = datetime.now(UTC)
    async with sessions() as database_session:
        database_session.add(
            InferenceNodeRow(
                inference_node_id=inference_node_id,
                hostname=NODE_NAME,
                latest_boot_id="boot-1",
                lifecycle_manager_version=NODE_RELEASE,
                execution_class="EXECUTION_CLASS_CONTAINER",
                container_runtime="docker",
                container_runtime_version="27",
                supports_dynamic_mig=False,
                administrative_state="active",
                administrative_state_changed_at=now,
                first_seen_at=now,
                observed_state_revision=0,
                applied_desired_state_revision=0,
            )
        )
        await database_session.commit()

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    administrator = account("___probe___-admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = authenticated_as(administrator)
    fastapi_app.dependency_overrides[get_session] = override_get_session
    broker = InferenceNodeMaintenanceBroker()
    fastapi_app.state.inference_node_maintenance_broker = broker
    fastapi_app.state.inference_management_service = None

    async with AsyncClient(
        transport=ASGITransport(app=fastapi_app, raise_app_exceptions=False), base_url="http://test"
    ) as http_client:
        yield http_client, inference_node_id, broker, sessions

    fastapi_app.dependency_overrides.clear()
    del fastapi_app.state.inference_node_maintenance_broker
    del fastapi_app.state.inference_management_service
    configure_error_reports()
    await broker.aclose()
    await engine.dispose()


def install(broker: InferenceNodeMaintenanceBroker, *, answer: Answer | None = node_answer, accepts: bool = True) -> FakeManagementService:
    from control_plane.main import fastapi_app

    service = FakeManagementService(broker, answer=answer, accepts=accepts)
    fastapi_app.state.inference_management_service = service
    return service


def assert_operator_language(detail: str) -> None:
    lowered = detail.lower()
    for term in INTERNAL_VOCABULARY:
        assert term not in lowered, f"{term!r} reached the operator: {detail}"


async def audit_rows(sessions) -> list[ControlPlaneAuditLogRow]:
    async with sessions() as session:
        return list((await session.execute(select(ControlPlaneAuditLogRow))).scalars())


async def test_a_start_reaches_the_node_and_its_request_id_names_the_account(harness) -> None:
    http_client, inference_node_id, broker, sessions = harness
    service = install(broker)

    response = await http_client.post(
        START_PATH,
        json={"inference_node_id": str(inference_node_id), "note": "___probe___ replacing GPU 2", "grace_period_seconds": 90},
    )

    assert response.status_code == 200, response.text
    body = response.json()
    assert body["maintenance"]["phase"] == "entering-maintenance"
    assert body["maintenance"]["reason"] == "operator-requested"
    assert body["maintenance"]["note"] == "___probe___ replacing GPU 2"
    (sent,) = service.requests
    assert sent.start.grace_period.seconds == 90
    assert sent.start.note == "___probe___ replacing GPU 2"
    # The node records the request id; the audit record carries the same one.
    assert body["maintenance"]["requester"] == {
        "kind": "control-plane-request",
        "request_id": sent.request_id,
        "node_command_user": None,
    }
    (record,) = await audit_rows(sessions)
    assert record.action == "inference-node.start-maintenance"
    assert record.outcome == "succeeded"
    assert record.actor_username == "___probe___-admin"
    assert record.trigger["request_id"] == sent.request_id
    assert broker.pending_count == 0


async def test_an_unnamed_grace_period_is_the_default_and_a_negative_one_is_refused(harness) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    service = install(broker)
    response = await http_client.post(START_PATH, json={"inference_node_id": str(inference_node_id)})
    assert response.status_code == 200, response.text
    assert service.requests[0].start.grace_period.seconds == 180
    refused = await http_client.post(
        START_PATH, json={"inference_node_id": str(inference_node_id), "grace_period_seconds": -1}
    )
    assert refused.status_code == 422


async def test_an_end_answers_the_node_accepting_work_and_is_audited(harness) -> None:
    http_client, inference_node_id, broker, sessions = harness
    install(broker)
    response = await http_client.post(END_PATH, json={"inference_node_id": str(inference_node_id)})
    assert response.status_code == 200, response.text
    assert response.json()["maintenance"]["phase"] == "accepting-work"
    (record,) = await audit_rows(sessions)
    assert record.action == "inference-node.end-maintenance"


@pytest.mark.parametrize(
    ("code", "words"),
    [
        ("maintenance-already-started", "___probe___ the node said why"),
        ("maintenance-not-started", "is not in maintenance"),
        ("maintenance-ended-by-software-update", "ends the maintenance itself"),
    ],
)
async def test_the_nodes_refusals_are_the_operators_to_resolve(harness, code: str, words: str) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    install(broker, answer=refusal(code, "___probe___ the node said why"))
    response = await http_client.post(END_PATH, json={"inference_node_id": str(inference_node_id)})
    assert response.status_code == 409, response.text
    assert response.headers["X-Refusal-Code"] == code
    detail = response.json()["detail"]
    assert words in detail and "Nothing was changed" in detail
    assert_operator_language(detail)


async def test_a_node_that_is_not_connected_names_the_command_on_the_machine(harness) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    install(broker, accepts=False)
    response = await http_client.post(START_PATH, json={"inference_node_id": str(inference_node_id)})
    assert response.status_code == 409, response.text
    assert response.headers["X-Refusal-Code"] == "inference-node-not-connected"
    detail = response.json()["detail"]
    assert "not connected" in detail and "onprem-ai-node maintenance start" in detail
    assert_operator_language(detail)


async def test_an_unknown_refusal_generates_an_error_report(harness) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    install(broker, answer=refusal("___probe___-unknown-code", "___probe___"))
    response = await http_client.post(START_PATH, json={"inference_node_id": str(inference_node_id)})
    assert response.status_code == 500, response.text
    body = response.json()
    assert body.get("error_report_id")
    assert "error report" in str(body).lower()


async def test_an_unknown_inference_node_is_answered_before_anything_is_sent(harness) -> None:
    http_client, _inference_node_id, broker, _sessions = harness
    service = install(broker)
    response = await http_client.post(START_PATH, json={"inference_node_id": str(uuid.uuid4())})
    assert response.status_code == 404
    assert service.requests == []


async def test_a_snapshot_records_the_maintenance_and_a_new_one_replaces_it(tmp_path: Path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "observed.sqlite")
    inference_node_id = uuid.uuid4()
    now = datetime.now(UTC)
    async with sessions() as session:
        session.add(
            InferenceNodeRow(
                inference_node_id=inference_node_id, hostname=NODE_NAME, latest_boot_id="b",
                lifecycle_manager_version=NODE_RELEASE, execution_class="EXECUTION_CLASS_CONTAINER",
                container_runtime="docker", container_runtime_version="27", supports_dynamic_mig=False,
                administrative_state="active", administrative_state_changed_at=now, first_seen_at=now,
                observed_state_revision=0, applied_desired_state_revision=0,
            )
        )
        await session.commit()
        await record_observed_maintenance(
            session,
            inference_node_id,
            pb.NodeMaintenance(
                phase=pb.MAINTENANCE_PHASE_ENTERING_MAINTENANCE,
                reason=pb.MAINTENANCE_REASON_MACHINE_SHUTDOWN,
                requester=pb.MaintenanceRequester(node_automatic=pb.NodeAutomaticMaintenance()),
                grace_period_ends_at=_timestamp(now),
                changed_at=_timestamp(now),
            ),
            now,
        )
        await session.commit()
        row = await session.get(ObservedInferenceNodeMaintenanceRow, inference_node_id)
        assert row is not None
        assert (row.phase, row.reason, row.requester_kind, row.requester_value, row.note) == (
            "entering-maintenance", "machine-shutdown", "node-automatic", None, None,
        )
        await record_observed_maintenance(
            session, inference_node_id, pb.NodeMaintenance(phase=pb.MAINTENANCE_PHASE_ACCEPTING_WORK), now
        )
        await session.commit()
        await session.refresh(row)
        assert (row.phase, row.reason, row.requester_kind, row.grace_period_ends_at) == ("accepting-work", None, None, None)
    await engine.dispose()


def test_the_card_words_say_why_who_and_what_comes_back() -> None:
    from control_plane.inference_node_maintenance.domain import (
        InferenceNodeMaintenanceView,
        MaintenanceRequesterView,
        maintenance_display,
    )

    in_maintenance = maintenance_display(
        NODE_NAME,
        InferenceNodeMaintenanceView(
            phase="in-maintenance",
            reason="operator-requested",
            note="___probe___ replacing GPU 2",
            requester=MaintenanceRequesterView(kind="node-command-user", node_command_user="___probe___-user"),
            grace_period_ends_at=None,
            changed_at=datetime.now(UTC),
        ),
        connected=True,
    )
    assert in_maintenance.label == "In maintenance"
    assert "on the machine by ___probe___-user" in in_maintenance.message
    assert "start again when maintenance ends" in in_maintenance.message
    assert '"___probe___ replacing GPU 2"' in in_maintenance.message
    assert in_maintenance.end_unavailable_reason is None
    assert in_maintenance.start_unavailable_reason is not None
    assert_operator_language(in_maintenance.message)

    update = maintenance_display(
        NODE_NAME,
        InferenceNodeMaintenanceView(
            phase="entering-maintenance", reason="software-update", note=None,
            requester=MaintenanceRequesterView(kind="control-plane-request", request_id="___probe___"),
            grace_period_ends_at=datetime(2026, 11, 14, 10, 30, tzinfo=UTC), changed_at=datetime.now(UTC),
        ),
        connected=True,
    )
    assert "2026-11-14 10:30:00 UTC" in update.message
    assert update.end_unavailable_reason is not None and "software update" in update.end_unavailable_reason

    older = maintenance_display(NODE_NAME, None, connected=True, has_maintenance=False)
    assert older.label == "Accepting work"
    assert older.start_unavailable_reason is not None and "Software update" in older.start_unavailable_reason
    # A node with maintenance that has not reported it yet: Start stays offered.
    unreported = maintenance_display(NODE_NAME, None, connected=True)
    assert unreported.start_unavailable_reason is None and "has not reported" in unreported.message

    offline = maintenance_display(
        NODE_NAME,
        InferenceNodeMaintenanceView(
            phase="accepting-work", reason=None, note=None, requester=None, grace_period_ends_at=None, changed_at=None
        ),
        connected=False,
    )
    assert offline.start_unavailable_reason is not None and "onprem-ai-node maintenance" in offline.start_unavailable_reason


async def test_the_card_shows_the_nodes_answer_at_once(harness) -> None:
    """The node's answer is recorded as its maintenance before the route answers, so the
    card does not show the old state until the next snapshot."""
    from control_plane.inference_nodes import read_inference_nodes

    http_client, inference_node_id, broker, sessions = harness
    install(broker)
    response = await http_client.post(START_PATH, json={"inference_node_id": str(inference_node_id)})
    assert response.status_code == 200, response.text
    async with sessions() as session:
        (listed,) = [node for node in await read_inference_nodes(session) if node.inference_node_id == inference_node_id]
    assert listed.maintenance is not None and listed.maintenance.phase == "entering-maintenance"
    response = await http_client.post(END_PATH, json={"inference_node_id": str(inference_node_id)})
    assert response.status_code == 200, response.text
    async with sessions() as session:
        (listed,) = [node for node in await read_inference_nodes(session) if node.inference_node_id == inference_node_id]
    assert listed.maintenance is not None and listed.maintenance.phase == "accepting-work"


@pytest.mark.parametrize(("release", "forgotten"), [("5.3.2", True), ("5.4.0", False)])
async def test_a_snapshot_without_maintenance_forgets_the_row_only_for_a_release_without_it(
    tmp_path: Path, release: str, forgotten: bool
) -> None:
    """A node back on a release without maintenance reports none, and its old row goes,
    so its models are not counted as planned maintenance. A node with maintenance always
    reports it; a snapshot without it never deletes its row on a guess."""
    from control_plane.inference_nodes import InferenceNodeRegistry
    from tests.control_plane.model_weight_test_support import add_connected_inference_node

    engine, sessions = await create_sqlite_sessions(tmp_path / "forget.sqlite")
    inference_node_id = uuid.uuid4()
    inference_node_session_id = await add_connected_inference_node(sessions, inference_node_id)
    now = datetime.now(UTC)
    async with sessions() as session:
        node = await session.get(InferenceNodeRow, inference_node_id)
        assert node is not None
        node.lifecycle_manager_version = release
        await record_observed_maintenance(
            session, inference_node_id, pb.NodeMaintenance(phase=pb.MAINTENANCE_PHASE_IN_MAINTENANCE), now
        )
        await session.commit()
    await InferenceNodeRegistry(sessions).record_snapshot(
        pb.NodeSnapshot(inference_node_id=str(inference_node_id)), inference_node_session_id
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceNodeMaintenanceRow, inference_node_id)
        assert (row is None) == forgotten
    await engine.dispose()


async def test_an_older_answer_does_not_overwrite_a_newer_snapshot(tmp_path: Path) -> None:
    """A command's answer and the node's snapshot arrive in either order; the node's
    clock orders them, so the card never goes back to an older phase."""
    from control_plane.inference_node_maintenance.domain import InferenceNodeMaintenanceView
    from control_plane.inference_node_maintenance.observed import record_maintenance_view

    engine, sessions = await create_sqlite_sessions(tmp_path / "order.sqlite")
    inference_node_id = uuid.uuid4()
    now = datetime.now(UTC)
    async with sessions() as session:
        session.add(
            InferenceNodeRow(
                inference_node_id=inference_node_id, hostname=NODE_NAME, latest_boot_id="b",
                lifecycle_manager_version=NODE_RELEASE, execution_class="EXECUTION_CLASS_CONTAINER",
                container_runtime="docker", container_runtime_version="27", supports_dynamic_mig=False,
                administrative_state="active", administrative_state_changed_at=now, first_seen_at=now,
                observed_state_revision=0, applied_desired_state_revision=0,
            )
        )
        await session.commit()
        newer = InferenceNodeMaintenanceView(
            phase="in-maintenance", reason="operator-requested", note=None, requester=None,
            grace_period_ends_at=None, changed_at=now,
        )
        older = InferenceNodeMaintenanceView(
            phase="entering-maintenance", reason="operator-requested", note=None, requester=None,
            grace_period_ends_at=now, changed_at=now - timedelta(seconds=1),
        )
        await record_maintenance_view(session, inference_node_id, newer, now)
        await record_maintenance_view(session, inference_node_id, older, now)
        await session.commit()
        row = await session.get(ObservedInferenceNodeMaintenanceRow, inference_node_id)
        assert row is not None and row.phase == "in-maintenance"
    await engine.dispose()


async def test_a_node_without_maintenance_is_refused_at_once(harness) -> None:
    """A node of a release before maintenance ignores the command: the control plane
    refuses it at once and names the update, instead of waiting for no answer."""
    from control_plane.models import InferenceNodeRow as Row

    http_client, inference_node_id, broker, sessions = harness
    service = install(broker)
    async with sessions() as session:
        row = await session.get(Row, inference_node_id)
        assert row is not None
        row.lifecycle_manager_version = "5.4.0-rc.1"
        await session.commit()
    response = await http_client.post(START_PATH, json={"inference_node_id": str(inference_node_id)})
    assert response.status_code == 409, response.text
    assert response.headers["X-Refusal-Code"] == "maintenance-not-supported"
    assert "Software update" in response.json()["detail"]
    assert service.requests == []


async def test_a_command_the_node_did_not_confirm_names_its_request_id_in_the_audit_log(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The node may have made the change after all: the refused audit record carries the
    same request id the node records as who asked, so the two can be joined."""
    from control_plane.inference_node_maintenance import broker as broker_module

    monkeypatch.setattr(broker_module, "MAINTENANCE_DEADLINE_SECONDS", 0.01)
    http_client, inference_node_id, broker, sessions = harness
    service = install(broker, answer=None)
    response = await http_client.post(START_PATH, json={"inference_node_id": str(inference_node_id)})
    assert response.status_code == 409, response.text
    assert response.headers["X-Refusal-Code"] == "inference-node-did-not-answer"
    (sent,) = service.requests
    assert sent.request_id in response.json()["detail"]
    records = [row for row in await audit_rows(sessions) if row.action == "inference-node.start-maintenance"]
    assert [row.trigger["request_id"] for row in records] == [sent.request_id]
