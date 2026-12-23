"""An inference service may run a deploy profile that is in no model catalog.

``desired_inference_services.model_catalog_id`` becomes nullable: a deploy that sent the
whole profile in the request made the service from no catalog, and NULL says so. The
service's profile is its deployed profile snapshot, as for every service.

The downgrade refuses while such a service exists: the earlier release has no way to say
"no catalog", and any catalog id written in its place would be invented.

Revision ID: 0140_service_of_no_catalog
Revises: 0139_audit_trigger_kind_mcp
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0140_service_of_no_catalog"
down_revision = "0139_audit_trigger_kind_mcp"
branch_labels = None
depends_on = None

TABLE = "desired_inference_services"


def upgrade() -> None:
    with op.batch_alter_table(TABLE) as batch_op:
        batch_op.alter_column("model_catalog_id", existing_type=sa.String(64), nullable=True)


def downgrade() -> None:
    services = op.get_bind().scalar(
        sa.text(f"SELECT count(*) FROM {TABLE} WHERE model_catalog_id IS NULL")
    )
    if services:
        raise RuntimeError(
            f"{services} inference services run a deploy profile that is in no model catalog, "
            "which the earlier release cannot hold. Save each one's profile into a catalog "
            "(POST /api/v1/model-catalog/catalogs/files/save-running-deploy-profile) or "
            "undeploy it, then downgrade again."
        )
    with op.batch_alter_table(TABLE) as batch_op:
        batch_op.alter_column("model_catalog_id", existing_type=sa.String(64), nullable=False)
