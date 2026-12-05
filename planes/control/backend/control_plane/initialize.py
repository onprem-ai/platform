"""The one-shot init step: bring the database schema to head, verify it, make the root
certificate, exit.

It runs as its own container before any control-plane backend instance starts,
from the same image, so the migrations it applies are the ones the backend was
built with. The compose file starts the backend only after it exited cleanly:
a failed migration stops the start, and during an update the previous backend
keeps serving.

Three guarantees beyond ``alembic upgrade head``:

- **One migrator at a time.** A PostgreSQL advisory lock, held for the whole
  run on the connection the migrations use, serializes two init steps started
  at once. The second waits, then finds the database already at head.
- **Never downward.** A database whose revision this build does not know was
  migrated by a newer release. This step refuses with both versions and the
  next step, and changes nothing.
- **What happened, logged.** The revisions it is about to apply and the one it
  ends at, so the init container's log says what a start actually did.

Then **the root certificate** (docs/architecture/certificate-management.md), made when no
active one exists, its key encrypted under the configuration encryption key.
Control-plane backend instances only read it, so two instances starting at once never
race to make one.

Then **the API gateway's database role** (``control_plane.api_gateway_database_role``):
on PostgreSQL, the role is created when missing, its password set from the secret file
the orchestrator provides, and its privileges made exactly the columns the gateway
reads, on every run, after the migrations, so a release whose gateway reads more gets
the grant at its update.

It creates no secret. Secrets are files the orchestrator provides at
`/run/secrets/<name>` -- Docker Compose `secrets:` -- and the control plane only
ever reads them (`control_plane.config.verify_required_secrets`). A process that
generated its own would give every backend instance a different session key and
would silently re-key the stored license key on any machine that lost its volume.
"""

import asyncio
import logging
from pathlib import Path

import sqlalchemy as sa
from alembic import command
from alembic.config import Config
from alembic.runtime.migration import MigrationContext
from alembic.script import ScriptDirectory
from sqlalchemy.ext.asyncio import (
    AsyncConnection,
    AsyncEngine,
    AsyncSession,
    async_sessionmaker,
)

from control_plane.api_gateway_database_role import (
    API_GATEWAY_DATABASE_ROLE,
    api_gateway_database_password,
    apply_api_gateway_database_role,
)
from control_plane.certificate_authority import ensure_root
from control_plane.database import engine
from control_plane.schema_verification import verify_database_schema

logger = logging.getLogger("control_plane.initialize")

#: The advisory lock key every init step takes: a fixed 64-bit number for this one
#: purpose (the ASCII bytes of "onprem-ai"), so no other lock in the database shares it.
MIGRATION_ADVISORY_LOCK_KEY = 0x6F6E7072656D6169

#: The application name of the database connection that runs the migrations. The
#: control plane's update job ends the sessions with this name when its time limit
#: ends the update's migrations (UpdateMigrationApplicationName in
#: planes/control/ctl/internal/controlplane/database_dump.go): removing the init
#: container does not end a statement inside the database. The Go constant must stay
#: the same text. The name stays on this connection for the rest of the init step
#: (the connection pool may hand it to a later step of the same process), and the
#: update job ends sessions
#: by it only when its time limit ends the migrations; no other connection of the
#: stack carries this name.
MIGRATION_APPLICATION_NAME = "onprem-ai-update-migration"

ALEMBIC_INI = Path(__file__).resolve().parents[1] / "alembic.ini"

#: The advisory lock key the API gateway role's transaction takes, so two init steps
#: started at once never both create the role (the ASCII bytes of "apigwrol").
API_GATEWAY_ROLE_ADVISORY_LOCK_KEY = 0x6170696777726F6C

def alembic_config() -> Config:
    config = Config(str(ALEMBIC_INI))
    config.set_main_option("script_location", str(ALEMBIC_INI.parent / "migrations"))
    # This process configures its own logging (main); the migration environment
    # leaves it alone instead of loading alembic.ini's over it mid-run.
    config.attributes["logging_configured"] = True
    return config


def database_newer_message(database_revision: str, build_head: str | None) -> str:
    return (
        "The control plane cannot start: its database was updated by a newer "
        "version of the control plane than this one.\n\n"
        f"The database is at schema revision {database_revision}, which this "
        f"version does not know; this version's newest revision is {build_head}. "
        "Nothing was changed: an older version never takes the database back.\n\n"
        "Start the newer control plane version this database belongs to. If you "
        "went back to this version on purpose, restore the database from the backup "
        "taken before the update, then start this version again."
    )


def current_revision(connection: sa.Connection) -> str | None:
    return MigrationContext.configure(connection).get_current_revision()


def refuse_database_newer_than_build(
    connection: sa.Connection, script: ScriptDirectory
) -> None:
    """Exit with the operator message when the database's revision is not in this build."""
    database_revision = current_revision(connection)
    if database_revision is None:
        return
    known_revisions = {revision.revision for revision in script.walk_revisions()}
    if database_revision not in known_revisions:
        raise SystemExit(database_newer_message(database_revision, script.get_current_head()))


