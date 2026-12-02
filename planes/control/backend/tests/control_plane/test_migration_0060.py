"""Migration 0060 turns the stale display-name copy into an empty nickname."""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0060_inference_node_nickname.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0060", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _render(direction: str) -> str:
    migration = _load_migration()
    buffer = io.StringIO()
    context = MigrationContext.configure(
        dialect_name="postgresql", opts={"as_sql": True, "output_buffer": buffer}
    )
    with Operations.context(context):
        getattr(migration, direction)()
    return buffer.getvalue()


def test_the_migration_follows_0059() -> None:
    migration = _load_migration()
    assert migration.revision == "0060_inference_node_nickname"
    assert migration.down_revision == "0059_hardware_catalog"


def test_the_column_becomes_a_nullable_nickname_and_every_copy_is_cleared() -> None:
    sql = _render("upgrade")
    nullable = sql.index("ALTER COLUMN display_name DROP NOT NULL")
    renamed = sql.index("RENAME display_name TO nickname")
    cleared = sql.index("UPDATE inference_nodes SET nickname = NULL")
    assert nullable < renamed < cleared
    column = Base.metadata.tables["inference_nodes"].columns["nickname"]
    assert column.nullable is True
    assert "display_name" not in Base.metadata.tables["inference_nodes"].columns


def test_the_downgrade_fills_the_old_column_before_requiring_it() -> None:
    sql = _render("downgrade")
    filled = sql.index("SET nickname = COALESCE(nickname, hostname)")
    required = sql.index("ALTER COLUMN nickname SET NOT NULL")
    renamed = sql.index("RENAME nickname TO display_name")
    assert filled < required < renamed
