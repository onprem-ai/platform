"""Inspecting one container on an inference node: the broker and the HTTP contract.

The answer arrives on the management stream with no request/response framing, so the
broker correlates it by `request_id`. The node's answer is converted field for field,
with "not measured" kept as None; a node that could not inspect is a 502 carrying its
complete reason, a node not connected here a 409, and a node that never answers a 504.
"""

import json
import uuid
from collections.abc import AsyncIterator, Callable
from datetime import UTC, datetime
from pathlib import Path

import pytest
from google.protobuf.timestamp_pb2 import Timestamp
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.container_inspect.broker import ContainerInspectBroker
from control_plane.container_inspect.domain import (
    CONTAINER_NOT_FOUND_CODE,
    ContainerInspectRefused,
)
from control_plane.database import get_session
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports
from control_plane.inference_node_requests import (
    InferenceNodeDidNotAccept,
    InferenceNodeDidNotAnswer,
    UnsupportedInferenceNodeAnswer,
)
from control_plane.models import InferenceNodeRow
from control_plane.package_store import MemoryPackageStore
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.authenticated_override import authenticated_as
from tests.control_plane.accounts import account
from control_plane.permissions import Role

INSPECT_PATH = "/api/v1/inference-nodes/containers/inspect"
NODE_NAME = "___probe___-gpu-1"
REPLICA_ID = "___probe___-replica-1"
OBSERVED_AT = datetime(2026, 1, 2, 3, 4, 5, tzinfo=UTC)
INSPECT_JSON = json.dumps(
    {"Id": "___probe___-container", "Config": {"Env": ["HF_TOKEN=<redacted>", "PATH=<redacted>"]}}
)

Answer = Callable[[pb.ContainerInspectRequest], pb.InferenceNodeMessage]


def _observed_at() -> Timestamp:
    timestamp = Timestamp()
    timestamp.FromDatetime(OBSERVED_AT)
    return timestamp


def inspected(request: pb.ContainerInspectRequest) -> pb.InferenceNodeMessage:
    return pb.InferenceNodeMessage(
        container_inspect_result=pb.ContainerInspectResult(
            request_id=request.request_id,
            observed_at=_observed_at(),
            inspect_json=INSPECT_JSON,
            process_titles=["UID", "PID", "CMD"],
            processes=[pb.ContainerProcessRow(values=["root", "4242", "python3 -m vllm"])],
            mounts=[
                pb.ContainerMount(
                    source="/srv/weights/model",
                    destination="/models",
                    read_only=True,
                    type="bind",
                    filesystem_device="/dev/nvme1n1",
                    filesystem_mount_point="/srv",
                    filesystem_total_bytes=4_000_000_000_000,
                    filesystem_available_bytes=1_500_000_000_000,
                ),
                pb.ContainerMount(
                    source="/var/lib/docker/volumes/cache/_data",
                    destination="/cache",
                    read_only=False,
                    type="volume",
                    filesystem_device="/dev/sda1",
                    filesystem_mount_point="/",
                    filesystem_error="could not measure the filesystem / holding it: permission denied",
                ),
            ],
        )
    )


def refusal(code: str, message: str) -> Answer:
    def answer(request: pb.ContainerInspectRequest) -> pb.InferenceNodeMessage:
        return pb.InferenceNodeMessage(
            container_inspect_result=pb.ContainerInspectResult(
                request_id=request.request_id,
                observed_at=_observed_at(),
                error=pb.ErrorDetail(code=code, message=message),
            )
        )

    return answer


class FakeManagementService:
    """Stands in for the management service; answers from inside the send, as the
    inbound loop delivers an answer relative to the request that prompted it."""

    def __init__(self, broker: ContainerInspectBroker, *, answer: Answer | None, accepts: bool) -> None:
        self._broker = broker
        self._answer = answer
        self._accepts = accepts
        self.requests: list[pb.ContainerInspectRequest] = []

    def send_container_inspect_request(
        self,
        inference_node_id: uuid.UUID,
        container_inspect_request: pb.ContainerInspectRequest,
    ) -> bool:
        del inference_node_id
        if not self._accepts:
            return False
        self.requests.append(container_inspect_request)
        if self._answer is not None:
            self._broker.resolve(self._answer(container_inspect_request))
        return True


