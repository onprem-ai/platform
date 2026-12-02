"""The periodic snapshot pull and the liveness series: the freshness
prerequisite and the node-lost alert's data, both pinned by behavior."""

import uuid
from datetime import UTC, datetime
from unittest.mock import patch

import pytest

import control_plane.node_liveness_series as node_liveness_module
from control_plane.inference_nodes import InferenceNodeResponse
from control_plane.software_updates.connection_status import (
    plain_operator_connection_status,
)
from control_plane.management import SnapshotRequestRunner
from control_plane.models import InferenceNodeRow
from control_plane.node_liveness_series import (
    GATEWAY_CONNECTION_SERIES,
    GPU_HEALTH_MONITORING_SERIES,
    REPLICA_GPU_VRAM_ALLOCATED_SERIES,
    REPLICA_REPORT_AGE_SERIES,
    REPLICA_ROUTABLE_SERIES,
    REPLICA_RUNNING_SERIES,
    SERIES,
    ReplicaState,
    NodeLivenessSeriesRunner,
    liveness_payload,
)

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    inference_node_row,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


class RecordingService:
    """The management service's send seam, recording what it was asked."""

    def __init__(self, *inference_node_ids: uuid.UUID) -> None:
        self._connected = list(inference_node_ids)
        self.requests: list[tuple[uuid.UUID, pb.SnapshotRequest]] = []

    def connected_inference_node_ids(self) -> list[uuid.UUID]:
        return list(self._connected)

    def send_snapshot_request(self, inference_node_id: uuid.UUID, reason: str) -> bool:
        request = pb.SnapshotRequest(request_id=str(uuid.uuid4()), reason=reason)
        self.requests.append((inference_node_id, request))
        return True


@pytest.mark.asyncio
async def test_one_cycle_asks_every_connected_node_for_a_snapshot() -> None:
    first, second = uuid.uuid4(), uuid.uuid4()
    service = RecordingService(first, second)

    await SnapshotRequestRunner(service)._cycle_once()

    assert [node for node, _request in service.requests] == [first, second]
    for _node, request in service.requests:
        assert request.request_id != ""
        assert request.reason == "periodic report freshness"


class RecordingClient:
    """The HTTP client seam: one post per cycle, recorded whole."""

    def __init__(self) -> None:
        self.posts: list[tuple[str, bytes]] = []

    async def post(self, url: str, *, content: bytes) -> object:
        self.posts.append((url, content))

        class Response:
            status_code = 204

        return Response()


class _ClientContext:
    """``async with httpx.AsyncClient()`` over a fixed recorder."""

    def __init__(self, client: RecordingClient) -> None:
        self._client = client

    async def __aenter__(self) -> RecordingClient:
        return self._client

    async def __aexit__(self, *_args: object) -> None:
        return None


@pytest.mark.asyncio
async def test_the_liveness_cycle_writes_one_sample_per_registered_node(
    tmp_path,
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "liveness.sqlite")
    connected_id = uuid.uuid4()
    lost_id = uuid.uuid4()
    await add_connected_inference_node(sessions, connected_id)
    async with sessions() as session:
        session.add(inference_node_row(lost_id))  # a row with no session: lost
        await session.commit()

    runner = NodeLivenessSeriesRunner(sessions)
    client = RecordingClient()
    with (
        patch.object(
            node_liveness_module.settings,
            "victoria_metrics_import_url",
            "http://metrics/import",
        ),
        patch.object(
            node_liveness_module.httpx,
            "AsyncClient",
            # The runner builds its client through internal_service_http_client,
            # which passes the options it owns (trust_env=False above all); the
            # double takes them and hands out the recorder.
            lambda **_options: _ClientContext(client),
        ),
    ):
        await runner._cycle_once()

    assert len(client.posts) == 1
    url, payload = client.posts[0]
    assert url == "http://metrics/import"
    values = _series_values(payload.decode())
    assert values[str(connected_id)] == 1
    assert values[str(lost_id)] == 0
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_liveness_cycle_pushes_nothing_without_a_metrics_store(
    tmp_path,
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "no-metrics.sqlite")
    runner = NodeLivenessSeriesRunner(sessions)
    with patch.object(node_liveness_module.settings, "victoria_metrics_import_url", None):
        # No import URL: the cycle is a no-op, never an error.
        await runner._cycle_once()
    await engine.dispose()


