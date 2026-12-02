"""Migration 0112 gives env files their full filename and a usage, and lets a replica
mount one at a container path.

Rendered offline as PostgreSQL SQL: the upgrade appends ``.env`` to every existing
name (the filename its plans already rendered), adds the usage with every existing env
file as ``variables``, and adds the nullable container paths with their check
constraints; the downgrade refuses while the older schema cannot hold an env file.
"""

import importlib.util
import io
from pathlib import Path

import pytest
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0112_env_file_usage_and_mounts.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0112", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _render_upgrade() -> str:
    migration = _load_migration()
    buffer = io.StringIO()
    context = MigrationContext.configure(
        dialect_name="postgresql", opts={"as_sql": True, "output_buffer": buffer}
    )
    with Operations.context(context):
        migration.upgrade()
    return buffer.getvalue()


def test_the_migration_follows_0111() -> None:
    migration = _load_migration()
    assert migration.revision == "0112_env_file_usage_and_mounts"
    assert migration.down_revision == "0111_users_password_changed_at"


def test_the_upgrade_keeps_every_existing_filename_and_usage() -> None:
    sql = _render_upgrade()

    assert "ALTER TABLE env_files ALTER COLUMN env_file_name TYPE VARCHAR(128)" in sql
    assert "UPDATE env_files SET env_file_name = env_file_name || '.env'" in sql
    assert "ADD COLUMN env_file_usage VARCHAR(16) DEFAULT 'variables' NOT NULL" in sql
    assert "CHECK (env_file_usage IN ('variables', 'mounted'))" in sql
    for table_name in (
        "desired_inference_service_replica_env_file_attachments",
        "desired_inference_service_replica_pinned_env_files",
    ):
        assert f"ALTER TABLE {table_name} ADD COLUMN container_path VARCHAR(512)" in sql
    assert sql.count("CHECK (container_path IS NULL OR container_path LIKE '/%%')") == 2


def test_the_models_declare_what_the_upgrade_adds() -> None:
    tables = Base.metadata.tables
    assert tables["env_files"].columns["env_file_name"].type.length == 128
    assert tables["env_files"].columns["env_file_usage"].type.length == 16
    for table_name in (
        "desired_inference_service_replica_env_file_attachments",
        "desired_inference_service_replica_pinned_env_files",
    ):
        assert tables[table_name].columns["container_path"].nullable
    assert (
        tables["desired_inference_service_replica_pinned_env_files"]
        .columns["env_file_name_as_rendered"]
        .type.length
        == 128
    )


def test_the_downgrade_refuses_while_an_env_file_needs_the_new_schema() -> None:
    migration = _load_migration()

    class _Connection:
        def scalar(self, _statement):
            return 2

    with pytest.MonkeyPatch.context() as monkeypatch:
        monkeypatch.setattr(migration.op, "get_bind", lambda: _Connection())
        with pytest.raises(RuntimeError, match="2 env file\\(s\\) are mounted env files"):
            migration.downgrade()
