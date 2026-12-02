import importlib.util
import re
from pathlib import Path

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0009_model_weight_identity_by_provider.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0009", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_migration_chain_and_data_migration() -> None:
    migration = _load_migration()
    assert migration.revision == "0009"
    assert migration.down_revision == "0008"
    assert callable(migration.upgrade)
    assert callable(migration.downgrade)
    source = MIGRATION_PATH.read_text(encoding="utf-8")
    upgrade_source = source[source.index("def upgrade"):source.index("def downgrade")]
    downgrade_source = source[source.index("def downgrade"):]

    # Existing operator downloads are migrated, not truncated: the desired row keeps its
    # provider and directory name as the new identity and gains an OnPrem AI source.
    assert "provider=row.download_provider" in upgrade_source
    assert "model_weight_id=row.directory_name" in upgrade_source
    assert re.search(
        r'source=\{"provider": row\.download_provider, "model_dir_name": row\.directory_name\}',
        upgrade_source,
    )
    assert "DELETE FROM inference_node_model_weights" not in upgrade_source
    assert "TRUNCATE" not in source

    # Observed directories: provider 'onprem-ai' and model_weight_id := directory_name.
    assert 'server_default=ONPREM_AI_PROVIDER' in upgrade_source
    assert migration.ONPREM_AI_PROVIDER == "onprem-ai"
    assert re.search(
        r"UPDATE inference_node_model_weight_directories SET model_weight_id = directory_name",
        upgrade_source,
    )
    # Observed transfers referenced the old UUIDs and are replaced by the next snapshot.
    assert "DELETE FROM inference_node_transfers" in upgrade_source

    # New identity: string id and composite primary keys; old columns gone.
    assert re.search(
        r'create_primary_key\(\s*MODEL_WEIGHTS_PRIMARY_KEY,\s*'
        r'\["inference_node_id", "provider", "model_weight_id"\]',
        upgrade_source,
    )
    assert re.search(
        r'create_primary_key\(\s*DIRECTORIES_PRIMARY_KEY,\s*'
        r'\["inference_node_id", "provider", "directory_name"\]',
        upgrade_source,
    )
    assert 'batch_op.drop_column("directory_name")' in upgrade_source
    assert 'batch_op.drop_column("download_provider")' in upgrade_source
    assert upgrade_source.count("type_=sa.String(length=255)") == 2

    # Real downgrade: columns restored, UUID identities regenerated, old keys back.
    assert "SET directory_name = model_weight_id, download_provider = provider" in downgrade_source
    assert "uuid.uuid4()" in downgrade_source
    assert downgrade_source.count("type_=sa.Uuid()") == 2
    assert 'create_primary_key(MODEL_WEIGHTS_OLD_PRIMARY_KEY, ["model_weight_id"])' in (
        downgrade_source
    )
    assert 'batch_op.drop_column("source")' in downgrade_source
    assert 'batch_op.drop_column("provider")' in downgrade_source
