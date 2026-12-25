"""The HTTP contract for looking at, and stopping, what holds an inference node's GPUs.

These tests pin the answers an operator sees when a command cannot run. Each failure has a
different cause and a different next action -- a node whose stream is held by another
backend instance, an id that was never theirs, a node that refused, a node that never
replied -- and a control plane that collapsed them into one status code would send an
operator looking in the wrong place.
"""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

import pytest
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.compute_device_processes.broker import ComputeDeviceProcessBroker
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.models import InferenceNodeRow
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.sqlite_test_engine import connections_in_use, create_sqlite_sessions
from tests.control_plane.authenticated_override import authenticated_as
from tests.control_plane.accounts import account
from control_plane.permissions import Role

INSPECT_PATH = "/api/v1/inference-nodes/compute-devices/inspect-processes"
TERMINATE_PATH = "/api/v1/inference-nodes/compute-devices/terminate-process"


class FakeManagementService:
    """Stands in for the management stream: records what was asked, and may answer it.

    An answer is delivered from inside the send call on the running loop, which is how the
    real inbound loop delivers one relative to the request that prompted it.
    """

    def __init__(
        self,
        broker: ComputeDeviceProcessBroker,
        *,
        answer: Any = None,
        accepts: bool = True,
    ) -> None:
        self._broker = broker
        self._answer = answer
        self._accepts = accepts
        self.inspection_requests: list[pb.ComputeDeviceProcessRequest] = []
        self.termination_requests: list[pb.TerminateComputeDeviceProcessRequest] = []

    def send_compute_device_process_request(
        self,
        inference_node_id: uuid.UUID,
        compute_device_process_request: pb.ComputeDeviceProcessRequest,
    ) -> bool:
        del inference_node_id
        if not self._accepts:
            return False
        self.inspection_requests.append(compute_device_process_request)
        if self._answer is not None:
            self._broker.resolve(self._answer(compute_device_process_request.request_id))
        return True

    def send_terminate_compute_device_process_request(
        self,
        inference_node_id: uuid.UUID,
        terminate_compute_device_process_request: pb.TerminateComputeDeviceProcessRequest,
    ) -> bool:
        del inference_node_id
        if not self._accepts:
            return False
        self.termination_requests.append(terminate_compute_device_process_request)
        if self._answer is not None:
            self._broker.resolve(self._answer(terminate_compute_device_process_request.request_id))
        return True


def observation_answer(request_id: str) -> pb.InferenceNodeMessage:
    message = pb.InferenceNodeMessage()
    result = message.compute_device_process_result
    result.request_id = request_id
    result.observed_at.GetCurrentTime()
    process = result.processes.add()
    process.compute_device_id = "GPU-a"
    process.attribution = pb.DEVICE_PROCESS_ATTRIBUTION_COMPUTE
    process.process_id = 2223120
    process.used_device_memory_bytes = 95_573_772_288
    process.effective_uid = 0
    process.effective_user_name = "root"
    process.command_line = "VLLM::EngineCore"
    process.container_id = "600f20aee466"
    process.container_name = "cool_williams"
    process.started_at.GetCurrentTime()
    process.ownership = pb.COMPUTE_DEVICE_PROCESS_OWNERSHIP_OTHER_NODE
    process.ownership_evidence = (
        "container label ai.onprem.inference-node-id names a different inference node"
    )
    process.termination_blocker = "this inference node does not manage that container"
    process.force_overridable = True
    result.source_notes.append("nvidia-smi reports compute contexts only")
    result.evidence_sources.append("state database /var/lib/onprem-ai/inference-node.sqlite")
    return message


def observation_without_measurements(request_id: str) -> pb.InferenceNodeMessage:
    message = pb.InferenceNodeMessage()
    result = message.compute_device_process_result
    result.request_id = request_id
    result.observed_at.GetCurrentTime()
    process = result.processes.add()
    process.compute_device_id = "GPU-a"
    process.process_id = 7
    process.used_device_memory_bytes = 0
    process.ownership = pb.COMPUTE_DEVICE_PROCESS_OWNERSHIP_OTHER_USER
    process.ownership_evidence = "uid 0 differs from this service account's uid 1000"
    return message


