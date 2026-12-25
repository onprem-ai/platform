"""Starting and ending an inference node's maintenance from the control plane.

Command-oriented: the operator asks one inference node to start or end its maintenance,
and the node answers once the change is recorded. The node owns the maintenance; the
request id of a start is both what the node records as its requester and what the audit
record's trigger carries, so ``GET /api/v1/audit-log/list?trigger_ref=<request id>`` names
who started it.

Every refusal the operator can resolve is a 409 naming what to do next: the node is not
connected, did not answer in time, is already in maintenance, is not in maintenance, or a
software update owns its maintenance. A refusal this control plane does not know is a
500 that names the error report written for it.
"""

import logging
import uuid
from datetime import UTC, datetime
from typing import Annotated, NoReturn

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.admin_ui import admin_ui
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.database import end_transaction_before_waiting, get_session
from control_plane.error_reports.domain import REFUSAL_CODE_HEADER, ExpectedWaitRefusal
from control_plane.inference_node_maintenance.broker import (
    InferenceNodeMaintenanceBroker,
    MaintenanceRequestSender,
)
from control_plane.inference_node_maintenance.observed import record_maintenance_view
from control_plane.inference_node_maintenance.domain import (
    EndMaintenanceRequest,
    InferenceNodeMaintenanceAnswer,
    InferenceNodeMaintenanceRefused,
    FIRST_STABLE_RELEASE_WITH_MAINTENANCE,
    MAINTENANCE_DEADLINE_SECONDS,
    StartMaintenanceRequest,
    node_has_maintenance,
)
from control_plane.inference_node_requests import InferenceNodeDidNotAccept, InferenceNodeDidNotAnswer
from control_plane.models import InferenceNodeRow
from control_plane.permissions import Permission
from control_plane.request_identity import source_address_of
from control_plane.schemas import User

logger = logging.getLogger(__name__)
router = APIRouter(prefix="/api/v1/inference-nodes", tags=["inference nodes"])

START_ROUTE = "/api/v1/inference-nodes/start-maintenance"
END_ROUTE = "/api/v1/inference-nodes/end-maintenance"
START_ACTION = "inference-node.start-maintenance"
END_ACTION = "inference-node.end-maintenance"

#: The node's refusal codes this control plane answers as the operator's to resolve.
_ALREADY_STARTED = "maintenance-already-started"
_NOT_STARTED = "maintenance-not-started"
_ENDED_BY_SOFTWARE_UPDATE = "maintenance-ended-by-software-update"
_NOT_PERSISTED = "maintenance-not-persisted"


