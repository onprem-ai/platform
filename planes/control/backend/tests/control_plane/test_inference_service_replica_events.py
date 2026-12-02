"""The node owns the event log; the control plane stores it and says where it got to.

Events are delivered at least once, so a replayed ``event_id`` after a reconnect must be
harmless. The highest ``event_sequence`` the control plane holds of each of a node's event
streams is what ``ControlHello`` tells that node on its next connection, stream by stream,
so the node knows exactly which retained events of each to replay.
"""

import logging
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime

import pytest
from sqlalchemy import select

from control_plane.inference_nodes import InferenceNodeEventSequences, InferenceNodeRegistry
from control_plane.management import InferenceManagementService
from control_plane.models import ObservedInferenceServiceReplicaEventRow
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_management_desired_state import _ContextStub

REPLICA_ID = "5f0c2c7e-9c0a-4b1c-8d9e-2c3b4a5d6e7f"


def _event(
    event_id: str,
    event_sequence: int,
    *,
    kind: str = "phase-changed",
    phase_from=pb.INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING,
    phase_to=pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING,
    error_report_id: str = "",
    error: pb.ErrorDetail | None = None,
) -> pb.InferenceServiceReplicaEvent:
    event = pb.InferenceServiceReplicaEvent(
        event_id=event_id,
        inference_service_replica_id=REPLICA_ID,
        desired_state_revision=7,
        spec_fingerprint="a" * 64,
        transition_id="9d3f1c22-1f2e-4a55-9c1b-0d1e2f3a4b5c",
        phase_from=phase_from,
        phase_to=phase_to,
        kind=kind,
        context={"container": "kserve-container"},
        error_report_id=error_report_id,
        event_sequence=event_sequence,
    )
    event.occurred_at.FromDatetime(datetime(2026, 9, 6, 10, 0, event_sequence, tzinfo=UTC))
    if error is not None:
        event.error.CopyFrom(error)
    return event



