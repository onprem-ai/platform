"""Migration 0130: the software update channel is added beside the offer suffix, filled
from it (the empty suffix becomes 'stable'); the old column stays for the previous
release; the downgrade removes the new column."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0130_software_update_channel.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0130", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_the_migration_follows_0129() -> None:
    migration = _load()
    assert migration.revision == "0130_software_update_channel"
    assert migration.down_revision == "0129_instance_architecture"
    assert len(migration.revision) <= 32


def test_the_channel_is_added_beside_the_suffix_the_previous_release_reads() -> None:
    """The previous release still serves while this migration runs and reads the old
    column until the switch: the migration only adds."""
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_settings (singleton_key INTEGER PRIMARY KEY, "
            "lifecycle_manager_offer_suffix VARCHAR(32) NOT NULL DEFAULT '')"
        )
        connection.exec_driver_sql("INSERT INTO control_plane_settings VALUES (1, '')")
        connection.exec_driver_sql("INSERT INTO control_plane_settings VALUES (2, 'rc')")
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        rows = connection.exec_driver_sql(
            "SELECT software_update_channel, lifecycle_manager_offer_suffix FROM control_plane_settings "
            "ORDER BY singleton_key"
        ).all()
        assert [tuple(row) for row in rows] == [("stable", ""), ("rc", "rc")]
        with Operations.context(MigrationContext.configure(connection)):
            migration.downgrade()
        columns = {column["name"] for column in sa.inspect(connection).get_columns("control_plane_settings")}
        assert columns == {"singleton_key", "lifecycle_manager_offer_suffix"}
