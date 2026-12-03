"""Migration 0114: ``deploy_profile_id`` grows to 1024 characters in the four tables
that hold it, and two operator text columns become ``Text``; values stay. The downgrade
narrows them again."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0114_longer_ids_and_text_reasons.py"
)
LONG_ID = "___probe___/" + "a" * 900


def _load():
    spec = importlib.util.spec_from_file_location("migration_0114", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _column_type(connection, table: str, column: str):
    return {
        found["name"]: found["type"] for found in sa.inspect(connection).get_columns(table)
    }[column]


def test_the_ids_grow_the_reasons_become_text_and_the_downgrade_narrows_them() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0114_longer_ids_and_text_reasons",
        "0113_catalog_git_subdirectory",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        for table in migration.DEPLOY_PROFILE_ID_TABLES:
            connection.exec_driver_sql(
                f"CREATE TABLE {table} (deploy_profile_id VARCHAR(255) PRIMARY KEY)"
            )
            connection.exec_driver_sql(f"INSERT INTO {table} VALUES ('___probe___profile')")
        for table, column, old_length in migration.TEXT_COLUMNS:
            connection.exec_driver_sql(
                f"CREATE TABLE {table} (row_id INTEGER PRIMARY KEY, {column} VARCHAR({old_length}))"
            )
            connection.exec_driver_sql(f"INSERT INTO {table} VALUES (1, '___probe___ text')")
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            for table in migration.DEPLOY_PROFILE_ID_TABLES:
                assert _column_type(connection, table, "deploy_profile_id").length == 1024
                assert connection.exec_driver_sql(
                    f"SELECT deploy_profile_id FROM {table}"
                ).scalar_one() == "___probe___profile"
            for table, column, _ in migration.TEXT_COLUMNS:
                assert isinstance(_column_type(connection, table, column), sa.Text)
                assert connection.exec_driver_sql(
                    f"SELECT {column} FROM {table}"
                ).scalar_one() == "___probe___ text"

            migration.downgrade()
            for table in migration.DEPLOY_PROFILE_ID_TABLES:
                assert _column_type(connection, table, "deploy_profile_id").length == 255
            for table, column, old_length in migration.TEXT_COLUMNS:
                assert _column_type(connection, table, column).length == old_length


def test_the_new_length_is_the_model_s_and_the_marker_path_s() -> None:
    # Migration 0122 renames the column to deploy_profile_path and keeps its length.
    from control_plane.models import (
        DEPLOY_PROFILE_PATH_MAX_LENGTH,
        Base,
    )

    assert DEPLOY_PROFILE_PATH_MAX_LENGTH == 1024
    tables = Base.metadata.tables
    # Migration 0123 renames the model weight request table.
    renamed = {
        "desired_inference_node_model_weight_requests": "desired_inference_node_cached_file_set_profile_requests"
    }
    for table in _load().DEPLOY_PROFILE_ID_TABLES:
        if table == "model_catalog_deploy_profiles":
            continue  # dropped by migration 0136
        assert tables[renamed.get(table, table)].c.deploy_profile_path.type.length == DEPLOY_PROFILE_PATH_MAX_LENGTH
    assert len(LONG_ID) < DEPLOY_PROFILE_PATH_MAX_LENGTH
