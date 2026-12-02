"""Migration 0135: a replica's host RAM booking, a nullable column that starts NULL for
every existing replica (the control plane's start fills it from the deployed profile
snapshot, which a migration cannot reach) and goes with the downgrade."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0135_replica_host_ram_allocated.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0135", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection) -> set[str]:
    return {
        column["name"]
        for column in sa.inspect(connection).get_columns("desired_inference_service_replicas")
    }


def test_the_booking_starts_null_and_goes_with_the_downgrade() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0135_replica_host_ram_allocated",
        "0134_unshared_size_bytes",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE desired_inference_service_replicas "
            "(inference_service_replica_id VARCHAR(64) PRIMARY KEY)"
        )
        connection.exec_driver_sql("INSERT INTO desired_inference_service_replicas VALUES ('r1')")
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            assert "host_ram_allocated_bytes" in _columns(connection)
            assert (
                connection.exec_driver_sql(
                    "SELECT host_ram_allocated_bytes FROM desired_inference_service_replicas"
                ).scalar_one()
                is None
            )
            migration.downgrade()
            assert "host_ram_allocated_bytes" not in _columns(connection)
