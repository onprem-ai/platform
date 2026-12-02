"""Service API keys and smoke test results.

Two changes in one migration:

- ``api_gateway_keys`` gains a ``purpose`` column, and ``created_by_user_id``
  becomes nullable. A service key is created by the control plane itself at
  startup (the smoke test's key, the playground's key), not by an operator, so
  it has no creating user; ``purpose`` names which service it is for and lets
  the key manager find and replace its own rows on every boot. The gateway
  only reads the digest and the revoked timestamp, so the new column changes
  nothing for it.

- ``smoke_test_results`` records every verification request the control plane
  ran through the API gateway: one row per check, the pass or fail state, the
  HTTP status, the latency, and the failure detail. The /status page reads its
  uptime and event data from this table; VictoriaMetrics carries the trend
  series beside it.

Revision ID: 0031
Revises: 0028

This migration was first numbered 0028, an id the console log streams migration
had already taken, which forked the graph into two heads and broke
``alembic upgrade head`` on a fresh database. It is renumbered to 0031 and
re-parented onto the console log streams revision, ahead of 0029 (which drops
the ``purpose`` column this migration adds, so it must run after this one).
"""

import sqlalchemy as sa
from alembic import op

revision = "0030"
down_revision = "0028"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "api_gateway_keys",
        sa.Column("purpose", sa.Text(), nullable=True),
    )
    op.alter_column("api_gateway_keys", "created_by_user_id", nullable=True)
    op.create_index(
        "ix_api_gateway_keys_purpose",
        "api_gateway_keys",
        ["purpose"],
        unique=False,
    )
    op.create_table(
        "smoke_test_results",
        sa.Column(
            "smoke_test_result_id",
            sa.Uuid(),
            primary_key=True,
        ),
        sa.Column("inference_service_id", sa.String(64), nullable=False, index=True),
        sa.Column("routing_model_id", sa.String(128), nullable=False, index=True),
        sa.Column("checked_at", sa.DateTime(timezone=True), nullable=False, index=True),
        sa.Column("ok", sa.Boolean(), nullable=False),
        sa.Column("status_code", sa.Integer(), nullable=True),
        sa.Column("latency_ms", sa.Integer(), nullable=True),
        # The complete failure reason: the gateway's response detail, a
        # timeout, or a connection error -- whatever the check observed.
        sa.Column("error_detail", sa.Text(), nullable=True),
        # Which request shape ran, for reading a failure back: the gateway
        # path and the surface it targeted.
        sa.Column("request_target", sa.Text(), nullable=False),
    )


def downgrade() -> None:
    op.drop_table("smoke_test_results")
    op.drop_index("ix_api_gateway_keys_purpose", table_name="api_gateway_keys")
    op.alter_column("api_gateway_keys", "created_by_user_id", nullable=False)
    op.drop_column("api_gateway_keys", "purpose")
