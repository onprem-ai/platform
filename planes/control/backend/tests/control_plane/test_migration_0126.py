"""Migration 0126: the five model weight tables become cached file set tables, renamed in
place so every row, key and directory name is kept and no inference node downloads
anything again. Every existing desired and observed set is model weights."""

import importlib.util
import uuid
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0126_cached_file_sets.py"
NODE = "11111111-1111-4111-8111-111111111111"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0126", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_release_tables(connection) -> None:
    """The five tables as release 5.3 left them, with one row each (Table objects, so
    SQLite keeps the constraint names the migration refers to)."""
    metadata = sa.MetaData()
    sa.Table(
        "desired_inference_node_model_weights",
        metadata,
        sa.Column("inference_node_id", sa.String(36), primary_key=True),
        sa.Column("provider", sa.String(64), primary_key=True),
        sa.Column("model_weights_cache_key", sa.String(255), primary_key=True),
        sa.Column("model_catalog_id", sa.String(64), nullable=False),
        sa.Column("repository", sa.String(255), nullable=False),
        sa.Column("revision", sa.String(64)),
        sa.Column("files", sa.JSON()),
        sa.Column("retention_policy", sa.String(64), nullable=False),
        sa.Column("requested_at", sa.DateTime(), nullable=False),
        sa.Column("requested_by_user_id", sa.String(36)),
    )
    sa.Table(
        "desired_inference_node_model_weight_requests",
        metadata,
        sa.Column("inference_node_id", sa.String(36)),
        sa.Column("provider", sa.String(64)),
        sa.Column("model_weights_cache_key", sa.String(255)),
        sa.Column("model_catalog_id", sa.String(64)),
        sa.Column("deploy_profile_path", sa.String(1024)),
        sa.Column("deploy_profile_digest", sa.String(80), nullable=False),
        sa.Column("requested_at", sa.DateTime(), nullable=False),
        sa.PrimaryKeyConstraint(
            "inference_node_id", "provider", "model_weights_cache_key", "model_catalog_id", "deploy_profile_path",
            name="pk_desired_inference_node_model_weight_requests",
        ),
        sa.ForeignKeyConstraint(
            ["inference_node_id", "provider", "model_weights_cache_key"],
            [
                "desired_inference_node_model_weights.inference_node_id",
                "desired_inference_node_model_weights.provider",
                "desired_inference_node_model_weights.model_weights_cache_key",
            ],
            name="fk_model_weight_requests_model_weight",
        ),
    )
    sa.Table(
        "observed_inference_node_model_weight_directories",
        metadata,
        sa.Column("inference_node_id", sa.String(36), primary_key=True),
        sa.Column("provider", sa.String(64), primary_key=True),
        sa.Column("directory_name", sa.String(255), primary_key=True),
        sa.Column("model_weights_cache_key", sa.String(255)),
        sa.Column("size_bytes", sa.BigInteger(), nullable=False),
        sa.Column("phase", sa.String(64), nullable=False),
        sa.Column("error", sa.JSON()),
        sa.Column("observed_at", sa.DateTime(), nullable=False),
    )
    sa.Table(
        "desired_inference_service_replica_model_weight_directories",
        metadata,
        sa.Column("inference_service_replica_id", sa.String(64)),
        sa.Column("model_weight_directory", sa.String(320)),
        sa.Column("position", sa.Integer(), nullable=False),
        sa.PrimaryKeyConstraint(
            "inference_service_replica_id", "model_weight_directory",
            name="pk_desired_inference_service_replica_model_weight_directories",
        ),
    )
    sa.Table(
        "model_weight_providers",
        metadata,
        sa.Column("provider", sa.String(64), primary_key=True),
        sa.Column("verify_signatures", sa.Boolean(), nullable=False),
        sa.Column("sigstore_identity", sa.String(255)),
        sa.Column("sigstore_issuer", sa.String(255)),
        sa.Column("updated_at", sa.DateTime(), nullable=False),
    )
    metadata.create_all(connection)
    for statement in (
        f"""INSERT INTO desired_inference_node_model_weights VALUES ('{NODE}', 'onprem-ai',
            'org--model-a', 'onprem-ai', 'org--model-a', NULL, NULL, 'RETENTION_POLICY_RETAIN',
            '2026-11-01 10:00:00', NULL)""",
        f"""INSERT INTO desired_inference_node_model_weight_requests VALUES ('{NODE}', 'onprem-ai',
            'org--model-a', 'onprem-ai', 'rtx6k/model-a', 'tree-0', '2026-11-01 10:00:00')""",
        f"""INSERT INTO observed_inference_node_model_weight_directories VALUES ('{NODE}', 'onprem-ai',
            'org--model-a', 'org--model-a', 1024, 'RESOURCE_PHASE_READY', NULL, '2026-11-01 10:05:00')""",
        f"""INSERT INTO observed_inference_node_model_weight_directories VALUES ('{NODE}', 'onprem-ai',
            'found-by-hand', NULL, 7, 'RESOURCE_PHASE_READY', NULL, '2026-11-01 10:05:00')""",
        """INSERT INTO desired_inference_service_replica_model_weight_directories VALUES
            ('___probe___-replica', 'onprem-ai/org--model-a', 0)""",
        """INSERT INTO model_weight_providers VALUES ('onprem-ai', 1, NULL, NULL, '2026-11-01 10:00:00')""",
    ):
        connection.exec_driver_sql(statement)


