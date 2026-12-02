"""Migration 0054: the audit log drops its hash chain columns and keeps every record."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0054", MIGRATIONS / "0054_audit_log_no_hash_chain.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection) -> set[str]:
    return {c["name"] for c in sa.inspect(connection).get_columns("control_plane_audit_log")}


def _indexes(connection) -> set[str]:
    return {i["name"] for i in sa.inspect(connection).get_indexes("control_plane_audit_log")}


def test_the_chain_columns_go_and_every_record_stays() -> None:
    migration = _load_migration()
    assert migration.down_revision == "0053_session_end_failure"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_audit_log ("
            "audit_log_id VARCHAR(36) PRIMARY KEY, action VARCHAR(64), "
            "previous_record_hash VARCHAR(64), record_hash VARCHAR(64) NOT NULL)"
        )
        connection.exec_driver_sql(
            "CREATE INDEX ix_control_plane_audit_log_record_hash "
            "ON control_plane_audit_log (record_hash)"
        )
        connection.exec_driver_sql(
            "INSERT INTO control_plane_audit_log VALUES "
            "('record-1', 'inference-node.restart', NULL, 'hash-1'), "
            "('record-2', 'auth.login', 'hash-1', 'hash-2')"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()

        assert not {"record_hash", "previous_record_hash"} & _columns(connection)
        assert "ix_control_plane_audit_log_record_hash" not in _indexes(connection)
        rows = connection.exec_driver_sql(
            "SELECT audit_log_id, action FROM control_plane_audit_log ORDER BY audit_log_id"
        ).all()
        assert [tuple(row) for row in rows] == [
            ("record-1", "inference-node.restart"),
            ("record-2", "auth.login"),
        ]

        with Operations.context(context):
            migration.downgrade()
        assert {"record_hash", "previous_record_hash"} <= _columns(connection)
        # Restored empty: the dropped hashes are not invented back.
        assert connection.exec_driver_sql(
            "SELECT record_hash, previous_record_hash FROM control_plane_audit_log"
        ).all() == [(None, None), (None, None)]
