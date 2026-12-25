"""Operator-facing commands over a node's GPUs: look, and stop one thing.

Command-oriented, because neither call is CRUD: each asks an inference node to perform
something and reports what happened. Both answers are the node's own words -- this layer
adds no interpretation of ownership or safety, by design. The rules that decide whether a
process may be stopped live on the node, where the GPU is, and are the same rules its CLI
applies.

A 5xx here reaches the operator as a 500 that names an error report, because this control
plane records every server-side failure as one. The intended status is still written down
because it says which side failed -- the node refused, the node never answered, the node
is newer than the control plane -- and what must survive the trip is the detail, which is
the node's own complete reason. The tests assert the reason arrives, not the number.

A refusal is a success at the HTTP layer. `POST .../terminate-process` without `force`
asks "stop this if the policy allows it"; the policy answering "no, and here is why, and
here is what is left on the device" is that question being answered, not a failed call.
The outcome is in the body, and `force` is what changes the question.
"""

import logging
import uuid
from typing import Annotated

from fastapi import APIRouter, Depends, HTTPException, Request, status
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.compute_device_processes.broker import ComputeDeviceProcessBroker
from control_plane.compute_device_processes.domain import (
    ComputeDeviceProcessInspectionView,
    InspectComputeDeviceProcessesRequest,
    TerminateComputeDeviceProcessRequest,
    TerminateComputeDeviceProcessView,
)
from control_plane.database import end_transaction_before_waiting, get_session
from control_plane.inference_node_requests import (
    answer_refusal_of,
    require_command_path,
    require_inference_node,
)
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui

logger = logging.getLogger(__name__)
router = APIRouter(prefix="/api/v1/inference-nodes", tags=["compute devices"])


@router.post(
    "/compute-devices/inspect-processes",
    summary="List the processes holding this inference node's compute devices", **admin_ui(shared_with_agents()))
async def inspect_compute_device_processes(
    payload: InspectComputeDeviceProcessesRequest,
    request: Request,
    authenticated_user: Annotated[object, Depends(require_permission(Permission.INFERENCE_NODES_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> ComputeDeviceProcessInspectionView:
    """Return every process the inference node found holding a compute device, with the
    evidence behind each ownership verdict and the boundaries of what was sampled.

    Deliberately does not include what the driver could not see: a kernel driver with no
    per-process context, or a process the vendor interface does not report, is absent and
    is not guessed at. `source_notes` records which parts of the question went unanswered.
    """
    del authenticated_user
    what = "the inspection of the processes holding its GPUs"
    inference_node_id, display_name = await _require_inference_node(
        database_session, payload.inference_node_id
    )
    sender, broker = require_command_path(
        request,
        broker_attribute="compute_device_process_broker",
        broker_type=ComputeDeviceProcessBroker,
        what=what,
    )
    await end_transaction_before_waiting(database_session)
    try:
        return await broker.inspect(
            sender,
            inference_node_id,
            compute_device_id=payload.compute_device_id,
        )
    except Exception as error:
        raise answer_refusal_of(error, node=display_name, what=what) from error


@router.post(
    "/compute-devices/terminate-process",
    summary="Stop one process holding a compute device on an inference node", **admin_ui())
async def terminate_compute_device_process(
    payload: TerminateComputeDeviceProcessRequest,
    request: Request,
    administrator: Annotated[User, Depends(require_permission(Permission.INFERENCE_NODES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> TerminateComputeDeviceProcessView:
    """Stop one process, or report precisely why the node would not.

    A `reason` is required: this stops a running workload, and the node logs it alongside
    the outcome, which is the only durable trace of who asked and why. `force` overrides a
    policy refusal, never a structural one -- an ancestor of the lifecycle manager, a
    kernel thread, or a process the node cannot see clearly enough to name is refused
    whatever `force` says, because those are how a GPU node ends up killing its own
    supervisor or an unrelated tenant.

    When something was actually attempted, the answer carries a fresh observation of that
    device, so an operator sees what is left rather than trusting that the kill landed. A
    refusal carries none: nothing was attempted, nothing changed, and the list already on
    screen is still true.
    """
    what = f"the request to stop process {payload.process_id} on its GPUs"
    inference_node_id, display_name = await _require_inference_node(
        database_session, payload.inference_node_id
    )
    sender, broker = require_command_path(
        request,
        broker_attribute="compute_device_process_broker",
        broker_type=ComputeDeviceProcessBroker,
        what=what,
    )
    logger.info(
        "Operator %s requested stopping compute-device process %s on inference node %s "
        "(force=%s): %s",
        administrator.username,
        payload.process_id,
        inference_node_id,
        payload.force,
        payload.reason,
    )
    await end_transaction_before_waiting(database_session)
    try:
        return await broker.terminate(
            sender,
            inference_node_id,
            process_id=payload.process_id,
            force=payload.force,
            reason=payload.reason,
            term_grace_seconds=payload.term_grace_seconds,
            kill_grace_seconds=payload.kill_grace_seconds,
        )
    except Exception as error:
        # A refused stop is recorded with its whole refusal: the ask and its
        # outcome are one event, and a rejected attempt that left only the
        # pre-attempt line above is an incident report with no result.
        logger.warning(
            "Operator %s's request to stop compute-device process %s on inference node "
            "%s (force=%s, reason=%s) was refused: %s",
            administrator.username,
            payload.process_id,
            inference_node_id,
            payload.force,
            payload.reason,
            error,
        )
        raise answer_refusal_of(error, node=display_name, what=what) from error


async def _require_inference_node(
    database_session: AsyncSession, inference_node_id: str
) -> tuple[uuid.UUID, str]:
    """Parse the id, then refuse an unknown node before anything is sent
    (``require_inference_node``). Answers the id and the node's display name."""
    try:
        parsed = uuid.UUID(inference_node_id)
    except ValueError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=f"inference_node_id {inference_node_id!r} is not a valid inference node id: {error}",
        ) from error
    return parsed, await require_inference_node(database_session, parsed)
