"""Read and change every control-plane machine's addresses and ports: the API side of
``control_plane.network_settings_change``, which passes a change to the machine."""

import uuid
from datetime import UTC, datetime
from typing import Annotated
from urllib.parse import urlsplit

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.admin_ui import admin_ui
from control_plane.agent_reads import shared_with_agents
from control_plane.audit import AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.config import settings
from control_plane.control_plane_address import (
    address_in_effect_of,
    every_machine,
    inference_port_of,
    lan_addresses_of,
)
from control_plane.control_plane_addresses import admin_url, browser_origin_url
from control_plane.database import get_session
from control_plane.models import ControlPlaneBackendInstanceRow, ControlPlaneNodeRow
from control_plane.network_settings_change import (
    NETWORK_SETTINGS_CHANGE_ACTION,
    ChangeState,
    NetworkSettings,
    NetworkSettingsToChange,
    changes_unavailable_reason,
    has_open_change,
    in_config_file,
    in_effect,
    lines_of_the_open_change,
    node_address_with,
    request_change,
    wait_until_taken,
)
from control_plane.network_transition import NetworkTransition, network_transition_of
from control_plane.oidc import CALLBACK_PATH
from control_plane.permissions import Permission
from control_plane.request_identity import source_address_of
from control_plane.schemas import User
from control_plane.single_sign_on_settings import current_single_sign_on_settings
from control_plane.stored_moments import as_utc

network_settings_router = APIRouter(prefix="/api/config/network-settings", tags=["config"])

#: How long the answer to a change waits for the machine to begin or refuse it.
ANSWER_WAIT_SECONDS = 10.0


class NetworkSettingsChange(BaseModel):
    """The last change asked for on one machine, and what became of it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    change_id: uuid.UUID
    state: ChangeState = Field(
        description=(
            "requested: not begun. applying: services restart. applied: in effect, "
            "transition says what still moves. "
            "refused: nothing changed. taken-back: control plane was not healthy with it, "
            "settings and config file are as before. not-taken: machine did not react, nothing changed."
        )
    )
    settings: list[str] = Field(
        description="NAME=value as asked for; no value = the setting's default."
    )
    message: str | None = Field(description="What moved, or why not and what to do.")
    error_report_id: str | None
    requested_at: datetime
    ended_at: datetime | None


class MachineNetworkSettings(BaseModel):
    """One control-plane machine's addresses and ports."""

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_node_id: uuid.UUID
    hostname: str
    lan_addresses: list[str] = Field(description="Detected on the machine, cannot be set.")
    in_effect: NetworkSettings = Field(
        description="What the machine runs with. An address is null when not set."
    )
    in_config_file: NetworkSettings | None = Field(
        description=(
            "What /etc/onprem-ai/control-plane/config.env on the machine sets, applied or "
            "not. null inside = no line, so the default. null = no config file, or not "
            "reported yet."
        )
    )
    edits_not_applied: list[str] = Field(
        description=(
            "Settings somebody edited in the config file on the machine and did not apply. "
            "Any setting of the file, not only these. A change applies them too."
        )
    )
    previous_admin_https_port: int | None = Field(
        description=(
            "Port the web UI, API and MCP had before a change made here: open until "
            "somebody signs in to the web UI on the new port. null = none."
        )
    )
    previous_node_connect_https_port: int | None = Field(
        description=(
            "Port inference nodes connected to before a change: open until all have moved, "
            "and a few minutes more. null = none."
        )
    )
    transition: NetworkTransition | None = Field(
        description=(
            "What still moves until only the settings in effect are in use, step by step. "
            "null = nothing moves. Whether a change worked: last_change."
        )
    )
    changes_unavailable_reason: str | None = Field(
        description="Why change is refused for this machine now, and what to do. null = possible."
    )
    last_change: NetworkSettingsChange | None


class NetworkSettingsView(BaseModel):
    """Every control-plane machine's addresses and ports."""

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_machines: list[MachineNetworkSettings] = Field(description="By hostname.")


