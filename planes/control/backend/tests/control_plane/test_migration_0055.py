"""Migration 0055: console log follows, and why a console log has no archive."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0055", MIGRATIONS / "0055_console_log_follows.py"
    )
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def test_the_follow_table_and_the_reason_column_come_and_go() -> None:
    migration = _load_migration()
    assert migration.down_revision == "0054_audit_log_no_hash_chain"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql("CREATE TABLE users (user_id CHAR(32) PRIMARY KEY)")
        connection.exec_driver_sql(
            "CREATE TABLE inference_nodes (inference_node_id CHAR(32) PRIMARY KEY)"
        )
        connection.exec_driver_sql(
            "CREATE TABLE console_log_streams ("
            "console_log_stream_id VARCHAR(36) PRIMARY KEY, archive_object_key VARCHAR(512))"
        )
        connection.exec_driver_sql(
            "INSERT INTO console_log_streams VALUES ('___probe___-stream', NULL)"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
        assert "archive_unavailable_reason" in _columns(connection, "console_log_streams")
        # An existing stream gains no invented reason.
        assert connection.exec_driver_sql(
            "SELECT archive_unavailable_reason FROM console_log_streams"
        ).scalar_one() is None
        assert _columns(connection, "console_log_follows") == {
            "console_log_stream_id",
            "inference_node_id",
            "inference_service_replica_id",
            "requested_by_user_id",
            "created_at",
            "follow_until",
            "stopped_at",
        }

        with Operations.context(context):
            migration.downgrade()
        assert "console_log_follows" not in sa.inspect(connection).get_table_names()
        assert "archive_unavailable_reason" not in _columns(connection, "console_log_streams")