@pytest.mark.asyncio
async def test_events_are_stored_once_and_the_cursor_follows_them(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "events.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    assert (
        await registry.latest_inference_node_event_sequences(inference_node_id)
    ).inference_service_replica_events == 0

    for event in (_event("e-1", 1), _event("e-2", 2)):
        await registry.record_inference_service_replica_event(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            inference_service_replica_event=event,
        )
    # The same event again after a reconnect: at-least-once delivery is harmless.
    await registry.record_inference_service_replica_event(
        inference_node_id=inference_node_id,
        inference_node_session_id=session_id,
        inference_service_replica_event=_event("e-2", 2),
    )

    async with sessions() as session:
        rows = (
            await session.scalars(
                select(ObservedInferenceServiceReplicaEventRow).order_by(
                    ObservedInferenceServiceReplicaEventRow.event_sequence
                )
            )
        ).all()
    assert [row.event_id for row in rows] == ["e-1", "e-2"]
    assert rows[0].inference_service_replica_id == REPLICA_ID
    assert rows[0].kind == "phase-changed"
    assert rows[0].phase_from == "INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING"
    assert rows[0].phase_to == "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING"
    assert rows[0].desired_state_revision == 7
    assert rows[0].spec_fingerprint == "a" * 64
    assert rows[0].context == {"container": "kserve-container"}
    assert rows[0].error_report_id is None
    assert rows[0].error is None
    assert rows[0].occurred_at.replace(tzinfo=UTC) == datetime(2026, 9, 6, 10, 0, 1, tzinfo=UTC)
    assert (
        await registry.latest_inference_node_event_sequences(inference_node_id)
    ).inference_service_replica_events == 2

    # A stale session id is ignored.
    await registry.record_inference_service_replica_event(
        inference_node_id=inference_node_id,
        inference_node_session_id=uuid.uuid4(),
        inference_service_replica_event=_event("e-3", 3),
    )
    assert (
        await registry.latest_inference_node_event_sequences(inference_node_id)
    ).inference_service_replica_events == 2
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_failure_event_keeps_its_reason_and_its_error_report_id(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "failure-events.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    await registry.record_inference_service_replica_event(
        inference_node_id=inference_node_id,
        inference_node_session_id=session_id,
        inference_service_replica_event=_event(
            "e-9",
            9,
            kind="docker-call-failed",
            phase_to=pb.INFERENCE_SERVICE_REPLICA_PHASE_FAILED,
            error_report_id="report-9",
            error=pb.ErrorDetail(
                code="docker-api-failed",
                message="POST /containers/create failed: HTTP 500: no such image",
                retryable=True,
            ),
        ),
    )
    async with sessions() as session:
        (row,) = (
            await session.scalars(select(ObservedInferenceServiceReplicaEventRow))
        ).all()
    assert row.kind == "docker-call-failed"
    assert row.error_report_id == "report-9"
    assert row.error["message"].endswith("HTTP 500: no such image")
    assert row.error["retryable"] is True
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_events_lost_event_is_stored_so_the_gap_stays_visible(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "lost.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    await registry.record_inference_service_replica_event(
        inference_node_id=inference_node_id,
        inference_node_session_id=session_id,
        inference_service_replica_event=_event(
            "e-lost",
            50,
            kind="events-lost",
            phase_from=pb.INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED,
            phase_to=pb.INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED,
        ),
    )
    async with sessions() as session:
        (row,) = (
            await session.scalars(select(ObservedInferenceServiceReplicaEventRow))
        ).all()
    assert row.kind == "events-lost"
    assert row.event_sequence == 50
    assert (
        await registry.latest_inference_node_event_sequences(inference_node_id)
    ).inference_service_replica_events == 50
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_redelivered_event_is_logged_with_both_sequences_not_silently_dropped(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "redelivered.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    await registry.record_inference_service_replica_event(
        inference_node_id=inference_node_id,
        inference_node_session_id=session_id,
        inference_service_replica_event=_event("e-1", 1),
    )
    with caplog.at_level(logging.INFO, logger="uvicorn.error"):
        await registry.record_inference_service_replica_event(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            # Same event_id (the redelivery), a different event_sequence on the wire so
            # the assertion below can tell the two numbers in the log line apart.
            inference_service_replica_event=_event("e-1", 5),
        )
    async with sessions() as session:
        rows = (await session.scalars(select(ObservedInferenceServiceReplicaEventRow))).all()
    assert len(rows) == 1
    assert rows[0].event_sequence == 1
    message = caplog.records[-1].getMessage()
    assert "e-1" in message
    assert str(inference_node_id) in message
    assert "incoming_event_sequence=5" in message
    assert "stored_event_sequence=1" in message
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_out_of_order_event_is_stored_and_logged_with_both_sequences(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "out-of-order.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    await registry.record_inference_service_replica_event(
        inference_node_id=inference_node_id,
        inference_node_session_id=session_id,
        inference_service_replica_event=_event("e-10", 10),
    )
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await registry.record_inference_service_replica_event(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            inference_service_replica_event=_event("e-3", 3),
        )
    async with sessions() as session:
        rows = (
            await session.scalars(
                select(ObservedInferenceServiceReplicaEventRow).order_by(
                    ObservedInferenceServiceReplicaEventRow.event_id
                )
            )
        ).all()
    # The regressed event is still stored -- an out-of-order arrival is not a duplicate.
    assert [row.event_id for row in rows] == ["e-10", "e-3"]
    message = caplog.records[-1].getMessage()
    assert "e-3" in message
    assert str(inference_node_id) in message
    assert "incoming_event_sequence=3" in message
    assert "highest_stored_event_sequence=10" in message
    # The resume cursor stays at the highest sequence ever stored, not the last write.
    assert (
        await registry.latest_inference_node_event_sequences(inference_node_id)
    ).inference_service_replica_events == 10
    await engine.dispose()


