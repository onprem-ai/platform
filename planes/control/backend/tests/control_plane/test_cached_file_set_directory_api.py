"""The HTTP contract for changing an inference node's cached file set directory.

Every answer an operator can see is pinned here with its classification. An expected
refusal -- model weights still on the node, downloads running, a path that cannot be
used, a node that is not connected or did not answer -- names the next step and never an
internal component. An unexpected failure -- the node could not record the change, a
refusal code this control plane does not know, an answer it cannot read -- is a 500
naming the error report written for it.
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
from control_plane.cached_file_set_directory.broker import CachedFileSetDirectoryBroker
from control_plane.cached_file_set_directory.domain import (
    DOWNLOADS_ACTIVE_CODE,
    INVALID_CODE,
    INSPECTION_FAILED_CODE,
    NOT_EMPTY_CODE,
    NOT_PERSISTED_CODE,
    NOT_WRITABLE_CODE,
    TARGET_NOT_EMPTY_CODE,
)
from control_plane.models import ControlPlaneAuditLogRow, InferenceNodeRow
from control_plane.package_store import MemoryPackageStore
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.authenticated_override import authenticated_as
from tests.control_plane.accounts import account
from control_plane.permissions import Permission, Role

CHANGE_PATH = "/api/v1/inference-nodes/cached-file-set-directory/change"
NODE_NAME = "___probe___-gpu-1"
OLD_DIRECTORY = "/var/lib/___probe___/cached-file-sets"
NEW_DIRECTORY = "/mnt/___probe___/cached-file-sets"

#: Engineering vocabulary that must never reach an operator (CLAUDE.md).
INTERNAL_VOCABULARY = (
    "management stream",
    "download queue",
    "lifecycle manager",
    "reconciler",
    "backend instance",
    "broker",
)

Answer = Callable[[str], pb.InferenceNodeMessage]


class FakeManagementService:
    """Stands in for the management service; answers from inside the send, as the
    inbound loop delivers an answer relative to the request that prompted it."""

    def __init__(self, broker: CachedFileSetDirectoryBroker, *, answer: Answer | None, accepts: bool) -> None:
        self._broker = broker
        self._answer = answer
        self._accepts = accepts
        self.requests: list[pb.ChangeCachedFileSetDirectoryRequest] = []

    def send_change_cached_file_set_directory_request(
        self,
        inference_node_id: uuid.UUID,
        change_cached_file_set_directory_request: pb.ChangeCachedFileSetDirectoryRequest,
    ) -> bool:
        del inference_node_id
        if not self._accepts:
            return False
        self.requests.append(change_cached_file_set_directory_request)
        if self._answer is not None:
            self._broker.resolve(self._answer(change_cached_file_set_directory_request.request_id))
        return True


def success(removal_error: str = "") -> Answer:
    def answer(request_id: str) -> pb.InferenceNodeMessage:
        return pb.InferenceNodeMessage(
            change_cached_file_set_directory_result=pb.ChangeCachedFileSetDirectoryResult(
                request_id=request_id,
                cached_file_set_directory=NEW_DIRECTORY,
                previous_directory_removal_error=removal_error,
            )
        )

    return answer


def refusal(code: str, message: str) -> Answer:
    # retryable as the node sets it: true for every refusal an operator action resolves.
    def answer(request_id: str) -> pb.InferenceNodeMessage:
        return pb.InferenceNodeMessage(
            change_cached_file_set_directory_result=pb.ChangeCachedFileSetDirectoryResult(
                request_id=request_id,
                cached_file_set_directory=OLD_DIRECTORY,
                error=pb.ErrorDetail(code=code, message=message, retryable=True),
            )
        )

    return answer


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[tuple]:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "cached-file-set-directory.sqlite")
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
                data_directories={
                    "data_directory": "/var/lib/___probe___",
                    "cached_file_set_directory": OLD_DIRECTORY,
                },
            )
        )
        await database_session.commit()

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    administrator = account("___probe___-admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = authenticated_as(administrator)
    fastapi_app.dependency_overrides[get_session] = override_get_session

    broker = CachedFileSetDirectoryBroker()
    fastapi_app.state.cached_file_set_directory_broker = broker
    fastapi_app.state.inference_management_service = None

    async with AsyncClient(
        # The 500 handler answers and then re-raises for uvicorn's log; read the answer.
        transport=ASGITransport(app=fastapi_app, raise_app_exceptions=False),
        base_url="http://test",
    ) as http_client:
        yield http_client, inference_node_id, broker, sessions

    fastapi_app.dependency_overrides.clear()
    del fastapi_app.state.cached_file_set_directory_broker
    del fastapi_app.state.inference_management_service
    configure_error_reports()
    await broker.aclose()
    await engine.dispose()


async def _no_collection(error_report_id: str) -> None:
    del error_report_id


def install(broker: CachedFileSetDirectoryBroker, *, answer: Answer | None = None, accepts: bool = True) -> FakeManagementService:
    from control_plane.main import fastapi_app

    service = FakeManagementService(broker, answer=answer, accepts=accepts)
    fastapi_app.state.inference_management_service = service
    return service


async def change(http_client: AsyncClient, inference_node_id: uuid.UUID, directory: str = NEW_DIRECTORY):
    return await http_client.post(
        CHANGE_PATH,
        json={"inference_node_id": str(inference_node_id), "cached_file_set_directory": directory},
    )


def assert_operator_language(detail: str) -> None:
    lowered = detail.lower()
    for term in INTERNAL_VOCABULARY:
        assert term not in lowered, f"{term!r} reached the operator: {detail}"


async def audit_rows(sessions) -> list[ControlPlaneAuditLogRow]:
    async with sessions() as session:
        return list((await session.execute(select(ControlPlaneAuditLogRow))).scalars())


async def test_a_change_answers_the_directory_in_effect_and_is_audited(harness) -> None:
    http_client, inference_node_id, broker, sessions = harness
    service = install(broker, answer=success())

    response = await change(http_client, inference_node_id)

    assert response.status_code == 200, response.text
    assert response.json() == {
        "cached_file_set_directory": NEW_DIRECTORY,
        "previous_directory_removal_error": None,
    }
    (sent,) = service.requests
    assert sent.cached_file_set_directory == NEW_DIRECTORY
    assert broker.pending_count == 0
    (record,) = await audit_rows(sessions)
    assert record.action == "inference-node.change-cached-file-set-directory"
    assert record.outcome == "succeeded"
    assert record.actor_username == "___probe___-admin"
    assert record.inference_node_id == inference_node_id
    assert record.parameters == {
        "cached_file_set_directory": NEW_DIRECTORY,
        "previous_cached_file_set_directory": OLD_DIRECTORY,
    }


async def test_a_previous_directory_that_could_not_be_deleted_is_reported_with_its_reason(harness) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    install(broker, answer=success(f"remove {OLD_DIRECTORY}: device or resource busy"))

    response = await change(http_client, inference_node_id)

    assert response.status_code == 200, response.text
    assert response.json()["previous_directory_removal_error"] == (
        f"remove {OLD_DIRECTORY}: device or resource busy"
    )


@pytest.mark.parametrize(
    ("code", "node_reason", "expected_status", "must_contain"),
    [
        (
            NOT_EMPTY_CODE,
            "found qwen3-8b/ and llama-3.1-70b/",
            409,
            (
                f"still holds model weights in {OLD_DIRECTORY}",
                f"Servers → {NODE_NAME} → Work",
                "change the directory again",
                "qwen3-8b/ and llama-3.1-70b/",
            ),
        ),
        (
            DOWNLOADS_ACTIVE_CODE,
            "2 downloads are queued or running",
            409,
            ("Cancel the downloads", "wait for them to finish", "2 downloads are queued or running"),
        ),
        (
            TARGET_NOT_EMPTY_CODE,
            f"{NEW_DIRECTORY} holds 3 entries",
            422,
            ("not empty", "Choose a new or empty directory", "retry", "holds 3 entries"),
        ),
        (
            INVALID_CODE,
            "the path must not sit inside the current directory",
            422,
            ("Enter an absolute path", "retry", "must not sit inside the current directory"),
        ),
        (
            NOT_WRITABLE_CODE,
            (
                f"Could not change the model weights directory to {NEW_DIRECTORY}.\n"
                f"Cause: the inference node's account onprem-ai cannot create or write {NEW_DIRECTORY} "
                f"(mkdir {NEW_DIRECTORY}: permission denied).\n"
                f"Fix:\n  1. On the inference node, run: sudo mkdir -p {NEW_DIRECTORY}\n"
                "  2. Change the directory again."
            ),
            422,
            (
                "Cause: ",
                "permission denied",
                f"sudo mkdir -p {NEW_DIRECTORY}",
                "Change the directory again.",
            ),
        ),
    ],
)
async def test_each_expected_refusal_names_the_next_step_in_operator_language(
    harness, code: str, node_reason: str, expected_status: int, must_contain: tuple[str, ...]
) -> None:
    http_client, inference_node_id, broker, sessions = harness
    install(broker, answer=refusal(code, node_reason))

    response = await change(http_client, inference_node_id)

    assert response.status_code == expected_status, response.text
    body = response.json()
    detail = body["detail"]
    for fragment in must_contain:
        assert fragment in detail, f"{fragment!r} missing from: {detail}"
    # Every refusal a signed-in operator meets carries its report's id so it can be
    # opened (the error trace policy's default); the sentence itself names no report.
    assert uuid.UUID(body["error_report_id"])
    assert "error report" not in detail
    assert_operator_language(detail)
    (record,) = await audit_rows(sessions)
    assert record.outcome == "refused"
    assert code in (record.outcome_reason or "")


async def test_a_node_that_is_not_connected_here_is_told_to_connect_and_retry(harness) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    install(broker, accepts=False)

    response = await change(http_client, inference_node_id)

    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "not connected to the control plane" in detail
    assert "try again" in detail
    assert_operator_language(detail)
    assert broker.pending_count == 0


async def test_a_node_that_does_not_answer_in_time_is_told_to_check_and_retry(harness, monkeypatch) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    from control_plane.cached_file_set_directory import broker as broker_module

    monkeypatch.setattr(broker_module, "CHANGE_DEADLINE_SECONDS", 0.01)
    install(broker)

    response = await change(http_client, inference_node_id)

    # Expected: a 409 the operator resolves by checking and retrying, never a 5xx, which
    # this control plane answers as a defect.
    assert response.status_code == 409
    # A wait: the sentence names the next step, and the report it left is named beside it.
    assert uuid.UUID(response.json()["error_report_id"])
    detail = response.json()["detail"]
    assert "did not confirm" in detail
    assert f"Servers → {NODE_NAME} → Config" in detail
    assert "try again" in detail
    assert_operator_language(detail)
    assert broker.pending_count == 0


@pytest.mark.parametrize(
    ("answer", "hidden_detail"),
    [
        (refusal(NOT_PERSISTED_CODE, "sqlite: database is locked"), "database is locked"),
        (
            refusal(INSPECTION_FAILED_CODE, "read download records: disk I/O error"),
            "disk I/O error",
        ),
        (refusal("cached-file-set-directory-from-the-future", "a newer refusal"), "a newer refusal"),
        # A success that names no directory: an answer this control plane cannot read.
        (
            lambda request_id: pb.InferenceNodeMessage(
                change_cached_file_set_directory_result=pb.ChangeCachedFileSetDirectoryResult(
                    request_id=request_id
                )
            ),
            "neither an error nor the cached file set directory",
        ),
    ],
    ids=["not-persisted", "inspection-failed", "unknown-code", "unreadable-answer"],
)
async def test_an_unexpected_failure_generates_an_error_report_and_names_it(
    harness, answer: Answer, hidden_detail: str
) -> None:
    http_client, inference_node_id, broker, sessions = harness
    install(broker, answer=answer)

    response = await change(http_client, inference_node_id)
    await drain_seed_tasks()

    assert response.status_code == 500, response.text
    body = response.json()
    error_report_id = body["error_report_id"]
    assert uuid.UUID(error_report_id)
    detail = body["detail"]
    assert "defect" in detail
    assert "An error report has been generated; contact support with the error report id" in detail
    assert hidden_detail not in detail  # technical detail belongs in the report
    assert_operator_language(detail)
    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored is not None
    assert stored.operation == f"POST {CHANGE_PATH}"
    assert stored.involved_object_ids["inference_node_id"] == str(inference_node_id)
    (record,) = await audit_rows(sessions)
    assert hidden_detail in (record.outcome_reason or "")


async def test_an_empty_path_is_refused_before_anything_is_sent(harness) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    service = install(broker, answer=success())

    response = await change(http_client, inference_node_id, directory="   ")

    assert response.status_code == 422
    assert "Enter the absolute path" in response.json()["detail"]
    assert service.requests == []


async def test_a_relative_path_is_refused_before_anything_is_sent(harness) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    service = install(broker, answer=success())

    response = await change(http_client, inference_node_id, directory="model-weights")

    assert response.status_code == 422
    assert "not an absolute path" in response.json()["detail"]
    assert service.requests == []


async def test_an_unknown_inference_node_is_answered_before_anything_is_sent(harness) -> None:
    http_client, _inference_node_id, broker, _sessions = harness
    service = install(broker, answer=success())

    unknown = uuid.uuid4()
    response = await change(http_client, unknown)

    assert response.status_code == 404
    assert str(unknown) in response.json()["detail"]
    assert service.requests == []


async def test_only_an_administrator_may_change_the_directory(harness) -> None:
    http_client, inference_node_id, broker, _sessions = harness
    from control_plane.main import fastapi_app

    service = install(broker, answer=success())

    operator = account("___probe___-operator", Role.OPERATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = authenticated_as(operator)

    response = await change(http_client, inference_node_id)

    assert response.status_code == 403
    assert "inference-nodes:write" in response.json()["detail"]
    assert service.requests == []


def _permissions_asked(dependant) -> set[Permission]:
    """The permissions a route's dependency tree asks for, read off the dependencies."""
    asked: set[Permission] = set()
    for dependency in dependant.dependencies:
        required = getattr(dependency.call, "required_permission", None)
        if required is not None:
            asked.add(required)
        asked |= _permissions_asked(dependency)
    return asked


