"""Add desired and observed model images per inference node.

A deploy profile deploys container images next to its model weights. The control plane
requests both together (``POST /api/inference-nodes/{id}/downloads``) and the inference
node pulls each image by its pinned digest. ``inference_node_model_images`` holds the
model images the control plane wants on each node (desired): the ``model_image_id`` is
the tagged image reference without its digest (``<repository>:<tag>``) and
``expected_digest`` the ``sha256:`` digest the node pulls and verifies.
``inference_node_observed_model_images`` holds the images the node reports in its
``NodeSnapshot.model_images`` (observed), keyed by the reference the node reports.

Revision ID: 0010
Revises: 0009
"""

from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects import postgresql

revision = "0010"
down_revision = "0009"
branch_labels = None
depends_on = None

JSON_TYPE = sa.JSON().with_variant(postgresql.JSONB(astext_type=sa.Text()), "postgresql")


def upgrade() -> None:
    op.create_table(
        "inference_node_model_images",
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("model_image_id", sa.String(length=512), nullable=False),
        sa.Column("image_reference", sa.String(length=512), nullable=False),
        sa.Column("expected_digest", sa.String(length=80), nullable=False),
        sa.Column("deploy_profile_id", sa.String(length=255), nullable=False),
        sa.Column("retention_policy", sa.String(length=64), nullable=False),
        sa.Column("requested_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("requested_by_user_id", sa.Uuid(), nullable=True),
        sa.ForeignKeyConstraint(["inference_node_id"], ["inference_nodes.inference_node_id"]),
        sa.PrimaryKeyConstraint(
            "inference_node_id", "model_image_id", name="pk_inference_node_model_images"
        ),
    )
    op.create_index(
        "ix_inference_node_model_images_inference_node_id",
        "inference_node_model_images",
        ["inference_node_id"],
    )
    op.create_table(
        "inference_node_observed_model_images",
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("image_reference", sa.String(length=512), nullable=False),
        sa.Column("model_image_id", sa.String(length=512), nullable=True),
        sa.Column("digest", sa.String(length=80), nullable=True),
        sa.Column("size_bytes", sa.BigInteger(), nullable=False),
        sa.Column("phase", sa.String(length=64), nullable=False),
        sa.Column("error", JSON_TYPE, nullable=True),
        sa.Column("observed_at", sa.DateTime(timezone=True), nullable=False),
        sa.ForeignKeyConstraint(["inference_node_id"], ["inference_nodes.inference_node_id"]),
        sa.PrimaryKeyConstraint(
            "inference_node_id",
            "image_reference",
            name="pk_inference_node_observed_model_images",
        ),
    )


def downgrade() -> None:
    op.drop_table("inference_node_observed_model_images")
    op.drop_index(
        "ix_inference_node_model_images_inference_node_id",
        table_name="inference_node_model_images",
    )
    op.drop_table("inference_node_model_images")