def _last_change(machine: ControlPlaneNodeRow) -> NetworkSettingsChange | None:
    requested_at = as_utc(machine.settings_change_requested_at)
    if machine.settings_change_id is None or requested_at is None:
        return None
    return NetworkSettingsChange.model_validate(
        {
            "change_id": machine.settings_change_id,
            "state": machine.settings_change_state,
            "settings": machine.settings_change_lines or [],
            "message": machine.settings_change_message,
            "error_report_id": machine.settings_change_error_report_id,
            "requested_at": requested_at,
            "ended_at": as_utc(machine.settings_change_ended_at),
        }
    )


async def _machine_view(
    session: AsyncSession,
    machine: ControlPlaneNodeRow,
    machines: list[ControlPlaneNodeRow],
    now: datetime,
) -> MachineNetworkSettings:
    return MachineNetworkSettings(
        control_plane_node_id=machine.control_plane_node_id,
        hostname=machine.hostname,
        lan_addresses=lan_addresses_of(machine),
        in_effect=in_effect(machine),
        in_config_file=in_config_file(machine),
        edits_not_applied=machine.config_file_edits_not_applied or [],
        previous_admin_https_port=machine.previous_admin_https_port,
        previous_node_connect_https_port=machine.previous_node_connect_https_port,
        transition=await network_transition_of(session, machine, machines, now),
        changes_unavailable_reason=changes_unavailable_reason(machine, now),
        last_change=_last_change(machine),
    )


