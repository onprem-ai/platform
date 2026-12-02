"""Migration 0013 renames the events table's ``failure_bundle_id`` to ``error_report_id``.

The rename runs through ``batch_alter_table`` so it works on SQLite (which recreates the
table) and PostgreSQL (plain ALTER) alike; rows keep their values, and the downgrade is
the exact reverse.
"""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0013_rename_failure_bundle_id_to_error_report_id.py"
)
TABLE = "observed_inference_service_replica_events"


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0013", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


INFERENCE_NODES_TABLE = "inference_nodes"
PK_NAME = "pk_observed_inference_service_replica_events"
FK_NAME = "fk_observed_inference_service_replica_events_inference_node_id_inference_nodes"
INDEX_NAME = "ix_observed_inference_service_replica_events_node_sequence"


def _columns(connection: sa.Connection) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(TABLE)}


def _assert_constraints_survive(connection: sa.Connection) -> None:
    """The events table carries a real FK, a named PK and a composite index in
    production (control_plane.models.ObservedInferenceServiceReplicaEventRow); a batch
    rename that recreates the SQLite table must not silently drop any of them.
    """
    inspector = sa.inspect(connection)

    indexes = {index["name"]: index for index in inspector.get_indexes(TABLE)}
    assert INDEX_NAME in indexes, indexes
    assert indexes[INDEX_NAME]["column_names"] == ["inference_node_id", "event_sequence"]

    foreign_keys = inspector.get_foreign_keys(TABLE)
    assert len(foreign_keys) == 1, foreign_keys
    assert foreign_keys[0]["referred_table"] == INFERENCE_NODES_TABLE
    assert foreign_keys[0]["referred_columns"] == ["inference_node_id"]
    assert foreign_keys[0]["constrained_columns"] == ["inference_node_id"]

    pk = inspector.get_pk_constraint(TABLE)
    assert pk["name"] == PK_NAME, pk
    assert pk["constrained_columns"] == ["event_id"]


def test_migration_renames_the_column_keeps_rows_and_reverses() -> None:
    migration = _load_migration()
    assert migration.revision == "0013"
    assert migration.down_revision == "0012"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            f'CREATE TABLE "{INFERENCE_NODES_TABLE}" ('
            "inference_node_id VARCHAR(36) NOT NULL PRIMARY KEY)"
        )
        connection.exec_driver_sql(
            f'INSERT INTO "{INFERENCE_NODES_TABLE}" VALUES (\'node-1\')'
        )
        connection.exec_driver_sql(
            f'CREATE TABLE "{TABLE}" ('
            "event_id VARCHAR(64) NOT NULL, "
            "inference_node_id VARCHAR(36) NOT NULL, "
            "event_sequence BIGINT NOT NULL, "
            "kind VARCHAR(64) NOT NULL, "
            "failure_bundle_id VARCHAR(64), "
            "received_at DATETIME NOT NULL, "
            f"CONSTRAINT {PK_NAME} PRIMARY KEY (event_id), "
            f"CONSTRAINT {FK_NAME} FOREIGN KEY(inference_node_id) "
            f'REFERENCES "{INFERENCE_NODES_TABLE}" (inference_node_id)'
            ")"
        )
        connection.exec_driver_sql(
            f"CREATE INDEX {INDEX_NAME} "
            f'ON "{TABLE}" (inference_node_id, event_sequence)'
        )
        connection.exec_driver_sql(
            f'INSERT INTO "{TABLE}" VALUES '
            "('e1', 'node-1', 1, 'phase-changed', 'report-9', '2026-09-06 10:00:00'), "
            "('e2', 'node-1', 2, 'phase-changed', NULL, '2026-09-06 10:00:01')"
        )
        context = MigrationContext.configure(connection)

        with Operations.context(context):
            migration.upgrade()
        assert "error_report_id" in _columns(connection)
        assert "failure_bundle_id" not in _columns(connection)
        values = connection.exec_driver_sql(
            f'SELECT event_id, error_report_id FROM "{TABLE}" ORDER BY event_id'
        ).all()
        assert values == [("e1", "report-9"), ("e2", None)]
        _assert_constraints_survive(connection)

        with Operations.context(context):
            migration.downgrade()
        assert "failure_bundle_id" in _columns(connection)
        assert "error_report_id" not in _columns(connection)
        values = connection.exec_driver_sql(
            f'SELECT event_id, failure_bundle_id FROM "{TABLE}" ORDER BY event_id'
        ).all()
        assert values == [("e1", "report-9"), ("e2", None)]
        _assert_constraints_survive(connection)
