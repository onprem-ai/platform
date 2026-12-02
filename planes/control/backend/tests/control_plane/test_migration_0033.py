"""Migration 0033 adds the LAN base URL mode to the control-plane settings."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0033",
        MIGRATIONS / "0033_add_api_gateway_lan_base_url_mode.py",
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_pre_0033_schema(connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE control_plane_settings ("
        "singleton_key INTEGER PRIMARY KEY, "
        "timezone VARCHAR(128) NOT NULL, "
        "api_gateway_public_base_url VARCHAR(2048), "
        "api_gateway_lan_base_url VARCHAR(2048))"
    )


def _insert_setting(connection, key: int, lan_base_url: str | None) -> None:
    connection.exec_driver_sql(
        "INSERT INTO control_plane_settings "
        "(singleton_key, timezone, api_gateway_public_base_url, api_gateway_lan_base_url) "
        "VALUES (?, 'UTC', NULL, ?)",
        (key, lan_base_url),
    )


def _run(migration, connection, direction) -> None:
    context = MigrationContext.configure(connection)
    with Operations.context(context):
        getattr(migration, direction)()


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def _modes(connection) -> dict[int, str]:
    rows = connection.exec_driver_sql(
        "SELECT singleton_key, api_gateway_lan_base_url_mode FROM control_plane_settings"
    ).fetchall()
    return {row[0]: row[1] for row in rows}


def test_upgrade_keeps_a_stored_lan_url_manual_and_defaults_everyone_else() -> None:
    """An operator who already entered a LAN URL keeps their statement; everyone
    else starts detected."""
    migration = _load_migration()
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _create_pre_0033_schema(connection)
        _insert_setting(connection, 1, "http://192.168.1.20:8450")
        _insert_setting(connection, 2, None)
        _run(migration, connection, "upgrade")
        assert "api_gateway_lan_base_url_mode" in _columns(connection, "control_plane_settings")
        assert _modes(connection) == {1: "manual", 2: "automatic"}


def test_downgrade_drops_the_mode_column() -> None:
    migration = _load_migration()
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _create_pre_0033_schema(connection)
        _insert_setting(connection, 1, None)
        _run(migration, connection, "upgrade")
        _run(migration, connection, "downgrade")
        assert "api_gateway_lan_base_url_mode" not in _columns(
            connection, "control_plane_settings"
        )
