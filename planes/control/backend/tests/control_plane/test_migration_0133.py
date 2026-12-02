"""Migration 0133: the audit log's trigger kinds are the three the control plane writes.
The records already there stay, a 'scheduler' record is refused, and the downgrade
accepts it again."""

import importlib.util
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0133_audit_trigger_kind_check.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0133", MIGRATION)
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
            "trigger_kind IN ('api', 'grpc', 'scheduler', 'internal')",
            name="ck_audit_log_trigger_kind",
        ),
    )
    metadata.create_all(connection)
    for audit_log_id, trigger_kind in ((1, "api"), (2, "grpc"), (3, "internal")):
        connection.execute(
            sa.text("INSERT INTO control_plane_audit_log VALUES (:id, :kind)"),
            {"id": audit_log_id, "kind": trigger_kind},
        )


def _insert_scheduler_record(connection) -> None:
    connection.exec_driver_sql(
        "INSERT INTO control_plane_audit_log VALUES (4, 'scheduler')"
    )


def test_the_records_stay_and_a_scheduler_record_is_refused() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0133_audit_trigger_kind_check",
        "0132_retrieval_failed_at",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_audit_log(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        kinds = connection.exec_driver_sql(
            "SELECT trigger_kind FROM control_plane_audit_log ORDER BY audit_log_id"
        ).scalars().all()
        assert kinds == ["api", "grpc", "internal"]
        with pytest.raises(sa.exc.IntegrityError):
            _insert_scheduler_record(connection)


def test_the_downgrade_accepts_a_scheduler_record_again() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_audit_log(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
            migration.downgrade()
        _insert_scheduler_record(connection)
        assert connection.exec_driver_sql(
            "SELECT count(*) FROM control_plane_audit_log"
        ).scalar_one() == 4
