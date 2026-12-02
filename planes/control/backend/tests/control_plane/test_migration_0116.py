"""Migration 0116: every catalog starts over. Every inference service is undeployed,
every catalog and what named it is removed, the catalogs table takes its git-only
shape with a generated id and an optional name, and the official catalog is the one
catalog left. It cannot be reversed."""

import importlib.util
import uuid
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0116_catalogs_start_over.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0116", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _tables(connection) -> None:
    for statement in (
        "CREATE TABLE desired_inference_service_replicas (inference_service_replica_id VARCHAR(64) "
        "PRIMARY KEY, removal_requested_at TIMESTAMP)",
        "CREATE TABLE desired_inference_service_replica_gpu_assignments (gpu_uuid VARCHAR(64))",
        "CREATE TABLE desired_inference_service_replica_model_weight_directories (d VARCHAR(64))",
        "CREATE TABLE desired_inference_service_replica_model_images (i VARCHAR(64))",
        "CREATE TABLE desired_inference_service_replica_env_file_attachments (p INTEGER)",
        "CREATE TABLE desired_inference_service_replica_pinned_env_files (p INTEGER)",
        "CREATE TABLE desired_inference_service_env_file_attachments (p INTEGER)",
        "CREATE TABLE desired_inference_services (inference_service_id VARCHAR(64) PRIMARY KEY)",
        "CREATE TABLE desired_inference_node_model_weight_requests (model_catalog_id VARCHAR(64), "
        "model_catalog_revision_id VARCHAR(80))",
        "CREATE TABLE desired_inference_node_model_image_requests (model_catalog_id VARCHAR(64), "
        "model_catalog_revision_id VARCHAR(80))",
        "CREATE TABLE model_catalog_deploy_profiles (model_catalog_id VARCHAR(64))",
        "CREATE TABLE model_catalog_revisions (model_catalog_id VARCHAR(64))",
        "CREATE TABLE model_catalogs (model_catalog_id VARCHAR(64) PRIMARY KEY, "
        "display_name VARCHAR(128) NOT NULL, source_type VARCHAR(32) NOT NULL, "
        "source_location VARCHAR(2048), git_ref VARCHAR(255), git_subdirectory VARCHAR(1024), "
        "credential_secret_file VARCHAR(1024), retained_revisions INTEGER NOT NULL, "
        "enabled BOOLEAN NOT NULL, created_at TIMESTAMP NOT NULL, "
        "CONSTRAINT ck_model_catalogs_git_fields CHECK (source_type <> 'x'), "
        "CONSTRAINT ck_model_catalogs_source_type CHECK (source_type IN ('builtin', 'git', 'pushed')))",
    ):
        connection.exec_driver_sql(statement)
    connection.exec_driver_sql("INSERT INTO desired_inference_services VALUES ('___probe___-service')")
    connection.exec_driver_sql(
        "INSERT INTO desired_inference_service_replicas VALUES ('___probe___-running', NULL), "
        "('___probe___-stopping', '2026-11-01 10:00:00')"
    )
    for table in ("desired_inference_node_model_weight_requests", "desired_inference_node_model_image_requests"):
        connection.exec_driver_sql(f"INSERT INTO {table} VALUES ('onprem-ai', 'rev')")
    for table in ("model_catalog_deploy_profiles", "model_catalog_revisions"):
        connection.exec_driver_sql(f"INSERT INTO {table} VALUES ('onprem-ai')")
    connection.exec_driver_sql(
        "INSERT INTO model_catalogs VALUES ('onprem-ai', 'onprem-ai', 'builtin', NULL, NULL, NULL, "
        "NULL, 3, 1, '2026-01-01 00:00:00'), ('dev', 'dev', 'pushed', NULL, NULL, NULL, NULL, 3, 1, "
        "'2026-01-01 00:00:00')"
    )


def test_every_catalog_starts_over_and_the_official_one_is_left() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0116_catalogs_start_over",
        "0115_model_weight_providers",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _tables(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()

        # Every inference service is undeployed: its rows are gone, and the service table
        # takes the snapshot column every new deploy fills.
        assert "deployed_profile_snapshot_digest" in {
            column["name"] for column in sa.inspect(connection).get_columns("desired_inference_services")
        }
        for table in (
            "desired_inference_services",
            "desired_inference_service_replicas",
            "desired_inference_node_model_weight_requests",
            "desired_inference_node_model_image_requests",
            "model_catalog_deploy_profiles",
            "model_catalog_revisions",
        ):
            assert connection.exec_driver_sql(f"SELECT count(*) FROM {table}").scalar() == 0, table

        # A profile's content digest replaces the catalog revision on the download requests.
        for table in ("desired_inference_node_model_weight_requests", "desired_inference_node_model_image_requests"):
            request_columns = {column["name"] for column in sa.inspect(connection).get_columns(table)}
            assert "deploy_profile_digest" in request_columns and "model_catalog_revision_id" not in request_columns
        assert "deploy_profile_digest" in {
            column["name"] for column in sa.inspect(connection).get_columns("model_catalog_deploy_profiles")
        }
        columns = {column["name"] for column in sa.inspect(connection).get_columns("model_catalogs")}
        assert "display_name" not in columns and "source_type" not in columns
        assert "name" in columns
        ((model_catalog_id, name, location, ref, subdirectory, enabled),) = connection.exec_driver_sql(
            "SELECT model_catalog_id, name, source_location, git_ref, git_subdirectory, enabled "
            "FROM model_catalogs"
        ).all()
        assert str(uuid.UUID(model_catalog_id)) == model_catalog_id
        assert name is None
        assert (location, ref, subdirectory) == (
            "https://github.com/onprem-ai/deployment-catalog",
            "main",
            None,
        )
        assert enabled


def test_the_downgrade_says_to_restore_the_save_the_update_took() -> None:
    migration = _load()
    with pytest.raises(NotImplementedError, match="state/database-dumps/"):
        migration.downgrade()
