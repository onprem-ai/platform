"""What still moves on a control-plane machine until only its new settings are in use.

A change of an address or a port is in effect long before the ones before are gone: every
inference node moves by itself, and the previous ports stay open until nobody needs them
(docs/architecture/control-plane-address.md). This module puts the records of that
together as steps, for ``GET /api/config/network-settings``: where each step is now, where
it goes, what it waits for, and when it ends at the latest. It decides nothing and stores
nothing.
"""

from datetime import datetime, timedelta
from typing import Literal

from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.control_plane_address import address_in_effect_of, inference_port_of
from control_plane.control_plane_address_change import (
    REMOVED,
    InferenceNodeAddressCheck,
    node_endpoint,
    previous_addresses_gone,
    read_address_change,
)
from control_plane.control_plane_addresses import host_with_port
from control_plane.models import ControlPlaneEndpointRow, ControlPlaneNodeRow, InferenceNodeRow
from control_plane.network_settings_change import OPEN_STATES
from control_plane.stored_moments import as_utc

#: onprem-ai-ctl gives a start 10 minutes to become healthy, and as many to the start that
#: takes the change back (HealthTimeout), and it needs a moment around them.
_APPLIED_WITHIN = timedelta(minutes=22)
#: The port stays open for 2 minutes after its last address was retired
#: (previous_node_connect_port.OPEN_AFTER_RETIREMENT), and onprem-ai-ctl looks every 2
#: minutes (NodePortCheckInterval).
_PREVIOUS_NODE_PORT_CLOSED_WITHIN = timedelta(minutes=5)

StepName = Literal[
    "apply-settings",
    "move-inference-nodes",
    "close-previous-node-port",
    "close-previous-web-ui-port",
]
StepState = Literal["waiting", "in-progress", "done", "overdue"]


class NetworkTransitionStep(BaseModel):
    """One thing that moves."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    step: StepName = Field(
        description=(
            "close-previous-node-port: the port inference nodes used before. API clients "
            "that use it lose it too, and do not move by themselves. "
            "close-previous-web-ui-port: the port of web UI, API and MCP before."
        )
    )
    state: StepState = Field(
        description=(
            "waiting: begins after the steps in waits_for. overdue: ends_by has passed, "
            "see what_to_do."
        )
    )
    now: str
    target: str
    waits_for: list[str] = Field(
        description="Steps, machines, inference nodes (each with its reason) or a sign-in."
    )
    ends_by: datetime | None = Field(
        description=(
            "Latest end when nothing goes wrong, usually it ends earlier. null = no limit, "
            "or not begun."
        )
    )
    what_to_do: str | None = Field(description="null = nothing, it goes on by itself.")


class NetworkTransition(BaseModel):
    """Every step until only the settings in effect are in use, in order."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    steps: list[NetworkTransitionStep]


async def network_transition_of(
    database_session: AsyncSession,
    machine: ControlPlaneNodeRow,
    machines: list[ControlPlaneNodeRow],
    now: datetime,
) -> NetworkTransition | None:
    """What still moves on ``machine``; None when nothing does. ``machines`` are all of
    them in the order a change takes them (``every_machine``)."""
    steps = [
        step
        for step in (
            _apply_step(machine, machines, now),
            *await _inference_node_steps(database_session, machine, now),
            _web_ui_port_step(machine),
        )
        if step is not None
    ]
    return NetworkTransition(steps=steps) if steps else None


def _ends(ends_by: datetime, now: datetime) -> StepState:
    return "overdue" if now > ends_by else "in-progress"


