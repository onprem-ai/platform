"""A control plane API key may have no display prefix.

``control_plane_api_keys.key_prefix`` becomes nullable: a key provided to the
deployment as its digest (``PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE``,
``control_plane.provisioned_control_plane_api_key``) was never seen by the control
plane, so no character of it is known, and its prefix is NULL rather than an invented
one. Every key made by the control plane keeps its prefix.

Revision ID: 0081_api_key_prefix_optional
Revises: 0080_error_trace_rules
Create Date: 2026-10-08
"""

import sqlalchemy as sa
from alembic import op

revision = "0081_api_key_prefix_optional"
down_revision = "0080_error_trace_rules"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.alter_column(
        "control_plane_api_keys", "key_prefix", existing_type=sa.String(length=16), nullable=True
    )


def downgrade() -> None:
    # A key provided as its digest has no prefix to restore; the downgrade refuses
    # rather than inventing one, and names the rows that stand in its way.
    connection = op.get_bind()
    names = connection.execute(
        sa.text("SELECT name FROM control_plane_api_keys WHERE key_prefix IS NULL ORDER BY name")
    ).scalars().all()
    if names:
        raise RuntimeError(
            "Cannot downgrade below 0081_api_key_prefix_optional: the control "
            f"plane API keys {', '.join(names)} were provided to the deployment as digests "
            "and have no display prefix. Revoke them and remove their rows first."
        )
    op.alter_column(
        "control_plane_api_keys", "key_prefix", existing_type=sa.String(length=16), nullable=False
    )
