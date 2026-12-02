"""Sending a maintenance command to an inference node, and awaiting its answer.

The answer is matched by the ``request_id`` this instance minted, with the correlation
every request/answer command uses (``control_plane.inference_node_requests``). A command
lands only on the instance that holds the node's management stream (GitHub issue #90).
"""

import uuid
from typing import Protocol

from google.protobuf.duration_pb2 import Duration

from control_plane.inference_node_maintenance.domain import (
    MAINTENANCE_DEADLINE_SECONDS,
    InferenceNodeMaintenanceRefused,
    InferenceNodeMaintenanceView,
    maintenance_from_protobuf,
)
from control_plane.inference_node_requests import (
    PendingInferenceNodeAnswers,
    UnsupportedInferenceNodeAnswer,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

_ANSWER_KIND = "maintenance_result"


class MaintenanceRequestSender(Protocol):
    """The part of the management service this broker needs."""

    def send_maintenance_request(
        self, inference_node_id: uuid.UUID, maintenance_request: pb.MaintenanceRequest
    ) -> bool: ...


class InferenceNodeMaintenanceBroker:
    """Sends maintenance commands and awaits their answers."""

    def __init__(self) -> None:
        self._pending = PendingInferenceNodeAnswers("inference node maintenance")

    @property
    def pending_count(self) -> int:
        return self._pending.pending_count

    def resolve(self, inference_node_message: pb.InferenceNodeMessage) -> bool:
        """Hand an arriving answer to whoever asked. False when nobody is waiting."""
        if inference_node_message.WhichOneof("payload") != _ANSWER_KIND:
            return False
        return self._pending.resolve(inference_node_message.maintenance_result.request_id, inference_node_message)

    async def start(
        self,
        sender: MaintenanceRequestSender,
        inference_node_id: uuid.UUID,
        *,
        request_id: str,
        note: str | None,
        grace_period_seconds: int,
    ) -> InferenceNodeMaintenanceView:
        """Start the node's maintenance; request_id is the one its audit record carries.

        Raises ``InferenceNodeDidNotAccept``, ``InferenceNodeDidNotAnswer``,
        ``InferenceNodeMaintenanceRefused`` or ``UnsupportedInferenceNodeAnswer``.
        """
        request = pb.MaintenanceRequest(
            request_id=request_id,
            start=pb.StartMaintenance(note=note or "", grace_period=Duration(seconds=grace_period_seconds)),
        )
        return await self._command(sender, inference_node_id, request, "start")

    async def end(
        self, sender: MaintenanceRequestSender, inference_node_id: uuid.UUID, *, request_id: str
    ) -> InferenceNodeMaintenanceView:
        """End the node's maintenance; request_id is the one its audit record carries,
        and the node records it as who ended it. Raises as ``start`` does."""
        request = pb.MaintenanceRequest(request_id=request_id, end=pb.EndMaintenance())
        return await self._command(sender, inference_node_id, request, "end")

    async def _command(
        self,
        sender: MaintenanceRequestSender,
        inference_node_id: uuid.UUID,
        request: pb.MaintenanceRequest,
        what: str,
    ) -> InferenceNodeMaintenanceView:
        message = await self._pending.send_and_await(
            request_id=request.request_id,
            expected_kind=_ANSWER_KIND,
            send=lambda: sender.send_maintenance_request(inference_node_id, request),
            not_sent_message=(
                f"the maintenance {what} command for inference node {inference_node_id} was not "
                "sent: it holds no management stream on this control-plane backend instance"
            ),
            deadline_seconds=MAINTENANCE_DEADLINE_SECONDS,
            no_answer_message=(
                f"inference node {inference_node_id} did not answer the maintenance {what} command "
                f"within {MAINTENANCE_DEADLINE_SECONDS:.0f}s: its management stream may have ended"
            ),
        )
        result = message.maintenance_result
        maintenance = maintenance_from_protobuf(result.maintenance) if result.HasField("maintenance") else None
        if result.HasField("error"):
            raise InferenceNodeMaintenanceRefused(result.error.code, result.error.message, maintenance)
        if maintenance is None:
            raise UnsupportedInferenceNodeAnswer(
                f"inference node {inference_node_id} answered the maintenance {what} command without "
                "a maintenance it can name; the contract says the answer always carries it"
            )
        return maintenance

    async def aclose(self) -> None:
        """Fail every open request, so no waiter outlives this instance."""
        self._pending.close()
