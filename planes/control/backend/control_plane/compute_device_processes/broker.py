"""Correlating a control-plane request with the inference node's answer on its stream.

The management stream carries messages in both directions with no request/response
framing, so a reply is matched by the `request_id` this instance minted. A reply that
arrives for a request this instance is not waiting on is logged and dropped: it is either
a duplicate or a request that already timed out, and in both cases the operator has
already been told the outcome.

Each control-plane backend instance holds only the requests it issued. That is the
instance-affinity the rest of the control plane already accepts for management streams:
an inference node's stream lives on exactly one instance, and a request that must reach
that stream has to be handed to it. That handoff is GitHub issue #90 ("Hand
request/answer commands to the control-plane backend instance that holds the inference
node's management stream"); until it lands, an operator whose request lands on another
instance is told so plainly rather than waiting out a timeout.
"""

import asyncio
import uuid
from datetime import timedelta
from typing import Protocol

from control_plane.compute_device_processes.domain import (
    INSPECT_DEADLINE_SECONDS,
    TERMINATE_DEADLINE_SECONDS,
    ComputeDeviceProcessInspectionView,
    TerminateComputeDeviceProcessView,
    inspection_from_protobuf,
    termination_from_protobuf,
)
from control_plane.inference_node_requests import (
    InferenceNodeReportedFailure,
    PendingInferenceNodeAnswers,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb


class ProcessRequestSender(Protocol):
    """The part of the management service this broker needs, kept structural so the
    service can hold the broker without importing it back."""

    def send_compute_device_process_request(
        self, inference_node_id: uuid.UUID, compute_device_process_request: pb.ComputeDeviceProcessRequest
    ) -> bool: ...

    def send_terminate_compute_device_process_request(
        self,
        inference_node_id: uuid.UUID,
        terminate_compute_device_process_request: pb.TerminateComputeDeviceProcessRequest,
    ) -> bool: ...


def _clamped_grace(grace_seconds: float | None, deadline_seconds: float) -> float | None:
    """A grace no longer than the deadline: the node cannot out-wait the
    caller and still be heard."""
    if grace_seconds is None:
        return None
    return min(grace_seconds, deadline_seconds)


class ComputeDeviceProcessBroker:
    """Issues process-level hardware requests and awaits their answers."""

    def __init__(self) -> None:
        # Matched by (request_id, kind): a node answering an inspect request
        # with a terminate payload must not resolve an inspect future with a
        # stop's answer.
        self._pending = PendingInferenceNodeAnswers("compute-device process")

    @property
    def pending_count(self) -> int:
        return self._pending.pending_count

    def resolve(self, inference_node_message: pb.InferenceNodeMessage) -> bool:
        """Hand an arriving answer to whoever asked. False when nobody is waiting."""
        payload = inference_node_message.WhichOneof("payload")
        if payload == "compute_device_process_result":
            request_id = inference_node_message.compute_device_process_result.request_id
        elif payload == "terminate_compute_device_process_result":
            request_id = inference_node_message.terminate_compute_device_process_result.request_id
        else:
            return False
        return self._pending.resolve(request_id, inference_node_message)

    def abandon(self, request_id: str, reason: str) -> None:
        """Stop waiting for an answer, with the reason the requester is about to give."""
        self._pending.abandon(request_id, reason)

    async def inspect(
        self,
        sender: ProcessRequestSender,
        inference_node_id: uuid.UUID,
        *,
        compute_device_id: str | None = None,
        deadline_seconds: float | None = None,
    ) -> ComputeDeviceProcessInspectionView:
        """Ask who holds the node's devices and return the answer."""
        deadline_seconds = INSPECT_DEADLINE_SECONDS if deadline_seconds is None else deadline_seconds
        request = pb.ComputeDeviceProcessRequest(
            request_id=str(uuid.uuid4()),
            compute_device_id=compute_device_id or "",
        )
        message = await self._pending.send_and_await(
            request_id=request.request_id,
            expected_kind="compute_device_process_result",
            send=lambda: sender.send_compute_device_process_request(inference_node_id, request),
            not_sent_message=(
                f"the request to inspect compute-device processes was not sent: inference node "
                f"{inference_node_id} holds no management stream on this control-plane backend instance"
            ),
            deadline_seconds=deadline_seconds,
            no_answer_message=_no_answer_message(deadline_seconds),
        )
        result = message.compute_device_process_result
        if result.HasField("error"):
            raise InferenceNodeReportedFailure(result.error.code, result.error.message)
        return inspection_from_protobuf(result)

    async def terminate(
        self,
        sender: ProcessRequestSender,
        inference_node_id: uuid.UUID,
        *,
        process_id: int,
        force: bool = False,
        reason: str = "",
        term_grace_seconds: float | None = None,
        kill_grace_seconds: float | None = None,
        deadline_seconds: float | None = None,
    ) -> TerminateComputeDeviceProcessView:
        """Ask the node to stop one device-holding process and return what it did."""
        deadline_seconds = TERMINATE_DEADLINE_SECONDS if deadline_seconds is None else deadline_seconds
        request = pb.TerminateComputeDeviceProcessRequest(
            request_id=str(uuid.uuid4()),
            process_id=process_id,
            force=force,
            reason=reason,
        )
        # A grace longer than the deadline asks the node to keep waiting
        # after this side has already stopped listening: clamped to the
        # deadline, the longest grace that can still be answered.
        term_grace_seconds = _clamped_grace(term_grace_seconds, deadline_seconds)
        kill_grace_seconds = _clamped_grace(kill_grace_seconds, deadline_seconds)
        if term_grace_seconds is not None:
            request.term_grace.FromTimedelta(timedelta(seconds=term_grace_seconds))
        if kill_grace_seconds is not None:
            request.kill_grace.FromTimedelta(timedelta(seconds=kill_grace_seconds))

        message = await self._pending.send_and_await(
            request_id=request.request_id,
            expected_kind="terminate_compute_device_process_result",
            send=lambda: sender.send_terminate_compute_device_process_request(
                inference_node_id, request
            ),
            not_sent_message=(
                f"the request to stop process {process_id} was not sent: inference node "
                f"{inference_node_id} holds no management stream on this control-plane backend instance"
            ),
            deadline_seconds=deadline_seconds,
            no_answer_message=_no_answer_message(deadline_seconds),
        )
        result = message.terminate_compute_device_process_result
        if result.HasField("error"):
            raise InferenceNodeReportedFailure(result.error.code, result.error.message)
        return termination_from_protobuf(result)

    async def aclose(self) -> None:
        """Fail every open request. A waiter left hanging on a closing instance would
        block shutdown until its own deadline while nobody can still answer it."""
        self._pending.close()

    def _open(
        self, request_id: str, expected_kind: str
    ) -> asyncio.Future[pb.InferenceNodeMessage]:
        return self._pending.open(request_id, expected_kind)


def _no_answer_message(deadline_seconds: float) -> str:
    return (
        f"the inference node did not answer within {deadline_seconds:.0f}s. The "
        "inference node's connection to this control plane may have ended, the "
        "observation may still be running there, or this lifecycle manager is too "
        "old to answer the request at all"
    )
