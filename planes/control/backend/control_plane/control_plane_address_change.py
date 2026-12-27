"""Changing the control-plane address for inference nodes without losing a node.

One address per control-plane machine carries every inference node connection, so a
wrong address cuts every connection a node opens after the change while the streams it
holds stay up. The control plane therefore never retires the address the nodes use
before they have proven they can reach the new one
(docs/architecture/control-plane-address.md):

1. The new address gets its endpoint row (enabled) beside the old one, which stays
   enabled: both are announced, and the edge certificates name both
   (``edge_certificate_writer.read_edge_addresses`` reads every enabled row).
2. Every connected inference node checks the announced addresses and reports its latest
   check of each one in its snapshots, with the reason when it failed
   (``management_connection.recovery_fallback.announced_endpoint_checks``).
3. An old row is retired once every inference node that is not removed has reported a
   passed check of the new address, connected or not: a node that is offline would
   otherwise lose the only address it knows. Until then the address change lists the
   nodes it waits for, each with its connection, its check of the new address and the
   addresses it can reach. An administrator can finish the change without them
   (``finish_address_change``).

An address here is a host and a port: a changed port is changed the same way.

The rows are the record: nothing here is held in memory, so any control-plane backend
instance can take the next step.
"""

import uuid
from collections.abc import Iterable
from datetime import UTC, datetime
from typing import Literal

from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import func, select, update
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.atomicity import rowcount_of
from control_plane.config import settings
from control_plane.control_plane_address import (
    address_in_effect_of,
    every_machine,
    inference_port_of,
    is_ip_address,
    lan_addresses_of,
)
from control_plane.control_plane_addresses import host_with_port
from control_plane.inference_node_liveness import connection_status_of_inference_node
from control_plane.models import (
    ControlPlaneEndpointRow,
    ControlPlaneNodeRow,
    ControlPlaneTopologyRow,
    InferenceNodeRow,
)
from control_plane.stored_moments import as_utc

_STRICT = ConfigDict(extra="forbid", strict=True, frozen=True)

#: The administrative state of an inference node that is no longer part of the plane.
REMOVED = "removed"

InferenceNodeConnectionStatus = Literal["connected", "disconnected", "lost"]


class NewEndpointCheck(BaseModel):
    """The inference node's latest check of the new address, which failed."""

    model_config = _STRICT

    checked_at: datetime | None = Field(
        description="When the check ended; null when the node sent no usable time."
    )
    failure_reason: str = Field(
        description=(
            "Why the node could not open a new connection to the new address, complete, "
            "as the node reported it, with the next step (a certificate that does not "
            "name the address, a refused or timed-out connection)."
        )
    )


class InferenceNodeAddressCheck(BaseModel):
    """One inference node the address change waits for: it has not reported a passed
    check of the new address."""

    model_config = _STRICT

    inference_node_id: uuid.UUID
    display_name: str
    connection_status: InferenceNodeConnectionStatus = Field(
        description=(
            "'connected': the node's connection to the control plane is up now, and it "
            "checks the new address on its own about every 30 seconds. 'disconnected': it "
            "was connected recently and is expected back. 'lost': it has not been in "
            "contact for long, or never. A node that is not connected learns the new "
            "address only when it connects through an address it still knows (keep the "
            "previous address reachable), or when its address is set again on the "
            "machine; removing the node ends the wait for it."
        )
    )
    last_contact_at: datetime | None = Field(
        description="When the control plane last heard from the node; null when it never connected."
    )
    new_endpoint_check: NewEndpointCheck | None = Field(
        description=(
            "The node's latest check of new_endpoint, which failed; null when the node has "
            "not checked new_endpoint yet. A check that passed after started_at takes the "
            "node off this list. "
            "Only a check of new_endpoint counts, so a check from an earlier change of "
            "another address never appears here."
        )
    )
    reachable_endpoints: list[str] | None = Field(
        description=(
            "The announced addresses (host:port) whose latest check passed, sorted; the "
            "address the node's connection runs through is one of them. Null when the node "
            "has reported no checks yet (it is offline, or its connection is newer than "
            "its first check round)."
        )
    )


