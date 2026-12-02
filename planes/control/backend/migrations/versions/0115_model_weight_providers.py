"""The signing policy belongs to the model weight provider, not to the catalog.

``model_weight_providers`` holds one row per provider (``onprem-ai``, ``huggingface``)
with the signing policy for the weights downloaded from it. The policy was three columns
on every catalog, so one inference node holding weights from two catalogs with
different policies was refused. The migration takes the policy of the default catalog
``onprem-ai`` (the one the installation was seeded with) for both providers, and drops
the catalog columns.

The downgrade restores the columns, every catalog with the ``onprem-ai`` provider's
policy, and drops the table.

Revision ID: 0115_model_weight_providers
Revises: 0114_longer_ids_and_text_reasons
Create Date: 2026-11-07
"""

from datetime import UTC, datetime

import sqlalchemy as sa
from alembic import op

revision = "0115_model_weight_providers"
down_revision = "0114_longer_ids_and_text_reasons"
branch_labels = None
depends_on = None

_PROVIDERS = ("onprem-ai", "huggingface")
#: The signer OnPrem AI's model weights carry (control_plane.config).
_ONPREM_AI_IDENTITY = "https://onprem.ai/signing/model-weights"


def upgrade() -> None:
    providers = op.create_table(
        "model_weight_providers",
        sa.Column("provider", sa.String(length=64), primary_key=True),
        sa.Column("verify_signatures", sa.Boolean(), nullable=False, server_default=sa.true()),
        sa.Column("sigstore_identity", sa.String(length=255), nullable=True),
        sa.Column("sigstore_issuer", sa.String(length=255), nullable=True),
        sa.Column("updated_at", sa.DateTime(timezone=True), nullable=False),
    )
    connection = op.get_bind()
    default = connection.execute(
        sa.text(
            "SELECT model_storage_verify_signatures, model_storage_sigstore_identity, "
            "model_storage_sigstore_issuer FROM model_catalogs WHERE model_catalog_id = 'onprem-ai'"
        )
    ).first()
    verify, identity, issuer = (
        (bool(default[0]), default[1], default[2]) if default is not None else (True, _ONPREM_AI_IDENTITY, None)
    )
    now = datetime.now(UTC)
    op.bulk_insert(
        providers,
        [
            {
                "provider": provider,
                "verify_signatures": verify,
                "sigstore_identity": identity,
                "sigstore_issuer": issuer,
                "updated_at": now,
            }
            for provider in _PROVIDERS
        ],
    )
    with op.batch_alter_table("model_catalogs") as batch_op:
        batch_op.drop_column("model_storage_verify_signatures")
        batch_op.drop_column("model_storage_sigstore_identity")
        batch_op.drop_column("model_storage_sigstore_issuer")


def downgrade() -> None:
    with op.batch_alter_table("model_catalogs") as batch_op:
        batch_op.add_column(
            sa.Column("model_storage_verify_signatures", sa.Boolean(), nullable=False, server_default=sa.true())
        )
        batch_op.add_column(sa.Column("model_storage_sigstore_identity", sa.String(length=255), nullable=True))
        batch_op.add_column(sa.Column("model_storage_sigstore_issuer", sa.String(length=255), nullable=True))
    for column, source in (
        ("model_storage_verify_signatures", "verify_signatures"),
        ("model_storage_sigstore_identity", "sigstore_identity"),
        ("model_storage_sigstore_issuer", "sigstore_issuer"),
    ):
        op.execute(
            f"UPDATE model_catalogs SET {column} = "
            f"(SELECT {source} FROM model_weight_providers WHERE provider = 'onprem-ai') "
            "WHERE EXISTS (SELECT 1 FROM model_weight_providers WHERE provider = 'onprem-ai')"
        )
    op.drop_table("model_weight_providers")
