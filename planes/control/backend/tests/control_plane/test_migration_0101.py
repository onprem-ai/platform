"""Migration 0101: each control-plane machine gets its own control-plane address for
inference nodes in control_plane_nodes, and the singleton setting leaves
control_plane_settings. Every existing machine keeps the address its inference nodes
use: a manual address stays manual, the API gateway public URL host an automatic
setting used becomes a manual address, and an automatic setting without a public URL
stays automatic (it was the machine's own LAN address already)."""

import importlib.util
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0101_machine_control_plane_address.py"
)


def _load():
    spec = importlib.util.spec_from_file_location("migration_0101", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_tables(connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE control_plane_nodes (control_plane_node_id VARCHAR(32) PRIMARY KEY, "
        "hostname VARCHAR(255), first_registered_at DATETIME, last_registered_at DATETIME)"
    )
    connection.exec_driver_sql(
        "CREATE TABLE control_plane_settings (singleton_key INTEGER PRIMARY KEY, "
        "api_gateway_public_base_url VARCHAR(2048), "
        "control_plane_address_mode VARCHAR(16) NOT NULL DEFAULT 'automatic', "
        "control_plane_address VARCHAR(255), "
        "CONSTRAINT ck_control_plane_settings_cp_address_mode "
        "CHECK (control_plane_address_mode IN ('automatic', 'manual')), "
        "CONSTRAINT ck_control_plane_settings_cp_address_manual "
        "CHECK (control_plane_address_mode = 'manual' OR control_plane_address IS NULL))"
    )
    for machine, registered in (("___probe___cp1", "2026-01-01"), ("___probe___cp2", "2026-02-01")):
        connection.exec_driver_sql(
            "INSERT INTO control_plane_nodes VALUES "
            f"('{machine}', '{machine}', '{registered}', '{registered}')"
        )


def _machines(connection) -> list[tuple[str, str, str | None]]:
    return [
        tuple(row)
        for row in connection.exec_driver_sql(
            "SELECT control_plane_node_id, control_plane_address_mode, control_plane_address "
            "FROM control_plane_nodes ORDER BY control_plane_node_id"
        )
    ]


@pytest.mark.parametrize(
    ("mode", "address", "public_url", "expected"),
    [
        ("manual", "192.0.2.10", None, ("manual", "192.0.2.10")),
        ("automatic", None, "https://api.example.test:8443/v1", ("manual", "api.example.test")),
        ("automatic", None, None, ("automatic", None)),
    ],
)
def test_every_machine_keeps_the_address_its_inference_nodes_use(
    mode: str, address: str | None, public_url: str | None, expected: tuple
) -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0101_machine_cp_address",
        "0100_replica_removal_requested",
    )
    assert len(migration.revision) <= 32
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_tables(connection)
        connection.execute(
            sa.text(
                "INSERT INTO control_plane_settings VALUES (1, :url, :mode, :address)"
            ),
            {"url": public_url, "mode": mode, "address": address},
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()

        assert _machines(connection) == [
            ("___probe___cp1", *expected),
            ("___probe___cp2", *expected),
        ]
        settings_columns = {
            column["name"] for column in sa.inspect(connection).get_columns("control_plane_settings")
        }
        assert "control_plane_address" not in settings_columns
        assert "control_plane_address_mode" not in settings_columns
        node_columns = {
            column["name"] for column in sa.inspect(connection).get_columns("control_plane_nodes")
        }
        assert {
            "lan_address_detected",
            "lan_address_detection_unavailable_reason",
            "lan_address_reported_at",
        } <= node_columns
        # The constraint holds: automatic stores no address.
        with pytest.raises(sa.exc.IntegrityError):
            connection.exec_driver_sql(
                "UPDATE control_plane_nodes SET control_plane_address_mode = 'automatic', "
                "control_plane_address = '192.0.2.99'"
            )

        # The downgrade hands the first machine's setting back to the one row.
        with Operations.context(context):
            migration.downgrade()
        row = connection.exec_driver_sql(
            "SELECT control_plane_address_mode, control_plane_address FROM control_plane_settings"
        ).one()
        assert tuple(row) == (expected if expected[0] == "manual" else ("automatic", None))
        node_columns = {
            column["name"] for column in sa.inspect(connection).get_columns("control_plane_nodes")
        }
        assert "control_plane_address_mode" not in node_columns


def test_the_model_agrees_with_the_migration() -> None:
    nodes = Base.metadata.tables["control_plane_nodes"]
    assert nodes.columns["control_plane_address_mode"].nullable is False
    assert nodes.columns["control_plane_address"].nullable is True
    assert {
        "ck_control_plane_nodes_cp_address_mode",
        "ck_control_plane_nodes_cp_address_manual",
    } <= {constraint.name for constraint in nodes.constraints}
    settings_table = Base.metadata.tables["control_plane_settings"]
    assert "control_plane_address" not in settings_table.columns
    assert "control_plane_address_mode" not in settings_table.columns
