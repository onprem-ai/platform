"""The console log stream on the control plane (docs/proposals/console-log-streaming.md).

The whole substrate: the one record shape, the registry row, the replay window, the
notification bus, the ingest seam, and the Socket.IO channel with its per-stream rooms.
Redis is doubled by the shared in-memory fake, so a Redis outage is a test parameter
(``fail_with``) and its complete reason is an assertion, not a hope.
"""

import asyncio
import logging
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime
from unittest.mock import AsyncMock

import pytest
from redis.exceptions import RedisError

from control_plane.console_logs.buffer import (
    CONSOLE_LOG_BUFFER_KEY_PREFIX,
    ConsoleLogBuffer,
    console_log_buffer_key,
)
from control_plane.console_logs.bus import ConsoleLogBus
from control_plane.console_logs.domain import (
    CONSOLE_LOG_BUFFER_ACTIVE_TTL_SECONDS,
    CONSOLE_LOG_BUFFER_FINISHED_TTL_SECONDS,
    CONSOLE_LOG_BUFFER_MAXIMUM_ENTRIES,
    ConsoleLogChunkRecord,
    console_log_chunk_record_from_protobuf,
)
from control_plane.console_logs.ingest import ConsoleLogIngester
from control_plane.console_logs.registry import (
    finish_console_log_stream,
    read_console_log_stream_state,
    upsert_console_log_stream_started,
)
from control_plane.console_logs.socket_channel import (
    CONSOLE_LOG_STREAM_CHANNEL,
    console_log_stream_room,
    emit_console_log_chunk,
    join_console_log_stream,
)
from control_plane.config import settings
from control_plane.management import InferenceManagementService
from control_plane.models import ConsoleLogStreamRow
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.observed_progress_test_support import FakeRedis
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

#: Subscriptions here are called without a connection; see the fixture.
pytestmark = pytest.mark.usefixtures("socket_account_holds_every_permission")

_OCCURRED_AT = datetime(2026, 9, 15, 12, tzinfo=UTC)


@pytest.fixture
async def console_log_sessions(tmp_path):
    """SQLite sessions over the full schema, with the engine disposed after the test.

    Every test database is the one shared engine builder's, and the dispose is the
    suite's convention: an undisposed aiosqlite engine leaves a connection worker
    thread that fails into the next test when the loop closes.
    """
    engine, sessions = await create_sqlite_sessions(tmp_path / "console-logs.db")
    try:
        yield sessions
    finally:
        await engine.dispose()


def _chunk(
    *,
    console_log_stream_id: uuid.UUID,
    inference_node_id: uuid.UUID,
    sequence: int = 1,
    lines: list[str] | None = None,
    stream_started: bool = False,
    stream_finished: int = pb.CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED,
    omitted_line_count: int = 0,
    operation_reference: str = "update-operation-1",
    source: int = pb.CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE,
) -> pb.ConsoleLogChunk:
    return pb.ConsoleLogChunk(
        console_log_stream_id=str(console_log_stream_id),
        inference_node_id=str(inference_node_id),
        console_log_source=source,
        operation_reference=operation_reference,
        sequence=sequence,
        lines=lines if lines is not None else ["one line"],
        stream_started=stream_started,
        stream_finished=stream_finished,
        omitted_line_count=omitted_line_count,
    )


def _record(
    *,
    console_log_stream_id: uuid.UUID | None = None,
    inference_node_id: uuid.UUID | None = None,
    sequence: int = 1,
    lines: list[str] | None = None,
    stream_started: bool = False,
    stream_finished: str | None = None,
) -> ConsoleLogChunkRecord:
    return ConsoleLogChunkRecord(
        console_log_stream_id=console_log_stream_id or uuid.uuid4(),
        inference_node_id=inference_node_id or uuid.uuid4(),
        console_log_source=pb.ConsoleLogSource.Name(pb.CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE),
        operation_reference="update-operation-1",
        sequence=sequence,
        lines=lines if lines is not None else ["one line"],
        stream_started=stream_started,
        stream_finished=stream_finished,
        omitted_line_count=0,
        output_source="",
        occurred_at=_OCCURRED_AT,
        cp_backend_instance_id=uuid.UUID(int=1),
    )


# ======================================================================
# The one record shape
# ======================================================================


