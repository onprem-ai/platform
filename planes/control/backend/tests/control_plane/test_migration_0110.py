"""Migration 0110: both deploy profile request tables rename
``deploy_profile_display_name_subtitle`` to ``deploy_profile_display_subtitle`` and keep
its values, and every stored listing summary moves its card fields into a ``display``
object with the marker's own keys. The downgrade reverses both."""

import importlib.util
import json
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0110_deploy_profile_display_subtitle.py"
)
FLAT_SUMMARY = {
    "id": "rtx6k--___probe___",
    "name": "___probe___ Model",
    "display_name_subtitle": "NVFP4 · MTP",
    "description": "A ___probe___ profile.",
    "logo": "qwen.svg",
    "maturity": "stable",
    "tested_on": ["nvidia-rtx-pro-6000-blackwell"],
}
REQUEST_TABLES = (
    "desired_inference_node_model_weight_requests",
    "desired_inference_node_model_image_requests",
)


def _load():
    spec = importlib.util.spec_from_file_location("migration_0110", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def _stored_summaries(connection) -> dict[str, object]:
    return {
        deploy_profile_id: None if summary is None else json.loads(summary)
        for deploy_profile_id, summary in connection.exec_driver_sql(
            "SELECT deploy_profile_id, summary FROM model_catalog_deploy_profiles"
        ).all()
    }


def test_the_column_is_renamed_the_summaries_nest_and_the_downgrade_reverses_both() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0110_profile_display_subtitle",
        "0109_model_weights_cache_key",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        for table in REQUEST_TABLES:
            connection.exec_driver_sql(
                f"CREATE TABLE {table} (deploy_profile_id VARCHAR(255) PRIMARY KEY, "
                "deploy_profile_display_name VARCHAR(255), "
                "deploy_profile_display_name_subtitle VARCHAR(255))"
            )
            connection.exec_driver_sql(
                f"INSERT INTO {table} VALUES ('___probe___profile', 'Probe', 'NVFP4 · MTP')"
            )
        connection.exec_driver_sql(
            "CREATE TABLE model_catalog_deploy_profiles (model_catalog_id VARCHAR(64), "
            "deploy_profile_id VARCHAR(255), summary JSON, "
            "PRIMARY KEY (model_catalog_id, deploy_profile_id))"
        )
        connection.exec_driver_sql(
            "INSERT INTO model_catalog_deploy_profiles VALUES (?, ?, ?)",
            ("___probe___catalog", "rtx6k--___probe___", json.dumps(FLAT_SUMMARY)),
        )
        connection.exec_driver_sql(
            "INSERT INTO model_catalog_deploy_profiles VALUES (?, ?, NULL)",
            ("___probe___catalog", "rtx6k--___probe___-invalid"),
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            for table in REQUEST_TABLES:
                columns = _columns(connection, table)
                assert "deploy_profile_display_subtitle" in columns
                assert "deploy_profile_display_name_subtitle" not in columns
                assert connection.exec_driver_sql(
                    f"SELECT deploy_profile_display_name, deploy_profile_display_subtitle "
                    f"FROM {table}"
                ).one() == ("Probe", "NVFP4 · MTP")

            # The card fields under the marker's own keys; the author, which a stored
            # summary never held, is NULL until the catalog is imported again.
            assert _stored_summaries(connection) == {
                "rtx6k--___probe___": {
                    "id": "rtx6k--___probe___",
                    "tested_on": ["nvidia-rtx-pro-6000-blackwell"],
                    "display": {
                        "name": "___probe___ Model",
                        "subtitle": "NVFP4 · MTP",
                        "logo": "qwen.svg",
                        "short_description": "A ___probe___ profile.",
                        "maturity": "stable",
                        "author": None,
                    },
                },
                "rtx6k--___probe___-invalid": None,
            }

            migration.downgrade()
            assert _stored_summaries(connection) == {
                "rtx6k--___probe___": FLAT_SUMMARY,
                "rtx6k--___probe___-invalid": None,
            }
            for table in REQUEST_TABLES:
                columns = _columns(connection, table)
                assert "deploy_profile_display_name_subtitle" in columns
                assert "deploy_profile_display_subtitle" not in columns
                assert connection.exec_driver_sql(
                    f"SELECT deploy_profile_display_name_subtitle FROM {table}"
                ).one() == ("NVFP4 · MTP",)
