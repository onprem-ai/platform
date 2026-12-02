"""Add per-node desired-state revisions and model-weight tables.

The desired-state revision used to be one static setting (``DESIRED_STATE_REVISION``)
shared by every inference node. Model-weight downloads make the desired state differ
per node and change at operator request, so the revision moves into
``inference_nodes.desired_state_revision`` together with a fingerprint of the last
built ``DesiredState``; the revision advances only when the fingerprint changes or an
operator forces a retry. The column is initialized from
``applied_desired_state_revision`` so no node ever receives a revision lower than the
one it already applied, which its lifecycle manager would discard as stale.

``storage_inventory`` stores the node's ``StorageInventory`` list from its latest
snapshot. ``inference_node_model_weights`` holds the model weights the control plane
wants on each node (desired), ``inference_node_model_weight_directories`` the
directories the node reports (observed), and ``inference_node_transfers`` the
downloads and image pulls the node reports (observed).

Revision ID: 0008
Revises: 0007
"""

from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects import postgresql

revision = "0008"
down_revision = "0007"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column(
            "desired_state_revision",
            sa.BigInteger(),
            nullable=False,
            server_default="0",
        ),
    )
    op.execute(
        "UPDATE inference_nodes SET desired_state_revision = applied_desired_state_revision"
    )
    op.alter_column("inference_nodes", "desired_state_revision", server_default=None)
    op.add_column(
        "inference_nodes",
        sa.Column("desired_state_fingerprint", sa.String(length=64), nullable=True),
    )
    op.add_column(
        "inference_nodes",
        sa.Column(
            "storage_inventory",
            postgresql.JSONB(astext_type=sa.Text()),
            nullable=True,
        ),
    )

    op.create_table(
        "inference_node_model_weights",
        sa.Column("model_weight_id", sa.Uuid(), nullable=False),
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("deploy_profile_id", sa.String(length=255), nullable=False),
        sa.Column("directory_name", sa.String(length=255), nullable=False),
        sa.Column("download_provider", sa.String(length=64), nullable=False),
        sa.Column("retention_policy", sa.String(length=64), nullable=False),
        sa.Column("requested_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("requested_by_user_id", sa.Uuid(), nullable=True),
        sa.ForeignKeyConstraint(
            ["inference_node_id"], ["inference_nodes.inference_node_id"]
        ),
        sa.PrimaryKeyConstraint("model_weight_id"),
        sa.UniqueConstraint(
            "inference_node_id",
            "directory_name",
            name="uq_inference_node_model_weights_directory_name",
        ),
    )
    op.create_index(
        "ix_inference_node_model_weights_inference_node_id",
        "inference_node_model_weights",
        ["inference_node_id"],
    )

    op.create_table(
        "inference_node_model_weight_directories",
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("directory_name", sa.String(length=255), nullable=False),
        sa.Column("model_weight_id", sa.Uuid(), nullable=True),
        sa.Column("size_bytes", sa.BigInteger(), nullable=False),
        sa.Column("phase", sa.String(length=64), nullable=False),
        sa.Column("error", postgresql.JSONB(astext_type=sa.Text()), nullable=True),
        sa.Column("observed_at", sa.DateTime(timezone=True), nullable=False),
        sa.ForeignKeyConstraint(
            ["inference_node_id"], ["inference_nodes.inference_node_id"]
        ),
        sa.PrimaryKeyConstraint("inference_node_id", "directory_name"),
    )

    op.create_table(
        "inference_node_transfers",
        sa.Column("transfer_id", sa.String(length=128), nullable=False),
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("resource_id", sa.String(length=128), nullable=False),
        sa.Column("resource_kind", sa.String(length=64), nullable=False),
        sa.Column("phase", sa.String(length=64), nullable=False),
        sa.Column("completed_bytes", sa.BigInteger(), nullable=False),
        sa.Column("total_bytes", sa.BigInteger(), nullable=False),
        sa.Column("progress_percent", sa.Integer(), nullable=False),
        sa.Column("bytes_per_second", sa.BigInteger(), nullable=False),
        sa.Column("status_message", sa.Text(), nullable=False),
        sa.Column("error", postgresql.JSONB(astext_type=sa.Text()), nullable=True),
        sa.Column("started_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("updated_at", sa.DateTime(timezone=True), nullable=False),
        sa.ForeignKeyConstraint(
            ["inference_node_id"], ["inference_nodes.inference_node_id"]
        ),
        sa.PrimaryKeyConstraint("transfer_id"),
    )
    op.create_index(
        "ix_inference_node_transfers_inference_node_id",
        "inference_node_transfers",
        ["inference_node_id"],
    )


def downgrade() -> None:
    op.drop_index(
        "ix_inference_node_transfers_inference_node_id",
        table_name="inference_node_transfers",
    )
    op.drop_table("inference_node_transfers")
    op.drop_table("inference_node_model_weight_directories")
    op.drop_index(
        "ix_inference_node_model_weights_inference_node_id",
        table_name="inference_node_model_weights",
    )
    op.drop_table("inference_node_model_weights")
    op.drop_column("inference_nodes", "storage_inventory")
    op.drop_column("inference_nodes", "desired_state_fingerprint")
    op.drop_column("inference_nodes", "desired_state_revision")
