"""Env files: named, encrypted, versioned ``KEY=value`` files a replica runs with.

The upgrade adds ``env_files`` (one per name), ``env_file_versions`` (the encrypted
bytes of each saved version, with their SHA-256), ``env_file_version_variable_names``
(the variable names each version defines, never the values), the operator's
attachments to an inference service and to a replica, and
``desired_inference_service_replica_pinned_env_files`` (the version each replica
runs with, at its position, under the filename its plan was rendered with). Nothing
is filled in: no env file exists until an administrator creates one.

Revision ID: 0048_env_files
Revises: 0047_gpu_attributes
Create Date: 2026-09-25
"""

from alembic import op
import sqlalchemy as sa

revision = "0048_env_files"
down_revision = "0047_gpu_attributes"
branch_labels = None
depends_on = None

_ENV_FILE_ID_FK = "env_files.env_file_id"
_ENV_FILE_VERSION_ID_FK = "env_file_versions.env_file_version_id"
_REPLICA_ID_FK = "desired_inference_service_replicas.inference_service_replica_id"


def upgrade() -> None:
    op.create_table(
        "env_files",
        sa.Column("env_file_id", sa.Uuid(), nullable=False),
        sa.Column("env_file_name", sa.String(64), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("created_by_user_id", sa.Uuid(), sa.ForeignKey("users.user_id"), nullable=False),
        sa.PrimaryKeyConstraint("env_file_id"),
    )
    op.create_index("ix_env_files_env_file_name", "env_files", ["env_file_name"], unique=True)
    op.create_table(
        "env_file_versions",
        sa.Column("env_file_version_id", sa.Uuid(), nullable=False),
        sa.Column("env_file_id", sa.Uuid(), sa.ForeignKey(_ENV_FILE_ID_FK), nullable=False),
        sa.Column("env_file_version_number", sa.Integer(), nullable=False),
        # AES-GCM ciphertext under the config encryption key; NULL once hard-deleted.
        sa.Column("encrypted_env_file_bytes", sa.Text(), nullable=True),
        sa.Column("env_file_sha256", sa.String(64), nullable=False),
        sa.Column("env_file_size_bytes", sa.Integer(), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("created_by_user_id", sa.Uuid(), sa.ForeignKey("users.user_id"), nullable=False),
        sa.Column("deleted_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("deleted_by_user_id", sa.Uuid(), sa.ForeignKey("users.user_id"), nullable=True),
        sa.PrimaryKeyConstraint("env_file_version_id"),
        sa.UniqueConstraint(
            "env_file_id",
            "env_file_version_number",
            name="uq_env_file_versions_env_file_version_number",
        ),
    )
    op.create_index("ix_env_file_versions_env_file_id", "env_file_versions", ["env_file_id"])
    op.create_table(
        "env_file_version_variable_names",
        sa.Column(
            "env_file_version_id",
            sa.Uuid(),
            sa.ForeignKey(_ENV_FILE_VERSION_ID_FK),
            nullable=False,
        ),
        sa.Column("env_file_variable_name", sa.String(256), nullable=False),
        sa.Column("position", sa.Integer(), nullable=False),
        sa.PrimaryKeyConstraint(
            "env_file_version_id",
            "env_file_variable_name",
            name="pk_env_file_version_variable_names",
        ),
    )
    op.create_table(
        "desired_inference_service_env_file_attachments",
        sa.Column(
            "inference_service_id",
            sa.String(64),
            sa.ForeignKey("desired_inference_services.inference_service_id"),
            nullable=False,
        ),
        sa.Column("position", sa.Integer(), nullable=False),
        sa.Column("env_file_id", sa.Uuid(), sa.ForeignKey(_ENV_FILE_ID_FK), nullable=False),
        sa.PrimaryKeyConstraint(
            "inference_service_id",
            "position",
            name="pk_desired_inference_service_env_file_attachments",
        ),
    )
    op.create_index(
        "ix_desired_inference_service_env_file_attachments_env_file_id",
        "desired_inference_service_env_file_attachments",
        ["env_file_id"],
    )
    op.create_table(
        "desired_inference_service_replica_env_file_attachments",
        sa.Column(
            "inference_service_replica_id",
            sa.String(64),
            sa.ForeignKey(_REPLICA_ID_FK),
            nullable=False,
        ),
        sa.Column("position", sa.Integer(), nullable=False),
        sa.Column("env_file_id", sa.Uuid(), sa.ForeignKey(_ENV_FILE_ID_FK), nullable=False),
        sa.PrimaryKeyConstraint(
            "inference_service_replica_id",
            "position",
            name="pk_desired_inference_service_replica_env_file_attachments",
        ),
    )
    op.create_index(
        "ix_desired_replica_env_file_attachments_env_file_id",
        "desired_inference_service_replica_env_file_attachments",
        ["env_file_id"],
    )
    op.create_table(
        "desired_inference_service_replica_pinned_env_files",
        sa.Column(
            "inference_service_replica_id",
            sa.String(64),
            sa.ForeignKey(_REPLICA_ID_FK),
            nullable=False,
        ),
        sa.Column("position", sa.Integer(), nullable=False),
        sa.Column("env_file_id", sa.Uuid(), sa.ForeignKey(_ENV_FILE_ID_FK), nullable=False),
        sa.Column(
            "env_file_version_id",
            sa.Uuid(),
            sa.ForeignKey(_ENV_FILE_VERSION_ID_FK),
            nullable=False,
        ),
        sa.Column("env_file_name_as_rendered", sa.String(80), nullable=False),
        sa.PrimaryKeyConstraint(
            "inference_service_replica_id",
            "position",
            name="pk_desired_inference_service_replica_pinned_env_files",
        ),
    )
    op.create_index(
        "ix_desired_replica_pinned_env_files_env_file_id",
        "desired_inference_service_replica_pinned_env_files",
        ["env_file_id"],
    )
    op.create_index(
        "ix_desired_replica_pinned_env_files_env_file_version_id",
        "desired_inference_service_replica_pinned_env_files",
        ["env_file_version_id"],
    )


def downgrade() -> None:
    op.drop_table("desired_inference_service_replica_pinned_env_files")
    op.drop_table("desired_inference_service_replica_env_file_attachments")
    op.drop_table("desired_inference_service_env_file_attachments")
    op.drop_table("env_file_version_variable_names")
    op.drop_table("env_file_versions")
    op.drop_table("env_files")
