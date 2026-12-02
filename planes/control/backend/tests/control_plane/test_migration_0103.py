"""Migration 0103: control_plane_config becomes control_plane_secrets, and its key
column config_key becomes secret_name. Every stored secret keeps its name and its
encrypted value byte for byte, both ways."""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0103_control_plane_secrets.py"
)

_ROWS = [
    ("license_key", "___probe___license-ciphertext"),
    ("oidc_client_secret", "v1:___probe___oidc-ciphertext"),
]


def _load():
    spec = importlib.util.spec_from_file_location("migration_0103", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_every_secret_keeps_its_name_and_value_both_ways() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0103_control_plane_secrets",
        "0102_devops_agent_threads",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_config (config_key VARCHAR(128) NOT NULL, "
            "encrypted_value TEXT NOT NULL, PRIMARY KEY (config_key))"
        )
        for name, value in _ROWS:
            connection.execute(
                sa.text("INSERT INTO control_plane_config VALUES (:name, :value)"),
                {"name": name, "value": value},
            )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()

        tables = set(sa.inspect(connection).get_table_names())
        assert "control_plane_config" not in tables
        assert "control_plane_secrets" in tables
        rows = connection.exec_driver_sql(
            "SELECT secret_name, encrypted_value FROM control_plane_secrets ORDER BY secret_name"
        ).all()
        assert [tuple(row) for row in rows] == _ROWS
        primary_key = sa.inspect(connection).get_pk_constraint("control_plane_secrets")
        assert primary_key["constrained_columns"] == ["secret_name"]

        with Operations.context(context):
            migration.downgrade()
        rows = connection.exec_driver_sql(
            "SELECT config_key, encrypted_value FROM control_plane_config ORDER BY config_key"
        ).all()
        assert [tuple(row) for row in rows] == _ROWS
        assert "control_plane_secrets" not in set(sa.inspect(connection).get_table_names())


def test_the_model_agrees_with_the_migration() -> None:
    table = Base.metadata.tables["control_plane_secrets"]
    assert [column.name for column in table.primary_key.columns] == ["secret_name"]
    assert table.columns["encrypted_value"].nullable is False
    assert "control_plane_config" not in Base.metadata.tables
