"""Identify model weights by provider and a provider-derived id.

A desired model weight used to be a random UUID with a separate ``directory_name`` and
``download_provider``. The management contract now identifies a model weight by
``model_weight_id`` (``"<org>--<repo>[--<variant>]"``), which doubles as the directory
name under the node's provider directory, plus one ``ModelWeightSource`` describing how
to acquire it. This migration moves ``inference_node_model_weights`` to that identity:

- ``provider`` is the former ``download_provider``,
- ``model_weight_id`` becomes the former ``directory_name`` (for OnPrem AI the id is
  exactly the published ``model_dir_name``),
- ``source`` stores the source model (``{"provider": ..., "model_dir_name": ...}`` for
  the existing OnPrem AI downloads),
- the primary key becomes ``(inference_node_id, provider, model_weight_id)``.

Existing rows are real operator downloads and are migrated, not truncated. Observed
``inference_node_model_weight_directories`` rows gain ``provider`` (``'onprem-ai'``) and
``model_weight_id`` set to their directory name; observed ``inference_node_transfers``
rows referenced the old UUIDs and are deleted, the node's next snapshot replaces them.

``op.batch_alter_table`` keeps the schema changes runnable on SQLite (used by tests)
as well as PostgreSQL (production); data moves run through SQLAlchemy Core so one
statement form serves both dialects.

Revision ID: 0009
Revises: 0008
"""

import uuid

from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects import postgresql

revision = "0009"
down_revision = "0008"
branch_labels = None
depends_on = None

ONPREM_AI_PROVIDER = "onprem-ai"
JSON_TYPE = sa.JSON().with_variant(postgresql.JSONB(astext_type=sa.Text()), "postgresql")

# PostgreSQL's default names for the unnamed primary keys created by migration 0008.
MODEL_WEIGHTS_OLD_PRIMARY_KEY = "inference_node_model_weights_pkey"
DIRECTORIES_OLD_PRIMARY_KEY = "inference_node_model_weight_directories_pkey"
MODEL_WEIGHTS_PRIMARY_KEY = "pk_inference_node_model_weights"
DIRECTORIES_PRIMARY_KEY = "pk_inference_node_model_weight_directories"


def _is_postgresql() -> bool:
    return op.get_bind().dialect.name == "postgresql"


def _drop_primary_key(batch_op, constraint_name: str) -> None:
    """Drop the current primary key.

    PostgreSQL knows it by name; SQLite primary keys are unnamed, and batch mode
    replaces the unnamed primary key when ``create_primary_key`` runs.
    """
    if _is_postgresql():
        batch_op.drop_constraint(constraint_name, type_="primary")


def upgrade() -> None:
    bind = op.get_bind()

    # --- inference_node_model_weights: desired model weights -------------------------
    with op.batch_alter_table("inference_node_model_weights") as batch_op:
        batch_op.add_column(sa.Column("provider", sa.String(length=64), nullable=True))
        batch_op.add_column(sa.Column("source", JSON_TYPE, nullable=True))
        batch_op.alter_column(
            "model_weight_id",
            existing_type=sa.Uuid(),
            type_=sa.String(length=255),
            existing_nullable=False,
            postgresql_using="model_weight_id::varchar",
        )
    model_weights = sa.table(
        "inference_node_model_weights",
        sa.column("model_weight_id", sa.String(length=255)),
        sa.column("directory_name", sa.String(length=255)),
        sa.column("download_provider", sa.String(length=64)),
        sa.column("provider", sa.String(length=64)),
        sa.column("source", JSON_TYPE),
    )
    for row in bind.execute(
        sa.select(
            model_weights.c.model_weight_id,
            model_weights.c.directory_name,
            model_weights.c.download_provider,
        )
    ).all():
        # Existing downloads: provider := download_provider, model_weight_id :=
        # directory_name, source := the OnPrem AI source naming that directory.
        bind.execute(
            sa.update(model_weights)
            .where(model_weights.c.model_weight_id == row.model_weight_id)
            .values(
                provider=row.download_provider,
                model_weight_id=row.directory_name,
                source={"provider": row.download_provider, "model_dir_name": row.directory_name},
            )
        )
    with op.batch_alter_table("inference_node_model_weights") as batch_op:
        batch_op.alter_column("provider", existing_type=sa.String(length=64), nullable=False)
        batch_op.alter_column("source", existing_type=JSON_TYPE, nullable=False)
        batch_op.drop_constraint(
            "uq_inference_node_model_weights_directory_name", type_="unique"
        )
        _drop_primary_key(batch_op, MODEL_WEIGHTS_OLD_PRIMARY_KEY)
        batch_op.create_primary_key(
            MODEL_WEIGHTS_PRIMARY_KEY, ["inference_node_id", "provider", "model_weight_id"]
        )
        batch_op.drop_column("directory_name")
        batch_op.drop_column("download_provider")

    # --- inference_node_model_weight_directories: observed directories ---------------
    with op.batch_alter_table("inference_node_model_weight_directories") as batch_op:
        batch_op.add_column(
            sa.Column(
                "provider",
                sa.String(length=64),
                nullable=False,
                server_default=ONPREM_AI_PROVIDER,
            )
        )
        batch_op.alter_column(
            "model_weight_id",
            existing_type=sa.Uuid(),
            type_=sa.String(length=255),
            existing_nullable=True,
            postgresql_using="model_weight_id::varchar",
        )
    op.execute(
        "UPDATE inference_node_model_weight_directories SET model_weight_id = directory_name"
    )
    with op.batch_alter_table("inference_node_model_weight_directories") as batch_op:
        batch_op.alter_column("provider", existing_type=sa.String(length=64), server_default=None)
        _drop_primary_key(batch_op, DIRECTORIES_OLD_PRIMARY_KEY)
        batch_op.create_primary_key(
            DIRECTORIES_PRIMARY_KEY, ["inference_node_id", "provider", "directory_name"]
        )

    # --- inference_node_transfers: observed; resource_id values were the old UUIDs ---
    op.execute("DELETE FROM inference_node_transfers")


