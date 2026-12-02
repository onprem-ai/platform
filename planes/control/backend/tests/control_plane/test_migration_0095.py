"""Migration 0095: a hardware product's CUDA compute capabilities as names, and its MIG
profile names. Rendered as PostgreSQL SQL, the way the other migrations are tested."""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0095_hardware_capability_names.py"


def _render(direction: str) -> tuple[object, str]:
    spec = importlib.util.spec_from_file_location("migration_0095", MIGRATION)
    assert spec is not None and spec.loader is not None
    migration = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(migration)
    buffer = io.StringIO()
    context = MigrationContext.configure(
        dialect_name="postgresql", opts={"as_sql": True, "output_buffer": buffer}
    )
    with Operations.context(context):
        getattr(migration, direction)()
    return migration, buffer.getvalue()


def test_the_chain() -> None:
    migration, _ = _render("upgrade")
    assert (migration.revision, migration.down_revision) == (
        "0095_hardware_capability_names",
        "0094_pre_4_4_0_node_rows",
    )


def test_the_two_integers_become_one_name_carried_over_before_they_go() -> None:
    _, sql = _render("upgrade")
    assert "ADD COLUMN nvidia_cuda_compute_capabilities TEXT[]" in sql
    assert "ADD COLUMN nvidia_mig_profiles TEXT[]" in sql
    carried = sql.index("UPDATE hardware_products SET nvidia_cuda_compute_capabilities")
    assert carried < sql.index("DROP COLUMN nvidia_cuda_compute_capability_major")
    assert "nvidia_cuda_compute_capability_major::text || '.' ||" in sql
    columns = Base.metadata.tables["hardware_products"].columns
    assert "nvidia_cuda_compute_capability_major" not in columns
    assert columns["nvidia_cuda_compute_capabilities"].nullable
    assert columns["nvidia_mig_profiles"].nullable


def test_the_downgrade_keeps_the_first_listed_capability() -> None:
    _, sql = _render("downgrade")
    assert "split_part(nvidia_cuda_compute_capabilities[1], '.', 1)::integer" in sql
    assert sql.index("UPDATE hardware_products") < sql.index("DROP COLUMN nvidia_cuda_compute_capabilities")
