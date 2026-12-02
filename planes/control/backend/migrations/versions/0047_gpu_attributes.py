"""The GPU attributes a deploy checks move into typed columns.

A deploy compares each selected GPU's compute capability, and the inference node's
NVIDIA driver and CUDA versions, with the deploy profile's minimums. The upgrade adds
``inference_nodes.nvidia_driver_version`` and ``nvidia_cuda_version`` and the
``inference_node_gpus`` table. Nothing is filled in: each inference node writes its
versions with its next NodeHello and its GPUs with its next hardware inventory, and
until then a deploy says the node did not report them.

Revision ID: 0047_gpu_attributes
Revises: 0046_replica_vram_removed
Create Date: 2026-09-25
"""

from alembic import op
import sqlalchemy as sa

revision = "0047_gpu_attributes"
down_revision = "0046_replica_vram_removed"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes", sa.Column("nvidia_driver_version", sa.String(64), nullable=True)
    )
    op.add_column(
        "inference_nodes", sa.Column("nvidia_cuda_version", sa.String(64), nullable=True)
    )
    op.create_table(
        "inference_node_gpus",
        sa.Column(
            "inference_node_id",
            sa.Uuid(),
            sa.ForeignKey("inference_nodes.inference_node_id"),
            nullable=False,
        ),
        sa.Column("gpu_uuid", sa.String(128), nullable=False),
        sa.Column("compute_capability", sa.String(16), nullable=True),
        sa.PrimaryKeyConstraint("inference_node_id", "gpu_uuid", name="pk_inference_node_gpus"),
    )


def downgrade() -> None:
    op.drop_table("inference_node_gpus")
    op.drop_column("inference_nodes", "nvidia_cuda_version")
    op.drop_column("inference_nodes", "nvidia_driver_version")
