"""Restarting an inference node from the control plane: the broker and the HTTP contract.

The answer arrives on the management stream with no request/response framing, so the
broker correlates it by `request_id`. Every answer an operator can see is pinned with its
classification: a node that is not connected, did not confirm, or runs from a
development checkout is an expected 409 naming the next step, never an internal
component; a refusal this control plane does not know is a 500 naming its error report.
"""

import uuid
from collections.abc import AsyncIterator, Callable
from datetime import UTC, datetime
from pathlib import Path

import pytest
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
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.error_reports.store import get_error_report
from control_plane.inference_node_requests import InferenceNodeDidNotAccept, InferenceNodeDidNotAnswer
from control_plane.inference_node_restart.broker import InferenceNodeRestartBroker
from control_plane.inference_node_restart.domain import (
    UNSUPERVISED_CODE,
    InferenceNodeRestartRefused,
)
from control_plane.models import ControlPlaneAuditLogRow, InferenceNodeRow
from control_plane.package_store import MemoryPackageStore
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.authenticated_override import authenticated_as
from tests.control_plane.accounts import account
from control_plane.permissions import Role

RESTART_PATH = "/api/v1/inference-nodes/restart"
NODE_NAME = "___probe___-gpu-1"

#: Engineering vocabulary that must never reach an operator (CLAUDE.md).
INTERNAL_VOCABULARY = (
    "management stream",
    "lifecycle manager",
    "reconciler",
    "backend instance",
    "broker",
    "service manager",
)

Answer = Callable[[str], pb.InferenceNodeMessage]


def accepted(request_id: str) -> pb.InferenceNodeMessage:
    return pb.InferenceNodeMessage(
        restart_lifecycle_manager_result=pb.RestartLifecycleManagerResult(request_id=request_id)
    )


def refusal(code: str, message: str) -> Answer:
    def answer(request_id: str) -> pb.InferenceNodeMessage:
        return pb.InferenceNodeMessage(
            restart_lifecycle_manager_result=pb.RestartLifecycleManagerResult(
                request_id=request_id, error=pb.ErrorDetail(code=code, message=message)
            )
        )

    return answer


class FakeManagementService:
    """Stands in for the management service; answers from inside the send, as the
    inbound loop delivers an answer relative to the request that prompted it."""

    def __init__(self, broker: InferenceNodeRestartBroker, *, answer: Answer | None, accepts: bool) -> None:
        self._broker = broker
        self._answer = answer
        self._accepts = accepts
        self.requests: list[pb.RestartLifecycleManagerRequest] = []

    def send_restart_lifecycle_manager_request(
        self,
        inference_node_id: uuid.UUID,
        restart_lifecycle_manager_request: pb.RestartLifecycleManagerRequest,
    ) -> bool:
        del inference_node_id
        if not self._accepts:
            return False
        self.requests.append(restart_lifecycle_manager_request)
        if self._answer is not None:
            self._broker.resolve(self._answer(restart_lifecycle_manager_request.request_id))
        return True


# --- the broker ---------------------------------------------------------------------


async def test_an_accepted_restart_resolves_the_request_that_asked() -> None:
    broker = InferenceNodeRestartBroker()
    sender = FakeManagementService(broker, answer=accepted, accepts=True)
    inference_node_id = uuid.uuid4()

    restarted = await broker.restart(sender, inference_node_id)

    (sent,) = sender.requests
    assert sent.request_id
    assert restarted.inference_node_id == inference_node_id
    assert broker.pending_count == 0


async def test_a_refusal_carries_the_code_and_the_reason() -> None:
    broker = InferenceNodeRestartBroker()
    sender = FakeManagementService(
        broker, answer=refusal(UNSUPERVISED_CODE, "runs from a checkout"), accepts=True
    )

    with pytest.raises(InferenceNodeRestartRefused) as raised:
        await broker.restart(sender, uuid.uuid4())

    assert raised.value.code == UNSUPERVISED_CODE
    assert raised.value.detail == "runs from a checkout"
    assert broker.pending_count == 0


