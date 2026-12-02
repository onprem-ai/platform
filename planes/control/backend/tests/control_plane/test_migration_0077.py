"""Migration 0077 removes the node-facing server certificates and the API gateway's
join tokens, and narrows a join token's purpose to an inference node's."""

import importlib.util
import sqlite3
from pathlib import Path

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0077_edge_terminates_node_tls.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0077", MIGRATION_PATH)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_the_migration_follows_0076() -> None:
    migration = _load_migration()
    assert migration.revision == "0077_edge_terminates_node_tls"
    assert migration.down_revision == "0076_gpu_health_monitoring"


def test_only_the_removed_certificates_and_tokens_are_deleted(monkeypatch) -> None:
    migration = _load_migration()
    database = sqlite3.connect(":memory:")
    database.execute(
        "CREATE TABLE issued_certificates (issued_certificate_id TEXT, certificate_kind TEXT, "
        "endpoint TEXT)"
    )
    database.executemany(
        "INSERT INTO issued_certificates VALUES (?, ?, ?)",
        [
            ("___probe___-1", "server", "management"),
            ("___probe___-2", "server", "inference-api-tunnel"),
            ("___probe___-3", "server", "edge-metrics"),
            ("___probe___-4", "server", "edge-inference-api"),
            ("___probe___-5", "server", "edge-control-plane"),
            ("___probe___-6", "inference-node", None),
        ],
    )
    database.execute(
        "CREATE TABLE inference_node_join_tokens (join_token_sha256 TEXT, join_token_purpose TEXT)"
    )
    database.executemany(
        "INSERT INTO inference_node_join_tokens VALUES (?, ?)",
        [
            ("___probe___-a", "inference-node"),
            ("___probe___-b", "control-plane-component:inference-api-tunnel"),
        ],
    )
    constraints: list[tuple[str, ...]] = []
    monkeypatch.setattr(migration.op, "execute", database.execute, raising=False)
    monkeypatch.setattr(
        migration.op,
        "drop_constraint",
        lambda name, table, type_: constraints.append(("drop", name, table, type_)),
        raising=False,
    )
    monkeypatch.setattr(
        migration.op,
        "create_check_constraint",
        lambda name, table, condition: constraints.append(("create", name, table, condition)),
        raising=False,
    )
    migration.upgrade()
    assert [
        row[0]
        for row in database.execute(
            "SELECT issued_certificate_id FROM issued_certificates ORDER BY 1"
        )
    ] == ["___probe___-4", "___probe___-5", "___probe___-6"]
    assert [
        row[0] for row in database.execute("SELECT join_token_sha256 FROM inference_node_join_tokens")
    ] == ["___probe___-a"]
    assert constraints == [
        ("drop", "ck_inference_node_join_tokens_purpose", "inference_node_join_tokens", "check"),
        (
            "create",
            "ck_inference_node_join_tokens_purpose",
            "inference_node_join_tokens",
            "join_token_purpose IN ('inference-node')",
        ),
    ]
