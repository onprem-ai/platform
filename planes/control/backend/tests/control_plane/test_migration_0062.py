"""Migration 0062: control plane API keys, owned by the user they act as."""

import importlib.util
import io
from pathlib import Path

import pytest
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0062_control_plane_api_keys.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0062", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _render(migration, direction: str) -> str:
    buffer = io.StringIO()
    context = MigrationContext.configure(
        dialect_name="postgresql", opts={"as_sql": True, "output_buffer": buffer}
    )
    with Operations.context(context):
        getattr(migration, direction)()
    return buffer.getvalue()


def _upgrade_sql(monkeypatch: pytest.MonkeyPatch) -> str:
    migration = _load_migration()
    # Offline rendering has no rows to read; the env file refusal has its own test.
    monkeypatch.setattr(migration, "_refuse_env_files_created_by_service_accounts", lambda: None)
    return _render(migration, "upgrade")


def test_the_migration_follows_0061() -> None:
    migration = _load_migration()
    assert migration.revision == "0062_control_plane_api_keys"
    assert migration.down_revision == "0061_control_plane_updates"


def test_service_accounts_and_every_access_token_are_gone(monkeypatch) -> None:
    sql = _upgrade_sql(monkeypatch)
    access_tokens = sql.index("DROP TABLE access_tokens")
    follows = sql.index("DELETE FROM console_log_follows WHERE requested_by_user_id IN")
    accounts = sql.index("DELETE FROM users WHERE is_service_account")
    column = sql.index("ALTER TABLE users DROP COLUMN is_service_account")
    assert access_tokens < accounts and follows < accounts < column
    assert "is_service_account" not in Base.metadata.tables["users"].columns
    assert "access_tokens" not in Base.metadata.tables


def test_the_control_plane_api_key_table_is_created_empty_and_matches_the_model(
    monkeypatch,
) -> None:
    sql = _upgrade_sql(monkeypatch)
    created = sql.split("CREATE TABLE control_plane_api_keys")[1].split(";")[0]
    assert "INSERT" not in sql
    table = Base.metadata.tables["control_plane_api_keys"]
    # The columns this migration creates; later migrations add to the table (0066:
    # expires_at), so the model holds these and more.
    created_columns = {
        "control_plane_api_key_id",
        "user_id",
        "name",
        "key_prefix",
        "key_digest",
        "encrypted_secret_value",
        "created_at",
        "last_used_at",
        "revoked_at",
    }
    assert created_columns <= set(table.columns.keys())
    for column_name in created_columns:
        assert f"{column_name} " in created, column_name
    for index in table.indexes:
        assert f"CREATE {'UNIQUE ' if index.unique else ''}INDEX {index.name}" in sql
    assert "uq_control_plane_api_keys_user_id_name" in created


def test_env_files_a_service_account_created_stop_the_upgrade_with_their_names(
    monkeypatch,
) -> None:
    migration = _load_migration()

    class _Result:
        def scalars(self):
            return self

        def all(self):
            return ["___probe___-secrets", "___probe___-settings"]

    class _Connection:
        def execute(self, _statement):
            return _Result()

    monkeypatch.setattr(migration.op, "get_bind", lambda: _Connection(), raising=False)

    with pytest.raises(RuntimeError) as refusal:
        migration._refuse_env_files_created_by_service_accounts()
    assert "___probe___-secrets, ___probe___-settings" in str(refusal.value)
    assert "run the upgrade again" in str(refusal.value)


def test_the_downgrade_restores_the_previous_schema_empty() -> None:
    sql = _render(_load_migration(), "downgrade")
    assert "DROP TABLE control_plane_api_keys" in sql
    assert "CREATE TABLE access_tokens" in sql
    assert "ALTER TABLE users ADD COLUMN is_service_account BOOLEAN" in sql
