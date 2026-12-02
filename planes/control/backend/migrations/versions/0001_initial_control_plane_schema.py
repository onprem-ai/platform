"""Create the initial control-plane schema.

Revision ID: 0001
Revises:
"""

from alembic import op
import sqlalchemy as sa

revision = "0001"
down_revision = None
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "users",
        sa.Column("user_id", sa.Uuid(), nullable=False),
        sa.Column("username", sa.String(length=128), nullable=False),
        sa.Column("email", sa.String(length=320), nullable=True),
        sa.Column("password_hash", sa.String(length=512), nullable=False),
        sa.Column("is_admin", sa.Boolean(), nullable=False),
        sa.Column("is_active", sa.Boolean(), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.PrimaryKeyConstraint("user_id"),
    )
    op.create_index("ix_users_username", "users", ["username"], unique=True)

    op.create_table(
        "control_plane_nodes",
        sa.Column("control_plane_node_id", sa.Uuid(), nullable=False),
        sa.Column("hostname", sa.String(length=255), nullable=False),
        sa.Column("first_registered_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("last_registered_at", sa.DateTime(timezone=True), nullable=False),
        sa.PrimaryKeyConstraint("control_plane_node_id"),
    )
    op.create_table(
        "control_plane_topology",
        sa.Column("singleton_key", sa.Integer(), nullable=False),
        sa.Column("topology_revision", sa.BigInteger(), nullable=False),
        sa.Column("updated_at", sa.DateTime(timezone=True), nullable=False),
        sa.PrimaryKeyConstraint("singleton_key"),
    )
    op.create_table(
        "control_plane_endpoints",
        sa.Column("control_plane_endpoint_id", sa.Uuid(), nullable=False),
        sa.Column("control_plane_node_id", sa.Uuid(), nullable=False),
        sa.Column("management_address", sa.String(length=255), nullable=False),
        sa.Column("management_port", sa.Integer(), nullable=False),
        sa.Column("enabled", sa.Boolean(), nullable=False),
        sa.Column("updated_at", sa.DateTime(timezone=True), nullable=False),
        sa.ForeignKeyConstraint(
            ["control_plane_node_id"],
            ["control_plane_nodes.control_plane_node_id"],
        ),
        sa.PrimaryKeyConstraint("control_plane_endpoint_id"),
        sa.UniqueConstraint(
            "control_plane_node_id",
            "management_address",
            "management_port",
            name="uq_control_plane_endpoint",
        ),
    )
    op.create_index(
        "ix_control_plane_endpoints_control_plane_node_id",
        "control_plane_endpoints",
        ["control_plane_node_id"],
    )
    op.create_table(
        "control_plane_backend_instances",
        sa.Column("cp_backend_instance_id", sa.Uuid(), nullable=False),
        sa.Column("control_plane_node_id", sa.Uuid(), nullable=False),
        sa.Column("process_started_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("lease_renewed_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("lease_expires_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("process_ended_at", sa.DateTime(timezone=True), nullable=True),
        sa.ForeignKeyConstraint(
            ["control_plane_node_id"],
            ["control_plane_nodes.control_plane_node_id"],
        ),
        sa.PrimaryKeyConstraint("cp_backend_instance_id"),
    )
    op.create_index(
        "ix_control_plane_backend_instances_control_plane_node_id",
        "control_plane_backend_instances",
        ["control_plane_node_id"],
    )
    op.create_index(
        "ix_control_plane_backend_instances_lease_expires_at",
        "control_plane_backend_instances",
        ["lease_expires_at"],
    )

    op.create_table(
        "inference_nodes",
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("display_name", sa.String(length=255), nullable=False),
        sa.Column("hostname", sa.String(length=255), nullable=False),
        sa.Column("latest_boot_id", sa.String(length=128), nullable=False),
        sa.Column("lifecycle_manager_version", sa.String(length=64), nullable=False),
        sa.Column("contract_version", sa.String(length=32), nullable=False),
        sa.Column("operating_system", sa.String(length=512), nullable=False),
        sa.Column("architecture", sa.String(length=64), nullable=False),
        sa.Column("execution_class", sa.String(length=64), nullable=False),
        sa.Column("container_runtime", sa.String(length=128), nullable=False),
        sa.Column("container_runtime_version", sa.String(length=128), nullable=False),
        sa.Column("supports_dynamic_mig", sa.Boolean(), nullable=False),
        sa.Column("observed_state_revision", sa.BigInteger(), nullable=False),
        sa.Column("applied_desired_state_revision", sa.BigInteger(), nullable=False),
        sa.Column("first_seen_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("latest_snapshot_at", sa.DateTime(timezone=True), nullable=True),
        sa.PrimaryKeyConstraint("inference_node_id"),
    )
    op.create_table(
        "inference_node_sessions",
        sa.Column("inference_node_session_id", sa.Uuid(), nullable=False),
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("control_plane_node_id", sa.Uuid(), nullable=False),
        sa.Column("cp_backend_instance_id", sa.Uuid(), nullable=False),
        sa.Column("inference_node_boot_id", sa.String(length=128), nullable=False),
        sa.Column("connected_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("lease_renewed_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("lease_expires_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("ended_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("end_reason", sa.String(length=255), nullable=True),
        sa.ForeignKeyConstraint(
            ["inference_node_id"], ["inference_nodes.inference_node_id"]
        ),
        sa.ForeignKeyConstraint(
            ["control_plane_node_id"],
            ["control_plane_nodes.control_plane_node_id"],
        ),
        sa.ForeignKeyConstraint(
            ["cp_backend_instance_id"],
            ["control_plane_backend_instances.cp_backend_instance_id"],
        ),
        sa.PrimaryKeyConstraint("inference_node_session_id"),
    )
    for index_name, column_name in (
        ("ix_inference_node_sessions_inference_node_id", "inference_node_id"),
        ("ix_inference_node_sessions_control_plane_node_id", "control_plane_node_id"),
        ("ix_inference_node_sessions_cp_backend_instance_id", "cp_backend_instance_id"),
        ("ix_inference_node_sessions_lease_expires_at", "lease_expires_at"),
    ):
        op.create_index(index_name, "inference_node_sessions", [column_name])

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
    op.create_index("ix_gpu_devices_inference_node_id", "gpu_devices", ["inference_node_id"])
    op.create_index("ix_gpu_devices_gpu_uuid", "gpu_devices", ["gpu_uuid"], unique=True)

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
    op.create_index("ix_mig_devices_gpu_device_id", "mig_devices", ["gpu_device_id"])
    op.create_index(
        "ix_mig_devices_mig_device_uuid", "mig_devices", ["mig_device_uuid"], unique=True
    )


def downgrade() -> None:
    op.drop_table("mig_devices")
    op.drop_table("gpu_devices")
    op.drop_table("inference_node_sessions")
    op.drop_table("inference_nodes")
    op.drop_table("control_plane_backend_instances")
    op.drop_table("control_plane_endpoints")
    op.drop_table("control_plane_topology")
    op.drop_table("control_plane_nodes")
    op.drop_table("users")
