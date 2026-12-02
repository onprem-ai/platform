"""A failure that ends an inference node's management stream is reported and explained.

Before this boundary existed, an exception while serving a node's stream left Connect
through a try/finally with no handler: grpc.aio sent the node a bare "Unknown" status,
the control plane logged nothing but "connected" and "disconnected", and no error report
was written. Both nodes of a development stack showed as disconnected with no reason
anywhere an operator looks (GitHub issue #96).

Pinned here, for admission and for the stream alike:
- one error report per failure, naming the node, with the complete technical reason;
- the node receives a status and a sentence naming the report id;
- a database at the wrong schema version is recognised and answered with the operator's
  next step (restart or update the control plane), never with engineering vocabulary;
- the session row records why the stream ended;
- a handler's own abort and a cancelled stream are the stream's normal ends, not failures.
"""

import asyncio
import uuid
from collections.abc import AsyncIterator
from pathlib import Path
from unittest.mock import AsyncMock

import grpc
import pytest
from grpc import aio
from sqlalchemy import text
from sqlalchemy.exc import ProgrammingError

from control_plane.database_schema_errors import (
    SCHEMA_MISMATCH_CODE,
    SCHEMA_MISMATCH_OPERATOR_MESSAGE,
    schema_mismatch_sqlstate,
)
from control_plane.error_reports.domain import UNEXPECTED_EXCEPTION_CODE
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.error_reports.store import get_error_report, list_error_reports
from control_plane.management import InferenceManagementService
from control_plane.package_store import MemoryPackageStore
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

#: Engineering vocabulary that must never reach an operator (CLAUDE.md).
INTERNAL_VOCABULARY = ("management stream", "lifecycle manager", "alembic", "sqlstate", "column")


class _DriverError(Exception):
    """What asyncpg's adapted error carries: the SQLSTATE of the failed statement."""

    def __init__(self, message: str, sqlstate: str) -> None:
        super().__init__(message)
        self.sqlstate = sqlstate


def _undefined_column() -> ProgrammingError:
    """The exact exception shape the live incident raised (SQLSTATE 42703)."""
    return ProgrammingError(
        "SELECT max(software_update_notices.event_sequence) ...",
        {},
        _DriverError(
            "column software_update_notices.event_sequence does not exist", "42703"
        ),
    )


class _RecordingContext:
    """A grpc.aio context: abort sets the status and raises AbortError, as grpc does."""

    def __init__(self) -> None:
        self.code: grpc.StatusCode | None = None
        self.details = ""

    async def abort(self, code: grpc.StatusCode, details: str = "") -> None:
        self.code = code
        self.details = details
        raise aio.AbortError()

    def invocation_metadata(self) -> list[tuple[str, str]]:
        # What the edge proxy forwards with every call: the node's address.
        return [("x-forwarded-for", "192.0.2.10")]


class _Builder:
    """A desired-state builder that fails the way it is told to."""

    def __init__(self, failure: BaseException | None = None) -> None:
        self.failure = failure

    async def build(self, inference_node_id: uuid.UUID, *, force_new_revision: bool = False):
        if self.failure is not None:
            raise self.failure
        return pb.DesiredState(inference_node_id=str(inference_node_id), desired_state_revision=1)


async def _hello(inference_node_id: uuid.UUID) -> AsyncIterator[pb.InferenceNodeMessage]:
    yield pb.InferenceNodeMessage(
        hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
    )
    await asyncio.sleep(10)


@pytest.fixture
async def error_reports(tmp_path: Path):
    engine, sessions = await create_sqlite_sessions(tmp_path / "stream-failures.sqlite")

    async def _no_collection(error_report_id: str) -> None:
        del error_report_id

    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_no_collection,
    )
    yield sessions
    configure_error_reports()
    await engine.dispose()


async def _connect(service: InferenceManagementService, inference_node_id: uuid.UUID):
    context = _RecordingContext()
    with pytest.raises(aio.AbortError):
        async for _response in service.Connect(_hello(inference_node_id), context):
            pass
    await drain_seed_tasks()
    return context


def _assert_operator_language(text_: str) -> None:
    lowered = text_.lower()
    for term in INTERNAL_VOCABULARY:
        assert term not in lowered, f"{term!r} reached the operator: {text_}"


