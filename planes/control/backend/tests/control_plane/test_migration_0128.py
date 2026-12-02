"""Migration 0128: every inference service records the catalog profile it was deployed
from. A service deployed before ran its catalog profile unedited, so the new column takes
its snapshot digest and is required; the downgrade removes it."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0128_deploy_profile_digest.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0128", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection) -> dict[str, bool]:
    return {
        column["name"]: column["nullable"]
        for column in sa.inspect(connection).get_columns("desired_inference_services")
    }


def test_the_migration_follows_0127() -> None:
    migration = _load()
    assert migration.revision == "0128_deploy_profile_digest"
    assert migration.down_revision == "0127_cached_file_set_directory"
    assert len(migration.revision) <= 32


def test_a_service_deployed_before_records_its_snapshot_as_its_catalog_profile() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE desired_inference_services ("
            "inference_service_id VARCHAR(64) PRIMARY KEY, "
            "deployed_profile_snapshot_digest VARCHAR(80) NOT NULL)"
        )
        connection.exec_driver_sql(
            "INSERT INTO desired_inference_services VALUES ('___probe___-service', 'tree-___probe___')"
        )
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        assert _columns(connection)["deploy_profile_digest"] is False
        assert connection.exec_driver_sql(
            "SELECT deploy_profile_digest FROM desired_inference_services"
        ).scalar_one() == "tree-___probe___"
        with Operations.context(MigrationContext.configure(connection)):
            migration.downgrade()
        assert "deploy_profile_digest" not in _columns(connection)
