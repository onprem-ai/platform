"""Migration 0122: ``deploy_profile_id`` becomes ``deploy_profile_path`` in the four tables
that name a deploy profile, and every value becomes the profile directory's path from the
repository's root; the downgrade writes the ``--``-joined names back."""

import importlib.util
import json
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0122_deploy_profile_path.py"
WHOLE = "___probe___whole"
SUBDIRECTORY = "___probe___sub"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0122", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_tables(connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE model_catalogs (model_catalog_id VARCHAR(64) PRIMARY KEY, git_subdirectory VARCHAR(1024))"
    )
    connection.exec_driver_sql(
        "CREATE TABLE model_catalog_deploy_profiles (model_catalog_id VARCHAR(64) NOT NULL, "
        "deploy_profile_id VARCHAR(1024) NOT NULL, marker_path VARCHAR(1024) NOT NULL, summary JSON, "
        "PRIMARY KEY (model_catalog_id, deploy_profile_id))"
    )
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_services (inference_service_id VARCHAR(64) PRIMARY KEY, "
        "model_catalog_id VARCHAR(64) NOT NULL, deploy_profile_id VARCHAR(1024) NOT NULL)"
    )
    connection.exec_driver_sql(
        "CREATE INDEX ix_desired_inference_services_deploy_profile_id "
        "ON desired_inference_services (deploy_profile_id)"
    )
    for table in ("desired_inference_node_model_weight_requests", "desired_inference_node_model_image_requests"):
        connection.exec_driver_sql(
            f"CREATE TABLE {table} (artifact VARCHAR(64) NOT NULL, model_catalog_id VARCHAR(64) NOT NULL, "
            "deploy_profile_id VARCHAR(1024) NOT NULL, PRIMARY KEY (artifact, model_catalog_id, deploy_profile_id))"
        )


def _seed(connection) -> None:
    connection.exec_driver_sql(
        f"INSERT INTO model_catalogs VALUES ('{WHOLE}', NULL), ('{SUBDIRECTORY}', 'profiles/main')"
    )
    rows = [
        (WHOLE, "rtx6k--qwen3", "rtx6k/qwen3/ai-deploy.yaml", {"id": "rtx6k--qwen3", "display": {"name": "Qwen3"}}),
        (SUBDIRECTORY, "h100--llama", "h100/llama/ai-deploy.yaml", {"id": "h100--llama"}),
        (WHOLE, "ai-deploy", "ai-deploy.yaml", None),
    ]
    for catalog, name, marker, summary in rows:
        connection.execute(
            sa.text("INSERT INTO model_catalog_deploy_profiles VALUES (:c, :n, :m, :s)"),
            {"c": catalog, "n": name, "m": marker, "s": None if summary is None else json.dumps(summary)},
        )
    connection.exec_driver_sql(
        "INSERT INTO desired_inference_services VALUES "
        f"('___probe___a', '{WHOLE}', 'rtx6k--qwen3'), "
        f"('___probe___b', '{SUBDIRECTORY}', 'h100--llama'), "
        # A profile its catalog no longer lists: the old name's parts, below the subdirectory.
        f"('___probe___c', '{SUBDIRECTORY}', 'gone--model')"
    )
    for table in ("desired_inference_node_model_weight_requests", "desired_inference_node_model_image_requests"):
        connection.exec_driver_sql(
            f"INSERT INTO {table} VALUES ('w1', '{WHOLE}', 'rtx6k--qwen3'), ('w2', '{WHOLE}', 'rtx6k--qwen3'), "
            f"('w1', '{SUBDIRECTORY}', 'h100--llama')"
        )


def _names(connection, table: str, column: str) -> list[tuple[str, str]]:
    return sorted(
        tuple(row) for row in connection.exec_driver_sql(f"SELECT model_catalog_id, {column} FROM {table}").all()
    )


def _indexes(connection) -> set[str]:
    return {index["name"] for index in sa.inspect(connection).get_indexes("desired_inference_services")}


def test_the_names_become_repository_paths_and_the_downgrade_writes_them_back() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == ("0122_deploy_profile_path", "0121_api_gateway_retries")
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_tables(connection)
        _seed(connection)
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            assert _names(connection, "model_catalog_deploy_profiles", "deploy_profile_path") == [
                (SUBDIRECTORY, "profiles/main/h100/llama"),
                (WHOLE, "ai-deploy.yaml"),
                (WHOLE, "rtx6k/qwen3"),
            ]
            summaries = dict(
                connection.exec_driver_sql(
                    "SELECT deploy_profile_path, summary FROM model_catalog_deploy_profiles"
                ).all()
            )
            assert json.loads(summaries["rtx6k/qwen3"]) == {"display": {"name": "Qwen3"}}
            assert json.loads(summaries["profiles/main/h100/llama"]) == {}
            assert summaries["ai-deploy.yaml"] is None
            assert _names(connection, "desired_inference_services", "deploy_profile_path") == [
                (SUBDIRECTORY, "profiles/main/gone/model"),
                (SUBDIRECTORY, "profiles/main/h100/llama"),
                (WHOLE, "rtx6k/qwen3"),
            ]
            for table in ("desired_inference_node_model_weight_requests", "desired_inference_node_model_image_requests"):
                assert _names(connection, table, "deploy_profile_path") == [
                    (SUBDIRECTORY, "profiles/main/h100/llama"),
                    (WHOLE, "rtx6k/qwen3"),
                    (WHOLE, "rtx6k/qwen3"),
                ]
            assert _indexes(connection) == {"ix_desired_inference_services_deploy_profile_path"}

            migration.downgrade()
            assert _names(connection, "model_catalog_deploy_profiles", "deploy_profile_id") == [
                (SUBDIRECTORY, "h100--llama"),
                (WHOLE, "ai-deploy"),
                (WHOLE, "rtx6k--qwen3"),
            ]
            restored = dict(
                connection.exec_driver_sql(
                    "SELECT deploy_profile_id, summary FROM model_catalog_deploy_profiles"
                ).all()
            )
            assert json.loads(restored["rtx6k--qwen3"]) == {"id": "rtx6k--qwen3", "display": {"name": "Qwen3"}}
            assert _names(connection, "desired_inference_services", "deploy_profile_id") == [
                (SUBDIRECTORY, "gone--model"),
                (SUBDIRECTORY, "h100--llama"),
                (WHOLE, "rtx6k--qwen3"),
            ]
            assert _indexes(connection) == {"ix_desired_inference_services_deploy_profile_id"}
