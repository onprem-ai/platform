"""The console log stream's start-observed flag.

Revision ID: 0042_console_log_start_observed
Revises: 0041_adoption_resolved_by
Create Date: 2026-09-20
"""

from alembic import op
import sqlalchemy as sa

revision = "0042_console_log_start_observed"
down_revision = "0041_adoption_resolved_by"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "console_log_streams",
        sa.Column(
            "start_observed",
            sa.Boolean(),
            nullable=False,
            server_default=sa.false(),
        ),
    )


def downgrade() -> None:
    op.drop_column("console_log_streams", "start_observed")
