"""Control plane API keys carry scopes; the audit log names the key that acted.

``control_plane_api_keys.scopes``: what the key may do within its account's roles,
``{all-of-account}`` or permission names (``control_plane.permissions``). Every existing
key gets ``{all-of-account}``, so every key keeps doing what it did. Never empty.

``control_plane_audit_log.actor_control_plane_api_key_id``: the control plane API key a
recorded action was taken with; NULL for a browser session and for the control plane
acting on its own. Keys are revoked, never deleted, so the id always resolves.

Revision ID: 0089_api_key_scopes
Revises: 0088_catalog_directory_retired
Create Date: 2026-10-12
"""

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0089_api_key_scopes"
down_revision = "0088_catalog_directory_retired"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_api_keys",
        sa.Column(
            "scopes",
            postgresql.ARRAY(sa.Text()),
            nullable=False,
            server_default=sa.text("ARRAY['all-of-account']::text[]"),
        ),
    )
    op.create_check_constraint(
        "ck_control_plane_api_keys_scopes_not_empty",
        "control_plane_api_keys",
        "cardinality(scopes) >= 1",
    )
    op.add_column(
        "control_plane_audit_log",
        sa.Column("actor_control_plane_api_key_id", sa.Uuid(), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("control_plane_audit_log", "actor_control_plane_api_key_id")
    op.drop_constraint(
        "ck_control_plane_api_keys_scopes_not_empty", "control_plane_api_keys", type_="check"
    )
    op.drop_column("control_plane_api_keys", "scopes")
