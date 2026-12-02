"""Model weights become cached file sets: one record for every pinned set of files an
inference node keeps, of every content kind (docs/architecture/model-weight-providers.md).

The five model weight tables are renamed for what they hold, in place, so every row,
key and directory name stays as it is and no inference node downloads anything again:

- ``desired_inference_node_model_weights`` -> ``desired_inference_node_cached_file_sets``,
  with ``model_weights_cache_key`` -> ``cache_key`` and a new ``content_kind`` column
  (``model-weights`` or ``benchmarks``, checked); every existing row is model weights.
  ``model_catalog_id`` becomes nullable: a set no deploy profile requested has none.
- ``desired_inference_node_model_weight_requests`` ->
  ``desired_inference_node_cached_file_set_profile_requests`` (a deploy profile's
  request, as before), with ``model_weights_cache_key`` -> ``cache_key``.
- ``observed_inference_node_model_weight_directories`` ->
  ``observed_inference_node_cached_file_sets``, with ``model_weights_cache_key`` ->
  ``cache_key`` and a new nullable ``content_kind`` (what the node reported; NULL for a
  directory no cached file set made). Rows the node reported before this release are
  model weights.
- ``desired_inference_service_replica_model_weight_directories`` ->
  ``desired_inference_service_replica_cached_file_set_mounts``, with
  ``model_weight_directory`` -> ``cached_file_set_path``.
- ``model_weight_providers`` -> ``cached_file_set_provider_signing_policies``.

The downgrade renames everything back, and refuses while any cached file set of
another content kind than model weights exists: an earlier release has no place for it.

Revision ID: 0126_cached_file_sets
Revises: 0125_rolled_back_pin
Create Date: 2026-11-14
"""

import sqlalchemy as sa
from alembic import op

revision = "0126_cached_file_sets"
down_revision = "0125_rolled_back_pin"
branch_labels = None
depends_on = None

#: Every table rename, old name to new name.
TABLES = {
    "desired_inference_node_model_weights": "desired_inference_node_cached_file_sets",
    "desired_inference_node_model_weight_requests": "desired_inference_node_cached_file_set_profile_requests",
    "observed_inference_node_model_weight_directories": "observed_inference_node_cached_file_sets",
    "desired_inference_service_replica_model_weight_directories": (
        "desired_inference_service_replica_cached_file_set_mounts"
    ),
    "model_weight_providers": "cached_file_set_provider_signing_policies",
}

DESIRED = "desired_inference_node_cached_file_sets"
REQUESTS = "desired_inference_node_cached_file_set_profile_requests"
OBSERVED = "observed_inference_node_cached_file_sets"
MOUNTS = "desired_inference_service_replica_cached_file_set_mounts"

#: The content kinds a desired cached file set may have; the contract's ContentKind.
CONTENT_KINDS = ("model-weights", "benchmarks")
CONTENT_KIND_CHECK = "ck_desired_inference_node_cached_file_sets_content_kind"
OBSERVED_CONTENT_KIND_CHECK = "ck_observed_inference_node_cached_file_sets_content_kind"

REQUESTS_FOREIGN_KEY = "fk_model_weight_requests_model_weight"
NEW_REQUESTS_FOREIGN_KEY = "fk_cached_file_set_profile_requests_cached_file_set"
REQUESTS_PRIMARY_KEY = "pk_desired_inference_node_model_weight_requests"
NEW_REQUESTS_PRIMARY_KEY = "pk_desired_inference_node_cached_file_set_profile_requests"
MOUNTS_PRIMARY_KEY = "pk_desired_inference_service_replica_model_weight_directories"
NEW_MOUNTS_PRIMARY_KEY = "pk_desired_inference_service_replica_cached_file_set_mounts"


def _is_postgresql() -> bool:
    return op.get_bind().dialect.name == "postgresql"


def _kinds_sql() -> str:
    return ", ".join(f"'{kind}'" for kind in CONTENT_KINDS)


