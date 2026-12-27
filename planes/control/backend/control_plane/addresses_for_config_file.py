"""The addresses the database holds for this machine, for its config file.

``python -m control_plane.addresses_for_config_file``

A machine's addresses are settings of its config file
(/etc/onprem-ai/control-plane/config.env). A release that kept them in the database leaves
them there, so each machine's own update takes them over once: onprem-ai-ctl runs this
module in the new release's container after the migrations, before the switch, and writes
the answer into the config file
(planes/control/ctl/internal/controlplane/addresses_from_update.go).

It prints one line of JSON (``StoredAddresses``) and changes nothing. A machine that has
reported its own ports (``control_plane_nodes.api_https_port``) already started with its
config file's addresses: there is nothing to take over. That fact goes back with the
database when an update is taken back, so the next update takes the addresses again.
"""

import asyncio
import sys

from pydantic import BaseModel, ConfigDict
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
        machine = await database_session.get(
            ControlPlaneNodeRow, settings.control_plane_node_id
        )
        if machine is None or machine.api_https_port is not None:
            # A machine that never registered has nothing stored: its config file holds
            # what its install was given.
            return StoredAddresses(addresses_come_from_config_file=True)
        installation = await database_session.get(ControlPlaneSettingsRow, 1)
        return StoredAddresses(
            addresses_come_from_config_file=False,
            control_plane_address=(
                machine.control_plane_address
                if machine.control_plane_address_mode == "manual"
                else None
            ),
            api_gateway_public_base_url=(
                installation.api_gateway_public_base_url if installation is not None else None
            ),
            api_gateway_lan_base_url=(
                installation.api_gateway_lan_base_url
                if installation is not None
                and installation.api_gateway_lan_base_url_mode == "manual"
                else None
            ),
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
