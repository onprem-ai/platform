"""Whether the port inference nodes connected on before a change can be closed.

``python -m control_plane.previous_node_connect_port <port>``

After a change of the port inference nodes use, the machine keeps the previous one open
until every inference node has moved (docs/architecture/control-plane-address.md). Which
nodes have moved is the control plane's to know, and which ports the machine publishes is
onprem-ai-ctl's: its keeper runs this module in the control-plane backend container and
closes the port when the answer says so
(planes/control/ctl/internal/controlplane/node_port.go). ``onprem-ai-ctl status`` and
``doctor`` read the inference nodes that have not moved from the same answer.

It prints one line of JSON (``PreviousNodeConnectPort``) and changes nothing.
"""

import asyncio
import sys
from datetime import datetime, timedelta

from pydantic import BaseModel, ConfigDict
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.config import settings
from control_plane.control_plane_address import this_machine_address_in_effect
from control_plane.control_plane_address_change import (
    ControlPlaneAddressChange,
    read_address_change,
)
from control_plane.models import ControlPlaneEndpointRow
from control_plane.stored_moments import as_utc

#: How long the port stays open after its last address was retired: a node whose
#: connections still run through it hears of it at once and moves them at its next check
#: round, which is about every 30 seconds.
OPEN_AFTER_RETIREMENT = timedelta(minutes=2)


class PreviousNodeConnectPort(BaseModel):
    """What onprem-ai-ctl reads."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    port: int
    #: The port is still announced to the inference nodes. With no address_change, the new
    #: port is not announced yet: it is within 10 seconds of the control plane's start.
    announced: bool
    #: No inference node needs the port: nothing announces it any more, and the nodes that
    #: used it had the time to move their connections.
    can_be_closed: bool
    #: The change in progress, with the inference nodes it waits for; None once the port
    #: is no longer announced.
    address_change: ControlPlaneAddressChange | None


async def previous_node_connect_port(
    database_sessions: async_sessionmaker[AsyncSession], port: int
) -> PreviousNodeConnectPort:
    async with database_sessions() as database_session:
        rows = (
            await database_session.scalars(
                select(ControlPlaneEndpointRow).where(
                    ControlPlaneEndpointRow.control_plane_node_id
                    == settings.control_plane_node_id,
                    ControlPlaneEndpointRow.management_port == port,
                )
            )
        ).all()
        if any(row.enabled for row in rows):
            in_effect = await this_machine_address_in_effect(database_session)
            return PreviousNodeConnectPort(
                port=port,
                announced=True,
                can_be_closed=False,
                address_change=await read_address_change(database_session, in_effect.address),
            )
        now = as_utc(await database_session.scalar(select(func.now())))
        if now is None:
            raise RuntimeError(
                "the database did not answer its own clock (SELECT now()); whether port "
                f"{port} can be closed is not known"
            )
        return PreviousNodeConnectPort(
            port=port,
            announced=False,
            can_be_closed=all(_retired_long_enough(row, now) for row in rows),
            address_change=None,
        )


def _retired_long_enough(row: ControlPlaneEndpointRow, now: datetime) -> bool:
    retired_at = as_utc(row.updated_at)
    return retired_at is None or now - retired_at >= OPEN_AFTER_RETIREMENT


async def _main(port: int) -> int:
    from control_plane.database import engine, session_factory

    try:
        answer = await previous_node_connect_port(session_factory, port)
    finally:
        await engine.dispose()
    sys.stdout.write(answer.model_dump_json() + "\n")
    return 0


if __name__ == "__main__":
    if len(sys.argv) != 2 or not sys.argv[1].isdecimal():
        sys.stderr.write("usage: python -m control_plane.previous_node_connect_port <port>\n")
        raise SystemExit(2)
    raise SystemExit(asyncio.run(_main(int(sys.argv[1]))))
