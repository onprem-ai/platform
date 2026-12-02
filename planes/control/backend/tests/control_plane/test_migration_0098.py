"""Migration 0098: the control-plane address for inference nodes is named
control_plane_address in the settings row, its mode control_plane_address_mode, and the
two check constraints over them follow. Rendered as PostgreSQL SQL, the way the other
migrations are tested."""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext


MIGRATION = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0098_control_plane_address.py"
)


def _render(direction: str) -> tuple[object, str]:
    spec = importlib.util.spec_from_file_location("migration_0098", MIGRATION)
    assert spec is not None and spec.loader is not None
    migration = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(migration)
    buffer = io.StringIO()
    context = MigrationContext.configure(
        dialect_name="postgresql", opts={"as_sql": True, "output_buffer": buffer}
    )
    with Operations.context(context):
        getattr(migration, direction)()
    return migration, buffer.getvalue()


def test_the_chain() -> None:
    migration, _ = _render("upgrade")
    assert (migration.revision, migration.down_revision) == (
        "0098_control_plane_address",
        "0097_file_transfers_connection",
    )
    assert len(migration.revision) <= 32


def test_the_upgrade_renames_both_columns_and_keeps_their_values() -> None:
    _, sql = _render("upgrade")
    assert (
        "ALTER TABLE control_plane_settings RENAME advertised_management_address "
        "TO control_plane_address;"
    ) in sql
    assert (
        "ALTER TABLE control_plane_settings RENAME advertised_management_address_mode "
        "TO control_plane_address_mode;"
    ) in sql
    assert "UPDATE" not in sql
    assert "DROP COLUMN" not in sql


def test_the_upgrade_replaces_the_constraints_after_the_rename() -> None:
    _, sql = _render("upgrade")
    for old_name in (
        "ck_control_plane_settings_management_address_mode",
        "ck_control_plane_settings_management_address_manual",
    ):
        assert sql.index(f"DROP CONSTRAINT {old_name}") < sql.index("RENAME")
    assert "CHECK (control_plane_address_mode IN ('automatic', 'manual'))" in sql
    assert (
        "CHECK (control_plane_address_mode = 'manual' OR control_plane_address IS NULL)"
    ) in sql
    new_names = {
        "ck_control_plane_settings_cp_address_mode",
        "ck_control_plane_settings_cp_address_manual",
    }
    for new_name in new_names:
        assert len(new_name.encode()) <= 63
        assert sql.rindex("RENAME") < sql.index(f"ADD CONSTRAINT {new_name}")


def test_the_downgrade_restores_the_previous_names() -> None:
    _, sql = _render("downgrade")
    assert (
        "ALTER TABLE control_plane_settings RENAME control_plane_address "
        "TO advertised_management_address;"
    ) in sql
    assert (
        "ALTER TABLE control_plane_settings RENAME control_plane_address_mode "
        "TO advertised_management_address_mode;"
    ) in sql
    assert "ADD CONSTRAINT ck_control_plane_settings_management_address_mode" in sql
    assert "ADD CONSTRAINT ck_control_plane_settings_management_address_manual" in sql
