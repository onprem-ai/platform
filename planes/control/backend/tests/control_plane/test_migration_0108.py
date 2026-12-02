"""Migration 0108: the stored beta feature name "maps" becomes "locations", so an
administrator who switched the feature on keeps it on; the other names stay. The
downgrade writes "maps" back."""

import importlib.util
import json
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0108_rename_maps_beta_feature.py"
)


def _load():
    spec = importlib.util.spec_from_file_location("migration_0108", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _stored(connection) -> list[str]:
    return json.loads(
        connection.exec_driver_sql(
            "SELECT beta_features_enabled FROM control_plane_settings"
        ).scalar_one()
    )


def test_a_switched_on_feature_stays_on_under_its_new_name() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0108_rename_maps_beta_feature",
        "0107_machine_locations",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_settings (singleton_key INTEGER PRIMARY KEY, "
            "beta_features_enabled TEXT NOT NULL)"
        )
        connection.exec_driver_sql(
            "INSERT INTO control_plane_settings VALUES (1, '[\"devops_agent\", \"maps\"]')"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            assert _stored(connection) == ["devops_agent", "locations"]
            migration.downgrade()
            assert _stored(connection) == ["devops_agent", "maps"]


def test_settings_without_the_feature_are_left_as_they_are() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_settings (singleton_key INTEGER PRIMARY KEY, "
            "beta_features_enabled TEXT NOT NULL)"
        )
        connection.exec_driver_sql(
            "INSERT INTO control_plane_settings VALUES (1, '[\"devops_agent\"]')"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            assert _stored(connection) == ["devops_agent"]