def termination_answer(request_id: str) -> pb.InferenceNodeMessage:
    message = pb.InferenceNodeMessage()
    result = message.terminate_compute_device_process_result
    result.request_id = request_id
    result.process_id = 2223120
    result.outcome = pb.TERMINATION_OUTCOME_TERMINATED
    result.mechanism = pb.TERMINATION_MECHANISM_CONTAINER
    result.signals_sent.append("container stop (SIGTERM, then SIGKILL by the runtime)")
    result.message = "container 600f20aee466 was stopped and pid 2223120 exited 1.0s later"
    result.waited_seconds = 1.0
    device_after = result.device_after
    device_after.observed_at.GetCurrentTime()
    remaining = device_after.processes.add()
    remaining.compute_device_id = "GPU-a"
    remaining.process_id = 999
    remaining.ownership = pb.COMPUTE_DEVICE_PROCESS_OWNERSHIP_UNTRACKED_BY_THIS_NODE
    remaining.ownership_evidence = "uid matches this service account, nothing in local state"
    return message


def observation_failure_answer(request_id: str) -> pb.InferenceNodeMessage:
    message = pb.InferenceNodeMessage()
    result = message.compute_device_process_result
    result.request_id = request_id
    result.error.code = "compute-device-process-observation-failed"
    result.error.message = "NVML init failed (OSError): /dev/nvidiactl not found"
    result.error.retryable = True
    return message


def unnameable_outcome_answer(request_id: str) -> pb.InferenceNodeMessage:
    message = pb.InferenceNodeMessage()
    result = message.terminate_compute_device_process_result
    result.request_id = request_id
    result.process_id = 5
    result.outcome = pb.TERMINATION_OUTCOME_UNSPECIFIED
    result.mechanism = pb.TERMINATION_MECHANISM_UNSPECIFIED
    result.message = "a newer lifecycle manager reported something this control plane cannot name"
    return message


@pytest.fixture
async def database(tmp_path: Path) -> AsyncIterator[tuple]:
    engine, sessions = await create_sqlite_sessions(tmp_path / "compute-device-processes.sqlite")
    yield engine, sessions
    await engine.dispose()


