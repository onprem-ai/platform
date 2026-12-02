"""Migration 0097: the inference node's file transfer connection report, a nullable JSON
column beside its other connection reports. Rendered as PostgreSQL SQL, the way the other
migrations are tested."""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0097_file_transfers_connection.py"
)


def _render(direction: str) -> tuple[object, str]:
    spec = importlib.util.spec_from_file_location("migration_0097", MIGRATION)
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
        "0097_file_transfers_connection",
        "0096_management_address_mode",
    )
    assert len(migration.revision) <= 32


def test_the_upgrade_adds_a_nullable_jsonb_column() -> None:
    _, sql = _render("upgrade")
    assert "ALTER TABLE inference_nodes ADD COLUMN file_transfers_connection JSONB;" in sql
    # The model the application reads agrees with the column the migration adds.
    column = Base.metadata.tables["inference_nodes"].columns["file_transfers_connection"]
    assert column.nullable is True


def test_the_downgrade_drops_the_column() -> None:
    _, sql = _render("downgrade")
    assert "ALTER TABLE inference_nodes DROP COLUMN file_transfers_connection;" in sql
