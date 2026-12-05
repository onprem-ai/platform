"""The one-shot init step: migrate forward only, one migrator at a time, and say what it did.

The migrations are PostgreSQL's (SQLite cannot alter constraints), so the tests that run
the real revision chain need a scratch PostgreSQL database named by
``ONPREMAI_INIT_TEST_DATABASE_URL`` -- CI starts one as a service container. Each test
drops and recreates the schema it runs in, so the database must be one nobody else uses.
Without the variable they are skipped with that reason. The advisory lock is pinned by
the statements it issues, on any machine.
"""

import logging
import os
from collections.abc import AsyncIterator
from pathlib import Path

import pytest
import sqlalchemy as sa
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
async def test_the_migration_connection_carries_the_name_the_update_job_ends_it_by(
    empty_database: AsyncEngine,
) -> None:
    # The control plane's update job ends the sessions with this name when its time
    # limit ends the migrations (UpdateMigrationApplicationName in the ctl module).
    assert initialize.MIGRATION_APPLICATION_NAME == "onprem-ai-update-migration"
    async with empty_database.connect() as connection:
        await initialize.name_migration_session(connection)
        await connection.rollback()
        name = (await connection.execute(sa.text("SHOW application_name"))).scalar_one()
        listed = (
            await connection.execute(
                sa.text(
                    "SELECT count(*) FROM pg_stat_activity WHERE application_name = :name"
                ),
                {"name": initialize.MIGRATION_APPLICATION_NAME},
            )
        ).scalar_one()
    assert name == initialize.MIGRATION_APPLICATION_NAME
    assert listed == 1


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

    def failing_migrate(migrating_connection: object, config: object) -> None:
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
