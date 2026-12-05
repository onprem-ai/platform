"""Migration 0137: the update request's outcome columns start NULL for every existing
request, a pin keeps its withdrawal time under the new name, and the downgrade restores
the old name with its value."""

import importlib.util
import uuid
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext
from sqlalchemy.exc import IntegrityError

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0137_update_request_outcome.py"
REQUEST_ID = uuid.UUID("00000000-0000-0000-0000-0000000000a1").hex
NODE_ID = uuid.UUID("00000000-0000-0000-0000-0000000000b1").hex
ROLLED_BACK_AT = "2026-11-20 10:30:00.000000"
REQUESTED_AT = "2026-12-01 10:00:00.000000"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0137", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def _database_at_0136(connection, migration) -> None:
    connection.exec_driver_sql(
        f"CREATE TABLE {migration.REQUESTS} ("
        f"{migration.REQUEST_ID} CHAR(32) PRIMARY KEY, inference_node_id CHAR(32) NOT NULL, "
        "version VARCHAR(64) NOT NULL, requested_at DATETIME NOT NULL)"
    )
    connection.exec_driver_sql(
        f"CREATE TABLE {migration.NOTICES} (software_update_notice_id CHAR(32) PRIMARY KEY, phase VARCHAR(32) NOT NULL)"
    )
    connection.exec_driver_sql(f"INSERT INTO {migration.NOTICES} VALUES ('n1', 'switching')")
    connection.exec_driver_sql(
        f"CREATE TABLE {migration.PINS} (inference_node_id CHAR(32) PRIMARY KEY, version VARCHAR(32) NOT NULL, "
        "rolled_back_at DATETIME)"
    )
    connection.exec_driver_sql(
        f"INSERT INTO {migration.REQUESTS} VALUES ('{REQUEST_ID}', '{NODE_ID}', '3.1.0', '{REQUESTED_AT}')"
    )
    connection.exec_driver_sql(f"INSERT INTO {migration.PINS} VALUES ('{NODE_ID}', '3.1.0', '{ROLLED_BACK_AT}')")


def _insert_request(connection, migration, outcome: str) -> None:
    connection.execute(
        sa.text(
            f"INSERT INTO {migration.REQUESTS} ({migration.REQUEST_ID}, inference_node_id, version, requested_at, outcome) "
            "VALUES (:request_id, :node_id, '3.2.0', :requested_at, :outcome)"
        ),
        {"request_id": uuid.uuid4().hex, "node_id": NODE_ID, "requested_at": REQUESTED_AT, "outcome": outcome},
    )


def test_existing_requests_have_no_outcome_and_a_pin_keeps_its_withdrawal() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0137_update_request_outcome",
        "0136_drop_deploy_profile_index",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _database_at_0136(connection, migration)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()

            request = connection.execute(sa.text(f"SELECT * FROM {migration.REQUESTS}")).mappings().one()
            assert request["outcome"] is None and request["from_version"] is None
            assert request["outcome_message"] is None
            assert request["finished_at"] is None and request["error_report_id"] is None
            pin = connection.execute(sa.text(f"SELECT * FROM {migration.PINS}")).mappings().one()
            assert pin["withdrawn_at"] == ROLLED_BACK_AT
            assert pin[migration.REQUEST_ID] is None
            # A pin withdrawn before the migration was not announced as withdrawn.
            assert pin["withdrawal_announced_at"] is None
            assert "rolled_back_at" not in pin
            notice = connection.execute(sa.text(f"SELECT * FROM {migration.NOTICES}")).mappings().one()
            assert notice[migration.REQUEST_ID] is None
            # A notice holds the request the node named, a statement and no reference;
            # the pin's request is a reference to the request that wrote it.
            inspector = sa.inspect(connection)
            assert inspector.get_foreign_keys(migration.NOTICES) == []
            assert [
                (foreign_key["name"], foreign_key["constrained_columns"], foreign_key["referred_table"])
                for foreign_key in inspector.get_foreign_keys(migration.PINS)
            ] == [(migration.PIN_REQUEST_FK, [migration.REQUEST_ID], migration.REQUESTS)]
            unknown_request_id = uuid.uuid4().hex
            connection.execute(
                sa.text(
                    f"INSERT INTO {migration.NOTICES} (software_update_notice_id, phase, {migration.REQUEST_ID}) "
                    "VALUES ('n2', 'rolled-back', :request_id)"
                ),
                {"request_id": unknown_request_id},
            )

            for outcome in ("healthy", "failed", "rolled-back"):
                _insert_request(connection, migration, outcome)
            with pytest.raises(IntegrityError):
                _insert_request(connection, migration, "unknown")

            migration.downgrade()
            pin_columns = _columns(connection, migration.PINS)
            assert "rolled_back_at" in pin_columns and "withdrawn_at" not in pin_columns
            assert migration.REQUEST_ID not in pin_columns
            assert "withdrawal_announced_at" not in pin_columns
            assert migration.REQUEST_ID not in _columns(connection, migration.NOTICES)
            assert "outcome" not in _columns(connection, migration.REQUESTS)
            restored = connection.execute(sa.text(f"SELECT rolled_back_at FROM {migration.PINS}")).scalar_one()
            assert restored == ROLLED_BACK_AT
