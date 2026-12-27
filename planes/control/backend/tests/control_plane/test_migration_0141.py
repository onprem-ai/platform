"""Migration 0141: each control-plane machine's row takes the addresses and ports the
machine reports. Nothing is filled in: NULL says that the machine has not started with
this release yet, and its addresses are still to be taken into its config file."""

import importlib.util
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0141_machine_addresses_reported.py"
)

ADDED = {
    "other_lan_addresses_detected",
    "api_address",
    "api_https_port",
    "node_connect_https_port",
    "admin_address",
    "admin_https_port",
    "api_http_port",
    "config_file_reported_at",
    "config_file_lines",
    "config_file_mistakes",
    "config_file_edits_not_applied",
    "previous_admin_https_port",
    "previous_node_connect_https_port",
    "settings_change_id",
    "settings_change_requested_at",
    "settings_change_lines",
    "settings_change_also_apply_edits",
    "settings_change_state",
    "settings_change_message",
    "settings_change_error_report_id",
    "settings_change_ended_at",
}


def _load():
    spec = importlib.util.spec_from_file_location("migration_0141", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_machines(connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE control_plane_nodes (control_plane_node_id INTEGER PRIMARY KEY, "
        "hostname TEXT NOT NULL, control_plane_address TEXT)"
    )
    connection.exec_driver_sql(
        "INSERT INTO control_plane_nodes VALUES (1, 'cp-1', '198.51.100.7')"
    )


def _columns(connection) -> set[str]:
    return {
        column["name"] for column in sa.inspect(connection).get_columns("control_plane_nodes")
    }


def test_a_machine_keeps_its_row_and_has_reported_nothing_yet() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0141_machine_addresses_reported",
        "0140_service_of_no_catalog",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_machines(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        assert ADDED <= _columns(connection)
        assert connection.exec_driver_sql(
            "SELECT control_plane_address, api_address, api_https_port, admin_address, "
            "admin_https_port, other_lan_addresses_detected, node_connect_https_port, "
            "api_http_port "
            "FROM control_plane_nodes"
        ).tuples().all() == [("198.51.100.7", None, None, None, None, None, None, None)]
        connection.exec_driver_sql("UPDATE control_plane_nodes SET settings_change_state = 'taken-back'")
        with pytest.raises(sa.exc.IntegrityError):
            connection.exec_driver_sql(
                "UPDATE control_plane_nodes SET settings_change_state = '___probe___'"
            )


def test_the_downgrade_removes_only_the_added_columns() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_machines(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
            migration.downgrade()
        assert _columns(connection) == {
            "control_plane_node_id",
            "hostname",
            "control_plane_address",
        }
