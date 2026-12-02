"""Migration 0094 removes the rows only an inference node before 4.4.0 wrote.

A software update notice without its event id or sequence is deleted and both columns
become NOT NULL; a directories report without the model weights directory is cleared to
NULL, "not reported yet", until the node's next snapshot. Every other row is kept as it
is, and the downgrade lets the columns hold NULL again.
"""

import importlib.util
import json
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0094_pre_4_4_0_node_rows.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0094", MIGRATION_PATH)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _nullable(connection, table: str) -> dict[str, bool]:
    return {
        column["name"]: column["nullable"] for column in sa.inspect(connection).get_columns(table)
    }


def test_the_migration_follows_0092() -> None:
    migration = _load_migration()
    assert migration.revision == "0094_pre_4_4_0_node_rows"
    assert migration.down_revision == "0093_gateway_upstreams"


def test_rows_from_nodes_before_4_4_0_are_removed_and_the_rest_kept() -> None:
    migration = _load_migration()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE software_update_notices ("
            "software_update_notice_id VARCHAR(36) PRIMARY KEY, "
            "event_id VARCHAR(64), event_sequence BIGINT)"
        )
        connection.exec_driver_sql(
            "INSERT INTO software_update_notices VALUES "
            "('___probe___-a', NULL, NULL), "
            "('___probe___-b', '___probe___-event-b', NULL), "
            "('___probe___-c', '___probe___-event-c', 7)"
        )
        connection.exec_driver_sql(
            "CREATE TABLE inference_nodes (inference_node_id VARCHAR(36) PRIMARY KEY, "
            "data_directories JSON)"
        )
        reports = {
            "___probe___-before": {"data_directory": "/srv/___probe___"},
            "___probe___-current": {
                "data_directory": "/srv/___probe___",
                "model_weights_directory": "/srv/___probe___/model-weights",
            },
            "___probe___-never": None,
        }
        for inference_node_id, report in reports.items():
            connection.execute(
                sa.text("INSERT INTO inference_nodes VALUES (:id, :report)"),
                {"id": inference_node_id, "report": None if report is None else json.dumps(report)},
            )

        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()

        assert connection.exec_driver_sql(
            "SELECT software_update_notice_id FROM software_update_notices"
        ).scalars().all() == ["___probe___-c"]
        nullable = _nullable(connection, "software_update_notices")
        assert nullable["event_id"] is False
        assert nullable["event_sequence"] is False
        with pytest.raises(sa.exc.IntegrityError):
            connection.exec_driver_sql(
                "INSERT INTO software_update_notices VALUES ('___probe___-d', NULL, 1)"
            )
        # SQL NULL, not the JSON value null: the cleared report reads like one never sent.
        stored = {
            row[0]: None if row[1] is None else json.loads(row[1])
            for row in connection.exec_driver_sql(
                "SELECT inference_node_id, data_directories FROM inference_nodes"
            )
        }
        assert set(
            connection.exec_driver_sql(
                "SELECT inference_node_id FROM inference_nodes WHERE data_directories IS NULL"
            ).scalars()
        ) == {"___probe___-before", "___probe___-never"}
        assert stored == {
            "___probe___-before": None,
            "___probe___-current": reports["___probe___-current"],
            "___probe___-never": None,
        }

        with Operations.context(MigrationContext.configure(connection)):
            migration.downgrade()
        nullable = _nullable(connection, "software_update_notices")
        assert nullable["event_id"] is True
        assert nullable["event_sequence"] is True