def test_the_protobuf_chunk_becomes_the_one_record_shape() -> None:
    stream_id = uuid.uuid4()
    node_id = uuid.uuid4()
    record = console_log_chunk_record_from_protobuf(
        _chunk(
            console_log_stream_id=stream_id,
            inference_node_id=node_id,
            sequence=3,
            lines=["Pulling 3 of 12 files", "47% |███ | 32 MiB/s"],
            stream_started=False,
            stream_finished=pb.CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED,
            omitted_line_count=2,
        ),
        occurred_at=_OCCURRED_AT,
        cp_backend_instance_id=uuid.UUID(int=1),
    )
    assert record.console_log_stream_id == stream_id
    assert record.inference_node_id == node_id
    assert record.console_log_source == pb.ConsoleLogSource.Name(pb.CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE)
    assert record.operation_reference == "update-operation-1"
    assert record.sequence == 3
    assert record.lines == ["Pulling 3 of 12 files", "47% |███ | 32 MiB/s"]
    assert record.stream_started is False
    # UNSPECIFIED outcome means the stream is still running: None, not a name.
    assert record.stream_finished is None
    assert record.omitted_line_count == 2
    assert record.occurred_at == _OCCURRED_AT


def test_a_terminal_chunk_keeps_its_outcome_name() -> None:
    record = console_log_chunk_record_from_protobuf(
        _chunk(
            console_log_stream_id=uuid.uuid4(),
            inference_node_id=uuid.uuid4(),
            sequence=9,
            lines=[],
            stream_finished=pb.CONSOLE_LOG_STREAM_OUTCOME_FAILED,
        ),
        occurred_at=_OCCURRED_AT,
        cp_backend_instance_id=uuid.UUID(int=1),
    )
    assert record.stream_finished == pb.ConsoleLogStreamOutcome.Name(pb.CONSOLE_LOG_STREAM_OUTCOME_FAILED)


def test_lines_and_chunks_over_the_bounds_are_capped_with_the_complete_reason(
    caplog: pytest.LogCaptureFixture,
) -> None:
    with caplog.at_level("WARNING"):
        record = console_log_chunk_record_from_protobuf(
            _chunk(
                console_log_stream_id=uuid.uuid4(),
                inference_node_id=uuid.uuid4(),
                sequence=4,
                lines=["x" * 600, "y" * 700] + [f"line {i}" for i in range(70)],
            ),
            occurred_at=_OCCURRED_AT,
            cp_backend_instance_id=uuid.UUID(int=1),
        )
    assert len(record.lines) == 64
    assert all(len(line) <= 500 for line in record.lines)
    # The warning names the stream, the sequence, and how much was capped: 72 lines
    # capped to 64, and 300 characters beyond the line cap.
    assert "Capped console log chunk 4" in caplog.text
    assert "8 lines and 300 characters beyond the cap" in caplog.text


def test_an_unrecognized_source_is_tolerated_and_an_unrecognized_outcome_stays_terminal(
    caplog: pytest.LogCaptureFixture,
) -> None:
    with caplog.at_level("WARNING"):
        record = console_log_chunk_record_from_protobuf(
            _chunk(
                console_log_stream_id=uuid.uuid4(),
                inference_node_id=uuid.uuid4(),
                sequence=5,
                source=99,
                stream_finished=98,
            ),
            occurred_at=_OCCURRED_AT,
            cp_backend_instance_id=uuid.UUID(int=1),
        )
    assert record.console_log_source == pb.ConsoleLogSource.Name(pb.CONSOLE_LOG_SOURCE_UNSPECIFIED)
    # A terminal value this build does not know is still terminal: unspecified by
    # name, never "still running".
    assert record.stream_finished == pb.ConsoleLogStreamOutcome.Name(pb.CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED)
    assert "source value 99" in caplog.text
    assert "outcome value 98" in caplog.text


def test_an_unreadable_stream_id_raises_with_the_complete_reason() -> None:
    chunk = _chunk(console_log_stream_id=uuid.uuid4(), inference_node_id=uuid.uuid4())
    chunk.console_log_stream_id = "not-a-uuid"
    with pytest.raises(ValueError, match="not-a-uuid"):
        console_log_chunk_record_from_protobuf(
            chunk,
            occurred_at=_OCCURRED_AT,
            cp_backend_instance_id=uuid.UUID(int=1),
        )


