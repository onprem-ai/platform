"""Inspecting one container of a replica on an inference node, from the control plane.

Command-oriented: the operator asks one inference node about one container of a replica
it runs, and the node answers with what its container runtime holds about the container
(every environment variable value redacted on the node), the processes running in it,
and the host filesystem under each of its mounts. Nothing of the answer is stored: it is
read on request and handed to the operator who asked.

The mapping from a failed inspection to its status is every request/answer command's
(``control_plane.inference_node_requests.answer_refusal_of``): the node not connected here
is a 409, the node not answering in time a 504, and the node saying it could not is a 502
carrying the node's complete reason. A 5xx reaches the operator naming the error report
this control plane wrote for it.
"""

import logging
from typing import Annotated

from fastapi import APIRouter, Depends, Request
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.container_inspect.broker import ContainerInspectBroker
from control_plane.container_inspect.domain import ContainerInspectView, InspectContainerRequest
from control_plane.database import end_transaction_before_waiting, get_session
from control_plane.inference_node_requests import (
    answer_refusal_of,
    require_command_path,
    require_inference_node,
)
from control_plane.admin_ui import admin_ui

logger = logging.getLogger(__name__)
router = APIRouter(prefix="/api/v1/inference-nodes", tags=["inference nodes"])


@router.post(
    "/containers/inspect",
    summary="Inspect one container of a replica on an inference node", **admin_ui(shared_with_agents()))
async def inspect_container(
    payload: InspectContainerRequest,
    request: Request,
    authenticated_user: Annotated[object, Depends(require_permission(Permission.INFERENCE_NODES_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> ContainerInspectView:
    """Return what the inference node reads about the container now: its container
    runtime's inspect as JSON (environment variable values redacted, names kept), the
    processes running in it, and each mount with the free and total space of the host
    filesystem it lives on, or why the node could not measure it."""
    del authenticated_user
    what = f"the inspection of container {payload.container_name}"
    display_name = await require_inference_node(database_session, payload.inference_node_id)
    sender, broker = require_command_path(
        request,
        broker_attribute="container_inspect_broker",
        broker_type=ContainerInspectBroker,
        what=what,
    )
    await end_transaction_before_waiting(database_session)
    try:
        return await broker.inspect(
            sender,
            payload.inference_node_id,
            inference_service_replica_id=payload.inference_service_replica_id,
            container_name=payload.container_name,
        )
    except Exception as error:
        logger.warning(
            "Inspecting container %r of replica %s on inference node %s (%s) did not complete "
            "(%s): %s",
            payload.container_name,
            payload.inference_service_replica_id,
            display_name,
            payload.inference_node_id,
            type(error).__name__,
            error,
        )
        raise answer_refusal_of(error, node=display_name, what=what) from error
