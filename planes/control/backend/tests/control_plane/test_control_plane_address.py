"""Each control-plane machine's address for inference nodes in effect, decided in one
place: 'automatic' is the LAN address the machine's own detector reported into its row,
'manual' is the operator's address for that machine. The API gateway's public base URL
plays no part: it is one name for every machine, for API clients.

control_plane/control_plane_address.py.
"""

import uuid
from datetime import UTC, datetime

import pytest

from control_plane.config import settings
from control_plane.control_plane_address import (
    DETECTION_REASON_MAX_CHARACTERS,
    ControlPlaneAddress,
    LanAddressDetection,
    address_in_effect_of,
    detect_lan_address,
    record_lan_address_detection,
)
from control_plane.models import ControlPlaneNodeRow
from tests.control_plane.machine_address_support import MachineAddressesFile

REPORTED_AT = datetime(2026, 10, 27, 9, 0, tzinfo=UTC)


def _machine(
    *,
    mode: str = "automatic",
    address: str | None = None,
    detected: str | None = None,
    reason: str | None = None,
    reported: bool = True,
) -> ControlPlaneNodeRow:
    return ControlPlaneNodeRow(
        control_plane_node_id=uuid.uuid4(),
        hostname="cp-1",
        first_registered_at=REPORTED_AT,
        last_registered_at=REPORTED_AT,
        control_plane_address_mode=mode,
        control_plane_address=address,
        lan_address_detected=detected,
        lan_address_detection_unavailable_reason=reason,
        lan_address_reported_at=REPORTED_AT if reported else None,
    )


def test_automatic_is_the_lan_address_the_machine_reported() -> None:
    in_effect = address_in_effect_of(_machine(detected="192.0.2.70"))

    assert in_effect == ControlPlaneAddress(
        mode="automatic",
        address="192.0.2.70",
        source="machine-lan-address",
        unavailable_reason=None,
    )


def test_automatic_ignores_a_stored_address() -> None:
    machine = _machine(detected="192.0.2.70")
    machine.control_plane_address = "198.51.100.70"

    assert address_in_effect_of(machine).address == "192.0.2.70"


def test_automatic_without_a_lan_address_answers_the_machines_reason() -> None:
    in_effect = address_in_effect_of(
        _machine(reason="This machine has no network address other networks reach it on.")
    )

    assert in_effect.address is None
    assert in_effect.source is None
    assert in_effect.unavailable_reason == (
        "This machine has no network address other networks reach it on."
    )


def test_automatic_before_the_machine_reported_says_so() -> None:
    in_effect = address_in_effect_of(_machine(reported=False))

    assert in_effect.address is None
    assert in_effect.unavailable_reason is not None
    assert "has not reported its network address yet" in in_effect.unavailable_reason


def test_manual_with_an_address_is_that_address() -> None:
    in_effect = address_in_effect_of(
        _machine(mode="manual", address="cp.example.test", detected="192.0.2.70")
    )

    assert in_effect == ControlPlaneAddress(
        mode="manual", address="cp.example.test", source="manual", unavailable_reason=None
    )


def test_manual_without_an_address_is_none_and_no_reason() -> None:
    """Manual mode with nothing stored is the operator's choice: there is nothing for a
    detection to explain."""
    in_effect = address_in_effect_of(_machine(mode="manual", detected="192.0.2.70"))

    assert in_effect == ControlPlaneAddress(
        mode="manual", address=None, source=None, unavailable_reason=None
    )


@pytest.mark.parametrize("seed", [None, "192.0.2.80"])
def test_an_unregistered_machine_is_its_seed_or_automatic(
    monkeypatch: pytest.MonkeyPatch, seed: str | None
) -> None:
    """Before the machine registered (the installer's certificate check runs before the
    first start), the address is the one its row will be created with."""
    monkeypatch.setattr(settings, "control_plane_address", seed)

    in_effect = address_in_effect_of(None)

    if seed is None:
        assert (in_effect.mode, in_effect.address) == ("automatic", None)
        assert in_effect.unavailable_reason is not None
    else:
        assert in_effect == ControlPlaneAddress(
            mode="manual", address=seed, source="manual", unavailable_reason=None
        )


async def test_the_detection_reads_the_detectors_file(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    machine_addresses_file.write("192.0.2.70", ["192.0.2.70", "172.17.0.1"])

    assert await detect_lan_address() == LanAddressDetection(
        lan_address="192.0.2.70", unavailable_reason=None
    )


async def test_the_detection_without_a_default_route_names_the_way_out(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    machine_addresses_file.write(None, ["172.17.0.1"])

    detection = await detect_lan_address()

    assert detection.lan_address is None
    assert detection.unavailable_reason is not None
    assert "no default route" in detection.unavailable_reason
    assert "Configuration → Network → Inference node endpoints" in detection.unavailable_reason
    # A bridge address is never offered in its place.
    assert "172.17.0.1" not in detection.unavailable_reason


async def test_the_detection_without_the_file_names_the_service(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    machine_addresses_file.remove()

    detection = await detect_lan_address()

    assert detection.lan_address is None
    assert detection.unavailable_reason is not None
    assert "machine-address-detector" in detection.unavailable_reason


def test_a_long_reason_is_cropped_and_marked_never_refused() -> None:
    machine = _machine(reported=False)
    reason = "The detector could not read the routes. " * 100

    record_lan_address_detection(
        machine, LanAddressDetection(lan_address=None, unavailable_reason=reason), REPORTED_AT
    )

    stored = machine.lan_address_detection_unavailable_reason
    assert stored is not None
    assert len(stored) <= DETECTION_REASON_MAX_CHARACTERS
    assert "characters removed" in stored
    assert stored.startswith("The detector could not read the routes.")
    assert machine.lan_address_reported_at == REPORTED_AT
