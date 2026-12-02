"""Migration 0051: the inference node addresses, NULL until observed."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0051",
        MIGRATIONS / "0051_inference_node_addresses.py",
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def test_existing_rows_gain_null_addresses_and_downgrade_removes_them() -> None:
    migration = _load_migration()
    assert migration.down_revision == "0050_access_tokens"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE inference_nodes (inference_node_id VARCHAR(36) PRIMARY KEY)"
        )
        connection.exec_driver_sql(
            "CREATE TABLE inference_node_sessions ("
            "inference_node_session_id VARCHAR(36) PRIMARY KEY)"
        )
        connection.exec_driver_sql("INSERT INTO inference_nodes VALUES ('node-1')")
        connection.exec_driver_sql("INSERT INTO inference_node_sessions VALUES ('session-1')")
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()

        assert connection.exec_driver_sql(
            "SELECT observed_public_address, observed_public_address_observed_at "
            "FROM inference_nodes"
        ).one() == (None, None)
        assert connection.exec_driver_sql(
            "SELECT observed_lan_address FROM inference_node_sessions"
        ).one() == (None,)

        with Operations.context(context):
            migration.downgrade()
        assert "observed_public_address" not in _columns(connection, "inference_nodes")
        assert "observed_lan_address" not in _columns(connection, "inference_node_sessions")
