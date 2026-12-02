"""Migration 0045 moves replicas onto deployment plans.

The migration drops a NOT NULL column and adds NOT NULL foreign keys, which SQLite
cannot apply in place, so it is rendered offline as PostgreSQL SQL -- the dialect it
runs against -- and the rendering is checked against ``Base.metadata``: every table,
column, and index the models declare for the plan tables exists in the upgrade, and
the downgrade removes them again.
"""

import importlib.util
import io
import re
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0045_deployment_plans.py"
)
NEW_TABLES = (
    "deployment_plans",
    "deployment_plan_files",
    "desired_inference_service_replica_gpu_assignments",
    "desired_inference_service_replica_model_weight_directories",
    "desired_inference_service_replica_model_images",
    "inference_node_deployment_plan_format_versions",
)
NEW_REPLICA_COLUMNS = ("deployment_plan_digest", "restarted_at")
# Added here and dropped again by 0046, so the models no longer declare it.
DROPPED_BY_0046 = "vram_allocation_bytes"
# Added to the GPU assignments by 0057, so the models declare them and this migration
# does not create them.
# Tables migration 0126 renames, by the name this migration created, and the columns it
# renames there.
RENAMED_BY_0126 = {
    "desired_inference_service_replica_model_weight_directories": (
        "desired_inference_service_replica_cached_file_set_mounts"
    ),
}
COLUMNS_RENAMED_BY_0126 = {"cached_file_set_path": "model_weight_directory"}
ADDED_BY_0057 = {
    "desired_inference_service_replica_gpu_assignments": {
        "inference_service_id",
        "vram_allocated_bytes",
        "vram_engine_limit_bytes",
    }
}


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0045", MIGRATION_PATH)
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


def _created_columns(sql: str, table: str) -> set[str]:
    match = re.search(rf"CREATE TABLE {table} \((?P<body>.*?)\n\);", sql, re.DOTALL)
    assert match is not None, f"the upgrade does not create {table}"
    return {
        line.split()[0]
        for line in match["body"].splitlines()
        if line.strip()
        and not line.strip().startswith(("PRIMARY", "UNIQUE", "FOREIGN", "CONSTRAINT"))
    }


def test_the_migration_follows_0044() -> None:
    migration = _load_migration()
    assert migration.revision == "0045_deployment_plans"
    assert migration.down_revision == "0044_audit_actor_null"


def test_the_upgrade_creates_every_plan_table_with_the_model_columns() -> None:
    sql = _render("upgrade")
    for table in NEW_TABLES:
        model_columns = {
            COLUMNS_RENAMED_BY_0126.get(column.name, column.name)
            for column in Base.metadata.tables[RENAMED_BY_0126.get(table, table)].columns
        }
        model_columns -= ADDED_BY_0057.get(table, set())
        assert _created_columns(sql, table) == model_columns, table


def test_the_upgrade_replaces_the_stored_spec_with_the_plan_columns() -> None:
    sql = _render("upgrade")
    assert "ALTER TABLE desired_inference_service_replicas DROP COLUMN spec" in sql
    model_columns = {
        column.name
        for column in Base.metadata.tables["desired_inference_service_replicas"].columns
    }
    assert "spec" not in model_columns
    for column in NEW_REPLICA_COLUMNS:
        assert column in model_columns
        assert f"ALTER TABLE desired_inference_service_replicas ADD COLUMN {column}" in sql
    assert (
        f"ALTER TABLE desired_inference_service_replicas ADD COLUMN {DROPPED_BY_0046}" in sql
    )
    assert "ALTER TABLE desired_inference_services ADD COLUMN model_catalog_revision_id" in sql


def test_the_upgrade_creates_every_index_the_plan_columns_declare() -> None:
    sql = _render("upgrade")
    replicas = Base.metadata.tables["desired_inference_service_replicas"]
    plan_column_indexes = [
        index
        for index in replicas.indexes
        if {column.name for column in index.columns} <= set(NEW_REPLICA_COLUMNS)
    ]
    assert plan_column_indexes
    for index in plan_column_indexes:
        columns = ", ".join(column.name for column in index.columns)
        assert f"CREATE INDEX {index.name} ON {replicas.name} ({columns})" in sql, index.name
    for table in NEW_TABLES:
        for index in Base.metadata.tables[RENAMED_BY_0126.get(table, table)].indexes:
            columns = ", ".join(column.name for column in index.columns)
            assert f"CREATE INDEX {index.name} ON {table} ({columns})" in sql, index.name


def test_the_upgrade_removes_every_inference_service_before_changing_the_schema() -> None:
    sql = _render("upgrade")
    deletes = [
        sql.index("DELETE FROM observed_inference_service_replica_statuses"),
        sql.index("DELETE FROM desired_inference_service_replicas"),
        sql.index("DELETE FROM desired_inference_services"),
    ]
    assert deletes == sorted(deletes)
    assert deletes[-1] < sql.index("CREATE TABLE deployment_plans")


def test_the_downgrade_is_real() -> None:
    sql = _render("downgrade")
    for table in NEW_TABLES:
        assert f"DROP TABLE {table}" in sql
    assert "DROP INDEX ix_desired_inference_service_replicas_deployment_plan_digest" in sql
    for column in NEW_REPLICA_COLUMNS:
        assert f"ALTER TABLE desired_inference_service_replicas DROP COLUMN {column}" in sql
    assert "ALTER TABLE desired_inference_service_replicas ADD COLUMN spec JSONB" in sql
