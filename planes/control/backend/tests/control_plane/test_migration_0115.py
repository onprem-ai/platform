"""Migration 0115: the signing policy moves from every catalog to the model weight
providers. The default catalog's policy (the one the installation was seeded with)
becomes both providers' policy, and the catalog columns go; the downgrade gives every
catalog the OnPrem AI provider's policy back and drops the table."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0115_model_weight_providers.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0115", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _catalog_columns(connection) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns("model_catalogs")}


def _catalogs_table(connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE model_catalogs (model_catalog_id VARCHAR(64) PRIMARY KEY, "
        "model_storage_verify_signatures BOOLEAN NOT NULL DEFAULT 1, "
        "model_storage_sigstore_identity VARCHAR(255), model_storage_sigstore_issuer VARCHAR(255))"
    )


def test_the_default_catalogs_policy_becomes_the_providers_and_comes_back() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0115_model_weight_providers",
        "0114_longer_ids_and_text_reasons",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _catalogs_table(connection)
        connection.exec_driver_sql(
            "INSERT INTO model_catalogs VALUES "
            "('onprem-ai', 1, '___probe___@example.invalid', 'https://issuer.example.invalid'), "
            "('acme', 0, NULL, NULL)"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            assert "model_storage_verify_signatures" not in _catalog_columns(connection)
            assert connection.exec_driver_sql(
                "SELECT provider, verify_signatures, sigstore_identity, sigstore_issuer "
                "FROM model_weight_providers ORDER BY provider"
            ).all() == [
                ("huggingface", 1, "___probe___@example.invalid", "https://issuer.example.invalid"),
                ("onprem-ai", 1, "___probe___@example.invalid", "https://issuer.example.invalid"),
            ]
            migration.downgrade()
            assert "model_weight_providers" not in sa.inspect(connection).get_table_names()
            assert connection.exec_driver_sql(
                "SELECT model_catalog_id, model_storage_verify_signatures, "
                "model_storage_sigstore_identity FROM model_catalogs ORDER BY model_catalog_id"
            ).all() == [
                ("acme", 1, "___probe___@example.invalid"),
                ("onprem-ai", 1, "___probe___@example.invalid"),
            ]


def test_without_a_default_catalog_the_providers_verify_the_onprem_ai_signer() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _catalogs_table(connection)
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            assert connection.exec_driver_sql(
                "SELECT DISTINCT verify_signatures, sigstore_identity, sigstore_issuer FROM model_weight_providers"
            ).all() == [(1, "https://onprem.ai/signing/model-weights", None)]
