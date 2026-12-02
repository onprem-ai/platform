"""A deployed inference service records the API gateway paths its passthrough APIs answer
under.

A passthrough API's path_prefix in a deploy profile may name the routing model id
(``/{routing_model_id}/ocr``); the deploy fills it in and records the resulting
prefixes on the service, so a later deploy can be refused when another model name
already holds one of them, and the replica spec can carry them to the API gateway.
NULL for a service without a passthrough API. Services deployed before this column have none
recorded; they are routed by their model name as before until redeployed.

Revision ID: 0092_gateway_path_prefixes
Revises: 0091_model_image_tag_only
Create Date: 2026-10-16
"""

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0092_gateway_path_prefixes"
down_revision = "0091_model_image_tag_only"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "desired_inference_services",
        sa.Column("gateway_path_prefixes", postgresql.ARRAY(sa.Text()), nullable=True),
    )
    # Beside each prefix, in the same order, the prefix the engine receives instead.
    op.add_column(
        "desired_inference_services",
        sa.Column(
            "gateway_upstream_path_prefixes", postgresql.ARRAY(sa.Text()), nullable=True
        ),
    )
    op.create_check_constraint(
        "ck_desired_inference_services_gateway_path_prefixes_paired",
        "desired_inference_services",
        "(gateway_path_prefixes IS NULL) = (gateway_upstream_path_prefixes IS NULL) "
        "AND coalesce(cardinality(gateway_path_prefixes), 0) "
        "= coalesce(cardinality(gateway_upstream_path_prefixes), 0)",
    )


def downgrade() -> None:
    op.drop_constraint(
        "ck_desired_inference_services_gateway_path_prefixes_paired",
        "desired_inference_services",
    )
    op.drop_column("desired_inference_services", "gateway_upstream_path_prefixes")
    op.drop_column("desired_inference_services", "gateway_path_prefixes")
