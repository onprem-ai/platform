"""The console log archive (docs/proposals/console-log-follow.md, "The console log archive").

On a finished stream the instance holding the node's management stream asks for the
log file, the node uploads it over ByteStream, and the completion is verified, stored in
object storage, and written on the registry row -- or, when the node cannot send it or
the bytes do not verify, the row keeps no archive and says why in operator words. The
tests drive the production coordinator, registry, ByteStream servicer, and management
service against SQLite, the in-memory document store and the shared fake Redis.
"""

import asyncio
import hashlib
import tempfile
import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path

import grpc
import pytest
from sqlalchemy import update

from control_plane.console_logs.archive import (
    CONSOLE_LOG_ARCHIVE_NOT_REQUESTED_REASON,
    CONSOLE_LOG_ARCHIVE_RETENTION_REASON,
    CONSOLE_LOG_ARCHIVE_UNAVAILABLE_CODE,
    ConsoleLogArchiveCoordinator,
    console_log_archive_object_key,
)
from control_plane.console_logs.buffer import ConsoleLogBuffer
from control_plane.console_logs.bus import ConsoleLogBus
from control_plane.console_logs.domain import (
    CONSOLE_LOG_OUTPUT_SOURCE_MAXIMUM_CHARACTERS,
    ConsoleLogChunkRecord,
    ConsoleLogStreamState,
    console_log_chunk_record_from_protobuf,
)
from control_plane.console_logs.ingest import ConsoleLogIngester
from control_plane.deployment_plan_transfers import DeploymentPlanTransfers
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.file_transfers.bytestream_server import ByteStreamServicer
from control_plane.file_transfers.domain import (
    CONSOLE_LOG_ARCHIVE_DEADLINE_REASON,
    CONSOLE_LOG_ARCHIVE_MAXIMUM_BYTES,
    CONSOLE_LOG_ARCHIVE_RESOURCE_NAME_GRAMMAR,
    RESOURCE_NAME_GRAMMAR,
    ConsoleLogArchiveResource,
    parse_inference_node_upload_resource,
)
from control_plane.file_transfers.registry import FileTransferRegistry
from control_plane.management import InferenceManagementService, _InboundStreamState
from control_plane.models import ConsoleLogStreamRow
from onprem_ai.platform.v1 import bytestream_pb2 as bs
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.observed_progress_test_support import FakePubsub, FakeRedis
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

_OCCURRED_AT = datetime(2026, 9, 27, 12, tzinfo=UTC)
#: Words that name internal components and must never reach an operator.
INTERNAL_WORDS = (
    "management stream",
    "lifecycle manager",
    "ByteStream",
    "registry",
    "Redis",
    "coordinator",
    "bus",
    "file transfer",
)


def assert_operator_words(message: str) -> None:
    for word in INTERNAL_WORDS:
        assert word.lower() not in message.lower(), f"{word!r} reached: {message}"


class _Aborted(Exception):
    def __init__(self, code: grpc.StatusCode, detail: str) -> None:
        super().__init__(f"{code}: {detail}")
        self.code = code
        self.detail = detail


class _ContextStub:
    async def abort(self, code: grpc.StatusCode, detail: str) -> None:
        raise _Aborted(code, detail)


async def _requests(*requests: bs.WriteRequest):
    for request in requests:
        yield request


class _DesiredStateBuilderStub:
    async def build(self, inference_node_id: uuid.UUID, **_kwargs) -> pb.DesiredState:
        desired_state = pb.DesiredState(
            inference_node_id=str(inference_node_id),
            desired_state_revision=1,
            connections=pb.ConnectionSpec(),
        )
        desired_state.created_at.GetCurrentTime()
        return desired_state