@network_settings_router.get("", **admin_ui(shared_with_agents()))
async def get_network_settings(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> NetworkSettingsView:
    """Addresses and ports of every control-plane machine: in effect, in its config file,
    edits not applied, what became of the last change, and what still moves because of it.
    Read only."""
    now = datetime.now(UTC)
    machines = await every_machine(session)
    return NetworkSettingsView(
        control_plane_machines=[
            await _machine_view(session, machine, machines, now) for machine in machines
        ]
    )


class ChangeNetworkSettings(BaseModel):
    """Which machines, and the settings to change on them."""

    model_config = ConfigDict(extra="forbid")

    control_plane_node_ids: list[uuid.UUID] = Field(
        min_length=1,
        max_length=100,
        description=(
            "Machines to change. Several: one after the other, by hostname; the first that "
            "fails ends it for the rest."
        ),
    )
    settings: NetworkSettingsToChange = Field(
        description="Only the settings to change. Left out = stays. null = default."
    )
    also_apply_edits: list[str] = Field(
        default=[],
        max_length=200,
        description=(
            "Every name of edits_not_applied of these machines: the change applies them "
            "too. Ask the person who edited the file first."
        ),
    )


class RequestedMachineChange(BaseModel):
    """What one machine answered so far."""

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_node_id: uuid.UUID
    hostname: str
    change: NetworkSettingsChange


class RequestedNetworkSettingsChange(BaseModel):
    """The change as it stands at most 10 seconds after it was asked for."""

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_machines: list[RequestedMachineChange]
    control_plane_url_after_change: str | None = Field(
        description=(
            "This control plane's URL once the change is applied: web UI, /api and /mcp. "
            "Read network-settings there for the outcome. null = the request named no host."
        )
    )
    notes: list[str] = Field(description="What else to do because of this change.")


def _conflict(message: str) -> HTTPException:
    return HTTPException(status_code=status.HTTP_409_CONFLICT, detail=message)


def _refuse_what_cannot_work(
    machine: ControlPlaneNodeRow, body: ChangeNetworkSettings, now: datetime
) -> None:
    unavailable = changes_unavailable_reason(machine, now)
    if unavailable is not None:
        raise _conflict(f"{unavailable} Nothing was changed.")
    if has_open_change(machine, now):
        raise _conflict(
            f"Another change of the settings of {machine.hostname} is in progress. Nothing "
            "was changed. Wait until its state is applied, refused, taken-back or not-taken."
        )
    not_named = [
        name
        for name in machine.config_file_edits_not_applied or []
        if name not in body.also_apply_edits
    ]
    if not_named:
        raise _conflict(
            f"Somebody edited the config file of {machine.hostname} and did not apply it "
            f"yet: {', '.join(not_named)}. This change would apply the edits too. Nothing "
            "was changed. Name them in also_apply_edits to agree, or take them back in "
            "/etc/onprem-ai/control-plane/config.env on the machine."
        )
    lines = body.settings.lines()
    in_file = in_config_file(machine)
    mode = lines.get("API_TLS_MODE", in_file.api_tls_mode if in_file is not None else None)
    if lines.get("API_HTTP_PORT") and mode != "allow-http":
        raise _conflict(
            f"api_http_port has no effect on {machine.hostname}: its API answers over HTTPS "
            "only. Nothing was changed. Set api_tls_mode to allow-http too; API keys, prompts "
            "and answers then cross the network unencrypted."
        )


async def _refuse_a_shared_node_address(
    session: AsyncSession,
    asked: list[ControlPlaneNodeRow],
    lines: dict[str, str],
    also_apply_edits: list[str],
    now: datetime,
) -> None:
    """Inference nodes tell the machines apart by the address and port they dial, so a
    change must not give two machines the same. Machines that share one already keep it,
    and a machine whose control plane does not run (one that was replaced) holds none."""
    if not {"NODE_CONNECT_ADDRESS", "NODE_CONNECT_HTTPS_PORT", "API_HTTPS_PORT"} & {
        *lines,
        *also_apply_edits,
    }:
        return
    changed = {machine.control_plane_node_id for machine in asked}
    running = set(
        (
            await session.scalars(
                select(ControlPlaneBackendInstanceRow.control_plane_node_id).where(
                    ControlPlaneBackendInstanceRow.process_ended_at.is_(None),
                    ControlPlaneBackendInstanceRow.lease_expires_at > now,
                )
            )
        ).all()
    )
    before: dict[uuid.UUID, tuple[str, int | None]] = {}
    after: dict[uuid.UUID, tuple[str, int | None]] = {}
    machines = [
        machine
        for machine in await every_machine(session)
        if machine.control_plane_node_id in running | changed
    ]
    for machine in machines:
        node_id, address = machine.control_plane_node_id, address_in_effect_of(machine).address
        if address is not None:
            before[node_id] = (address, await inference_port_of(session, machine, address))
        coming = lines if node_id in changed else lines_of_the_open_change(machine, now)
        if coming is None:
            if node_id in before:
                after[node_id] = before[node_id]
            continue
        address, port = node_address_with(machine, coming)
        if address is not None:
            after[node_id] = (address, port)
    for machine in asked:
        mine = after.get(machine.control_plane_node_id)
        mine_before = before.get(machine.control_plane_node_id)
        for other in machines:
            other_id = other.control_plane_node_id
            if other_id == machine.control_plane_node_id or mine is None:
                continue
            share_one_already = mine_before is not None and before.get(other_id) == mine_before
            if after.get(other_id) == mine and not share_one_already:
                raise _conflict(
                    f"Inference nodes would reach {machine.hostname} and {other.hostname} on "
                    f"the same address and port ({mine[0]}, port {mine[1]}), and they tell the "
                    "machines apart by it. Nothing was changed. Give each machine its own "
                    "node_connect_address, or its own node_connect_https_port."
                )


def _url_after_change(
    request: Request, machines: list[ControlPlaneNodeRow], lines: dict[str, str]
) -> str | None:
    """The origin the caller reaches this control plane at afterwards. The port follows the
    change only when the caller dialled the machine's own port: behind a router or a
    port forward, the port it dialled stays."""
    origin = browser_origin_url(request, "")
    if origin is None or "ADMIN_HTTPS_PORT" not in lines:
        return origin
    if settings.control_plane_node_id not in {m.control_plane_node_id for m in machines}:
        return origin
    dialled = urlsplit(origin)
    if dialled.hostname is None or (dialled.port or 443) != settings.admin_https_port:
        return origin
    return admin_url(dialled.hostname, int(lines["ADMIN_HTTPS_PORT"] or 3443))


async def _notes(
    session: AsyncSession, lines: dict[str, str], url_after: str | None
) -> list[str]:
    notes: list[str] = []
    if "API_HTTPS_PORT" in lines:
        notes.append(
            "Applications that use the API do not follow a new port: give them the new API URL."
        )
    if "ADMIN_HTTPS_PORT" in lines:
        notes.append(
            "Agents, scripts and bookmarks use the new port of the web UI, /api and /mcp. The "
            "port before closes once somebody signed in to the web UI on the new one."
        )
        single_sign_on = await current_single_sign_on_settings(session)
        if single_sign_on.single_sign_on_enabled and url_after is not None:
            notes.append(
                f"Add {url_after}{CALLBACK_PATH} as a redirect URI at the identity provider: "
                "single sign-on on the new port fails without it."
            )
    return notes


@network_settings_router.post(
    "/change", **admin_ui(audited("settings.network-settings.change"))
)
async def change_network_settings(
    body: ChangeNetworkSettings,
    request: Request,
    user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> RequestedNetworkSettingsChange:
    """Change addresses, ports or the plain HTTP mode of control-plane machines. Written
    into the machine's config file and applied: services restart, the control plane is away
    for about a minute. Answers before that. Then read network-settings: last_change says
    whether it worked, transition what still moves, until it is null.

    The machine checks every value. A change it is not healthy with is taken back. Inference
    nodes move to a new port by themselves and stay in use: the port before stays open until
    all have moved. API clients do not move: tell their people the new URL. Refused with 409
    when edits of the config file wait and also_apply_edits does not name them.
    """
    lines = body.settings.lines()
    if not lines:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail="settings names no setting to change.",
        )
    asked = set(body.control_plane_node_ids)
    machines = [m for m in await every_machine(session) if m.control_plane_node_id in asked]
    missing = asked - {machine.control_plane_node_id for machine in machines}
    if missing:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"There is no control-plane machine {', '.join(sorted(map(str, missing)))}. "
                "GET /api/config/network-settings lists every one. Nothing was changed."
            ),
        )
    if len(machines) > 1 and lines.get("NODE_CONNECT_ADDRESS"):
        raise _conflict(
            "node_connect_address belongs to one machine: inference nodes tell the machines "
            "apart by it. Nothing was changed. Change it for one machine at a time."
        )
    now = datetime.now(UTC)
    for machine in machines:
        await session.refresh(machine, with_for_update=True)
        _refuse_what_cannot_work(machine, body, now)
    await _refuse_a_shared_node_address(session, machines, lines, body.also_apply_edits, now)
    change_id = uuid.uuid4()
    for machine in machines:
        request_change(
            machine,
            change_id=change_id,
            lines=lines,
            also_apply_edits=body.also_apply_edits,
            now=now,
        )
    url_after = _url_after_change(request, machines, lines)
    notes = await _notes(session, lines, url_after)
    # The audit record joins this transaction; the end of the change gets one of its own.
    await record_audit(
        session,
        action=NETWORK_SETTINGS_CHANGE_ACTION,
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/config/network-settings/change",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(user),
        parameters={
            "change_id": str(change_id),
            "control_plane_machines": [machine.hostname for machine in machines],
            "settings": lines,
            "also_apply_edits": body.also_apply_edits,
            "state": "requested",
        },
        outcome="succeeded",
        client_ip=source_address_of(request),
    )
    await session.commit()
    request.app.state.network_settings_follower.wake()
    database_sessions: async_sessionmaker[AsyncSession] = (
        request.app.state.network_settings_follower.database_sessions
    )
    await wait_until_taken(database_sessions, change_id, ANSWER_WAIT_SECONDS)
    answered: list[RequestedMachineChange] = []
    for machine in machines:
        await session.refresh(machine)
        change = _last_change(machine)
        if change is not None:
            answered.append(
                RequestedMachineChange(
                    control_plane_node_id=machine.control_plane_node_id,
                    hostname=machine.hostname,
                    change=change,
                )
            )
    return RequestedNetworkSettingsChange(
        control_plane_machines=answered,
        control_plane_url_after_change=url_after,
        notes=notes,
    )
