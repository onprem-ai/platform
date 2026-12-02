"""Migration 0019 adds durable node and per-replica API gateway status."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0019", MIGRATIONS / "0019_add_inference_gateway_status.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_migration_adds_and_removes_gateway_status_columns() -> None:
    migration = _load_migration()
    assert migration.revision == "0019"
    assert migration.down_revision == "0018"
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql("CREATE TABLE inference_nodes (id INTEGER PRIMARY KEY)")
        connection.exec_driver_sql(
            "CREATE TABLE observed_inference_service_replica_statuses (id INTEGER PRIMARY KEY)"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
        assert "inference_gateway_connection" in {
            column["name"] for column in sa.inspect(connection).get_columns("inference_nodes")
        }
        assert "inference_gateway_route" in {
            column["name"]
            for column in sa.inspect(connection).get_columns(
                "observed_inference_service_replica_statuses"
            )
        }
        with Operations.context(context):
            migration.downgrade()
        assert "inference_gateway_connection" not in {
            column["name"] for column in sa.inspect(connection).get_columns("inference_nodes")
        }
