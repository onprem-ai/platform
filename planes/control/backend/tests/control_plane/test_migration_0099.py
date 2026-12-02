"""Migration 0099 moves a replica's route status into typed columns and adds one row per
API gateway, keeping every stored verdict."""

import importlib.util
import json
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _load_migration():
    spec = importlib.util.spec_from_file_location(
        "migration_0099", MIGRATIONS / "0099_inference_gateway_routes.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def test_a_stored_route_moves_into_the_typed_columns_and_back() -> None:
    migration = _load_migration()
    assert migration.down_revision == "0098_control_plane_address"
    route = {
        "phase": "INFERENCE_GATEWAY_ROUTE_PHASE_FAILED",
        "inference_gateway_session_id": "___probe___session",
        "changed_at": "2026-09-06T10:01:00+00:00",
        "error": {"code": "route-conflict", "message": "conflicts", "retryable": False, "context": {}},
    }
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE observed_inference_service_replica_statuses ("
            "inference_service_replica_id VARCHAR(64) PRIMARY KEY, inference_gateway_route JSON)"
        )
        connection.exec_driver_sql(
            "INSERT INTO observed_inference_service_replica_statuses VALUES (?, ?), (?, NULL)",
            ("___probe___replica-1", json.dumps(route), "___probe___replica-2"),
        )
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
        assert "inference_gateway_route" not in _columns(
            connection, "observed_inference_service_replica_statuses"
        )
        assert "observed_inference_gateway_routes" in sa.inspect(connection).get_table_names()
        rows = connection.exec_driver_sql(
            "SELECT inference_service_replica_id, inference_gateway_route_phase, "
            "inference_gateway_session_id, inference_gateway_route_changed_at, "
            "inference_gateway_route_error FROM observed_inference_service_replica_statuses "
            "ORDER BY inference_service_replica_id"
        ).all()
        assert rows[0][1:3] == ("INFERENCE_GATEWAY_ROUTE_PHASE_FAILED", "___probe___session")
        assert rows[0][3] is not None and json.loads(rows[0][4])["code"] == "route-conflict"
        assert rows[1][1:] == (None, None, None, None)

        with Operations.context(context):
            migration.downgrade()
        restored = connection.exec_driver_sql(
            "SELECT inference_gateway_route FROM observed_inference_service_replica_statuses "
            "ORDER BY inference_service_replica_id"
        ).all()
        back = json.loads(restored[0][0])
        assert back["phase"] == route["phase"] and back["error"] == route["error"]
        assert back["inference_gateway_session_id"] == route["inference_gateway_session_id"]
        assert restored[1][0] is None
        assert "observed_inference_gateway_routes" not in sa.inspect(connection).get_table_names()