# ======================================================================
# The registry row
# ======================================================================


async def test_the_first_chunk_creates_the_row_once(console_log_sessions) -> None:
    sessions = console_log_sessions
    node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, node_id)
    record = _record(inference_node_id=node_id, stream_started=True)
    async with sessions() as session:
        await upsert_console_log_stream_started(session, record)
        await session.commit()
        await upsert_console_log_stream_started(session, record)
        await session.commit()
        row = await session.get(
            ConsoleLogStreamRow, str(record.console_log_stream_id)
        )
    assert row is not None
    assert row.inference_node_id == record.inference_node_id
    assert row.console_log_source == record.console_log_source
    assert row.operation_reference == record.operation_reference
    # SQLite hands datetimes back naive; the comparison follows the suite's convention.
    assert row.started_at == record.occurred_at.replace(tzinfo=None)
    assert row.outcome is None
    assert row.final_sequence is None


async def test_the_terminal_chunk_finishes_the_stream_and_joins_midrun_runs(
    console_log_sessions,
) -> None:
    sessions = console_log_sessions
    node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, node_id)
    # No start chunk arrived: the control plane came up mid-run.
    terminal = _record(
        inference_node_id=node_id,
        stream_finished=pb.ConsoleLogStreamOutcome.Name(pb.CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED),
    )
    async with sessions() as session:
        await finish_console_log_stream(session, terminal)
        await session.commit()
        row = await session.get(
            ConsoleLogStreamRow, str(terminal.console_log_stream_id)
        )
        assert row is not None
        assert row.outcome == pb.ConsoleLogStreamOutcome.Name(pb.CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
        assert row.final_sequence == terminal.sequence
        assert row.finished_at == terminal.occurred_at.replace(tzinfo=None)
        # A re-sent terminal chunk after a redial writes the same facts again.
        await finish_console_log_stream(session, terminal)
        await session.commit()
        assert row.outcome == pb.ConsoleLogStreamOutcome.Name(pb.CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)


async def test_read_state_answers_exists_false_for_an_unknown_stream(console_log_sessions) -> None:
    sessions = console_log_sessions
    stream_id = uuid.uuid4()
    async with sessions() as session:
        state = await read_console_log_stream_state(session, stream_id)
    assert state.exists is False
    assert state.console_log_stream_id == stream_id
    assert state.outcome is None


# ======================================================================
# The replay window
# ======================================================================


async def test_append_writes_adds_trims_and_expires_in_one_exchange() -> None:
    fake_redis = FakeRedis()
    buffer = ConsoleLogBuffer(fake_redis)
    record = _record(sequence=1, stream_started=True)
    await buffer.append(record)
    key = console_log_buffer_key(record.console_log_stream_id)
    assert key.startswith(f"{CONSOLE_LOG_BUFFER_KEY_PREFIX}:")
    # One exchange, carrying all three commands.
    assert fake_redis.executed_pipelines == [["xadd", "xtrim", "expire"]]
    assert fake_redis.expirations[key] == CONSOLE_LOG_BUFFER_ACTIVE_TTL_SECONDS


async def test_a_finished_stream_gets_the_shorter_window_ttl() -> None:
    fake_redis = FakeRedis()
    buffer = ConsoleLogBuffer(fake_redis)
    record = _record(
        sequence=2, stream_finished=pb.ConsoleLogStreamOutcome.Name(pb.CONSOLE_LOG_STREAM_OUTCOME_FAILED)
    )
    await buffer.append(record)
    assert (
        fake_redis.expirations[console_log_buffer_key(record.console_log_stream_id)]
        == CONSOLE_LOG_BUFFER_FINISHED_TTL_SECONDS
    )


async def test_a_duplicate_sequence_is_a_no_op_not_a_duplicate(
    caplog: pytest.LogCaptureFixture,
) -> None:
    fake_redis = FakeRedis()
    buffer = ConsoleLogBuffer(fake_redis)
    record = _record(sequence=2)
    await buffer.append(record)
    # The at-least-once re-send after a management-stream redial: Redis
    # refuses the id (it is not greater than the stream's last), and the
    # refusal is answered by reading the id back -- the entry stays single,
    # the re-send is absorbed, and no error is logged for it.
    with caplog.at_level(logging.DEBUG, logger="uvicorn.error"):
        await buffer.append(record)
    key = console_log_buffer_key(record.console_log_stream_id)
    assert len(fake_redis.streams[key]) == 1
    assert any("redial re-send is absorbed" in record.message for record in caplog.records)
    assert not any("Could not append" in record.message for record in caplog.records)


async def test_read_from_returns_chunks_after_the_cursor_oldest_first() -> None:
    fake_redis = FakeRedis()
    buffer = ConsoleLogBuffer(fake_redis)
    stream_id = uuid.uuid4()
    for sequence in (1, 2, 3, 4, 5, 10, 11):
        await buffer.append(_record(console_log_stream_id=stream_id, sequence=sequence))
    replayed = await buffer.read_from(stream_id)
    assert [record.sequence for record in replayed] == [1, 2, 3, 4, 5, 10, 11]
    resumed = await buffer.read_from(stream_id, after_sequence=4)
    assert [record.sequence for record in resumed] == [5, 10, 11]


async def test_the_window_is_trimmed_to_its_bound() -> None:
    fake_redis = FakeRedis()
    buffer = ConsoleLogBuffer(fake_redis)
    stream_id = uuid.uuid4()
    for sequence in range(1, CONSOLE_LOG_BUFFER_MAXIMUM_ENTRIES + 3):
        await buffer.append(_record(console_log_stream_id=stream_id, sequence=sequence))
    replayed = await buffer.read_from(stream_id)
    assert len(replayed) == CONSOLE_LOG_BUFFER_MAXIMUM_ENTRIES
    # The oldest entries are the ones the window dropped.
    assert replayed[0].sequence == 3


async def test_an_unreadable_window_entry_is_skipped_with_its_complete_reason(
    caplog: pytest.LogCaptureFixture,
) -> None:
    fake_redis = FakeRedis()
    buffer = ConsoleLogBuffer(fake_redis)
    stream_id = uuid.uuid4()
    await buffer.append(_record(console_log_stream_id=stream_id, sequence=1))
    key = console_log_buffer_key(stream_id)
    fake_redis.streams[key].append((b"0-2", {b"chunk": b"not json"}))
    await buffer.append(_record(console_log_stream_id=stream_id, sequence=3))
    with caplog.at_level("ERROR"):
        replayed = await buffer.read_from(stream_id)
    assert [record.sequence for record in replayed] == [1, 3]
    assert "unreadable console log replay window entry" in caplog.text
    assert "0-2" in caplog.text


async def test_a_redis_outage_on_append_logs_the_complete_reason(
    caplog: pytest.LogCaptureFixture,
) -> None:
    fake_redis = FakeRedis(fail_with=RedisError("connection reset by peer"))
    buffer = ConsoleLogBuffer(fake_redis)
    record = _record(sequence=1)
    with caplog.at_level("ERROR"):
        await buffer.append(record)
    assert "Could not append console log chunk 1" in caplog.text
    assert "RedisError" in caplog.text
    assert "connection reset by peer" in caplog.text


async def test_a_redis_outage_on_read_returns_no_backfill_and_logs_the_reason(
    caplog: pytest.LogCaptureFixture,
) -> None:
    fake_redis = FakeRedis(fail_with=RedisError("loading the dataset"))
    buffer = ConsoleLogBuffer(fake_redis)
    with caplog.at_level("ERROR"):
        replayed = await buffer.read_from(uuid.uuid4())
    assert replayed == []
    assert "Could not read the console log replay window" in caplog.text
    assert "loading the dataset" in caplog.text


# ======================================================================
# The notification bus
# ======================================================================


async def test_publish_puts_the_chunk_on_the_channel_and_subscribe_reads_it() -> None:
    fake_redis = FakeRedis()
    bus = ConsoleLogBus(fake_redis)
    record = _record(sequence=1, stream_started=True)

    async def _first_notification() -> ConsoleLogChunkRecord:
        async for notification in bus.subscribe():
            return notification
        raise AssertionError("the subscription yielded nothing")

    consumer = asyncio.ensure_future(_first_notification())
    # Let the subscription arm before anything is published, as real Pub/Sub requires.
    await asyncio.sleep(0.05)
    await bus.publish(record)
    received = await asyncio.wait_for(consumer, timeout=2.0)
    assert received == record
    await bus.close()


async def test_a_malformed_notification_is_skipped_and_the_valid_one_after_it_arrives(
    caplog: pytest.LogCaptureFixture,
) -> None:
    fake_redis = FakeRedis()
    bus = ConsoleLogBus(fake_redis)
    record = _record(sequence=2)

    async def _next_valid() -> ConsoleLogChunkRecord:
        async for notification in bus.subscribe():
            return notification
        raise AssertionError("the subscription yielded nothing")

    consumer = asyncio.ensure_future(_next_valid())
    await asyncio.sleep(0.05)
    await fake_redis.publish(settings.console_log_notifications_channel, "not json")
    await bus.publish(record)
    with caplog.at_level("ERROR"):
        received = await asyncio.wait_for(consumer, timeout=2.0)
    assert received == record
    assert "malformed console log notification" in caplog.text
    await bus.close()


async def test_a_redis_outage_on_publish_logs_the_complete_reason(
    caplog: pytest.LogCaptureFixture,
) -> None:
    fake_redis = FakeRedis(fail_with=RedisError("no route to host"))
    bus = ConsoleLogBus(fake_redis)
    record = _record(sequence=1)
    with caplog.at_level("ERROR"):
        await bus.publish(record)
    assert "Could not publish console log chunk 1" in caplog.text
    assert "no route to host" in caplog.text


# ======================================================================
# The ingest seam
# ======================================================================


async def test_the_first_chunk_reaches_the_registry_the_window_and_the_bus(
    console_log_sessions,
) -> None:
    sessions = console_log_sessions
    node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, node_id)
    fake_redis = FakeRedis()
    buffer = ConsoleLogBuffer(fake_redis)
    bus = ConsoleLogBus(fake_redis)
    ingester = ConsoleLogIngester(sessions, buffer, bus)
    stream_id = uuid.uuid4()

    await ingester.record_console_log_chunk(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        console_log_chunk=_chunk(
            console_log_stream_id=stream_id,
            inference_node_id=node_id,
            sequence=1,
            stream_started=True,
            lines=["Starting the update"],
        ),
        occurred_at=_OCCURRED_AT,
    )

    async with sessions() as session:
        row = await session.get(ConsoleLogStreamRow, str(stream_id))
    assert row is not None
    assert row.console_log_source == pb.ConsoleLogSource.Name(pb.CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE)
    replayed = await buffer.read_from(stream_id)
    assert [record.sequence for record in replayed] == [1]
    assert replayed[0].lines == ["Starting the update"]


