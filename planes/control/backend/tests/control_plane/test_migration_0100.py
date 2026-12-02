"""Migration 0100 adds a replica's removal moment and moves the one-replica-per-GPU
rule of a service out of the database."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"

_INDEX_TABLES = (
    "desired_inference_service_replica_model_weight_directories",
    "desired_inference_service_replica_model_images",
    "desired_inference_service_replica_env_file_attachments",
    "desired_inference_service_replica_pinned_env_files",
)
_SERVICE_TABLES = (
    "desired_inference_services",
    "desired_inference_service_env_file_attachments",
)


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0100", MIGRATIONS / "0100_replica_removal_requested.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _unique_constraints(connection, table: str) -> set[str]:
    return {
        constraint["name"]
        for constraint in sa.inspect(connection).get_unique_constraints(table)
        if constraint["name"]
    }


def _create_tables(connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_service_replicas ("
        "inference_service_replica_id VARCHAR(64) PRIMARY KEY, "
        "inference_service_id VARCHAR(64), inference_node_id VARCHAR(32))"
    )
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_service_replica_gpu_assignments ("
        "inference_service_replica_id VARCHAR(64), gpu_uuid VARCHAR(64), "
        "inference_service_id VARCHAR(64), inference_node_id VARCHAR(32), "
        "PRIMARY KEY (inference_service_replica_id, gpu_uuid), "
        "CONSTRAINT uq_replica_gpu_assignments_service_gpu "
        "UNIQUE (inference_service_id, inference_node_id, gpu_uuid))"
    )
    for table in _INDEX_TABLES:
        connection.exec_driver_sql(
            f"CREATE TABLE {table} (inference_service_replica_id VARCHAR(64))"
        )
    for table in _SERVICE_TABLES:
        connection.exec_driver_sql(f"CREATE TABLE {table} (inference_service_id VARCHAR(64))")


def test_the_column_comes_and_the_service_gpu_constraint_goes_and_back() -> None:
    migration = _load_migration()
    assert migration.down_revision == "0099_inference_gateway_routes"
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_tables(connection)
        connection.exec_driver_sql(
            "INSERT INTO desired_inference_service_replicas VALUES "
            "('___probe___wanted', '___probe___svc', 'n1')"
        )
        connection.exec_driver_sql(
            "INSERT INTO desired_inference_service_replica_gpu_assignments VALUES "
            "('___probe___wanted', 'GPU-a', '___probe___svc', 'n1')"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
        columns = {
            column["name"]
            for column in sa.inspect(connection).get_columns("desired_inference_service_replicas")
        }
        assert "removal_requested_at" in columns
        assert "uq_replica_gpu_assignments_service_gpu" not in _unique_constraints(
            connection, "desired_inference_service_replica_gpu_assignments"
        )
        # A removed replica and the service's new one book the same GPU: allowed now.
        connection.exec_driver_sql(
            "UPDATE desired_inference_service_replicas SET removal_requested_at = "
            "'2026-10-26 10:00:00'"
        )
        connection.exec_driver_sql(
            "INSERT INTO desired_inference_service_replicas VALUES "
            "('___probe___new', '___probe___svc', 'n1', NULL)"
        )
        connection.exec_driver_sql(
            "INSERT INTO desired_inference_service_replica_gpu_assignments VALUES "
            "('___probe___new', 'GPU-a', '___probe___svc', 'n1')"
        )
        for table in _INDEX_TABLES:
            connection.exec_driver_sql(f"INSERT INTO {table} VALUES ('___probe___wanted')")
        # A second service being undeployed: its only replica is removed.
        connection.exec_driver_sql(
            "INSERT INTO desired_inference_service_replicas VALUES "
            "('___probe___leaving', '___probe___undeploying', 'n1', '2026-10-26 10:00:00')"
        )
        for table in _SERVICE_TABLES:
            connection.exec_driver_sql(f"INSERT INTO {table} VALUES ('___probe___svc')")
            connection.exec_driver_sql(f"INSERT INTO {table} VALUES ('___probe___undeploying')")

        with Operations.context(context):
            migration.downgrade()
        # The removed replica goes with every row that points at it, so the constraint
        # comes back over rows that keep it.
        assert connection.exec_driver_sql(
            "SELECT inference_service_replica_id FROM desired_inference_service_replicas"
        ).scalars().all() == ["___probe___new"]
        assert connection.exec_driver_sql(
            "SELECT inference_service_replica_id FROM "
            "desired_inference_service_replica_gpu_assignments"
        ).scalars().all() == ["___probe___new"]
        for table in _INDEX_TABLES:
            assert connection.exec_driver_sql(f"SELECT COUNT(*) FROM {table}").scalar() == 0
        # The service that waited only for removed replicas goes with them; the one
        # that keeps a replica stays.
        for table in _SERVICE_TABLES:
            assert connection.exec_driver_sql(
                f"SELECT inference_service_id FROM {table}"
            ).scalars().all() == ["___probe___svc"]
        assert "uq_replica_gpu_assignments_service_gpu" in _unique_constraints(
            connection, "desired_inference_service_replica_gpu_assignments"
        )