def test_the_route_asks_for_changing_inference_nodes() -> None:
    from control_plane.cached_file_set_directory.api import change_cached_file_set_directory
    from control_plane.cached_file_set_directory.api import router

    (route,) = [route for route in router.routes if getattr(route, "path", "") == CHANGE_PATH]
    assert _permissions_asked(route.dependant) == {Permission.INFERENCE_NODES_WRITE}  # type: ignore[attr-defined]
    assert route.endpoint is change_cached_file_set_directory  # type: ignore[attr-defined]


async def test_a_not_writable_refusal_passes_the_nodes_message_through_once(harness) -> None:
    """The node's message names the next step; the control plane adds no second one."""
    http_client, inference_node_id, broker, _sessions = harness
    message = (
        f"Could not prepare {NEW_DIRECTORY} as the model weights directory.\n"
        f"Cause: {NEW_DIRECTORY} is not empty; the inference node takes only a new directory, or an empty one\n"
        "Fix:\n  1. Empty the directory on the inference node, or choose a path that does not exist yet."
    )
    install(broker, answer=refusal(NOT_WRITABLE_CODE, message))

    response = await change(http_client, inference_node_id)

    assert response.status_code == 422, response.text
    assert response.json()["detail"] == message
    assert response.json()["detail"].count("Fix:") == 1


async def test_a_not_writable_answer_the_node_marks_as_a_defect_is_reported_as_one(harness) -> None:
    """The machine's directory preparation failed after it acted: no operator step fixes it."""
    http_client, inference_node_id, broker, _sessions = harness

    def answer(request_id: str) -> pb.InferenceNodeMessage:
        return pb.InferenceNodeMessage(
            change_cached_file_set_directory_result=pb.ChangeCachedFileSetDirectoryResult(
                request_id=request_id,
                cached_file_set_directory=OLD_DIRECTORY,
                error=pb.ErrorDetail(
                    code=NOT_WRITABLE_CODE,
                    message="could not record the SELinux label rule: policy store locked",
                    retryable=False,
                ),
            )
        )

    install(broker, answer=answer)

    response = await change(http_client, inference_node_id)

    assert response.status_code == 500, response.text
    body = response.json()
    assert "This is a defect" in body["detail"]
    assert uuid.UUID(body["error_report_id"])