class ArchiveHarness:
    def __init__(self, tmp_path: Path, sessions, inference_node_id, session_id) -> None:
        self.tmp_path = tmp_path
        self.sessions = sessions
        self.inference_node_id: uuid.UUID = inference_node_id
        self.inference_node_session_id: uuid.UUID = session_id
        self.redis = FakeRedis()
        self.bus = ConsoleLogBus(self.redis)
        self.object_store = MemoryDocumentObjectStore()
        self.registry = FileTransferRegistry()
        self.coordinator = ConsoleLogArchiveCoordinator(
            sessions,
            document_object_store=self.object_store,
            console_log_bus=self.bus,
            registry=self.registry,
        )
        self.ingester = ConsoleLogIngester(sessions, ConsoleLogBuffer(self.redis), self.bus)
        self.service = InferenceManagementService(
            desired_state_builder=_DesiredStateBuilderStub(),
            console_log_ingester=self.ingester,
            console_log_archive_coordinator=self.coordinator,
        )
        self.outbound: asyncio.Queue[pb.ControlPlaneMessage | None] = asyncio.Queue()
        self.service._connected_streams[inference_node_id] = self.outbound
        self.state = _InboundStreamState(
            inference_node_hello=pb.NodeHello(inference_node_id=str(inference_node_id)),
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            outbound=self.outbound,
            inbound_payload_tasks=set(),
            session_lease_expires_at_monotonic=0.0,
        )
        self.servicer = ByteStreamServicer(
            self.registry,
            inference_node_is_connected=lambda _inference_node_id: True,
            fail_transfer=self._unexpected_error_report_failure,
            deployment_plan_transfers=DeploymentPlanTransfers(),
            document_object_store=self.object_store,
            fail_console_log_archive=self.coordinator.fail_console_log_archive,
        )

    async def _unexpected_error_report_failure(self, file_transfer_id: str, reason: str) -> None:
        raise AssertionError(f"an archive failed through the error report path: {reason}")

    async def drain_payload_tasks(self) -> None:
        """Join the per-payload tasks the management service spawned (no sleeps)."""
        while self.state.inbound_payload_tasks:
            await asyncio.gather(*list(self.state.inbound_payload_tasks))

    def sent_file_transfer_requests(self) -> list[pb.FileTransferRequest]:
        sent: list[pb.FileTransferRequest] = []
        while not self.outbound.empty():
            message = self.outbound.get_nowait()
            if message is not None and message.WhichOneof("payload") == "file_transfer_request":
                sent.append(message.file_transfer_request)
        return sent

    async def receive_chunk(self, chunk: pb.ConsoleLogChunk) -> None:
        message = pb.InferenceNodeMessage(message_id=str(uuid.uuid4()))
        message.sent_at.FromDatetime(_OCCURRED_AT)
        message.console_log_chunk.CopyFrom(chunk)
        await self.service._receive_inbound_message(message, _ContextStub(), self.state)
        await self.drain_payload_tasks()

    async def receive_completion(self, completed: pb.FileTransferCompleted) -> None:
        message = pb.InferenceNodeMessage(message_id=str(uuid.uuid4()))
        message.file_transfer_completed.CopyFrom(completed)
        await self.service._receive_inbound_message(message, _ContextStub(), self.state)
        await self.drain_payload_tasks()

    async def upload(self, resource_name: str, data: bytes) -> bs.WriteResponse:
        return await self.servicer.Write(
            _requests(
                bs.WriteRequest(
                    resource_name=resource_name, write_offset=0, data=data, finish_write=True
                )
            ),
            _ContextStub(),
        )

    async def row(self, console_log_stream_id: uuid.UUID) -> ConsoleLogStreamRow | None:
        async with self.sessions() as session:
            return await session.get(ConsoleLogStreamRow, str(console_log_stream_id))


@pytest.fixture
async def harness(tmp_path, monkeypatch):
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "archive.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    try:
        yield ArchiveHarness(tmp_path, sessions, inference_node_id, session_id)
    finally:
        await engine.dispose()


