"""The control-plane address for inference nodes in effect, per machine, decided in one place.

Every control-plane machine has its own address, the one inference nodes dial to reach
that machine (docs/architecture/control-plane-address.md). It is a setting of the
machine (``control_plane_nodes``), set under Configuration → Network → Inference node
endpoints, one entry per machine, in two modes:

- ``automatic``: the machine's own LAN address, as its machine-address-detector service
  detected it (``control_plane.machine_addresses``). Each machine reports what its
  detector answered into its own row (``report_lan_address_detection``), so any
  control-plane backend instance can answer for every machine.
- ``manual``: the address the operator stated for that machine.

Every consumer reads the address here: the control-plane topology (one endpoint row
per machine), the install and connect commands (every machine's address), the edge
certificates (each machine names its own), the desired state, and the Configuration
page. The browser's own address is never used: an operator may open the admin UI under
a name the inference nodes cannot, or must not, dial. The API gateway's public base URL
is never used either: it is one name for every machine, for API clients.
"""

import socket
import uuid
from datetime import datetime
from typing import Literal

from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.config import settings
from control_plane.machine_addresses import MachineAddressesUnavailable, read_machine_addresses
from control_plane.models import ControlPlaneEndpointRow, ControlPlaneNodeRow
from control_plane.smoke_test_failures import bounded_error_message

ControlPlaneAddressMode = Literal["automatic", "manual"]

#: Where an address in effect came from: the operator's statement, or the machine's
#: detected LAN address. Contract vocabulary, answered by the Configuration page's read
#: and the join token's ``address_source``.
ControlPlaneAddressSource = Literal["manual", "machine-lan-address"]

#: The longest detection reason a machine stores; the reason is cropped beyond.
DETECTION_REASON_MAX_CHARACTERS = 1000

#: Operator words for a machine that has not reported its detected address yet.
_NOT_REPORTED_YET = (
    "This control-plane machine has not reported its network address yet. It does so "
    "when its control plane starts and every few seconds after that; check that the "
    "control plane runs on it."
)

_NO_DEFAULT_ROUTE = (
    "This machine has no network address other networks reach it on (no default route), "
    "so no address could be detected for inference nodes. Connect the machine to its "
    "network, or clear 'Detect automatically' for this machine and enter the address "
    "under Configuration → Network → Inference node endpoints."
)


class ControlPlaneAddress(BaseModel):
    """One machine's address in effect, where it came from, or why there is none."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    mode: ControlPlaneAddressMode
    #: The address inference nodes dial, without port; None when there is none.
    address: str | None
    source: ControlPlaneAddressSource | None
    #: Operator words: why automatic mode found no address. None when there is one, and
    #: in manual mode (a manual mode without an address is the operator's choice).
    unavailable_reason: str | None


class LanAddressDetection(BaseModel):
    """What a machine's detector answered: its LAN address, or why there is none."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    lan_address: str | None
    unavailable_reason: str | None


async def detect_lan_address() -> LanAddressDetection:
    """This machine's LAN address as its detector last wrote it, or the reason in
    operator words. Read on the machine the caller runs on."""
    try:
        detected = await read_machine_addresses()
    except MachineAddressesUnavailable as exc:
        return LanAddressDetection(lan_address=None, unavailable_reason=str(exc))
    if detected.lan_address is None:
        return LanAddressDetection(lan_address=None, unavailable_reason=_NO_DEFAULT_ROUTE)
    return LanAddressDetection(lan_address=detected.lan_address, unavailable_reason=None)


def stored_detection_reason(detection: LanAddressDetection) -> str | None:
    """The detection's reason as a machine's row stores it: redacted and cropped."""
    if detection.unavailable_reason is None:
        return None
    return bounded_error_message(detection.unavailable_reason, DETECTION_REASON_MAX_CHARACTERS)


def record_lan_address_detection(
    machine: ControlPlaneNodeRow, detection: LanAddressDetection, reported_at: datetime
) -> None:
    """Write this machine's detection into its own row (the caller commits)."""
    machine.lan_address_detected = detection.lan_address
    machine.lan_address_detection_unavailable_reason = stored_detection_reason(detection)
    machine.lan_address_reported_at = reported_at


