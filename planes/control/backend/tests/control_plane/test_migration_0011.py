import importlib.util
from pathlib import Path

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0011_rename_resource_phase_in_progress.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0011", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_migration_rewrites_stored_resource_phase_names_both_ways() -> None:
    migration = _load_migration()
    assert migration.revision == "0011"
    assert migration.down_revision == "0010"
    source = MIGRATION_PATH.read_text(encoding="utf-8")
    upgrade_source = source[source.index("def upgrade") : source.index("def downgrade")]
    downgrade_source = source[source.index("def downgrade") :]
    for table in ("inference_node_model_weight_directories", "inference_node_observed_model_images"):
        assert f'"{table}"' in upgrade_source
        assert f'"{table}"' in downgrade_source
    assert "'RESOURCE_PHASE_RECONCILING'" in upgrade_source
    assert "'RESOURCE_PHASE_IN_PROGRESS'" in upgrade_source
    # Upgrade writes the new name, downgrade writes the old one back.
    assert upgrade_source.index("SET phase = 'RESOURCE_PHASE_IN_PROGRESS'") > 0
    assert downgrade_source.index("SET phase = 'RESOURCE_PHASE_RECONCILING'") > 0