async def test_a_middle_chunk_leaves_the_registry_row_alone(console_log_sessions) -> None:
    sessions = console_log_sessions
    node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, node_id)
    fake_redis = FakeRedis()
    ingester = ConsoleLogIngester(
        sessions, ConsoleLogBuffer(fake_redis), ConsoleLogBus(fake_redis)
    )
    stream_id = uuid.uuid4()
    for sequence, started in ((1, True), (2, False)):
        await ingester.record_console_log_chunk(
            inference_node_id=node_id,
            inference_node_session_id=session_id,
            console_log_chunk=_chunk(
                console_log_stream_id=stream_id,
                inference_node_id=node_id,
                sequence=sequence,
                stream_started=started,
            ),
            occurred_at=_OCCURRED_AT,
        )
    async with sessions() as session:
        row = await session.get(ConsoleLogStreamRow, str(stream_id))
        started_at_after_the_first_chunk = row.started_at
    # The middle chunk changed nothing on the row: not its start, not its outcome.
    assert started_at_after_the_first_chunk == _OCCURRED_AT.replace(tzinfo=None)
    assert row.outcome is None
    assert row.final_sequence is None
    assert len(fake_redis.streams[console_log_buffer_key(stream_id)]) == 2


async def test_the_terminal_chunk_finishes_the_registry_row(console_log_sessions) -> None:
    sessions = console_log_sessions
    node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, node_id)
    fake_redis = FakeRedis()
    ingester = ConsoleLogIngester(
        sessions, ConsoleLogBuffer(fake_redis), ConsoleLogBus(fake_redis)
    )
    stream_id = uuid.uuid4()
    await ingester.record_console_log_chunk(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        console_log_chunk=_chunk(
            console_log_stream_id=stream_id,
            inference_node_id=node_id,
            sequence=1,
            stream_started=True,
        ),
        occurred_at=_OCCURRED_AT,
    )
    await ingester.record_console_log_chunk(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        console_log_chunk=_chunk(
            console_log_stream_id=stream_id,
            inference_node_id=node_id,
            sequence=2,
            lines=[],
            stream_finished=pb.CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED,
        ),
        occurred_at=_OCCURRED_AT,
    )
    async with sessions() as session:
        row = await session.get(ConsoleLogStreamRow, str(stream_id))
    assert row.outcome == pb.ConsoleLogStreamOutcome.Name(pb.CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
    assert row.final_sequence == 2
    assert row.finished_at == _OCCURRED_AT.replace(tzinfo=None)


async def test_a_chunk_from_a_session_that_is_not_active_is_ignored_with_its_reason(
    console_log_sessions,
    caplog: pytest.LogCaptureFixture,
) -> None:
    sessions = console_log_sessions
    node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, node_id)
    fake_redis = FakeRedis()
    ingester = ConsoleLogIngester(
        sessions, ConsoleLogBuffer(fake_redis), ConsoleLogBus(fake_redis)
    )
    stream_id = uuid.uuid4()
    with caplog.at_level("WARNING"):
        await ingester.record_console_log_chunk(
            inference_node_id=node_id,
            inference_node_session_id=uuid.uuid4(),  # no such session
            console_log_chunk=_chunk(
                console_log_stream_id=stream_id,
                inference_node_id=node_id,
                sequence=1,
                stream_started=True,
            ),
            occurred_at=_OCCURRED_AT,
        )
    async with sessions() as session:
        row = await session.get(ConsoleLogStreamRow, str(stream_id))
    assert row is None
    assert console_log_buffer_key(stream_id) not in fake_redis.streams
    assert "Ignoring console log chunk 1" in caplog.text
    assert "is not active" in caplog.text


