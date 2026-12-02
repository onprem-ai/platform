"""Asking an inference node to read one log of its machine, and awaiting its answer.

The management stream has no request/response framing, so the answer is matched by the
`request_id` this instance minted, with the same correlation every request/answer command
uses (``control_plane.inference_node_requests.PendingInferenceNodeAnswers``).

Per-instance limitation, the same as every request/answer command's: each
control-plane backend instance holds only the requests it issued, and can only send to an
inference node whose management stream it holds. A request that lands on another
instance fails at once with ``InferenceNodeDidNotAccept`` rather than waiting out the
deadline. Handing it to the instance that holds the stream is GitHub issue #90.
"""

import uuid
from datetime import datetime
from typing import Protocol

from google.protobuf.timestamp_pb2 import Timestamp

from control_plane.host_log_read.domain import (
    HOST_LOG_OF_NAME,
    HOST_LOG_READ_DEADLINE_SECONDS,
    HOST_LOG_READ_MAXIMUM_BYTES,
    HOST_LOG_READ_MAXIMUM_LINES,
    HostLogName,
    HostLogView,
    host_log_from_protobuf,
)
from control_plane.inference_node_requests import PendingInferenceNodeAnswers
from onprem_ai.platform.v1 import inference_management_pb2 as pb

_ANSWER_KIND = "host_log_read_result"


class HostLogReadRequestSender(Protocol):
    """The part of the management service this broker needs, kept structural so the
    service can hold the broker without importing it back."""

    def send_host_log_read_request(
        self,
        inference_node_id: uuid.UUID,
        host_log_read_request: pb.HostLogReadRequest,
    ) -> bool: ...


def _timestamp(moment: datetime) -> Timestamp:
    timestamp = Timestamp()
    timestamp.FromDatetime(moment)
    return timestamp


class HostLogReadBroker:
    """Issues host log reads and awaits their answers."""

    def __init__(self) -> None:
        self._pending = PendingInferenceNodeAnswers("host log read")

    @property
    def pending_count(self) -> int:
        return self._pending.pending_count

    def resolve(self, inference_node_message: pb.InferenceNodeMessage) -> bool:
        """Hand an arriving answer to whoever asked. False when nobody is waiting."""
        if inference_node_message.WhichOneof("payload") != _ANSWER_KIND:
            return False
        return self._pending.resolve(
            inference_node_message.host_log_read_result.request_id,
            inference_node_message,
        )

    async def read(
        self,
        sender: HostLogReadRequestSender,
        inference_node_id: uuid.UUID,
        *,
        host_log: HostLogName,
        since: datetime,
        until: datetime | None,
        deadline_seconds: float | None = None,
    ) -> HostLogView:
        """Ask the node for one log of its machine over the window, at the node's own
        bounds (the most any answer holds).

        Raises ``InferenceNodeDidNotAccept`` (not sent from this instance),
        ``InferenceNodeDidNotAnswer`` (no answer within the deadline),
        ``HostLogReadRefused`` (the node could not, with its code and reason), or
        ``UnsupportedInferenceNodeAnswer`` (an answer missing what the contract says it
        always carries).
        """
        deadline_seconds = (
            HOST_LOG_READ_DEADLINE_SECONDS if deadline_seconds is None else deadline_seconds
        )
        request = pb.HostLogReadRequest(
            request_id=str(uuid.uuid4()),
            host_log=HOST_LOG_OF_NAME[host_log],
            since=_timestamp(since),
            max_lines=HOST_LOG_READ_MAXIMUM_LINES,
            max_bytes=HOST_LOG_READ_MAXIMUM_BYTES,
        )
        if until is not None:
            request.until.CopyFrom(_timestamp(until))
        message = await self._pending.send_and_await(
            request_id=request.request_id,
            expected_kind=_ANSWER_KIND,
            send=lambda: sender.send_host_log_read_request(inference_node_id, request),
            not_sent_message=(
                f"the request to read the {host_log} log of inference node "
                f"{inference_node_id} was not sent: it holds no management stream on this "
                "control-plane backend instance"
            ),
            deadline_seconds=deadline_seconds,
            no_answer_message=(
                f"inference node {inference_node_id} did not answer the read of its "
                f"{host_log} log within {deadline_seconds:.0f}s: its management stream may "
                "have ended"
            ),
        )
        return host_log_from_protobuf(message.host_log_read_result)

    async def aclose(self) -> None:
        """Fail every open request, so no waiter outlives this instance."""
        self._pending.close()