@pytest.fixture
async def harness(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, database: tuple
) -> AsyncIterator[tuple]:
    """A live app with a real row for one inference node, and no inference node attached.

    The management service on ``app.state`` is left replaceable per test, because which
    half of the command path is missing changes the answer an operator is given.
    """
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    _, sessions = database
    inference_node_id = uuid.uuid4()
    now = datetime.now(UTC)
    async with sessions() as database_session:
        database_session.add(
            InferenceNodeRow(
                inference_node_id=inference_node_id,
                hostname="gpu-1",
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

    administrator = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = authenticated_as(administrator)

    broker = ComputeDeviceProcessBroker()
    fastapi_app.state.compute_device_process_broker = broker
    fastapi_app.state.inference_management_service = None
    fastapi_app.dependency_overrides[get_session] = override_get_session

    async with AsyncClient(
        transport=ASGITransport(app=fastapi_app), base_url="http://test"
    ) as http_client:
        yield http_client, inference_node_id, broker

    fastapi_app.dependency_overrides.clear()
    del fastapi_app.state.compute_device_process_broker
    del fastapi_app.state.inference_management_service
    await broker.aclose()


def install_service(
    broker: ComputeDeviceProcessBroker, *, answer: Any = None, accepts: bool = True
) -> FakeManagementService:
    from control_plane.main import fastapi_app

    service = FakeManagementService(broker, answer=answer, accepts=accepts)
    fastapi_app.state.inference_management_service = service
    return service


async def test_an_observation_reaches_the_operator_with_its_evidence(harness) -> None:
    """The evidence sentence and the boundaries of the sample survive the trip: they are
    what an operator decides with, and a UI left with a verdict and no reasoning behind it
    would ask them to trust a classification they cannot check."""
    http_client, inference_node_id, broker = harness
    install_service(broker, answer=observation_answer)

    response = await http_client.post(INSPECT_PATH, json={"inference_node_id": str(inference_node_id)})

    assert response.status_code == 200, response.text
    body = response.json()
    (process,) = body["processes"]
    assert process["process_id"] == 2223120
    assert process["used_device_memory_bytes"] == 95_573_772_288
    assert process["ownership"] == "other_node"
    assert process["ownership_evidence"].startswith("container label ai.onprem.inference-node-id")
    assert process["termination_blocker"] == "this inference node does not manage that container"
    assert process["force_overridable"] is True
    assert body["source_notes"] == ["nvidia-smi reports compute contexts only"]
    assert body["evidence_sources"][0].startswith("state database ")
    assert broker.pending_count == 0


async def test_no_database_transaction_is_open_while_the_node_answers(harness, database) -> None:
    http_client, inference_node_id, broker = harness
    engine, _ = database
    in_use: list[int] = []

    def observed(answer):
        def answer_of(request_id: str) -> pb.InferenceNodeMessage:
            in_use.append(connections_in_use(engine))
            return answer(request_id)

        return answer_of

    install_service(broker, answer=observed(observation_answer))
    inspected = await http_client.post(
        INSPECT_PATH, json={"inference_node_id": str(inference_node_id)}
    )
    install_service(broker, answer=observed(termination_answer))
    terminated = await http_client.post(
        TERMINATE_PATH,
        json={
            "inference_node_id": str(inference_node_id),
            "process_id": 2223120,
            "reason": "___probe___",
        },
    )

    assert (inspected.status_code, terminated.status_code) == (200, 200)
    assert in_use == [0, 0]


async def test_a_measurement_the_driver_would_not_make_stays_absent(harness) -> None:
    """`null` means the node could not tell; `0` means it measured nothing. An operator
    reading a null as "holds no memory" would believe a GPU had been freed when nothing
    was ever measured on it."""
    http_client, inference_node_id, broker = harness
    install_service(broker, answer=observation_without_measurements)

    response = await http_client.post(INSPECT_PATH, json={"inference_node_id": str(inference_node_id)})

    (process,) = response.json()["processes"]
    assert process["used_device_memory_bytes"] == 0
    assert process["effective_uid"] is None
    assert process["started_at"] is None


async def test_a_stop_reports_the_mechanism_and_what_is_left_on_the_device(harness) -> None:
    http_client, inference_node_id, broker = harness
    service = install_service(broker, answer=termination_answer)

    response = await http_client.post(
        TERMINATE_PATH,
        json={
            "inference_node_id": str(inference_node_id),
            "process_id": 2223120,
            "reason": "leftover from the pre-rebuild node identity",
            "term_grace_seconds": 12.5,
        },
    )

    assert response.status_code == 200, response.text
    body = response.json()
    assert body["outcome"] == "terminated"
    assert body["mechanism"] == "container"
    assert body["waited_seconds"] == 1.0
    assert [item["process_id"] for item in body["device_after"]["processes"]] == [999]
    (sent,) = service.termination_requests
    assert sent.term_grace.ToTimedelta().total_seconds() == 12.5
    # Unset means "use the node's own defaults", which is different from asking for zero.
    assert not sent.HasField("kill_grace")
    assert sent.reason == "leftover from the pre-rebuild node identity"
    assert broker.pending_count == 0


async def test_an_unknown_inference_node_is_answered_before_anything_is_asked(harness) -> None:
    """A mistyped id must not look like an offline node. The next action is to re-read the
    id, not to go and start a machine that is running fine."""
    http_client, _node_id, broker = harness
    service = install_service(broker, answer=observation_answer)

    response = await http_client.post(
        INSPECT_PATH, json={"inference_node_id": "5f0c1e0a-0000-4000-8000-000000000000"}
    )

    assert response.status_code == 404
    assert "No inference node with id" in response.json()["detail"]
    assert service.inspection_requests == []
    assert broker.pending_count == 0


async def test_a_malformed_inference_node_id_names_the_value_that_was_wrong(harness) -> None:
    http_client, _node_id, broker = harness
    install_service(broker)

    response = await http_client.post(INSPECT_PATH, json={"inference_node_id": "gpu-1"})

    assert response.status_code == 422
    assert "'gpu-1'" in response.json()["detail"]
    assert broker.pending_count == 0


async def test_a_node_not_connected_here_is_a_wait_in_operator_words(harness) -> None:
    """The node holds no connection to this control-plane backend instance: the operator
    is told it is not connected and where to check, in the words every request/answer
    command uses (``answer_refusal_of``), never the engineering name of the connection."""
    http_client, inference_node_id, broker = harness
    install_service(broker, accepts=False)

    response = await http_client.post(INSPECT_PATH, json={"inference_node_id": str(inference_node_id)})

    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "Inference node gpu-1 is not connected to the control plane" in detail
    assert "Servers" in detail
    assert "management stream" not in detail
    assert broker.pending_count == 0


async def test_a_refusal_from_the_node_arrives_as_its_own_code_and_full_reason(harness) -> None:
    """The node's code and its sentence survive into what the operator is handed.

    The status is 500 because every server-side failure in this control plane becomes an
    error report; what is being pinned is that the node's reason -- not a generic
    "observation failed" -- is in the body. An operator told only that the call failed has
    nothing to act on, while "/dev/nvidiactl not found" says to load the driver.
    """
    http_client, inference_node_id, broker = harness
    install_service(broker, answer=observation_failure_answer)

    response = await http_client.post(INSPECT_PATH, json={"inference_node_id": str(inference_node_id)})

    assert response.status_code == 502  # the node refused: its own status stands
    body = response.json()
    assert body["error_report_id"]
    detail = body["detail"]
    assert "compute-device-process-observation-failed" in detail
    assert "/dev/nvidiactl not found" in detail


async def test_an_answer_this_control_plane_cannot_name_is_reported_as_a_version_mismatch(
    harness,
) -> None:
    """A newer lifecycle manager reporting an outcome this control plane cannot name must
    not be displayed as "nothing happened"; the control plane is the outdated side."""
    http_client, inference_node_id, broker = harness
    install_service(broker, answer=unnameable_outcome_answer)

    response = await http_client.post(
        TERMINATE_PATH,
        json={"inference_node_id": str(inference_node_id), "process_id": 5, "reason": "clear the GPU"},
    )

    assert response.status_code == 502  # a version mismatch: its own status stands
    detail = response.json()["detail"]
    assert "cannot read the answer" in detail
    assert "newer than the control plane" in detail


async def test_an_answer_that_never_arrives_says_so_with_the_deadline(harness, monkeypatch) -> None:
    """A node that went away mid-request leaves the operator with a deadline and the three
    things it could mean, not a spinner."""
    http_client, inference_node_id, broker = harness
    from control_plane.compute_device_processes import broker as broker_module

    monkeypatch.setattr(broker_module, "INSPECT_DEADLINE_SECONDS", 0.05)
    install_service(broker)

    response = await http_client.post(INSPECT_PATH, json={"inference_node_id": str(inference_node_id)})

    assert response.status_code == 504  # the deadline passed: its own status stands
    detail = response.json()["detail"]
    assert "did not answer the inspection of the processes holding its GPUs in time" in detail
    assert "too old to answer" in detail
    assert "management stream" not in detail
    assert broker.pending_count == 0


async def test_a_stop_without_a_reason_is_never_sent(harness) -> None:
    """The reason is the only durable record of who asked for a running workload to be
    stopped, so a request without one is refused at the boundary."""
    http_client, inference_node_id, broker = harness
    service = install_service(broker, answer=termination_answer)

    response = await http_client.post(
        TERMINATE_PATH, json={"inference_node_id": str(inference_node_id), "process_id": 5}
    )

    assert response.status_code == 422
    assert service.termination_requests == []


async def test_a_stop_needs_an_administrator_and_a_look_does_not(harness) -> None:
    """Reading who holds a GPU is diagnosis, which any signed-in operator may do. Stopping
    a running workload is hardware-level control."""
    http_client, inference_node_id, broker = harness
    from control_plane.main import fastapi_app

    install_service(broker, answer=observation_answer)
    observer = account("operator", Role.OPERATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = authenticated_as(observer)

    blocked = await http_client.post(
        TERMINATE_PATH,
        json={"inference_node_id": str(inference_node_id), "process_id": 5, "reason": "free the GPU"},
    )
    allowed = await http_client.post(INSPECT_PATH, json={"inference_node_id": str(inference_node_id)})

    assert blocked.status_code == 403, blocked.text
    assert allowed.status_code == 200, allowed.text


async def test_a_control_plane_not_yet_serving_node_connections_says_to_retry(
    harness, caplog
) -> None:
    """A 500 about a missing app.state attribute tells an operator nothing. The operator is
    told the control plane is still starting and to retry; the log line names which half
    of the command path is missing."""
    http_client, inference_node_id, _broker = harness

    response = await http_client.post(INSPECT_PATH, json={"inference_node_id": str(inference_node_id)})

    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "still starting" in detail
    assert "Fix: try again in a moment." in detail
    assert "inference management service present: False" in caplog.text


class TestTheBrokerFences:
    def test_an_answer_of_the_wrong_kind_never_resolves_the_request(self) -> None:
        """A reply is matched by (request_id, kind), never the id alone: a
        node answering an inspect request with a terminate payload must not
        resolve the inspect future with a stop's answer."""
        import asyncio
        import uuid as uuid_module

        from control_plane.compute_device_processes.broker import ComputeDeviceProcessBroker
        from onprem_ai.platform.v1 import inference_management_pb2 as pb

        import asyncio

        broker = ComputeDeviceProcessBroker()
        wrong_kind = pb.InferenceNodeMessage(
            terminate_compute_device_process_result=pb.TerminateComputeDeviceProcessResult(
                request_id="req-1", process_id=1, outcome=1, mechanism=1
            )
        )
        right_kind = pb.InferenceNodeMessage(
            compute_device_process_result=pb.ComputeDeviceProcessResult(
                request_id="req-1"
            )
        )

        async def run() -> None:
            future = broker._open("req-1", "compute_device_process_result")
            assert broker.resolve(wrong_kind) is False
            assert not future.done()
            # And the right kind still answers it.
            assert broker.resolve(right_kind) is True
            assert future.done()

        asyncio.run(run())

    def test_a_sender_that_raises_leaves_no_future_behind(self) -> None:
        """A send that raises is abandoned before the defect propagates: no
        pending future outlives its own request."""
        import asyncio
        import uuid as uuid_module

        from control_plane.compute_device_processes.broker import ComputeDeviceProcessBroker

        broker = ComputeDeviceProcessBroker()

        class ExplodingSender:
            def send_compute_device_process_request(self, *_args, **_kwargs) -> bool:
                raise RuntimeError("the stream died under the send")

        async def run() -> None:
            await broker.inspect(
                ExplodingSender(),
                uuid_module.uuid4(),
            )

        with pytest.raises(RuntimeError, match="the stream died under the send"):
            asyncio.run(run())
        assert broker.pending_count == 0

    def test_a_grace_never_outlives_the_deadline(self) -> None:
        from control_plane.compute_device_processes.broker import _clamped_grace

        assert _clamped_grace(None, 30.0) is None
        assert _clamped_grace(10.0, 30.0) == 10.0
        assert _clamped_grace(600.0, 30.0) == 30.0
