"""A DevOps agent conversation holds the summaries its model reads instead of old messages.

``devops_agent_messages`` gets a fourth role, ``compaction_summary``: one more message of
the conversation, written when the conversation is compacted. Its ``content`` is the
summary, and its new column ``first_kept_position`` is the position of the oldest earlier
message the model still reads in full; the summary stands for every message before that
one. No message is deleted or changed: the page and the export keep the whole
conversation, and only what the model is sent starts at the newest summary
(docs/architecture/devops-agent.md, "Compaction").

``role`` is widened from 16 to 32 characters, because the new role's name is 18. Every
existing row keeps its role and gets no ``first_kept_position``, which the new check
requires of every row that is not a summary. The downgrade removes the summaries (the
conversations then read in full again, as before the first compaction) and restores the
column's width and the three roles.

Revision ID: 0137_agent_compaction_summary
Revises: 0136_drop_deploy_profile_index
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0137_agent_compaction_summary"
down_revision = "0136_drop_deploy_profile_index"
branch_labels = None
depends_on = None

TABLE = "devops_agent_messages"
ROLE_CHECK = "ck_devops_agent_messages_role"
FIRST_KEPT_ROLE_CHECK = "ck_devops_agent_messages_first_kept_position_role"
FIRST_KEPT_RANGE_CHECK = "ck_devops_agent_messages_first_kept_position_range"


def upgrade() -> None:
    with op.batch_alter_table(TABLE) as batch_op:
        batch_op.drop_constraint(ROLE_CHECK, type_="check")
        batch_op.alter_column(
            "role", existing_type=sa.String(16), type_=sa.String(32), existing_nullable=False
        )
        batch_op.add_column(sa.Column("first_kept_position", sa.Integer(), nullable=True))
        batch_op.create_check_constraint(
            ROLE_CHECK, "role IN ('user', 'assistant', 'tool', 'compaction_summary')"
        )
        batch_op.create_check_constraint(
            FIRST_KEPT_ROLE_CHECK,
            "(role = 'compaction_summary') = (first_kept_position IS NOT NULL)",
        )
        batch_op.create_check_constraint(
            FIRST_KEPT_RANGE_CHECK,
            "first_kept_position IS NULL OR "
            "(first_kept_position >= 0 AND first_kept_position <= position)",
        )


def downgrade() -> None:
    op.execute(sa.text(f"DELETE FROM {TABLE} WHERE role = 'compaction_summary'"))
    with op.batch_alter_table(TABLE) as batch_op:
        batch_op.drop_constraint(FIRST_KEPT_RANGE_CHECK, type_="check")
        batch_op.drop_constraint(FIRST_KEPT_ROLE_CHECK, type_="check")
        batch_op.drop_constraint(ROLE_CHECK, type_="check")
        batch_op.drop_column("first_kept_position")
        batch_op.alter_column(
            "role", existing_type=sa.String(32), type_=sa.String(16), existing_nullable=False
        )
        batch_op.create_check_constraint(ROLE_CHECK, "role IN ('user', 'assistant', 'tool')")
