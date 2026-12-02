"""Migration 0046 drops the replica's requested per-GPU VRAM share.

Rendered offline as PostgreSQL SQL, the dialect it runs against, and checked against
``Base.metadata``: the upgrade drops exactly the column the models no longer declare,
and the downgrade restores it after removing the services it cannot restore a value for.
"""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0046_replica_vram_removed.py"
)
REPLICAS = "desired_inference_service_replicas"


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0046", MIGRATION_PATH)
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


def test_the_migration_follows_0045() -> None:
    migration = _load_migration()
    assert migration.revision == "0046_replica_vram_removed"
    assert migration.down_revision == "0045_deployment_plans"


def test_the_upgrade_drops_the_column_the_models_no_longer_declare() -> None:
    sql = _render("upgrade")
    assert "vram_allocation_bytes" not in Base.metadata.tables[REPLICAS].columns
    assert f"ALTER TABLE {REPLICAS} DROP COLUMN vram_allocation_bytes" in sql
    # Only the column goes: no deployed inference service is removed on the way up.
    assert "DELETE FROM" not in sql


def test_the_downgrade_removes_every_inference_service_before_restoring_the_column() -> None:
    sql = _render("downgrade")
    restored = sql.index(f"ALTER TABLE {REPLICAS} ADD COLUMN vram_allocation_bytes BIGINT NOT NULL")
    deletes = [
        sql.index("DELETE FROM observed_inference_service_replica_statuses"),
        sql.index("DELETE FROM desired_inference_service_replica_gpu_assignments"),
        sql.index("DELETE FROM desired_inference_service_replica_model_weight_directories"),
        sql.index("DELETE FROM desired_inference_service_replica_model_images"),
        sql.index(f"DELETE FROM {REPLICAS}"),
        sql.index("DELETE FROM desired_inference_services"),
    ]
    assert deletes == sorted(deletes)
    assert deletes[-1] < restored
