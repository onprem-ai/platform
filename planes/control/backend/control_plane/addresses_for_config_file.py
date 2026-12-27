"""The addresses the database holds for this machine, for its config file.

``python -m control_plane.addresses_for_config_file``

A machine's addresses are settings of its config file
(/etc/onprem-ai/control-plane/config.env). A release that kept them in the database leaves
them there, so each machine's own update takes them over once: onprem-ai-ctl runs this
module in the new release's container before the migrations, and writes the answer into
the config file
(planes/control/ctl/internal/controlplane/addresses_from_update.go).

The database is still the previous release's, so the rows are read with the columns they
have, never through this release's models.

It prints one line of JSON (``StoredAddresses``) and changes nothing. A machine that has
reported its own ports (``control_plane_nodes.api_https_port``) already started with its
config file's addresses: there is nothing to take over. That fact goes back with the
database when an update is taken back, so the next update takes the addresses again.
"""

import asyncio
import sys
from typing import Any

import sqlalchemy as sa
from pydantic import BaseModel, ConfigDict
from sqlalchemy import ColumnElement
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.config import settings
from control_plane.models import ControlPlaneNodeRow, ControlPlaneSettingsRow


class StoredAddresses(BaseModel):
    """What onprem-ai-ctl reads."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: Nothing is to be taken over; the addresses are None.
    addresses_come_from_config_file: bool
    #: The address inference nodes dial this machine by, when an operator set it.
    control_plane_address: str | None = None
    #: The API's URLs, when an operator set them; one for every machine.
    api_gateway_public_base_url: str | None = None
    api_gateway_lan_base_url: str | None = None


async def stored_addresses(
    database_sessions: async_sessionmaker[AsyncSession],
) -> StoredAddresses:
    async with database_sessions() as database_session:
        connection = await database_session.connection()

        async def row(table: str, key: ColumnElement[bool]) -> dict[str, Any]:
            names = await connection.run_sync(
                lambda opened: [column["name"] for column in sa.inspect(opened).get_columns(table)]
            )
            found = await database_session.execute(
                sa.select(*(sa.column(name) for name in names)).where(key)
            )
            return dict(zip(names, found.tuples().first() or (), strict=False))

        machine = await row(
            ControlPlaneNodeRow.__tablename__,
            ControlPlaneNodeRow.control_plane_node_id == settings.control_plane_node_id,
        )
        if not machine or machine.get("api_https_port") is not None:
            # A machine that never registered has nothing stored: its config file holds
            # what its install was given.
            return StoredAddresses(addresses_come_from_config_file=True)
        installation = await row(
            ControlPlaneSettingsRow.__tablename__, ControlPlaneSettingsRow.singleton_key == 1
        )

    def set_by_hand(values: dict[str, Any], name: str) -> str | None:
        return values.get(name) if values.get(f"{name}_mode") == "manual" else None

    return StoredAddresses(
        addresses_come_from_config_file=False,
        # Before revision 0101 the installation held the address, for its one machine.
        control_plane_address=set_by_hand(installation | machine, "control_plane_address"),
        api_gateway_public_base_url=installation.get("api_gateway_public_base_url"),
        api_gateway_lan_base_url=set_by_hand(installation, "api_gateway_lan_base_url"),
    )


async def _main() -> int:
    from control_plane.database import engine, session_factory

    try:
        answer = await stored_addresses(session_factory)
    finally:
        await engine.dispose()
    sys.stdout.write(answer.model_dump_json() + "\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(asyncio.run(_main()))