def _tables(connection) -> set[str]:
    return set(sa.inspect(connection).get_table_names())


def test_every_row_is_kept_under_its_new_name_as_model_weights() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == ("0126_cached_file_sets", "0125_rolled_back_pin")
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_release_tables(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        assert set(migration.TABLES.values()) <= _tables(connection)
        assert not set(migration.TABLES) & _tables(connection)
        assert connection.exec_driver_sql(
            "SELECT provider, cache_key, content_kind, model_catalog_id FROM desired_inference_node_cached_file_sets"
        ).all() == [("onprem-ai", "org--model-a", "model-weights", "onprem-ai")]
        assert connection.exec_driver_sql(
            "SELECT cache_key, deploy_profile_path FROM desired_inference_node_cached_file_set_profile_requests"
        ).all() == [("org--model-a", "rtx6k/model-a")]
        # A set the node made is model weights; a directory it found and did not make has
        # no kind.
        assert connection.exec_driver_sql(
            "SELECT directory_name, cache_key, content_kind FROM observed_inference_node_cached_file_sets "
            "ORDER BY directory_name"
        ).all() == [("found-by-hand", None, None), ("org--model-a", "org--model-a", "model-weights")]
        assert connection.exec_driver_sql(
            "SELECT cached_file_set_path FROM desired_inference_service_replica_cached_file_set_mounts"
        ).all() == [("onprem-ai/org--model-a",)]
        assert connection.exec_driver_sql(
            "SELECT provider FROM cached_file_set_provider_signing_policies"
        ).all() == [("onprem-ai",)]


def test_an_unknown_content_kind_is_refused() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_release_tables(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        with pytest.raises(sa.exc.IntegrityError):
            connection.exec_driver_sql(
                f"""INSERT INTO desired_inference_node_cached_file_sets
                (inference_node_id, provider, cache_key, content_kind, repository, retention_policy, requested_at)
                VALUES ('{uuid.uuid4()}', 'onprem-ai', 'k', 'dataset', 'r', 'RETENTION_POLICY_RETAIN', '2026-11-01')"""
            )


def test_the_downgrade_restores_the_release_tables_and_refuses_another_kind() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_release_tables(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
            connection.exec_driver_sql(
                f"""INSERT INTO desired_inference_node_cached_file_sets
                (inference_node_id, provider, cache_key, content_kind, repository, retention_policy, requested_at)
                VALUES ('{NODE}', 'onprem-ai', 'pages', 'benchmarks', 'pages', 'RETENTION_POLICY_RETAIN', '2026-11-01')"""
            )
            with pytest.raises(RuntimeError, match="1 cached file set"):
                migration.downgrade()
            connection.exec_driver_sql("DELETE FROM desired_inference_node_cached_file_sets WHERE cache_key = 'pages'")
            migration.downgrade()
        assert set(migration.TABLES) <= _tables(connection)
        assert connection.exec_driver_sql(
            "SELECT model_weights_cache_key FROM desired_inference_node_model_weights"
        ).all() == [("org--model-a",)]
        assert connection.exec_driver_sql(
            "SELECT model_weight_directory FROM desired_inference_service_replica_model_weight_directories"
        ).all() == [("onprem-ai/org--model-a",)]
