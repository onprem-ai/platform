"""The edge proxy terminates inference node TLS: the node-facing server certificates go.

The edge proxy terminates every inference node connection on the inference port and
forwards it in plaintext HTTP/2 to the control plane and the API gateway, presenting
its ``edge-inference-api`` certificate. The server certificates the control plane
issued for the connections the edge used to pass through, ``management`` (the
management and enrollment listeners), ``inference-api-tunnel`` (the API gateway's
tunnel listener) and ``edge-metrics`` (the metrics writes), are no longer presented by
anything, so their rows go. The API gateway no longer joins for a certificate, so the
join tokens the init step made for it go too, and a join token's purpose is an
inference node's only.

Nothing downgrades back into the removed rows: they are certificates nothing presents,
and the downgrade only widens the purpose check again.

Revision ID: 0077_edge_terminates_node_tls
Revises: 0076_gpu_health_monitoring
Create Date: 2026-10-05
"""

from alembic import op

revision = "0077_edge_terminates_node_tls"
down_revision = "0076_gpu_health_monitoring"
branch_labels = None
depends_on = None

def upgrade() -> None:
    op.execute(
        "DELETE FROM issued_certificates WHERE certificate_kind = 'server' AND endpoint IN "
        "('management', 'inference-api-tunnel', 'edge-metrics')"
    )
    op.execute(
        "DELETE FROM inference_node_join_tokens WHERE join_token_purpose = "
        "'control-plane-component:inference-api-tunnel'"
    )
    op.drop_constraint(
        "ck_inference_node_join_tokens_purpose", "inference_node_join_tokens", type_="check"
    )
    op.create_check_constraint(
        "ck_inference_node_join_tokens_purpose",
        "inference_node_join_tokens",
        "join_token_purpose IN ('inference-node')",
    )


def downgrade() -> None:
    op.drop_constraint(
        "ck_inference_node_join_tokens_purpose", "inference_node_join_tokens", type_="check"
    )
    op.create_check_constraint(
        "ck_inference_node_join_tokens_purpose",
        "inference_node_join_tokens",
        "join_token_purpose IN "
        "('inference-node', 'control-plane-component:inference-api-tunnel')",
    )
