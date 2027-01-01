"""Asking an inference node to delete a directory of its cached fileset directory that
it does not track, and awaiting its answer.

The answer is matched by the ``request_id`` this instance minted
(``control_plane.inference_node_requests.PendingInferenceNodeAnswers``). Each
control-plane backend instance can send only to an inference node whose management
stream it holds; a request for another node fails at once with
``InferenceNodeDidNotAccept``. The node sends a fresh snapshot before a successful
answer, so once the answer is here the node's disk figures no longer count the directory.
"""

import uuid
from typing import Protocol

from control_plane.inference_node_requests import PendingInferenceNodeAnswers
from onprem_ai.platform.v1 import inference_management_pb2 as pb

_ANSWER_KIND = "remove_untracked_cached_fileset_directory_result"

#: Deleting a directory of hundreds of gigabytes of hard links is seconds on a local
#: disk; a network filesystem can take minutes.
REMOVAL_DEADLINE_SECONDS = 600.0


class UntrackedCachedFilesetDirectoryRequestSender(Protocol):
    """The part of the management service this broker needs, kept structural so the
    service can hold the broker without importing it back."""

    def send_remove_untracked_cached_fileset_directory_request(
        self,
        inference_node_id: uuid.UUID,
        request: pb.RemoveUntrackedCachedFilesetDirectoryRequest,
    ) -> bool: ...


class UntrackedCachedFilesetDirectoryBroker:
    """Issues removals of untracked directories and awaits their answers."""

    def __init__(self) -> None:
        self._pending = PendingInferenceNodeAnswers("untracked directory removal")

    def resolve(self, inference_node_message: pb.InferenceNodeMessage) -> bool:
        """Hand an arriving answer to whoever asked. False when nobody is waiting."""
        if inference_node_message.WhichOneof("payload") != _ANSWER_KIND:
            return False
        return self._pending.resolve(
            inference_node_message.remove_untracked_cached_fileset_directory_result.request_id,
            inference_node_message,
        )

    async def remove(
        self,
        sender: UntrackedCachedFilesetDirectoryRequestSender,
        inference_node_id: uuid.UUID,
        *,
        provider: str,
        directory_name: str,
        deadline_seconds: float = REMOVAL_DEADLINE_SECONDS,
    ) -> pb.ErrorDetail | None:
        """Ask the node to delete ``<provider>/<directory_name>``; None when it is gone,
        else the node's refusal or failure with its code.

        Raises ``InferenceNodeDidNotAccept`` (not sent from this instance) or
        ``InferenceNodeDidNotAnswer`` (no answer within the deadline)."""
        directory = f"{provider}/{directory_name}" if provider else directory_name
        request = pb.RemoveUntrackedCachedFilesetDirectoryRequest(
            request_id=str(uuid.uuid4()), provider=provider, directory_name=directory_name
        )
        message = await self._pending.send_and_await(
            request_id=request.request_id,
            expected_kind=_ANSWER_KIND,
            send=lambda: sender.send_remove_untracked_cached_fileset_directory_request(
                inference_node_id, request
            ),
            not_sent_message=(
                f"the request to delete {directory} was not sent: inference node "
                f"{inference_node_id} holds no management stream on this control-plane "
                "backend instance"
            ),
            deadline_seconds=deadline_seconds,
            no_answer_message=(
                f"inference node {inference_node_id} did not answer the request to delete "
                f"{directory} within {deadline_seconds:.0f}s: its management stream may have "
                "ended, or the deletion may still be running there"
            ),
        )
        result = message.remove_untracked_cached_fileset_directory_result
        return result.error if result.HasField("error") else None

    async def aclose(self) -> None:
        """Fail every open request, so no waiter outlives this instance."""
        self._pending.close()
