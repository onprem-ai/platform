"""The control plane's certificate authority, its issued certificates, and join tokens.

``certificate_authorities`` holds the root certificates the control plane issues every
certificate from (one active; a retiring one during a rotation). ``issued_certificates``
holds every server certificate and inference node certificate issued from them, with
their revocation. ``inference_node_join_tokens`` holds the SHA-256 digest of each join
token the Add Inference Node dialog created. The settings row gains the inference node
certificate lifetime. docs/architecture/certificate-management.md.

This is an alpha with no installed base: inference nodes connected before this revision
join again with a join token; nothing here migrates them.

Revision ID: 0068_certificates_join_tokens
Revises: 0067_audit_routing_model_id
Create Date: 2026-10-02
"""

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0068_certificates_join_tokens"
down_revision = "0067_audit_routing_model_id"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "certificate_authorities",
        sa.Column("certificate_authority_id", sa.Uuid(), primary_key=True),
        sa.Column("common_name", sa.String(255), nullable=False),
        sa.Column("certificate_pem", sa.Text(), nullable=False),
        sa.Column("sha256_fingerprint", sa.String(64), nullable=False, unique=True),
        sa.Column("encrypted_private_key", sa.Text(), nullable=False),
        sa.Column("state", sa.String(16), nullable=False),
        sa.Column("not_valid_before", sa.DateTime(timezone=True), nullable=False),
        sa.Column("not_valid_after", sa.DateTime(timezone=True), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("retired_at", sa.DateTime(timezone=True), nullable=True),
        sa.CheckConstraint(
            "state IN ('active', 'retiring', 'retired')",
            name="ck_certificate_authorities_state",
        ),
    )
    op.create_index(
        "uq_certificate_authorities_one_active",
        "certificate_authorities",
        ["state"],
        unique=True,
        postgresql_where=sa.text("state = 'active'"),
    )
    op.create_table(
        "issued_certificates",
        sa.Column("issued_certificate_id", sa.Uuid(), primary_key=True),
        sa.Column("certificate_kind", sa.String(16), nullable=False),
        sa.Column("source", sa.String(16), nullable=False),
        sa.Column(
            "certificate_authority_id",
            sa.Uuid(),
            sa.ForeignKey("certificate_authorities.certificate_authority_id"),
            nullable=True,
        ),
        # No foreign key to inference_nodes: a new node's certificate is issued at
        # enrollment, before its first hello creates its inference_nodes row, and that
        # row's hello-reported columns cannot be filled earlier without invented values.
        sa.Column("inference_node_id", sa.Uuid(), nullable=True),
        sa.Column("endpoint", sa.String(64), nullable=True),
        sa.Column("serial_number", sa.String(64), nullable=False, unique=True),
        sa.Column("certificate_pem", sa.Text(), nullable=False),
        sa.Column("sha256_fingerprint", sa.String(64), nullable=False),
        sa.Column("subject_alternative_names", postgresql.ARRAY(sa.Text()), nullable=False),
        sa.Column("encrypted_private_key", sa.Text(), nullable=True),
        sa.Column("not_valid_before", sa.DateTime(timezone=True), nullable=False),
        sa.Column("not_valid_after", sa.DateTime(timezone=True), nullable=False),
        sa.Column("issued_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("revoked_at", sa.DateTime(timezone=True), nullable=True),
        sa.CheckConstraint(
            "certificate_kind IN ('server', 'inference-node')",
            name="ck_issued_certificates_kind",
        ),
        sa.CheckConstraint(
            "source IN ('issued', 'uploaded', 'provisioned')",
            name="ck_issued_certificates_source",
        ),
        sa.CheckConstraint(
            "(certificate_kind = 'inference-node') = (inference_node_id IS NOT NULL)",
            name="ck_issued_certificates_node_names_node",
        ),
        sa.CheckConstraint(
            "(certificate_kind = 'server') = (endpoint IS NOT NULL)",
            name="ck_issued_certificates_server_names_endpoint",
        ),
    )
    op.create_index(
        "ix_issued_certificates_node", "issued_certificates", ["inference_node_id", "not_valid_after"]
    )
    op.create_index(
        "ix_issued_certificates_endpoint", "issued_certificates", ["endpoint", "not_valid_after"]
    )
    op.create_table(
        "inference_node_join_tokens",
        sa.Column("join_token_sha256", sa.String(64), primary_key=True),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("expires_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("created_by_user_id", sa.Uuid(), nullable=True),
        sa.Column("used_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("used_by_inference_node_id", sa.Uuid(), nullable=True),
    )
    op.add_column(
        "control_plane_settings",
        sa.Column("inference_node_certificate_lifetime_days", sa.Integer(), nullable=True),
    )
    op.create_check_constraint(
        "ck_control_plane_settings_node_certificate_lifetime",
        "control_plane_settings",
        "inference_node_certificate_lifetime_days BETWEEN 1 AND 365",
    )


def downgrade() -> None:
    op.drop_constraint(
        "ck_control_plane_settings_node_certificate_lifetime",
        "control_plane_settings",
        type_="check",
    )
    op.drop_column("control_plane_settings", "inference_node_certificate_lifetime_days")
    op.drop_table("inference_node_join_tokens")
    op.drop_index("ix_issued_certificates_endpoint", table_name="issued_certificates")
    op.drop_index("ix_issued_certificates_node", table_name="issued_certificates")
    op.drop_table("issued_certificates")
    op.drop_index("uq_certificate_authorities_one_active", table_name="certificate_authorities")
    op.drop_table("certificate_authorities")
