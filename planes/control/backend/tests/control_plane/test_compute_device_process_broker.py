"""Matching a request to the inference node's answer, and what happens when none comes.

The management stream has no request/response framing, so correlation is a `request_id` and
a dictionary. Everything that can go wrong with that -- a reply that arrives after its
waiter gave up, the same reply twice, an instance shutting down with requests open --
leaves an operator waiting unless it is handled deliberately.
"""

import asyncio
import logging
import uuid

import pytest

from control_plane.compute_device_processes.broker import ComputeDeviceProcessBroker
from control_plane.inference_node_requests import (
    InferenceNodeDidNotAccept,
    InferenceNodeDidNotAnswer,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb


def answer_for(request_id: str, *, note: str = "nvidia-smi reports compute contexts only") -> pb.InferenceNodeMessage:
    message = pb.InferenceNodeMessage()
    result = message.compute_device_process_result
    result.request_id = request_id
    result.observed_at.GetCurrentTime()
    result.source_notes.append(note)
    return message


def termination_answer_for(request_id: str) -> pb.InferenceNodeMessage:
    message = pb.InferenceNodeMessage()
    result = message.terminate_compute_device_process_result
    result.request_id = request_id
    result.process_id = 4124
    result.outcome = pb.TERMINATION_OUTCOME_REFUSED
    result.mechanism = pb.TERMINATION_MECHANISM_NONE
    result.message = "refusing to signal an ancestor of this process"
    return message


class RecordingSender:
    """A management stream that can be told to refuse, as a stream held elsewhere does."""

    def __init__(self, *, accepts: bool = True) -> None:
        self._accepts = accepts
        self.inspection_requests: list[pb.ComputeDeviceProcessRequest] = []
        self.termination_requests: list[pb.TerminateComputeDeviceProcessRequest] = []

    def send_compute_device_process_request(
        self, inference_node_id: uuid.UUID, compute_device_process_request: pb.ComputeDeviceProcessRequest
    ) -> bool:
        del inference_node_id
        self.inspection_requests.append(compute_device_process_request)
        return self._accepts

    def send_terminate_compute_device_process_request(
        self,
        inference_node_id: uuid.UUID,
        terminate_compute_device_process_request: pb.TerminateComputeDeviceProcessRequest,
    ) -> bool:
        del inference_node_id
        self.termination_requests.append(terminate_compute_device_process_request)
        return self._accepts


async def test_a_reply_for_a_request_nobody_waits_on_is_reported_not_silently_dropped(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """Either it timed out, or the node answered twice. Both are worth a log line: they are
    the only evidence that an operator's request is ever coming."""
    broker = ComputeDeviceProcessBroker()

    with caplog.at_level(logging.INFO):
        assert broker.resolve(answer_for("never-asked")) is False

    assert "never-asked" in caplog.text
    assert "timed out or was answered twice" in caplog.text


async def test_a_second_reply_to_the_same_request_is_not_delivered_twice() -> None:
    """A node that answers twice must not run a waiter's continuation twice; the caller has
    already been handed its answer and would show it to an operator twice."""
    broker = ComputeDeviceProcessBroker()

    class AnsweringSender:
        def __init__(self, broker: ComputeDeviceProcessBroker) -> None:
            self._broker = broker
            self.request_ids: list[str] = []

        def send_compute_device_process_request(self, inference_node_id, request):
            del inference_node_id
            self.request_ids.append(request.request_id)
            self._broker.resolve(answer_for(request.request_id))
            return True

        def send_terminate_compute_device_process_request(self, inference_node_id, request):
            del inference_node_id, request
            return True

    sender = AnsweringSender(broker)
    result = await broker.inspect(sender, uuid.uuid4())
    assert result.source_notes == ("nvidia-smi reports compute contexts only",)

    (request_id,) = sender.request_ids
    assert broker.resolve(answer_for(request_id)) is False
    assert broker.pending_count == 0


async def test_a_node_held_by_another_instance_fails_immediately_and_emptily() -> None:
    """The request is abandoned at the moment it is known not to have been sent. A pending
    entry left behind would be a slow leak with nobody ever able to fill it."""
    broker = ComputeDeviceProcessBroker()

    sender = RecordingSender(accepts=False)
    with pytest.raises(InferenceNodeDidNotAccept) as raised:
        await broker.inspect(sender, uuid.uuid4())

    assert "holds no management stream on this control-plane backend instance" in str(raised.value)
    assert broker.pending_count == 0


async def test_a_grace_period_reaches_the_node_as_a_duration_and_absence_stays_absence() -> None:
    """Asking for zero grace and asking for the node's default are different instructions,
    so an unset grace must not travel as a zero one."""
    broker = ComputeDeviceProcessBroker()
    sender = RecordingSender()

    async def answer_later() -> None:
        while not sender.termination_requests:
            await asyncio.sleep(0.01)
        broker.resolve(termination_answer_for(sender.termination_requests[0].request_id))

    answering = asyncio.create_task(answer_later())
    result = await broker.terminate(
        sender,
        uuid.uuid4(),
        process_id=4124,
        reason="leftover from a previous node identity",
        term_grace_seconds=2.5,
    )
    await answering

    (sent,) = sender.termination_requests
    assert sent.term_grace.ToTimedelta().total_seconds() == 2.5
    assert not sent.HasField("kill_grace")
    assert result.outcome.value == "refused"
    assert result.waited_seconds is None
    assert result.device_after is None
    assert result.message == "refusing to signal an ancestor of this process"


async def test_shutting_down_with_open_requests_tells_the_waiter_why() -> None:
    """A waiter left hanging would block shutdown until its own deadline while nothing can
    still answer it. The message says the instance went away, not that the node is dead."""
    broker = ComputeDeviceProcessBroker()
    sender = RecordingSender()

    waiting = asyncio.create_task(broker.inspect(sender, uuid.uuid4()))
    while not sender.inspection_requests:
        await asyncio.sleep(0.01)

    await broker.aclose()

    with pytest.raises(InferenceNodeDidNotAnswer) as raised:
        await waiting
    assert "shutting down" in str(raised.value)
    assert broker.pending_count == 0


async def test_a_cancelled_waiter_leaves_no_request_behind() -> None:
    """A browser tab closed mid-request is the common case. The entry must go, or every
    abandoned inspection permanently occupies a slot nobody will ever resolve."""
    broker = ComputeDeviceProcessBroker()
    sender = RecordingSender()

    waiting = asyncio.create_task(broker.inspect(sender, uuid.uuid4()))
    while not sender.inspection_requests:
        await asyncio.sleep(0.01)

    waiting.cancel()
    with pytest.raises(asyncio.CancelledError):
        await waiting

    assert broker.pending_count == 0


async def test_an_unrelated_payload_is_not_mistaken_for_an_answer() -> None:
    """A snapshot is not a reply. Matching on `request_id` blindly would let any message
    satisfy a waiter."""
    broker = ComputeDeviceProcessBroker()
    unrelated = pb.InferenceNodeMessage()
    unrelated.snapshot.observed_at.GetCurrentTime()

    assert broker.resolve(unrelated) is False
