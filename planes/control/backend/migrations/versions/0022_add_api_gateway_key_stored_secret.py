"""Add the opt-in encrypted API gateway key secret column.

Revision ID: 0022
Revises: 0021
"""

from alembic import op
import sqlalchemy as sa

revision = "0022"
down_revision = "0021"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "api_gateway_keys",
        # NULL -- the default and the state of every existing key -- means no
        # stored copy: the digest remains the only thing derived from the secret.
        # A value is the AES-GCM ciphertext of the secret, written only when the
        # administrator checked "Store API secret value" at create or regenerate.
        sa.Column("encrypted_secret_value", sa.Text(), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("api_gateway_keys", "encrypted_secret_value")
