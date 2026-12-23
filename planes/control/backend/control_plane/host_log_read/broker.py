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
    REQUEST_INVALID_CODE,
    HostLogName,
    HostLogReadRefused,
    HostLogView,
    ReplicaOutputReadUnsupported,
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
        return await self._ask(
            sender,
            inference_node_id,
            pb.HostLogReadRequest(host_log=HOST_LOG_OF_NAME[host_log]),
            log_words=f"its {host_log} log",
            since=since,
            until=until,
            deadline_seconds=deadline_seconds,
        )

    async def read_replica_output(
        self,
        sender: HostLogReadRequestSender,
        inference_node_id: uuid.UUID,
        *,
        inference_service_replica_id: str,
        since: datetime | None,
        until: datetime | None,
    ) -> HostLogView:
        """Ask the node what the processes of one replica printed: the newest lines of the
        window at the node's own bounds, whatever their age without ``since``.

        Raises as ``read`` does, and ``ReplicaOutputReadUnsupported`` for a node of a
        release before this read: it does not know the log and says the request is
        invalid, which a node that knows it never says of this request.
        """
        try:
            return await self._ask(
                sender,
                inference_node_id,
                pb.HostLogReadRequest(
                    host_log=pb.HOST_LOG_INFERENCE_SERVICE_REPLICA_OUTPUT,
                    inference_service_replica_id=inference_service_replica_id,
                ),
                log_words=f"the output of replica {inference_service_replica_id}",
                since=since,
                until=until,
                deadline_seconds=HOST_LOG_READ_DEADLINE_SECONDS,
            )
        except HostLogReadRefused as refusal:
            if refusal.code == REQUEST_INVALID_CODE:
                raise ReplicaOutputReadUnsupported(str(refusal)) from refusal
            raise

    async def _ask(
        self,
        sender: HostLogReadRequestSender,
        inference_node_id: uuid.UUID,
        request: pb.HostLogReadRequest,
        *,
        log_words: str,
        since: datetime | None,
        until: datetime | None,
        deadline_seconds: float,
    ) -> HostLogView:
        request.request_id = str(uuid.uuid4())
        request.max_lines = HOST_LOG_READ_MAXIMUM_LINES
        request.max_bytes = HOST_LOG_READ_MAXIMUM_BYTES
        if since is not None:
            request.since.CopyFrom(_timestamp(since))
        if until is not None:
            request.until.CopyFrom(_timestamp(until))
        message = await self._pending.send_and_await(
            request_id=request.request_id,
            expected_kind=_ANSWER_KIND,
            send=lambda: sender.send_host_log_read_request(inference_node_id, request),
            not_sent_message=(
                f"the request to inference node {inference_node_id} to read {log_words} "
                "was not sent: it holds no management stream on this "
                "control-plane backend instance"
            ),
            deadline_seconds=deadline_seconds,
            no_answer_message=(
                f"inference node {inference_node_id} did not answer the read of "
                f"{log_words} within {deadline_seconds:.0f}s: its management stream may "
                "have ended"
            ),
        )
        return host_log_from_protobuf(message.host_log_read_result)

    async def aclose(self) -> None:
        """Fail every open request, so no waiter outlives this instance."""
        self._pending.close()