async def test_a_chunk_naming_another_node_raises_with_the_complete_reason(
    console_log_sessions,
) -> None:
    sessions = console_log_sessions
    node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, node_id)
    fake_redis = FakeRedis()
    ingester = ConsoleLogIngester(
        sessions, ConsoleLogBuffer(fake_redis), ConsoleLogBus(fake_redis)
    )
    other_node_id = uuid.uuid4()
    chunk = _chunk(
        console_log_stream_id=uuid.uuid4(),
        inference_node_id=other_node_id,
        sequence=1,
    )
    with pytest.raises(ValueError, match=str(other_node_id)):
        await ingester.record_console_log_chunk(
            inference_node_id=node_id,
            inference_node_session_id=session_id,
            console_log_chunk=chunk,
            occurred_at=_OCCURRED_AT,
        )


# ======================================================================
# The Socket.IO channel
# ======================================================================


def test_the_channel_is_named_for_what_it_carries() -> None:
    assert CONSOLE_LOG_STREAM_CHANNEL == "console_log_stream"


class _ServerDouble:
    def __init__(self) -> None:
        self.enter_room = AsyncMock()
        self.leave_room = AsyncMock()
        self.emit = AsyncMock()


async def test_join_answers_with_the_state_then_the_replay_oldest_first(console_log_sessions) -> None:
    sessions = console_log_sessions
    node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, node_id)
    fake_redis = FakeRedis()
    buffer = ConsoleLogBuffer(fake_redis)
    ingester = ConsoleLogIngester(
        sessions, buffer, ConsoleLogBus(fake_redis)
    )
    stream_id = uuid.uuid4()
    await ingester.record_console_log_chunk(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        console_log_chunk=_chunk(
            console_log_stream_id=stream_id,
            inference_node_id=node_id,
            sequence=1,
            stream_started=True,
            lines=["Starting the update"],
        ),
        occurred_at=_OCCURRED_AT,
    )
    await ingester.record_console_log_chunk(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        console_log_chunk=_chunk(
            console_log_stream_id=stream_id,
            inference_node_id=node_id,
            sequence=2,
            lines=["47% |███ | 32 MiB/s"],
        ),
        occurred_at=_OCCURRED_AT,
    )
    server = _ServerDouble()

    await join_console_log_stream(
        server, sessions, buffer, socket_id="socket-1", console_log_stream_id=stream_id
    )

    server.enter_room.assert_awaited_once_with(
        "socket-1", console_log_stream_room(stream_id)
    )
    assert server.emit.await_count == 3
    first_payload = server.emit.await_args_list[0].args[1]
    assert first_payload["exists"] is True
    assert first_payload["console_log_stream_id"] == str(stream_id)
    assert first_payload["inference_node_id"] == str(node_id)
    second_payload = server.emit.await_args_list[1].args[1]
    assert second_payload["sequence"] == 1
    assert second_payload["lines"] == ["Starting the update"]
    third_payload = server.emit.await_args_list[2].args[1]
    assert third_payload["sequence"] == 2