class _DesiredStateBuilderStub:
    async def build(self, inference_node_id, *, force_new_revision: bool = False):
        desired_state = pb.DesiredState(
            inference_node_id=str(inference_node_id), desired_state_revision=3
        )
        desired_state.created_at.GetCurrentTime()
        return desired_state


@pytest.mark.asyncio
async def test_control_hello_tells_the_node_where_the_event_log_got_to() -> None:
    inference_node_id = "f1ff3c16-cd5b-460d-8816-e3cb9a15a18b"
    read_for: list[uuid.UUID] = []

    async def cursor_reader(node_id: uuid.UUID) -> InferenceNodeEventSequences:
        read_for.append(node_id)
        return InferenceNodeEventSequences(
            inference_service_replica_events=42, error_reports=7, software_updates=3
        )

    service = InferenceManagementService(
        desired_state_builder=_DesiredStateBuilderStub(),
        inference_node_event_cursor_reader=cursor_reader,
    )

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=inference_node_id, boot_id="boot-1")
        )

    responses = [response async for response in service.Connect(messages(), _ContextStub())]
    hello = responses[0].hello
    assert hello.last_received_inference_service_replica_event_sequence == 42
    assert hello.last_received_error_report_event_sequence == 7
    assert hello.last_received_software_update_event_sequence == 3
    assert read_for == [uuid.UUID(inference_node_id)]


@pytest.mark.asyncio
async def test_without_a_cursor_reader_control_hello_asks_for_everything_retained() -> None:
    service = InferenceManagementService(desired_state_builder=_DesiredStateBuilderStub())

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(
                inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b", boot_id="boot-1"
            )
        )

    responses = [response async for response in service.Connect(messages(), _ContextStub())]
    hello = responses[0].hello
    assert hello.last_received_inference_service_replica_event_sequence == 0
    assert hello.last_received_error_report_event_sequence == 0
    assert hello.last_received_software_update_event_sequence == 0


@pytest.mark.asyncio
async def test_an_unrecognized_event_phase_is_stored_as_unspecified_with_a_warning(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """A node newer than this control plane build can report a phase we've never seen; the
    event is still worth storing, so it is recorded as unspecified rather than raised."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "unknown-phase.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)
    event = _event("e-1", 1)
    event.phase_from = 99
    event.phase_to = 98
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await registry.record_inference_service_replica_event(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            inference_service_replica_event=event,
        )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaEventRow, "e-1")
    assert row is not None
    assert row.phase_from == "INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED"
    assert row.phase_to == "INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED"
    logged = " ".join(record.getMessage() for record in caplog.records)
    assert "99" in logged
    assert "98" in logged
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_event_value_too_long_for_its_column_is_skipped_without_raising(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """A value longer than its ``String(64)`` column would raise at commit and take the
    management stream down; the event is skipped and the next one is stored."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "long-event-value.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)
    too_long = "z" * 100
    for field, value in (
        ("event_id", too_long),
        ("transition_id", too_long),
        ("spec_fingerprint", too_long),
        ("kind", too_long),
        ("error_report_id", too_long),
        ("inference_service_replica_id", too_long),
    ):
        event = _event(f"e-{field}", 1)
        setattr(event, field, value)
        with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
            await registry.record_inference_service_replica_event(
                inference_node_id=inference_node_id,
                inference_node_session_id=session_id,
                inference_service_replica_event=event,
            )
        assert any(field in record.getMessage() for record in caplog.records), field
        caplog.clear()
    async with sessions() as session:
        assert (
            await session.scalars(select(ObservedInferenceServiceReplicaEventRow))
        ).all() == []

    # A well-formed event after them is stored as usual.
    await registry.record_inference_service_replica_event(
        inference_node_id=inference_node_id,
        inference_node_session_id=session_id,
        inference_service_replica_event=_event("e-good", 2),
    )
    async with sessions() as session:
        rows = (
            await session.scalars(select(ObservedInferenceServiceReplicaEventRow))
        ).all()
    assert [row.event_id for row in rows] == ["e-good"]
    await engine.dispose()
