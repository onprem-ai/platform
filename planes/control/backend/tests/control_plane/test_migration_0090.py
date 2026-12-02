"""Migration 0090 makes the audit log insert-only.

Rendered as PostgreSQL SQL, the way the other migrations of this kind are tested: the
upgrade refuses UPDATE and DELETE of a row and TRUNCATE of the table, and the downgrade
removes the triggers and their function again. The refusal itself runs against a real
database in test_initialize.py.
"""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0090_audit_log_insert_only.py"
)


def _render(direction: str) -> str:
    spec = importlib.util.spec_from_file_location("migration_0090", MIGRATION_PATH)
    assert spec is not None and spec.loader is not None
    migration = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(migration)
    buffer = io.StringIO()
    context = MigrationContext.configure(
        dialect_name="postgresql", opts={"as_sql": True, "output_buffer": buffer}
    )
    with Operations.context(context):
        getattr(migration, direction)()
    return buffer.getvalue()


def test_the_upgrade_refuses_row_changes_and_truncation() -> None:
    upgrade = _render("upgrade")
    assert "BEFORE UPDATE OR DELETE ON control_plane_audit_log" in upgrade
    assert "FOR EACH ROW" in upgrade
    assert "BEFORE TRUNCATE ON control_plane_audit_log" in upgrade
    assert "control_plane_audit_log is insert-only" in upgrade


def test_the_downgrade_removes_both_triggers_and_the_function() -> None:
    downgrade = _render("downgrade")
    assert "DROP TRIGGER control_plane_audit_log_no_truncate" in downgrade
    assert "DROP TRIGGER control_plane_audit_log_no_update_or_delete" in downgrade
    assert "DROP FUNCTION control_plane_audit_log_refuse_change()" in downgrade