def _chunk(
    harness: ArchiveHarness,
    console_log_stream_id: uuid.UUID,
    *,
    sequence: int,
    finished: int = pb.CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED,
    source: int = pb.CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_DEPLOYMENT,
    output_source: str = "",
) -> pb.ConsoleLogChunk:
    return pb.ConsoleLogChunk(
        console_log_stream_id=str(console_log_stream_id),
        inference_node_id=str(harness.inference_node_id),
        console_log_source=source,
        operation_reference="___probe___-replica",
        sequence=sequence,
        lines=[f"line {sequence}"],
        stream_started=sequence == 1,
        stream_finished=finished,
        output_source=output_source,
    )


async def _finish_stream(
    harness: ArchiveHarness,
    *,
    source: int = pb.CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_DEPLOYMENT,
) -> uuid.UUID:
    console_log_stream_id = uuid.uuid4()
    await harness.receive_chunk(_chunk(harness, console_log_stream_id, sequence=1, source=source))
    await harness.receive_chunk(
        _chunk(
            harness,
            console_log_stream_id,
            sequence=2,
            finished=pb.CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED,
            source=source,
        )
    )
    return console_log_stream_id


def _completed(
    request: pb.FileTransferRequest, data: bytes, *, sha256: str | None = None
) -> pb.FileTransferCompleted:
    return pb.FileTransferCompleted(
        file_transfer_id=request.file_transfer_id,
        resource_name=request.resource_name,
        byte_size=len(data),
        sha256=sha256 if sha256 is not None else hashlib.sha256(data).hexdigest(),
    )


def _published_states(harness: ArchiveHarness) -> list[dict]:
    import json

    states = []
    for _channel, payload in harness.redis.published_messages:
        envelope = json.loads(payload)
        if envelope["console_log_notification_kind"] == "console_log_stream_state":
            states.append(envelope["console_log_stream_state"])
    return states


# ======================================================================
# The request on the terminal chunk
# ======================================================================


async def test_the_terminal_chunk_requests_the_archive_once(harness: ArchiveHarness) -> None:
    console_log_stream_id = await _finish_stream(harness)

    [request] = harness.sent_file_transfer_requests()
    assert request.resource_name == (
        f"inference-nodes/{harness.inference_node_id}/console-log-archives/"
        f"{console_log_stream_id}/console.log"
    )
    assert request.direction == pb.FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE
    assert request.deadline.ToDatetime(tzinfo=UTC) > datetime.now(UTC)

    # The terminal chunk re-sent after a redial: the transfer is open, nothing again.
    await harness.receive_chunk(
        _chunk(
            harness,
            console_log_stream_id,
            sequence=2,
            finished=pb.CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED,
        )
    )
    assert harness.sent_file_transfer_requests() == []


async def test_a_stream_that_already_has_an_archive_is_not_requested_again(
    harness: ArchiveHarness,
) -> None:
    console_log_stream_id = await _finish_stream(harness)
    [request] = harness.sent_file_transfer_requests()
    data = b"first line\nlast line\n"
    await harness.upload(request.resource_name, data)
    await harness.receive_completion(_completed(request, data))

    await harness.receive_chunk(
        _chunk(
            harness,
            console_log_stream_id,
            sequence=2,
            finished=pb.CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED,
        )
    )
    assert harness.sent_file_transfer_requests() == []


async def test_a_followed_stream_is_never_archived(harness: ArchiveHarness) -> None:
    await _finish_stream(harness, source=pb.CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_OUTPUT)

    assert harness.sent_file_transfer_requests() == []
    assert harness.registry.open_console_log_archive_file_transfer_ids() == []


async def test_a_stopped_outcome_is_terminal(harness: ArchiveHarness) -> None:
    console_log_stream_id = uuid.uuid4()
    await harness.receive_chunk(
        _chunk(
            harness,
            console_log_stream_id,
            sequence=1,
            finished=pb.CONSOLE_LOG_STREAM_OUTCOME_STOPPED,
            source=pb.CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_OUTPUT,
        )
    )
    row = await harness.row(console_log_stream_id)
    assert row is not None
    assert row.outcome == "CONSOLE_LOG_STREAM_OUTCOME_STOPPED"
    assert row.console_log_source == "CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_OUTPUT"


