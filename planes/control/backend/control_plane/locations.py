"""The Locations page's read: where the requester, each control-plane machine and each
inference node is (docs/architecture/data-architecture.md, ``control_plane.ip_locations``)."""

import logging
import uuid
from datetime import datetime
from typing import Literal

from fastapi import APIRouter, Depends, Request
from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports import record_error_report
from control_plane.inference_nodes import read_inference_nodes
from control_plane.ip_locations import (
    IP_LOCATION_LOOKUP_FAILED_CODE,
    IpLocationLookupError,
    RequesterLocationCache,
    is_public_address,
    no_location_sentence,
)
from control_plane.models import ControlPlaneNodeRow, InferenceNodeRow
from control_plane.permissions import Permission
from control_plane.request_identity import source_address_of
from control_plane.software_updates.connection_status import OperatorConnectionStatusName
from control_plane.stored_moments import as_utc
from control_plane.schemas import User

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/locations", tags=["locations"])

LocationSource = Literal["ip_geolocation", "manual"]


class MapLocation(BaseModel):
    """Where something is on the map, and where that came from."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    latitude: float
    longitude: float
    #: Null when the location names no city (a manual location, or an IP location the
    #: license server knows only to the country).
    city: str | None
    country_code: str | None
    #: ip_geolocation: a city-level estimate from the public IP address; manual: set by
    #: an operator.
    source: LocationSource
    #: When the license server answered, for ip_geolocation; null for manual.
    located_at: datetime | None


class RequesterLocation(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: The request's source address as the control plane saw it: behind a forward proxy,
    #: the proxy's address. Null when the request carried none.
    address: str | None
    location: MapLocation | None
    #: Why there is no location, with the next step; null when there is one.
    no_location_reason: str | None
    #: The error report a failed lookup wrote; null when none was written.
    error_report_id: str | None


class ControlPlaneNodeLocation(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    control_plane_node_id: uuid.UUID
    hostname: str
    location: MapLocation | None
    no_location_reason: str | None
    error_report_id: str | None


class InferenceNodeLocation(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    inference_node_id: uuid.UUID
    display_name: str
    #: The connection as GET /api/v1/inference-nodes/list answers it
    #: (operator_connection_status.status).
    operator_connection_status: OperatorConnectionStatusName
    location: MapLocation | None
    no_location_reason: str | None
    error_report_id: str | None


class LocationListResponse(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    requester: RequesterLocation
    control_plane_nodes: list[ControlPlaneNodeLocation]
    inference_nodes: list[InferenceNodeLocation]


def _stored_location(
    row: InferenceNodeRow | ControlPlaneNodeRow, subject: str
) -> tuple[MapLocation | None, str | None, str | None]:
    """The location a machine's row holds, or the reason it holds none."""
    if row.location_mode == "manual":
        return (
            MapLocation(
                latitude=float(row.manual_location_latitude),  # type: ignore[arg-type]
                longitude=float(row.manual_location_longitude),  # type: ignore[arg-type]
                city=None,
                country_code=None,
                source="manual",
                located_at=None,
            ),
            None,
            None,
        )
    if (
        row.ip_location_latitude is not None
        and row.ip_location_longitude is not None
        and row.ip_location_address == row.observed_public_address
    ):
        return (
            MapLocation(
                latitude=row.ip_location_latitude,
                longitude=row.ip_location_longitude,
                city=row.ip_location_city,
                country_code=row.ip_location_country_code,
                source="ip_geolocation",
                located_at=as_utc(row.ip_location_looked_up_at),
            ),
            None,
            None,
        )
    if row.ip_location_unavailable_reason is not None and (
        row.ip_location_address in (None, row.observed_public_address)
    ):
        return None, row.ip_location_unavailable_reason, row.ip_location_error_report_id
    if row.observed_public_address is None:
        return (
            None,
            f"No public address is known for {subject} yet, so it has no location. It "
            "learns its public address from the license server once it can reach the "
            "internet.",
            None,
        )
    return (
        None,
        f"The location of {subject} is being looked up; it appears within a minute.",
        None,
    )


