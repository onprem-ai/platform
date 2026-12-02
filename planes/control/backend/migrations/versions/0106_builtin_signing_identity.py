"""The built-in model catalog verifies the identity OnPrem AI signs its models with.

Every model OnPrem AI stores is signed with a certificate from the OnPrem AI Signing
Root CA whose subject alternative name is ``https://onprem.ai/signing/model-weights``;
the inference node carries that root, and such a certificate carries no OIDC issuer.
The built-in catalog ``onprem-ai`` was seeded from ``MODEL_STORAGE_SIGSTORE_IDENTITY``
and ``MODEL_STORAGE_SIGSTORE_ISSUER``, which were unset by default, so its policy was
"verification on, no signer", and downloads from it were on hold.

This migration sets the identity on that row only while it is still in that seed state:
verification on, no identity, no issuer. A policy an operator set (an identity, an
issuer, or verification off) is left as it is. No schema change.

Revision ID: 0106_builtin_signing_identity
Revises: 0105_beta_features_enabled
Create Date: 2026-11-02
"""

import sqlalchemy as sa
from alembic import op

revision = "0106_builtin_signing_identity"
down_revision = "0105_beta_features_enabled"
branch_labels = None
depends_on = None

BUILT_IN_MODEL_CATALOG_ID = "onprem-ai"
ONPREM_AI_MODEL_SIGNING_IDENTITY = "https://onprem.ai/signing/model-weights"


def upgrade() -> None:
    op.get_bind().execute(
        sa.text(
            "UPDATE model_catalogs SET model_storage_sigstore_identity = :identity "
            "WHERE model_catalog_id = :model_catalog_id "
            "AND model_storage_verify_signatures "
            "AND model_storage_sigstore_identity IS NULL "
            "AND model_storage_sigstore_issuer IS NULL"
        ),
        {
            "identity": ONPREM_AI_MODEL_SIGNING_IDENTITY,
            "model_catalog_id": BUILT_IN_MODEL_CATALOG_ID,
        },
    )


def downgrade() -> None:
    op.get_bind().execute(
        sa.text(
            "UPDATE model_catalogs SET model_storage_sigstore_identity = NULL "
            "WHERE model_catalog_id = :model_catalog_id "
            "AND model_storage_verify_signatures "
            "AND model_storage_sigstore_identity = :identity "
            "AND model_storage_sigstore_issuer IS NULL"
        ),
        {
            "identity": ONPREM_AI_MODEL_SIGNING_IDENTITY,
            "model_catalog_id": BUILT_IN_MODEL_CATALOG_ID,
        },
    )
