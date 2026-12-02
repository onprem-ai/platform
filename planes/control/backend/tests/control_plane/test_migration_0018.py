"""Migration 0018 keeps only the inference node data directory in stored inventory."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"
FILE_NAME = "0018_reduce_inference_node_data_directories.py"


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0018", MIGRATIONS / FILE_NAME)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _stored_directories(connection: sa.Connection) -> dict:
    inference_nodes = sa.table(
        "inference_nodes",
        sa.column("inference_node_id"),
        sa.column("data_directories", sa.JSON()),
    )
    return connection.execute(
        sa.select(inference_nodes.c.data_directories).where(
            inference_nodes.c.inference_node_id == "node-1"
        )
    ).scalar_one()


def test_migration_removes_derived_directory_properties() -> None:
    migration = _load_migration()
    assert migration.revision == "0018"
    assert migration.down_revision == "0017"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE inference_nodes ("
            "inference_node_id VARCHAR(36) NOT NULL PRIMARY KEY, data_directories JSON)"
        )
        connection.execute(
            sa.text(
                "INSERT INTO inference_nodes VALUES (:id, :directories)"
            ),
            {
                "id": "node-1",
                "directories": (
                    '{"data_directory":"/srv/node","database_path":"/srv/node/db",'
                    '"model_weights_directory":"/srv/node/weights",'
                    '"error_report_package_directory":"/srv/node/errors"}'
                ),
            },
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()

        assert _stored_directories(connection) == {"data_directory": "/srv/node"}

        with Operations.context(context):
            migration.downgrade()
        assert _stored_directories(connection) == {
            "data_directory": "/srv/node",
            "database_path": "",
            "model_weights_directory": "",
            "error_report_package_directory": "",
        }