async def test_a_database_behind_the_code_is_reported_and_names_the_next_step(error_reports) -> None:
    inference_node_id = uuid.uuid4()
    registry = AsyncMock()
    service = InferenceManagementService(
        inference_node_registry=registry, desired_state_builder=_Builder(_undefined_column())
    )

    context = await _connect(service, inference_node_id)

    assert context.code == grpc.StatusCode.FAILED_PRECONDITION
    assert "Restart the control plane" in context.details
    assert "update the control plane" in context.details
    _assert_operator_language(context.details.split(" An error report")[0])
    async with error_reports() as session:
        (report,) = await list_error_reports(session)
        stored = await get_error_report(session, report.error_report_id)
    assert stored is not None
    assert report.error_report_id in context.details
    assert stored.error.code == SCHEMA_MISMATCH_CODE
    assert stored.error.message.startswith(SCHEMA_MISMATCH_OPERATOR_MESSAGE)
    # The technical reason survives, in the report.
    assert "software_update_notices.event_sequence does not exist" in stored.error.message
    assert stored.error.context == {"sqlstate": "42703"}
    assert stored.involved_object_ids == {"inference_node_id": str(inference_node_id)}
    registry.end_session.assert_awaited_once()
    ended = registry.end_session.await_args.kwargs
    assert ended["end_reason"] == "stream_failed"
    assert ended["end_error_code"] == SCHEMA_MISMATCH_CODE
    assert ended["end_error_report_id"] == report.error_report_id
    assert not service.has_connected_stream(inference_node_id)


async def test_any_other_failure_is_an_unexpected_defect_with_its_report(error_reports) -> None:
    inference_node_id = uuid.uuid4()
    registry = AsyncMock()
    service = InferenceManagementService(
        inference_node_registry=registry,
        desired_state_builder=_Builder(KeyError("desired-state-key-that-vanished")),
    )

    context = await _connect(service, inference_node_id)

    assert context.code == grpc.StatusCode.INTERNAL
    assert "This is a defect" in context.details
    async with error_reports() as session:
        (report,) = await list_error_reports(session)
    assert report.error_report_id in context.details
    assert report.error.code == UNEXPECTED_EXCEPTION_CODE
    assert "desired-state-key-that-vanished" in report.error.message
    ended = registry.end_session.await_args.kwargs
    assert ended["end_error_code"] == UNEXPECTED_EXCEPTION_CODE
    assert ended["end_error_report_id"] == report.error_report_id


async def test_a_failure_while_admitting_the_node_is_reported_too(error_reports) -> None:
    inference_node_id = uuid.uuid4()
    registry = AsyncMock()
    registry.register_connection.side_effect = _undefined_column()
    service = InferenceManagementService(
        inference_node_registry=registry, desired_state_builder=_Builder()
    )

    context = await _connect(service, inference_node_id)

    assert context.code == grpc.StatusCode.FAILED_PRECONDITION
    assert "Restart the control plane" in context.details
    async with error_reports() as session:
        (report,) = await list_error_reports(session)
    assert report.error.code == SCHEMA_MISMATCH_CODE
    assert report.involved_object_ids == {"inference_node_id": str(inference_node_id)}
    # No session was opened, so none is ended.
    registry.end_session.assert_not_awaited()


async def test_a_node_retrying_in_a_loop_leaves_one_report_with_a_count(error_reports) -> None:
    """The reconnect loop repeats the failure every few seconds: one row, counted."""
    inference_node_id = uuid.uuid4()
    service = InferenceManagementService(
        inference_node_registry=AsyncMock(), desired_state_builder=_Builder(_undefined_column())
    )

    first = await _connect(service, inference_node_id)
    second = await _connect(service, inference_node_id)
    third = await _connect(service, inference_node_id)

    async with error_reports() as session:
        (report,) = await list_error_reports(session)
    assert report.occurrence_count == 3
    for context in (first, second, third):
        assert report.error_report_id in context.details


async def test_two_nodes_failing_the_same_way_get_one_report_each(error_reports) -> None:
    service = InferenceManagementService(
        inference_node_registry=AsyncMock(), desired_state_builder=_Builder(_undefined_column())
    )

    await _connect(service, uuid.uuid4())
    await _connect(service, uuid.uuid4())

    async with error_reports() as session:
        reports = await list_error_reports(session)
    assert len(reports) == 2


async def test_a_handlers_own_abort_is_not_a_failure(error_reports) -> None:
    """context.abort chosen by a handler is the stream's end; nothing is reported."""
    inference_node_id = uuid.uuid4()
    registry = AsyncMock()
    service = InferenceManagementService(
        inference_node_registry=registry, desired_state_builder=_Builder()
    )

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )
        yield pb.InferenceNodeMessage(
            telemetry=pb.NodeTelemetry(inference_node_id=str(uuid.uuid4()))
        )
        await asyncio.sleep(10)

    context = _RecordingContext()
    with pytest.raises(aio.AbortError):
        async for _response in service.Connect(messages(), context):
            pass
    await drain_seed_tasks()

    assert context.code == grpc.StatusCode.PERMISSION_DENIED
    async with error_reports() as session:
        assert await list_error_reports(session) == []
    ended = registry.end_session.await_args.kwargs
    assert ended["end_reason"] == "stream_closed"
    assert ended["end_error_code"] is None and ended["end_error_report_id"] is None


