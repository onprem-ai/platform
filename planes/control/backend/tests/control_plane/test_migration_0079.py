"""Migration 0079 adds the inference node's own reason a software update cannot run
on it now, NULL for every existing node until its next hello reports one."""

import importlib.util
from pathlib import Path

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0079_node_update_unavailable.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0079", MIGRATION_PATH)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_the_migration_follows_0078() -> None:
    migration = _load_migration()
    assert migration.revision == "0079_node_update_unavailable"
    assert migration.down_revision == "0078_edge_minimum_tls_version"


def test_it_adds_one_nullable_text_column_and_drops_it_again(monkeypatch) -> None:
    migration = _load_migration()
    added: list[tuple[str, str, bool, str]] = []
    dropped: list[tuple[str, str]] = []
    monkeypatch.setattr(
        migration.op,
        "add_column",
        lambda table, column: added.append(
            (table, column.name, column.nullable, type(column.type).__name__)
        ),
    )
    monkeypatch.setattr(
        migration.op, "drop_column", lambda table, column: dropped.append((table, column))
    )
    migration.upgrade()
    migration.downgrade()
    assert added == [("inference_nodes", "software_update_unavailable_reason", True, "Text")]
    assert dropped == [("inference_nodes", "software_update_unavailable_reason")]
