"""Create one join token on this machine, for the control plane installer.

The one-line install of a control plane together with an inference node on the same
machine joins that node without anyone opening the Add Inference Node dialog: the
installer runs this module inside the control-plane backend container, which only root
on the machine can do, and hands the token and the root certificate fingerprint to the
inference node install. It is the same join token creation the dialog uses
(``inference_node_membership.create_join_token``): 15 minutes, single use, only the
digest stored, audited as the control plane acting for the installer.

Prints exactly two lines on standard output, ``join_token=<token>`` and
``ca_sha256=<root fingerprint>``, and nothing else; everything it logs goes to standard
error and never carries the token.

    docker compose exec -T backend python -m control_plane.join_token_local
"""

import asyncio
import logging
import sys
from typing import TextIO

from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.audit import AuditTrigger, SystemActor
from control_plane.inference_node_membership import CreatedJoinToken, create_join_token

logger = logging.getLogger("control_plane.join_token_local")

#: Who asked, in the audit record.
REQUESTED_BY = "control plane installer"


async def create_local_join_token(
    database_sessions: async_sessionmaker[AsyncSession],
) -> CreatedJoinToken:
    async with database_sessions() as database_session:
        created = await create_join_token(
            database_session,
            created_by_user_id=None,
            trigger=AuditTrigger(
                kind="internal", context={"function": "control_plane.join_token_local"}
            ),
            actor=SystemActor(),
            requested_by=REQUESTED_BY,
        )
        await database_session.commit()
    return created


def write_join_token(created: CreatedJoinToken, output: TextIO) -> None:
    output.write(f"join_token={created.join_token.get_secret_value()}\n")
    output.write(f"ca_sha256={created.ca_sha256}\n")
    output.flush()


async def _main() -> int:
    from control_plane.database import engine, session_factory

    try:
        created = await create_local_join_token(session_factory)
    finally:
        await engine.dispose()
    write_join_token(created, sys.stdout)
    logger.info(
        "Created a join token for this machine's inference node; it expires at %s",
        created.expires_at.isoformat(),
    )
    return 0


def main() -> int:
    logging.basicConfig(stream=sys.stderr, level=logging.INFO)
    try:
        return asyncio.run(_main())
    except Exception as error:
        logger.error(
            "No join token was created (%s): %s. The inference node on this machine was "
            "not joined; add it from Servers → Add Inference Node in the control plane.",
            type(error).__name__,
            error,
        )
        return 1


if __name__ == "__main__":
    sys.exit(main())