async def _requester_location(request: Request) -> RequesterLocation:
    address = source_address_of(request)
    if address is None:
        return RequesterLocation(
            address=None,
            location=None,
            no_location_reason="This request carried no source address, so it has no location.",
            error_report_id=None,
        )
    if not is_public_address(address):
        return RequesterLocation(
            address=address,
            location=None,
            no_location_reason=no_location_sentence("not-public-address", "this browser"),
            error_report_id=None,
        )
    cache: RequesterLocationCache = request.app.state.requester_location_cache
    try:
        answer, looked_up_at = await cache.location_of(address)
    except IpLocationLookupError as error:
        error_report_id = await record_error_report(
            domain="locations",
            operation="IP location lookup of the requester",
            error=ErrorDetailView(
                code=IP_LOCATION_LOOKUP_FAILED_CODE,
                message=error.message,
                retryable=not error.license_key_refused,
                context={},
            ),
            exception=error,
            involved_object_ids={},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=address,
        )
        return RequesterLocation(
            address=address,
            location=None,
            no_location_reason=error.message,
            error_report_id=error_report_id,
        )
    if answer.location is None:
        return RequesterLocation(
            address=address,
            location=None,
            no_location_reason=no_location_sentence(
                answer.no_location_reason, "this browser"  # type: ignore[arg-type]
            ),
            error_report_id=None,
        )
    return RequesterLocation(
        address=address,
        location=MapLocation(
            latitude=answer.location.latitude,
            longitude=answer.location.longitude,
            city=answer.location.city,
            country_code=answer.location.country_code,
            source="ip_geolocation",
            located_at=looked_up_at,
        ),
        no_location_reason=None,
        error_report_id=None,
    )


@router.get("/list", **admin_ui(shared_with_agents()))
async def list_locations(
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_NODES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> LocationListResponse:
    """Where the requester, each control-plane machine and each inference node is.

    Read-only: it stores no location. Each entry has a location (latitude, longitude,
    city, country_code, and source: ip_geolocation, a city-level estimate from the
    machine's public IP address, or manual, set by an operator) or no_location_reason
    with the next step, and error_report_id when a failed lookup wrote a report.

    requester is whoever made this call (the browser for the Locations page, the calling
    machine for an API key client), located by the request's source address: behind a
    forward proxy, the proxy's; a private address gets no location and is never sent. To
    locate a public address, this call may send it, with the stored license key when there
    is one, to the license server; the answer is kept in memory per address for one hour
    and never stored. When that lookup fails, this call writes one error report and
    answers its id in requester.error_report_id. The machines' locations are read from
    what the control plane looked up earlier; this call starts no lookup for them.

    inference_nodes lists every inference node that is not removed, with
    operator_connection_status as GET /api/v1/inference-nodes/list answers it.
    """
    control_plane_nodes = (
        await database_session.scalars(
            select(ControlPlaneNodeRow).order_by(ControlPlaneNodeRow.hostname)
        )
    ).all()
    inference_node_rows = {
        row.inference_node_id: row
        for row in (
            await database_session.scalars(
                select(InferenceNodeRow).where(InferenceNodeRow.administrative_state != "removed")
            )
        ).all()
    }
    inference_nodes = await read_inference_nodes(database_session)
    control_plane_node_locations: list[ControlPlaneNodeLocation] = []
    for row in control_plane_nodes:
        location, reason, report = _stored_location(row, f"control-plane machine {row.hostname}")
        control_plane_node_locations.append(
            ControlPlaneNodeLocation(
                control_plane_node_id=row.control_plane_node_id,
                hostname=row.hostname,
                location=location,
                no_location_reason=reason,
                error_report_id=report,
            )
        )
    inference_node_locations: list[InferenceNodeLocation] = []
    for inference_node in inference_nodes:
        row = inference_node_rows.get(inference_node.inference_node_id)
        if row is None:
            continue
        location, reason, report = _stored_location(
            row, f"inference node {inference_node.display_name}"
        )
        inference_node_locations.append(
            InferenceNodeLocation(
                inference_node_id=inference_node.inference_node_id,
                display_name=inference_node.display_name,
                operator_connection_status=inference_node.operator_connection_status.status,
                location=location,
                no_location_reason=reason,
                error_report_id=report,
            )
        )
    return LocationListResponse(
        requester=await _requester_location(request),
        control_plane_nodes=control_plane_node_locations,
        inference_nodes=inference_node_locations,
    )
