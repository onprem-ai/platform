"""Asking an inference node to change its cached file set directory, and awaiting its answer.

The management stream has no request/response framing, so the answer is matched by the
`request_id` this instance minted, with the same correlation the compute-device process
requests use (``control_plane.inference_node_requests.PendingInferenceNodeAnswers``).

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
from control_plane.cached_file_set_directory.domain import (
    CHANGE_DEADLINE_SECONDS,
    ChangeCachedFileSetDirectoryView,
    change_from_protobuf,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

_ANSWER_KIND = "change_cached_file_set_directory_result"


class CachedFileSetDirectoryRequestSender(Protocol):
    """The part of the management service this broker needs, kept structural so the
    service can hold the broker without importing it back."""

    def send_change_cached_file_set_directory_request(
        self,
        inference_node_id: uuid.UUID,
        change_cached_file_set_directory_request: pb.ChangeCachedFileSetDirectoryRequest,
    ) -> bool: ...


class CachedFileSetDirectoryBroker:
    """Issues cached file set directory changes and awaits their answers."""

    def __init__(self) -> None:
        self._pending = PendingInferenceNodeAnswers("cached file set directory")

    @property
    def pending_count(self) -> int:
        return self._pending.pending_count

    def resolve(self, inference_node_message: pb.InferenceNodeMessage) -> bool:
        """Hand an arriving answer to whoever asked. False when nobody is waiting."""
        if inference_node_message.WhichOneof("payload") != _ANSWER_KIND:
            return False
        return self._pending.resolve(
            inference_node_message.change_cached_file_set_directory_result.request_id,
            inference_node_message,
        )

    async def change(
        self,
        sender: CachedFileSetDirectoryRequestSender,
        inference_node_id: uuid.UUID,
        *,
        cached_file_set_directory: str,
        deadline_seconds: float | None = None,
    ) -> ChangeCachedFileSetDirectoryView:
        """Ask the node to keep its cached file sets in ``cached_file_set_directory``.

        Raises ``InferenceNodeDidNotAccept`` (not sent from this instance),
        ``InferenceNodeDidNotAnswer`` (no answer within the deadline),
        ``CachedFileSetDirectoryChangeRefused`` (the node refused, with its code), or
        ``UnsupportedInferenceNodeAnswer`` (an answer this control plane cannot read).
        """
        deadline_seconds = CHANGE_DEADLINE_SECONDS if deadline_seconds is None else deadline_seconds
        request = pb.ChangeCachedFileSetDirectoryRequest(
            request_id=str(uuid.uuid4()),
            cached_file_set_directory=cached_file_set_directory,
        )
        message = await self._pending.send_and_await(
            request_id=request.request_id,
            expected_kind=_ANSWER_KIND,
            send=lambda: sender.send_change_cached_file_set_directory_request(
                inference_node_id, request
            ),
            not_sent_message=(
                f"the request to change the cached file set directory to {cached_file_set_directory!r} "
                f"was not sent: inference node {inference_node_id} holds no management stream "
                "on this control-plane backend instance"
            ),
            deadline_seconds=deadline_seconds,
            no_answer_message=(
                f"inference node {inference_node_id} did not answer the request to change its "
                f"cached file set directory to {cached_file_set_directory!r} within "
                f"{deadline_seconds:.0f}s: its management stream may have ended, or the change "
                "may still be running there"
            ),
        )
        return change_from_protobuf(message.change_cached_file_set_directory_result)

    async def aclose(self) -> None:
        """Fail every open request, so no waiter outlives this instance."""
        self._pending.close()
