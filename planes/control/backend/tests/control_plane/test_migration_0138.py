"""Migration 0138 gives control plane API keys the network ranges they work from.

Rendered as PostgreSQL SQL, the way migration 0089's array column is tested (SQLite has
no arrays): the column is nullable, so every existing key keeps working from any
address, an empty array is refused, and the downgrade removes the column. The model
carries the same column and every check constraint the migrations created.
"""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0138_api_key_source_ranges.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0138", MIGRATION_PATH)
    assert spec is not None and spec.loader is not None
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


def test_the_migration_follows_0137() -> None:
    migration = _load_migration()
    assert migration.revision == "0138_api_key_source_ranges"
    assert migration.down_revision == "0137_agent_compaction_summary"
    assert len(migration.revision) <= 32


def test_every_existing_key_keeps_working_from_any_address() -> None:
    sql = _render("upgrade")
    assert "ALTER TABLE control_plane_api_keys ADD COLUMN allowed_source_ranges TEXT[]" in sql
    # Nullable and without a default: an existing key's ranges are NULL, which is no limit.
    assert "NOT NULL" not in sql
    assert "DEFAULT" not in sql


def test_a_keys_source_ranges_are_never_empty() -> None:
    sql = _render("upgrade")
    assert "ck_control_plane_api_keys_source_ranges_not_empty" in sql
    assert "cardinality(allowed_source_ranges) >= 1" in sql


def test_the_downgrade_removes_the_check_and_the_column() -> None:
    sql = _render("downgrade")
    assert "DROP CONSTRAINT ck_control_plane_api_keys_source_ranges_not_empty" in sql
    assert "DROP COLUMN allowed_source_ranges" in sql


def test_the_model_carries_the_same_column() -> None:
    column = Base.metadata.tables["control_plane_api_keys"].columns["allowed_source_ranges"]
    assert column.nullable
    assert column.default is None and column.server_default is None


def test_the_model_carries_every_constraint_the_migrations_created() -> None:
    constraint_names = {
        constraint.name
        for constraint in Base.metadata.tables["control_plane_api_keys"].constraints
    }
    assert {
        "ck_control_plane_api_keys_expires_after_creation",
        "ck_control_plane_api_keys_scopes_not_empty",
        "ck_control_plane_api_keys_source_ranges_not_empty",
        "uq_control_plane_api_keys_user_id_name",
    } <= constraint_names