def _series_values(text: str) -> dict[str, int]:
    """The payload's node id to value map, one line per sample."""
    values: dict[str, int] = {}
    for line in text.strip().split("\n"):
        if not line.startswith(SERIES + "{"):
            continue
        labels, value, _timestamp = line.rsplit(" ", 2)
        assert labels.split("=")[0].endswith("inference_node_id")
        node_id = labels.split('"')[1]
        values[node_id] = int(value)
    return values


def _node_response(
    display_name: str,
    connection_status: str,
    gateway_phase: str | None = None,
    gpu_health_monitoring_state: str | None = None,
) -> InferenceNodeResponse:
    return InferenceNodeResponse(
        inference_node_id=uuid.uuid4(),
        display_name=display_name,
        nickname=None,
        hostname=display_name,
        lifecycle_manager_version="1",
        execution_class="c",
        supported_deployment_plan_format_versions=[],
        container_runtime="d",
        container_runtime_version="1",
        administrative_state="active",
        administrative_state_changed_at=datetime.now(UTC),
        connection_status=connection_status,
        operator_connection_status=plain_operator_connection_status(
            display_name, connection_status
        ),
        scheduling_eligible=True,
        active_control_plane_node_id=None,
        active_cp_backend_instance_id=None,
        active_inference_node_session_id=None,
        session_lease_expires_at=None,
        last_contact_at=None,
        latest_snapshot_at=None,
        observed_state_revision=0,
        applied_desired_state_revision=0,
        hardware_inventory=None,
        data_directories=None,
        victoria_metrics_connection=None,
        inference_gateway_connection=(
            None if gateway_phase is None else {"kind": "k", "phase": gateway_phase}
        ),
        management_connection=None,
        desired_state_error=None,
        gpu_health_monitoring_state=gpu_health_monitoring_state,
    )


def test_the_payload_escapes_labels_and_stamps_the_read_moment() -> None:
    node = _node_response('gpu-"quoted"\\name', "connected")
    at = datetime(2026, 9, 20, 12, tzinfo=UTC)

    payload = liveness_payload([node], at)

    text = payload.decode()
    # The display name's quotes and backslash are escaped; the value and the
    # read moment's timestamp trail the series.
    assert 'display_name="gpu-\\"quoted\\"\\\\name"' in text
    (line,) = [line for line in text.strip().split("\n") if line.startswith(SERIES + "{")]
    _labels, value, timestamp = line.rsplit(" ", 2)
    assert value == "1"
    assert timestamp == str(int(at.timestamp()))


def test_the_payload_carries_the_liveness_ladder() -> None:
    payload = liveness_payload(
        [
            _node_response("gpu-1", "connected"),
            _node_response("gpu-2", "disconnected"),
            _node_response("gpu-3", "lost"),
        ],
        datetime.now(UTC),
    )
    values = _series_values(payload.decode())
    assert sorted(values.values()) == [0, 0, 1]


def _lines_of(text: str, series: str) -> list[str]:
    return [line for line in text.strip().split("\n") if line.startswith(series + "{")]


def test_the_gpu_health_monitoring_state_is_written_for_a_heard_node_only() -> None:
    """1 while it runs, 0 while it should run and does not, and absent for a
    node that does not collect GPU health metrics by design -- the same absent
    vocabulary the node's own DCGM exposition families follow, so no rule can
    false-fire on a node without an NVIDIA GPU."""
    running = _node_response("gpu-run", "connected", gpu_health_monitoring_state="running")
    failed = _node_response("gpu-broke", "connected", gpu_health_monitoring_state="failed")
    not_applicable = _node_response(
        "gpu-none", "connected", gpu_health_monitoring_state="not_applicable"
    )
    unreported = _node_response("gpu-new", "connected")
    lost = _node_response("gpu-lost", "lost", gpu_health_monitoring_state="running")

    text = liveness_payload(
        [running, failed, not_applicable, unreported, lost], datetime.now(UTC)
    ).decode()

    lines = _lines_of(text, GPU_HEALTH_MONITORING_SERIES)
    by_node = {line.split('"')[1]: line.rsplit(" ", 2)[1] for line in lines}
    assert by_node == {
        str(running.inference_node_id): "1",
        str(failed.inference_node_id): "0",
    }


