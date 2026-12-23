"""Migration 0140: an inference service may name no model catalog. The rows already there
stay, and the downgrade refuses while a service names none, without inventing a catalog."""

import importlib.util
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0140_service_of_no_catalog.py"


@pytest.fixture
def migration():
    spec = importlib.util.spec_from_file_location("migration_0140", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


@pytest.fixture
def connection():
    with sa.create_engine("sqlite:///:memory:").connect() as opened:
        opened.exec_driver_sql(
            "CREATE TABLE desired_inference_services (inference_service_id VARCHAR(128) PRIMARY KEY, "
            "model_catalog_id VARCHAR(64) NOT NULL)"
        )
        opened.exec_driver_sql("INSERT INTO desired_inference_services VALUES ('kept', 'catalog-a')")
        with Operations.context(MigrationContext.configure(opened)):
            yield opened


def _services(connection) -> list[tuple[str, str | None]]:
    return [
        tuple(row)
        for row in connection.exec_driver_sql(
            "SELECT inference_service_id, model_catalog_id FROM desired_inference_services ORDER BY 1"
        )
    ]


def test_the_migration_follows_0139(migration) -> None:
    assert (migration.revision, migration.down_revision) == (
        "0140_service_of_no_catalog",
        "0139_audit_trigger_kind_mcp",
    )
    assert len(migration.revision) <= 32


def test_a_service_may_name_no_catalog_afterwards(migration, connection) -> None:
    migration.upgrade()
    connection.exec_driver_sql("INSERT INTO desired_inference_services VALUES ('sent', NULL)")
    assert _services(connection) == [("kept", "catalog-a"), ("sent", None)]


def test_the_downgrade_refuses_while_a_service_names_no_catalog(migration, connection) -> None:
    migration.upgrade()
    connection.exec_driver_sql("INSERT INTO desired_inference_services VALUES ('sent', NULL)")
    with pytest.raises(RuntimeError, match="1 inference services run a deploy profile that is in no"):
        migration.downgrade()
    assert _services(connection) == [("kept", "catalog-a"), ("sent", None)]
    connection.exec_driver_sql("DELETE FROM desired_inference_services WHERE inference_service_id = 'sent'")
    migration.downgrade()
    with pytest.raises(sa.exc.IntegrityError):
        connection.exec_driver_sql("INSERT INTO desired_inference_services VALUES ('sent', NULL)")
