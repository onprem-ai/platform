"""The outcomes of one control-plane request answered by an inference node on its stream.

Every request/answer command -- inspecting GPU processes, stopping one, changing the model
weights directory -- ends in one of the same three failures before its own answer is
read: the request could not be sent from this control-plane backend instance, the node
never answered, or the node answered with its own refusal. One set of classes, so every
route maps the same failure the same way; the messages are each broker's own, because
only the broker knows what was asked.

These messages are engineering text for logs and error reports. A route translates them
into operator wording with ``answer_refusal_of`` before anything reaches an operator, and
checks the node and the command path before it asks with ``require_inference_node`` and
``require_command_path``: one wording and one status per failure, whichever object the
route asks about.
"""

import asyncio
import logging
import uuid
from collections.abc import Callable
from typing import Any, TypeVar, cast

from fastapi import HTTPException, Request, status
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.error_reports.domain import REFUSAL_CODE_HEADER, ExpectedWaitRefusal
from control_plane.models import InferenceNodeRow
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger(__name__)


class InferenceNodeDidNotAccept(RuntimeError):
    """The node holds no management stream on this instance, so nothing was asked."""


class InferenceNodeReportedFailure(RuntimeError):
    """The node answered and said it could not do it, with its own code and reason."""

    def __init__(self, code: str, message: str) -> None:
        super().__init__(f"{code}: {message}")
        self.code = code
        self.detail = message


class InferenceNodeDidNotAnswer(RuntimeError):
    """The request reached the node's stream and no reply came within the deadline."""


class UnsupportedInferenceNodeAnswer(RuntimeError):
    """The node answered with something this control plane cannot read: a value newer
    than it can name, or an answer missing what the contract says it always carries."""


class PendingInferenceNodeAnswers:
    """The requests this control-plane backend instance is waiting on, keyed by request_id.

    One implementation of the request/answer correlation every broker shares. An answer is
    matched by (request_id, kind), never by the id alone: a node answering one request
    with another request's payload must not resolve it. A reply for a request nobody waits
    on is logged and dropped -- it timed out or was answered twice, and the operator has
    already been told the outcome.

    Only requests this instance issued are held here. A request whose node holds its
    management stream on another instance cannot be sent from this one; the handoff is
    GitHub issue #90 ("Hand request/answer commands to the control-plane backend instance
    that holds the inference node's management stream").
    """

    def __init__(self, what: str) -> None:
        # What these requests are about, for log lines: "compute-device process",
        # "cached file set directory".
        self._what = what
        self._pending: dict[str, tuple[str, asyncio.Future[pb.InferenceNodeMessage]]] = {}

    @property
    def pending_count(self) -> int:
        return len(self._pending)

    def open(self, request_id: str, expected_kind: str) -> asyncio.Future[pb.InferenceNodeMessage]:
        loop = asyncio.get_running_loop()
        future: asyncio.Future[pb.InferenceNodeMessage] = loop.create_future()
        self._pending[request_id] = (expected_kind, future)
        return future

    def resolve(self, request_id: str, inference_node_message: pb.InferenceNodeMessage) -> bool:
        """Hand an arriving answer to whoever asked. False when nobody is waiting."""
        payload = inference_node_message.WhichOneof("payload")
        pending_entry = self._pending.get(request_id)
        if pending_entry is None:
            logger.info(
                "Dropped a %s %s answer for request %s: this control-plane backend "
                "instance is not waiting on it, so it timed out or was answered twice",
                self._what,
                payload,
                request_id,
            )
            return False
        expected_kind, pending = pending_entry
        if expected_kind != payload:
            # Peeked, not popped: a wrong-kind answer must not consume the
            # entry the right kind is still on its way to answer.
            logger.warning(
                "Dropped a %s %s answer for request %s, which was waiting for a %s "
                "answer: a reply of the wrong kind never resolves the request it does "
                "not answer",
                self._what,
                payload,
                request_id,
                expected_kind,
            )
            return False
        self._pending.pop(request_id, None)
        if pending.done():
            return False
        pending.set_result(inference_node_message)
        return True

    def abandon(self, request_id: str, reason: str) -> None:
        """Stop waiting for an answer, with the reason the requester is about to give."""
        pending_entry = self._pending.pop(request_id, None)
        pending = pending_entry[1] if pending_entry is not None else None
        if pending is not None and not pending.done():
            pending.cancel()
            logger.info("Abandoned %s request %s: %s", self._what, request_id, reason)

    async def send_and_await(
        self,
        *,
        request_id: str,
        expected_kind: str,
        send: Callable[[], bool],
        not_sent_message: str,
        deadline_seconds: float,
        no_answer_message: str,
    ) -> pb.InferenceNodeMessage:
        """Open the request, send it, and wait for its answer within the deadline.

        ``send`` is the management service's synchronous enqueue: it returns whether the
        node holds its management stream on this instance.
        """
        future = self.open(request_id, expected_kind)
        try:
            sent = send()
        except Exception:
            # A sender that raises (a wiring defect, a stream that died under the
            # send) must not leave its future pending forever: abandoned, then the
            # defect propagates as itself.
            self.abandon(request_id, "the send itself failed")
            raise
        if not sent:
            self.abandon(request_id, "the inference node holds no management stream here")
            raise InferenceNodeDidNotAccept(not_sent_message)
        try:
            return await asyncio.wait_for(future, timeout=deadline_seconds)
        except TimeoutError as error:
            self.abandon(request_id, f"no answer within {deadline_seconds:.0f}s")
            raise InferenceNodeDidNotAnswer(no_answer_message) from error
        except asyncio.CancelledError:
            self.abandon(request_id, "the waiting request was cancelled")
            raise

    def close(self) -> None:
        """Fail every open request. A waiter left hanging on a closing instance would
        block shutdown until its own deadline while nobody can still answer it."""
        pending = dict(self._pending)
        self._pending.clear()
        for request_id, (_kind, future) in pending.items():
            if not future.done():
                future.set_exception(
                    InferenceNodeDidNotAnswer(
                        f"the control-plane backend instance holding request {request_id} is "
                        "shutting down; the inference node's answer has nowhere to go"
                    )
                )
        logger.info("Closed %d open %s request(s)", len(pending), self._what)


