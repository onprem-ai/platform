"""Migration 0127: a stored directories report names the cached file set directory. The
key is renamed and the path kept; a report without it, and a node that never reported,
are left as they are; the downgrade renames it back."""

import importlib.util
import json
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0127_cached_file_set_directory.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0127", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _reports(connection) -> dict[str, object]:
    return {
        row[0]: None if row[1] is None else json.loads(row[1])
        for row in connection.exec_driver_sql("SELECT inference_node_id, data_directories FROM inference_nodes")
    }


def test_the_migration_follows_0126() -> None:
    migration = _load()
    assert migration.revision == "0127_cached_file_set_directory"
    assert migration.down_revision == "0126_cached_file_sets"


def test_the_report_key_is_renamed_and_the_path_kept() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE inference_nodes (inference_node_id VARCHAR(36) PRIMARY KEY, data_directories JSON)"
        )
        before = {
            "___probe___-reported": {
                "data_directory": "/srv/___probe___",
                "model_weights_directory": "/srv/___probe___/model-weights",
            },
            "___probe___-data-only": {"data_directory": "/srv/___probe___"},
            "___probe___-never": None,
        }
        for inference_node_id, report in before.items():
            connection.execute(
                sa.text("INSERT INTO inference_nodes VALUES (:id, :report)"),
                {"id": inference_node_id, "report": None if report is None else json.dumps(report)},
            )
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        assert _reports(connection) == {
            "___probe___-reported": {
                "data_directory": "/srv/___probe___",
                "cached_file_set_directory": "/srv/___probe___/model-weights",
            },
            "___probe___-data-only": {"data_directory": "/srv/___probe___"},
            "___probe___-never": None,
        }
        with Operations.context(MigrationContext.configure(connection)):
            migration.downgrade()
        assert _reports(connection) == before