def test_the_gateway_connection_is_written_only_for_a_node_the_control_plane_hears() -> None:
    up = _node_response("gpu-up", "connected", "CONNECTION_PHASE_CONNECTED")
    down = _node_response("gpu-down", "connected", "CONNECTION_PHASE_FAILED")
    unreported = _node_response("gpu-new", "connected", None)
    lost = _node_response("gpu-lost", "lost", "CONNECTION_PHASE_CONNECTED")

    text = liveness_payload([up, down, unreported, lost], datetime.now(UTC)).decode()

    lines = _lines_of(text, GATEWAY_CONNECTION_SERIES)
    by_node = {line.split('"')[1]: line.rsplit(" ", 2)[1] for line in lines}
    assert by_node == {
        str(up.inference_node_id): "1",
        str(down.inference_node_id): "0",
        # No report yet is not connected: the alert's "for" window absorbs a fresh node.
        str(unreported.inference_node_id): "0",
    }


def test_replica_run_and_route_states_are_written_for_a_heard_node_only() -> None:
    heard = _node_response("gpu-1", "connected", "CONNECTION_PHASE_CONNECTED")
    lost = _node_response("gpu-2", "lost", "CONNECTION_PHASE_CONNECTED")
    replicas = [
        ReplicaState(
            inference_node_id=str(heard.inference_node_id),
            inference_service_id="service-a",
            inference_service_replica_id="replica-a",
            routing_model_id="qwen3.8-flash-next",
            running=True,
            routable=False,
            stopped_after_machine_restarts=False,
            report_age_seconds=42.4,
            vram_allocated_bytes_by_gpu_uuid={},
        ),
        ReplicaState(
            inference_node_id=str(lost.inference_node_id),
            inference_service_id="service-b",
            inference_service_replica_id="replica-b",
            routing_model_id=None,
            running=True,
            routable=True,
            stopped_after_machine_restarts=False,
            report_age_seconds=None,
            vram_allocated_bytes_by_gpu_uuid={"GPU-lost": 1024},
        ),
    ]

    text = liveness_payload([heard, lost], datetime.now(UTC), replicas).decode()

    (running,) = _lines_of(text, REPLICA_RUNNING_SERIES)
    (routable,) = _lines_of(text, REPLICA_ROUTABLE_SERIES)
    assert 'inference_service_replica_id="replica-a"' in running
    assert 'routing_model_id="qwen3.8-flash-next"' in running
    assert 'display_name="gpu-1"' in running
    assert running.rsplit(" ", 2)[1] == "1"
    assert routable.rsplit(" ", 2)[1] == "0"
    (age,) = _lines_of(text, REPLICA_REPORT_AGE_SERIES)
    assert 'inference_service_replica_id="replica-a"' in age
    assert age.rsplit(" ", 2)[1] == "42"


def test_a_replica_writes_its_allocated_vram_once_per_gpu_for_a_heard_node_only() -> None:
    """The VRAM the replica booked on each GPU, labeled like the node's measured
    use (replica and GPU), so ModelVramAboveAllocated can compare the two."""
    heard = _node_response("gpu-1", "connected", "CONNECTION_PHASE_CONNECTED")
    lost = _node_response("gpu-2", "lost", "CONNECTION_PHASE_CONNECTED")
    replicas = [
        ReplicaState(
            inference_node_id=str(heard.inference_node_id),
            inference_service_id="service-a",
            inference_service_replica_id="replica-a",
            routing_model_id="qwen3.8-27b",
            running=True,
            routable=True,
            stopped_after_machine_restarts=False,
            report_age_seconds=3.0,
            vram_allocated_bytes_by_gpu_uuid={
                "GPU-first": 90194313216,
                "GPU-second": 45097156608,
            },
        ),
        ReplicaState(
            inference_node_id=str(lost.inference_node_id),
            inference_service_id="service-b",
            inference_service_replica_id="replica-b",
            routing_model_id="qwen3.8-27b",
            running=True,
            routable=True,
            stopped_after_machine_restarts=False,
            report_age_seconds=3.0,
            vram_allocated_bytes_by_gpu_uuid={"GPU-lost": 1024},
        ),
    ]

    text = liveness_payload([heard, lost], datetime.now(UTC), replicas).decode()

    lines = _lines_of(text, REPLICA_GPU_VRAM_ALLOCATED_SERIES)
    by_gpu = {line.split('gpu_uuid="')[1].split('"')[0]: line.rsplit(" ", 2)[1] for line in lines}
    assert by_gpu == {"GPU-first": "90194313216", "GPU-second": "45097156608"}
    for line in lines:
        assert 'inference_service_replica_id="replica-a"' in line
        assert 'routing_model_id="qwen3.8-27b"' in line
        assert 'display_name="gpu-1"' in line
