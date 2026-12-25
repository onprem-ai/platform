"""Restarting an inference node's software from the control plane.

Command-oriented: the operator asks one inference node to restart, and the node answers
before it stops. The restart is the software update's own restart-by-exit without a
version switch: the node stops gracefully, its service manager starts it again, and the
reconnecting node on the Servers page is the completion signal. The replicas it runs keep
serving and are adopted by the restarted process.

Every refusal the operator can resolve is a 409 naming what to do next: the node is not
connected, did not confirm in time, or has no service manager to start it again. A
failure no operator action can fix -- a refusal this control plane does not know -- is a
500 that names the error report written for it.
"""

import logging
import uuid
from typing import Annotated, NoReturn

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.database import end_transaction_before_waiting, get_session
from control_plane.inference_node_requests import (
    InferenceNodeDidNotAccept,
    InferenceNodeDidNotAnswer,
)
from control_plane.inference_node_restart.broker import (
    InferenceNodeRestartBroker,
    InferenceNodeRestartRequestSender,
)
from control_plane.inference_node_restart.domain import (
    UNSUPERVISED_CODE,
    InferenceNodeRestartRefused,
    RestartInferenceNodeRequest,
    RestartInferenceNodeView,
)
from control_plane.models import InferenceNodeRow
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui
from control_plane.error_reports.domain import ExpectedWaitRefusal

logger = logging.getLogger(__name__)
router = APIRouter(prefix="/api/v1/inference-nodes", tags=["inference nodes"])

RESTART_ROUTE = "/api/v1/inference-nodes/restart"
AUDIT_ACTION = "inference-node.restart"


class _InferenceNode(BaseModel):
    """What the route needs to know about the node it is asking."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    inference_node_id: uuid.UUID
    display_name: str


@router.post(
    "/restart", summary="Restart an inference node's software", **admin_ui(audited(AUDIT_ACTION))
)
async def restart_inference_node(
    payload: RestartInferenceNodeRequest,
    request: Request,
    administrator: Annotated[User, Depends(require_permission(Permission.INFERENCE_NODES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> RestartInferenceNodeView:
    """Ask the inference node to restart its software.

    Answers once the node accepted, before it has stopped. The node then disconnects and
    reconnects within moments; the replicas it runs keep serving throughout.
    """
    inference_node = await _require_inference_node(database_session, payload.inference_node_id)
    sender, broker = _require_command_path(request)
    logger.info(
        "Operator %s requested restarting inference node %s (%s)",
        administrator.username,
        inference_node.display_name,
        inference_node.inference_node_id,
    )
    await end_transaction_before_waiting(database_session)
    try:
        restarted = await broker.restart(sender, inference_node.inference_node_id)
    except Exception as error:
        logger.warning(
            "Operator %s's request to restart inference node %s (%s) did not complete (%s): %s",
            administrator.username,
            inference_node.display_name,
            inference_node.inference_node_id,
            type(error).__name__,
            error,
        )
        # The refused or failed attempt is audited by the error handler, after it wrote
        # the error report, so the audit record links that report (audit_refusals.py).
        _raise_for(error, inference_node)

    logger.info(
        "Inference node %s (%s) accepted the restart requested by operator %s",
        inference_node.display_name,
        inference_node.inference_node_id,
        administrator.username,
    )
    await _record_restart_audit(
        database_session, administrator, inference_node, outcome="succeeded", outcome_reason=None
    )
    return restarted


def _raise_for(error: Exception, inference_node: _InferenceNode) -> NoReturn:
    """The one mapping from a restart that did not start to what the operator is told."""
    node = inference_node.display_name
    if isinstance(error, InferenceNodeRestartRefused):
        if error.code == UNSUPERVISED_CODE:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail=(
                    f"Inference node {node} runs from a development checkout, not an installed "
                    "service, so nothing would start it again and it was not restarted. Restart "
                    "it on the machine itself."
                ),
            ) from error
        # A code this control plane does not know: nothing the operator does resolves it.
        raise _defect(
            f"Inference node {node} refused the restart for a reason this control plane does not "
            "recognize, and kept running. This is a defect, not something you can fix from here."
        ) from error
    if isinstance(error, InferenceNodeDidNotAccept):
        raise ExpectedWaitRefusal(
            (
                f"Inference node {node} is not connected to the control plane right now, so it "
                "was not restarted. Check under Servers that the node shows as connected, then "
                "try again."
            ),
        ) from error
    if isinstance(error, InferenceNodeDidNotAnswer):
        # 409, not 504: a missing answer is resolved by the operator checking and retrying,
        # and every 5xx here is answered as a defect with an error report.
        raise ExpectedWaitRefusal(
            (
                f"Inference node {node} did not confirm the restart in time. Its connection to "
                "the control plane may have dropped, or it may be restarting already. Check "
                f"under Servers whether {node} reconnects within a minute, and try again if it "
                "does not."
            ),
        ) from error
    # A defect in sending the request: ours.
    raise _defect(
        f"The control plane could not complete the restart request for inference node {node}. "
        "This is a defect, not something you can fix from here."
    ) from error


def _defect(what_happened: str) -> HTTPException:
    """A 500 the error handler turns into an error report named in the response.

    The technical detail -- the node's code and reason -- is the chained exception, which
    the report package keeps with its frames.
    """
    return HTTPException(
        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
        detail=(
            f"{what_happened} An error report has been generated; contact support with the "
            "error report id in this response."
        ),
    )


async def _record_restart_audit(
    database_session: AsyncSession,
    administrator: User,
    inference_node: _InferenceNode,
    *,
    outcome: str,
    outcome_reason: str | None,
) -> None:
    """One audit record per attempt, whatever its outcome: nothing else is written by
    this route, so the record commits on its own."""
    await record_audit(
        database_session,
        action=AUDIT_ACTION,
        trigger=AuditTrigger(
            kind="api",
            context={"method": "POST", "route": RESTART_ROUTE, "request_id": str(uuid.uuid4())},
        ),
        actor=UserActor.of(administrator),
        inference_node_id=inference_node.inference_node_id,
        targets=[AuditTarget(kind="inference-node", id=str(inference_node.inference_node_id))],
        parameters={},
        outcome=outcome,
        outcome_reason=outcome_reason,
    )
    await database_session.commit()


async def _require_inference_node(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> _InferenceNode:
    """Reject an unknown node before anything is sent: a mistyped id must not look like
    a node that is offline."""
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
            detail=f"No inference node with id {inference_node_id} is known to this control plane.",
        )
    return _InferenceNode(inference_node_id=inference_node_id, display_name=display_name)


def _require_command_path(
    request: Request,
) -> tuple[InferenceNodeRestartRequestSender, InferenceNodeRestartBroker]:
    """Both halves of the command path must exist on this control-plane backend instance;
    they are absent only while it starts."""
    sender = getattr(request.app.state, "inference_management_service", None)
    broker = getattr(request.app.state, "inference_node_restart_broker", None)
    if sender is None or broker is None:
        logger.warning(
            "An inference node restart arrived before this control-plane backend instance "
            "could send it (inference management service present: %s, inference node "
            "restart broker present: %s)",
            sender is not None,
            broker is not None,
        )
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "The control plane is still starting and cannot reach inference nodes yet, so "
                "the inference node was not restarted. Try again in a moment."
            ),
        )
    return sender, broker