class ControlPlaneAddressChange(BaseModel):
    """An address change still in progress on one control-plane machine."""

    model_config = _STRICT

    new_endpoint: str = Field(
        description=(
            "host:port the inference nodes move to, the same value as control_plane_endpoint."
        )
    )
    previous_endpoints: list[str] = Field(
        description=(
            "host:port of every address still announced beside new_endpoint, sorted. Keep "
            "them reachable until waiting_for_inference_nodes is empty: the control plane "
            "then stops announcing them and removes them from its certificates, by itself."
        )
    )
    started_at: datetime = Field(
        description="When new_endpoint was announced beside the previous addresses."
    )
    waiting_for_inference_nodes: list[InferenceNodeAddressCheck] = Field(
        description=(
            "The inference nodes that are not removed and have not reported a check of "
            "new_endpoint that passed after started_at, connected or not, by display "
            "name. Nothing to do but fix what each one reports; removing an inference "
            "node ends the wait for it."
        )
    )


def node_endpoint(management_address: str, management_port: int) -> str:
    """An endpoint as an inference node spells it in its reports: ``host:port``, the
    port always named and an IPv6 address unbracketed (the node's
    ``formatEndpointAddress``), so the two compare as text."""
    return f"{management_address}:{management_port}"


def _endpoint(row: ControlPlaneEndpointRow) -> str:
    return node_endpoint(row.management_address, row.management_port)


def announced_endpoint_checks_of(inference_node: InferenceNodeRow) -> list[dict] | None:
    """The node's stored latest check of each announced address
    (``inference_nodes.announced_endpoint_checks_to_storage``); None before it reported
    any."""
    management_connection = inference_node.management_connection
    if not isinstance(management_connection, dict):
        return None
    fallback = management_connection.get("recovery_fallback")
    if not isinstance(fallback, dict):
        return None
    checks = fallback.get("announced_endpoint_checks")
    if not isinstance(checks, list) or not checks:
        return None
    return [check for check in checks if isinstance(check, dict)]


def passed_announced_endpoints(checks: list[dict]) -> list[str]:
    """The endpoints whose latest check passed, sorted."""
    return sorted(str(check.get("endpoint")) for check in checks if check.get("error") is None)


def _passed_since(checks: list[dict], endpoint: str, started_at: datetime) -> bool:
    """Whether the node's latest check of ``endpoint`` passed after the change started:
    what the retirement decides on. A check from before (the same address announced in
    an earlier change) proves nothing about the certificates and the network now."""
    for check in checks:
        if check.get("endpoint") != endpoint or check.get("error") is not None:
            continue
        checked_at = check.get("checked_at")
        if not isinstance(checked_at, str):
            return False
        return datetime.fromisoformat(checked_at) >= started_at
    return False


def _failed_check_of(checks: list[dict], endpoint: str) -> NewEndpointCheck | None:
    for check in checks:
        error = check.get("error")
        if check.get("endpoint") != endpoint or not isinstance(error, dict):
            continue
        checked_at = check.get("checked_at")
        return NewEndpointCheck(
            checked_at=datetime.fromisoformat(checked_at) if isinstance(checked_at, str) else None,
            failure_reason=str(error.get("message") or error.get("code")),
        )
    return None


