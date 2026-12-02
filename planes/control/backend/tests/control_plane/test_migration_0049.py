"""Migration 0049: the node-facing endpoints and the catalog signing policy."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0049",
        MIGRATIONS / "0049_node_facing_endpoints.py",
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_pre_0049_schema(connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE control_plane_settings ("
        "singleton_key INTEGER PRIMARY KEY, "
        "timezone VARCHAR(128) NOT NULL)"
    )
    connection.exec_driver_sql(
        "CREATE TABLE model_catalogs ("
        "model_catalog_id VARCHAR(64) PRIMARY KEY, "
        "display_name VARCHAR(128) NOT NULL, "
        "source_type VARCHAR(32) NOT NULL, "
        "retained_revisions INTEGER NOT NULL, "
        "enabled BOOLEAN NOT NULL, "
        "created_at TIMESTAMP NOT NULL)"
    )
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_node_model_weights ("
        "inference_node_id VARCHAR(36) NOT NULL, "
        "provider VARCHAR(64) NOT NULL, "
        "model_weights_cache_key VARCHAR(255) NOT NULL, "
        "deploy_profile_id VARCHAR(255) NOT NULL, "
        "PRIMARY KEY (inference_node_id, provider, model_weights_cache_key))"
    )


def _insert_weight(connection, model_weights_cache_key: str) -> None:
    connection.exec_driver_sql(
        "INSERT INTO desired_inference_node_model_weights "
        "(inference_node_id, provider, model_weights_cache_key, deploy_profile_id) "
        "VALUES ('node', 'onprem-ai', ?, 'rtx6k--model-a')",
        (model_weights_cache_key,),
    )


def _run(migration, connection, direction) -> None:
    context = MigrationContext.configure(connection)
    with Operations.context(context):
        getattr(migration, direction)()


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def _weight_catalog_ids(connection) -> list[tuple[str, str]]:
    rows = connection.exec_driver_sql(
        "SELECT model_weights_cache_key, model_catalog_id "
        "FROM desired_inference_node_model_weights ORDER BY model_weights_cache_key"
    ).fetchall()
    return [(row[0], row[1]) for row in rows]


def _inserted_values_are_not_null(connection) -> None:
    """The column is NOT NULL: a row without a catalog origin is refused, so no
    weight can be recorded without the catalog its policy resolves from."""
    from sqlalchemy.exc import IntegrityError

    try:
        connection.exec_driver_sql(
            "INSERT INTO desired_inference_node_model_weights "
            "(inference_node_id, provider, model_weights_cache_key, deploy_profile_id) "
            "VALUES ('node', 'onprem-ai', 'no-origin', 'rtx6k--model-a')"
        )
    except IntegrityError:
        return
    raise AssertionError("model_catalog_id accepted a NULL weight origin")


def test_upgrade_adds_the_columns_and_backfills_the_weight_origin() -> None:
    migration = _load_migration()
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _create_pre_0049_schema(connection)
        _insert_weight(connection, "org--Model-A--model")
        _run(migration, connection, "upgrade")

        assert {"advertised_management_address", "inference_gateway_url",
                "victoria_metrics_remote_write_url"} <= _columns(
            connection, "control_plane_settings"
        )
        assert {"model_storage_verify_signatures", "model_storage_sigstore_identity",
                "model_storage_sigstore_issuer"} <= _columns(
            connection, "model_catalogs"
        )
        # Pre-column weights were requested from the built-in catalog, the only
        # catalog that existed -- the same origin migration 0027 recorded for
        # pre-catalog inference services.
        assert _weight_catalog_ids(connection) == [
            ("org--Model-A--model", "onprem-ai")
        ]
        _inserted_values_are_not_null(connection)


def test_upgrade_gives_existing_catalogs_the_default_policy() -> None:
    migration = _load_migration()
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _create_pre_0049_schema(connection)
        connection.exec_driver_sql(
            "INSERT INTO model_catalogs "
            "(model_catalog_id, display_name, source_type, retained_revisions, "
            "enabled, created_at) "
            "VALUES ('acme', 'acme', 's3_directory', 3, 1, '2026-09-25 00:00:00')"
        )
        _run(migration, connection, "upgrade")
        row = connection.exec_driver_sql(
            "SELECT model_storage_verify_signatures, model_storage_sigstore_identity, "
            "model_storage_sigstore_issuer FROM model_catalogs"
        ).fetchone()
        assert row == (1, None, None)


def test_downgrade_drops_every_column_the_upgrade_added() -> None:
    migration = _load_migration()
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _create_pre_0049_schema(connection)
        _insert_weight(connection, "org--Model-A--model")
        _run(migration, connection, "upgrade")
        _run(migration, connection, "downgrade")
        assert "advertised_management_address" not in _columns(
            connection, "control_plane_settings"
        )
        assert "inference_gateway_url" not in _columns(connection, "control_plane_settings")
        assert "victoria_metrics_remote_write_url" not in _columns(
            connection, "control_plane_settings"
        )
        assert "model_storage_verify_signatures" not in _columns(
            connection, "model_catalogs"
        )
        assert "model_catalog_id" not in _columns(
            connection, "desired_inference_node_model_weights"
        )
