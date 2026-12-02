"""Migration 0056: audit records gain an error report link, NULL for every existing one."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0056", MIGRATIONS / "0056_audit_log_error_report.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_existing_records_gain_no_invented_link_and_downgrade_removes_it() -> None:
    migration = _load_migration()
    assert migration.down_revision == "0055_console_log_follows"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_audit_log ("
            "audit_log_id VARCHAR(36) PRIMARY KEY, outcome VARCHAR(16))"
        )
        connection.exec_driver_sql(
            "INSERT INTO control_plane_audit_log VALUES ('record-1', 'failed')"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
        # A failed record from before the link exists keeps no link: never guessed.
        assert connection.exec_driver_sql(
            "SELECT error_report_id FROM control_plane_audit_log"
        ).one() == (None,)

        with Operations.context(context):
            migration.downgrade()
        columns = {c["name"] for c in sa.inspect(connection).get_columns("control_plane_audit_log")}
        assert "error_report_id" not in columns