async def test_join_for_a_stream_the_registry_never_heard_of_still_joins(console_log_sessions) -> None:
    sessions = console_log_sessions
    fake_redis = FakeRedis()
    buffer = ConsoleLogBuffer(fake_redis)
    server = _ServerDouble()
    stream_id = uuid.uuid4()

    await join_console_log_stream(
        server, sessions, buffer, socket_id="socket-1", console_log_stream_id=stream_id
    )

    # The panel opens before the operation prints anything: the room is joined, the
    # state says the registry has not heard of the stream yet, and the first chunk
    # that arrives lights it up.
    server.enter_room.assert_awaited_once_with(
        "socket-1", console_log_stream_room(stream_id)
    )
    server.emit.assert_awaited_once_with(
        CONSOLE_LOG_STREAM_CHANNEL,
        {
            "console_log_stream_id": str(stream_id),
            "exists": False,
            "start_observed": False,
            "inference_node_id": None,
            "console_log_source": None,
            "operation_reference": None,
            "started_at": None,
            "finished_at": None,
            "outcome": None,
            "final_sequence": None,
            "archive_object_key": None,
            "archive_byte_size": None,
            "archive_sha256": None,
            "archive_unavailable_reason": None,
        },
        to="socket-1",
    )


async def test_emit_delivers_one_chunk_to_the_stream_room() -> None:
    server = _ServerDouble()
    record = _record(sequence=4)
    await emit_console_log_chunk(server, record)
    server.emit.assert_awaited_once_with(
        CONSOLE_LOG_STREAM_CHANNEL,
        record.model_dump(mode="json"),
        room=console_log_stream_room(record.console_log_stream_id),
    )