def _apply_step(
    machine: ControlPlaneNodeRow, machines: list[ControlPlaneNodeRow], now: datetime
) -> NetworkTransitionStep | None:
    began_at = as_utc(machine.settings_change_requested_at)
    if machine.settings_change_state not in OPEN_STATES or began_at is None:
        return None
    target = ", ".join(
        f"{line}(default)" if line.endswith("=") else line
        for line in machine.settings_change_lines or []
    )
    # A change of several machines takes one after the other.
    earlier = [
        other
        for other in machines[: machines.index(machine)]
        if other.settings_change_id == machine.settings_change_id
    ]
    still_open = [other.hostname for other in earlier if other.settings_change_state in OPEN_STATES]
    if still_open:
        return NetworkTransitionStep(
            step="apply-settings", state="waiting", now="requested", target=target,
            waits_for=still_open, ends_by=None, what_to_do=None,
        )
    for other in earlier:
        began_at = max(began_at, as_utc(other.settings_change_ended_at) or began_at)
    ends_by = began_at + _APPLIED_WITHIN
    state = _ends(ends_by, now)
    return NetworkTransitionStep(
        step="apply-settings",
        state=state,
        now=(
            "requested"
            if machine.settings_change_state == "requested"
            else "the control plane restarts, away for about a minute"
        ),
        target=target,
        waits_for=[],
        ends_by=ends_by,
        what_to_do=_look_on(machine) if state == "overdue" else None,
    )


async def _inference_node_steps(
    database_session: AsyncSession, machine: ControlPlaneNodeRow, now: datetime
) -> list[NetworkTransitionStep]:
    """The inference nodes' move to the endpoint in effect, and the closing of the port
    they used before."""
    previous_port = machine.previous_node_connect_https_port
    address = address_in_effect_of(machine).address
    port = await inference_port_of(database_session, machine, address) if address else None
    if address is None or port is None:
        return []
    endpoint = node_endpoint(address, port)
    rows = (
        await database_session.scalars(
            select(ControlPlaneEndpointRow).where(
                ControlPlaneEndpointRow.control_plane_node_id == machine.control_plane_node_id
            )
        )
    ).all()
    announced = {
        node_endpoint(row.management_address, row.management_port) for row in rows if row.enabled
    }
    moving = bool(announced - {endpoint})
    if not moving and previous_port is None:
        return []

    inference_nodes = (
        await database_session.scalar(
            select(func.count())
            .select_from(InferenceNodeRow)
            .where(InferenceNodeRow.administrative_state != REMOVED)
        )
        or 0
    )
    everyone = f"{inference_nodes} of {inference_nodes}"
    if not moving:
        steps = [
            NetworkTransitionStep(
                step="move-inference-nodes", state="done",
                now=f"{everyone} inference nodes reach {endpoint}", target=everyone,
                waits_for=[], ends_by=None, what_to_do=None,
            )
        ]
    elif endpoint not in announced:
        steps = [
            NetworkTransitionStep(
                step="move-inference-nodes", state="in-progress",
                now=f"inference nodes hear of {endpoint} within a minute", target=everyone,
                waits_for=[], ends_by=None, what_to_do=None,
            )
        ]
    else:
        change = await read_address_change(
            database_session,
            address,
            control_plane_node_id=machine.control_plane_node_id,
            management_port=port,
        )
        waiting = change.waiting_for_inference_nodes if change is not None else []
        gone = previous_addresses_gone(machine, announced - {endpoint})
        steps = [
            NetworkTransitionStep(
                step="move-inference-nodes",
                state="in-progress",
                now=(
                    f"{inference_nodes - len(waiting)} of {inference_nodes} inference nodes "
                    f"reach {endpoint}"
                ),
                target=everyone,
                waits_for=[f"{node.display_name}: {_why(node, gone)}" for node in waiting],
                ends_by=None,
                what_to_do=(
                    None
                    if all(_moves_by_itself(node, gone) for node in waiting)
                    else _bring_nodes_back(host_with_port(address, port), endpoint, gone)
                ),
            )
        ]
    if previous_port is None:
        return steps

    retired_at = max(
        (
            retired
            for row in rows
            if row.management_port == previous_port
            and not row.enabled
            and (retired := as_utc(row.updated_at)) is not None
        ),
        default=None,
    )
    # The API keeps the port when inference nodes got one of their own.
    for_nodes = previous_port == machine.api_https_port
    ends_by = (
        retired_at + _PREVIOUS_NODE_PORT_CLOSED_WITHIN
        if retired_at is not None and not moving
        else None
    )
    state: StepState = "waiting" if moving else _ends(ends_by, now) if ends_by else "in-progress"
    # Unless the inference nodes need somebody first.
    by_itself = state != "overdue" and steps[0].what_to_do is None
    steps.append(
        NetworkTransitionStep(
            step="close-previous-node-port",
            state=state,
            now=f"port {previous_port} open"
            + (" for inference nodes too" if for_nodes else "")
            # Said here, where it is read: an agent then looks once at the right time.
            + (", closes by itself 2 to 4 minutes after the last move" if by_itself else ""),
            target=(
                f"port {previous_port} open for the API only"
                if for_nodes
                else f"port {previous_port} closed"
            ),
            waits_for=["move-inference-nodes"] if moving else [],
            ends_by=ends_by,
            what_to_do=_look_on(machine) if state == "overdue" else None,
        )
    )
    return steps