# --- the broker ---------------------------------------------------------------------


async def test_an_answer_is_converted_field_for_field() -> None:
    broker = ContainerInspectBroker()
    sender = FakeManagementService(broker, answer=inspected, accepts=True)

    view = await broker.inspect(
        sender, uuid.uuid4(), inference_service_replica_id=REPLICA_ID, container_name="engine"
    )

    (sent,) = sender.requests
    assert sent.request_id
    assert sent.inference_service_replica_id == REPLICA_ID
    assert sent.container_name == "engine"
    assert view.observed_at == OBSERVED_AT
    assert view.inspect_json == INSPECT_JSON
    assert view.process_titles == ["UID", "PID", "CMD"]
    assert view.processes == [["root", "4242", "python3 -m vllm"]]
    measured, unmeasured = view.mounts
    assert measured.filesystem_total_bytes == 4_000_000_000_000
    assert measured.filesystem_available_bytes == 1_500_000_000_000
    assert measured.read_only is True
    # Not measured is None, never zero, and the reason survives.
    assert unmeasured.filesystem_total_bytes is None
    assert unmeasured.filesystem_available_bytes is None
    assert "permission denied" in unmeasured.filesystem_error
    assert broker.pending_count == 0


async def test_a_refusal_carries_the_code_and_the_reason() -> None:
    broker = ContainerInspectBroker()
    sender = FakeManagementService(
        broker, answer=refusal(CONTAINER_NOT_FOUND_CODE, "no container engine"), accepts=True
    )

    with pytest.raises(ContainerInspectRefused) as raised:
        await broker.inspect(
            sender, uuid.uuid4(), inference_service_replica_id=REPLICA_ID, container_name="engine"
        )

    assert raised.value.code == CONTAINER_NOT_FOUND_CODE
    assert raised.value.detail == "no container engine"
    assert broker.pending_count == 0


async def test_an_answer_without_its_observation_time_is_unsupported() -> None:
    broker = ContainerInspectBroker()

    def without_observed_at(request: pb.ContainerInspectRequest) -> pb.InferenceNodeMessage:
        return pb.InferenceNodeMessage(
            container_inspect_result=pb.ContainerInspectResult(request_id=request.request_id)
        )

    with pytest.raises(UnsupportedInferenceNodeAnswer):
        await broker.inspect(
            FakeManagementService(broker, answer=without_observed_at, accepts=True),
            uuid.uuid4(),
            inference_service_replica_id=REPLICA_ID,
            container_name="engine",
        )


async def test_a_node_held_elsewhere_is_not_accepted_and_leaves_nothing_behind() -> None:
    broker = ContainerInspectBroker()
    with pytest.raises(InferenceNodeDidNotAccept):
        await broker.inspect(
            FakeManagementService(broker, answer=None, accepts=False),
            uuid.uuid4(),
            inference_service_replica_id=REPLICA_ID,
            container_name="engine",
        )
    assert broker.pending_count == 0


async def test_a_node_that_never_answers_times_out_and_leaves_nothing_behind() -> None:
    broker = ContainerInspectBroker()
    with pytest.raises(InferenceNodeDidNotAnswer) as raised:
        await broker.inspect(
            FakeManagementService(broker, answer=None, accepts=True),
            uuid.uuid4(),
            inference_service_replica_id=REPLICA_ID,
            container_name="engine",
            deadline_seconds=0.01,
        )
    assert "did not answer the inspection" in str(raised.value)
    assert broker.pending_count == 0


def test_an_unrelated_payload_is_not_mistaken_for_an_answer() -> None:
    broker = ContainerInspectBroker()
    unrelated = pb.InferenceNodeMessage(
        restart_lifecycle_manager_result=pb.RestartLifecycleManagerResult(request_id="r")
    )
    assert broker.resolve(unrelated) is False


