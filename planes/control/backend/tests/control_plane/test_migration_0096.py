"""Migration 0096: how the control-plane address for inference nodes is determined,
'automatic' (detected) or 'manual' (the stored address). Rendered as PostgreSQL SQL, the
way the other migrations are tested."""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext


MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0096_management_address_mode.py"


def _render(direction: str) -> tuple[object, str]:
    spec = importlib.util.spec_from_file_location("migration_0096", MIGRATION)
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
        "0096_management_address_mode",
        "0095_hardware_capability_names",
    )


def test_the_mode_column_starts_automatic_and_takes_only_the_two_modes() -> None:
    _, sql = _render("upgrade")
    assert (
        "ALTER TABLE control_plane_settings ADD COLUMN advertised_management_address_mode "
        "VARCHAR(16) DEFAULT 'automatic' NOT NULL"
    ) in sql
    assert "ck_control_plane_settings_management_address_mode" in sql
    assert "CHECK (advertised_management_address_mode IN ('automatic', 'manual'))" in sql
    # Migration 0098 renames the column and the constraint; its test checks the model
    # agrees with the names the application reads.


def test_a_stored_address_stays_the_operators_manual_statement() -> None:
    """An installation that already stored an address keeps using it: its row becomes
    'manual', after the column exists. A row without one stays 'automatic'."""
    _, sql = _render("upgrade")
    update = (
        "UPDATE control_plane_settings SET advertised_management_address_mode = 'manual' "
        "WHERE advertised_management_address IS NOT NULL"
    )
    assert update in sql
    assert sql.index("ADD COLUMN advertised_management_address_mode") < sql.index(update)


def test_the_downgrade_drops_the_constraint_then_the_column_and_keeps_the_address() -> None:
    _, sql = _render("downgrade")
    dropped_constraint = sql.index(
        "ALTER TABLE control_plane_settings DROP CONSTRAINT "
        "ck_control_plane_settings_management_address_mode"
    )
    dropped_column = sql.index(
        "ALTER TABLE control_plane_settings DROP COLUMN advertised_management_address_mode"
    )
    assert dropped_constraint < dropped_column
    assert "DROP COLUMN advertised_management_address;" not in sql
    assert "UPDATE" not in sql
