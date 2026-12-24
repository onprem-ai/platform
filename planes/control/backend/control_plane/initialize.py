"""The one-shot init step: bring the database schema to head, verify it, make the root
certificate, exit.

It runs as its own container before any control-plane backend instance starts,
from the same image, so the migrations it applies are the ones the backend was
built with. The compose file starts the backend only after it exited cleanly:
a failed migration stops the start, and during an update the previous backend
keeps serving.

Four guarantees beyond ``alembic upgrade head``:

- **One migrator at a time.** A PostgreSQL advisory lock, held for the whole
  run on the connection the migrations use, serializes two init steps started
  at once. The second waits, then finds the database already at head.
- **Never downward.** A database whose revision this build does not know was
  migrated by a newer release. This step refuses with both versions and the
  next step, and changes nothing.
- **It gives way to the control plane that still serves.** All pending revisions run in
  one transaction, which keeps every table lock until it ends. A lock it cannot get
  within a short time ends the attempt: everything is rolled back, and the whole upgrade
  runs again after a pause (``migrate_giving_way``). One transaction, not one per
  revision: a half migrated database is one the previous release refuses to start on.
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
import contextlib
import logging
import random
from collections.abc import AsyncIterator
from pathlib import Path

import sqlalchemy as sa
from alembic import command
from alembic.config import Config
from alembic.runtime.migration import MigrationContext
from alembic.script import ScriptDirectory
from pydantic import BaseModel, ConfigDict
from sqlalchemy.exc import DBAPIError
from sqlalchemy.ext.asyncio import AsyncEngine, AsyncSession, async_sessionmaker

from control_plane.api_gateway_database_role import (
    API_GATEWAY_DATABASE_ROLE,
    api_gateway_database_password,
    apply_api_gateway_database_role,
)
from control_plane.certificate_authority import ensure_root
from control_plane.database import engine
from control_plane.database_schema_errors import sqlstate_of
from control_plane.schema_verification import verify_database_schema

logger = logging.getLogger("control_plane.initialize")

#: The advisory lock key every init step takes: a fixed 64-bit number for this one
#: purpose (the ASCII bytes of "onprem-ai"), so no other lock in the database shares it.
MIGRATION_ADVISORY_LOCK_KEY = 0x6F6E7072656D6169

ALEMBIC_INI = Path(__file__).resolve().parents[1] / "alembic.ini"

#: The advisory lock key the API gateway role's transaction takes, so two init steps
#: started at once never both create the role (the ASCII bytes of "apigwrol").
API_GATEWAY_ROLE_ADVISORY_LOCK_KEY = 0x6170696777726F6C

#: How long each attempt at the upgrade waits for one table lock, in milliseconds; the
#: number of entries is the number of attempts. Every query on a table queues behind a
#: migration that waits for it, so the wait is short. Most attempts stay under
#: PostgreSQL's deadlock_timeout (1 s): in a deadlock the migration then gives up before
#: PostgreSQL ends one side, which could be a person's request. The last ones are over
#: it, because PostgreSQL makes an autovacuum give way only after deadlock_timeout.
MIGRATION_LOCK_TIMEOUTS_MILLISECONDS = (500,) * 15 + (2000,) * 5

#: The longest pause between two attempts, before the random part.
MIGRATION_RETRY_PAUSE_LIMIT_SECONDS = 10.0

#: lock_not_available (the lock timeout) and deadlock_detected: the transaction was
#: rolled back because of what else runs, so it can run again. Nothing else is retried.
LOCK_CONTENTION_SQLSTATES = frozenset({"55P03", "40P01"})

#: How often the sessions in the way are read while an attempt runs. PostgreSQL's own
#: log names them only for waits longer than deadlock_timeout.
BLOCKER_POLL_SECONDS = 0.1

#: How much of a blocking session's last statement the log shows.
BLOCKER_STATEMENT_LIMIT = 200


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


def migrate(
    connection: sa.Connection, config: Config, lock_timeout_milliseconds: int | None = None
) -> None:
    """Refuse a newer database, log the plan, upgrade, log the result.

    With ``lock_timeout_milliseconds`` (PostgreSQL), a table lock the upgrade cannot get
    in that time ends it."""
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
    if lock_timeout_milliseconds is not None:
        # For this transaction only: the reads above opened the one the upgrade runs in.
        connection.execute(
            sa.text("SELECT set_config('lock_timeout', :lock_timeout, true)"),
            {"lock_timeout": f"{lock_timeout_milliseconds}ms"},
        )
    config.attributes["connection"] = connection
    command.upgrade(config, "head")
    connection.commit()
    logger.info("The database schema is now at revision %s.", current_revision(connection))


def migrate_under_lock(
    connection: sa.Connection, config: Config, lock_timeout_milliseconds: int | None = None
) -> None:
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
        migrate(connection, config, lock_timeout_milliseconds)
    finally:
        # A failed migration leaves an aborted transaction; roll it back so the
        # unlock can run. Closing the connection would release the lock too, but
        # the explicit unlock keeps the lock's lifetime visible here.
        connection.rollback()
        connection.execute(
            sa.text("SELECT pg_advisory_unlock(:key)"), {"key": MIGRATION_ADVISORY_LOCK_KEY}
        )
        connection.commit()


def is_lock_contention(error: DBAPIError) -> bool:
    return sqlstate_of(error.orig) in LOCK_CONTENTION_SQLSTATES


def retry_pause_seconds(attempt: int) -> float:
    """The pause after a failed attempt (the first is 1): 1, 2, 4, 8, then 10 seconds,
    each up to half shorter or longer, so it does not keep step with periodic work."""
    pause = min(2.0 ** (attempt - 1), MIGRATION_RETRY_PAUSE_LIMIT_SECONDS)
    return pause * random.uniform(0.5, 1.5)


class Blockers:
    """The sessions last seen in the way of the migration, one line; None when none was."""

    def __init__(self) -> None:
        self.seen: str | None = None

    def __str__(self) -> str:
        return self.seen or "a database session that was gone before it could be read"


async def _watch_blockers(
    database_engine: AsyncEngine, migrating_process_id: int, blockers: Blockers
) -> None:
    statement = sa.text(
        "SELECT pid, state, "
        "extract(epoch FROM clock_timestamp() - xact_start)::float AS open_seconds, "
        # Another init step's statement that sets a role's password never reaches a log.
        "CASE WHEN query ~* '^\\s*(alter|create)\\s+(role|user)' THEN '(sets up a role)' "
        "ELSE left(query, :statement_limit) END AS statement "
        "FROM pg_stat_activity WHERE pid = ANY(pg_blocking_pids(:process_id)) ORDER BY xact_start"
    )
    parameters = {
        "process_id": migrating_process_id,
        "statement_limit": BLOCKER_STATEMENT_LIMIT,
    }
    async with database_engine.connect() as connection:
        # Each read is its own transaction: pg_stat_activity is a snapshot per transaction.
        connection = await connection.execution_options(isolation_level="AUTOCOMMIT")
        while True:
            sessions = [
                f"database process {process_id} ({state}, transaction open for "
                f"{open_seconds or 0.0:.1f} s), last statement: {' '.join((query or '').split())}"
                for process_id, state, open_seconds, query in (
                    await connection.execute(statement, parameters)
                ).tuples()
            ]
            if sessions:
                blockers.seen = "; ".join(sessions)
            await asyncio.sleep(BLOCKER_POLL_SECONDS)


@contextlib.asynccontextmanager
async def _watching_blockers(
    database_engine: AsyncEngine, migrating_process_id: int, blockers: Blockers
) -> AsyncIterator[None]:
    """The sessions in the way of a process, read on a second connection while it waits:
    after the wait has ended nothing in the database names them any more."""
    watcher = asyncio.create_task(
        _watch_blockers(database_engine, migrating_process_id, blockers)
    )
    try:
        yield
    finally:
        watcher.cancel()
        (outcome,) = await asyncio.gather(watcher, return_exceptions=True)
        if isinstance(outcome, Exception):
            # The watch only explains a wait; the migration does not depend on it.
            logger.warning(
                "Could not read which database sessions the update waits for (%s: %s).",
                type(outcome).__name__,
                outcome,
            )


class LockContention(BaseModel):
    """Why an attempt gave way: PostgreSQL's reason and the sessions in the way."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    reason: str
    blockers: str


