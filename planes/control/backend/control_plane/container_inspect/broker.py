"""Asking an inference node to inspect one container, and awaiting its answer.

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

from control_plane.container_inspect.domain import (
    INSPECT_DEADLINE_SECONDS,
    ContainerInspectView,
    container_inspect_from_protobuf,
)
from control_plane.inference_node_requests import PendingInferenceNodeAnswers
from onprem_ai.platform.v1 import inference_management_pb2 as pb

_ANSWER_KIND = "container_inspect_result"


class ContainerInspectRequestSender(Protocol):
    """The part of the management service this broker needs, kept structural so the
    service can hold the broker without importing it back."""

    def send_container_inspect_request(
        self,
        inference_node_id: uuid.UUID,
        container_inspect_request: pb.ContainerInspectRequest,
    ) -> bool: ...


class ContainerInspectBroker:
    """Issues container inspections and awaits their answers."""

    def __init__(self) -> None:
        self._pending = PendingInferenceNodeAnswers("container inspect")

    @property
    def pending_count(self) -> int:
        return self._pending.pending_count

    def resolve(self, inference_node_message: pb.InferenceNodeMessage) -> bool:
        """Hand an arriving answer to whoever asked. False when nobody is waiting."""
        if inference_node_message.WhichOneof("payload") != _ANSWER_KIND:
            return False
        return self._pending.resolve(
            inference_node_message.container_inspect_result.request_id,
            inference_node_message,
        )

    async def inspect(
        self,
        sender: ContainerInspectRequestSender,
        inference_node_id: uuid.UUID,
        *,
        inference_service_replica_id: str,
        container_name: str,
        deadline_seconds: float | None = None,
    ) -> ContainerInspectView:
        """Ask the node to inspect one container of a replica it runs.

        Raises ``InferenceNodeDidNotAccept`` (not sent from this instance),
        ``InferenceNodeDidNotAnswer`` (no answer within the deadline),
        ``ContainerInspectRefused`` (the node could not, with its code and reason), or
        ``UnsupportedInferenceNodeAnswer`` (an answer missing what the contract says it
        always carries).
        """
        deadline_seconds = INSPECT_DEADLINE_SECONDS if deadline_seconds is None else deadline_seconds
        request = pb.ContainerInspectRequest(
            request_id=str(uuid.uuid4()),
            inference_service_replica_id=inference_service_replica_id,
            container_name=container_name,
        )
        message = await self._pending.send_and_await(
            request_id=request.request_id,
            expected_kind=_ANSWER_KIND,
            send=lambda: sender.send_container_inspect_request(inference_node_id, request),
            not_sent_message=(
                f"the request to inspect container {container_name!r} of replica "
                f"{inference_service_replica_id} on inference node {inference_node_id} was not "
                "sent: it holds no management stream on this control-plane backend instance"
            ),
            deadline_seconds=deadline_seconds,
            no_answer_message=(
                f"inference node {inference_node_id} did not answer the inspection of container "
                f"{container_name!r} of replica {inference_service_replica_id} within "
                f"{deadline_seconds:.0f}s: its management stream may have ended"
            ),
        )
        return container_inspect_from_protobuf(message.container_inspect_result)

    async def aclose(self) -> None:
        """Fail every open request, so no waiter outlives this instance."""
        self._pending.close()
