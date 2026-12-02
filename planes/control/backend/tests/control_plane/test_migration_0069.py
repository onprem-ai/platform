"""Migration 0069 moves a stored grpc:// inference gateway URL to grpcs://."""

import importlib.util
import sqlite3
from pathlib import Path

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0069_inference_gateway_grpcs.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0069", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_the_migration_follows_0068() -> None:
    migration = _load_migration()
    assert migration.revision == "0069_inference_gateway_grpcs"
    assert migration.down_revision == "0068_certificates_join_tokens"


def test_a_grpc_url_keeps_its_host_and_port_and_takes_grpcs(monkeypatch) -> None:
    migration = _load_migration()
    database = sqlite3.connect(":memory:")
    database.execute("CREATE TABLE control_plane_settings (inference_gateway_url TEXT)")
    database.executemany(
        "INSERT INTO control_plane_settings VALUES (?)",
        [("grpc://192.0.2.7:8452",), ("grpcs://gw.example:8452",), (None,)],
    )
    monkeypatch.setattr(migration.op, "execute", database.execute, raising=False)
    migration.upgrade()
    rows = [row[0] for row in database.execute("SELECT inference_gateway_url FROM control_plane_settings")]
    assert rows == ["grpcs://192.0.2.7:8452", "grpcs://gw.example:8452", None]
