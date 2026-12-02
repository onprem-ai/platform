"""Migration 0125: a pin records when its update rolled back; every existing pin did not."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0125_rolled_back_pin.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0125", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_existing_pins_did_not_roll_back() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == ("0125_rolled_back_pin", "0124_update_maintenance")
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(f"CREATE TABLE {migration.TABLE} (id INTEGER PRIMARY KEY)")
        connection.exec_driver_sql(f"INSERT INTO {migration.TABLE} VALUES (1)")
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
            assert connection.exec_driver_sql(f"SELECT {migration.COLUMN} FROM {migration.TABLE}").scalar_one() is None
            migration.downgrade()
            columns = {column["name"] for column in sa.inspect(connection).get_columns(migration.TABLE)}
            assert migration.COLUMN not in columns
