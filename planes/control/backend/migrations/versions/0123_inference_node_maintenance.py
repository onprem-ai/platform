"""Inference node maintenance: the node owns it and reports it, the control plane records
what it reported (docs/architecture/inference-node-maintenance.md).

- ``observed_inference_node_maintenance``: the maintenance each node last reported, one
  row per node of a release that reports maintenance.
- The administrative state ``maintenance`` ends: ``administrative_state`` keeps
  ``active`` and ``removed``. A node marked ``maintenance`` was only labelled, nothing
  acted on it; it becomes ``active``, and the release notes tell the operator to start
  a real maintenance from its card where it is still meant.

The downgrade drops the table and restores the check; the nodes stay ``active``.

Revision ID: 0123_inference_node_maintenance
Revises: 0122_deploy_profile_path
Create Date: 2026-11-14
"""

from datetime import UTC, datetime

import sqlalchemy as sa
from alembic import op

revision = "0123_inference_node_maintenance"
down_revision = "0122_deploy_profile_path"
branch_labels = None
depends_on = None

TABLE = "observed_inference_node_maintenance"
ADMINISTRATIVE_STATE_CHECK = "ck_inference_nodes_administrative_state"


def upgrade() -> None:
    op.create_table(
        TABLE,
        sa.Column(
            "inference_node_id",
            sa.Uuid(),
            sa.ForeignKey("inference_nodes.inference_node_id", ondelete="CASCADE"),
            primary_key=True,
        ),
        sa.Column("phase", sa.String(length=32), nullable=False),
        sa.Column("reason", sa.String(length=32), nullable=True),
        sa.Column("note", sa.Text(), nullable=True),
        sa.Column("requester_kind", sa.String(length=32), nullable=True),
        sa.Column("requester_value", sa.String(length=255), nullable=True),
        sa.Column("grace_period_ends_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("changed_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("observed_at", sa.DateTime(timezone=True), nullable=False),
        sa.CheckConstraint(
            "phase IN ('accepting-work', 'entering-maintenance', 'in-maintenance')",
            name="ck_observed_inference_node_maintenance_phase",
        ),
        sa.CheckConstraint(
            "reason IS NULL OR reason IN ('operator-requested', 'software-update', 'machine-shutdown')",
            name="ck_observed_inference_node_maintenance_reason",
        ),
        sa.CheckConstraint(
            "requester_kind IS NULL OR requester_kind IN "
            "('control-plane-request', 'node-command-user', 'node-automatic')",
            name="ck_observed_inference_node_maintenance_requester_kind",
        ),
    )

    # A node labelled maintenance was only labelled: nothing acted on it. It becomes
    # active; the release notes tell the operator to start a real maintenance from its
    # card where it is still meant.
    op.execute(
        sa.text(
            "UPDATE inference_nodes SET administrative_state = 'active', "
            "administrative_state_changed_at = :now WHERE administrative_state = 'maintenance'"
        ).bindparams(now=datetime.now(UTC))
    )

    with op.batch_alter_table("inference_nodes") as batch_op:
        batch_op.drop_constraint(ADMINISTRATIVE_STATE_CHECK, type_="check")
        batch_op.create_check_constraint(
            ADMINISTRATIVE_STATE_CHECK, "administrative_state IN ('active', 'removed')"
        )


def downgrade() -> None:
    with op.batch_alter_table("inference_nodes") as batch_op:
        batch_op.drop_constraint(ADMINISTRATIVE_STATE_CHECK, type_="check")
        batch_op.create_check_constraint(
            ADMINISTRATIVE_STATE_CHECK, "administrative_state IN ('active', 'maintenance', 'removed')"
        )
    op.drop_table(TABLE)