async def test_the_subscribe_event_hands_the_named_stream_to_the_channel(
    console_log_sessions, monkeypatch: pytest.MonkeyPatch,
) -> None:
    from control_plane import socketio_server as socketio_module

    sessions = console_log_sessions
    fake_redis = FakeRedis()
    monkeypatch.setattr(socketio_module, "session_factory", sessions)
    monkeypatch.setattr(
        socketio_module, "_console_log_buffer", ConsoleLogBuffer(fake_redis)
    )
    enter_room = AsyncMock()
    leave_room = AsyncMock()
    emit = AsyncMock()
    monkeypatch.setattr(socketio_module.socketio_server, "enter_room", enter_room)
    monkeypatch.setattr(socketio_module.socketio_server, "leave_room", leave_room)
    monkeypatch.setattr(socketio_module.socketio_server, "emit", emit)
    stream_id = uuid.uuid4()

    await socketio_module.subscribe(
        "socket-1",
        CONSOLE_LOG_STREAM_CHANNEL,
        {"console_log_stream_id": str(stream_id)},
    )
    await socketio_module.unsubscribe(
        "socket-1",
        CONSOLE_LOG_STREAM_CHANNEL,
        {"console_log_stream_id": str(stream_id)},
    )

    enter_room.assert_awaited_once_with(
        "socket-1", console_log_stream_room(stream_id)
    )
    leave_room.assert_awaited_once_with(
        "socket-1", console_log_stream_room(stream_id)
    )


