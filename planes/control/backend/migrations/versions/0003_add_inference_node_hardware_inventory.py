"""Replace legacy GPU inventory with canonical node hardware inventory.

Revision ID: 0003
Revises: 0002
"""

from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects import postgresql

revision = "0003"
down_revision = "0002"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column("hardware_inventory", postgresql.JSONB(astext_type=sa.Text()), nullable=True),
    )
    op.drop_table("mig_devices")
    op.drop_table("gpu_devices")


def downgrade() -> None:
    op.create_table(
        "gpu_devices",
        sa.Column("gpu_device_id", sa.Uuid(), nullable=False),
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("gpu_uuid", sa.String(length=128), nullable=False),
        sa.Column("pci_bus_id", sa.String(length=64), nullable=False),
        sa.Column("vendor", sa.String(length=128), nullable=False),
        sa.Column("model_name", sa.String(length=255), nullable=False),
        sa.Column("serial_number", sa.String(length=255), nullable=False),
        sa.Column("vram_total_bytes", sa.BigInteger(), nullable=False),
        sa.Column("vram_used_bytes", sa.BigInteger(), nullable=False),
        sa.Column("driver_version", sa.String(length=128), nullable=False),
        sa.Column("health", sa.String(length=64), nullable=False),
        sa.Column("mig_capable", sa.Boolean(), nullable=False),
        sa.Column("mig_enabled", sa.Boolean(), nullable=False),
        sa.Column("observed_state_revision", sa.BigInteger(), nullable=False),
        sa.Column("last_observed_at", sa.DateTime(timezone=True), nullable=False),
        sa.ForeignKeyConstraint(
            ["inference_node_id"], ["inference_nodes.inference_node_id"]
        ),
        sa.PrimaryKeyConstraint("gpu_device_id"),
    )
    op.create_index(
        "ix_gpu_devices_inference_node_id",
        "gpu_devices",
        ["inference_node_id"],
    )
    op.create_index(
        "ix_gpu_devices_gpu_uuid",
        "gpu_devices",
        ["gpu_uuid"],
        unique=True,
    )
    op.create_table(
        "mig_devices",
        sa.Column("mig_device_id", sa.Uuid(), nullable=False),
        sa.Column("gpu_device_id", sa.Uuid(), nullable=False),
        sa.Column("mig_device_uuid", sa.String(length=128), nullable=False),
        sa.Column("profile_name", sa.String(length=128), nullable=False),
        sa.Column("vram_total_bytes", sa.BigInteger(), nullable=False),
        sa.Column("allocated_inference_job_id", sa.String(length=128), nullable=True),
        sa.Column("health", sa.String(length=64), nullable=False),
        sa.Column("observed_state_revision", sa.BigInteger(), nullable=False),
        sa.Column("last_observed_at", sa.DateTime(timezone=True), nullable=False),
        sa.ForeignKeyConstraint(
            ["gpu_device_id"], ["gpu_devices.gpu_device_id"], ondelete="CASCADE"
        ),
        sa.PrimaryKeyConstraint("mig_device_id"),
    )
    op.create_index(
        "ix_mig_devices_gpu_device_id",
        "mig_devices",
        ["gpu_device_id"],
    )
    op.create_index(
        "ix_mig_devices_mig_device_uuid",
        "mig_devices",
        ["mig_device_uuid"],
        unique=True,
    )
    op.drop_column("inference_nodes", "hardware_inventory")