async def test_a_node_held_elsewhere_is_not_accepted_and_leaves_nothing_behind() -> None:
    broker = InferenceNodeRestartBroker()
    with pytest.raises(InferenceNodeDidNotAccept):
        await broker.restart(FakeManagementService(broker, answer=None, accepts=False), uuid.uuid4())
    assert broker.pending_count == 0


async def test_a_node_that_never_answers_times_out_and_leaves_nothing_behind() -> None:
    broker = InferenceNodeRestartBroker()
    with pytest.raises(InferenceNodeDidNotAnswer) as raised:
        await broker.restart(
            FakeManagementService(broker, answer=None, accepts=True), uuid.uuid4(), deadline_seconds=0.01
        )
    assert "did not answer the restart request" in str(raised.value)
    assert broker.pending_count == 0


def test_an_unrelated_payload_is_not_mistaken_for_an_answer() -> None:
    broker = InferenceNodeRestartBroker()
    unrelated = pb.InferenceNodeMessage(
        change_cached_file_set_directory_result=pb.ChangeCachedFileSetDirectoryResult(request_id="r")
    )
    assert broker.resolve(unrelated) is False


# --- the route ----------------------------------------------------------------------


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[tuple]:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "inference-node-restart.sqlite")
    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_no_collection,
    )
    inference_node_id = uuid.uuid4()
    now = datetime.now(UTC)
    async with sessions() as database_session:
        database_session.add(
            InferenceNodeRow(
                inference_node_id=inference_node_id,
                hostname=NODE_NAME,
                latest_boot_id="boot-1",
                lifecycle_manager_version="1.0.0",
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

    broker = InferenceNodeRestartBroker()
    fastapi_app.state.inference_node_restart_broker = broker
    fastapi_app.state.inference_management_service = None

    async with AsyncClient(
        # The 500 handler answers and then re-raises for uvicorn's log; read the answer.
        transport=ASGITransport(app=fastapi_app, raise_app_exceptions=False),
        base_url="http://test",
    ) as http_client:
        yield http_client, inference_node_id, broker, sessions

    fastapi_app.dependency_overrides.clear()
    del fastapi_app.state.inference_node_restart_broker
    del fastapi_app.state.inference_management_service
    configure_error_reports()
    await broker.aclose()
    await engine.dispose()


async def _no_collection(error_report_id: str) -> None:
    del error_report_id


def install(
    broker: InferenceNodeRestartBroker, *, answer: Answer | None = None, accepts: bool = True
) -> FakeManagementService:
    from control_plane.main import fastapi_app

    service = FakeManagementService(broker, answer=answer, accepts=accepts)
    fastapi_app.state.inference_management_service = service
    return service


async def restart(http_client: AsyncClient, inference_node_id: uuid.UUID):
    return await http_client.post(RESTART_PATH, json={"inference_node_id": str(inference_node_id)})


def assert_operator_language(detail: str) -> None:
    lowered = detail.lower()
    for term in INTERNAL_VOCABULARY:
        assert term not in lowered, f"{term!r} reached the operator: {detail}"


async def audit_rows(sessions) -> list[ControlPlaneAuditLogRow]:
    async with sessions() as session:
        return list((await session.execute(select(ControlPlaneAuditLogRow))).scalars())


async def test_an_accepted_restart_answers_and_is_audited(harness) -> None:
    http_client, inference_node_id, broker, sessions = harness
    service = install(broker, answer=accepted)

    response = await restart(http_client, inference_node_id)

    assert response.status_code == 200, response.text
    assert response.json() == {"inference_node_id": str(inference_node_id)}
    assert len(service.requests) == 1
    assert broker.pending_count == 0
    (record,) = await audit_rows(sessions)
    assert record.action == "inference-node.restart"
    assert record.outcome == "succeeded"
    assert record.actor_username == "___probe___-admin"
    assert record.inference_node_id == inference_node_id


async def test_a_node_without_a_service_to_restart_it_is_told_to_restart_on_the_machine(harness) -> None:
    http_client, inference_node_id, broker, sessions = harness
    install(broker, answer=refusal(UNSUPERVISED_CODE, "no service manager starts it again"))

    response = await restart(http_client, inference_node_id)

    assert response.status_code == 409, response.text
    body = response.json()
    detail = body["detail"]
    assert "development checkout" in detail
    assert "was not restarted" in detail
    assert "Restart it on the machine itself" in detail
    # A refusal carries its report's id, so the toast can open it.
    assert uuid.UUID(body["error_report_id"])
    assert "error report" not in detail
    assert_operator_language(detail)
    (record,) = await audit_rows(sessions)
    assert record.outcome == "refused"
    assert UNSUPERVISED_CODE in (record.outcome_reason or "")
    assert record.error_report_id == body["error_report_id"]


async def test_a_node_that_is_not_connected_here_is_told_to_connect_and_retry(harness) -> None:
    http_client, inference_node_id, broker, sessions = harness
    install(broker, accepts=False)

    response = await restart(http_client, inference_node_id)

    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "not connected to the control plane" in detail
    assert "try again" in detail
    assert_operator_language(detail)
    assert broker.pending_count == 0
    # A refusal on the audit trail that names what the command ran into. The message
    # is the wait's; the trace is the error trace policy's like every failure's, so the
    # signed-in operator's refusal names its report and the audit record links it.
    await drain_seed_tasks()
    (record,) = await audit_rows(sessions)
    assert record.outcome == "refused"
    assert "InferenceNodeDidNotAccept" in (record.outcome_reason or "")
    assert record.error_report_id == response.json()["error_report_id"]


async def test_a_node_that_does_not_answer_in_time_is_told_to_check_and_retry(harness, monkeypatch) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    from control_plane.inference_node_restart import broker as broker_module

    monkeypatch.setattr(broker_module, "RESTART_DEADLINE_SECONDS", 0.01)
    install(broker)

    response = await restart(http_client, inference_node_id)

    assert response.status_code == 409
    # Expected (a 409, never a 5xx), and a wait: the sentence names the next step, and
    # the report it left is named beside it (the error trace policy).
    assert uuid.UUID(response.json()["error_report_id"])
    detail = response.json()["detail"]
    assert "did not confirm the restart" in detail
    assert "Servers" in detail
    assert "try again" in detail
    assert_operator_language(detail)
    assert broker.pending_count == 0


async def test_an_unknown_refusal_generates_an_error_report_and_names_it(harness) -> None:
    http_client, inference_node_id, broker, sessions = harness
    install(broker, answer=refusal("lifecycle-manager-restart-from-the-future", "a newer refusal"))

    response = await restart(http_client, inference_node_id)
    await drain_seed_tasks()

    assert response.status_code == 500, response.text
    body = response.json()
    error_report_id = body["error_report_id"]
    assert uuid.UUID(error_report_id)
    detail = body["detail"]
    assert "defect" in detail
    assert "kept running" in detail
    assert "An error report has been generated; contact support with the error report id" in detail
    assert "a newer refusal" not in detail  # technical detail belongs in the report
    assert_operator_language(detail)
    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored is not None
    assert stored.operation == f"POST {RESTART_PATH}"
    assert stored.involved_object_ids["inference_node_id"] == str(inference_node_id)
    (record,) = await audit_rows(sessions)
    assert record.outcome == "failed"
    assert "a newer refusal" in (record.outcome_reason or "")
    # The audit record links the report the 500 named: one report, three surfaces.
    assert record.error_report_id == error_report_id


async def test_an_unknown_inference_node_is_answered_before_anything_is_sent(harness) -> None:
    http_client, _inference_node_id, broker, _sessions = harness
    service = install(broker, answer=accepted)

    unknown = uuid.uuid4()
    response = await restart(http_client, unknown)

    assert response.status_code == 404
    assert str(unknown) in response.json()["detail"]
    assert service.requests == []


async def test_a_control_plane_still_starting_says_so(harness) -> None:
    http_client, inference_node_id, _broker, _sessions = harness

    response = await restart(http_client, inference_node_id)

    assert response.status_code == 409
    assert "still starting" in response.json()["detail"]


async def test_only_an_administrator_may_restart(harness) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    from control_plane.main import fastapi_app

    service = install(broker, answer=accepted)

    operator = account("___probe___-operator", Role.OPERATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = authenticated_as(operator)

    response = await restart(http_client, inference_node_id)

    assert response.status_code == 403
    assert "inference-nodes:write" in response.json()["detail"]
    assert service.requests == []
