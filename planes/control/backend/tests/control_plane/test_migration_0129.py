"""Migration 0129: a control-plane backend instance records the processor architecture
it runs on. A process registered before has no recorded value, so the new column is
NULL for it; the downgrade removes it."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0129_instance_architecture.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0129", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection) -> dict[str, bool]:
    return {
        column["name"]: column["nullable"]
        for column in sa.inspect(connection).get_columns("control_plane_backend_instances")
    }


def test_the_migration_follows_0128() -> None:
    migration = _load()
    assert migration.revision == "0129_instance_architecture"
    assert migration.down_revision == "0128_deploy_profile_digest"
    assert len(migration.revision) <= 32


def test_an_instance_registered_before_has_no_recorded_architecture() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_backend_instances ("
            "cp_backend_instance_id VARCHAR(36) PRIMARY KEY, "
            "control_plane_version VARCHAR(64))"
        )
        connection.exec_driver_sql(
            "INSERT INTO control_plane_backend_instances VALUES ('___probe___-instance', '5.7.0')"
        )
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        assert _columns(connection)["architecture"] is True
        assert connection.exec_driver_sql(
            "SELECT architecture FROM control_plane_backend_instances"
        ).scalar_one() is None
        with Operations.context(MigrationContext.configure(connection)):
            migration.downgrade()
        assert "architecture" not in _columns(connection)
