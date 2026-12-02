"""An error report written on an inference node, arriving on the management stream (7.3).

The control plane stores the row and nothing else: the package stays on the node until an
operator asks for it, and the ingest collects nothing of its own (docs/architecture/error-reports.md, "Design rules"). The
resume cursor covers it, because it shares the node's one event sequence.
"""

import asyncio
import uuid
from datetime import UTC, datetime, timedelta
from unittest.mock import AsyncMock

import pytest

from control_plane.config import settings
from control_plane.error_reports.domain import (
    ERROR_MESSAGE_MAXIMUM_CHARACTERS,
    INFERENCE_NODE_PLANE,
    PackageLocation,
    PackageState,
)
from control_plane.error_reports.store import (
    get_error_report,
    list_error_reports,
    mark_retrieved,
    mark_retrieving,
)
from control_plane.inference_nodes import InferenceNodeRegistry
from control_plane.inference_service_replica_ingest import (
    latest_inference_service_replica_event_sequence,
)
from control_plane.management import InferenceManagementService
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    ControlPlaneNodeRow,
    ErrorReportRow,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_management_desired_state import (
    _ContextStub,
    _DesiredStateBuilderStub,
)

ERROR_REPORT_ID = "0198c2f4-1c2d-7abc-8def-0123456789ab"


def _error_report(event_sequence: int, error_report_id: str = ERROR_REPORT_ID) -> pb.ErrorReport:
    error_report = pb.ErrorReport(
        error_report_id=error_report_id,
        plane=pb.ERROR_REPORT_PLANE_INFERENCE_NODE,
        domain="inference-services",
        operation="reconcile inference service replica",
        error=pb.ErrorDetail(
            code="container-exited",
            message="container kserve-container exited with code 1: CUDA out of memory",
            retryable=True,
        ),
        source_file="lifecycle_manager/reconciliation/inference_service_replicas.py",
        source_function="reconcile",
        source_line=214,
        involved_object_ids={"inference_service_replica_id": "r-1"},
        package_size_bytes=4096,
        event_sequence=event_sequence,
        occurrence_count=1,
        package_state=pb.ERROR_REPORT_PACKAGE_STATE_AVAILABLE,
    )
    error_report.occurred_at.FromDatetime(datetime(2026, 9, 6, 10, 0, tzinfo=UTC))
    error_report.last_occurred_at.FromDatetime(datetime(2026, 9, 6, 10, 0, tzinfo=UTC))
    return error_report


@pytest.mark.asyncio
async def test_a_node_error_report_is_stored_once_and_moves_the_cursor(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "ingest.sqlite")
    inference_node_id = uuid.uuid4()
    inference_node_session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    await registry.record_error_report_from_inference_node(
        inference_node_id=inference_node_id,
        inference_node_session_id=inference_node_session_id,
        error_report=_error_report(4),
    )
    # A replay after a reconnect is expected and must be harmless.
    await registry.record_error_report_from_inference_node(
        inference_node_id=inference_node_id,
        inference_node_session_id=inference_node_session_id,
        error_report=_error_report(4),
    )
    # The node reports a repeat of the same failure and a package it has since evicted.
    repeat = _error_report(6)
    repeat.occurrence_count = 3
    repeat.last_occurred_at.FromDatetime(datetime(2026, 9, 6, 10, 4, tzinfo=UTC))
    repeat.package_state = pb.ERROR_REPORT_PACKAGE_STATE_EVICTED
    repeat.package_state_reason = "Deleted to stay under this node's package cap"
    await registry.record_error_report_from_inference_node(
        inference_node_id=inference_node_id,
        inference_node_session_id=inference_node_session_id,
        error_report=repeat,
    )

    async with sessions() as session:
        assert len(await list_error_reports(session)) == 1
        stored = await get_error_report(session, ERROR_REPORT_ID)
    assert stored.plane == INFERENCE_NODE_PLANE
    assert stored.inference_node_id == inference_node_id
    assert stored.package_location == PackageLocation.INFERENCE_NODE
    assert "CUDA out of memory" in stored.error.message
    assert stored.occurrence_count == 3
    assert stored.package_state == PackageState.EVICTED
    assert "package cap" in stored.package_state_reason
    sequences = await registry.latest_inference_node_event_sequences(inference_node_id)
    assert sequences.error_reports == 6
    assert sequences.inference_service_replica_events == 0
    assert not hasattr(registry, "latest_inference_service_replica_event_sequence")
    # The replica-event ingest keeps its own high-water mark: an error report with a
    # higher sequence must not make every later replica event look out of order.
    async with sessions() as session:
        assert (
            await latest_inference_service_replica_event_sequence(session, inference_node_id)
        ) == 0
    await engine.dispose()


