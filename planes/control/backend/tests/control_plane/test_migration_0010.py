import importlib.util
from pathlib import Path

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2]
    / "migrations/versions/0010_add_inference_node_model_images.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0010", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_migration_creates_desired_and_observed_model_image_tables() -> None:
    migration = _load_migration()
    assert migration.revision == "0010"
    assert migration.down_revision == "0009"
    assert callable(migration.upgrade)
    assert callable(migration.downgrade)
    source = MIGRATION_PATH.read_text(encoding="utf-8")
    upgrade_source = source[source.index("def upgrade"):source.index("def downgrade")]
    downgrade_source = source[source.index("def downgrade"):]

    assert '"inference_node_model_images"' in upgrade_source
    assert '"inference_node_observed_model_images"' in upgrade_source
    # Desired: identity is the tagged reference; the digest is pinned separately.
    assert 'sa.Column("model_image_id", sa.String(length=512), nullable=False)' in upgrade_source
    assert 'sa.Column("expected_digest", sa.String(length=80), nullable=False)' in upgrade_source
    assert 'sa.Column("requested_by_user_id", sa.Uuid(), nullable=True)' in upgrade_source
    assert (
        'sa.PrimaryKeyConstraint(\n            "inference_node_id", "model_image_id", '
        'name="pk_inference_node_model_images"'
    ) in upgrade_source
    # Observed: keyed by the reference the node reports; model_image_id is NULL for
    # images the node did not pull for a desired model image.
    assert 'sa.Column("model_image_id", sa.String(length=512), nullable=True)' in upgrade_source
    assert 'sa.Column("error", JSON_TYPE, nullable=True)' in upgrade_source
    assert (
        'sa.PrimaryKeyConstraint(\n            "inference_node_id",\n'
        '            "image_reference",\n'
        '            name="pk_inference_node_observed_model_images"'
    ) in upgrade_source

    # A real downgrade removes both tables and the desired table's index.
    assert 'op.drop_table("inference_node_observed_model_images")' in downgrade_source
    assert 'op.drop_table("inference_node_model_images")' in downgrade_source
    assert '"ix_inference_node_model_images_inference_node_id"' in downgrade_source
    assert "pass" not in downgrade_source