def upgrade() -> None:
    # The request rows reference the desired sets by key: the reference goes while the
    # tables and columns move, and comes back under its new name after.
    with op.batch_alter_table("desired_inference_node_model_weight_requests") as batch_op:
        batch_op.drop_constraint(REQUESTS_FOREIGN_KEY, type_="foreignkey")

    for old, new in TABLES.items():
        op.rename_table(old, new)

    with op.batch_alter_table(DESIRED) as batch_op:
        batch_op.alter_column(
            "model_weights_cache_key",
            new_column_name="cache_key",
            existing_type=sa.String(length=255),
            existing_nullable=False,
        )
        batch_op.alter_column("model_catalog_id", existing_type=sa.String(length=64), nullable=True)
        batch_op.add_column(
            sa.Column("content_kind", sa.String(length=32), nullable=False, server_default="model-weights")
        )
        batch_op.create_check_constraint(CONTENT_KIND_CHECK, f"content_kind IN ({_kinds_sql()})")
    # The default filled the existing rows; a new row always names its kind.
    with op.batch_alter_table(DESIRED) as batch_op:
        batch_op.alter_column("content_kind", existing_type=sa.String(length=32), server_default=None)

    with op.batch_alter_table(REQUESTS) as batch_op:
        batch_op.alter_column(
            "model_weights_cache_key",
            new_column_name="cache_key",
            existing_type=sa.String(length=255),
            existing_nullable=False,
        )
    if _is_postgresql():
        op.execute(f"ALTER TABLE {REQUESTS} RENAME CONSTRAINT {REQUESTS_PRIMARY_KEY} TO {NEW_REQUESTS_PRIMARY_KEY}")
        op.execute(f"ALTER TABLE {MOUNTS} RENAME CONSTRAINT {MOUNTS_PRIMARY_KEY} TO {NEW_MOUNTS_PRIMARY_KEY}")
    with op.batch_alter_table(REQUESTS) as batch_op:
        batch_op.create_foreign_key(
            NEW_REQUESTS_FOREIGN_KEY,
            DESIRED,
            ["inference_node_id", "provider", "cache_key"],
            ["inference_node_id", "provider", "cache_key"],
        )

    with op.batch_alter_table(OBSERVED) as batch_op:
        batch_op.alter_column(
            "model_weights_cache_key",
            new_column_name="cache_key",
            existing_type=sa.String(length=255),
            existing_nullable=True,
        )
        batch_op.add_column(sa.Column("content_kind", sa.String(length=32), nullable=True))
        batch_op.create_check_constraint(
            OBSERVED_CONTENT_KIND_CHECK, f"content_kind IS NULL OR content_kind IN ({_kinds_sql()})"
        )
    # Every directory a node made before this release holds model weights.
    op.execute(f"UPDATE {OBSERVED} SET content_kind = 'model-weights' WHERE cache_key IS NOT NULL")

    with op.batch_alter_table(MOUNTS) as batch_op:
        batch_op.alter_column(
            "model_weight_directory",
            new_column_name="cached_file_set_path",
            existing_type=sa.String(length=320),
            existing_nullable=False,
        )


def downgrade() -> None:
    other = op.get_bind().execute(
        sa.text(f"SELECT count(*) FROM {DESIRED} WHERE content_kind <> 'model-weights'")
    ).scalar_one()
    if other:
        raise RuntimeError(
            f"Migration 0126 cannot be undone while {other} cached file set(s) of another content "
            "kind than model weights are desired: the earlier release has no place for them. "
            "Remove them from their inference nodes first."
        )
    with op.batch_alter_table(MOUNTS) as batch_op:
        batch_op.alter_column(
            "cached_file_set_path",
            new_column_name="model_weight_directory",
            existing_type=sa.String(length=320),
            existing_nullable=False,
        )
    with op.batch_alter_table(OBSERVED) as batch_op:
        batch_op.drop_constraint(OBSERVED_CONTENT_KIND_CHECK, type_="check")
        batch_op.drop_column("content_kind")
        batch_op.alter_column(
            "cache_key",
            new_column_name="model_weights_cache_key",
            existing_type=sa.String(length=255),
            existing_nullable=True,
        )
    with op.batch_alter_table(REQUESTS) as batch_op:
        batch_op.drop_constraint(NEW_REQUESTS_FOREIGN_KEY, type_="foreignkey")
    with op.batch_alter_table(REQUESTS) as batch_op:
        batch_op.alter_column(
            "cache_key",
            new_column_name="model_weights_cache_key",
            existing_type=sa.String(length=255),
            existing_nullable=False,
        )
    if _is_postgresql():
        op.execute(f"ALTER TABLE {REQUESTS} RENAME CONSTRAINT {NEW_REQUESTS_PRIMARY_KEY} TO {REQUESTS_PRIMARY_KEY}")
        op.execute(f"ALTER TABLE {MOUNTS} RENAME CONSTRAINT {NEW_MOUNTS_PRIMARY_KEY} TO {MOUNTS_PRIMARY_KEY}")
    with op.batch_alter_table(DESIRED) as batch_op:
        batch_op.drop_constraint(CONTENT_KIND_CHECK, type_="check")
        batch_op.drop_column("content_kind")
        batch_op.alter_column("model_catalog_id", existing_type=sa.String(length=64), nullable=False)
        batch_op.alter_column(
            "cache_key",
            new_column_name="model_weights_cache_key",
            existing_type=sa.String(length=255),
            existing_nullable=False,
        )
    for old, new in TABLES.items():
        op.rename_table(new, old)
    with op.batch_alter_table("desired_inference_node_model_weight_requests") as batch_op:
        batch_op.create_foreign_key(
            REQUESTS_FOREIGN_KEY,
            "desired_inference_node_model_weights",
            ["inference_node_id", "provider", "model_weights_cache_key"],
            ["inference_node_id", "provider", "model_weights_cache_key"],
        )
