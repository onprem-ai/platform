"""Upgrading an existing installation leaves engine streaming off."""

from importlib import import_module

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext


def test_existing_and_new_rows_default_to_off() -> None:
    migration = import_module("migrations.versions.0146_gateway_engine_streaming")
    with sa.create_engine("sqlite:///:memory:").connect() as connection:
        connection.exec_driver_sql("CREATE TABLE control_plane_settings (id INTEGER PRIMARY KEY)")
        connection.exec_driver_sql("INSERT INTO control_plane_settings VALUES (1)")
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
            connection.exec_driver_sql("INSERT INTO control_plane_settings (id) VALUES (2)")
            values = connection.exec_driver_sql(
                "SELECT api_gateway_stream_for_non_streaming_clients FROM control_plane_settings"
            ).scalars().all()
            assert values == [0, 0]
            migration.downgrade()
            assert list(connection.exec_driver_sql("SELECT * FROM control_plane_settings").keys()) == ["id"]
