"""Migration 0024 converges databases that applied the pre-rename migrations."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0024", MIGRATIONS / "0024_converge_pre_rename_databases.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_pre_rename_schema(connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE control_plane_settings ("
        "singleton_key INTEGER PRIMARY KEY, "
        "timezone VARCHAR(128) NOT NULL, "
        "ai_gateway_public_url VARCHAR(2048))"
    )
    connection.exec_driver_sql(
        "INSERT INTO control_plane_settings VALUES (1, 'UTC', 'https://gateway.example.com')"
    )
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_node_model_images ("
        "inference_node_id CHAR(32) NOT NULL, "
        "model_image_id VARCHAR(512) NOT NULL, "
        "catalog_config_id VARCHAR(255) NOT NULL)"
    )
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_node_model_weights ("
        "inference_node_id CHAR(32) NOT NULL, "
        "provider VARCHAR(64) NOT NULL, "
        "model_weights_cache_key VARCHAR(255) NOT NULL, "
        "catalog_config_id VARCHAR(255) NOT NULL)"
    )
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_services ("
        "inference_service_id VARCHAR(64) NOT NULL PRIMARY KEY, "
        "catalog_config_id VARCHAR(255) NOT NULL, "
        "requested_at TIMESTAMP NOT NULL, "
        "requested_by_user_id CHAR(32), "
        "CONSTRAINT uq_desired_inference_services_catalog_config_id "
        "UNIQUE (catalog_config_id))"
    )
    connection.exec_driver_sql(
        "INSERT INTO desired_inference_services VALUES "
        "('service-1', 'profile-1', '2026-09-14 12:00:00', NULL)"
    )


def _create_current_schema(connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE control_plane_settings ("
        "singleton_key INTEGER PRIMARY KEY, "
        "timezone VARCHAR(128) NOT NULL, "
        "api_gateway_public_base_url VARCHAR(2048), "
        "api_gateway_lan_base_url VARCHAR(2048))"
    )
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_node_model_images ("
        "inference_node_id CHAR(32) NOT NULL, "
        "model_image_id VARCHAR(512) NOT NULL, "
        "deploy_profile_id VARCHAR(255) NOT NULL)"
    )
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_node_model_weights ("
        "inference_node_id CHAR(32) NOT NULL, "
        "provider VARCHAR(64) NOT NULL, "
        "model_weights_cache_key VARCHAR(255) NOT NULL, "
        "deploy_profile_id VARCHAR(255) NOT NULL)"
    )
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_services ("
        "inference_service_id VARCHAR(64) NOT NULL PRIMARY KEY, "
        "deploy_profile_id VARCHAR(255) NOT NULL, "
        "routing_model_id VARCHAR(255), "
        "requested_at TIMESTAMP NOT NULL, "
        "requested_by_user_id CHAR(32))"
    )
    connection.exec_driver_sql(
        "CREATE INDEX ix_desired_inference_services_deploy_profile_id "
        "ON desired_inference_services (deploy_profile_id)"
    )
    connection.exec_driver_sql(
        "CREATE INDEX ix_desired_inference_services_routing_model_id "
        "ON desired_inference_services (routing_model_id)"
    )
    connection.exec_driver_sql(
        "INSERT INTO desired_inference_services VALUES "
        "('service-1', 'profile-1', 'model-a', '2026-09-14 12:00:00', NULL)"
    )


def _run_upgrade(migration, connection) -> None:
    context = MigrationContext.configure(connection)
    with Operations.context(context):
        migration.upgrade()


def _run_downgrade(migration, connection) -> None:
    context = MigrationContext.configure(connection)
    with Operations.context(context):
        migration.downgrade()


def test_upgrade_converges_a_pre_rename_database_and_keeps_data() -> None:
    migration = _load_migration()
    assert migration.revision == "0024"
    assert migration.down_revision == "0023"
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_pre_rename_schema(connection)
        _run_upgrade(migration, connection)

        inspector = sa.inspect(connection)
        settings_columns = {column["name"] for column in inspector.get_columns("control_plane_settings")}
        assert settings_columns == {
            "singleton_key",
            "timezone",
            "api_gateway_public_base_url",
            "api_gateway_lan_base_url",
        }
        assert connection.exec_driver_sql(
            "SELECT api_gateway_public_base_url, api_gateway_lan_base_url "
            "FROM control_plane_settings"
        ).fetchall() == [("https://gateway.example.com", None)]

        for table in (
            "desired_inference_node_model_images",
            "desired_inference_node_model_weights",
            "desired_inference_services",
        ):
            assert "catalog_config_id" not in {
                column["name"] for column in inspector.get_columns(table)
            }
            assert "deploy_profile_id" in {
                column["name"] for column in inspector.get_columns(table)
            }

        services_columns = {
            column["name"] for column in inspector.get_columns("desired_inference_services")
        }
        assert "routing_model_id" in services_columns
        assert connection.exec_driver_sql(
            "SELECT deploy_profile_id, routing_model_id FROM desired_inference_services"
        ).fetchall() == [("profile-1", None)]

        index_names = {
            index["name"]
            for index in inspector.get_indexes("desired_inference_services")
        }
        unique_constraint_names = {
            constraint["name"]
            for constraint in inspector.get_unique_constraints("desired_inference_services")
        }
        assert "uq_desired_inference_services_catalog_config_id" not in index_names
        assert "uq_desired_inference_services_catalog_config_id" not in unique_constraint_names
        assert "ix_desired_inference_services_deploy_profile_id" in index_names
        assert "ix_desired_inference_services_routing_model_id" in index_names


def test_upgrade_leaves_a_current_shape_database_untouched() -> None:
    migration = _load_migration()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_current_schema(connection)
        _run_upgrade(migration, connection)

        inspector = sa.inspect(connection)
        settings_columns = {column["name"] for column in inspector.get_columns("control_plane_settings")}
        assert settings_columns == {
            "singleton_key",
            "timezone",
            "api_gateway_public_base_url",
            "api_gateway_lan_base_url",
        }
        assert connection.exec_driver_sql(
            "SELECT deploy_profile_id, routing_model_id FROM desired_inference_services"
        ).fetchall() == [("profile-1", "model-a")]
        index_names = {
            index["name"]
            for index in inspector.get_indexes("desired_inference_services")
        }
        assert index_names == {
            "ix_desired_inference_services_deploy_profile_id",
            "ix_desired_inference_services_routing_model_id",
        }


def test_downgrade_restores_the_pre_rename_columns() -> None:
    migration = _load_migration()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_pre_rename_schema(connection)
        _run_upgrade(migration, connection)
        _run_downgrade(migration, connection)

        inspector = sa.inspect(connection)
        settings_columns = {column["name"] for column in inspector.get_columns("control_plane_settings")}
        assert settings_columns == {"singleton_key", "timezone", "ai_gateway_public_url"}
        assert connection.exec_driver_sql(
            "SELECT ai_gateway_public_url FROM control_plane_settings"
        ).fetchall() == [("https://gateway.example.com",)]

        services_columns = {
            column["name"] for column in inspector.get_columns("desired_inference_services")
        }
        assert "catalog_config_id" in services_columns
        assert "routing_model_id" not in services_columns
        assert connection.exec_driver_sql(
            "SELECT catalog_config_id FROM desired_inference_services"
        ).fetchall() == [("profile-1",)]
        unique_constraint_names = {
            constraint["name"]
            for constraint in inspector.get_unique_constraints("desired_inference_services")
        }
        assert "uq_desired_inference_services_catalog_config_id" in unique_constraint_names
