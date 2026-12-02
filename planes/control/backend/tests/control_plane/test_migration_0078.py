"""Migration 0078 adds each port's lowest TLS version to the settings row, NULL (the
default of TLS 1.2) for every existing control plane, and refuses anything but 1.2 or
1.3."""

import importlib.util
from pathlib import Path

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0078_edge_minimum_tls_version.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0078", MIGRATION_PATH)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_the_migration_follows_0077() -> None:
    migration = _load_migration()
    assert migration.revision == "0078_edge_minimum_tls_version"
    assert migration.down_revision == "0077_edge_terminates_node_tls"


def test_it_adds_one_nullable_column_per_port_with_its_check(monkeypatch) -> None:
    migration = _load_migration()
    added: list[tuple[str, str, bool]] = []
    checks: list[tuple[str, str]] = []
    monkeypatch.setattr(
        migration.op,
        "add_column",
        lambda table, column: added.append((table, column.name, column.nullable)),
    )
    monkeypatch.setattr(
        migration.op,
        "create_check_constraint",
        lambda name, table, condition: checks.append((name, condition)),
    )
    migration.upgrade()
    assert added == [
        ("control_plane_settings", "inference_port_minimum_tls_version", True),
        ("control_plane_settings", "control_plane_port_minimum_tls_version", True),
    ]
    assert checks == [
        (
            "ck_control_plane_settings_inference_port_min_tls",
            "inference_port_minimum_tls_version IN ('1.2', '1.3')",
        ),
        (
            "ck_control_plane_settings_control_plane_port_min_tls",
            "control_plane_port_minimum_tls_version IN ('1.2', '1.3')",
        ),
    ]
