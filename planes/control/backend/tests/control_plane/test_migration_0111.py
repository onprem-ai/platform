"""Migration 0111 adds ``users.password_changed_at``, NULL for every existing account,
and the downgrade removes it."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0111_users_password_changed_at.py"
)


def _load():
    spec = importlib.util.spec_from_file_location("migration_0111", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns("users")}


def test_the_column_is_added_null_and_the_downgrade_removes_it() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0111_users_password_changed_at",
        "0110_profile_display_subtitle",
    )
    assert len(migration.revision) <= 32
    assert Base.metadata.tables["users"].columns["password_changed_at"].nullable
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE users (user_id VARCHAR(36) PRIMARY KEY, username VARCHAR(128))"
        )
        connection.exec_driver_sql("INSERT INTO users VALUES ('1', '___probe___-account')")
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            assert "password_changed_at" in _columns(connection)
            # No existing password was changed through the control plane: no value.
            assert connection.exec_driver_sql(
                "SELECT password_changed_at FROM users"
            ).one() == (None,)

            migration.downgrade()
            assert "password_changed_at" not in _columns(connection)