def pending_revisions(connection: sa.Connection, script: ScriptDirectory) -> list[str]:
    """The revisions `upgrade head` applies, oldest first.

    Every revision the head depends on that the database's revision does not: walking
    down from the head alone would leave out a sibling branch that a merge revision
    joins (two revisions after the same parent, both revised by the next one), which
    `upgrade head` applies all the same.
    """
    database_revision = current_revision(connection)
    head = script.get_current_head()
    if head is None or database_revision == head:
        return []
    applied = (
        set()
        if database_revision is None
        else {revision.revision for revision in script.iterate_revisions(database_revision, "base")}
    )
    needed = {revision.revision for revision in script.iterate_revisions(head, "base")}
    return [
        revision.revision
        for revision in reversed(list(script.walk_revisions()))
        if revision.revision in needed and revision.revision not in applied
    ]


def migrate(connection: sa.Connection, config: Config) -> None:
    """Refuse a newer database, log the plan, upgrade, log the result."""
    script = ScriptDirectory.from_config(config)
    refuse_database_newer_than_build(connection, script)
    before = current_revision(connection)
    pending = pending_revisions(connection, script)
    if not pending:
        logger.info("The database schema is already at revision %s; nothing to apply.", before)
        return
    logger.info(
        "Applying %d schema revision(s) to %s: %s",
        len(pending),
        f"revision {before}" if before else "an empty database",
        ", ".join(pending),
    )
    config.attributes["connection"] = connection
    command.upgrade(config, "head")
    connection.commit()
    logger.info("The database schema is now at revision %s.", current_revision(connection))


def migrate_under_lock(connection: sa.Connection, config: Config) -> None:
    """`migrate` inside the advisory lock (PostgreSQL; other engines have no second migrator)."""
    if connection.dialect.name != "postgresql":
        migrate(connection, config)
        return
    logger.info("Waiting for the database migration lock.")
    connection.execute(
        sa.text("SELECT pg_advisory_lock(:key)"), {"key": MIGRATION_ADVISORY_LOCK_KEY}
    )
    connection.commit()
    try:
        migrate(connection, config)
    finally:
        # A failed migration leaves an aborted transaction; roll it back so the
        # unlock can run. Closing the connection would release the lock too, but
        # the explicit unlock keeps the lock's lifetime visible here.
        connection.rollback()
        connection.execute(
            sa.text("SELECT pg_advisory_unlock(:key)"), {"key": MIGRATION_ADVISORY_LOCK_KEY}
        )
        connection.commit()


async def prepare_certificates(database_sessions: async_sessionmaker[AsyncSession]) -> None:
    """The root certificate when none exists."""
    root = await ensure_root(database_sessions)
    logger.info("The control plane's root certificate is %s.", root.sha256_fingerprint)


async def prepare_api_gateway_database_role(database_engine: AsyncEngine) -> None:
    """The API gateway's read-only role with its grants, in one transaction under an
    advisory lock. PostgreSQL only: SQLite has no roles."""
    if database_engine.dialect.name != "postgresql":
        return
    password = await asyncio.to_thread(api_gateway_database_password)
    async with database_engine.begin() as connection:
        await connection.execute(
            sa.text("SELECT pg_advisory_xact_lock(:key)"),
            {"key": API_GATEWAY_ROLE_ADVISORY_LOCK_KEY},
        )
        await apply_api_gateway_database_role(connection, password)
    logger.info(
        "The API gateway's database role %s can read exactly the columns it reads.",
        API_GATEWAY_DATABASE_ROLE,
    )


async def name_migration_session(connection: AsyncConnection) -> None:
    """Give the connection that runs the migrations its application name (PostgreSQL).

    The setting is session-wide, and committed at once so no rollback takes it back."""
    await connection.execute(
        sa.text("SELECT set_config('application_name', :name, false)"),
        {"name": MIGRATION_APPLICATION_NAME},
    )
    await connection.commit()


async def run(database_engine: AsyncEngine) -> None:
    config = alembic_config()
    async with database_engine.connect() as connection:
        if database_engine.dialect.name == "postgresql":
            await name_migration_session(connection)
        await connection.run_sync(migrate_under_lock, config)
    # A migration edited in place after a database applied it leaves the
    # revision numbers lined up with the columns wrong; refuse that state here
    # instead of letting the backend fail on it at its first query.
    await verify_database_schema(database_engine)
    await prepare_api_gateway_database_role(database_engine)
    await prepare_certificates(async_sessionmaker(database_engine, expire_on_commit=False))


def main() -> None:
    logging.basicConfig(level=logging.WARNING, format="%(levelname)s [%(name)s] %(message)s")
    # This step's own lines and alembic's one line per applied revision; the
    # database driver's chatter stays at WARNING.
    for name in ("control_plane.initialize", "alembic"):
        logging.getLogger(name).setLevel(logging.INFO)
    asyncio.run(run(engine))


if __name__ == "__main__":
    main()
