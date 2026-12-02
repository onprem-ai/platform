"""Migration 0052: software update notices gain their event id and sequence, NULL for
every notice stored before it."""

import importlib.util
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0052",
        MIGRATIONS / "0052_notice_event_stream.py",
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def test_existing_notices_gain_null_stream_fields_and_downgrade_removes_them() -> None:
    migration = _load_migration()
    assert migration.down_revision == "0051_inference_node_addresses"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE software_update_notices ("
            "software_update_notice_id VARCHAR(36) PRIMARY KEY, "
            "inference_node_id VARCHAR(36) NOT NULL, phase VARCHAR(32) NOT NULL)"
        )
        connection.exec_driver_sql(
            "INSERT INTO software_update_notices VALUES ('notice-1', 'node-1', 'healthy')"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()

        assert connection.exec_driver_sql(
            "SELECT event_id, event_sequence FROM software_update_notices"
        ).one() == (None, None)
        connection.exec_driver_sql(
            "INSERT INTO software_update_notices VALUES "
            "('notice-2', 'node-1', 'healthy', '___probe___-event', 1)"
        )
        with pytest.raises(sa.exc.IntegrityError):
            connection.exec_driver_sql(
                "INSERT INTO software_update_notices VALUES "
                "('notice-3', 'node-1', 'healthy', '___probe___-event', 2)"
            )

        with Operations.context(context):
            migration.downgrade()
        assert "event_id" not in _columns(connection, "software_update_notices")
        assert "event_sequence" not in _columns(connection, "software_update_notices")
