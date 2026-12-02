"""Migration 0047 adds the typed columns a deploy's GPU attribute checks read.

Rendered offline as PostgreSQL SQL, the dialect it runs against, and checked against
``Base.metadata``: the upgrade adds exactly the columns and table the models declare,
all empty until each inference node reports, and the downgrade removes them.
"""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0047_gpu_attributes.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0047", MIGRATION_PATH)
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


def test_the_migration_follows_0046() -> None:
    migration = _load_migration()
    assert migration.revision == "0047_gpu_attributes"
    assert migration.down_revision == "0046_replica_vram_removed"


def test_the_upgrade_adds_the_nullable_columns_and_table_the_models_declare() -> None:
    sql = _render("upgrade")
    inference_nodes = Base.metadata.tables["inference_nodes"]
    for column in ("nvidia_driver_version", "nvidia_cuda_version"):
        assert inference_nodes.columns[column].nullable
        assert f"ALTER TABLE inference_nodes ADD COLUMN {column} VARCHAR(64)" in sql
    gpus = Base.metadata.tables["inference_node_gpus"]
    assert set(gpus.columns.keys()) == {"inference_node_id", "gpu_uuid", "compute_capability"}
    assert gpus.columns["compute_capability"].nullable
    assert "CREATE TABLE inference_node_gpus" in sql
    assert "compute_capability VARCHAR(16)," in sql
    assert "CONSTRAINT pk_inference_node_gpus PRIMARY KEY (inference_node_id, gpu_uuid)" in sql
    assert "FOREIGN KEY(inference_node_id) REFERENCES inference_nodes (inference_node_id)" in sql
    # Nothing is filled in: existing inference nodes stay NULL until they next report.
    assert "UPDATE" not in sql
    assert "INSERT" not in sql


def test_the_downgrade_removes_them() -> None:
    sql = _render("downgrade")
    assert "DROP TABLE inference_node_gpus" in sql
    assert "ALTER TABLE inference_nodes DROP COLUMN nvidia_cuda_version" in sql
    assert "ALTER TABLE inference_nodes DROP COLUMN nvidia_driver_version" in sql
