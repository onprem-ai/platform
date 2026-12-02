"""The DevOps agent's conversations.

``devops_agent_threads``: one conversation with the DevOps agent, owned by the account
that started it, with the title the thread list shows. ``devops_agent_messages``: its
messages in order (the operator's question, the agent's answer, a tool call's result).
``devops_agent_tool_calls``: the tool calls an answer asked for. Deleting a thread
deletes its messages and tool calls. The tables start empty.

Revision ID: 0102_devops_agent_threads
Revises: 0101_machine_cp_address
Create Date: 2026-10-30
"""

import sqlalchemy as sa
from alembic import op

revision = "0102_devops_agent_threads"
down_revision = "0101_machine_cp_address"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "devops_agent_threads",
        sa.Column("devops_agent_thread_id", sa.Uuid(), primary_key=True),
        sa.Column(
            "owner_user_id", sa.Uuid(), sa.ForeignKey("users.user_id"), nullable=False
        ),
        sa.Column("title", sa.String(80), nullable=True),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("last_activity_at", sa.DateTime(timezone=True), nullable=False),
    )
    op.create_index(
        "ix_devops_agent_threads_owner_activity",
        "devops_agent_threads",
        ["owner_user_id", "last_activity_at"],
    )
    op.create_table(
        "devops_agent_messages",
        sa.Column(
            "devops_agent_thread_id",
            sa.Uuid(),
            sa.ForeignKey("devops_agent_threads.devops_agent_thread_id", ondelete="CASCADE"),
            nullable=False,
        ),
        sa.Column("position", sa.Integer(), nullable=False),
        sa.Column("role", sa.String(16), nullable=False),
        sa.Column("content", sa.Text(), nullable=False),
        sa.Column("tool_call_id", sa.String(128), nullable=True),
        sa.Column("stopped_by_operator", sa.Boolean(), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.PrimaryKeyConstraint("devops_agent_thread_id", "position"),
        sa.CheckConstraint("position >= 0", name="ck_devops_agent_messages_position"),
        sa.CheckConstraint(
            "role IN ('user', 'assistant', 'tool')", name="ck_devops_agent_messages_role"
        ),
        sa.CheckConstraint(
            "(role = 'tool') = (tool_call_id IS NOT NULL)",
            name="ck_devops_agent_messages_tool_call_id",
        ),
    )
    op.create_table(
        "devops_agent_tool_calls",
        sa.Column("devops_agent_thread_id", sa.Uuid(), nullable=False),
        sa.Column("message_position", sa.Integer(), nullable=False),
        sa.Column("call_index", sa.Integer(), nullable=False),
        sa.Column("tool_call_id", sa.String(128), nullable=False),
        sa.Column("tool_name", sa.String(128), nullable=False),
        sa.Column("arguments_json", sa.Text(), nullable=False),
        sa.PrimaryKeyConstraint("devops_agent_thread_id", "message_position", "call_index"),
        sa.ForeignKeyConstraint(
            ["devops_agent_thread_id", "message_position"],
            ["devops_agent_messages.devops_agent_thread_id", "devops_agent_messages.position"],
            ondelete="CASCADE",
        ),
        sa.CheckConstraint("call_index >= 0", name="ck_devops_agent_tool_calls_call_index"),
    )


def downgrade() -> None:
    op.drop_table("devops_agent_tool_calls")
    op.drop_table("devops_agent_messages")
    op.drop_index("ix_devops_agent_threads_owner_activity", table_name="devops_agent_threads")
    op.drop_table("devops_agent_threads")