async def _seed_this_cp_backend_instance(sessions) -> None:
    """``Connect`` calls ``register_connection`` with the real settings ids, so a real
    registry needs matching ``ControlPlaneNodeRow``/``ControlPlaneBackendInstanceRow``
    parents on hand, not the unrelated ones ``add_connected_inference_node`` invents."""
    now = datetime.now(UTC)
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=settings.control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=settings.cp_backend_instance_id,
                control_plane_node_id=settings.control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        await session.commit()


@pytest.mark.asyncio
async def test_a_later_arrival_for_the_same_report_is_redacted_before_it_is_stored(
    tmp_path,
) -> None:
    """A repeat carries the node's own text again, and that text can hold a secret again.

    ``insert_error_report`` already runs the first arrival through the redactor; a later
    arrival for the same report -- another occurrence, a package state change -- updates
    the row directly and must go through the same redactor (CLAUDE.md error
    transparency), not skip it because the row already exists.
    """
    engine, sessions = await create_sqlite_sessions(tmp_path / "ingest-update-redaction.sqlite")
    inference_node_id = uuid.uuid4()
    inference_node_session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    await registry.record_error_report_from_inference_node(
        inference_node_id=inference_node_id,
        inference_node_session_id=inference_node_session_id,
        error_report=_error_report(4),
    )

    repeat = _error_report(6)
    repeat.occurrence_count = 2
    repeat.package_state = pb.ERROR_REPORT_PACKAGE_STATE_EVICTED
    repeat.package_state_reason = "Deleted after Bearer abc123secrettoken was rejected"
    repeat.package_files.add(
        path="log_tail.txt",
        byte_size=10,
        description="Trimmed; last request used Bearer abc123secrettoken to authenticate",
    )
    await registry.record_error_report_from_inference_node(
        inference_node_id=inference_node_id,
        inference_node_session_id=inference_node_session_id,
        error_report=repeat,
    )

    async with sessions() as session:
        stored = await get_error_report(session, ERROR_REPORT_ID)
    assert "abc123secrettoken" not in stored.package_state_reason
    assert "Bearer [REDACTED]" in stored.package_state_reason
    assert "Deleted after" in stored.package_state_reason
    assert len(stored.package_files) == 1
    file_description = stored.package_files[0].description
    assert "abc123secrettoken" not in file_description
    assert "Bearer [REDACTED]" in file_description
    assert "Trimmed; last request" in file_description
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_over_long_message_is_cropped_with_the_marker_on_every_arrival(
    tmp_path,
) -> None:
    """A node message longer than the stored limit is cropped, never refused, and the
    crop says so: on the first arrival and on a later one that rewrites the message
    (a streak report), the stored text ends with the shortened marker, and a context
    key this plane added at the first arrival survives the later one."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "ingest-crop.sqlite")
    inference_node_id = uuid.uuid4()
    inference_node_session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)
    first = _error_report(4)
    first.error.message = "first " + "x" * (ERROR_MESSAGE_MAXIMUM_CHARACTERS + 100)
    await registry.record_error_report_from_inference_node(
        inference_node_id=inference_node_id,
        inference_node_session_id=inference_node_session_id,
        error_report=first,
    )
    async with sessions() as session:
        row = await session.get(ErrorReportRow, ERROR_REPORT_ID)
        assert row is not None
        assert row.error_message.startswith("first ")
        assert len(row.error_message) <= ERROR_MESSAGE_MAXIMUM_CHARACTERS
        assert "[shortened: the first " in row.error_message
        row.error_context = {**row.error_context, "added_by_this_plane": "kept"}
        await session.commit()

    repeat = _error_report(6)
    repeat.occurrence_count = 2
    repeat.error.message = "again " + "y" * (ERROR_MESSAGE_MAXIMUM_CHARACTERS + 100)
    repeat.error.context["machine_restart_streak"] = "[]"
    await registry.record_error_report_from_inference_node(
        inference_node_id=inference_node_id,
        inference_node_session_id=inference_node_session_id,
        error_report=repeat,
    )

    async with sessions() as session:
        row = await session.get(ErrorReportRow, ERROR_REPORT_ID)
        assert row is not None
        assert row.error_message.startswith("again ")
        assert len(row.error_message) <= ERROR_MESSAGE_MAXIMUM_CHARACTERS
        assert "[shortened: the first " in row.error_message
        assert row.error_context["added_by_this_plane"] == "kept"
        assert row.error_context["machine_restart_streak"] == "[]"
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_resume_cursor_covers_a_report_above_the_last_replica_event(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "cursor.sqlite")
    inference_node_id = uuid.uuid4()
    inference_node_session_id = await add_connected_inference_node(sessions, inference_node_id)
    await _seed_this_cp_backend_instance(sessions)
    registry = InferenceNodeRegistry(sessions)
    await registry.record_error_report_from_inference_node(
        inference_node_id=inference_node_id,
        inference_node_session_id=inference_node_session_id,
        error_report=_error_report(9),
    )

    service = InferenceManagementService(
        inference_node_registry=registry,
        desired_state_builder=_DesiredStateBuilderStub(),
        inference_node_event_cursor_reader=registry.latest_inference_node_event_sequences,
    )

    # The cursor read is a real database round trip, so it is a genuine suspension
    # point; the stream must stay open across it or the inbound loop can race ahead
    # and close before ``ControlHello`` is even queued.
    node_closes_stream = asyncio.Event()

    async def messages():
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )
        await node_closes_stream.wait()

    responses: list[pb.ControlPlaneMessage] = []
    async for response in service.Connect(messages(), _ContextStub()):
        responses.append(response)
        if response.WhichOneof("payload") == "hello":
            node_closes_stream.set()
    hello = next(
        response for response in responses if response.WhichOneof("payload") == "hello"
    )
    assert hello.hello.last_received_error_report_event_sequence == 9
    assert hello.hello.last_received_inference_service_replica_event_sequence == 0
    assert hello.hello.last_received_software_update_event_sequence == 0
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_error_report_arriving_on_the_stream_is_stored(tmp_path) -> None:
    from control_plane.error_reports.store import ErrorReportIngestOutcome

    engine, sessions = await create_sqlite_sessions(tmp_path / "stream.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    registry = AsyncMock()
    registry.register_connection.return_value = uuid.uuid4()
    registry.record_error_report_from_inference_node.return_value = ErrorReportIngestOutcome(
        inserted=True
    )
    service = InferenceManagementService(
        inference_node_registry=registry,
        desired_state_builder=_DesiredStateBuilderStub(),
    )

    async def messages():
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )
        yield pb.InferenceNodeMessage(event=pb.NodeEvent(error_report=_error_report(2)))

    [response async for response in service.Connect(messages(), _ContextStub())]
    registry.record_error_report_from_inference_node.assert_awaited_once()
    call = registry.record_error_report_from_inference_node.await_args.kwargs
    assert call["inference_node_id"] == inference_node_id
    assert call["error_report"].error_report_id == ERROR_REPORT_ID
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_report_whose_id_is_not_a_uuid_is_refused_with_the_reason(tmp_path) -> None:
    """An id that is not a UUID would be a primary key nothing can look up again."""
    from control_plane.error_reports.store import (
        record_error_report_from_inference_node as store_error_report,
    )

    engine, sessions = await create_sqlite_sessions(tmp_path / "bad-id.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)

    for refused_id in ("", "not-a-uuid"):
        async with sessions() as session:
            with pytest.raises(ValueError) as raised:
                await store_error_report(
                    session, _error_report(3, error_report_id=refused_id), inference_node_id
                )
        # The complete reason: what arrived, and from which inference node.
        assert repr(refused_id) in str(raised.value)
        assert str(inference_node_id) in str(raised.value)

    async with sessions() as session:
        assert await list_error_reports(session) == []
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_report_for_a_session_that_ended_is_dropped_and_says_so(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """Nothing is silently discarded: a dropped report leaves a line naming it."""
    import logging

    engine, sessions = await create_sqlite_sessions(tmp_path / "stale-session.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    with caplog.at_level(logging.DEBUG, logger="uvicorn.error"):
        await registry.record_error_report_from_inference_node(
            inference_node_id=inference_node_id,
            inference_node_session_id=uuid.uuid4(),
            error_report=_error_report(4),
        )

    async with sessions() as session:
        assert await list_error_reports(session) == []
    logged = " ".join(record.getMessage() for record in caplog.records)
    assert ERROR_REPORT_ID in logged
    assert str(inference_node_id) in logged
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_resend_while_this_plane_is_retrieving_does_not_move_the_visible_state(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """A node that re-sends its report mid-retrieval must not flick the card backwards.

    The node keeps reporting its own copy while this plane is fetching it -- another
    occurrence coalesced, its own collector finished. What it says is still true of the
    node's copy, so it is kept where an interrupted retrieval reads it back
    (``retrieval_collected_package_state``), and the visible state stays RETRIEVING until
    the transfer ends.
    """
    import logging

    engine, sessions = await create_sqlite_sessions(tmp_path / "resend-retrieving.sqlite")
    inference_node_id = uuid.uuid4()
    inference_node_session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)
    await registry.record_error_report_from_inference_node(
        inference_node_id=inference_node_id,
        inference_node_session_id=inference_node_session_id,
        error_report=_error_report(4),
    )
    async with sessions() as session:
        await mark_retrieving(
            session, ERROR_REPORT_ID, retrieval_started_at=datetime.now(UTC)
        )
        await session.commit()

    resent = _error_report(7)
    resent.occurrence_count = 5
    resent.package_state = pb.ERROR_REPORT_PACKAGE_STATE_PARTIAL
    resent.package_state_reason = "The container log could not be read."
    resent.package_size_bytes = 9000
    resent.package_files.add(path="stack_trace.txt", byte_size=9000, description="Frames")
    with caplog.at_level(logging.INFO, logger="uvicorn.error"):
        await registry.record_error_report_from_inference_node(
            inference_node_id=inference_node_id,
            inference_node_session_id=inference_node_session_id,
            error_report=resent,
        )

    async with sessions() as session:
        row = await session.get(ErrorReportRow, ERROR_REPORT_ID)
        assert row.package_state == PackageState.RETRIEVING.value
        assert row.package_state_reason is None
        # Kept where an interrupted retrieval reads it back, not on the visible state.
        assert row.retrieval_collected_package_state == PackageState.PARTIAL.value
        assert row.retrieval_collected_package_state_reason == (
            "The container log could not be read."
        )
        # What is in the node's copy is not the state of the retrieval, so it is applied.
        assert row.package_size_bytes == 9000
        assert [package_file["path"] for package_file in row.package_files] == [
            "stack_trace.txt"
        ]
        assert row.occurrence_count == 5
        assert row.event_sequence == 7
    logged = " ".join(record.getMessage() for record in caplog.records)
    assert ERROR_REPORT_ID in logged
    assert "RETRIEVING" in logged
    assert "PARTIAL" in logged
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_nodes_package_state_never_touches_a_package_this_plane_holds(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """The node evicts its own copy after this plane retrieved it; the row keeps ours.

    Applying the node's EVICTED here would leave the package in object storage with a row
    saying there is nothing to download: the operator loses the package, and no cap sweep
    counts it any more.
    """
    import logging

    engine, sessions = await create_sqlite_sessions(tmp_path / "retrieved-row.sqlite")
    inference_node_id = uuid.uuid4()
    inference_node_session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)
    await registry.record_error_report_from_inference_node(
        inference_node_id=inference_node_id,
        inference_node_session_id=inference_node_session_id,
        error_report=_error_report(4),
    )
    async with sessions() as session:
        await mark_retrieving(
            session, ERROR_REPORT_ID, retrieval_started_at=datetime.now(UTC)
        )
        await mark_retrieved(
            session,
            ERROR_REPORT_ID,
            package_size_bytes=1234,
            package_files=[{"path": "manifest.json", "byte_size": 12, "description": "x"}],
            retrieved_at=datetime.now(UTC),
        )
        await session.commit()

    evicted = _error_report(9)
    evicted.occurrence_count = 3
    evicted.package_state = pb.ERROR_REPORT_PACKAGE_STATE_EVICTED
    evicted.package_state_reason = "Deleted to stay under this node's package cap"
    evicted.package_size_bytes = 0
    with caplog.at_level(logging.INFO, logger="uvicorn.error"):
        await registry.record_error_report_from_inference_node(
            inference_node_id=inference_node_id,
            inference_node_session_id=inference_node_session_id,
            error_report=evicted,
        )

    async with sessions() as session:
        row = await session.get(ErrorReportRow, ERROR_REPORT_ID)
        assert row.package_location == PackageLocation.CONTROL_PLANE.value
        assert row.package_state == PackageState.RETRIEVED.value
        assert row.package_size_bytes == 1234
        # The index is what says the package is here; no instance holds a path to it.
        assert [package_file["path"] for package_file in row.package_files] == [
            "manifest.json"
        ]
        # What the node still owns is taken, so the repeat is counted and the cursor moves.
        assert row.occurrence_count == 3
        assert row.event_sequence == 9
    logged = " ".join(record.getMessage() for record in caplog.records)
    assert "CONTROL_PLANE" in logged
    assert "RETRIEVED" in logged
    assert "EVICTED" in logged
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_node_eviction_mid_retrieval_is_handed_to_the_file_transfer(
    tmp_path,
) -> None:
    """The store cannot end a transfer, so the ingest hands the eviction to the one thing
    that can: the coordinator's failure path, which is what makes the row EVICTED."""
    from control_plane.error_reports.store import ErrorReportIngestOutcome

    engine, sessions = await create_sqlite_sessions(tmp_path / "evicted-mid.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    registry = AsyncMock()
    registry.register_connection.return_value = uuid.uuid4()
    registry.record_error_report_from_inference_node.return_value = ErrorReportIngestOutcome(
        inserted=False,
        package_evicted_during_retrieval=True,
        package_eviction_reason="Deleted to stay under this node's package cap",
    )
    ended: list[dict] = []

    class _CoordinatorStub:
        async def request_next_error_report_package(self, inference_node_id: uuid.UUID) -> None:
            return None

        async def fail_transfer_for_evicted_package(
            self, *, inference_node_id: uuid.UUID, error_report_id: str, reason: str
        ) -> None:
            ended.append(
                {
                    "inference_node_id": inference_node_id,
                    "error_report_id": error_report_id,
                    "reason": reason,
                }
            )

    service = InferenceManagementService(
        inference_node_registry=registry,
        desired_state_builder=_DesiredStateBuilderStub(),
        file_transfer_coordinator=_CoordinatorStub(),
    )

    async def messages():
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )
        yield pb.InferenceNodeMessage(event=pb.NodeEvent(error_report=_error_report(2)))

    [response async for response in service.Connect(messages(), _ContextStub())]

    assert ended == [
        {
            "inference_node_id": inference_node_id,
            "error_report_id": ERROR_REPORT_ID,
            "reason": "Deleted to stay under this node's package cap",
        }
    ]
    await engine.dispose()
