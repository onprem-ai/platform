"""A replica books VRAM on each of its GPUs, and a service may run several replicas.

- ``desired_inference_service_replica_gpu_assignments.vram_allocated_bytes``: the VRAM
  one replica booked on one GPU when it was deployed, the deploy profile's
  ``hardware.gpu.memory_bytes_per_device``. Planning the next deploy reads it; the
  engine's own memory flag in the deployment plan is what holds the engine to it.
- ``desired_inference_service_replica_gpu_assignments.inference_service_id``, with a
  unique constraint on (``inference_service_id``, ``inference_node_id``, ``gpu_uuid``):
  a GPU runs at most one replica of a service.
- ``uq_desired_inference_service_replicas_service_node`` is dropped: a service may run
  several replicas on one inference node, each on its own GPUs.
- ``desired_inference_service_replica_gpu_assignments.vram_engine_limit_bytes``: the
  VRAM the replica's engine is held to on that GPU by its own memory flag, NULL when its
  engine sets none -- an index of the deployment plan, like the GPU UUIDs.
- ``desired_inference_services.deploy_request_id``: the id every deploy request carries,
  minted once per deploy by the caller, unique, so a repeated request answers with the
  service it created.

The booking cannot be derived for services deployed before this revision, so the
upgrade removes every inference service, exactly as 0045 did, and an operator deploys
them again. The downgrade removes them too: a service with several replicas on one
node cannot be kept under the constraint it restores.

Revision ID: 0057_gpu_memory_allocation
Revises: 0056_audit_log_error_report
Create Date: 2026-09-28
"""

from alembic import op
import sqlalchemy as sa

revision = "0057_gpu_memory_allocation"
down_revision = "0056_audit_log_error_report"
branch_labels = None
depends_on = None


def _remove_every_inference_service() -> None:
    op.execute("DELETE FROM observed_inference_service_replica_statuses")
    op.execute("DELETE FROM desired_inference_service_replica_gpu_assignments")
    op.execute("DELETE FROM desired_inference_service_replica_model_weight_directories")
    op.execute("DELETE FROM desired_inference_service_replica_model_images")
    op.execute("DELETE FROM desired_inference_service_replica_env_file_attachments")
    op.execute("DELETE FROM desired_inference_service_replica_pinned_env_files")
    op.execute("DELETE FROM desired_inference_service_env_file_attachments")
    op.execute("DELETE FROM desired_inference_service_replicas")
    op.execute("DELETE FROM desired_inference_services")


def upgrade() -> None:
    _remove_every_inference_service()
    with op.batch_alter_table("desired_inference_service_replica_gpu_assignments") as batch:
        batch.add_column(sa.Column("vram_allocated_bytes", sa.BigInteger(), nullable=False))
        batch.add_column(sa.Column("vram_engine_limit_bytes", sa.BigInteger(), nullable=True))
        batch.add_column(
            sa.Column("inference_service_id", sa.String(length=64), nullable=False)
        )
        batch.create_foreign_key(
            "fk_replica_gpu_assignments_service",
            "desired_inference_services",
            ["inference_service_id"],
            ["inference_service_id"],
        )
        batch.create_unique_constraint(
            "uq_replica_gpu_assignments_service_gpu",
            ["inference_service_id", "inference_node_id", "gpu_uuid"],
        )
    with op.batch_alter_table("desired_inference_service_replicas") as batch:
        batch.drop_constraint(
            "uq_desired_inference_service_replicas_service_node", type_="unique"
        )
    with op.batch_alter_table("desired_inference_services") as batch:
        batch.add_column(sa.Column("deploy_request_id", sa.Uuid(), nullable=False))
        batch.create_unique_constraint(
            "uq_desired_inference_services_deploy_request_id", ["deploy_request_id"]
        )


def downgrade() -> None:
    _remove_every_inference_service()
    with op.batch_alter_table("desired_inference_services") as batch:
        batch.drop_constraint("uq_desired_inference_services_deploy_request_id", type_="unique")
        batch.drop_column("deploy_request_id")
    with op.batch_alter_table("desired_inference_service_replicas") as batch:
        batch.create_unique_constraint(
            "uq_desired_inference_service_replicas_service_node",
            ["inference_service_id", "inference_node_id"],
        )
    with op.batch_alter_table("desired_inference_service_replica_gpu_assignments") as batch:
        batch.drop_constraint(
            "uq_replica_gpu_assignments_service_gpu", type_="unique"
        )
        batch.drop_constraint(
            "fk_replica_gpu_assignments_service", type_="foreignkey"
        )
        batch.drop_column("inference_service_id")
        batch.drop_column("vram_engine_limit_bytes")
        batch.drop_column("vram_allocated_bytes")