async def test_a_request_the_node_never_received_records_why(harness: ArchiveHarness) -> None:
    # The node's stream ends between the terminal chunk and the request.
    del harness.service._connected_streams[harness.inference_node_id]
    console_log_stream_id = await _finish_stream(harness)

    row = await harness.row(console_log_stream_id)
    assert row is not None
    assert row.archive_object_key is None
    assert row.archive_unavailable_reason == CONSOLE_LOG_ARCHIVE_NOT_REQUESTED_REASON
    assert harness.registry.open_console_log_archive_file_transfer_ids() == []
    assert_operator_words(CONSOLE_LOG_ARCHIVE_NOT_REQUESTED_REASON)


# ======================================================================
# Upload and completion
# ======================================================================


async def test_an_uploaded_archive_is_verified_stored_and_written_on_the_row(
    harness: ArchiveHarness,
) -> None:
    console_log_stream_id = await _finish_stream(harness)
    [request] = harness.sent_file_transfer_requests()
    data = b"Pulling image\nStarting engine\nReady\n"

    response = await harness.upload(request.resource_name, data)
    assert response.committed_size == len(data)
    await harness.receive_completion(_completed(request, data))

    object_key = console_log_archive_object_key(console_log_stream_id)
    assert object_key == f"console-log-archives/{console_log_stream_id}/console.log"
    assert await harness.object_store.read_object(object_key) == data
    row = await harness.row(console_log_stream_id)
    assert row is not None
    assert row.archive_object_key == object_key
    assert row.archive_byte_size == len(data)
    assert row.archive_sha256 == hashlib.sha256(data).hexdigest()
    assert row.archive_unavailable_reason is None
    # The staged bytes are gone and the transfer closed.
    assert list((harness.tmp_path / "onprem-ai-file-transfers").iterdir()) == []
    assert harness.registry.open_console_log_archive_file_transfer_ids() == []
    # Every instance's subscribers learn the archive landed, through the bus.
    [state] = _published_states(harness)
    assert state["console_log_stream_id"] == str(console_log_stream_id)
    assert state["archive_object_key"] == object_key
    assert state["archive_sha256"] == hashlib.sha256(data).hexdigest()


async def test_a_node_that_no_longer_holds_the_file_leaves_no_archive_with_its_reason(
    harness: ArchiveHarness,
) -> None:
    console_log_stream_id = await _finish_stream(harness)
    [request] = harness.sent_file_transfer_requests()
    node_reason = (
        "The console log was removed by the inference node's own clean-up; the next "
        "run is archived as usual."
    )
    await harness.receive_completion(
        pb.FileTransferCompleted(
            file_transfer_id=request.file_transfer_id,
            resource_name=request.resource_name,
            error=pb.ErrorDetail(
                code=CONSOLE_LOG_ARCHIVE_UNAVAILABLE_CODE, message=node_reason
            ),
        )
    )

    row = await harness.row(console_log_stream_id)
    assert row is not None
    assert row.archive_object_key is None
    assert row.archive_unavailable_reason == node_reason
    [state] = _published_states(harness)
    assert state["archive_unavailable_reason"] == node_reason


async def test_another_node_error_keeps_its_code_and_message(harness: ArchiveHarness) -> None:
    console_log_stream_id = await _finish_stream(harness)
    [request] = harness.sent_file_transfer_requests()
    await harness.receive_completion(
        pb.FileTransferCompleted(
            file_transfer_id=request.file_transfer_id,
            resource_name=request.resource_name,
            error=pb.ErrorDetail(code="disk-read-failed", message="Input/output error"),
        )
    )
    row = await harness.row(console_log_stream_id)
    assert row is not None
    assert row.archive_unavailable_reason is not None
    assert "disk-read-failed" in row.archive_unavailable_reason
    assert "Input/output error" in row.archive_unavailable_reason