class _InferenceNode(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    inference_node_id: uuid.UUID
    display_name: str
    lifecycle_manager_version: str


@router.post(
    "/start-maintenance",
    summary="Start an inference node's maintenance",
    **admin_ui(audited(START_ACTION)),
)
async def start_inference_node_maintenance(
    payload: StartMaintenanceRequest,
    request: Request,
    administrator: Annotated[User, Depends(require_permission(Permission.INFERENCE_NODES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> InferenceNodeMaintenanceAnswer:
    """Stop one inference node taking work for a while, without changing what is deployed.

    The node pauses its model downloads at once and starts no new model or job. Its
    running models keep serving and its running jobs (benchmarks) keep running until the
    grace period ends (grace_period_seconds, default 180, 3 minutes); then the node stops them. The
    deployed models stay deployed: models placed on the node meanwhile, and the ones it
    stopped, start when maintenance ends (POST /api/v1/inference-nodes/end-maintenance).
    A job stopped by maintenance is not run again. The node keeps its maintenance across
    restarts and reports it in its list entry (GET /api/v1/inference-nodes/list,
    ``maintenance``). Answers the node's maintenance once it is recorded, in phase
    entering-maintenance.

    Refused with 404 for an unknown node, and with 409 when the node is not connected,
    did not answer in time, or is entering or in maintenance already.
    """
    inference_node = await _require_inference_node(database_session, payload.inference_node_id)
    sender, broker = _require_command_path(request)
    request_id = str(uuid.uuid4())
    # The refused or failed audit record names the same request id as the node's.
    request.state.audit_request_id = request_id
    await end_transaction_before_waiting(database_session)
    try:
        maintenance = await broker.start(
            sender,
            inference_node.inference_node_id,
            request_id=request_id,
            note=payload.note,
            grace_period_seconds=payload.grace_period_seconds,
        )
    except Exception as error:
        logger.warning(
            "Operator %s's request to start the maintenance of inference node %s (%s) did not "
            "complete (%s): %s",
            administrator.username,
            inference_node.display_name,
            inference_node.inference_node_id,
            type(error).__name__,
            error,
        )
        _raise_for(error, inference_node, "start", request_id)
    await record_audit(
        database_session,
        action=START_ACTION,
        trigger=AuditTrigger(
            kind="api", context={"method": "POST", "route": START_ROUTE, "request_id": request_id}
        ),
        actor=UserActor.of(administrator),
        client_ip=source_address_of(request),
        inference_node_id=inference_node.inference_node_id,
        targets=[AuditTarget(kind="inference-node", id=str(inference_node.inference_node_id))],
        parameters={"note": payload.note, "grace_period_seconds": payload.grace_period_seconds},
        outcome="succeeded",
    )
    # The node's answer is its maintenance now: the card shows it at once, not at the
    # node's next snapshot, which records the same.
    await record_maintenance_view(
        database_session, inference_node.inference_node_id, maintenance, datetime.now(UTC)
    )
    await database_session.commit()
    return InferenceNodeMaintenanceAnswer(inference_node_id=inference_node.inference_node_id, maintenance=maintenance)


@router.post(
    "/end-maintenance",
    summary="End an inference node's maintenance",
    **admin_ui(audited(END_ACTION)),
)
async def end_inference_node_maintenance(
    payload: EndMaintenanceRequest,
    request: Request,
    administrator: Annotated[User, Depends(require_permission(Permission.INFERENCE_NODES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> InferenceNodeMaintenanceAnswer:
    """Make one inference node take work again.

    The node starts its deployed models again and continues the paused downloads; a job
    stopped by maintenance is not run again. It ends a maintenance started from the
    control plane or on the machine (onprem-ai-node maintenance), and one the node started
    for its own shutdown, while the node is entering it or in it. Answers the node's
    maintenance, in phase accepting-work, once the node accepts work: its models are then
    starting, not yet serving.

    Refused with 404 for an unknown node, and with 409 when the node is not connected,
    did not answer in time, is not in maintenance, or its software update owns the
    maintenance (the update ends it itself).
    """
    inference_node = await _require_inference_node(database_session, payload.inference_node_id)
    sender, broker = _require_command_path(request)
    request_id = str(uuid.uuid4())
    # The refused or failed audit record names the same request id as the node's.
    request.state.audit_request_id = request_id
    await end_transaction_before_waiting(database_session)
    try:
        maintenance = await broker.end(sender, inference_node.inference_node_id, request_id=request_id)
    except Exception as error:
        logger.warning(
            "Operator %s's request to end the maintenance of inference node %s (%s) did not "
            "complete (%s): %s",
            administrator.username,
            inference_node.display_name,
            inference_node.inference_node_id,
            type(error).__name__,
            error,
        )
        _raise_for(error, inference_node, "end", request_id)
    await record_audit(
        database_session,
        action=END_ACTION,
        trigger=AuditTrigger(
            kind="api", context={"method": "POST", "route": END_ROUTE, "request_id": request_id}
        ),
        actor=UserActor.of(administrator),
        client_ip=source_address_of(request),
        inference_node_id=inference_node.inference_node_id,
        targets=[AuditTarget(kind="inference-node", id=str(inference_node.inference_node_id))],
        parameters={},
        outcome="succeeded",
    )
    # The node's answer is its maintenance now: the card shows it at once, not at the
    # node's next snapshot, which records the same.
    await record_maintenance_view(
        database_session, inference_node.inference_node_id, maintenance, datetime.now(UTC)
    )
    await database_session.commit()
    return InferenceNodeMaintenanceAnswer(inference_node_id=inference_node.inference_node_id, maintenance=maintenance)


def _raise_for(error: Exception, inference_node: _InferenceNode, command: str, request_id: str) -> NoReturn:
    """The one mapping from a command that did not complete to what the operator is told."""
    node = inference_node.display_name
    if isinstance(error, InferenceNodeMaintenanceRefused):
        if error.code == _ALREADY_STARTED:
            raise _refused(
                f"Inference node {node}: {error.detail} Nothing was changed.", error.code
            ) from error
        if error.code == _NOT_STARTED:
            raise _refused(
                f"Inference node {node} is not in maintenance: it takes work. Nothing was changed.",
                error.code,
            ) from error
        if error.code == _ENDED_BY_SOFTWARE_UPDATE:
            raise _refused(
                f"Inference node {node} is in maintenance for its software update, which ends "
                "the maintenance itself once the update is installed. Nothing was changed.",
                error.code,
            ) from error
        if error.code == _NOT_PERSISTED:
            raise ExpectedWaitRefusal(
                f"Inference node {node} could not record the change of its maintenance: {error.detail}",
                error.code,
            ) from error
        raise _defect(
            f"Inference node {node} refused to {command} its maintenance for a reason this control "
            "plane does not recognize. This is a defect, not something you can fix from here."
        ) from error
    if isinstance(error, InferenceNodeDidNotAccept):
        raise ExpectedWaitRefusal(
            f"Inference node {node} is not connected to the control plane right now, so its "
            f"maintenance was not {'started' if command == 'start' else 'ended'}. Check under "
            "Servers that the node shows as connected, then try again. On the machine itself, "
            f"run sudo onprem-ai-node maintenance {command}.",
            "inference-node-not-connected",
        ) from error
    if isinstance(error, InferenceNodeDidNotAnswer):
        raise ExpectedWaitRefusal(
            f"Inference node {node} did not confirm the {command} of its maintenance within "
            f"{MAINTENANCE_DEADLINE_SECONDS:.0f} seconds. Its connection to the control plane may "
            "have dropped. Read its maintenance on its card under Servers: the change may have "
            f"been made after all (the node records request {request_id} as who asked). Try "
            "again if it was not.",
            "inference-node-did-not-answer",
        ) from error
    raise _defect(
        f"The control plane could not complete the {command} of the maintenance of inference node "
        f"{node}. This is a defect, not something you can fix from here."
    ) from error


def _refused(detail: str, refusal_code: str) -> HTTPException:
    """A 409 the operator resolves, with the node's code for a script or an agent."""
    return HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail=detail,
        headers={REFUSAL_CODE_HEADER: refusal_code},
    )


def _defect(what_happened: str) -> HTTPException:
    """A 500 the error handler turns into an error report named in the response."""
    return HTTPException(
        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
        detail=(
            f"{what_happened} An error report has been generated; contact support with the "
            "error report id in this response."
        ),
    )


async def _require_inference_node(database_session: AsyncSession, inference_node_id: uuid.UUID) -> _InferenceNode:
    """Reject an unknown node, and one of a release without maintenance, before anything
    is sent: such a node ignores the command, and the caller would wait for nothing."""
    row = (
        await database_session.execute(
            select(InferenceNodeRow.display_name, InferenceNodeRow.lifecycle_manager_version).where(
                InferenceNodeRow.inference_node_id == inference_node_id
            )
        )
    ).tuples().one_or_none()
    if row is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"No inference node with id {inference_node_id} is known to this control plane.",
        )
    display_name, lifecycle_manager_version = row
    if not node_has_maintenance(lifecycle_manager_version):
        raise _refused(
            f"Inference node {display_name} runs {lifecycle_manager_version}, a release without "
            f"maintenance. Update it to {FIRST_STABLE_RELEASE_WITH_MAINTENANCE} or later from its "
            "menu on the Servers page (Software update). Nothing was changed.",
            "maintenance-not-supported",
        )
    return _InferenceNode(
        inference_node_id=inference_node_id,
        display_name=display_name,
        lifecycle_manager_version=lifecycle_manager_version,
    )


def _require_command_path(request: Request) -> tuple[MaintenanceRequestSender, InferenceNodeMaintenanceBroker]:
    """Both halves of the command path exist on this instance; absent only while it starts."""
    sender = getattr(request.app.state, "inference_management_service", None)
    broker = getattr(request.app.state, "inference_node_maintenance_broker", None)
    if sender is None or broker is None:
        logger.warning(
            "An inference node maintenance command arrived before this control-plane backend "
            "instance could send it (inference management service present: %s, maintenance "
            "broker present: %s)",
            sender is not None,
            broker is not None,
        )
        raise ExpectedWaitRefusal(
            "The control plane is still starting and cannot reach inference nodes yet, so the "
            "maintenance command was not sent. Try again in a moment."
        )
    return sender, broker
