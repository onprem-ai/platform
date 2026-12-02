"""Migration 0067 gives audit records the routing model their action touched."""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0067_audit_routing_model_id.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0067", MIGRATION_PATH)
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


def test_the_migration_follows_0066() -> None:
    migration = _load_migration()
    assert migration.revision == "0067_audit_routing_model_id"
    assert migration.down_revision == "0066_session_length_key_expiry"


def test_the_upgrade_adds_the_column_and_its_index_as_the_model_declares() -> None:
    sql = _render("upgrade")
    column = Base.metadata.tables["control_plane_audit_log"].columns["routing_model_id"]
    assert column.nullable
    assert "ALTER TABLE control_plane_audit_log ADD COLUMN routing_model_id VARCHAR(255)" in sql
    assert "CREATE INDEX ix_audit_log_routing_model ON control_plane_audit_log" in sql
    index_names = {
        index.name for index in Base.metadata.tables["control_plane_audit_log"].indexes
    }
    assert "ix_audit_log_routing_model" in index_names


def test_the_backfill_reads_only_what_the_records_state() -> None:
    """Restarts and undeploys from their own parameters; deploys through their service,
    only while it still exists -- a deploy whose service is gone stays NULL."""
    sql = _render("upgrade")
    assert "parameters ->> 'routing_model_id'" in sql
    assert "'inference-service-replica.restart', 'inference-service.undeploy'" in sql
    assert "FROM desired_inference_services AS service" in sql
    assert "audit.action = 'inference-service.deploy'" in sql


def test_the_downgrade_drops_the_index_and_the_column() -> None:
    sql = _render("downgrade")
    assert "DROP INDEX ix_audit_log_routing_model" in sql
    assert "ALTER TABLE control_plane_audit_log DROP COLUMN routing_model_id" in sql
