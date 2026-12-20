"""The management stream's application-level heartbeat on the control plane's side.

After the hello exchange the control plane sends a ``ManagementStreamHeartbeat`` every
interval, counting from 1, and ends the stream as connection lost once the node has
sent nothing of any kind for ``HEARTBEAT_MISSES_BEFORE_DEAD`` intervals. A heartbeat
from the node is a sign of life and nothing else.

The interval's wait and the clock are injected: the test releases each heartbeat tick
itself and moves the clock by hand, so nothing here sleeps.
"""

import asyncio
import logging
import uuid
from collections.abc import AsyncIterator
from unittest.mock import AsyncMock

import grpc
import pytest
from grpc import aio

from control_plane import management
from control_plane.management import (
    CONNECTION_LOST_END_REASON,
    HEARTBEAT_INTERVAL_SECONDS,
    HEARTBEAT_MISSES_BEFORE_DEAD,
    InferenceManagementService,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.test_management_desired_state import _DesiredStateBuilderStub


def test_the_heartbeat_is_every_3_seconds_and_3_misses_end_the_stream() -> None:
    assert HEARTBEAT_INTERVAL_SECONDS == 3
    assert HEARTBEAT_MISSES_BEFORE_DEAD == 3


class _HeartbeatTicks:
    """The heartbeat's wait, released one tick at a time by the test."""

    def __init__(self) -> None:
        self._ticks: asyncio.Queue[None] = asyncio.Queue()
        self.waiting = asyncio.Event()
        self.intervals: list[float] = []

    async def wait(self, interval_seconds: float) -> None:
        self.intervals.append(interval_seconds)
        self.waiting.set()
        await self._ticks.get()
        self.waiting.clear()

    async def tick(self) -> None:
        """Release one interval, once the heartbeat waits for it."""
        await self.waiting.wait()
        self._ticks.put_nowait(None)


class _Clock:
    def __init__(self) -> None:
        self.now = 1000.0

    def __call__(self) -> float:
        return self.now


class _RecordingContext:
    def __init__(self) -> None:
        self.code: grpc.StatusCode | None = None
        self.details = ""

    async def abort(self, code: grpc.StatusCode, details: str = "") -> None:
        self.code = code
        self.details = details
        raise aio.AbortError()

    def invocation_metadata(self) -> list[tuple[str, str]]:
        return [("x-forwarded-for", "192.0.2.10")]


class _ContextOfACallTheNodeEnded(_RecordingContext):
    """The call is over on the node's side: grpcio cannot send a status on it."""

    async def abort(self, code: grpc.StatusCode, details: str = "") -> None:
        self.code = code
        self.details = details
        raise RuntimeError('Failed "execute_batch": (SendStatusFromServerOperation,)')


INTERVAL = 0.5


def _service(ticks: _HeartbeatTicks, clock: _Clock, registry=None) -> InferenceManagementService:
    return InferenceManagementService(
        inference_node_registry=registry,
        desired_state_builder=_DesiredStateBuilderStub(),
        heartbeat_interval_seconds=INTERVAL,
        wait_for_next_heartbeat=ticks.wait,
        monotonic_clock=clock,
    )


class _Node:
    """The node's side of one stream: what it sends, when the test says so."""

    def __init__(self, inference_node_id: uuid.UUID) -> None:
        self.inference_node_id = inference_node_id
        self.outbound: asyncio.Queue[pb.InferenceNodeMessage | None] = asyncio.Queue()
        self.outbound.put_nowait(
            pb.InferenceNodeMessage(
                hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
            )
        )

    async def messages(self) -> AsyncIterator[pb.InferenceNodeMessage]:
        while (message := await self.outbound.get()) is not None:
            yield message


async def _next_payload(stream: AsyncIterator[pb.ControlPlaneMessage], kind: str) -> pb.ControlPlaneMessage:
    async for message in stream:
        if message.WhichOneof("payload") == kind:
            return message
    raise AssertionError(f"the stream ended before a {kind} message")


@pytest.mark.asyncio
async def test_heartbeats_are_sent_every_interval_counting_from_one() -> None:
    ticks, clock = _HeartbeatTicks(), _Clock()
    service = _service(ticks, clock)
    node = _Node(uuid.uuid4())
    stream = service.Connect(node.messages(), _RecordingContext())

    assert (await anext(stream)).WhichOneof("payload") == "hello"
    for expected_sequence in (1, 2, 3):
        clock.now += INTERVAL
        # The node stays alive between the control plane's heartbeats.
        node.outbound.put_nowait(
            pb.InferenceNodeMessage(
                management_stream_heartbeat=pb.ManagementStreamHeartbeat(sequence=expected_sequence)
            )
        )
        await ticks.tick()
        heartbeat = await _next_payload(stream, "management_stream_heartbeat")
        assert heartbeat.management_stream_heartbeat.sequence == expected_sequence
        assert heartbeat.message_id and heartbeat.sent_at.seconds > 0
    assert set(ticks.intervals) == {INTERVAL}
    node.outbound.put_nowait(None)
    assert [message async for message in stream if message.WhichOneof("payload") == "management_stream_heartbeat"] == []


@pytest.mark.asyncio
async def test_a_node_silent_for_three_intervals_ends_the_stream_as_connection_lost() -> None:
    ticks, clock = _HeartbeatTicks(), _Clock()
    registry = AsyncMock()
    service = _service(ticks, clock, registry)
    node = _Node(uuid.uuid4())
    context = _RecordingContext()
    stream = service.Connect(node.messages(), context)
    assert (await anext(stream)).WhichOneof("payload") == "hello"

    # Two intervals of silence: still alive, a heartbeat each.
    for _ in range(HEARTBEAT_MISSES_BEFORE_DEAD - 1):
        clock.now += INTERVAL
        await ticks.tick()
        await _next_payload(stream, "management_stream_heartbeat")
    # The third: the node is gone.
    clock.now += INTERVAL
    await ticks.tick()
    with pytest.raises(aio.AbortError):
        async for message in stream:
            assert message.WhichOneof("payload") != "management_stream_heartbeat"
    assert context.code == grpc.StatusCode.UNAVAILABLE
    assert f"received nothing from this inference node for {INTERVAL * 3:g} seconds" in (
        context.details
    )
    assert "connects again on its own" in context.details
    registry.end_session.assert_awaited_once()
    assert registry.end_session.await_args.kwargs["end_reason"] == CONNECTION_LOST_END_REASON
    assert not service.has_connected_stream(node.inference_node_id)


@pytest.mark.asyncio
async def test_any_message_from_the_node_counts_as_a_sign_of_life() -> None:
    ticks, clock = _HeartbeatTicks(), _Clock()
    service = _service(ticks, clock)
    inference_node_id = uuid.uuid4()
    node = _Node(inference_node_id)
    stream = service.Connect(node.messages(), _RecordingContext())
    assert (await anext(stream)).WhichOneof("payload") == "hello"

    for sequence in range(1, 2 * HEARTBEAT_MISSES_BEFORE_DEAD + 1):
        clock.now += INTERVAL
        # Telemetry, not a heartbeat: any message keeps the stream alive.
        node.outbound.put_nowait(
            pb.InferenceNodeMessage(
                telemetry=pb.NodeTelemetry(inference_node_id=str(inference_node_id))
            )
        )
        await ticks.tick()
        heartbeat = await _next_payload(stream, "management_stream_heartbeat")
        assert heartbeat.management_stream_heartbeat.sequence == sequence
    node.outbound.put_nowait(None)
    async for _message in stream:
        pass


@pytest.mark.asyncio
async def test_a_heartbeat_from_the_node_is_never_an_unknown_payload(
    caplog: pytest.LogCaptureFixture,
) -> None:
    ticks, clock = _HeartbeatTicks(), _Clock()
    service = _service(ticks, clock)
    node = _Node(uuid.uuid4())
    node.outbound.put_nowait(
        pb.InferenceNodeMessage(
            management_stream_heartbeat=pb.ManagementStreamHeartbeat(sequence=1)
        )
    )
    node.outbound.put_nowait(None)
    with caplog.at_level(logging.DEBUG, logger="uvicorn.error"):
        async for _message in service.Connect(node.messages(), _RecordingContext()):
            pass
    assert "has no handler" not in caplog.text


@pytest.mark.asyncio
async def test_a_silent_node_that_already_ended_the_call_is_connection_lost_not_a_defect(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A paused control plane is silent to both sides: the node ends the call first, and
    the status the control plane then sends cannot be delivered. The stream still ends as
    connection lost, and no defect report is written for it (issue 95)."""
    reports = AsyncMock(return_value="report-1")
    monkeypatch.setattr(management, "record_error_report", reports)
    ticks, clock = _HeartbeatTicks(), _Clock()
    registry = AsyncMock()
    service = _service(ticks, clock, registry)
    node = _Node(uuid.uuid4())
    stream = service.Connect(node.messages(), _ContextOfACallTheNodeEnded())
    assert (await anext(stream)).WhichOneof("payload") == "hello"

    for _ in range(HEARTBEAT_MISSES_BEFORE_DEAD - 1):
        clock.now += INTERVAL
        await ticks.tick()
        await _next_payload(stream, "management_stream_heartbeat")
    clock.now += INTERVAL
    await ticks.tick()
    assert [message async for message in stream if message.WhichOneof("payload") == "management_stream_heartbeat"] == []

    reports.assert_not_awaited()
    registry.end_session.assert_awaited_once()
    assert registry.end_session.await_args.kwargs["end_reason"] == CONNECTION_LOST_END_REASON
