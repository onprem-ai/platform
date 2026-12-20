"""The control plane's heartbeat confirms the node's event streams while the stream stays up.

The inference node counts an event as delivered only on the control plane's word: the
highest sequence of each event stream the control plane holds. ``ControlHello`` states
it at the handshake. Without a second statement, an event sent after the handshake
stays undelivered on the node's books for as long as the connection lasts, and its age
reads as a stream that stopped (the alerts InferenceNodeEventsDelayed and
InferenceNodeEventsStuck fired for a healthy node). So every heartbeat carries the same
three sequences, read again from the database after each event this stream handled:
never taken from the event itself, never ahead of what a handshake would say, and never
read in the heartbeat loop.
"""

import asyncio
import uuid
from unittest.mock import AsyncMock

import pytest

from control_plane import management
from control_plane.inference_nodes import InferenceNodeEventSequences
from control_plane.management import InferenceManagementService
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.test_management_desired_state import _DesiredStateBuilderStub
from tests.control_plane.test_management_stream_heartbeat import (
    INTERVAL,
    _Clock,
    _HeartbeatTicks,
    _next_payload,
    _Node,
    _RecordingContext,
)


class _HeldEvents:
    """What the control plane's database holds of one node's event streams, and the
    two things the service does with it: store a replica event, read the sequences."""

    def __init__(self, held: InferenceNodeEventSequences) -> None:
        self.held = held
        self.reads = 0
        self.read = asyncio.Event()
        self.read_failure: Exception | None = None
        self.store_failure: Exception | None = None
        self.stores_the_event = True

    async def record_inference_service_replica_event(self, **kwargs) -> None:
        if self.store_failure is not None:
            raise self.store_failure
        if self.stores_the_event:
            event: pb.InferenceServiceReplicaEvent = kwargs["inference_service_replica_event"]
            self.held = self.held.model_copy(
                update={"inference_service_replica_events": int(event.event_sequence)}
            )

    async def latest_inference_node_event_sequences(
        self, inference_node_id: uuid.UUID
    ) -> InferenceNodeEventSequences:
        self.reads += 1
        self.read.set()
        if self.read_failure is not None:
            raise self.read_failure
        return self.held


def _service(
    ticks: _HeartbeatTicks, held: _HeldEvents | None
) -> InferenceManagementService:
    registry = None
    if held is not None:
        registry = AsyncMock()
        registry.record_inference_service_replica_event = (
            held.record_inference_service_replica_event
        )
    return InferenceManagementService(
        inference_node_registry=registry,
        desired_state_builder=_DesiredStateBuilderStub(),
        inference_node_event_cursor_reader=(
            held.latest_inference_node_event_sequences if held is not None else None
        ),
        heartbeat_interval_seconds=INTERVAL,
        wait_for_next_heartbeat=ticks.wait,
        monotonic_clock=_Clock(),
    )


def _replica_event(event_sequence: int) -> pb.InferenceNodeMessage:
    return pb.InferenceNodeMessage(
        event=pb.NodeEvent(
            event_id=f"event-{event_sequence}",
            inference_service_replica_event=pb.InferenceServiceReplicaEvent(
                event_id=f"event-{event_sequence}",
                event_sequence=event_sequence,
                inference_service_replica_id="replica-1",
                kind="phase-changed",
            ),
        )
    )


async def _next_heartbeat(stream, ticks: _HeartbeatTicks) -> pb.ManagementStreamHeartbeat:
    await ticks.tick()
    return (await _next_payload(stream, "management_stream_heartbeat")).management_stream_heartbeat


def _sequences(heartbeat: pb.ManagementStreamHeartbeat) -> tuple[int, int, int]:
    return (
        heartbeat.last_received_inference_service_replica_event_sequence,
        heartbeat.last_received_error_report_event_sequence,
        heartbeat.last_received_software_update_event_sequence,
    )


async def _send_and_wait_for_the_read(
    node: _Node, held: _HeldEvents, message: pb.InferenceNodeMessage
) -> None:
    held.read.clear()
    node.outbound.put_nowait(message)
    await asyncio.wait_for(held.read.wait(), timeout=5)
    # The read's answer is taken by the handler before it next gives up control.
    await asyncio.sleep(0)


