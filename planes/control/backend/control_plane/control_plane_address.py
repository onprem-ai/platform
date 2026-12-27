"""Each control-plane machine's addresses in effect, decided in one place.

A machine's addresses are settings of its config file
(/etc/onprem-ai/control-plane/config.env), read again at every start of its control plane
(docs/architecture/control-plane-address.md):

- NODE_CONNECT_ADDRESS: the address inference nodes dial to reach that machine. Without
  it (``automatic``), the machine's own LAN address, as its machine-address-detector
  service detected it (``control_plane.machine_addresses``);
- API_ADDRESS: the address API clients use, beside the machine's LAN addresses;
- ADMIN_ADDRESS: the web UI's address in every link the platform builds itself. Without
  it, API_ADDRESS, else the LAN address.

This process knows its own machine's from its environment. For every other machine it
reads the ``control_plane_nodes`` row, into which each machine reports its settings at
every start (``config_file_addresses``) and what its detector answered at every heartbeat
(``record_lan_address_detection``), so any control-plane backend instance can answer for
every machine.

Every consumer reads the addresses here: the control-plane topology (one endpoint row per
machine), the install and connect commands, the edge certificates, the desired state, and
the Configuration and APIs pages. The browser's own address is never used: an operator
may open the admin UI under a name the inference nodes cannot, or must not, dial.
"""

import ipaddress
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

#: Where an address in effect came from: the machine's config file, or its detected LAN
#: address. Contract vocabulary, answered by the Configuration page's read and the join
#: token's ``address_source``.
ControlPlaneAddressSource = Literal["manual", "machine-lan-address"]

#: The longest detection reason a machine stores; the reason is cropped beyond.
DETECTION_REASON_MAX_CHARACTERS = 1000

#: Operator words for a machine that has not reported its detected address yet.
_NOT_REPORTED_YET = (
    "This control-plane machine has not reported its network address yet. It does so "
    "when its control plane starts and every few seconds after that; check that the "
    "control plane runs on it."
)



def where_to_set(setting: str, machine: str) -> str:
    """How an operator sets one of a machine's addresses, as the end of a sentence that
    says what to set: the one place every message takes it from."""
    return (
        f"{setting} of {machine} under Configuration → Network → Network settings, or in "
        "its config file (/etc/onprem-ai/control-plane/config.env), then run "
        "'sudo onprem-ai-ctl config apply' there"
    )


_NO_DEFAULT_ROUTE = (
    "This machine has no network address other networks reach it on (no default route), "
    "so no address could be detected for inference nodes. Connect the machine to its "
    f"network, or set {where_to_set('NODE_CONNECT_ADDRESS', 'this machine')}."
)


class ControlPlaneAddress(BaseModel):
    """One machine's address in effect, where it came from, or why there is none."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    mode: ControlPlaneAddressMode
    #: The address inference nodes dial, without port; None when there is none.
    address: str | None
    source: ControlPlaneAddressSource | None
    #: Operator words: why automatic mode found no address. None when there is one, and
    #: in manual mode.
    unavailable_reason: str | None


class LanAddressDetection(BaseModel):
    """What a machine's detector answered: its LAN address, or why there is none."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    lan_address: str | None
    unavailable_reason: str | None
    #: The IP addresses of the machine's other network interfaces.
    other_lan_addresses: list[str] = []
    #: False when the detector's file could not be read: nothing is known then.
    detector_answered: bool = True
    #: The API's plain HTTP port; None while plain HTTP is off.
    api_http_port: int | None = None
    #: The machine's own name. This process's is its container's: another random one after
    #: every update and every changed setting.
    hostname: str | None = None


def _is_ip_address(name: str) -> bool:
    try:
        ipaddress.ip_address(name)
    except ValueError:
        return False
    return True


async def detect_lan_address() -> LanAddressDetection:
    """This machine's LAN address as its detector last wrote it, or the reason in
    operator words. Read on the machine the caller runs on."""
    try:
        detected = await read_machine_addresses()
    except MachineAddressesUnavailable as exc:
        return LanAddressDetection(
            lan_address=None, unavailable_reason=str(exc), detector_answered=False
        )
    # The detector's list holds the machine's hostname too: that is no LAN address.
    other = [
        address
        for address in detected.machine_addresses
        if address != detected.lan_address and _is_ip_address(address)
    ]
    return LanAddressDetection(
        lan_address=detected.lan_address,
        unavailable_reason=_NO_DEFAULT_ROUTE if detected.lan_address is None else None,
        other_lan_addresses=other,
        api_http_port=detected.api_http_port,
        hostname=next(
            (name for name in reversed(detected.machine_addresses) if not _is_ip_address(name)),
            None,
        ),
    )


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
    machine.other_lan_addresses_detected = detection.other_lan_addresses
    machine.lan_address_detection_unavailable_reason = stored_detection_reason(detection)
    machine.lan_address_reported_at = reported_at
    if detection.detector_answered:
        machine.api_http_port = detection.api_http_port
    if detection.hostname is not None:
        machine.hostname = detection.hostname


