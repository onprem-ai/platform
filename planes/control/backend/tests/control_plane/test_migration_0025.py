"""Migration 0025 adds the inference node's management-connection column."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0025",
        MIGRATIONS / "0025_add_inference_node_management_connection.py",
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_pre_0025_schema(connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE inference_nodes ("
        "inference_node_id CHAR(32) PRIMARY KEY, "
        "hostname VARCHAR(255) NOT NULL)"
    )
    connection.exec_driver_sql(
        "INSERT INTO inference_nodes VALUES (?, ?)", ("a".ljust(32, "0"), "gpu-1")
    )


def _run(migration, connection, direction) -> None:
    context = MigrationContext.configure(connection)
    with Operations.context(context):
        getattr(migration, direction)()


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def test_upgrade_adds_the_management_connection_column() -> None:
    migration = _load_migration()
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _create_pre_0025_schema(connection)
        _run(migration, connection, "upgrade")
        assert "management_connection" in _columns(connection, "inference_nodes")
        # The existing row survives with the new column NULL.
        row = connection.exec_driver_sql(
            "SELECT hostname, management_connection FROM inference_nodes"
        ).fetchone()
        assert row == ("gpu-1", None)


def test_downgrade_drops_the_management_connection_column() -> None:
    migration = _load_migration()
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _create_pre_0025_schema(connection)
        _run(migration, connection, "upgrade")
        _run(migration, connection, "downgrade")
        assert "management_connection" not in _columns(connection, "inference_nodes")