def address_in_effect_of(machine: ControlPlaneNodeRow | None) -> ControlPlaneAddress:
    """The address in effect for one machine's row, as stored: the manual address, or
    the LAN address the machine last reported.

    None is a machine that has not registered yet (the installer's certificate check
    runs before the first start): its address is then the one the row will be created
    with, the installer's seed (CONTROL_PLANE_ADDRESS) in manual mode, or automatic
    with nothing reported yet."""
    if machine is None:
        if settings.control_plane_address is not None:
            return ControlPlaneAddress(
                mode="manual",
                address=settings.control_plane_address,
                source="manual",
                unavailable_reason=None,
            )
        return ControlPlaneAddress(
            mode="automatic", address=None, source=None, unavailable_reason=_NOT_REPORTED_YET
        )
    if machine.control_plane_address_mode == "manual":
        return ControlPlaneAddress(
            mode="manual",
            address=machine.control_plane_address,
            source="manual" if machine.control_plane_address is not None else None,
            unavailable_reason=None,
        )
    if machine.lan_address_detected is not None:
        return ControlPlaneAddress(
            mode="automatic",
            address=machine.lan_address_detected,
            source="machine-lan-address",
            unavailable_reason=None,
        )
    return ControlPlaneAddress(
        mode="automatic",
        address=None,
        source=None,
        unavailable_reason=(
            machine.lan_address_detection_unavailable_reason
            if machine.lan_address_reported_at is not None
            and machine.lan_address_detection_unavailable_reason is not None
            else _NOT_REPORTED_YET
        ),
    )


async def this_machine(database_session: AsyncSession) -> ControlPlaneNodeRow | None:
    """The row of the machine this process runs on; None before it registered."""
    return await database_session.get(ControlPlaneNodeRow, settings.control_plane_node_id)


async def this_machine_address_in_effect(database_session: AsyncSession) -> ControlPlaneAddress:
    """The address in effect for the machine this process runs on."""
    return address_in_effect_of(await this_machine(database_session))


async def every_machine(database_session: AsyncSession) -> list[ControlPlaneNodeRow]:
    """Every control-plane machine, by hostname: the one order the Configuration page,
    the install command and the desired state list them in, whichever machine answers."""
    return list(
        (
            await database_session.scalars(
                select(ControlPlaneNodeRow).order_by(
                    ControlPlaneNodeRow.hostname, ControlPlaneNodeRow.control_plane_node_id
                )
            )
        ).all()
    )


async def inference_port_of(
    database_session: AsyncSession, machine: ControlPlaneNodeRow, address: str
) -> int | None:
    """The inference port inference nodes dial ``address`` of ``machine`` on.

    This machine's is its own setting (``INFERENCE_PORT``). Another machine's is known
    from the endpoint row it recorded for the address; None while it has not recorded
    one yet (it does at its next heartbeat)."""
    if machine.control_plane_node_id == settings.control_plane_node_id:
        return settings.inference_port
    return await database_session.scalar(
        select(ControlPlaneEndpointRow.management_port)
        .where(
            ControlPlaneEndpointRow.control_plane_node_id == machine.control_plane_node_id,
            ControlPlaneEndpointRow.management_address == address,
            ControlPlaneEndpointRow.enabled.is_(True),
        )
        .order_by(ControlPlaneEndpointRow.updated_at.desc())
        .limit(1)
    )


class MachineAddressInEffect(BaseModel):
    """One machine with its address in effect and the port inference nodes dial it on."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    control_plane_node_id: uuid.UUID
    hostname: str
    in_effect: ControlPlaneAddress
    #: None while there is no address, or another machine has not recorded it yet.
    inference_port: int | None


async def every_machine_address_in_effect(
    database_session: AsyncSession, *, including_unregistered_self: bool = False
) -> list[MachineAddressInEffect]:
    """Every machine, by hostname, with its address in effect and its inference port.

    ``including_unregistered_self`` adds this machine when it has not registered yet
    (the installer's certificate check runs before the first start), with the address
    its row will be created with: the seed, or the address its detector found."""
    answers: list[MachineAddressInEffect] = []
    machines = await every_machine(database_session)
    if including_unregistered_self and all(
        machine.control_plane_node_id != settings.control_plane_node_id for machine in machines
    ):
        in_effect = address_in_effect_of(None)
        if in_effect.mode == "automatic":
            # Not reported yet: the detector's file on this machine is the answer.
            detection = await detect_lan_address()
            in_effect = ControlPlaneAddress(
                mode="automatic",
                address=detection.lan_address,
                source="machine-lan-address" if detection.lan_address is not None else None,
                unavailable_reason=detection.unavailable_reason,
            )
        answers.append(
            MachineAddressInEffect(
                control_plane_node_id=settings.control_plane_node_id,
                hostname=socket.gethostname(),
                in_effect=in_effect,
                inference_port=settings.inference_port,
            )
        )
    for machine in machines:
        in_effect = address_in_effect_of(machine)
        answers.append(
            MachineAddressInEffect(
                control_plane_node_id=machine.control_plane_node_id,
                hostname=machine.hostname,
                in_effect=in_effect,
                inference_port=(
                    await inference_port_of(database_session, machine, in_effect.address)
                    if in_effect.address is not None
                    else None
                ),
            )
        )
    return answers


async def machine_by_id(
    database_session: AsyncSession, control_plane_node_id: uuid.UUID
) -> ControlPlaneNodeRow | None:
    """One machine's row; None when no machine with this id registered."""
    return await database_session.get(ControlPlaneNodeRow, control_plane_node_id)