class ConfigFileAddresses(BaseModel):
    """The addresses and ports a machine's config file gave its control plane."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    node_connect_address: str | None
    api_address: str | None
    #: NULL for a machine that has not started with a release that reports it, as the
    #: other ports are.
    api_https_port: int | None
    #: The port inference nodes dial: NODE_CONNECT_HTTPS_PORT, or the API port.
    node_connect_https_port: int | None
    admin_address: str | None
    admin_https_port: int | None


def _is_this_machine(machine: ControlPlaneNodeRow | None) -> bool:
    """None is this machine before it registered (the installer's certificate check runs
    before the first start)."""
    return machine is None or machine.control_plane_node_id == settings.control_plane_node_id


def config_file_addresses_of(machine: ControlPlaneNodeRow | None) -> ConfigFileAddresses:
    """One machine's settings: this machine's from this process's environment, which is
    right also before the machine reported them (a new config file is checked before the
    start that applies it), another machine's as it reported them."""
    if machine is None or _is_this_machine(machine):
        return ConfigFileAddresses(
            node_connect_address=settings.node_connect_address,
            api_address=settings.api_address,
            api_https_port=settings.api_https_port,
            node_connect_https_port=settings.node_connect_https_port_in_effect,
            admin_address=settings.admin_address,
            admin_https_port=settings.admin_https_port,
        )
    return ConfigFileAddresses(
        node_connect_address=(
            machine.control_plane_address
            if machine.control_plane_address_mode == "manual"
            else None
        ),
        api_address=machine.api_address,
        api_https_port=machine.api_https_port,
        node_connect_https_port=machine.node_connect_https_port,
        admin_address=machine.admin_address,
        admin_https_port=machine.admin_https_port,
    )


def reported_config_file_addresses() -> dict[str, object]:
    """The columns of this machine's own row that hold its settings, as it reports them
    at every start."""
    own = config_file_addresses_of(None)
    return {
        "control_plane_address_mode": (
            "manual" if own.node_connect_address is not None else "automatic"
        ),
        "control_plane_address": own.node_connect_address,
        "api_address": own.api_address,
        "api_https_port": own.api_https_port,
        "node_connect_https_port": own.node_connect_https_port,
        "admin_address": own.admin_address,
        "admin_https_port": own.admin_https_port,
    }


def lan_addresses_of(machine: ControlPlaneNodeRow) -> list[str]:
    """The machine's detected LAN addresses, the one of its default route first."""
    first = [machine.lan_address_detected] if machine.lan_address_detected is not None else []
    return [*first, *(machine.other_lan_addresses_detected or [])]


def admin_address_in_effect_of(machine: ControlPlaneNodeRow) -> str | None:
    """The host of every link to the web UI of ``machine`` that the platform builds."""
    configured = config_file_addresses_of(machine)
    return configured.admin_address or configured.api_address or machine.lan_address_detected


def address_in_effect_of(machine: ControlPlaneNodeRow | None) -> ControlPlaneAddress:
    """The address inference nodes dial one machine by: its NODE_CONNECT_ADDRESS, or the
    LAN address it last reported.

    None is this machine before it registered: with no NODE_CONNECT_ADDRESS, nothing is
    reported yet."""
    configured = config_file_addresses_of(machine).node_connect_address
    if configured is not None:
        return ControlPlaneAddress(
            mode="manual", address=configured, source="manual", unavailable_reason=None
        )
    if machine is None:
        return ControlPlaneAddress(
            mode="automatic", address=None, source=None, unavailable_reason=_NOT_REPORTED_YET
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
    """The port inference nodes dial ``address`` of ``machine`` on.

    A machine reports it at every start. One that has not started with a release that
    reports it is known from the endpoint row it recorded for the address; None while it
    has not recorded one yet (it does at its next heartbeat)."""
    reported = config_file_addresses_of(machine).node_connect_https_port
    if reported is not None:
        return reported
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
    #: The machine's API_ADDRESS and ADMIN_ADDRESS; None when they are not set.
    api_address: str | None
    admin_address: str | None


async def every_machine_address_in_effect(
    database_session: AsyncSession, *, including_unregistered_self: bool = False
) -> list[MachineAddressInEffect]:
    """Every machine, by hostname, with its address in effect and its inference port.

    ``including_unregistered_self`` adds this machine when it has not registered yet
    (the installer's certificate check runs before the first start), with its
    NODE_CONNECT_ADDRESS, or the address its detector found."""
    answers: list[MachineAddressInEffect] = []
    machines = await every_machine(database_session)
    if including_unregistered_self and all(
        machine.control_plane_node_id != settings.control_plane_node_id for machine in machines
    ):
        in_effect = address_in_effect_of(None)
        # Not reported yet: the detector's file on this machine is the answer.
        detection = await detect_lan_address()
        if in_effect.mode == "automatic":
            in_effect = ControlPlaneAddress(
                mode="automatic",
                address=detection.lan_address,
                source="machine-lan-address" if detection.lan_address is not None else None,
                unavailable_reason=detection.unavailable_reason,
            )
        answers.append(
            MachineAddressInEffect(
                control_plane_node_id=settings.control_plane_node_id,
                hostname=detection.hostname or socket.gethostname(),
                in_effect=in_effect,
                inference_port=settings.node_connect_https_port_in_effect,
                api_address=settings.api_address,
                admin_address=settings.admin_address,
            )
        )
    for machine in machines:
        in_effect = address_in_effect_of(machine)
        configured = config_file_addresses_of(machine)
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
                api_address=configured.api_address,
                admin_address=configured.admin_address,
            )
        )
    return answers