async def test_subscribe_without_a_stream_id_is_ignored_with_its_reason(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture,
) -> None:
    from control_plane import socketio_server as socketio_module

    enter_room = AsyncMock()
    monkeypatch.setattr(socketio_module.socketio_server, "enter_room", enter_room)
    with caplog.at_level("WARNING"):
        await socketio_module.subscribe("socket-1", CONSOLE_LOG_STREAM_CHANNEL)
        await socketio_module.subscribe(
            "socket-1", CONSOLE_LOG_STREAM_CHANNEL, {"console_log_stream_id": "nope"}
        )
    enter_room.assert_not_awaited()
    assert "without a console_log_stream_id parameter" in caplog.text
    assert "unreadable console_log_stream_id 'nope'" in caplog.text


# ======================================================================
# The management stream dispatch
# ======================================================================


class _IngesterStub:
    def __init__(self) -> None:
        self.calls: list[dict] = []

    async def record_console_log_chunk(self, **kwargs) -> None:
        self.calls.append(kwargs)


class _DesiredStateBuilderStub:
    async def build(self, _inference_node_id: uuid.UUID) -> pb.DesiredState:
        desired_state = pb.DesiredState(
            inference_node_id=str(_inference_node_id),
            desired_state_revision=1,
            connections=pb.ConnectionSpec(),
        )
        desired_state.created_at.GetCurrentTime()
        return desired_state


class _ContextStub:
    async def abort(self, code, detail) -> None:
        raise RuntimeError(f"unexpected abort {code}: {detail}")

    def invocation_metadata(self) -> list[tuple[str, str]]:
        # What the edge proxy forwards with every call: the node's address.
        return [("x-forwarded-for", "192.0.2.10")]


async def _messages(
    *messages: pb.InferenceNodeMessage,
) -> AsyncIterator[pb.InferenceNodeMessage]:
    for message in messages:
        yield message


async def test_the_management_stream_hands_console_log_chunks_to_the_ingester() -> None:
    ingester = _IngesterStub()
    service = InferenceManagementService(
        desired_state_builder=_DesiredStateBuilderStub(),
        console_log_ingester=ingester,
    )
    node_id = uuid.uuid4()
    session_id = uuid.uuid4()
    stream_id = uuid.uuid4()
    chunk = _chunk(
        console_log_stream_id=stream_id,
        inference_node_id=node_id,
        sequence=1,
        stream_started=True,
    )
    message = pb.InferenceNodeMessage(message_id=str(uuid.uuid4()))
    message.sent_at.FromDatetime(_OCCURRED_AT)
    message.console_log_chunk.CopyFrom(chunk)

    from control_plane.management import _InboundStreamState

    await service._receive_inference_node_messages(
        _messages(message),
        _ContextStub(),
        _InboundStreamState(
            inference_node_hello=pb.NodeHello(inference_node_id=str(node_id)),
            inference_node_id=node_id,
            inference_node_session_id=session_id,
            outbound=asyncio.Queue(),
            inbound_payload_tasks=set(),
            session_lease_expires_at_monotonic=0.0,
        ),
    )

    assert len(ingester.calls) == 1
    call = ingester.calls[0]
    assert call["inference_node_id"] == node_id
    assert call["inference_node_session_id"] == session_id
    assert call["console_log_chunk"].console_log_stream_id == str(stream_id)
    assert call["occurred_at"] == _OCCURRED_AT


async def test_a_run_whose_start_was_never_seen_answers_no_started_at(
    tmp_path,
) -> None:
    """A row created by the terminal chunk carries the finish's moment as its
    ordering placeholder; the state says the start was not observed, so no
    reader answers a zero-duration run as if a start had been seen."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "late-finish.sqlite")
    node_id = uuid.UUID(int=1)
    await add_connected_inference_node(sessions, node_id)
    stream_id = uuid.uuid4()
    record = ConsoleLogChunkRecord(
        console_log_stream_id=stream_id,
        inference_node_id=node_id,
        console_log_source="INFERENCE_SERVICE_REPLICA_DEPLOYMENT",
        operation_reference="op-1",
        sequence=9,
        lines=["done"],
        omitted_line_count=0,
        output_source="",
        stream_started=False,
        stream_finished="CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED",
        occurred_at=datetime.now(UTC),
        cp_backend_instance_id=uuid.uuid4(),
    )
    async with sessions() as session:
        await finish_console_log_stream(session, record)
        await session.commit()
        state = await read_console_log_stream_state(session, stream_id)
    assert state.exists is True
    assert state.start_observed is False
    assert state.started_at is None
    assert state.outcome == "CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED"
    await engine.dispose()
