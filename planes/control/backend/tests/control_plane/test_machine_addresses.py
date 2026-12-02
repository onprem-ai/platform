"""This machine's addresses, read from the file the machine-address-detector service
writes: a valid file answers its content, and every other file answers a reason an
operator can act on, never a guess.

control_plane/machine_addresses.py.
"""

from pathlib import Path

import pytest

from control_plane.machine_addresses import (
    DEFAULT_MACHINE_ADDRESSES_FILE,
    MachineAddresses,
    MachineAddressesUnavailable,
    machine_addresses_file,
    read_machine_addresses,
)
from tests.control_plane.machine_address_support import MachineAddressesFile


async def test_a_valid_file_answers_the_lan_address_and_every_address(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    machine_addresses_file.write(
        "192.0.2.245", ["192.0.2.245", "172.17.0.1", "___probe___-machine.example.invalid"]
    )

    detected = await read_machine_addresses()

    assert detected == MachineAddresses(
        lan_address="192.0.2.245",
        machine_addresses=["192.0.2.245", "172.17.0.1", "___probe___-machine.example.invalid"],
    )


async def test_a_machine_without_a_lan_address_answers_null_not_a_guess(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    machine_addresses_file.write(None, ["172.17.0.1"])

    detected = await read_machine_addresses()

    assert detected.lan_address is None
    assert detected.machine_addresses == ["172.17.0.1"]


async def test_a_changed_file_is_read_again_at_the_next_use(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    machine_addresses_file.write("192.0.2.245", ["192.0.2.245"])
    first = await read_machine_addresses()
    machine_addresses_file.write("192.0.2.246", ["192.0.2.246"])
    second = await read_machine_addresses()

    assert (first.lan_address, second.lan_address) == ("192.0.2.245", "192.0.2.246")


async def test_a_missing_file_names_the_detector_service_and_how_to_check_it(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    machine_addresses_file.remove()

    with pytest.raises(MachineAddressesUnavailable) as unavailable:
        await read_machine_addresses()

    reason = str(unavailable.value)
    assert "machine-address-detector" in reason
    assert str(machine_addresses_file.path) in reason
    assert "docker compose ps" in reason


async def test_an_unreadable_path_answers_the_reason_with_its_detail(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    # A directory where the file belongs: the open fails with the system's reason.
    machine_addresses_file.path.mkdir()

    with pytest.raises(MachineAddressesUnavailable) as unavailable:
        await read_machine_addresses()

    reason = str(unavailable.value)
    assert str(machine_addresses_file.path) in reason
    assert "IsADirectoryError" in reason


async def test_invalid_json_is_refused_with_the_parser_detail(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    machine_addresses_file.write_raw('{"lan_address": "192.0.2.245", ')

    with pytest.raises(MachineAddressesUnavailable) as unavailable:
        await read_machine_addresses()

    reason = str(unavailable.value)
    assert "machine-address-detector" in reason
    assert "JSONDecodeError" in reason
    assert str(machine_addresses_file.path) in reason


@pytest.mark.parametrize(
    "content",
    [
        '["192.0.2.245"]',
        '{"lan_address": "192.0.2.245"}',
        '{"machine_addresses": ["192.0.2.245"]}',
        '{"lan_address": 17, "machine_addresses": []}',
        '{"lan_address": "192.0.2.245", "machine_addresses": "192.0.2.245"}',
        '{"lan_address": null, "machine_addresses": [], "___probe___": true}',
    ],
)
async def test_a_file_of_another_shape_is_refused_with_the_validation_detail(
    machine_addresses_file: MachineAddressesFile, content: str
) -> None:
    machine_addresses_file.write_raw(content)

    with pytest.raises(MachineAddressesUnavailable) as unavailable:
        await read_machine_addresses()

    reason = str(unavailable.value)
    assert "does not hold the machine addresses the machine-address-detector" in reason
    assert "ValidationError" in reason


async def test_an_oversized_file_is_refused_without_parsing_it(
    machine_addresses_file: MachineAddressesFile,
) -> None:
    # Valid JSON, padded past the limit: the size alone refuses it.
    machine_addresses_file.write_raw(
        '{"lan_address": null, "machine_addresses": []}' + " " * (64 * 1024)
    )

    with pytest.raises(MachineAddressesUnavailable) as unavailable:
        await read_machine_addresses()

    reason = str(unavailable.value)
    assert "larger than 65536 bytes" in reason
    assert "machine-address-detector" in reason


def test_the_file_is_the_one_machine_addresses_file_names(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    monkeypatch.setenv("MACHINE_ADDRESSES_FILE", str(tmp_path / "elsewhere.json"))
    assert machine_addresses_file() == tmp_path / "elsewhere.json"
    monkeypatch.delenv("MACHINE_ADDRESSES_FILE")
    assert machine_addresses_file() == Path(DEFAULT_MACHINE_ADDRESSES_FILE)
