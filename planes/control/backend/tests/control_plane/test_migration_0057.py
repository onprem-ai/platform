"""Migration 0057 records each replica's VRAM booking and lets a service run several
replicas on one node.

Rendered offline as PostgreSQL SQL, the dialect it runs against, and checked against
``Base.metadata``: every column and constraint it adds is one the models declare, the
one it drops is one they no longer do, and every inference service is removed first,
because their bookings cannot be derived.
"""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0057_gpu_memory_allocation.py"
)
GPU_ASSIGNMENTS = "desired_inference_service_replica_gpu_assignments"
REPLICAS = "desired_inference_service_replicas"
SERVICES = "desired_inference_services"


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0057", MIGRATION_PATH)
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


def _constraint_names(table: str) -> set[str]:
    return {
        constraint.name
        for constraint in Base.metadata.tables[table].constraints
        if isinstance(constraint.name, str)
    }


def test_the_migration_follows_0056() -> None:
    migration = _load_migration()
    assert migration.revision == "0057_gpu_memory_allocation"
    assert migration.down_revision == "0056_audit_log_error_report"


def test_the_upgrade_removes_every_service_before_adding_the_required_columns() -> None:
    sql = _render("upgrade")
    last_delete = sql.index(f"DELETE FROM {SERVICES}")
    first_add = sql.index(f"ALTER TABLE {GPU_ASSIGNMENTS} ADD COLUMN vram_allocated_bytes")
    assert last_delete < first_add
    # Children before parents, so no foreign key refuses a delete.
    deletes = [
        sql.index("DELETE FROM observed_inference_service_replica_statuses"),
        sql.index(f"DELETE FROM {GPU_ASSIGNMENTS}"),
        sql.index("DELETE FROM desired_inference_service_replica_pinned_env_files"),
        sql.index(f"DELETE FROM {REPLICAS}"),
        sql.index(f"DELETE FROM {SERVICES}"),
    ]
    assert deletes == sorted(deletes)


def test_every_added_column_and_constraint_is_one_the_models_declare() -> None:
    sql = _render("upgrade")
    for column, sql_type in (
        ("vram_allocated_bytes", "BIGINT NOT NULL"),
        ("vram_engine_limit_bytes", "BIGINT"),
        ("inference_service_id", "VARCHAR(64) NOT NULL"),
    ):
        assert column in Base.metadata.tables[GPU_ASSIGNMENTS].columns
        assert f"ALTER TABLE {GPU_ASSIGNMENTS} ADD COLUMN {column} {sql_type}" in sql
    assert "deploy_request_id" in Base.metadata.tables[SERVICES].columns
    assert f"ALTER TABLE {SERVICES} ADD COLUMN deploy_request_id UUID NOT NULL" in sql
    for table, name in (
        (GPU_ASSIGNMENTS, "fk_replica_gpu_assignments_service"),
        (SERVICES, "uq_desired_inference_services_deploy_request_id"),
    ):
        assert name in _constraint_names(table)
        assert name in sql
    # Migration 0100 drops this one again: the rule it enforced lives in the deploy
    # code, so a removed replica can keep its booking while the service's new replica
    # books the same GPU.
    assert "uq_replica_gpu_assignments_service_gpu" in sql
    assert "uq_replica_gpu_assignments_service_gpu" not in _constraint_names(GPU_ASSIGNMENTS)


def test_the_one_replica_per_node_constraint_is_dropped() -> None:
    sql = _render("upgrade")
    assert "uq_desired_inference_service_replicas_service_node" not in _constraint_names(REPLICAS)
    assert (
        f"ALTER TABLE {REPLICAS} DROP CONSTRAINT "
        "uq_desired_inference_service_replicas_service_node"
    ) in sql


def test_the_downgrade_removes_every_service_before_restoring_the_constraint() -> None:
    sql = _render("downgrade")
    assert sql.index(f"DELETE FROM {SERVICES}") < sql.index(
        "ADD CONSTRAINT uq_desired_inference_service_replicas_service_node"
    )
    assert f"ALTER TABLE {GPU_ASSIGNMENTS} DROP COLUMN vram_allocated_bytes" in sql
