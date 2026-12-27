"""What the database still holds of a machine's addresses, for the update that moves them
into its config file: control_plane/addresses_for_config_file.py.

onprem-ai-ctl reads the one JSON line it prints
(planes/control/ctl/internal/controlplane/addresses_from_update.go)."""

from collections.abc import AsyncIterator
from pathlib import Path

import pytest
import sqlalchemy as sa

from control_plane.addresses_for_config_file import StoredAddresses, stored_addresses
from control_plane.models import ControlPlaneSettingsRow
from tests.control_plane.machine_address_support import this_machine_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


@pytest.fixture
async def sessions(tmp_path: Path) -> AsyncIterator:
    engine, session_factory = await create_sqlite_sessions(tmp_path / "addresses.sqlite")
    yield session_factory
    await engine.dispose()


async def _store(
    session_factory,
    *,
    mode: str = "automatic",
    address: str | None = None,
    api_https_port: int | None = None,
    installation: dict[str, str | None] | None = None,
) -> None:
    async with session_factory() as database_session:
        machine = this_machine_row()
        machine.control_plane_address_mode = mode
        machine.control_plane_address = address
        machine.api_https_port = api_https_port
        database_session.add(machine)
        if installation is not None:
            database_session.add(
                ControlPlaneSettingsRow(singleton_key=1, timezone="UTC", **installation)
            )
        await database_session.commit()


async def test_every_address_an_administrator_set_is_answered(sessions) -> None:
    await _store(
        sessions,
        mode="manual",
        address="198.51.100.7",
        installation={
            "api_gateway_public_base_url": "https://ai.example.test:8443/gateway",
            "api_gateway_lan_base_url": "https://192.0.2.40",
            "api_gateway_lan_base_url_mode": "manual",
        },
    )

    assert await stored_addresses(sessions) == StoredAddresses(
        addresses_come_from_config_file=False,
        control_plane_address="198.51.100.7",
        api_gateway_public_base_url="https://ai.example.test:8443/gateway",
        api_gateway_lan_base_url="https://192.0.2.40",
    )


async def test_a_detected_address_is_nobodys_setting(sessions) -> None:
    """What the machine detects needs no setting: it is detected again."""
    await _store(
        sessions,
        installation={
            "api_gateway_lan_base_url_mode": "automatic",
        },
    )

    assert await stored_addresses(sessions) == StoredAddresses(
        addresses_come_from_config_file=False
    )


async def test_a_machine_that_reported_its_ports_has_its_addresses_in_the_file(
    sessions,
) -> None:
    """An address the administrator took out of the config file must not come back with
    the next update."""
    await _store(
        sessions,
        mode="manual",
        address="198.51.100.7",
        api_https_port=443,
        installation={
            "api_gateway_public_base_url": "https://ai.example.test",
            "api_gateway_lan_base_url_mode": "automatic",
        },
    )

    assert await stored_addresses(sessions) == StoredAddresses(
        addresses_come_from_config_file=True
    )


async def test_a_machine_that_never_registered_has_nothing_to_move(sessions) -> None:
    assert await stored_addresses(sessions) == StoredAddresses(
        addresses_come_from_config_file=True
    )


async def test_a_database_of_an_earlier_release_is_read_as_it_is(sessions) -> None:
    """The update reads the addresses before its migrations: the newest columns do not
    exist yet, and before revision 0101 the installation held the address."""
    await _store(sessions, installation={"api_gateway_public_base_url": "https://ai.example.test"})
    async with sessions() as database_session:
        for statement in (
            "ALTER TABLE control_plane_nodes DROP COLUMN api_https_port",
            "ALTER TABLE control_plane_nodes RENAME COLUMN control_plane_address TO ___probe___a",
            "ALTER TABLE control_plane_nodes RENAME COLUMN control_plane_address_mode TO ___probe___b",
            "ALTER TABLE control_plane_settings ADD COLUMN control_plane_address TEXT",
            "ALTER TABLE control_plane_settings ADD COLUMN control_plane_address_mode TEXT",
            "UPDATE control_plane_settings SET control_plane_address = '198.51.100.7', "
            "control_plane_address_mode = 'manual'",
        ):
            await database_session.execute(sa.text(statement))
        await database_session.commit()

    assert await stored_addresses(sessions) == StoredAddresses(
        addresses_come_from_config_file=False,
        control_plane_address="198.51.100.7",
        api_gateway_public_base_url="https://ai.example.test",
    )
