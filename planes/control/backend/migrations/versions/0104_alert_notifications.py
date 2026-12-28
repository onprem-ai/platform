"""Alert notifications: the operator's Alertmanager configuration and templates.

``control_plane_settings`` gains two nullable text columns, edited on the Notifications
page (docs/architecture/metrics-and-observability.md):

- ``alertmanager_config``: the operator's Alertmanager configuration, secrets written as
  ``${NAME}`` references; NULL runs the shipped default, which sends nothing;
- ``alertmanager_templates``: the operator's notification templates; NULL uses
  Alertmanager's built-in ones.

Both start NULL, so an upgrade changes nothing that is sent. The references' values are
a row of ``control_plane_secrets`` and need no schema change.

Revision ID: 0104_alert_notifications
Revises: 0103_control_plane_secrets
Create Date: 2026-10-31
"""

import sqlalchemy as sa
from alembic import op

revision = "0104_alert_notifications"
down_revision = "0103_control_plane_secrets"
branch_labels = None
depends_on = None


def upgrade() -> None:
    with op.batch_alter_table("control_plane_settings") as batch:
        batch.add_column(sa.Column("alertmanager_config", sa.Text(), nullable=True))
        batch.add_column(sa.Column("alertmanager_templates", sa.Text(), nullable=True))


def downgrade() -> None:
    op.execute(sa.text("DELETE FROM control_plane_secrets WHERE secret_name = 'alertmanager_dotenv'"))
    with op.batch_alter_table("control_plane_settings") as batch:
        batch.drop_column("alertmanager_templates")
        batch.drop_column("alertmanager_config")
