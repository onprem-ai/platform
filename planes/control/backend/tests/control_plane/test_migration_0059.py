"""Migration 0059 creates the hardware catalog's index tables as the models declare them."""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0059_hardware_catalog.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0059", MIGRATION_PATH)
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


def test_the_migration_follows_0058() -> None:
    migration = _load_migration()
    assert migration.revision == "0059_hardware_catalog"
    assert migration.down_revision == "0058_model_artifact_requests"


#: The columns migration 0095 replaced: the two integers became
#: ``nvidia_cuda_compute_capabilities`` (``test_migration_0095.py``), and
#: ``nvidia_mig_profiles`` was added there.
_REPLACED_BY_0095 = {
    "hardware_products": {"nvidia_cuda_compute_capabilities", "nvidia_mig_profiles"},
}


def test_every_created_column_is_one_the_models_declare() -> None:
    sql = _render("upgrade")
    for table in ("hardware_products", "hardware_product_driver_names"):
        assert f"CREATE TABLE {table}" in sql
        created = sql.split(f"CREATE TABLE {table}")[1].split(";")[0]
        for column in Base.metadata.tables[table].columns:
            if column.name in _REPLACED_BY_0095.get(table, set()):
                continue
            assert column.name in created, column.name


def test_the_downgrade_drops_both_tables() -> None:
    sql = _render("downgrade")
    assert "DROP TABLE hardware_product_driver_names" in sql
    assert "DROP TABLE hardware_products" in sql
