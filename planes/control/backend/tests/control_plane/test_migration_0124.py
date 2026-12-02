"""Migration 0124: a pin and its request history record whether the update put the node
into maintenance first; every existing one did not."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0124_update_maintenance.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0124", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_existing_pins_and_requests_needed_no_maintenance() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == ("0124_update_maintenance", "0123_inference_node_maintenance")
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        for table in migration.TABLES:
            connection.exec_driver_sql(f"CREATE TABLE {table} (id INTEGER PRIMARY KEY)")
            connection.exec_driver_sql(f"INSERT INTO {table} VALUES (1)")
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
            for table in migration.TABLES:
                assert connection.exec_driver_sql(f"SELECT {migration.COLUMN} FROM {table}").scalar_one() in (0, False)
            migration.downgrade()
            for table in migration.TABLES:
                assert migration.COLUMN not in {c["name"] for c in sa.inspect(connection).get_columns(table)}
