"""Migration 0048 adds the env file tables and the attachments and pins that name them.

Rendered offline as PostgreSQL SQL, the dialect it runs against, and checked against
``Base.metadata``: the upgrade creates exactly the tables and columns the models
declare, with every index name inside PostgreSQL's 63-character limit, and the
downgrade removes them.
"""

import importlib.util
import io
import re
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = Path(__file__).resolve().parents[2] / "migrations/versions/0048_env_files.py"

ENV_FILE_TABLES = (
    "env_files",
    "env_file_versions",
    "env_file_version_variable_names",
    "desired_inference_service_env_file_attachments",
    "desired_inference_service_replica_env_file_attachments",
    "desired_inference_service_replica_pinned_env_files",
)


ADDED_BY_0112 = {
    "env_files": {"env_file_usage"},
    "desired_inference_service_replica_env_file_attachments": {"container_path"},
    "desired_inference_service_replica_pinned_env_files": {"container_path"},
}


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0048", MIGRATION_PATH)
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


def test_the_migration_follows_0047() -> None:
    migration = _load_migration()
    assert migration.revision == "0048_env_files"
    assert migration.down_revision == "0047_gpu_attributes"


def test_the_upgrade_creates_the_tables_and_columns_the_models_declare() -> None:
    sql = _render("upgrade")
    for table_name in ENV_FILE_TABLES:
        create_table = re.search(rf"CREATE TABLE {table_name} \((.*?)\n\);", sql, re.DOTALL)
        assert create_table is not None, table_name
        rendered_columns = {
            line.strip().split(" ", 1)[0]
            for line in create_table.group(1).splitlines()
            if line.strip()
            and not line.strip().startswith(("PRIMARY", "CONSTRAINT", "FOREIGN", "UNIQUE"))
        }
        # Migration 0112 adds the env file usage and the mounts' container paths.
        assert rendered_columns | ADDED_BY_0112.get(table_name, set()) == set(
            Base.metadata.tables[table_name].columns.keys()
        )
    assert "encrypted_env_file_bytes TEXT," in sql
    assert "env_file_sha256 VARCHAR(64) NOT NULL" in sql
    assert (
        "CONSTRAINT uq_env_file_versions_env_file_version_number "
        "UNIQUE (env_file_id, env_file_version_number)"
    ) in sql
    assert "CREATE UNIQUE INDEX ix_env_files_env_file_name ON env_files (env_file_name)" in sql


def test_every_index_the_models_declare_is_created_under_the_same_short_name() -> None:
    sql = _render("upgrade")
    for table_name in ENV_FILE_TABLES:
        for index in Base.metadata.tables[table_name].indexes:
            assert index.name is not None
            assert len(index.name) <= 63, index.name
            assert f"INDEX {index.name} ON {table_name}" in sql


def test_the_downgrade_drops_every_table() -> None:
    sql = _render("downgrade")
    for table_name in ENV_FILE_TABLES:
        assert f"DROP TABLE {table_name};" in sql
