"""Migration 0139: the audit log's trigger kinds gain 'mcp'. The records already there
stay, an 'mcp' record is accepted, a kind outside the vocabulary is refused, and the
downgrade refuses to run while an 'mcp' record exists."""

import importlib.util
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0139_audit_trigger_kind_mcp.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0139", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_audit_log(connection) -> None:
    metadata = sa.MetaData()
    sa.Table(
        "control_plane_audit_log",
        metadata,
        sa.Column("audit_log_id", sa.Integer(), primary_key=True),
        sa.Column("trigger_kind", sa.String(16), nullable=False),
        sa.CheckConstraint(
            "trigger_kind IN ('api', 'grpc', 'internal')",
            name="ck_audit_log_trigger_kind",
        ),
    )
    metadata.create_all(connection)
    for audit_log_id, trigger_kind in ((1, "api"), (2, "grpc"), (3, "internal")):
        connection.execute(
            sa.text("INSERT INTO control_plane_audit_log VALUES (:id, :kind)"),
            {"id": audit_log_id, "kind": trigger_kind},
        )


def _insert_record(connection, audit_log_id: int, trigger_kind: str) -> None:
    connection.execute(
        sa.text("INSERT INTO control_plane_audit_log VALUES (:id, :kind)"),
        {"id": audit_log_id, "kind": trigger_kind},
    )


def test_the_migration_follows_0138() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0139_audit_trigger_kind_mcp",
        "0138_api_key_source_ranges",
    )
    assert len(migration.revision) <= 32


def test_an_mcp_record_is_refused_before_the_migration() -> None:
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_audit_log(connection)
        with pytest.raises(sa.exc.IntegrityError):
            _insert_record(connection, 4, "mcp")


def test_the_records_stay_and_an_mcp_record_is_accepted() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_audit_log(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        _insert_record(connection, 4, "mcp")
        kinds = connection.exec_driver_sql(
            "SELECT trigger_kind FROM control_plane_audit_log ORDER BY audit_log_id"
        ).scalars().all()
        assert kinds == ["api", "grpc", "internal", "mcp"]


def test_a_kind_outside_the_vocabulary_is_refused() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_audit_log(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        with pytest.raises(sa.exc.IntegrityError):
            _insert_record(connection, 4, "___probe___-kind")


def test_the_downgrade_refuses_an_mcp_record_again() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_audit_log(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
            migration.downgrade()
        with pytest.raises(sa.exc.IntegrityError):
            _insert_record(connection, 4, "mcp")
        assert connection.exec_driver_sql(
            "SELECT count(*) FROM control_plane_audit_log"
        ).scalar_one() == 3


def test_the_downgrade_fails_while_an_mcp_record_exists() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_audit_log(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
            _insert_record(connection, 4, "mcp")
            with pytest.raises(sa.exc.IntegrityError):
                migration.downgrade()
