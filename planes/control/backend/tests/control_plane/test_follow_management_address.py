"""A control-plane backend instance keeps this machine's endpoint row on the address in
effect while it runs.

In 'automatic' mode the address is this machine's LAN address, which the
machine-address-detector service re-detects on its own. At every heartbeat the registry
reads it again and reports it into the machine's row; a moved address moves the endpoint
row and announces the new desired state once, an unchanged one does nothing.

The heartbeat interval is set to zero, so each heartbeat runs at once, and the test
stops the registry through its stop event after the number of checks it asserts on: no
test here waits for time to pass.

control_plane/control_plane_instances.py (ControlPlaneInstanceRegistry.follow_management_address).
"""

import asyncio
import uuid
from collections.abc import Callable
from datetime import timedelta
from pathlib import Path

import pytest
from sqlalchemy import select

from control_plane import control_plane_instances
from control_plane.config import settings
from control_plane.control_plane_instances import ControlPlaneInstanceRegistry
from control_plane.models import (
    ControlPlaneEndpointRow,
    ControlPlaneNodeRow,
    ControlPlaneTopologyRow,
)
from tests.control_plane.machine_address_support import MachineAddressesFile, this_machine_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

#: A failure watchdog only: a registry that never stops fails the test after this long
#: instead of hanging it. Nothing waits for it to pass.
WATCHDOG_SECONDS = 30


@pytest.fixture
async def registry(tmp_path: Path, monkeypatch: pytest.MonkeyPatch, machine_addresses_file):
    engine, sessions = await create_sqlite_sessions(tmp_path / "registry.sqlite")
    monkeypatch.setattr(settings, "node_connect_address", None)
    machine_addresses_file.write("192.0.2.50", ["192.0.2.50", "172.17.0.1"])
    monkeypatch.setattr(settings, "cp_backend_instance_heartbeat_seconds", 0)
    registry = ControlPlaneInstanceRegistry(sessions)
    await registry.register_cp_backend_instance()
    yield registry, sessions
    await engine.dispose()


def _stop_after_checks(
    monkeypatch: pytest.MonkeyPatch,
    registry: ControlPlaneInstanceRegistry,
    checks: int,
    machine_addresses_file: MachineAddressesFile,
    files_before_each_check: list[tuple[str | None, list[str]] | None] | None = None,
) -> list[int]:
    """Count the registry's checks of the address in effect and set its stop event at
    the last one, so the loop finishes that check and returns. Before each check the
    file may be rewritten, the way the detector does between two heartbeats."""
    counted: list[int] = []
    detect = control_plane_instances.detect_lan_address

    async def counting():
        index = len(counted)
        counted.append(index)
        if files_before_each_check is not None and files_before_each_check[index] is not None:
            lan_address, machine_addresses = files_before_each_check[index]
            machine_addresses_file.write(lan_address, machine_addresses)
        if len(counted) == checks:
            registry._stop_requested.set()
        return await detect()

    monkeypatch.setattr(control_plane_instances, "detect_lan_address", counting)
    return counted


async def _endpoints(sessions) -> dict[str, bool]:
    async with sessions() as database_session:
        rows = await database_session.scalars(select(ControlPlaneEndpointRow))
        return {row.management_address: row.enabled for row in rows}


async def _topology_revision(sessions) -> int:
    async with sessions() as database_session:
        topology = await database_session.get(ControlPlaneTopologyRow, 1)
        assert topology is not None
        return topology.topology_revision


async def test_registration_records_this_machines_lan_address(registry) -> None:
    _registry, sessions = registry
    assert await _endpoints(sessions) == {"192.0.2.50": True}
    async with sessions() as database_session:
        machine = await database_session.get(ControlPlaneNodeRow, settings.control_plane_node_id)
        assert machine is not None
        assert machine.control_plane_address_mode == "automatic"
        assert machine.lan_address_detected == "192.0.2.50"
        assert machine.lan_address_detection_unavailable_reason is None
        assert machine.lan_address_reported_at is not None


