import importlib.util
import re
from pathlib import Path

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0008_add_inference_node_model_weights.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0008", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_migration_chain_and_revision_initialization() -> None:
    migration = _load_migration()
    assert migration.revision == "0008"
    assert migration.down_revision == "0007"
    source = MIGRATION_PATH.read_text(encoding="utf-8")
    # No node may ever receive a revision lower than the one it already applied.
    assert re.search(
        r"UPDATE inference_nodes\s+SET desired_state_revision\s*=\s*applied_desired_state_revision",
        source,
    )
    assert source.index('server_default="0"') < source.index("UPDATE inference_nodes")
    assert source.index("UPDATE inference_nodes") < source.index("server_default=None")
    for table in (
        "inference_node_model_weights",
        "inference_node_model_weight_directories",
        "inference_node_transfers",
    ):
        assert f'op.create_table(\n        "{table}"' in source
        assert f'op.drop_table("{table}")' in source
    assert callable(migration.upgrade)
    assert callable(migration.downgrade)
