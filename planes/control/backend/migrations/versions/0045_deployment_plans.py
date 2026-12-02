"""Replicas run deployment plans: the stored replica spec gives way to a pointer at an
immutable plan in object storage, the plan's file index, the GPUs a replica holds
exclusively, and the plan format versions each inference node runs.

No deployment is converted: the
inference services deployed before this revision are removed, and an operator deploys
them again. The model weights and model images they referenced stay desired on their
nodes under their retention policy, exactly as after an undeploy.

Revision ID: 0045_deployment_plans
Revises: 0044_audit_actor_null
Create Date: 2026-09-25
"""

from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects import postgresql

revision = "0045_deployment_plans"
down_revision = "0044_audit_actor_null"
branch_labels = None
depends_on = None

REPLICA_ID_FK = "desired_inference_service_replicas.inference_service_replica_id"
INFERENCE_NODE_ID_FK = "inference_nodes.inference_node_id"
DEPLOYMENT_PLAN_DIGEST_FK = "deployment_plans.deployment_plan_digest"


def _remove_every_inference_service() -> None:
    op.execute("DELETE FROM observed_inference_service_replica_statuses")
    op.execute("DELETE FROM desired_inference_service_replicas")
    op.execute("DELETE FROM desired_inference_services")


def upgrade() -> None:
    _remove_every_inference_service()

    op.create_table(
        "deployment_plans",
        sa.Column("deployment_plan_digest", sa.String(length=80), primary_key=True),
        sa.Column("deployment_plan_format_version", sa.Integer(), nullable=False),
        sa.Column("stored_at", sa.DateTime(timezone=True), nullable=False),
    )
    op.create_table(
        "deployment_plan_files",
        sa.Column(
            "deployment_plan_digest",
            sa.String(length=80),
            sa.ForeignKey(DEPLOYMENT_PLAN_DIGEST_FK),
            nullable=False,
        ),
        sa.Column("relative_path", sa.String(length=1024), nullable=False),
        sa.Column("size_bytes", sa.BigInteger(), nullable=False),
        sa.Column("sha256", sa.String(length=64), nullable=False),
        sa.PrimaryKeyConstraint(
            "deployment_plan_digest", "relative_path", name="pk_deployment_plan_files"
        ),
    )

    op.drop_column("desired_inference_service_replicas", "spec")
    op.add_column(
        "desired_inference_service_replicas",
        sa.Column(
            "deployment_plan_digest",
            sa.String(length=80),
            sa.ForeignKey(DEPLOYMENT_PLAN_DIGEST_FK),
            nullable=False,
        ),
    )
    op.add_column(
        "desired_inference_service_replicas",
        sa.Column("vram_allocation_bytes", sa.BigInteger(), nullable=False),
    )
    op.add_column(
        "desired_inference_service_replicas",
        sa.Column("restarted_at", sa.DateTime(timezone=True), nullable=True),
    )
    op.create_index(
        "ix_desired_inference_service_replicas_deployment_plan_digest",
        "desired_inference_service_replicas",
        ["deployment_plan_digest"],
    )
    op.add_column(
        "desired_inference_services",
        sa.Column("model_catalog_revision_id", sa.String(length=80), nullable=True),
    )

    op.create_table(
        "desired_inference_service_replica_gpu_assignments",
        sa.Column(
            "inference_service_replica_id",
            sa.String(length=64),
            sa.ForeignKey(REPLICA_ID_FK),
            nullable=False,
        ),
        sa.Column(
            "inference_node_id", sa.Uuid(), sa.ForeignKey(INFERENCE_NODE_ID_FK), nullable=False
        ),
        sa.Column("gpu_uuid", sa.String(length=128), nullable=False),
        sa.Column("position", sa.Integer(), nullable=False),
        sa.PrimaryKeyConstraint(
            "inference_service_replica_id",
            "gpu_uuid",
            name="pk_desired_inference_service_replica_gpu_assignments",
        ),
    )
    op.create_index(
        "ix_desired_inference_service_replica_gpu_assignments_gpu",
        "desired_inference_service_replica_gpu_assignments",
        ["inference_node_id", "gpu_uuid"],
    )
    op.create_table(
        "desired_inference_service_replica_model_weight_directories",
        sa.Column(
            "inference_service_replica_id",
            sa.String(length=64),
            sa.ForeignKey(REPLICA_ID_FK),
            nullable=False,
        ),
        sa.Column("model_weight_directory", sa.String(length=320), nullable=False),
        sa.Column("position", sa.Integer(), nullable=False),
        sa.PrimaryKeyConstraint(
            "inference_service_replica_id",
            "model_weight_directory",
            name="pk_desired_inference_service_replica_model_weight_directories",
        ),
    )
    op.create_table(
        "desired_inference_service_replica_model_images",
        sa.Column(
            "inference_service_replica_id",
            sa.String(length=64),
            sa.ForeignKey(REPLICA_ID_FK),
            nullable=False,
        ),
        sa.Column("model_image_id", sa.String(length=512), nullable=False),
        sa.Column("position", sa.Integer(), nullable=False),
        sa.PrimaryKeyConstraint(
            "inference_service_replica_id",
            "model_image_id",
            name="pk_desired_inference_service_replica_model_images",
        ),
    )
    op.create_table(
        "inference_node_deployment_plan_format_versions",
        sa.Column(
            "inference_node_id", sa.Uuid(), sa.ForeignKey(INFERENCE_NODE_ID_FK), nullable=False
        ),
        sa.Column("deployment_plan_format_version", sa.Integer(), nullable=False),
        sa.PrimaryKeyConstraint(
            "inference_node_id",
            "deployment_plan_format_version",
            name="pk_inference_node_deployment_plan_format_versions",
        ),
    )


def downgrade() -> None:
    op.drop_table("inference_node_deployment_plan_format_versions")
    op.drop_table("desired_inference_service_replica_model_images")
    op.drop_table("desired_inference_service_replica_model_weight_directories")
    op.drop_table("desired_inference_service_replica_gpu_assignments")

    _remove_every_inference_service()

    op.drop_column("desired_inference_services", "model_catalog_revision_id")
    op.drop_index(
        "ix_desired_inference_service_replicas_deployment_plan_digest",
        table_name="desired_inference_service_replicas",
    )
    op.drop_column("desired_inference_service_replicas", "restarted_at")
    op.drop_column("desired_inference_service_replicas", "vram_allocation_bytes")
    op.drop_column("desired_inference_service_replicas", "deployment_plan_digest")
    op.add_column(
        "desired_inference_service_replicas",
        sa.Column(
            "spec",
            sa.JSON().with_variant(postgresql.JSONB(), "postgresql"),
            nullable=False,
        ),
    )
    op.drop_table("deployment_plan_files")
    op.drop_table("deployment_plans")