async def test_every_start_reports_the_addresses_the_config_file_gives_now(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, machine_addresses_file
) -> None:
    """The config file is the one home of a machine's addresses: each start writes what
    it gives into the machine's row, an address taken out of it included, so another
    machine shows the current ones."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "config-file.sqlite")
    machine_addresses_file.write("192.0.2.50", ["192.0.2.50", "10.9.0.4", "cp-1"])

    async def start(**addresses: str | int | None) -> dict[str, object]:
        """One start of the control plane: a new process on the same machine."""
        for name, value in addresses.items():
            monkeypatch.setattr(settings, name, value)
        monkeypatch.setattr(settings, "cp_backend_instance_id", uuid.uuid4())
        await ControlPlaneInstanceRegistry(sessions).register_cp_backend_instance()
        async with sessions() as database_session:
            machine = await database_session.get(
                ControlPlaneNodeRow, settings.control_plane_node_id
            )
            assert machine is not None
            return {
                column: getattr(machine, column)
                for column in (
                    "control_plane_address_mode",
                    "control_plane_address",
                    "api_address",
                    "api_https_port",
                    "node_connect_https_port",
                    "admin_address",
                    "admin_https_port",
                    "other_lan_addresses_detected",
                )
            }

    try:
        assert await start(
            node_connect_address="198.51.100.60",
            api_address="ai.example.test",
            api_https_port=8443,
            node_connect_https_port=8444,
            admin_address="admin.example.test",
            admin_https_port=9443,
        ) == {
            "control_plane_address_mode": "manual",
            "control_plane_address": "198.51.100.60",
            "api_address": "ai.example.test",
            "api_https_port": 8443,
            "node_connect_https_port": 8444,
            "admin_address": "admin.example.test",
            "admin_https_port": 9443,
            # The hostname in the detector's list is no LAN address.
            "other_lan_addresses_detected": ["10.9.0.4"],
        }
        assert await _endpoints(sessions) == {"198.51.100.60": True}

        assert await start(
            node_connect_address=None,
            api_address=None,
            api_https_port=443,
            node_connect_https_port=None,
            admin_address=None,
            admin_https_port=3443,
        ) == {
            "control_plane_address_mode": "automatic",
            "control_plane_address": None,
            "api_address": None,
            "api_https_port": 443,
            # The port inference nodes dial: the API port without one of their own.
            "node_connect_https_port": 443,
            "admin_address": None,
            "admin_https_port": 3443,
            "other_lan_addresses_detected": ["10.9.0.4"],
        }
        # A start only adds: the heartbeats retire the address that is gone once every
        # inference node reaches the new one.
        assert await _endpoints(sessions) == {"198.51.100.60": True, "192.0.2.50": True}
    finally:
        await engine.dispose()


async def test_a_moved_lan_address_moves_the_endpoint_row_and_announces_it_once(
    registry, monkeypatch: pytest.MonkeyPatch, machine_addresses_file
) -> None:
    """The first heartbeat sees the new address and moves the row; the second sees it
    unchanged and announces nothing more."""
    registry_under_test, sessions = registry
    revision_before = await _topology_revision(sessions)
    announcements: list[str] = []

    async def announce() -> None:
        announcements.append("moved")

    counted = _stop_after_checks(
        monkeypatch,
        registry_under_test,
        2,
        machine_addresses_file,
        [("192.0.2.51", ["192.0.2.51", "172.17.0.1"]), None],
    )
    await asyncio.wait_for(
        registry_under_test.follow_management_address(announce), WATCHDOG_SECONDS
    )

    assert len(counted) == 2
    assert announcements == ["moved"]
    # No inference node is connected, so none has to confirm it reaches the new
    # address: the same heartbeat adds its row (one revision) and retires the previous
    # one (the next).
    assert await _endpoints(sessions) == {"192.0.2.50": False, "192.0.2.51": True}
    assert await _topology_revision(sessions) == revision_before + 2


async def test_an_unchanged_lan_address_announces_nothing(
    registry, monkeypatch: pytest.MonkeyPatch, machine_addresses_file
) -> None:
    registry_under_test, sessions = registry
    revision_before = await _topology_revision(sessions)
    announcements: list[str] = []

    async def announce() -> None:
        announcements.append("moved")

    counted = _stop_after_checks(monkeypatch, registry_under_test, 2, machine_addresses_file)
    await asyncio.wait_for(
        registry_under_test.follow_management_address(announce), WATCHDOG_SECONDS
    )

    assert len(counted) == 2
    assert announcements == []
    assert await _endpoints(sessions) == {"192.0.2.50": True}
    assert await _topology_revision(sessions) == revision_before


async def test_the_plain_http_port_is_reported_at_a_heartbeat_and_moves_nothing(
    registry, monkeypatch: pytest.MonkeyPatch, machine_addresses_file
) -> None:
    """The port is opened and closed while the control plane runs: no start reports it,
    and no inference node hears of it."""
    registry_under_test, sessions = registry
    revision_before = await _topology_revision(sessions)
    announcements: list[str] = []

    async def announce() -> None:
        announcements.append("moved")

    async def reported_after(write_file: Callable[[], None]) -> int | None:
        write_file()
        registry_under_test._stop_requested.clear()
        _stop_after_checks(monkeypatch, registry_under_test, 1, machine_addresses_file)
        await asyncio.wait_for(
            registry_under_test.follow_management_address(announce), WATCHDOG_SECONDS
        )
        async with sessions() as database_session:
            machine = await database_session.get(
                ControlPlaneNodeRow, settings.control_plane_node_id
            )
            assert machine is not None
            return machine.api_http_port

    lan = ("192.0.2.50", ["192.0.2.50"])
    assert await reported_after(lambda: machine_addresses_file.write(*lan, api_http_port=8080)) == 8080
    # Nothing is known while the file is missing: the port of before stays.
    assert await reported_after(machine_addresses_file.remove) == 8080
    assert await reported_after(lambda: machine_addresses_file.write(*lan)) is None
    assert announcements == []
    assert await _topology_revision(sessions) == revision_before


async def test_a_missing_file_keeps_the_last_endpoint_row_and_announces_nothing(
    registry, monkeypatch: pytest.MonkeyPatch, machine_addresses_file
) -> None:
    """With no address in effect there is nothing to move to: nodes keep dialing the
    address they know rather than losing it while the detector restarts."""
    registry_under_test, sessions = registry
    machine_addresses_file.remove()
    announcements: list[str] = []

    async def announce() -> None:
        announcements.append("moved")

    _stop_after_checks(monkeypatch, registry_under_test, 1, machine_addresses_file)
    await asyncio.wait_for(
        registry_under_test.follow_management_address(announce), WATCHDOG_SECONDS
    )

    assert announcements == []
    assert await _endpoints(sessions) == {"192.0.2.50": True}
    # The machine reports why it has no address now, for the Configuration page.
    async with sessions() as database_session:
        machine = await database_session.get(ControlPlaneNodeRow, settings.control_plane_node_id)
        assert machine is not None
        assert machine.lan_address_detected is None
        assert "machine-address-detector" in (
            machine.lan_address_detection_unavailable_reason or ""
        )


async def test_a_failed_announcement_stays_due_until_it_succeeds_and_reports_once(
    registry, monkeypatch: pytest.MonkeyPatch, machine_addresses_file
) -> None:
    """A moved address always reaches the nodes: an announcement that fails is tried
    again at every heartbeat, though the endpoint row moved only once. The streak of
    failures writes one error report, not one per heartbeat."""
    registry_under_test, sessions = registry
    attempts: list[str] = []

    async def announce() -> None:
        attempts.append("attempt")
        if len(attempts) < 3:
            raise RuntimeError("___probe___ the notification bus did not answer")

    reports: list[dict] = []

    async def recording_report(**report) -> str:
        reports.append(report)
        return "___probe___-report"

    monkeypatch.setattr(
        "control_plane.error_reports.seed.record_error_report", recording_report
    )
    counted = _stop_after_checks(
        monkeypatch,
        registry_under_test,
        4,
        machine_addresses_file,
        [("192.0.2.52", ["192.0.2.52"]), None, None, None],
    )
    revision_before = await _topology_revision(sessions)
    await asyncio.wait_for(
        registry_under_test.follow_management_address(announce), WATCHDOG_SECONDS
    )

    assert len(counted) == 4
    # Failed, failed, succeeded; the fourth heartbeat has nothing left to announce.
    assert attempts == ["attempt", "attempt", "attempt"]
    # The row added and the previous one retired at the first heartbeat, nothing after.
    assert await _endpoints(sessions) == {"192.0.2.50": False, "192.0.2.52": True}
    assert await _topology_revision(sessions) == revision_before + 2
    assert len(reports) == 1
    error = reports[0]["error"]
    assert error.code == control_plane_instances.MANAGEMENT_ADDRESS_FOLLOW_FAILED_CODE
    assert "___probe___ the notification bus did not answer" in error.message
    assert "RuntimeError" in error.message
    assert "tries again" in error.message


@pytest.mark.asyncio
async def test_two_machines_on_one_address_are_announced_as_one(registry) -> None:
    """An inference node refuses a topology that names an address twice, and would drop its
    connection for it."""
    instance, sessions = registry
    other = uuid.uuid4()
    async with sessions() as database_session:
        own = (await database_session.scalars(select(ControlPlaneEndpointRow))).one()
        row = this_machine_row(lan_address_detected="192.0.2.50", hostname="cp-b")
        row.control_plane_node_id = other
        database_session.add(row)
        await database_session.flush()
        for port, enabled in ((own.management_port, True), (8444, False), (8444, True)):
            database_session.add(
                ControlPlaneEndpointRow(
                    control_plane_node_id=other,
                    management_address=own.management_address,
                    management_port=port,
                    enabled=enabled,
                    updated_at=own.updated_at,
                )
            )
        await database_session.commit()

    topology = await instance.read_control_plane_topology()

    assert [(e.address, e.management_port, e.enabled) for e in topology.endpoints] == [
        ("192.0.2.50", own.management_port, True),
        ("192.0.2.50", 8444, True),
    ]


@pytest.mark.asyncio
@pytest.mark.parametrize("newer_has_it", [True, False])
async def test_a_shared_address_names_the_machine_that_has_it(registry, newer_has_it: bool) -> None:
    """A connection that names another machine than the one it reaches is refused, so an
    address that a newer machine only claims stays with the one that has it."""
    instance, sessions = registry
    other = uuid.uuid4()
    async with sessions() as database_session:
        own = (await database_session.scalars(select(ControlPlaneEndpointRow))).one()
        this = await database_session.get(ControlPlaneNodeRow, own.control_plane_node_id)
        this.lan_address_detected = "192.0.2.50"
        row = this_machine_row(
            lan_address_detected="192.0.2.50" if newer_has_it else "192.0.2.60", hostname="cp-b"
        )
        row.control_plane_node_id = other
        database_session.add(row)
        await database_session.flush()
        database_session.add(
            ControlPlaneEndpointRow(
                control_plane_node_id=other,
                management_address=own.management_address,
                management_port=own.management_port,
                enabled=True,
                updated_at=own.updated_at + timedelta(minutes=1),
            )
        )
        await database_session.commit()

    topology = await instance.read_control_plane_topology()

    expected = other if newer_has_it else own.control_plane_node_id
    assert [e.control_plane_node_id for e in topology.endpoints] == [str(expected)]
