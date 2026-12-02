"""Migration 0121: the API gateway retry settings, three nullable columns that come and
go with the migration and start NULL (the defaults)."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0121_api_gateway_retries.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0121", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns("control_plane_settings")}


def test_the_setting_starts_null_and_goes_with_the_downgrade() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0121_api_gateway_retries",
        "0120_replica_removal_grace",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql("CREATE TABLE control_plane_settings (singleton_key INTEGER PRIMARY KEY)")
        connection.exec_driver_sql("INSERT INTO control_plane_settings VALUES (1)")
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            assert connection.exec_driver_sql(
                "SELECT api_gateway_retries_enabled, api_gateway_retry_max_attempts, "
                "api_gateway_retry_backoff_milliseconds FROM control_plane_settings"
            ).one() == (None, None, None)
            migration.downgrade()
            assert not {name for name, _type in migration.COLUMNS} & _columns(connection)