async def test_a_checksum_mismatch_keeps_nothing_and_says_why(harness: ArchiveHarness) -> None:
    console_log_stream_id = await _finish_stream(harness)
    [request] = harness.sent_file_transfer_requests()
    data = b"line one\n"
    await harness.upload(request.resource_name, data)
    await harness.receive_completion(_completed(request, data, sha256="0" * 64))

    row = await harness.row(console_log_stream_id)
    assert row is not None
    assert row.archive_object_key is None
    reason = row.archive_unavailable_reason
    assert reason is not None
    assert "does not match the inference node's checksum" in reason
    assert "0" * 64 in reason
    assert_operator_words(reason)
    assert await harness.object_store.list_keys_with_sizes("console-log-archives/") == {}
    assert list((harness.tmp_path / "onprem-ai-file-transfers").iterdir()) == []


async def test_a_size_mismatch_keeps_nothing_and_says_why(harness: ArchiveHarness) -> None:
    console_log_stream_id = await _finish_stream(harness)
    [request] = harness.sent_file_transfer_requests()
    data = b"line one\n"
    await harness.upload(request.resource_name, data)
    completed = _completed(request, data)
    completed.byte_size = len(data) + 5
    await harness.receive_completion(completed)

    row = await harness.row(console_log_stream_id)
    assert row is not None
    assert row.archive_object_key is None
    assert f"reported {len(data) + 5} bytes" in (row.archive_unavailable_reason or "")


async def test_a_deadline_leaves_no_archive_and_deletes_the_staged_bytes(
    harness: ArchiveHarness,
) -> None:
    console_log_stream_id = await _finish_stream(harness)
    [request] = harness.sent_file_transfer_requests()
    transfer = harness.registry.console_log_archive_by_file_transfer_id(
        request.file_transfer_id
    )
    assert transfer is not None
    transfer.deadline = datetime.now(UTC) - timedelta(seconds=1)

    await harness.coordinator.sweep_deadlines()

    row = await harness.row(console_log_stream_id)
    assert row is not None
    assert row.archive_unavailable_reason == CONSOLE_LOG_ARCHIVE_DEADLINE_REASON
    assert harness.registry.open_console_log_archive_file_transfer_ids() == []
    assert_operator_words(CONSOLE_LOG_ARCHIVE_DEADLINE_REASON)
    assert "Servers" in CONSOLE_LOG_ARCHIVE_DEADLINE_REASON


async def test_an_upload_over_the_archive_cap_is_refused(harness: ArchiveHarness) -> None:
    console_log_stream_id = await _finish_stream(harness)
    [request] = harness.sent_file_transfer_requests()
    transfer = harness.registry.console_log_archive_by_file_transfer_id(
        request.file_transfer_id
    )
    assert transfer is not None
    transfer.committed_size = CONSOLE_LOG_ARCHIVE_MAXIMUM_BYTES

    with pytest.raises(_Aborted) as aborted:
        await harness.servicer.Write(
            _requests(
                bs.WriteRequest(
                    resource_name=request.resource_name,
                    write_offset=CONSOLE_LOG_ARCHIVE_MAXIMUM_BYTES,
                    data=b"x",
                )
            ),
            _ContextStub(),
        )
    assert aborted.value.code is grpc.StatusCode.RESOURCE_EXHAUSTED
    assert "64 MiB" in aborted.value.detail
    row = await harness.row(console_log_stream_id)
    assert row is not None
    assert "64 MiB" in (row.archive_unavailable_reason or "")


async def test_an_upload_for_an_archive_nobody_asked_for_is_not_found(
    harness: ArchiveHarness,
) -> None:
    resource_name = (
        f"inference-nodes/{harness.inference_node_id}/console-log-archives/"
        f"{uuid.uuid4()}/console.log"
    )
    with pytest.raises(_Aborted) as aborted:
        await harness.upload(resource_name, b"x")
    assert aborted.value.code is grpc.StatusCode.NOT_FOUND


