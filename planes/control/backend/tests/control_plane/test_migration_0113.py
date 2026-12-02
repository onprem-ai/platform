"""Migration 0113: ``model_catalogs`` gains ``git_subdirectory``, NULL for every catalog
already registered (the whole repository), and the git fields constraint covers it: a
subdirectory belongs to a git catalog only. The downgrade reverses both."""

import importlib.util
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0113_catalog_git_subdirectory.py"
)


def _load():
    spec = importlib.util.spec_from_file_location("migration_0113", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns("model_catalogs")}


def test_the_column_is_added_null_and_only_a_git_catalog_may_hold_it() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0113_catalog_git_subdirectory",
        "0112_env_file_usage_and_mounts",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE model_catalogs (model_catalog_id VARCHAR(64) PRIMARY KEY, "
            "source_type VARCHAR(32), source_location VARCHAR(2048), git_ref VARCHAR(255), "
            "credential_secret_file VARCHAR(1024), "
            f"CONSTRAINT ck_model_catalogs_git_fields CHECK ({migration._GIT_FIELDS_WITHOUT_SUBDIRECTORY}))"
        )
        connection.exec_driver_sql(
            "INSERT INTO model_catalogs VALUES "
            "('___probe___git', 'git', 'https://192.0.2.1/a.git', 'main', NULL), "
            "('___probe___pushed', 'pushed', NULL, NULL, NULL)"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            assert "git_subdirectory" in _columns(connection)
            assert connection.exec_driver_sql(
                "SELECT model_catalog_id, git_subdirectory FROM model_catalogs "
                "ORDER BY model_catalog_id"
            ).all() == [("___probe___git", None), ("___probe___pushed", None)]
            connection.exec_driver_sql(
                "UPDATE model_catalogs SET git_subdirectory = 'profiles/rtx6k' "
                "WHERE model_catalog_id = '___probe___git'"
            )
            with pytest.raises(sa.exc.IntegrityError):
                connection.exec_driver_sql(
                    "UPDATE model_catalogs SET git_subdirectory = 'profiles' "
                    "WHERE model_catalog_id = '___probe___pushed'"
                )
            connection.exec_driver_sql(
                "UPDATE model_catalogs SET git_subdirectory = NULL"
            )
            migration.downgrade()
            assert "git_subdirectory" not in _columns(connection)
