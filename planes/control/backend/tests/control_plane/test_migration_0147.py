"""Renaming the setting preserves the saved preference and the default in both directions."""

from importlib import import_module

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext


def test_streaming_preference_survives_upgrade_and_downgrade() -> None:
    original = import_module("migrations.versions.0146_gateway_engine_streaming")
    rename = import_module("migrations.versions.0147_stream_from_engine_json")
    old = "api_gateway_stream_for_non_streaming_clients"
    new = "api_gateway_stream_from_engine_return_json"
    with sa.create_engine("sqlite:///:memory:").connect() as connection:
        connection.exec_driver_sql("CREATE TABLE control_plane_settings (id INTEGER PRIMARY KEY)")
        with Operations.context(MigrationContext.configure(connection)):
            original.upgrade()
            connection.exec_driver_sql(f"INSERT INTO control_plane_settings (id, {old}) VALUES (1, TRUE)")
            connection.exec_driver_sql("INSERT INTO control_plane_settings (id) VALUES (2)")
            rename.upgrade()
            connection.exec_driver_sql("INSERT INTO control_plane_settings (id) VALUES (3)")
            rows = connection.exec_driver_sql("SELECT * FROM control_plane_settings ORDER BY id")
            assert list(rows.keys()) == ["id", new]
            assert rows.scalars(1).all() == [1, 0, 0]
            rename.downgrade()
            connection.exec_driver_sql("INSERT INTO control_plane_settings (id) VALUES (4)")
            rows = connection.exec_driver_sql("SELECT * FROM control_plane_settings ORDER BY id")
            assert list(rows.keys()) == ["id", old]
            assert rows.scalars(1).all() == [1, 0, 0, 0]