def _web_ui_port_step(machine: ControlPlaneNodeRow) -> NetworkTransitionStep | None:
    previous_port, port = machine.previous_admin_https_port, machine.admin_https_port
    if previous_port is None:
        return None
    return NetworkTransitionStep(
        step="close-previous-web-ui-port",
        state="in-progress",
        now=f"port {previous_port} open beside port {port}",
        target=f"port {previous_port} closed",
        waits_for=[f"a sign-in to the web UI on port {port}"],
        ends_by=None,
        what_to_do=(
            f"Sign in to the web UI on port {port} with a browser; an API key does not count. "
            "If the page does not open, a firewall blocks the port."
        ),
    )


def _moves_by_itself(node: InferenceNodeAddressCheck, gone: list[str]) -> bool:
    return (
        node.new_endpoint_check is None
        and node.last_contact_at is not None
        and node.connection_status != "lost"
        and (node.connection_status == "connected" or not gone)
    )


def _why(node: InferenceNodeAddressCheck, gone: list[str]) -> str:
    """Why the inference node has not moved, as ``onprem-ai-ctl status`` says it
    (planes/control/ctl/internal/controlplane/node_port.go)."""
    if node.new_endpoint_check is not None:
        return f"cannot reach the new endpoint: {node.new_endpoint_check.failure_reason}"
    if node.last_contact_at is None:
        return "never connected to the control plane"
    last_contact = f"{node.last_contact_at:%Y-%m-%d %H:%M:%S} UTC"
    if node.connection_status == "lost":
        return f"offline, no contact since {last_contact}"
    if node.connection_status == "disconnected" and gone:
        return (
            f"not connected since {last_contact}, and cannot find the new endpoint: "
            f"{', '.join(gone)} is no address of this machine any more"
        )
    if node.connection_status == "disconnected":
        return f"not connected since {last_contact}, moves by itself when it connects again"
    return "connected, moves by itself within about a minute"


def _bring_nodes_back(dialled: str, endpoint: str, gone: list[str]) -> str:
    command = f"sudo onprem-ai-node connect --control-plane-addresses {dialled}"
    return (
        f"Run on the machine of each inference node named here: {command}. It keeps its "
        "identity, models and data."
        if gone
        else f"Start each inference node that is offline, or let its network reach {endpoint}: "
        f"it then moves by itself. Or run on its machine: {command}."
    ) + (
        " Or go on without it: POST /api/config/inference-node-endpoints/finish-change "
        "disconnects it."
    )


def _look_on(machine: ControlPlaneNodeRow) -> str:
    return (
        f"Run sudo onprem-ai-ctl status on {machine.hostname}: it says what is wrong. "
        "onprem-ai-ctl tries again by itself."
    )