def answer_refusal_of(
    error: Exception,
    *,
    node: str,
    what: str,
    expected_codes: frozenset[str] = frozenset(),
) -> HTTPException:
    """The one mapping from a failed request/answer command to what the operator is told.

    ``node`` is the inference node's display name; ``what`` names the request in operator
    words, as the object of a sentence ("the inspection of container engine", "the read
    of the kernel log"). Not connected is a wait (409); no answer in time is a 504; the
    node's own refusal is a 502 carrying its code and complete reason, except a code in
    ``expected_codes`` -- a refusal the operator resolves on the machine -- which is a 409
    with the code in ``REFUSAL_CODE_HEADER``. Any other exception is re-raised as itself.
    """
    if isinstance(error, InferenceNodeDidNotAccept):
        return ExpectedWaitRefusal(
            f"Inference node {node} is not connected to the control plane right now, so "
            f"{what} was not sent.\nFix: check under Servers that the node shows as "
            "connected, then try again."
        )
    if isinstance(error, InferenceNodeDidNotAnswer):
        return HTTPException(
            status_code=status.HTTP_504_GATEWAY_TIMEOUT,
            detail=(
                f"Inference node {node} did not answer {what} in time.\n"
                "Cause: its connection to the control plane may have dropped, or it runs a "
                "release too old to answer.\nFix: check under Servers that it is connected "
                "and up to date, then try again."
            ),
        )
    if isinstance(error, InferenceNodeReportedFailure):
        detail = f"Inference node {node} could not complete {what} ({error.code}): {error.detail}"
        if error.code in expected_codes:
            return HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail=detail,
                headers={REFUSAL_CODE_HEADER: error.code},
            )
        return HTTPException(status_code=status.HTTP_502_BAD_GATEWAY, detail=detail)
    if isinstance(error, UnsupportedInferenceNodeAnswer):
        return HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail=(
                f"Inference node {node} answered {what}, but this control plane cannot read "
                f"the answer: {error}"
            ),
        )
    raise error


async def require_inference_node(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> str:
    """Refuse an unknown node before anything is sent, and answer its display name.

    Without this check a mistyped id is indistinguishable from a node whose connection is
    down, and an operator chasing a phantom offline node wastes the time it takes to find
    out the id was never theirs.
    """
    display_name = (
        await database_session.execute(
            select(InferenceNodeRow.display_name).where(
                InferenceNodeRow.inference_node_id == inference_node_id
            )
        )
    ).scalar_one_or_none()
    if display_name is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No inference node with id {inference_node_id} is known to this control "
                "plane. inference-nodes/list answers the inference nodes there are."
            ),
        )
    return display_name


_Broker = TypeVar("_Broker")


def require_command_path(
    request: Request, *, broker_attribute: str, broker_type: type[_Broker], what: str
) -> tuple[Any, _Broker]:
    """Both halves of a request/answer command path must exist on this control-plane
    backend instance: the inference management service that sends, and the broker in
    ``app.state.<broker_attribute>`` that waits for the answer. They are absent only while
    the instance starts. ``what`` names the request as in ``answer_refusal_of``.

    The sender is answered untyped: each broker's methods name the sender protocol they
    take, and the management service is the one implementation of every one of them.
    """
    sender = getattr(request.app.state, "inference_management_service", None)
    broker = getattr(request.app.state, broker_attribute, None)
    if sender is None or broker is None:
        logger.warning(
            "Refused %s: it arrived before this control-plane backend instance could send "
            "it (inference management service present: %s, %s present: %s)",
            what,
            sender is not None,
            broker_type.__name__,
            broker is not None,
        )
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "The control plane is still starting and cannot reach inference nodes yet, "
                f"so {what} was not sent.\nFix: try again in a moment."
            ),
        )
    return sender, cast(_Broker, broker)
