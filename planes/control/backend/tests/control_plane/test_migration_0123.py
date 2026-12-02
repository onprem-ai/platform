"""Migration 0123: the observed maintenance table, and the administrative state
maintenance ends. A node labelled maintenance was only labelled; it becomes active."""

import importlib.util
from datetime import UTC, datetime
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = Path(__file__).resolve().parents[2] / "migrations/versions/0123_inference_node_maintenance.py"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0123", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_nodes(connection) -> None:
    metadata = sa.MetaData()
    sa.Table(
        "inference_nodes",
        metadata,
        sa.Column("inference_node_id", sa.Uuid(), primary_key=True),
        sa.Column("administrative_state", sa.String(32), nullable=False),
        sa.Column("administrative_state_changed_at", sa.DateTime(timezone=True), nullable=False),
        sa.CheckConstraint(
            "administrative_state IN ('active', 'maintenance', 'removed')",
            name="ck_inference_nodes_administrative_state",
        ),
    )
    metadata.create_all(connection)
    long_ago = datetime(2026, 1, 1, tzinfo=UTC)
    for node, administrative_state in (
        ("11111111-1111-4111-8111-111111111111", "maintenance"),
        ("22222222-2222-4222-8222-222222222222", "active"),
        ("33333333-3333-4333-8333-333333333333", "removed"),
    ):
        connection.execute(
            sa.text(
                "INSERT INTO inference_nodes VALUES (:node, :state, :at)"
            ),
            {"node": node.replace("-", ""), "state": administrative_state, "at": long_ago},
        )


def test_a_labelled_node_becomes_active_and_the_label_is_no_longer_accepted() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0123_inference_node_maintenance",
        "0122_deploy_profile_path",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_nodes(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        states = dict(
            connection.exec_driver_sql(
                "SELECT inference_node_id, administrative_state FROM inference_nodes"
            ).all()
        )
        assert sorted(states.values()) == ["active", "active", "removed"]
        assert "observed_inference_node_maintenance" in sa.inspect(connection).get_table_names()
        with pytest.raises(sa.exc.IntegrityError):
            connection.exec_driver_sql(
                "UPDATE inference_nodes SET administrative_state = 'maintenance'"
            )


def test_the_downgrade_drops_the_table_and_accepts_the_label_again() -> None:
    migration = _load()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_nodes(connection)
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
            migration.downgrade()
        assert "observed_inference_node_maintenance" not in sa.inspect(connection).get_table_names()
        connection.exec_driver_sql("UPDATE inference_nodes SET administrative_state = 'maintenance'")