@pytest.fixture
def error_reports(monkeypatch: pytest.MonkeyPatch) -> AsyncMock:
    recorded = AsyncMock()
    monkeypatch.setattr(management, "record_error_report", recorded)
    return recorded


@pytest.mark.asyncio
async def test_a_heartbeat_carries_the_sequences_the_hello_stated() -> None:
    ticks = _HeartbeatTicks()
    held = _HeldEvents(
        InferenceNodeEventSequences(
            inference_service_replica_events=5, error_reports=2, software_updates=1
        )
    )
    node = _Node(uuid.uuid4())
    stream = _service(ticks, held).Connect(node.messages(), _RecordingContext())

    hello = (await anext(stream)).hello
    assert hello.last_received_inference_service_replica_event_sequence == 5
    heartbeat = await _next_heartbeat(stream, ticks)
    assert _sequences(heartbeat) == (5, 2, 1)
    assert held.reads == 1, "a heartbeat reads nothing: the handshake's read is the only one"
    node.outbound.put_nowait(None)


@pytest.mark.asyncio
async def test_an_event_stored_while_the_stream_stays_up_is_confirmed_by_the_next_heartbeat() -> (
    None
):
    ticks = _HeartbeatTicks()
    held = _HeldEvents(InferenceNodeEventSequences(inference_service_replica_events=5))
    node = _Node(uuid.uuid4())
    stream = _service(ticks, held).Connect(node.messages(), _RecordingContext())
    assert (await anext(stream)).WhichOneof("payload") == "hello"
    assert _sequences(await _next_heartbeat(stream, ticks)) == (5, 0, 0)

    await _send_and_wait_for_the_read(node, held, _replica_event(6))

    assert _sequences(await _next_heartbeat(stream, ticks)) == (6, 0, 0)
    # No handshake in between, and no read without an event: the heartbeats that
    # follow repeat the sequence.
    reads = held.reads
    assert _sequences(await _next_heartbeat(stream, ticks)) == (6, 0, 0)
    assert held.reads == reads
    node.outbound.put_nowait(None)


@pytest.mark.asyncio
async def test_an_event_the_control_plane_did_not_store_is_never_confirmed() -> None:
    """A handler may hold an event back without raising (a session that is no longer
    the node's active one). The heartbeat states what the database holds, so the node
    keeps counting that event as undelivered: the sequence is never taken from the
    event."""
    ticks = _HeartbeatTicks()
    held = _HeldEvents(InferenceNodeEventSequences(inference_service_replica_events=5))
    held.stores_the_event = False
    node = _Node(uuid.uuid4())
    stream = _service(ticks, held).Connect(node.messages(), _RecordingContext())
    assert (await anext(stream)).WhichOneof("payload") == "hello"

    await _send_and_wait_for_the_read(node, held, _replica_event(6))

    assert _sequences(await _next_heartbeat(stream, ticks)) == (5, 0, 0)
    node.outbound.put_nowait(None)


@pytest.mark.asyncio
async def test_an_event_the_control_plane_could_not_process_is_never_confirmed(
    error_reports: AsyncMock,
) -> None:
    ticks = _HeartbeatTicks()
    held = _HeldEvents(InferenceNodeEventSequences(inference_service_replica_events=5))
    held.store_failure = ValueError("no column holds this phase")
    reported = asyncio.Event()
    error_reports.side_effect = lambda **_kwargs: reported.set()
    node = _Node(uuid.uuid4())
    stream = _service(ticks, held).Connect(node.messages(), _RecordingContext())
    assert (await anext(stream)).WhichOneof("payload") == "hello"
    reads_at_the_handshake = held.reads

    node.outbound.put_nowait(_replica_event(6))
    await asyncio.wait_for(reported.wait(), timeout=5)
    await asyncio.sleep(0)

    assert _sequences(await _next_heartbeat(stream, ticks)) == (5, 0, 0)
    assert held.reads == reads_at_the_handshake
    assert error_reports.await_args.kwargs["operation"] == (
        "management stream: inference_service_replica_event event"
    )
    node.outbound.put_nowait(None)


