"""A join token names what it is for: an inference node, or one control-plane component.

The init step makes a join token for each control-plane component that has no valid
server certificate (today the API gateway's inference API tunnel); the component makes
its own key and trades the token for its certificate. A component's token must never
add an inference node, and an inference node's token must never give a component its
certificate, so the token row says which it is. Every token stored before this
revision was made by the Add Inference Node dialog or the installer, for an inference
node. docs/architecture/certificate-management.md, "Joining".

Revision ID: 0070_join_token_purpose
Revises: 0069_inference_gateway_grpcs
Create Date: 2026-10-03
"""

import sqlalchemy as sa
from alembic import op

revision = "0070_join_token_purpose"
down_revision = "0069_inference_gateway_grpcs"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_node_join_tokens",
        sa.Column(
            "join_token_purpose",
            sa.String(64),
            nullable=False,
            server_default="inference-node",
        ),
    )
    op.create_check_constraint(
        "ck_inference_node_join_tokens_purpose",
        "inference_node_join_tokens",
        "join_token_purpose IN "
        "('inference-node', 'control-plane-component:inference-api-tunnel')",
    )


def downgrade() -> None:
    op.drop_constraint(
        "ck_inference_node_join_tokens_purpose", "inference_node_join_tokens", type_="check"
    )
    op.drop_column("inference_node_join_tokens", "join_token_purpose")