def test_the_resource_grammar_parses_both_kinds_and_names_both_on_refusal() -> None:
    inference_node_id = uuid.uuid4()
    console_log_stream_id = uuid.uuid4()
    parsed = parse_inference_node_upload_resource(
        f"inference-nodes/{inference_node_id}/console-log-archives/"
        f"{console_log_stream_id}/console.log"
    )
    assert isinstance(parsed, ConsoleLogArchiveResource)
    assert parsed.console_log_stream_id == console_log_stream_id
    with pytest.raises(ValueError) as refusal:
        parse_inference_node_upload_resource("inference-nodes/x/something/else")
    assert RESOURCE_NAME_GRAMMAR in str(refusal.value)
    assert CONSOLE_LOG_ARCHIVE_RESOURCE_NAME_GRAMMAR in str(refusal.value)
    with pytest.raises(ValueError):
        ConsoleLogArchiveResource.parse(
            f"inference-nodes/{inference_node_id}/console-log-archives/not-a-uuid/console.log"
        )


# ======================================================================
# Retention
# ======================================================================


async def test_retention_keeps_the_newest_archives_and_clears_the_rest(
    harness: ArchiveHarness,
) -> None:
    harness.coordinator._retention_count = 2
    stream_ids: list[uuid.UUID] = []
    for index in range(3):
        console_log_stream_id = await _finish_stream(harness)
        # Distinct finish moments, oldest first.
        async with harness.sessions() as session:
            await session.execute(
                update(ConsoleLogStreamRow)
                .where(ConsoleLogStreamRow.console_log_stream_id == str(console_log_stream_id))
                .values(finished_at=_OCCURRED_AT + timedelta(minutes=index))
            )
            await session.commit()
        [request] = harness.sent_file_transfer_requests()
        data = f"run {index}\n".encode()
        await harness.upload(request.resource_name, data)
        await harness.receive_completion(_completed(request, data))
        stream_ids.append(console_log_stream_id)

    oldest = await harness.row(stream_ids[0])
    assert oldest is not None
    assert oldest.archive_object_key is None
    assert oldest.archive_unavailable_reason == CONSOLE_LOG_ARCHIVE_RETENTION_REASON
    stored = await harness.object_store.list_keys_with_sizes("console-log-archives/")
    assert sorted(stored) == sorted(f"{stream_id}/console.log" for stream_id in stream_ids[1:])
    for kept in stream_ids[1:]:
        row = await harness.row(kept)
        assert row is not None and row.archive_object_key is not None
    assert "newest 1000 console logs" in CONSOLE_LOG_ARCHIVE_RETENTION_REASON


# ======================================================================
# output_source and the bus's stream state
# ======================================================================


def test_output_source_reaches_the_record_and_is_capped() -> None:
    record = console_log_chunk_record_from_protobuf(
        pb.ConsoleLogChunk(
            console_log_stream_id=str(uuid.uuid4()),
            inference_node_id=str(uuid.uuid4()),
            sequence=1,
            lines=["hello"],
            output_source="vllm",
        ),
        occurred_at=_OCCURRED_AT,
        cp_backend_instance_id=uuid.UUID(int=1),
    )
    assert record.output_source == "vllm"
    assert record.model_dump(mode="json")["output_source"] == "vllm"
    long_record = console_log_chunk_record_from_protobuf(
        pb.ConsoleLogChunk(
            console_log_stream_id=str(uuid.uuid4()),
            inference_node_id=str(uuid.uuid4()),
            sequence=1,
            output_source="x" * 1000,
        ),
        occurred_at=_OCCURRED_AT,
        cp_backend_instance_id=uuid.UUID(int=1),
    )
    assert len(long_record.output_source) == CONSOLE_LOG_OUTPUT_SOURCE_MAXIMUM_CHARACTERS


async def test_output_source_travels_through_the_buffer_and_the_bus(
    harness: ArchiveHarness,
) -> None:
    console_log_stream_id = uuid.uuid4()
    await harness.receive_chunk(
        _chunk(harness, console_log_stream_id, sequence=1, output_source="engine")
    )
    [replayed] = await ConsoleLogBuffer(harness.redis).read_from(console_log_stream_id)
    assert replayed.output_source == "engine"
    import json

    [(_, payload)] = harness.redis.published_messages
    assert json.loads(payload)["console_log_chunk"]["output_source"] == "engine"


