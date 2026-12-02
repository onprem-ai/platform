"""Migration 0119: each stored replica event gets its inference service, filled for the
events whose replica a desired or observed row still names, NULL for the rest, and the
column and its index go with the downgrade."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0119_replica_event_service_id.py"
TABLE = "observed_inference_service_replica_events"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0119", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(TABLE)}


def _indexes(connection) -> dict[str, list[str]]:
    return {
        index["name"]: index["column_names"] for index in sa.inspect(connection).get_indexes(TABLE)
    }


def test_existing_events_get_the_service_their_replica_rows_name() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0119_replica_event_service_id",
        "0118_replica_benchmark_image",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            f"CREATE TABLE {TABLE} (event_id TEXT PRIMARY KEY, "
            "inference_service_replica_id TEXT, occurred_at TEXT)"
        )
        connection.exec_driver_sql(
            "CREATE TABLE desired_inference_service_replicas "
            "(inference_service_replica_id TEXT PRIMARY KEY, inference_service_id TEXT)"
        )
        connection.exec_driver_sql(
            "CREATE TABLE observed_inference_service_replica_statuses "
            "(inference_service_replica_id TEXT PRIMARY KEY, inference_service_id TEXT)"
        )
        connection.exec_driver_sql(
            "INSERT INTO desired_inference_service_replicas VALUES ('replica-desired', 'service-a')"
        )
        connection.exec_driver_sql(
            "INSERT INTO observed_inference_service_replica_statuses "
            "VALUES ('replica-observed', 'service-b')"
        )
        for event_id, replica_id in (
            ("e-1", "replica-desired"),
            ("e-2", "replica-observed"),
            ("e-3", "replica-removed"),
            ("e-4", ""),
        ):
            connection.exec_driver_sql(
                f"INSERT INTO {TABLE} VALUES ('{event_id}', '{replica_id}', '2026-11-09')"
            )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            services = dict(
                connection.exec_driver_sql(
                    f"SELECT event_id, inference_service_id FROM {TABLE} ORDER BY event_id"
                ).all()
            )
            assert services == {"e-1": "service-a", "e-2": "service-b", "e-3": None, "e-4": None}
            assert _indexes(connection)[migration.INDEX] == ["inference_service_id", "occurred_at"]
            migration.downgrade()
            assert "inference_service_id" not in _columns(connection)
            assert migration.INDEX not in _indexes(connection)
