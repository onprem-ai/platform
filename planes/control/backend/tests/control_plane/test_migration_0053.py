"""Migration 0053: sessions record the failure that ended them, NULL for every existing one."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0053", MIGRATIONS / "0053_session_end_failure.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def test_existing_sessions_gain_null_failure_columns_and_downgrade_removes_them() -> None:
    migration = _load_migration()
    assert migration.down_revision == "0052_notice_event_stream"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE inference_node_sessions ("
            "inference_node_session_id VARCHAR(36) PRIMARY KEY, end_reason VARCHAR(255))"
        )
        connection.exec_driver_sql(
            "INSERT INTO inference_node_sessions VALUES ('session-1', 'stream_closed')"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
        assert {"end_error_code", "end_error_report_id"} <= _columns(
            connection, "inference_node_sessions"
        )
        row = connection.exec_driver_sql(
            "SELECT end_reason, end_error_code, end_error_report_id FROM inference_node_sessions"
        ).one()
        # An existing session keeps its reason and gains no invented failure.
        assert tuple(row) == ("stream_closed", None, None)

        with Operations.context(context):
            migration.downgrade()
        assert not {"end_error_code", "end_error_report_id"} & _columns(
            connection, "inference_node_sessions"
        )