async def inference_nodes_waiting_for(
    database_session: AsyncSession,
    new_endpoint: str,
    started_at: datetime,
    database_current_time: datetime,
) -> list[InferenceNodeAddressCheck]:
    """The inference nodes that are not removed and have not reported a check of
    ``new_endpoint`` that passed after ``started_at``, by display name, connected or not:
    an offline node learns the new address only when it connects through one it knows,
    so the previous address waits for it."""
    waiting: list[InferenceNodeAddressCheck] = []
    inference_nodes = (
        await database_session.scalars(
            select(InferenceNodeRow)
            .where(InferenceNodeRow.administrative_state != REMOVED)
            .order_by(InferenceNodeRow.display_name)
        )
    ).all()
    for inference_node in inference_nodes:
        checks = announced_endpoint_checks_of(inference_node)
        reachable = passed_announced_endpoints(checks) if checks is not None else None
        if checks is not None and _passed_since(checks, new_endpoint, started_at):
            continue
        connection_status, last_contact_at, _session = await connection_status_of_inference_node(
            database_session, inference_node.inference_node_id, database_current_time
        )
        waiting.append(
            InferenceNodeAddressCheck(
                inference_node_id=inference_node.inference_node_id,
                display_name=inference_node.display_name,
                connection_status=_connection_status(connection_status),
                last_contact_at=as_utc(last_contact_at),
                new_endpoint_check=(
                    _failed_check_of(checks, new_endpoint) if checks is not None else None
                ),
                reachable_endpoints=reachable,
            )
        )
    return waiting


def _connection_status(connection_status: str) -> InferenceNodeConnectionStatus:
    if connection_status == "connected":
        return "connected"
    if connection_status == "disconnected":
        return "disconnected"
    if connection_status == "lost":
        return "lost"
    raise ValueError(f"Unexpected inference node connection status {connection_status!r}")


async def read_address_change(
    database_session: AsyncSession,
    management_address: str | None,
    *,
    control_plane_node_id: uuid.UUID | None = None,
    management_port: int | None = None,
) -> ControlPlaneAddressChange | None:
    """One machine's address change in progress (this machine's by default), or None
    when only the address in effect is announced (or there is none)."""
    if management_address is None:
        return None
    machine_id = (
        control_plane_node_id if control_plane_node_id is not None else settings.control_plane_node_id
    )
    port = (
        management_port
        if management_port is not None
        else settings.node_connect_https_port_in_effect
    )
    rows = (
        await database_session.scalars(
            select(ControlPlaneEndpointRow).where(
                ControlPlaneEndpointRow.control_plane_node_id == machine_id,
                ControlPlaneEndpointRow.enabled.is_(True),
            )
        )
    ).all()
    previous = sorted(
        _endpoint(row)
        for row in rows
        if not (row.management_address == management_address and row.management_port == port)
    )
    if not previous:
        return None
    new_endpoint = node_endpoint(management_address, port)
    new_rows = [
        row
        for row in rows
        if row.management_address == management_address and row.management_port == port
    ]
    if not new_rows:
        # The address in effect is not announced yet (its row is added at the machine's
        # next heartbeat or save): nothing has started.
        return None
    started_at = as_utc(new_rows[0].updated_at)
    if started_at is None:
        raise RuntimeError(
            f"the control-plane endpoint row of {new_endpoint} has no time it was enabled"
        )
    database_current_time = await database_session.scalar(select(func.now()))
    if database_current_time is None:
        raise RuntimeError(
            "the database did not answer its own clock (SELECT now()); the inference nodes "
            "the address change waits for cannot be listed"
        )
    return ControlPlaneAddressChange(
        new_endpoint=new_endpoint,
        previous_endpoints=previous,
        started_at=started_at,
        waiting_for_inference_nodes=await inference_nodes_waiting_for(
            database_session, new_endpoint, started_at, database_current_time
        ),
    )


def previous_addresses_gone(
    machine: ControlPlaneNodeRow, previous_endpoints: Iterable[str]
) -> list[str]:
    """The IP addresses of a change's previous endpoints when the machine has none of them
    any more: an inference node that is not connected then learns the new endpoint nowhere.
    Empty when one may still answer: an address the machine has, a DNS name, or a machine
    whose addresses were not detected."""
    detected = lan_addresses_of(machine)
    hosts = {endpoint.rsplit(":", 1)[0] for endpoint in previous_endpoints}
    if not detected or any(host in detected or not is_ip_address(host) for host in hosts):
        return []
    return sorted(hosts)


