"""Migration 0089 gives control plane API keys scopes and the audit log the key that acted.

Rendered as PostgreSQL SQL, the way the other migrations of this kind are tested: every
existing key gets all-of-account (it keeps doing what it did), a key's scopes are never
empty, and the downgrade removes both columns.
"""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import ControlPlaneApiKeyRow, ControlPlaneAuditLogRow
from control_plane.permissions import KEY_SCOPE_ALL_OF_ACCOUNT

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0089_api_key_scopes.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0089", MIGRATION_PATH)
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


def test_the_migration_follows_0088() -> None:
    migration = _load_migration()
    assert migration.revision == "0089_api_key_scopes"
    assert migration.down_revision == "0088_catalog_directory_retired"


def test_every_existing_key_keeps_doing_what_it_did() -> None:
    sql = _render("upgrade")
    assert "ADD COLUMN scopes TEXT[]" in sql
    assert f"DEFAULT ARRAY['{KEY_SCOPE_ALL_OF_ACCOUNT}']::text[] NOT NULL" in sql


def test_a_keys_scopes_are_never_empty() -> None:
    sql = _render("upgrade")
    assert "ck_control_plane_api_keys_scopes_not_empty" in sql
    assert "cardinality(scopes) >= 1" in sql


def test_the_audit_log_gains_the_key_that_acted() -> None:
    sql = _render("upgrade")
    assert "ALTER TABLE control_plane_audit_log ADD COLUMN actor_control_plane_api_key_id UUID" in sql


def test_the_downgrade_removes_both_columns() -> None:
    sql = _render("downgrade")
    assert "DROP COLUMN actor_control_plane_api_key_id" in sql
    assert "DROP COLUMN scopes" in sql


def test_the_models_carry_the_same_columns() -> None:
    assert "scopes" in ControlPlaneApiKeyRow.__table__.columns
    assert not ControlPlaneApiKeyRow.__table__.columns["scopes"].nullable
    assert "actor_control_plane_api_key_id" in ControlPlaneAuditLogRow.__table__.columns
