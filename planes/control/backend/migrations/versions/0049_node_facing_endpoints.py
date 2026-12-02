"""The node-facing endpoints and the catalog signing policy: operator choices.

The three addresses inference nodes use to reach this control plane's services
move from environment variables to the settings row, where the Configuration
page edits them (the environment values are installation-time seeds, adopted
once at the row's creation and never read again). The model catalog gains the
signing policy for the model weights it serves, and each desired model weight
records the catalog it was requested from, so the policy a node verifies with
is the policy of the catalog its weights came from.

Revision ID: 0049_node_facing_endpoints
Revises: 0048_env_files
Create Date: 2026-09-25
"""

from alembic import op
import sqlalchemy as sa

revision = "0049_node_facing_endpoints"
down_revision = "0048_env_files"
branch_labels = None
depends_on = None

DEFAULT_MODEL_CATALOG_ID = "onprem-ai"


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column("advertised_management_address", sa.String(length=255)),
    )
    op.add_column(
        "control_plane_settings",
        sa.Column("inference_gateway_url", sa.String(length=2048)),
    )
    op.add_column(
        "control_plane_settings",
        sa.Column("victoria_metrics_remote_write_url", sa.String(length=2048)),
    )
    op.add_column(
        "model_catalogs",
        sa.Column(
            "model_storage_verify_signatures",
            sa.Boolean(),
            nullable=False,
            server_default=sa.true(),
        ),
    )
    op.add_column(
        "model_catalogs",
        sa.Column("model_storage_sigstore_identity", sa.String(length=255)),
    )
    op.add_column(
        "model_catalogs",
        sa.Column("model_storage_sigstore_issuer", sa.String(length=255)),
    )
    # Pre-column desired model weights were requested from the built-in
    # catalog, the only catalog that existed; migration 0027 recorded the
    # same origin for pre-catalog inference services. batch_alter_table
    # because SQLite has no ALTER COLUMN of its own: the batch form recreates
    # the table there and alters in place on PostgreSQL.
    op.add_column(
        "desired_inference_node_model_weights",
        sa.Column("model_catalog_id", sa.String(length=64), nullable=True),
    )
    op.execute(
        f"UPDATE desired_inference_node_model_weights "
        f"SET model_catalog_id = '{DEFAULT_MODEL_CATALOG_ID}' "
        f"WHERE model_catalog_id IS NULL"
    )
    with op.batch_alter_table("desired_inference_node_model_weights") as batch_operation:
        batch_operation.alter_column(
            "model_catalog_id",
            existing_type=sa.String(length=64),
            nullable=False,
        )


def downgrade() -> None:
    with op.batch_alter_table("desired_inference_node_model_weights") as batch_operation:
        batch_operation.alter_column(
            "model_catalog_id",
            existing_type=sa.String(length=64),
            nullable=True,
        )
    op.drop_column("desired_inference_node_model_weights", "model_catalog_id")
    op.drop_column("model_catalogs", "model_storage_sigstore_issuer")
    op.drop_column("model_catalogs", "model_storage_sigstore_identity")
    op.drop_column("model_catalogs", "model_storage_verify_signatures")
    op.drop_column("control_plane_settings", "victoria_metrics_remote_write_url")
    op.drop_column("control_plane_settings", "inference_gateway_url")
    op.drop_column("control_plane_settings", "advertised_management_address")
