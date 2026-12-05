"""The Updates page's two lists: the control-plane machines and the inference nodes,
each row with the same shared facts.

Two reads, one per table, decided here so the page computes nothing:
``GET /api/v1/software-updates/control-plane-machines`` and
``GET /api/v1/software-updates/inference-nodes``. Each fills its own table the moment
it answers, so a slow read delays only its own table. For every control-plane machine
and every inference node: its name,
its IP address, the version it runs, the release it could update to (or that it is up
to date), its update status, and why Update cannot run now (or None when it can).

The two lists stay apart, because the two planes update differently: the control plane
updates as one deployment (the update-sidecar), so every machine's row starts the same
update; an inference node is pinned on its own.

Every fact is read from where it already lives: the machines and their addresses from
``control_plane_nodes`` and ``control_plane_endpoints``, the version from the backend
processes' ``control_plane_backend_instances.control_plane_version``, the nodes from
the inference node list, the offers from the release server's update API (one question
for each read; docs/proposals/update-api.md), and the update phases from the update
requests and notices. Nothing is copied, and nothing here decides an update.
"""

from __future__ import annotations

import uuid

from fastapi import APIRouter, Depends, HTTPException, Request
from pydantic import BaseModel, ConfigDict
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.admin_ui import admin_ui
from control_plane.auth import require_permission, User
from control_plane.permissions import Permission
from control_plane.database import get_session
from control_plane.inference_nodes import read_inference_nodes
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    ControlPlaneEndpointRow,
    ControlPlaneNodeRow,
    ControlPlaneSoftwareUpdateRequestRow,
    InferenceNodeSoftwareUpdateRequestRow,
)
from control_plane.software_updates.control_plane_updates import (
    NO_UPDATE_SIDECAR_REASON,
    update_sidecar_client,
)
from control_plane.software_updates.routes import (
    REINSTALL_NEXT_STEP,
    DistributionServiceClient,
    _distribution_service_client,
    ask_next_update_or_reason,
    inference_node_offer_from,
    resolve_control_plane_offer,
)
from control_plane.build_version import installed_build_version
from control_plane.software_updates.compatibility import update_required_reason
from control_plane.software_updates.connection_status import OperatorConnectionStatus
from control_plane.software_updates.request_outcomes import (
    open_software_update_request,
    request_notices,
)
from control_plane.software_updates.update_api import GetNextUpdateAnswer