async def addresses_to_connect_again(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> str | None:
    """What ``onprem-ai-node connect --control-plane-addresses`` takes for an inference node
    that is not connected and knows no address of any control-plane machine any more. None
    when it still knows one that may answer: it then connects again by itself."""
    addresses: list[str] = []
    for machine in await every_machine(database_session):
        address = address_in_effect_of(machine).address
        port = await inference_port_of(database_session, machine, address) if address else None
        if address is None or port is None:
            # It announces no address, so no inference node connects to it.
            continue
        change = await read_address_change(
            database_session,
            address,
            control_plane_node_id=machine.control_plane_node_id,
            management_port=port,
        )
        if (
            change is None
            or not previous_addresses_gone(machine, change.previous_endpoints)
            or inference_node_id
            not in {node.inference_node_id for node in change.waiting_for_inference_nodes}
        ):
            return None
        addresses.append(host_with_port(address, port))
    return ",".join(addresses) or None


async def retire_previous_endpoints_when_reached(
    database_session: AsyncSession, management_address: str | None
) -> bool:
    """Retire this machine's previous endpoint rows once every inference node that is
    not removed has reported a passed check of the address in effect; answers whether
    anything was retired (the topology revision then advances). The caller commits.

    Only the machine itself retires its rows this way, at its heartbeat: it knows its
    port, and its edge certificates follow the rows."""
    change = await read_address_change(database_session, management_address)
    if change is None or change.waiting_for_inference_nodes or management_address is None:
        return False
    return await _retire_other_endpoints(
        database_session,
        settings.control_plane_node_id,
        management_address,
        settings.node_connect_https_port_in_effect,
    )


class InferenceNodesNotNamedError(Exception):
    """The change still waits for inference nodes that the caller did not name."""

    def __init__(self, not_named: list[InferenceNodeAddressCheck]) -> None:
        super().__init__(", ".join(node.display_name for node in not_named))
        self.not_named = not_named


async def finish_address_change(
    database_session: AsyncSession,
    machine: ControlPlaneNodeRow,
    management_address: str,
    management_port: int,
    leave_behind_inference_node_ids: list[uuid.UUID],
) -> ControlPlaneAddressChange | None:
    """Finish ``machine``'s address change without the inference nodes named: retire its
    previous endpoint rows now. Answers the change as it was, or None when none was in
    progress. The caller commits.

    Every inference node the change still waits for must be named, so a node that went
    offline a moment ago is never cut off unseen: InferenceNodesNotNamedError otherwise."""
    change = await read_address_change(
        database_session,
        management_address,
        control_plane_node_id=machine.control_plane_node_id,
        management_port=management_port,
    )
    if change is None:
        return None
    not_named = [
        node
        for node in change.waiting_for_inference_nodes
        if node.inference_node_id not in leave_behind_inference_node_ids
    ]
    if not_named:
        raise InferenceNodesNotNamedError(not_named)
    await _retire_other_endpoints(
        database_session, machine.control_plane_node_id, management_address, management_port
    )
    return change


async def _retire_other_endpoints(
    database_session: AsyncSession,
    control_plane_node_id: uuid.UUID,
    management_address: str,
    management_port: int,
) -> bool:
    """Retire every enabled endpoint row of the machine but the one in effect, and advance
    the topology revision. The caller commits."""
    current_time = datetime.now(UTC)
    retired = await database_session.execute(
        update(ControlPlaneEndpointRow)
        .where(
            ControlPlaneEndpointRow.control_plane_node_id == control_plane_node_id,
            ControlPlaneEndpointRow.enabled.is_(True),
            (ControlPlaneEndpointRow.management_address != management_address)
            | (ControlPlaneEndpointRow.management_port != management_port),
        )
        .values(enabled=False, updated_at=current_time)
    )
    if rowcount_of(retired) == 0:
        return False
    control_plane_topology = await database_session.get(ControlPlaneTopologyRow, 1)
    if control_plane_topology is not None:
        control_plane_topology.topology_revision += 1
        control_plane_topology.updated_at = current_time
    return True
