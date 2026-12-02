"""The inference API tunnel and metrics URLs are derived, no longer stored.

Every inference node connection reaches a control-plane machine's edge proxy on its
inference port (443 by default), told apart by the TLS server name the inference node
sends: joining, the management stream, the inference API tunnel and metrics writes
(docs/architecture/network-requirements.md, R2). The URLs an inference node receives
for the tunnel and for metrics are therefore built from the one control-plane address
for inference nodes (``advertised_management_address``) and the inference port
(``control_plane.control_plane_addresses``). A stored copy of either could only
disagree with that address, so the two columns go.

Revision ID: 0071_derived_node_endpoints
Revises: 0070_join_token_purpose
Create Date: 2026-10-04
"""

import sqlalchemy as sa
from alembic import op

revision = "0071_derived_node_endpoints"
down_revision = "0070_join_token_purpose"
branch_labels = None
depends_on = None


def upgrade() -> None:
    with op.batch_alter_table("control_plane_settings") as batch_op:
        batch_op.drop_column("inference_gateway_url")
        batch_op.drop_column("victoria_metrics_remote_write_url")


def downgrade() -> None:
    # The columns come back empty: a revision before this one delivers an endpoint
    # whose column is NULL disabled, and the operator states the URLs again.
    with op.batch_alter_table("control_plane_settings") as batch_op:
        batch_op.add_column(sa.Column("victoria_metrics_remote_write_url", sa.String(2048)))
        batch_op.add_column(sa.Column("inference_gateway_url", sa.String(2048)))
