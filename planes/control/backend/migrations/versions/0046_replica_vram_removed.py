"""A replica holds its GPUs whole: the requested per-GPU VRAM share is dropped.

The inference node admits a replica to its GPUs by UUID alone and the engine sizes
itself to them, so ``desired_inference_service_replicas.vram_allocation_bytes`` is no
longer sent or read. The upgrade only drops the column; the observed GPU allocations
lose their echo of it on the replica's next status report.

The value cannot be restored from what remains -- it came from the deploy profile at
deploy time -- so the downgrade removes the inference services deployed since, exactly
as 0045's downgrade does, and an operator deploys them again.

Revision ID: 0046_replica_vram_removed
Revises: 0045_deployment_plans
Create Date: 2026-09-25
"""

from alembic import op
import sqlalchemy as sa

revision = "0046_replica_vram_removed"
down_revision = "0045_deployment_plans"
branch_labels = None
depends_on = None


def _remove_every_inference_service() -> None:
    op.execute("DELETE FROM observed_inference_service_replica_statuses")
    op.execute("DELETE FROM desired_inference_service_replica_gpu_assignments")
    op.execute("DELETE FROM desired_inference_service_replica_model_weight_directories")
    op.execute("DELETE FROM desired_inference_service_replica_model_images")
    op.execute("DELETE FROM desired_inference_service_replicas")
    op.execute("DELETE FROM desired_inference_services")


def upgrade() -> None:
    op.drop_column("desired_inference_service_replicas", "vram_allocation_bytes")


def downgrade() -> None:
    _remove_every_inference_service()
    op.add_column(
        "desired_inference_service_replicas",
        sa.Column("vram_allocation_bytes", sa.BigInteger(), nullable=False),
    )