async def test_a_malformed_node_id_is_refused_as_the_nodes_input(error_reports) -> None:
    service = InferenceManagementService(
        inference_node_registry=AsyncMock(), desired_state_builder=_Builder()
    )

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(hello=pb.NodeHello(inference_node_id="not-a-uuid"))

    context = _RecordingContext()
    with pytest.raises(aio.AbortError):
        async for _response in service.Connect(messages(), context):
            pass
    await drain_seed_tasks()

    assert context.code == grpc.StatusCode.INVALID_ARGUMENT
    assert "'not-a-uuid' is not a UUID" in context.details
    async with error_reports() as session:
        assert await list_error_reports(session) == []


async def test_the_schema_mismatch_is_recognised_from_a_real_database(error_reports) -> None:
    """Not only the shape the test builds: SQLite answers differently, and PostgreSQL is
    what production runs, so the classifier is pinned on the SQLSTATE a real driver
    reports and on the exception chain our code wraps it in."""
    wrapped = RuntimeError("could not read the event cursors")
    wrapped.__cause__ = _undefined_column()
    assert schema_mismatch_sqlstate(_undefined_column()) == "42703"
    assert schema_mismatch_sqlstate(wrapped) == "42703"
    undefined_table = ProgrammingError("SELECT", {}, _DriverError("relation missing", "42P01"))
    assert schema_mismatch_sqlstate(undefined_table) == "42P01"
    # A syntax error is our defect, not a schema mismatch.
    syntax = ProgrammingError("SELECT", {}, _DriverError("syntax error", "42601"))
    assert schema_mismatch_sqlstate(syntax) is None
    assert schema_mismatch_sqlstate(KeyError("x")) is None
    async with error_reports() as session:
        with pytest.raises(Exception) as raised:
            await session.execute(text("SELECT no_such_column FROM error_reports"))
    # SQLite reports no SQLSTATE; it must not be mistaken for a mismatch or crash.
    assert schema_mismatch_sqlstate(raised.value) is None


async def test_the_node_card_shows_the_failure_that_ended_the_stream(
    tmp_path, error_reports
) -> None:
    """End to end through the real registry and the node list the Servers page reads."""
    from unittest.mock import patch

    from control_plane import management as management_module
    from control_plane.inference_nodes import InferenceNodeRegistry, read_inference_nodes
    from tests.control_plane.test_inference_node_gpu_attributes import (
        _control_plane_backend_instance,
    )

    engine, sessions = await create_sqlite_sessions(tmp_path / "node-card.sqlite")
    control_plane_node_id, cp_backend_instance_id = await _control_plane_backend_instance(
        sessions
    )
    inference_node_id = uuid.uuid4()
    service = InferenceManagementService(
        inference_node_registry=InferenceNodeRegistry(sessions),
        desired_state_builder=_Builder(_undefined_column()),
    )
    with (
        patch.object(management_module.settings, "control_plane_node_id", control_plane_node_id),
        patch.object(
            management_module.settings, "cp_backend_instance_id", cp_backend_instance_id
        ),
    ):
        context = await _connect(service, inference_node_id)

    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    async with error_reports() as session:
        (report,) = await list_error_reports(session)
    assert listed.connection_status != "connected"
    assert listed.last_connection_failure is not None
    assert listed.last_connection_failure.error_code == SCHEMA_MISMATCH_CODE
    assert listed.last_connection_failure.error_report_id == report.error_report_id
    card = listed.last_connection_failure.message
    assert "Restart the control plane" in card
    _assert_operator_language(card)
    assert report.error_report_id in context.details
    await engine.dispose()


async def test_a_node_whose_last_session_ended_normally_shows_no_failure(tmp_path) -> None:
    from control_plane.inference_nodes import read_inference_nodes
    from control_plane.models import InferenceNodeSessionRow
    from datetime import UTC, datetime
    from tests.control_plane.model_weight_test_support import add_connected_inference_node

    engine, sessions = await create_sqlite_sessions(tmp_path / "normal-end.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        row = await session.get(InferenceNodeSessionRow, session_id)
        assert row is not None
        row.ended_at = datetime.now(UTC)
        row.end_reason = "stream_closed"
        await session.commit()
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    assert listed.last_connection_failure is None
    await engine.dispose()
