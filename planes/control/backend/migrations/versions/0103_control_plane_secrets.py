"""The table of encrypted values is named for what it holds: control_plane_secrets.

``control_plane_config`` becomes ``control_plane_secrets`` and its key column
``config_key`` becomes ``secret_name``. Every row in it is a secret encrypted under the
configuration encryption key (``license_key``, ``oidc_client_secret``), and the old name
read like ``control_plane_settings``, which holds the plain settings. The rows and their
encrypted values are kept as they are: the associated data each value is encrypted with
names the secret, not the table.

Revision ID: 0103_control_plane_secrets
Revises: 0102_devops_agent_threads
Create Date: 2026-10-31
"""

from alembic import op

revision = "0103_control_plane_secrets"
down_revision = "0102_devops_agent_threads"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.rename_table("control_plane_config", "control_plane_secrets")
    with op.batch_alter_table("control_plane_secrets") as batch:
        batch.alter_column("config_key", new_column_name="secret_name")


def downgrade() -> None:
    with op.batch_alter_table("control_plane_secrets") as batch:
        batch.alter_column("secret_name", new_column_name="config_key")
    op.rename_table("control_plane_secrets", "control_plane_config")
