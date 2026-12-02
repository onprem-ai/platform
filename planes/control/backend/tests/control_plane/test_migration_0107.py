"""Migration 0107: inference_nodes and control_plane_nodes gain the location columns,
control_plane_nodes the observed public address. Every existing row starts automatic
with no location; the checks refuse half a coordinate pair and manual coordinates in
automatic mode. The downgrade removes it all."""

import importlib.util
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0107_machine_locations.py"

_LOCATION_COLUMNS = {
    "ip_location_address",
    "ip_location_latitude",
    "ip_location_longitude",
    "ip_location_city",
    "ip_location_country_code",
    "ip_location_looked_up_at",
    "ip_location_unavailable_reason",
    "ip_location_error_report_id",
    "location_mode",
    "manual_location_latitude",
    "manual_location_longitude",
}


def _load():
    spec = importlib.util.spec_from_file_location("migration_0107", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def test_every_row_starts_automatic_and_the_checks_hold() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0107_machine_locations",
        "0106_builtin_signing_identity",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_nodes (control_plane_node_id VARCHAR(32) PRIMARY KEY, "
            "hostname VARCHAR(255))"
        )
        connection.exec_driver_sql(
            "CREATE TABLE inference_nodes (inference_node_id VARCHAR(32) PRIMARY KEY, "
            "hostname VARCHAR(255), observed_public_address VARCHAR(64))"
        )
        connection.exec_driver_sql(
            "INSERT INTO control_plane_nodes VALUES ('___probe___cp1', '___probe___cp1')"
        )
        connection.exec_driver_sql(
            "INSERT INTO inference_nodes VALUES ('___probe___n1', '___probe___n1', NULL)"
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
            assert _LOCATION_COLUMNS <= _columns(connection, "inference_nodes")
            assert _LOCATION_COLUMNS | {
                "observed_public_address",
                "observed_public_address_observed_at",
            } <= _columns(connection, "control_plane_nodes")
            for table in ("inference_nodes", "control_plane_nodes"):
                assert connection.exec_driver_sql(
                    f"SELECT location_mode, ip_location_latitude FROM {table}"
                ).one() == ("automatic", None)
                with pytest.raises(sa.exc.IntegrityError):
                    connection.exec_driver_sql(
                        f"UPDATE {table} SET ip_location_latitude = 47.0"
                    )
                with pytest.raises(sa.exc.IntegrityError):
                    connection.exec_driver_sql(
                        f"UPDATE {table} SET manual_location_latitude = 47.0, "
                        "manual_location_longitude = 8.0"
                    )
                with pytest.raises(sa.exc.IntegrityError):
                    connection.exec_driver_sql(f"UPDATE {table} SET location_mode = 'manual'")
                with pytest.raises(sa.exc.IntegrityError):
                    connection.exec_driver_sql(f"UPDATE {table} SET location_mode = 'guessed'")
                connection.exec_driver_sql(
                    f"UPDATE {table} SET location_mode = 'manual', "
                    "manual_location_latitude = 47.0, manual_location_longitude = 8.0, "
                    "ip_location_latitude = 46.0, ip_location_longitude = 7.0"
                )

            migration.downgrade()
            assert not _LOCATION_COLUMNS & _columns(connection, "inference_nodes")
            assert not (
                _LOCATION_COLUMNS | {"observed_public_address", "observed_public_address_observed_at"}
            ) & _columns(connection, "control_plane_nodes")
            # The inference node's own observed public address stays: it predates this.
            assert "observed_public_address" in _columns(connection, "inference_nodes")
