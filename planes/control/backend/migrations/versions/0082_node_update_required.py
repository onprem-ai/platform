"""Version compatibility by major version: the update_required state.

``inference_nodes.update_required``: whether the node's major version is older than the
control plane's, as judged at its latest hello. Such a node keeps running and serving
its models; the control plane sends it nothing but the software update pin, never
offers it as a deploy target, and names the update on its card. The next hello of a
compatible major clears it. Every existing node starts compatible: its next hello
judges it.

``inference_nodes.contract_version`` is dropped: compatibility is decided from the
release version the node reports (NodeHello.lifecycle_manager_version), and the fixed
label the column held carried no information.

Revision ID: 0082_node_update_required
Revises: 0081_api_key_prefix_optional
Create Date: 2026-10-07
"""

import sqlalchemy as sa
from alembic import op

revision = "0082_node_update_required"
down_revision = "0081_api_key_prefix_optional"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column(
            "update_required",
            sa.Boolean(),
            nullable=False,
            server_default=sa.false(),
        ),
    )
    op.drop_column("inference_nodes", "contract_version")


def downgrade() -> None:
    # The schema before this revision: a NOT NULL label every row carried as the same
    # constant, restored with that constant so the previous release can read its rows.
    op.add_column(
        "inference_nodes",
        sa.Column(
            "contract_version",
            sa.String(length=32),
            nullable=False,
            server_default=sa.text("'v1'"),
        ),
    )
    op.drop_column("inference_nodes", "update_required")