def downgrade() -> None:
    bind = op.get_bind()

    # --- inference_node_model_weights ------------------------------------------------
    with op.batch_alter_table("inference_node_model_weights") as batch_op:
        batch_op.add_column(sa.Column("directory_name", sa.String(length=255), nullable=True))
        batch_op.add_column(sa.Column("download_provider", sa.String(length=64), nullable=True))
    op.execute(
        "UPDATE inference_node_model_weights "
        "SET directory_name = model_weight_id, download_provider = provider"
    )
    # Every desired row gets a fresh UUID; observed directory rows are re-linked to it
    # through the directory name they share with the desired row's model_weight_id.
    model_weights = sa.table(
        "inference_node_model_weights",
        sa.column("inference_node_id", sa.Uuid()),
        sa.column("provider", sa.String(length=64)),
        sa.column("model_weight_id", sa.String(length=255)),
    )
    directories = sa.table(
        "inference_node_model_weight_directories",
        sa.column("inference_node_id", sa.Uuid()),
        sa.column("provider", sa.String(length=64)),
        sa.column("directory_name", sa.String(length=255)),
        sa.column("model_weight_id", sa.String(length=255)),
    )
    bind.execute(sa.update(directories).values(model_weight_id=None))
    for row in bind.execute(
        sa.select(
            model_weights.c.inference_node_id,
            model_weights.c.provider,
            model_weights.c.model_weight_id,
        )
    ).all():
        # The pre-0009 schema had one directory row per name and no provider; the
        # directory name was unique per node, so at most one directory row matches.
        new_model_weight_id = str(uuid.uuid4())
        bind.execute(
            sa.update(directories)
            .where(
                directories.c.inference_node_id == row.inference_node_id,
                directories.c.directory_name == row.model_weight_id,
            )
            .values(model_weight_id=new_model_weight_id)
        )
        bind.execute(
            sa.update(model_weights)
            .where(
                model_weights.c.inference_node_id == row.inference_node_id,
                model_weights.c.provider == row.provider,
                model_weights.c.model_weight_id == row.model_weight_id,
            )
            .values(model_weight_id=new_model_weight_id)
        )
    with op.batch_alter_table("inference_node_model_weights") as batch_op:
        batch_op.alter_column(
            "directory_name", existing_type=sa.String(length=255), nullable=False
        )
        batch_op.alter_column(
            "download_provider", existing_type=sa.String(length=64), nullable=False
        )
        batch_op.drop_constraint(MODEL_WEIGHTS_PRIMARY_KEY, type_="primary")
        batch_op.alter_column(
            "model_weight_id",
            existing_type=sa.String(length=255),
            type_=sa.Uuid(),
            existing_nullable=False,
            postgresql_using="model_weight_id::uuid",
        )
        batch_op.create_primary_key(MODEL_WEIGHTS_OLD_PRIMARY_KEY, ["model_weight_id"])
        batch_op.create_unique_constraint(
            "uq_inference_node_model_weights_directory_name",
            ["inference_node_id", "directory_name"],
        )
        batch_op.drop_column("source")
        batch_op.drop_column("provider")

    # --- inference_node_model_weight_directories -------------------------------------
    # Without a provider the directory name must be unique per node again; keep one row
    # per (node, directory_name), preferring the provider directory over untracked ones.
    kept: set[tuple[object, str]] = set()
    for row in bind.execute(
        sa.select(
            directories.c.inference_node_id, directories.c.directory_name, directories.c.provider
        ).order_by(directories.c.provider.desc())
    ).all():
        key = (row.inference_node_id, row.directory_name)
        if key in kept:
            bind.execute(
                sa.delete(directories).where(
                    directories.c.inference_node_id == row.inference_node_id,
                    directories.c.directory_name == row.directory_name,
                    directories.c.provider == row.provider,
                )
            )
        kept.add(key)
    with op.batch_alter_table("inference_node_model_weight_directories") as batch_op:
        batch_op.drop_constraint(DIRECTORIES_PRIMARY_KEY, type_="primary")
        batch_op.alter_column(
            "model_weight_id",
            existing_type=sa.String(length=255),
            type_=sa.Uuid(),
            existing_nullable=True,
            postgresql_using="model_weight_id::uuid",
        )
        batch_op.create_primary_key(
            DIRECTORIES_OLD_PRIMARY_KEY, ["inference_node_id", "directory_name"]
        )
        batch_op.drop_column("provider")

    # --- inference_node_transfers: resource_id values were the new string ids ----------
    op.execute("DELETE FROM inference_node_transfers")
