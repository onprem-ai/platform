"""Each control-plane machine's addresses in effect, decided in one place: the ones its
config file gives, and the LAN addresses its own detector found. The address for inference
nodes is 'manual' when the config file names one, else 'automatic'.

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
    admin_address_in_effect_of,
    detect_lan_address,
    lan_addresses_of,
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


def test_this_machine_uses_its_config_file_before_it_reported_it(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The row still holds what the last start reported; the process already has the new
    config file. Another machine is known by its row only."""
    monkeypatch.setattr(settings, "node_connect_address", "198.51.100.9")
    own = _machine(mode="manual", address="198.51.100.8", detected="192.0.2.70")
    own.control_plane_node_id = settings.control_plane_node_id

    assert address_in_effect_of(own).address == "198.51.100.9"
    monkeypatch.setattr(settings, "node_connect_address", None)
    assert address_in_effect_of(own).address == "192.0.2.70"


@pytest.mark.parametrize("configured", [None, "192.0.2.80"])
def test_a_machine_that_never_registered_uses_its_config_file(
    monkeypatch: pytest.MonkeyPatch, configured: str | None
) -> None:
    """The installer's certificate check runs before the first start: the address is the
    one the machine's row will be created with."""
    monkeypatch.setattr(settings, "node_connect_address", configured)

    in_effect = address_in_effect_of(None)

    if configured is None:
        assert (in_effect.mode, in_effect.address) == ("automatic", None)
        assert in_effect.unavailable_reason is not None
    else:
        assert in_effect == ControlPlaneAddress(
            mode="manual", address=configured, source="manual", unavailable_reason=None
        )


@pytest.mark.parametrize(
    ("admin_address", "api_address", "expected"),
    [
        ("admin.example.test", "ai.example.test", "admin.example.test"),
        (None, "ai.example.test", "ai.example.test"),
        (None, None, "192.0.2.70"),
    ],
)
def test_links_to_the_web_ui_name_the_admin_address_else_the_api_address_else_the_lan_address(
    admin_address: str | None, api_address: str | None, expected: str
) -> None:
    machine = _machine(mode="manual", address="10.8.0.1", detected="192.0.2.70")
    machine.admin_address = admin_address
    machine.api_address = api_address

    # Never the address for inference nodes, which may be on a network of their own.
    assert admin_address_in_effect_of(machine) == expected


def test_the_lan_addresses_start_with_the_default_routes() -> None:
    machine = _machine(detected="192.0.2.70")
    assert lan_addresses_of(machine) == ["192.0.2.70"]
    machine.other_lan_addresses_detected = ["10.9.0.4", "fd00::4"]
    assert lan_addresses_of(machine) == ["192.0.2.70", "10.9.0.4", "fd00::4"]


async def test_the_detection_reads_the_detectors_file(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    machine_addresses_file.write("192.0.2.70", ["192.0.2.70", "10.9.0.4", "cp-1"])

    assert await detect_lan_address() == LanAddressDetection(
        lan_address="192.0.2.70",
        unavailable_reason=None,
        other_lan_addresses=["10.9.0.4"],
        hostname="cp-1",
    )


def test_a_machine_is_named_by_its_own_name_never_by_its_containers() -> None:
    machine = _machine(reported=False)
    machine.hostname = "36d3d54e77cf"

    # The detector has not answered: the name stays.
    record_lan_address_detection(
        machine,
        LanAddressDetection(lan_address=None, unavailable_reason="x", detector_answered=False),
        REPORTED_AT,
    )
    assert machine.hostname == "36d3d54e77cf"

    record_lan_address_detection(
        machine,
        LanAddressDetection(lan_address="192.0.2.70", unavailable_reason=None, hostname="cp-1"),
        REPORTED_AT,
    )
    assert machine.hostname == "cp-1"


async def test_the_detection_without_a_default_route_names_the_way_out(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    machine_addresses_file.write(None, ["172.17.0.1"])

    detection = await detect_lan_address()

    assert detection.lan_address is None
    assert detection.unavailable_reason is not None
    assert "no default route" in detection.unavailable_reason
    assert "NODE_CONNECT_ADDRESS" in detection.unavailable_reason
    assert "sudo onprem-ai-ctl config apply" in detection.unavailable_reason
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
