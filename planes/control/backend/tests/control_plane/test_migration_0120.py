"""Migration 0120: the replica removal grace setting, a nullable column that comes and
goes with the migration and starts NULL (the inference node's own default)."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0120_replica_removal_grace.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0120", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns("control_plane_settings")}


def test_the_setting_starts_null_and_goes_with_the_downgrade() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0120_replica_removal_grace",
        "0119_replica_event_service_id",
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
                "SELECT replica_removal_request_grace_seconds FROM control_plane_settings"
            ).scalar_one() is None
            migration.downgrade()
            assert "replica_removal_request_grace_seconds" not in _columns(connection)
