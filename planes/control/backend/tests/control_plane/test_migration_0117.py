"""Migration 0117 renames the console log scopes of control plane API keys.

Rendered as PostgreSQL SQL, the way the scope migration 0089 is tested: a key that held
``console-log-streams:read`` or ``:write`` holds ``inference-node-logs:read`` or
``:write`` after it, and the downgrade gives the old names back.
"""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.permissions import KEY_SCOPES, Permission

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0117_inference_node_logs_scope.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0117", MIGRATION_PATH)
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


def test_the_migration_follows_0116() -> None:
    migration = _load_migration()
    assert migration.revision == "0117_inference_node_logs_scope"
    assert migration.down_revision == "0116_catalogs_start_over"
    assert len(migration.revision) <= 32


def test_a_key_holding_the_old_scope_holds_the_new_one() -> None:
    sql = _render("upgrade")
    for old, new in (
        ("console-log-streams:read", "inference-node-logs:read"),
        ("console-log-streams:write", "inference-node-logs:write"),
    ):
        assert f"array_replace(scopes, '{old}', '{new}') WHERE '{old}' = ANY(scopes)" in sql


def test_the_downgrade_gives_the_old_names_back() -> None:
    sql = _render("downgrade")
    assert (
        "array_replace(scopes, 'inference-node-logs:read', 'console-log-streams:read')" in sql
    )


def test_the_new_names_are_permissions_and_the_old_ones_are_not() -> None:
    """After the upgrade every stored scope names a permission a key may hold."""
    for _old, new in _load_migration().RENAMED_SCOPES:
        assert Permission(new).value in KEY_SCOPES
    for old, _new in _load_migration().RENAMED_SCOPES:
        assert old not in KEY_SCOPES