router = APIRouter(prefix="/api/v1/software-updates", tags=["software updates"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The update phases in operator words, for the Status column; both planes share them.
UPDATE_PHASE_LABELS = {
    "queued": "Waiting to start",
    "downloading": "Downloading",
    "verifying": "Verifying",
    "installing": "Installing",
    "migrating": "Updating the database",
    "switching": "Restarting",
    "healthy": "Updated",
    "rolled-back": "Rolled back",
    "failed": "Update failed",
    "replaced": "Replaced by a later request",
}

#: The notice phases an inference node's update attempt ends with: after one of them
#: no update of the node is running, and a new request is available to the operator.
_ATTEMPT_ENDING_NOTICE_PHASES = frozenset({"healthy", "failed", "rolled-back"})

#: The phases of an update still running.
_IN_FLIGHT_PHASES = frozenset({"queued", "downloading", "verifying", "installing", "migrating", "switching"})


class SoftwareComponentView(BaseModel):
    """One row of either list: the facts both tables share, in the same order."""

    model_config = _STRICT

    #: The control-plane machine's hostname, or the inference node's name.
    name: str
    #: The address it is reached by: the machine's management address, or the address
    #: the inference node's current connection came from. None when there is none.
    ip_address: str | None
    #: The version it runs; None when it did not report one.
    current_version: str | None
    #: The release Update would install, or None when there is none to install (up to
    #: date, or no release could be read: ``update_available_reason`` says which).
    update_available: str | None
    #: Why there is no release to install, in operator words ("Up to date", or why the
    #: offer could not be read); None when ``update_available`` names one.
    update_available_reason: str | None
    #: The update's state in operator words: the running phase, the last outcome, or
    #: None when this component was never updated from here.
    status: str | None
    #: Why Update cannot run now, in operator words; None when it can.
    update_unavailable_reason: str | None


class ControlPlaneMachineView(SoftwareComponentView):
    """One control-plane machine."""

    control_plane_node_id: str
    #: Why ``update_available`` is not the newest release, as the release server says
    #: (a control plane never skips a minor release). None when it gives no reason.
    update_step_reason: str | None = None


class InferenceNodeSoftwareView(SoftwareComponentView):
    """One inference node, with the one fact only nodes have: its connection."""

    inference_node_id: str
    #: connected, disconnected or lost: the raw status from the session lease, as the
    #: inference node list says, kept for diagnosis.
    connection_status: str
    #: The connection as the operator reads it, the same answer the inference node list
    #: and the Servers page carry: updating or update_failed while a software update
    #: explains a drop, with the control plane's sentence.
    operator_connection_status: OperatorConnectionStatus
    #: The update_required state: the node's major version is older than this control
    #: plane's, so the control plane changes nothing on it until it is updated.
    update_required: bool
    #: What happened, why, and the next step for a node in the update_required state,
    #: the same sentence its Servers card shows, with the release offered here; None
    #: when the node is not in the state.
    update_required_reason: str | None
    #: Why updating this node to ``update_available`` puts it into maintenance first, in
    #: operator words: its models stop for the update and start again after it. Update
    #: then needs the operator's consent (accept_maintenance). None when the update keeps
    #: the node's models running, and when there is no update to install.
    maintenance_for_update_reason: str | None = None


class ControlPlaneMachinesResponse(BaseModel):
    model_config = _STRICT

    control_plane_machines: list[ControlPlaneMachineView]


class InferenceNodeSoftwareResponse(BaseModel):
    model_config = _STRICT

    inference_nodes: list[InferenceNodeSoftwareView]


class _ControlPlaneOffer(BaseModel):
    """The control plane's offer for the list: the release and its reason, or why there
    is none (the release server's reason, or why it could not be asked)."""

    model_config = _STRICT

    version: str | None
    step_reason: str | None
    unavailable_reason: str | None


async def _control_plane_offer(
    distribution_service_client: DistributionServiceClient, database_session: AsyncSession
) -> _ControlPlaneOffer:
    try:
        offer = await resolve_control_plane_offer(distribution_service_client, database_session)
    except HTTPException as refusal:
        return _ControlPlaneOffer(version=None, step_reason=None, unavailable_reason=str(refusal.detail))
    return _ControlPlaneOffer(
        version=offer.version.exact,
        step_reason=offer.reason.message if offer.reason is not None else None,
        unavailable_reason=None,
    )


async def _control_plane_machines(
    database_session: AsyncSession,
    offer: _ControlPlaneOffer,
    sidecar_present: bool,
) -> list[ControlPlaneMachineView]:
    current_time = await database_session.scalar(select(func.now()))
    machines = (
        await database_session.scalars(
            select(ControlPlaneNodeRow).order_by(ControlPlaneNodeRow.hostname)
        )
    ).all()
    latest_request = await database_session.scalar(
        select(ControlPlaneSoftwareUpdateRequestRow)
        .order_by(ControlPlaneSoftwareUpdateRequestRow.requested_at.desc())
        .limit(1)
    )
    # The control plane updates as one deployment: its last update is every machine's.
    status: str | None = None
    if latest_request is not None:
        status = (
            UPDATE_PHASE_LABELS.get(latest_request.outcome, latest_request.outcome)
            if latest_request.outcome is not None
            else "Updating"
        )
    views: list[ControlPlaneMachineView] = []
    for machine in machines:
        address = await database_session.scalar(
            select(ControlPlaneEndpointRow.management_address)
            .where(ControlPlaneEndpointRow.control_plane_node_id == machine.control_plane_node_id)
            .order_by(ControlPlaneEndpointRow.enabled.desc(), ControlPlaneEndpointRow.updated_at.desc())
            .limit(1)
        )
        # The version the machine's live processes run: the newest one registered.
        current_version = await database_session.scalar(
            select(ControlPlaneBackendInstanceRow.control_plane_version)
            .where(
                ControlPlaneBackendInstanceRow.control_plane_node_id
                == machine.control_plane_node_id,
                ControlPlaneBackendInstanceRow.process_ended_at.is_(None),
                ControlPlaneBackendInstanceRow.lease_expires_at > current_time,
                ControlPlaneBackendInstanceRow.control_plane_version.is_not(None),
            )
            .order_by(ControlPlaneBackendInstanceRow.process_started_at.desc())
            .limit(1)
        )
        update_available, update_available_reason = offer.version, offer.unavailable_reason
        if not sidecar_present:
            unavailable = NO_UPDATE_SIDECAR_REASON
        elif latest_request is not None and latest_request.outcome is None:
            unavailable = "An update of the control plane is running."
        elif update_available is None:
            unavailable = update_available_reason
        else:
            unavailable = None
        views.append(
            ControlPlaneMachineView(
                control_plane_node_id=str(machine.control_plane_node_id),
                name=machine.hostname,
                ip_address=address,
                current_version=current_version,
                update_available=update_available,
                update_available_reason=update_available_reason,
                status=status,
                update_unavailable_reason=unavailable,
                update_step_reason=offer.step_reason,
            )
        )
    return views


async def _inference_node_status(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> tuple[str | None, bool]:
    """The node's update status in operator words, and whether an update is in flight.

    While the node has an open request (its pin names a request without an outcome),
    the newest phase its notices reported names the status. The update is in flight
    while that phase is not one an attempt ends with (or no notice came yet): after a
    ``failed`` notice the request stays open, because the node tries again by itself,
    but a new request stays available to the operator. Otherwise the status is the
    newest request's stored outcome; a request written before outcomes were stored has
    none, so it has no status.
    """
    open_request = await open_software_update_request(database_session, inference_node_id)
    if open_request is not None:
        notices = await request_notices(database_session, open_request)
        if not notices:
            return "Requested", True
        latest_phase = notices[-1].phase
        return (
            UPDATE_PHASE_LABELS.get(latest_phase, latest_phase),
            latest_phase not in _ATTEMPT_ENDING_NOTICE_PHASES,
        )
    latest_outcome = await database_session.scalar(
        select(InferenceNodeSoftwareUpdateRequestRow.outcome)
        .where(InferenceNodeSoftwareUpdateRequestRow.inference_node_id == inference_node_id)
        .order_by(InferenceNodeSoftwareUpdateRequestRow.requested_at.desc())
        .limit(1)
    )
    if latest_outcome is None:
        return None, False
    return UPDATE_PHASE_LABELS.get(latest_outcome, latest_outcome), False


async def _inference_nodes(
    database_session: AsyncSession,
    answer: GetNextUpdateAnswer | str,
) -> list[InferenceNodeSoftwareView]:
    """Every inference node with the release server's offer for it (``answer`` is its
    answer, or the reason it could not be asked)."""
    views: list[InferenceNodeSoftwareView] = []
    control_plane_version = installed_build_version()
    for node in await read_inference_nodes(database_session):
        current_version = node.lifecycle_manager_version or None
        offer = inference_node_offer_from(answer, node.inference_node_id, node.display_name)
        update_available = offer.version.exact if offer.version is not None else None
        update_available_reason = (
            None if update_available is not None else (offer.reason or "Up to date")
        )
        status, in_flight = await _inference_node_status(
            database_session, uuid.UUID(str(node.inference_node_id))
        )
        reinstall_reason = (
            (offer.reason or f"{REINSTALL_NEXT_STEP} to install {update_available}.")
            if offer.update_method == "reinstall"
            else None
        )
        if node.software_update_unavailable_reason is not None:
            unavailable: str | None = node.software_update_unavailable_reason
        elif node.connection_status != "connected":
            unavailable = (
                f"Inference node {node.display_name} is not connected to the control plane, "
                "so it cannot receive an update now."
            )
        elif in_flight:
            unavailable = f"An update of inference node {node.display_name} is running."
        elif update_available is None:
            unavailable = update_available_reason
        else:
            unavailable = reinstall_reason
        update_required_sentence: str | None = None
        if node.update_required:
            update_required_sentence = update_required_reason(
                node.display_name,
                node.lifecycle_manager_version,
                control_plane_version,
                offer.version,
                reinstall_reason,
            )
        views.append(
            InferenceNodeSoftwareView(
                inference_node_id=str(node.inference_node_id),
                name=node.display_name,
                ip_address=node.observed_lan_address,
                current_version=current_version,
                update_available=update_available,
                update_available_reason=update_available_reason,
                status=status,
                update_unavailable_reason=unavailable,
                connection_status=node.connection_status,
                operator_connection_status=node.operator_connection_status,
                update_required=node.update_required,
                update_required_reason=update_required_sentence,
                maintenance_for_update_reason=(
                    offer.reason if offer.update_method == "in-place-with-maintenance" else None
                ),
            )
        )
    views.sort(key=lambda view: view.name)
    return views


@router.get("/control-plane-machines", **admin_ui())
async def read_control_plane_machine_software(
    request: Request,
    _administrator: User = Depends(require_permission(Permission.SOFTWARE_UPDATES_READ)),
    database_session: AsyncSession = Depends(get_session),
    distribution_service_client: DistributionServiceClient = Depends(_distribution_service_client),
) -> ControlPlaneMachinesResponse:
    """Every control-plane machine with its name, IP address, current version, the
    release Update would install (or why there is none: up to date, or why the offer
    could not be read), the control plane's update status, and why Update cannot run
    now (None when it can). The release offered is the release server's next step for
    the control plane.

    Administrators only. The control plane updates as one: start it with POST
    /api/v1/control-plane/request-software-update. The inference nodes' list is GET
    /api/v1/software-updates/inference-nodes.
    """
    return ControlPlaneMachinesResponse(
        control_plane_machines=await _control_plane_machines(
            database_session,
            await _control_plane_offer(distribution_service_client, database_session),
            sidecar_present=update_sidecar_client(request) is not None,
        )
    )


@router.get("/inference-nodes", **admin_ui())
async def read_inference_node_software(
    _administrator: User = Depends(require_permission(Permission.SOFTWARE_UPDATES_READ)),
    database_session: AsyncSession = Depends(get_session),
    distribution_service_client: DistributionServiceClient = Depends(_distribution_service_client),
) -> InferenceNodeSoftwareResponse:
    """Every inference node with the same facts as the control-plane machines (name, IP
    address, current version, the release Update would install or why there is none,
    update status, why Update cannot run now) and its connection status. The release
    offered is the release server's answer (its update API).

    Administrators only. Update one inference node with POST
    /api/v1/inference-nodes/request-software-update. The control-plane machines' list
    is GET /api/v1/software-updates/control-plane-machines.
    """
    return InferenceNodeSoftwareResponse(
        inference_nodes=await _inference_nodes(
            database_session,
            await ask_next_update_or_reason(distribution_service_client, database_session),
        )
    )