class _SignallingRedis(FakeRedis):
    """The shared fake, plus a signal the test awaits: the subscription is armed."""

    def __init__(self) -> None:
        super().__init__()
        self.subscribed = asyncio.Event()

    def pubsub(self) -> FakePubsub:
        redis = self

        class _Pubsub(FakePubsub):
            async def subscribe(self, channel: str) -> None:
                await super().subscribe(channel)
                redis.subscribed.set()

        return _Pubsub(self)


async def test_the_bus_carries_chunks_and_stream_states_to_every_subscriber() -> None:
    redis = _SignallingRedis()
    bus = ConsoleLogBus(redis)
    console_log_stream_id = uuid.uuid4()
    subscribed = bus.subscribe()
    first = asyncio.ensure_future(anext(subscribed))
    await redis.subscribed.wait()
    chunk = ConsoleLogChunkRecord(
        console_log_stream_id=console_log_stream_id,
        inference_node_id=uuid.uuid4(),
        console_log_source="CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_OUTPUT",
        operation_reference="",
        sequence=1,
        lines=["a"],
        stream_started=True,
        stream_finished=None,
        omitted_line_count=0,
        output_source="vllm",
        occurred_at=_OCCURRED_AT,
        cp_backend_instance_id=uuid.UUID(int=1),
    )
    state = ConsoleLogStreamState(
        console_log_stream_id=console_log_stream_id,
        exists=True,
        archive_object_key="console-log-archives/x/console.log",
        archive_byte_size=3,
        archive_sha256="a" * 64,
    )
    await bus.publish(chunk)
    await bus.publish_stream_state(state)
    received = [
        await asyncio.wait_for(first, timeout=2.0),
        await asyncio.wait_for(anext(subscribed), timeout=2.0),
    ]
    await subscribed.aclose()
    assert received == [chunk, state]


async def test_the_forwarder_emits_stream_states_and_chunks(tmp_path, monkeypatch) -> None:
    from control_plane.config import settings

    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane import main

    emitted: list[tuple[str, object]] = []

    async def _emit_chunk(_server, record) -> None:
        emitted.append(("chunk", record))

    async def _emit_state(_server, state) -> None:
        emitted.append(("state", state))

    monkeypatch.setattr(main, "emit_console_log_chunk", _emit_chunk)
    monkeypatch.setattr(main, "emit_console_log_stream_state", _emit_state)
    state = ConsoleLogStreamState(console_log_stream_id=uuid.uuid4(), exists=True)

    class _Bus:
        async def subscribe(self):
            yield state
            raise asyncio.CancelledError

    with pytest.raises(asyncio.CancelledError):
        await main._forward_console_log_chunks(_Bus())  # type: ignore[arg-type]
    assert emitted == [("state", state)]



# ======================================================================
# A deployment stream whose node process died (#349)
# ======================================================================


async def _start_stream(harness: ArchiveHarness) -> uuid.UUID:
    console_log_stream_id = uuid.uuid4()
    await harness.receive_chunk(_chunk(harness, console_log_stream_id, sequence=1))
    return console_log_stream_id


async def _receive_snapshot(
    harness: ArchiveHarness, *, names: list[uuid.UUID], observed_at: datetime
) -> None:
    snapshot = pb.NodeSnapshot(
        inference_node_id=str(harness.inference_node_id),
        inference_service_replicas=[
            pb.InferenceServiceReplicaStatus(
                inference_service_replica_id=f"___probe___-replica-{index}",
                console_log_stream_id=str(console_log_stream_id),
            )
            for index, console_log_stream_id in enumerate(names)
        ],
    )
    snapshot.observed_at.FromDatetime(observed_at)
    message = pb.InferenceNodeMessage(message_id=str(uuid.uuid4()))
    message.snapshot.CopyFrom(snapshot)
    await harness.service._receive_inbound_message(message, _ContextStub(), harness.state)
    await harness.drain_payload_tasks()


