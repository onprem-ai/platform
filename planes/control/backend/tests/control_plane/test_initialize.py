"""The one-shot init step: migrate forward only, one migrator at a time, and say what it did.

The migrations are PostgreSQL's (SQLite cannot alter constraints), so the tests that run
the real revision chain need a scratch PostgreSQL database named by
``ONPREMAI_INIT_TEST_DATABASE_URL`` -- CI starts one as a service container. Each test
drops and recreates the schema it runs in, so the database must be one nobody else uses.
Without the variable they are skipped with that reason. The advisory lock is pinned by
the statements it issues, on any machine.
"""

import asyncio
import logging
import os
from collections.abc import AsyncIterator
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic import command
from alembic.script import ScriptDirectory
from sqlalchemy.ext.asyncio import AsyncEngine, create_async_engine

from control_plane import initialize

SCRATCH_DATABASE_URL = os.environ.get("ONPREMAI_INIT_TEST_DATABASE_URL")
needs_postgresql = pytest.mark.skipif(
    SCRATCH_DATABASE_URL is None,
    reason="ONPREMAI_INIT_TEST_DATABASE_URL names no scratch PostgreSQL database; "
    "the migrations run on PostgreSQL only.",
)


def _prepare_certificate_inputs(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    """The configuration encryption key the root's key is encrypted under, and the API
    gateway's database password file."""
    from control_plane.config import settings
    from tests.control_plane.inference_node_tls_support import (
        use_test_configuration_encryption_key,
    )

    use_test_configuration_encryption_key(tmp_path, monkeypatch)
    password_file = tmp_path / "api_gateway_database_password"
    password_file.write_text("___probe___-gateway-password'; DROP ROLE x; --\n", encoding="utf-8")
    monkeypatch.setattr(settings, "api_gateway_database_password_file", str(password_file))


@pytest.fixture
async def empty_database(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[AsyncEngine]:
    assert SCRATCH_DATABASE_URL is not None
    _prepare_certificate_inputs(tmp_path, monkeypatch)
    engine = create_async_engine(SCRATCH_DATABASE_URL)
    async with engine.begin() as connection:
        await connection.execute(sa.text("DROP SCHEMA public CASCADE"))
        await connection.execute(sa.text("CREATE SCHEMA public"))
    try:
        yield engine
    finally:
        await engine.dispose()


def _script() -> ScriptDirectory:
    return ScriptDirectory.from_config(initialize.alembic_config())


@needs_postgresql
async def test_an_empty_database_is_brought_to_head_and_says_so(
    empty_database: AsyncEngine, caplog: pytest.LogCaptureFixture
) -> None:
    caplog.set_level(logging.INFO, logger="control_plane.initialize")
    await initialize.run(empty_database)
    async with empty_database.connect() as connection:
        revision = await connection.run_sync(initialize.current_revision)

    head = _script().get_current_head()
    assert revision == head
    messages = [record.getMessage() for record in caplog.records]
    assert any(message.startswith("Applying ") and "an empty database" in message for message in messages)
    assert f"The database schema is now at revision {head}." in messages


@needs_postgresql
async def test_a_database_already_at_head_applies_nothing(
    empty_database: AsyncEngine, caplog: pytest.LogCaptureFixture
) -> None:
    await initialize.run(empty_database)
    caplog.clear()
    caplog.set_level(logging.INFO, logger="control_plane.initialize")
    await initialize.run(empty_database)

    head = _script().get_current_head()
    messages = [
        record.getMessage()
        for record in caplog.records
        if record.name == "control_plane.initialize"
    ]
    assert messages[:2] == [
        "Waiting for the database migration lock.",
        f"The database schema is already at revision {head}; nothing to apply.",
    ]
    # The gateway's role is granted again, and the root made by the first run is reused.
    assert messages[2] == (
        "The API gateway's database role onprem_ai_api_gateway can read exactly the "
        "columns it reads."
    )
    assert messages[3].startswith("The control plane's root certificate is ")
    assert messages[4:] == []


@needs_postgresql
async def test_a_database_newer_than_this_build_is_refused_and_left_as_it_is(
    empty_database: AsyncEngine,
) -> None:
    await initialize.run(empty_database)
    async with empty_database.begin() as connection:
        await connection.execute(
            sa.text("UPDATE alembic_version SET version_num = '___probe___newer'")
        )
    with pytest.raises(SystemExit) as refusal:
        await initialize.run(empty_database)
    async with empty_database.connect() as connection:
        revision = await connection.run_sync(initialize.current_revision)

    message = str(refusal.value)
    assert "updated by a newer version of the control plane" in message
    assert "___probe___newer" in message
    assert _script().get_current_head() in message
    # The next step, in operator terms, and nothing internal.
    assert "Start the newer control plane version" in message
    assert "alembic" not in message.lower()
    assert revision == "___probe___newer"


# -- the API gateway's read-only database role -----------------------------------------


def _gateway_url(password: str) -> str:
    """The scratch database's URL with the API gateway's role and password."""
    assert SCRATCH_DATABASE_URL is not None
    url = sa.engine.make_url(SCRATCH_DATABASE_URL)
    return url.set(username="onprem_ai_api_gateway", password=password).render_as_string(
        hide_password=False
    )


_GATEWAY_PASSWORD = "___probe___-gateway-password'; DROP ROLE x; --"


@needs_postgresql
async def test_the_api_gateway_role_reads_exactly_its_columns(
    empty_database: AsyncEngine,
) -> None:
    from control_plane.api_gateway_database_role import API_GATEWAY_DATABASE_GRANTS

    await initialize.run(empty_database)
    async with empty_database.connect() as connection:
        rows = (
            await connection.execute(
                sa.text(
                    "SELECT table_name, column_name, privilege_type "
                    "FROM information_schema.column_privileges "
                    "WHERE grantee = 'onprem_ai_api_gateway' ORDER BY 1, 2"
                )
            )
        ).all()
        table_rows = (
            await connection.execute(
                sa.text(
                    "SELECT table_name, privilege_type FROM information_schema.table_privileges "
                    "WHERE grantee = 'onprem_ai_api_gateway'"
                )
            )
        ).all()
        attributes = (
            await connection.execute(
                sa.text(
                    "SELECT rolsuper, rolcreatedb, rolcreaterole, rolbypassrls, rolcanlogin "
                    "FROM pg_roles WHERE rolname = 'onprem_ai_api_gateway'"
                )
            )
        ).one()

    granted: dict[str, set[str]] = {}
    for table, column, privilege in rows:
        assert privilege == "SELECT", (table, column, privilege)
        granted.setdefault(table, set()).add(column)
    assert granted == {table: set(columns) for table, columns in API_GATEWAY_DATABASE_GRANTS.items()}
    assert table_rows == [], "the role holds a privilege on a whole table"
    assert tuple(attributes) == (False, False, False, False, True)


@needs_postgresql
async def test_the_api_gateway_role_cannot_write(empty_database: AsyncEngine) -> None:
    await initialize.run(empty_database)
    gateway = create_async_engine(_gateway_url(_GATEWAY_PASSWORD))
    try:
        async with gateway.connect() as connection:
            # It reads what it reads...
            await connection.execute(
                sa.text("SELECT api_gateway_key_id, name, key_digest, revoked_at FROM api_gateway_keys")
            )
            await connection.execute(
                sa.text(
                    "SELECT inference_node_id, sha256_fingerprint, revoked_at FROM issued_certificates "
                    "WHERE certificate_kind = 'inference-node' AND not_valid_after > now()"
                )
            )
            await connection.rollback()
        # ...and nothing else, and writes nowhere.
        for statement in (
            "SELECT encrypted_private_key FROM certificate_authorities",
            "SELECT join_token_sha256 FROM inference_node_join_tokens",
            "INSERT INTO inference_node_join_tokens (join_token_sha256, created_at, expires_at, "
            "join_token_purpose) VALUES ('___probe___', now(), now(), 'inference-node')",
            "UPDATE issued_certificates SET revoked_at = NULL",
            "UPDATE inference_nodes SET administrative_state = 'active'",
            "DELETE FROM api_gateway_keys",
            "INSERT INTO api_gateway_keys (api_gateway_key_id) VALUES (gen_random_uuid())",
            "TRUNCATE certificate_authorities",
            "CREATE TABLE ___probe___ (x int)",
        ):
            async with gateway.connect() as connection:
                with pytest.raises(sa.exc.DBAPIError) as refused:
                    await connection.execute(sa.text(statement))
                assert "permission denied" in str(refused.value).lower(), statement
    finally:
        await gateway.dispose()


@needs_postgresql
async def test_a_grant_an_earlier_release_made_is_taken_back(empty_database: AsyncEngine) -> None:
    await initialize.run(empty_database)
    async with empty_database.begin() as connection:
        await connection.execute(
            sa.text("GRANT SELECT, INSERT ON inference_node_join_tokens TO onprem_ai_api_gateway")
        )
    await initialize.run(empty_database)
    async with empty_database.connect() as connection:
        leftover = await connection.scalar(
            sa.text(
                "SELECT count(*) FROM information_schema.table_privileges "
                "WHERE grantee = 'onprem_ai_api_gateway' AND table_name = 'inference_node_join_tokens'"
            )
        )
    assert leftover == 0


def test_the_api_gateway_grants_cover_every_column_its_queries_name() -> None:
    """The map and the gateway's queries are compared: a query that reads a column the
    role is not granted would fail on every refresh after an update."""
    import re

    from control_plane.api_gateway_database_role import API_GATEWAY_DATABASE_GRANTS

    gateway = Path(__file__).resolve().parents[3] / "api-gateway" / "api_gateway"
    queries = []
    for module in ("api_key_auth.py", "inference_node_authentication.py"):
        source = (gateway / module).read_text(encoding="utf-8")
        queries += re.findall(r'"""\s*(SELECT[^"]*?)"""', source)
        queries += re.findall(r'"(SELECT [^"]*)"', source)
    assert queries, "no gateway query found to compare the grants with"
    keywords = {"select", "from", "where", "and", "in", "order", "by", "desc", "as", "join", "on",
                "not", "is", "null", "now", "limit"}
    for query in queries:
        without_literals = re.sub(r"'[^']*'|\$\d+", " ", query)
        aliases = set(re.findall(r"\bAS\s+([a-z_]+)", without_literals))
        tables = set(re.findall(r"\b(?:FROM|JOIN)\s+([a-z_]+)", without_literals))
        assert tables <= set(API_GATEWAY_DATABASE_GRANTS), (query, tables)
        granted = {column for table in tables for column in API_GATEWAY_DATABASE_GRANTS[table]}
        identifiers = {
            word for word in re.findall(r"\b([A-Za-z_]+)\b", without_literals)
            if word.lower() not in keywords
        }
        missing = identifiers - granted - tables - aliases
        assert not missing, (query, missing)


def test_the_pending_list_is_oldest_first_from_the_database_revision() -> None:
    script = _script()
    revisions = [revision.revision for revision in reversed(list(script.walk_revisions()))]

    class _AtRevision:
        def __init__(self, revision: str | None) -> None:
            self.revision = revision

    original = initialize.current_revision
    try:
        initialize.current_revision = lambda connection: connection.revision  # type: ignore[assignment]
        assert initialize.pending_revisions(_AtRevision(None), script) == revisions  # type: ignore[arg-type]
        assert initialize.pending_revisions(_AtRevision(revisions[-3]), script) == revisions[-2:]  # type: ignore[arg-type]
        assert initialize.pending_revisions(_AtRevision(revisions[-1]), script) == []  # type: ignore[arg-type]
    finally:
        initialize.current_revision = original  # type: ignore[assignment]


class _RecordingPostgresConnection:
    """Records the statements the lock wrapper issues; a PostgreSQL dialect by name only."""

    def __init__(self, failure: Exception | None = None) -> None:
        self.dialect = type("Dialect", (), {"name": "postgresql"})()
        self.events: list[str] = []
        self.failure = failure

    def execute(self, statement: sa.TextClause, parameters: dict[str, int]) -> None:
        assert parameters == {"key": initialize.MIGRATION_ADVISORY_LOCK_KEY}
        self.events.append(str(statement))

    def commit(self) -> None:
        self.events.append("commit")

    def rollback(self) -> None:
        self.events.append("rollback")


def test_the_migrations_run_inside_the_advisory_lock_and_release_it_on_failure(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    connection = _RecordingPostgresConnection()

    def failing_migrate(
        migrating_connection: object, config: object, lock_timeout_milliseconds: int | None
    ) -> None:
        connection.events.append("migrate")
        raise RuntimeError("___probe___ the migration failed")

    monkeypatch.setattr(initialize, "migrate", failing_migrate)
    with pytest.raises(RuntimeError, match="___probe___ the migration failed"):
        initialize.migrate_under_lock(connection, initialize.alembic_config())  # type: ignore[arg-type]

    assert connection.events == [
        "SELECT pg_advisory_lock(:key)",
        "commit",
        "migrate",
        "rollback",
        "SELECT pg_advisory_unlock(:key)",
        "commit",
    ]


# -- a database in use while it is migrated (issue 171) --------------------------------


async def _migrate_to(engine: AsyncEngine, revision: str) -> None:
    def upgrade(connection: sa.Connection) -> None:
        config = initialize.alembic_config()
        config.attributes["connection"] = connection
        command.upgrade(config, revision)
        connection.commit()

    async with engine.connect() as connection:
        await connection.run_sync(upgrade)


async def _revision(engine: AsyncEngine) -> str | None:
    async with engine.connect() as connection:
        return await connection.run_sync(initialize.current_revision)


def _busy_lines(caplog: pytest.LogCaptureFixture) -> list[str]:
    return [
        record.getMessage()
        for record in caplog.records
        if record.getMessage().startswith("The database is busy: ")
    ]


async def _until_busy(caplog: pytest.LogCaptureFixture, migration: asyncio.Task[None]) -> None:
    """Until the migration gave way once; its own failure ends the wait."""
    async with asyncio.timeout(20):
        while not _busy_lines(caplog):
            if migration.done():
                migration.result()
                raise AssertionError("the migration ended without giving way")
            await asyncio.sleep(0.02)


@needs_postgresql
async def test_a_deadlock_with_a_serving_backend_is_given_way_to_and_the_update_succeeds(
    empty_database: AsyncEngine, caplog: pytest.LogCaptureFixture
) -> None:
    """The failed update of 5.7.0 to 5.7.1: 0129 locks control_plane_backend_instances,
    then 0130 waits for control_plane_settings, which a request has read; the request
    then reads control_plane_backend_instances."""
    caplog.set_level(logging.INFO, logger="control_plane.initialize")
    await _migrate_to(empty_database, "0128_deploy_profile_digest")

    async with empty_database.connect() as request, empty_database.connect() as observer:
        await request.execute(sa.text("SELECT count(*) FROM control_plane_settings"))
        migration = asyncio.create_task(initialize.run(empty_database))
        async with asyncio.timeout(20):
            while not await observer.scalar(
                sa.text(
                    "SELECT count(*) FROM pg_locks WHERE NOT granted "
                    "AND relation = 'control_plane_settings'::regclass"
                )
            ):
                await asyncio.sleep(0.02)
        await observer.rollback()
        # The other half of the deadlock. The request is not the side that is ended.
        await request.execute(sa.text("SELECT count(*) FROM control_plane_backend_instances"))
        await _until_busy(caplog, migration)
        await request.rollback()
        await migration

    assert await _revision(empty_database) == _script().get_current_head()
    first = _busy_lines(caplog)[0]
    assert first.startswith("The database is busy: attempt 2 of 20 follows in ")
    assert "idle in transaction" in first or "active" in first
    assert "FROM control_plane_" in first


@needs_postgresql
async def test_a_database_that_stays_busy_is_left_as_it_was_and_the_message_names_the_session(
    empty_database: AsyncEngine, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(initialize, "MIGRATION_LOCK_TIMEOUTS_MILLISECONDS", (300, 300))
    monkeypatch.setattr(initialize, "retry_pause_seconds", lambda attempt: 0.0)
    await _migrate_to(empty_database, "0128_deploy_profile_digest")

    async with empty_database.connect() as request:
        await request.execute(sa.text("SELECT count(*) AS ___probe___ FROM control_plane_settings"))
        with pytest.raises(SystemExit) as failure:
            await initialize.run(empty_database)

    message = str(failure.value)
    # planes/control/ctl/internal/controlplane/update.go finds the message by its start.
    assert message.startswith("The database stayed busy, so its update was not applied.")
    assert "2 attempts" in message
    assert "idle in transaction" in message and "___probe___" in message
    assert "Fix: 1. Start the update again." in message
    assert len(message) <= 1000
    assert await _revision(empty_database) == "0128_deploy_profile_digest"

    await initialize.run(empty_database)
    assert await _revision(empty_database) == _script().get_current_head()


class _DriverError(Exception):
    def __init__(self, sqlstate: str) -> None:
        super().__init__(f"___probe___ {sqlstate}")
        self.sqlstate = sqlstate


@pytest.mark.parametrize(
    ("sqlstate", "retried"),
    [("55P03", True), ("40P01", True), ("42601", False), ("23505", False), ("57014", False)],
)
def test_only_a_lock_that_is_taken_is_tried_again(sqlstate: str, retried: bool) -> None:
    error = sa.exc.DBAPIError("ALTER TABLE ___probe___", None, _DriverError(sqlstate))
    assert initialize.is_lock_contention(error) is retried


def test_the_attempts_wait_briefly_for_a_lock_and_end_after_about_three_minutes(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(initialize.random, "uniform", lambda low, high: (low + high) / 2)
    timeouts = initialize.MIGRATION_LOCK_TIMEOUTS_MILLISECONDS
    pauses = [initialize.retry_pause_seconds(attempt) for attempt in range(1, len(timeouts))]

    assert timeouts == (500,) * 15 + (2000,) * 5
    assert pauses == [1, 2, 4, 8] + [10] * 15
    assert 150 < sum(pauses) + sum(timeouts) / 1000 < 200


def test_nothing_in_the_init_step_can_write_a_secret() -> None:
    """A regression lock on the module's surface, not on its text.

    The generation helpers were named; if one comes back under any name, this fails
    because the module would have to import `secrets` or `os` to write a file again.
    """
    source = Path(initialize.__file__).read_text(encoding="utf-8")
    assert "token_urlsafe" not in source
    assert "SECRET_FILE_GENERATORS" not in source
    assert "write_secret_once" not in source
    assert "/var/lib/onprem-ai/secrets" not in source


# -- the root certificate ------------------------------------------------------------


@pytest.fixture
async def certificate_sessions(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

    _prepare_certificate_inputs(tmp_path, monkeypatch)
    engine, sessions = await create_sqlite_sessions(tmp_path / "initialize.sqlite")
    try:
        yield sessions
    finally:
        await engine.dispose()


async def _roots(sessions) -> list:
    from control_plane.models import CertificateAuthorityRow

    async with sessions() as session:
        return list(await session.scalars(sa.select(CertificateAuthorityRow)))


async def test_the_init_step_makes_the_root_once(certificate_sessions) -> None:
    await initialize.prepare_certificates(certificate_sessions)
    first = await _roots(certificate_sessions)
    await initialize.prepare_certificates(certificate_sessions)
    second = await _roots(certificate_sessions)

    assert len(first) == 1 and first[0].state == "active"
    assert [row.certificate_authority_id for row in second] == [
        first[0].certificate_authority_id
    ]


async def test_a_backend_instance_reads_the_root_and_never_makes_one(
    certificate_sessions,
) -> None:
    from control_plane.certificate_authority import (
        RootCertificateMissingError,
        require_active_root,
    )

    with pytest.raises(RootCertificateMissingError) as missing:
        await require_active_root(certificate_sessions)
    assert "docker compose up -d" in str(missing.value)
    assert await _roots(certificate_sessions) == []


@needs_postgresql
async def test_the_audit_log_refuses_every_update_delete_and_truncate(
    empty_database: AsyncEngine,
) -> None:
    """A recorded action is never changed or deleted (migration 0090): the database
    refuses it, whatever role and code path asks, and says why."""
    await initialize.run(empty_database)
    async with empty_database.begin() as connection:
        await connection.execute(
            sa.text(
                "INSERT INTO control_plane_audit_log (audit_log_id, occurred_at, actor_kind, action, "
                "trigger_kind, trigger, targets, outcome) VALUES (gen_random_uuid(), now(), 'system', "
                "'___probe___.action', 'internal', '{}', '[]', 'succeeded')"
            )
        )
    for statement in (
        "UPDATE control_plane_audit_log SET outcome = 'refused'",
        "DELETE FROM control_plane_audit_log",
        "TRUNCATE control_plane_audit_log",
    ):
        with pytest.raises(sa.exc.DBAPIError) as refusal:
            async with empty_database.begin() as connection:
                await connection.execute(sa.text(statement))
        assert "control_plane_audit_log is insert-only" in str(refusal.value), statement
    async with empty_database.connect() as connection:
        remaining = await connection.scalar(sa.text("SELECT count(*) FROM control_plane_audit_log"))
    assert remaining == 1
