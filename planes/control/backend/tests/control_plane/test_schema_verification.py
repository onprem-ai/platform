"""The init step's schema guard refuses databases that do not match the models."""

import sqlite3

import pytest
import sqlalchemy as sa
from sqlalchemy.ext.asyncio import create_async_engine

from control_plane.models import Base
from control_plane.schema_verification import (
    require_matching_database_schema,
    schema_differences,
    schema_mismatch_message,
    verify_database_schema,
)


def _sqlite_connection_with_models() -> sa.Connection:
    engine = sa.create_engine("sqlite:///:memory:")
    Base.metadata.create_all(engine)
    connection = engine.connect()
    return connection


def test_a_schema_created_from_the_models_has_no_differences() -> None:
    connection = _sqlite_connection_with_models()
    try:
        assert schema_differences(connection) == []
    finally:
        connection.close()
        connection.engine.dispose()


def test_tables_the_models_do_not_define_are_ignored() -> None:
    connection = _sqlite_connection_with_models()
    try:
        connection.exec_driver_sql(
            "CREATE TABLE another_services_keys (key_id TEXT PRIMARY KEY)"
        )
        assert schema_differences(connection) == []
    finally:
        connection.close()
        connection.engine.dispose()


def test_a_missing_column_is_named_in_the_differences() -> None:
    connection = _sqlite_connection_with_models()
    try:
        # SQLite refuses to drop a column an index covers, so the index goes first.
        connection.exec_driver_sql(
            "DROP INDEX ix_desired_inference_services_routing_model_id"
        )
        connection.exec_driver_sql(
            "ALTER TABLE desired_inference_services DROP COLUMN routing_model_id"
        )
        differences = schema_differences(connection)
    finally:
        connection.close()
        connection.engine.dispose()
    assert differences == [
        "desired_inference_services: the database is missing the column routing_model_id"
    ]


def test_an_extra_column_the_build_does_not_define_is_named() -> None:
    connection = _sqlite_connection_with_models()
    try:
        connection.exec_driver_sql(
            "ALTER TABLE control_plane_settings ADD COLUMN ai_gateway_public_url VARCHAR(2048)"
        )
        differences = schema_differences(connection)
    finally:
        connection.close()
        connection.engine.dispose()
    assert differences == [
        "control_plane_settings: the database has the column ai_gateway_public_url, "
        "which this build does not define"
    ]


def test_a_missing_table_is_named() -> None:
    connection = _sqlite_connection_with_models()
    try:
        connection.exec_driver_sql("DROP TABLE desired_inference_services")
        differences = schema_differences(connection)
    finally:
        connection.close()
        connection.engine.dispose()
    assert differences == [
        "desired_inference_services: the table is missing from the database"
    ]


def test_the_mismatch_message_names_the_differences_and_the_next_step() -> None:
    message = schema_mismatch_message(
        [
            "desired_inference_services: the database is missing the columns "
            "deploy_profile_path, routing_model_id",
            "control_plane_settings: the database has the column ai_gateway_public_url, "
            "which this build does not define",
        ]
    )
    assert "The control plane cannot start: the database schema does not match this build." in message
    assert "desired_inference_services" in message
    assert "deploy_profile_path, routing_model_id" in message
    assert "ai_gateway_public_url" in message
    assert "'./dev/run-dev.sh --fresh'" in message
    assert "restore the database from a backup of a matching release" in message
    assert "contact support with it" in message


async def test_verify_database_schema_exits_with_the_message_on_drift() -> None:
    engine = create_async_engine("sqlite+aiosqlite:///:memory:")
    try:
        async with engine.begin() as connection:
            await connection.run_sync(Base.metadata.create_all)
            await connection.execute(
                sa.text("DROP INDEX ix_desired_inference_services_routing_model_id")
            )
            await connection.execute(
                sa.text("ALTER TABLE desired_inference_services DROP COLUMN routing_model_id")
            )
            with pytest.raises(SystemExit) as system_exit:
                await verify_database_schema(connection)
        assert "routing_model_id" in str(system_exit.value)
    finally:
        await engine.dispose()


async def test_verify_database_schema_passes_on_a_matching_schema() -> None:
    engine = create_async_engine("sqlite+aiosqlite:///:memory:")
    try:
        async with engine.begin() as connection:
            await connection.run_sync(Base.metadata.create_all)
            await verify_database_schema(connection)
    finally:
        await engine.dispose()


def test_sqlite_version_supports_drop_column() -> None:
    # The tests above rely on ALTER TABLE DROP COLUMN; SQLite gained it in
    # 3.35.0. Pin the assumption so a failure here points at the environment
    # instead of at the guard.
    assert sqlite3.sqlite_version_info >= (3, 35, 0)


async def test_a_backend_meeting_an_old_database_refuses_to_start_with_the_next_step(tmp_path) -> None:
    """The incident's shape: code one migration ahead of the database. The backend used
    to start and fail every node's connection instead."""
    engine = create_async_engine(f"sqlite+aiosqlite:///{tmp_path / 'behind.sqlite'}")
    async with engine.begin() as connection:
        await connection.run_sync(Base.metadata.create_all)
        # The database as migration 0051 left it: 0052 added the column and its index.
        await connection.execute(sa.text("DROP INDEX ix_software_update_notices_node_sequence"))
        await connection.execute(
            sa.text("ALTER TABLE software_update_notices DROP COLUMN event_sequence")
        )

    with pytest.raises(SystemExit) as refused:
        await require_matching_database_schema(engine)
    await engine.dispose()

    message = str(refused.value)
    assert "software_update_notices: the database is missing the column event_sequence" in message
    assert "Restart the control plane so its database update runs" in message
    assert "./dev/run-dev.sh --restart" in message
    assert "update the control plane to the matching version" in message


async def test_a_backend_meeting_a_matching_database_starts(tmp_path) -> None:
    engine = create_async_engine(f"sqlite+aiosqlite:///{tmp_path / 'matching.sqlite'}")
    async with engine.begin() as connection:
        await connection.run_sync(Base.metadata.create_all)
    await require_matching_database_schema(engine)
    await engine.dispose()
