"""Migration 0104: control_plane_settings gains alertmanager_config and
alertmanager_templates, both NULL, so an upgrade changes nothing that is sent. The
downgrade drops them and the alertmanager_dotenv secret they referred to."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0104_alert_notifications.py"
)


def _load():
    spec = importlib.util.spec_from_file_location("migration_0104", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _settings_columns(connection) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns("control_plane_settings")}


def test_the_columns_start_null_and_the_downgrade_removes_them_and_the_secret() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0104_alert_notifications",
        "0103_control_plane_secrets",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_settings (singleton_key INTEGER PRIMARY KEY, "
            "timezone VARCHAR(128) NOT NULL)"
        )
        connection.exec_driver_sql("INSERT INTO control_plane_settings VALUES (1, 'UTC')")
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_secrets (secret_name VARCHAR(128) PRIMARY KEY, "
            "encrypted_value TEXT NOT NULL)"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()

        assert {"alertmanager_config", "alertmanager_templates"} <= _settings_columns(connection)
        row = connection.exec_driver_sql(
            "SELECT alertmanager_config, alertmanager_templates FROM control_plane_settings"
        ).one()
        assert tuple(row) == (None, None)

        connection.exec_driver_sql(
            "INSERT INTO control_plane_secrets VALUES ('alertmanager_dotenv', 'v1:___probe___')"
        )
        connection.exec_driver_sql(
            "INSERT INTO control_plane_secrets VALUES ('license_key', '___probe___')"
        )
        with Operations.context(context):
            migration.downgrade()
        assert "alertmanager_config" not in _settings_columns(connection)
        assert "alertmanager_templates" not in _settings_columns(connection)
        names = [
            row[0]
            for row in connection.exec_driver_sql("SELECT secret_name FROM control_plane_secrets")
        ]
        assert names == ["license_key"]


def test_the_model_agrees_with_the_migration() -> None:
    settings_table = Base.metadata.tables["control_plane_settings"]
    for column_name in ("alertmanager_config", "alertmanager_templates"):
        column = settings_table.columns[column_name]
        assert column.nullable is True
        assert isinstance(column.type, sa.Text)
