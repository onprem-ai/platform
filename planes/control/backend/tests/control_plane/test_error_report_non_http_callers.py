"""The two callers that are not HTTP (docs/architecture/error-reports.md, "What writes a report"): the management stream and Socket.IO.

A payload the control plane cannot process must cost that payload and nothing else -- the
inference node's connection stays open -- and it must now leave an error report behind
instead of only a log line no one reads.
"""

import tempfile
import uuid
from unittest.mock import AsyncMock

import pytest

from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.error_reports.store import list_error_reports
from control_plane.management import InferenceManagementService
from control_plane.package_store import MemoryPackageStore
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_management_desired_state import (
    _ContextStub,
    _DesiredStateBuilderStub,
)


@pytest.mark.asyncio
async def test_an_unprocessable_event_becomes_an_error_report_and_keeps_the_stream(
    tmp_path, monkeypatch: pytest.MonkeyPatch
) -> None:
    # No collector runs in this test, so nothing deletes the scratch it writes; it goes
    # under the test's own temporary directory rather than the machine's.
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "management.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    connection_ring = ConnectionMessageRing()
    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=connection_ring,
        package_store=MemoryPackageStore(),
        collector_spawner=None,
    )
    registry = AsyncMock()
    registry.register_connection.return_value = uuid.uuid4()
    registry.record_inference_service_replica_status.side_effect = ValueError(
        "phase INFERENCE_SERVICE_REPLICA_PHASE_UNKNOWN_TO_THIS_BUILD has no column"
    )
    service = InferenceManagementService(
        inference_node_registry=registry,
        desired_state_builder=_DesiredStateBuilderStub(),
    )

    async def messages():
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )
        yield pb.InferenceNodeMessage(
            event=pb.NodeEvent(
                inference_service_replica=pb.InferenceServiceReplicaStatus(
                    inference_service_replica_id="r-1"
                )
            )
        )

    responses = [response async for response in service.Connect(messages(), _ContextStub())]
    assert responses  # the stream stayed open and answered
    await drain_seed_tasks()

    async with sessions() as session:
        reports = await list_error_reports(session)
    assert len(reports) == 1
    report = reports[0]
    assert report.domain == "inference-nodes"
    assert report.operation == "management stream: inference_service_replica event"
    assert report.involved_object_ids["inference_node_id"] == str(inference_node_id)
    # The complete reason, not the class name.
    assert "has no column" in report.error.message
    assert report.exception_class_name == "builtins.ValueError"

    # Every message on the connection is in the ring as type, direction and size only.
    entries = connection_ring.snapshot()
    assert {entry.direction for entry in entries} == {"inbound", "outbound"}
    assert all(entry.byte_size >= 0 for entry in entries)
    assert all("replica_id" not in entry.payload_type for entry in entries)
    configure_error_reports()
    await engine.dispose()


@pytest.mark.asyncio
async def test_telemetry_is_not_measured_on_the_connection_ring(
    tmp_path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Telemetry arrives from every node every few seconds; sizing it costs a walk.

    ``ByteSize()`` walks the whole message to answer, and the timeline gains nothing
    from a line per telemetry frame, so telemetry is the one payload the ring skips.
    """
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "telemetry-ring.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    connection_ring = ConnectionMessageRing()
    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=connection_ring,
        package_store=MemoryPackageStore(),
        collector_spawner=None,
    )
    registry = AsyncMock()
    registry.register_connection.return_value = uuid.uuid4()
    service = InferenceManagementService(
        inference_node_registry=registry,
        desired_state_builder=_DesiredStateBuilderStub(),
    )

    async def messages():
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )
        yield pb.InferenceNodeMessage(
            telemetry=pb.NodeTelemetry(
                inference_node_id=str(inference_node_id), telemetry_sequence=1
            )
        )
        yield pb.InferenceNodeMessage(
            snapshot=pb.NodeSnapshot(
                inference_node_id=str(inference_node_id), snapshot_id="s-1"
            )
        )

    [response async for response in service.Connect(messages(), _ContextStub())]
    await drain_seed_tasks()

    payload_types = [entry.payload_type for entry in connection_ring.snapshot()]
    assert "telemetry" not in payload_types
    assert "snapshot" in payload_types
    configure_error_reports()
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_socketio_handler_failure_becomes_an_error_report(
    tmp_path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane import socketio_server as socketio_module

    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "socketio.sqlite")
    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=None,
    )

    @socketio_module.report_socketio_failures
    async def _broken_handler(socket_id: str) -> None:
        raise RuntimeError("the inventory builder is broken")

    with pytest.raises(RuntimeError):
        await _broken_handler("socket-1")
    await drain_seed_tasks()

    async with sessions() as session:
        reports = await list_error_reports(session)
    assert len(reports) == 1
    assert reports[0].domain == "real-time"
    assert reports[0].operation == "socket.io: _broken_handler"
    assert "the inventory builder is broken" in reports[0].error.message
    configure_error_reports()
    await engine.dispose()
