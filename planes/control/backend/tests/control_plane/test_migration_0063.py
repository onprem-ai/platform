"""Migration 0063 replaces the per-check smoke test results with the failures table."""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0063_smoke_test_failures.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0063", MIGRATION_PATH)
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


def test_the_migration_follows_0062() -> None:
    migration = _load_migration()
    assert migration.revision == "0063_smoke_test_failures"
    assert migration.down_revision == "0062_control_plane_api_keys"


def test_the_upgrade_creates_the_failures_and_drops_the_per_check_results() -> None:
    sql = _render("upgrade")
    assert "CREATE TABLE smoke_test_failures" in sql
    assert "DROP TABLE smoke_test_results" in sql
    for column_name in (
        "smoke_test_failure_retention_days",
        "smoke_test_failure_error_message_max_characters",
        "smoke_test_failure_max_count",
        "smoke_test_failure_max_count_per_routing_model",
    ):
        assert f"ALTER TABLE control_plane_settings ADD COLUMN {column_name} INTEGER" in sql
        assert Base.metadata.tables["control_plane_settings"].columns[column_name].nullable


def test_the_migrated_table_matches_the_model() -> None:
    sql = _render("upgrade")
    table = Base.metadata.tables["smoke_test_failures"]
    for column in table.columns:
        assert column.name in sql
    for index in table.indexes:
        assert index.name is not None and index.name in sql
    assert "smoke_test_results" not in Base.metadata.tables


def test_the_downgrade_restores_the_results_table_and_drops_the_failures() -> None:
    sql = _render("downgrade")
    assert "CREATE TABLE smoke_test_results" in sql
    assert "DROP TABLE smoke_test_failures" in sql
    assert "DROP COLUMN smoke_test_failure_retention_days" in sql
