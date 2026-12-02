"""Migration 0066: the session length setting and control plane API key expiry."""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0066_session_length_key_expiry.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0066", MIGRATION_PATH)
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


def test_the_migration_follows_0065() -> None:
    migration = _load_migration()
    assert migration.revision == "0066_session_length_key_expiry"
    assert migration.down_revision == "0065_single_sign_on_settings"


def test_the_upgrade_adds_both_columns_with_their_checks() -> None:
    sql = _render("upgrade")
    assert "ALTER TABLE control_plane_settings ADD COLUMN session_max_age_seconds INTEGER" in sql
    assert "session_max_age_seconds BETWEEN 300 AND 2592000" in sql
    assert "ALTER TABLE control_plane_api_keys ADD COLUMN expires_at TIMESTAMP WITH TIME ZONE" in sql
    assert "expires_at > created_at" in sql
    # Existing keys keep working: the column is nullable and nothing back-fills it.
    assert Base.metadata.tables["control_plane_api_keys"].columns["expires_at"].nullable
    assert "UPDATE control_plane_api_keys" not in sql


def test_the_downgrade_removes_both_columns() -> None:
    sql = _render("downgrade")
    assert "ALTER TABLE control_plane_api_keys DROP COLUMN expires_at" in sql
    assert "ALTER TABLE control_plane_settings DROP COLUMN session_max_age_seconds" in sql