@pytest.mark.asyncio
async def test_a_failed_read_keeps_the_last_sequences_and_writes_an_error_report(
    error_reports: AsyncMock, caplog: pytest.LogCaptureFixture
) -> None:
    ticks = _HeartbeatTicks()
    held = _HeldEvents(InferenceNodeEventSequences(inference_service_replica_events=5))
    inference_node_id = uuid.uuid4()
    node = _Node(inference_node_id)
    stream = _service(ticks, held).Connect(node.messages(), _RecordingContext())
    assert (await anext(stream)).WhichOneof("payload") == "hello"

    held.read_failure = ConnectionError("the database closed the connection: too many clients")
    reported = asyncio.Event()
    error_reports.side_effect = lambda **_kwargs: reported.set()
    with caplog.at_level("ERROR", logger="uvicorn.error"):
        node.outbound.put_nowait(_replica_event(6))
        await asyncio.wait_for(reported.wait(), timeout=5)
        await asyncio.sleep(0)

    # The stream stays open, and the heartbeat still states what was last read.
    assert _sequences(await _next_heartbeat(stream, ticks)) == (5, 0, 0)
    report = error_reports.await_args.kwargs
    assert report["operation"] == "management stream: confirm stored events"
    assert report["error"].message == (
        "ConnectionError: the database closed the connection: too many clients"
    )
    assert report["involved_object_ids"] == {"inference_node_id": str(inference_node_id)}
    assert "the database closed the connection: too many clients" in caplog.text
    assert str(inference_node_id) in caplog.text

    # The next event this stream stores reads again, and both events are confirmed.
    held.read_failure = None
    await _send_and_wait_for_the_read(node, held, _replica_event(7))
    assert _sequences(await _next_heartbeat(stream, ticks)) == (7, 0, 0)
    node.outbound.put_nowait(None)


@pytest.mark.asyncio
async def test_a_confirmed_sequence_never_moves_back() -> None:
    ticks = _HeartbeatTicks()
    held = _HeldEvents(
        InferenceNodeEventSequences(inference_service_replica_events=9, error_reports=4)
    )
    held.stores_the_event = False
    node = _Node(uuid.uuid4())
    stream = _service(ticks, held).Connect(node.messages(), _RecordingContext())
    assert (await anext(stream)).WhichOneof("payload") == "hello"

    # The stored events were trimmed between the two reads.
    held.held = InferenceNodeEventSequences(inference_service_replica_events=3, error_reports=6)
    await _send_and_wait_for_the_read(node, held, _replica_event(10))

    assert _sequences(await _next_heartbeat(stream, ticks)) == (9, 6, 0)
    node.outbound.put_nowait(None)


@pytest.mark.asyncio
async def test_a_message_that_is_no_event_stream_reads_nothing() -> None:
    ticks = _HeartbeatTicks()
    held = _HeldEvents(InferenceNodeEventSequences(inference_service_replica_events=5))
    inference_node_id = uuid.uuid4()
    node = _Node(inference_node_id)
    stream = _service(ticks, held).Connect(node.messages(), _RecordingContext())
    assert (await anext(stream)).WhichOneof("payload") == "hello"
    reads_at_the_handshake = held.reads

    node.outbound.put_nowait(
        pb.InferenceNodeMessage(
            telemetry=pb.NodeTelemetry(inference_node_id=str(inference_node_id))
        )
    )
    node.outbound.put_nowait(
        pb.InferenceNodeMessage(
            management_stream_heartbeat=pb.ManagementStreamHeartbeat(sequence=1)
        )
    )
    assert _sequences(await _next_heartbeat(stream, ticks)) == (5, 0, 0)
    assert _sequences(await _next_heartbeat(stream, ticks)) == (5, 0, 0)
    assert held.reads == reads_at_the_handshake
    node.outbound.put_nowait(None)


@pytest.mark.asyncio
async def test_without_a_reader_the_heartbeat_confirms_nothing() -> None:
    ticks = _HeartbeatTicks()
    node = _Node(uuid.uuid4())
    stream = _service(ticks, None).Connect(node.messages(), _RecordingContext())
    assert (await anext(stream)).WhichOneof("payload") == "hello"
    node.outbound.put_nowait(_replica_event(6))

    assert _sequences(await _next_heartbeat(stream, ticks)) == (0, 0, 0)
    node.outbound.put_nowait(None)