_LATER = _OCCURRED_AT + timedelta(minutes=5)


async def test_a_stream_the_next_snapshot_no_longer_names_ends_interrupted_and_is_archived(
    harness: ArchiveHarness,
) -> None:
    # The node process died mid-deployment: its successor runs the replica again under
    # a new stream (or adopted it with none), so the snapshot names another id.
    cut_short = await _start_stream(harness)
    successor = await _start_stream(harness)

    await _receive_snapshot(harness, names=[successor], observed_at=_LATER)

    row = await harness.row(cut_short)
    assert row is not None
    assert row.outcome == "CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED"
    assert row.finished_at is not None
    still_running = await harness.row(successor)
    assert still_running is not None and still_running.finished_at is None
    # The log file is still on the node: it is asked for like any finished stream's.
    [request] = harness.sent_file_transfer_requests()
    assert str(cut_short) in request.resource_name
    # Every viewer learns the stream ended.
    [state] = _published_states(harness)
    assert state["console_log_stream_id"] == str(cut_short)
    assert state["outcome"] == "CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED"

    # The archive lands, and the stream is readable.
    data = b"Loading weights\n"
    await harness.upload(request.resource_name, data)
    await harness.receive_completion(_completed(request, data))
    archived = await harness.row(cut_short)
    assert archived is not None and archived.archive_object_key is not None


async def test_a_stream_the_snapshot_names_keeps_running(harness: ArchiveHarness) -> None:
    running = await _start_stream(harness)

    await _receive_snapshot(harness, names=[running], observed_at=_LATER)

    row = await harness.row(running)
    assert row is not None and row.finished_at is None and row.outcome is None
    assert harness.sent_file_transfer_requests() == []


async def test_a_stream_that_started_after_the_snapshot_was_observed_keeps_running(
    harness: ArchiveHarness,
) -> None:
    # The snapshot was built before the stream existed and arrived after its first chunk.
    younger = await _start_stream(harness)

    await _receive_snapshot(harness, names=[], observed_at=_OCCURRED_AT - timedelta(seconds=1))

    row = await harness.row(younger)
    assert row is not None and row.finished_at is None


async def test_a_snapshot_never_touches_other_kinds_of_stream_or_finished_ones(
    harness: ArchiveHarness,
) -> None:
    update_stream = uuid.uuid4()
    await harness.receive_chunk(
        _chunk(
            harness, update_stream, sequence=1, source=pb.CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE
        )
    )
    finished = await _finish_stream(harness)
    harness.sent_file_transfer_requests()

    await _receive_snapshot(harness, names=[], observed_at=_LATER)

    update_row = await harness.row(update_stream)
    assert update_row is not None and update_row.finished_at is None
    finished_row = await harness.row(finished)
    assert finished_row is not None
    assert finished_row.outcome == "CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED"
    assert harness.sent_file_transfer_requests() == []


async def test_a_terminal_chunk_that_still_arrives_finishes_the_stream_with_its_outcome(
    harness: ArchiveHarness,
) -> None:
    # A living process whose terminal chunk waited in its send window: the chunk's
    # own outcome is the truth, and the archive is not asked for twice.
    console_log_stream_id = await _start_stream(harness)
    await _receive_snapshot(harness, names=[], observed_at=_LATER)
    harness.sent_file_transfer_requests()

    await harness.receive_chunk(
        _chunk(
            harness,
            console_log_stream_id,
            sequence=2,
            finished=pb.CONSOLE_LOG_STREAM_OUTCOME_FAILED,
        )
    )

    row = await harness.row(console_log_stream_id)
    assert row is not None and row.outcome == "CONSOLE_LOG_STREAM_OUTCOME_FAILED"
    assert harness.sent_file_transfer_requests() == []
