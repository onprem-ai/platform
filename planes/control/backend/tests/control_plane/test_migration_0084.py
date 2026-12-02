"""Migration 0084: git catalogs' fields bound to the git source, and the revision a
catalog's source offers.

Rendered as PostgreSQL SQL, the way the other migrations are tested.
"""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0084_catalog_git_sources.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0084", MIGRATION_PATH)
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


def test_the_migration_follows_0083() -> None:
    migration = _load_migration()
    assert migration.revision == "0084_catalog_git_sources"
    assert migration.down_revision == "0083_user_roles"


def test_the_upgrade_adds_the_offered_revision_and_the_check_outcome() -> None:
    sql = _render("upgrade")
    for column in (
        "available_model_catalog_revision_id VARCHAR(80)",
        "available_checked_at TIMESTAMP WITH TIME ZONE",
        "last_check_status VARCHAR(32)",
        "last_check_reason TEXT",
    ):
        assert f"ALTER TABLE model_catalogs ADD COLUMN {column}" in sql
    assert "last_check_status IN ('ok', 'failed')" in sql
    table = Base.metadata.tables["model_catalogs"]
    for column in (
        "available_model_catalog_revision_id",
        "available_checked_at",
        "last_check_status",
        "last_check_reason",
    ):
        assert table.columns[column].nullable


def test_the_git_fields_belong_to_a_git_catalog_and_a_git_catalog_names_both() -> None:
    sql = _render("upgrade")
    assert "ck_model_catalogs_git_fields" in sql
    assert "source_type = 'git' AND source_location IS NOT NULL AND git_ref IS NOT NULL" in sql
    assert "credential_secret_file IS NULL" in sql


def test_the_downgrade_removes_exactly_what_the_upgrade_added() -> None:
    sql = _render("downgrade")
    assert "DROP CONSTRAINT ck_model_catalogs_git_fields" in sql
    assert "DROP CONSTRAINT ck_model_catalogs_last_check_status" in sql
    for column in (
        "available_model_catalog_revision_id",
        "available_checked_at",
        "last_check_status",
        "last_check_reason",
    ):
        assert f"ALTER TABLE model_catalogs DROP COLUMN {column}" in sql
