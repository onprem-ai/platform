"""Migration 0105: control_plane_settings gains beta_features_enabled, empty, so an
upgrade switches no beta feature on. The downgrade drops it."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0105_beta_features_enabled.py"
)


def _load():
    spec = importlib.util.spec_from_file_location("migration_0105", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _settings_columns(connection) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns("control_plane_settings")}


def test_the_column_starts_empty_and_the_downgrade_removes_it() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0105_beta_features_enabled",
        "0104_alert_notifications",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_settings (singleton_key INTEGER PRIMARY KEY, "
            "timezone VARCHAR(128) NOT NULL)"
        )
        connection.exec_driver_sql("INSERT INTO control_plane_settings VALUES (1, 'UTC')")
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            assert "beta_features_enabled" in _settings_columns(connection)
            (stored,) = connection.exec_driver_sql(
                "SELECT beta_features_enabled FROM control_plane_settings"
            ).one()
            # PostgreSQL's empty array literal; no beta feature is on after an upgrade.
            assert stored == "{}"

            migration.downgrade()
            assert "beta_features_enabled" not in _settings_columns(connection)
