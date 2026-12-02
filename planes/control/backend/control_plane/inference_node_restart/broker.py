"""Asking an inference node to restart its software, and awaiting its answer.

The management stream has no request/response framing, so the answer is matched by the
`request_id` this instance minted, with the same correlation every request/answer command
uses (``control_plane.inference_node_requests.PendingInferenceNodeAnswers``).

Per-instance limitation: each control-plane backend instance holds only the requests it
issued, and can only send to an inference node whose management stream it holds. A
request that lands on another instance fails at once with ``InferenceNodeDidNotAccept``
rather than waiting out the deadline. Handing it to the instance that holds the stream is
GitHub issue #90 ("Hand request/answer commands to the control-plane backend instance
that holds the inference node's management stream").
"""

import uuid
from typing import Protocol

from control_plane.inference_node_requests import PendingInferenceNodeAnswers
from control_plane.inference_node_restart.domain import (
    RESTART_DEADLINE_SECONDS,
    RestartInferenceNodeView,
    restart_from_protobuf,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

_ANSWER_KIND = "restart_lifecycle_manager_result"


class InferenceNodeRestartRequestSender(Protocol):
    """The part of the management service this broker needs, kept structural so the
    service can hold the broker without importing it back."""

    def send_restart_lifecycle_manager_request(
        self,
        inference_node_id: uuid.UUID,
        restart_lifecycle_manager_request: pb.RestartLifecycleManagerRequest,
    ) -> bool: ...


class InferenceNodeRestartBroker:
    """Issues inference node restarts and awaits their answers."""

    def __init__(self) -> None:
        self._pending = PendingInferenceNodeAnswers("inference node restart")

    @property
    def pending_count(self) -> int:
        return self._pending.pending_count

    def resolve(self, inference_node_message: pb.InferenceNodeMessage) -> bool:
        """Hand an arriving answer to whoever asked. False when nobody is waiting."""
        if inference_node_message.WhichOneof("payload") != _ANSWER_KIND:
            return False
        return self._pending.resolve(
            inference_node_message.restart_lifecycle_manager_result.request_id,
            inference_node_message,
        )

    async def restart(
        self,
        sender: InferenceNodeRestartRequestSender,
        inference_node_id: uuid.UUID,
        *,
        deadline_seconds: float | None = None,
    ) -> RestartInferenceNodeView:
        """Ask the node to restart; returns once it accepted, before it has stopped.

        Raises ``InferenceNodeDidNotAccept`` (not sent from this instance),
        ``InferenceNodeDidNotAnswer`` (no answer within the deadline), or
        ``InferenceNodeRestartRefused`` (the node refused, with its code).
        """
        deadline_seconds = RESTART_DEADLINE_SECONDS if deadline_seconds is None else deadline_seconds
        request = pb.RestartLifecycleManagerRequest(request_id=str(uuid.uuid4()))
        message = await self._pending.send_and_await(
            request_id=request.request_id,
            expected_kind=_ANSWER_KIND,
            send=lambda: sender.send_restart_lifecycle_manager_request(inference_node_id, request),
            not_sent_message=(
                f"the request to restart inference node {inference_node_id} was not sent: it "
                "holds no management stream on this control-plane backend instance"
            ),
            deadline_seconds=deadline_seconds,
            no_answer_message=(
                f"inference node {inference_node_id} did not answer the restart request within "
                f"{deadline_seconds:.0f}s: its management stream may have ended"
            ),
        )
        return restart_from_protobuf(inference_node_id, message.restart_lifecycle_manager_result)

    async def aclose(self) -> None:
        """Fail every open request, so no waiter outlives this instance."""
        self._pending.close()