# --- the route ----------------------------------------------------------------------


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[tuple]:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "container-inspect.sqlite")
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

    viewer = account("___probe___-viewer", Role.OPERATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = authenticated_as(viewer)
    fastapi_app.dependency_overrides[get_session] = override_get_session

    broker = ContainerInspectBroker()
    fastapi_app.state.container_inspect_broker = broker
    fastapi_app.state.inference_management_service = None

    async with AsyncClient(
        # The 5xx handler answers and then re-raises for uvicorn's log; read the answer.
        transport=ASGITransport(app=fastapi_app, raise_app_exceptions=False),
        base_url="http://test",
    ) as http_client:
        yield http_client, inference_node_id, broker

    fastapi_app.dependency_overrides.clear()
    del fastapi_app.state.container_inspect_broker
    del fastapi_app.state.inference_management_service
    configure_error_reports()
    await broker.aclose()
    await engine.dispose()


async def _no_collection(error_report_id: str) -> None:
    del error_report_id


def install(
    broker: ContainerInspectBroker, *, answer: Answer | None = None, accepts: bool = True
) -> FakeManagementService:
    from control_plane.main import fastapi_app

    service = FakeManagementService(broker, answer=answer, accepts=accepts)
    fastapi_app.state.inference_management_service = service
    return service


async def inspect(http_client: AsyncClient, inference_node_id: uuid.UUID, container_name: str = "engine"):
    return await http_client.post(
        INSPECT_PATH,
        json={
            "inference_node_id": str(inference_node_id),
            "inference_service_replica_id": REPLICA_ID,
            "container_name": container_name,
        },
    )


async def test_an_answer_reaches_the_operator(harness) -> None:
    http_client, inference_node_id, broker = harness
    service = install(broker, answer=inspected)

    response = await inspect(http_client, inference_node_id)

    assert response.status_code == 200, response.text
    body = response.json()
    assert body["inspect_json"] == INSPECT_JSON
    assert body["process_titles"] == ["UID", "PID", "CMD"]
    assert body["processes"] == [["root", "4242", "python3 -m vllm"]]
    assert body["mounts"][0] == {
        "source": "/srv/weights/model",
        "destination": "/models",
        "read_only": True,
        "type": "bind",
        "filesystem_device": "/dev/nvme1n1",
        "filesystem_mount_point": "/srv",
        "filesystem_total_bytes": 4_000_000_000_000,
        "filesystem_available_bytes": 1_500_000_000_000,
        "filesystem_error": "",
    }
    assert body["mounts"][1]["filesystem_total_bytes"] is None
    assert datetime.fromisoformat(body["observed_at"]) == OBSERVED_AT
    (sent,) = service.requests
    assert sent.inference_service_replica_id == REPLICA_ID
    assert sent.container_name == "engine"


async def test_a_node_that_could_not_inspect_is_a_502_with_its_complete_reason(harness) -> None:
    http_client, inference_node_id, broker = harness
    reason = (
        'This inference node runs no container "sidecar" for replica ___probe___-replica-1 right '
        "now, so nothing was inspected."
    )
    install(broker, answer=refusal(CONTAINER_NOT_FOUND_CODE, reason))

    response = await inspect(http_client, inference_node_id, container_name="sidecar")

    assert response.status_code == 502, response.text
    body = response.json()
    assert reason in body["detail"]
    assert CONTAINER_NOT_FOUND_CODE in body["detail"]
    assert NODE_NAME in body["detail"]
    # A 5xx names the error report written for it.
    assert uuid.UUID(body["error_report_id"])


async def test_a_node_that_is_not_connected_here_is_a_409_naming_the_next_step(harness) -> None:
    http_client, inference_node_id, broker = harness
    install(broker, accepts=False)

    response = await inspect(http_client, inference_node_id)

    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "not connected to the control plane" in detail
    assert "Servers" in detail
    assert "management stream" not in detail
    assert broker.pending_count == 0


async def test_a_node_that_does_not_answer_in_time_is_a_504(harness, monkeypatch) -> None:
    http_client, inference_node_id, broker = harness
    from control_plane.container_inspect import broker as broker_module

    monkeypatch.setattr(broker_module, "INSPECT_DEADLINE_SECONDS", 0.01)
    install(broker)

    response = await inspect(http_client, inference_node_id)

    assert response.status_code == 504
    detail = response.json()["detail"]
    assert "did not answer the inspection of container engine in time" in detail
    assert "management stream" not in detail
    assert broker.pending_count == 0


async def test_an_unknown_inference_node_is_a_404_and_nothing_is_sent(harness) -> None:
    http_client, _inference_node_id, broker = harness
    service = install(broker, answer=inspected)

    response = await inspect(http_client, uuid.uuid4())

    assert response.status_code == 404
    assert service.requests == []