async def _attempt_migration(
    database_engine: AsyncEngine, config: Config, lock_timeout_milliseconds: int
) -> LockContention | None:
    """One attempt at the whole upgrade: None when the database is at head, or why it
    gave way (rolled back, nothing changed). Every other failure raises."""
    async with database_engine.connect() as connection:
        process_id = (await connection.execute(sa.text("SELECT pg_backend_pid()"))).scalar_one()
        await connection.commit()
        blockers = Blockers()
        async with _watching_blockers(database_engine, process_id, blockers):
            try:
                await connection.run_sync(migrate_under_lock, config, lock_timeout_milliseconds)
            except DBAPIError as error:
                if not is_lock_contention(error):
                    raise
                return LockContention(
                    reason=" ".join(str(error.orig).split()), blockers=str(blockers)
                )
    return None


def database_busy_message(attempts: int, contention: LockContention) -> str:
    return (
        "The database stayed busy, so its update was not applied. Nothing was changed.\n"
        f"Cause: {attempts} attempts could not lock a table the update changes. "
        f"In the way: {contention.blockers}. PostgreSQL said: {contention.reason}\n"
        "Fix: 1. Start the update again. 2. If it fails again, contact support with this "
        "message."
    )


async def migrate_giving_way(database_engine: AsyncEngine, config: Config) -> None:
    """The upgrade, run again from the start when a table lock it needs is taken.

    On PostgreSQL every attempt is one transaction with a lock timeout
    (``MIGRATION_LOCK_TIMEOUTS_MILLISECONDS``). The migration lock is given back between
    two attempts: another init step may finish the upgrade meanwhile, and the next
    attempt then finds nothing to apply. The control plane's updater reads the
    "The database is busy" line to show the attempt on the Updates page
    (planes/control/ctl/internal/controlplane/update.go, databaseBusyPattern)."""
    if database_engine.dialect.name != "postgresql":
        async with database_engine.connect() as connection:
            await connection.run_sync(migrate_under_lock, config)
        return
    attempts = len(MIGRATION_LOCK_TIMEOUTS_MILLISECONDS)
    for attempt, lock_timeout in enumerate(MIGRATION_LOCK_TIMEOUTS_MILLISECONDS, start=1):
        contention = await _attempt_migration(database_engine, config, lock_timeout)
        if contention is None:
            return
        if attempt == attempts:
            raise SystemExit(database_busy_message(attempts, contention))
        pause = retry_pause_seconds(attempt)
        logger.warning(
            "The database is busy: attempt %d of %d follows in %.1f s; nothing was changed so "
            "far. In the way: %s. PostgreSQL said: %s",
            attempt + 1,
            attempts,
            pause,
            contention.blockers,
            contention.reason,
        )
        await asyncio.sleep(pause)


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


async def run(database_engine: AsyncEngine) -> None:
    config = alembic_config()
    await migrate_giving_way(database_engine, config)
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
