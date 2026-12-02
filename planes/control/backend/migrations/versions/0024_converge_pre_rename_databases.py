"""Converge databases that applied the pre-rename 0006, 0008, 0010 and 0012.

Those four revisions were edited in place after databases had already applied
them, so a database can sit at the head revision with the old column names and
still crash every query that names the new ones. This migration inspects each
table and brings such a database to the current column set, leaving databases
that were built from the edited revisions untouched.

Do not edit a migration that any database has already applied: the revision is
frozen the moment it runs, and the change gets a new revision like this one
instead.

The renames this migration performs, all data-preserving:

- ``control_plane_settings.ai_gateway_public_url`` becomes
  ``api_gateway_public_base_url``, and ``api_gateway_lan_base_url`` arrives
  NULL because no old database ever held a LAN base URL.
- ``catalog_config_id`` becomes ``deploy_profile_id`` on
  ``desired_inference_node_model_images``, ``desired_inference_node_model_weights``
  and ``desired_inference_services``.
- ``desired_inference_services`` loses the one-service-per-profile unique
  constraint ``uq_desired_inference_services_catalog_config_id`` (any number of
  services may now come from one profile), gains the ``routing_model_id``
  column NULL (no old database ever held a routing model name), and gains the
  plain indexes on both columns.

Revision ID: 0024
Revises: 0023
"""

from alembic import op
import sqlalchemy as sa

revision = "0024"
down_revision = "0023"
branch_labels = None
depends_on = None

# The catalog_config_id renames, in migration order.
CATALOG_TABLES = (
    "desired_inference_node_model_images",
    "desired_inference_node_model_weights",
    "desired_inference_services",
)


def _column_names(inspector, table):
    return {column["name"] for column in inspector.get_columns(table)}


def upgrade() -> None:
    inspector = sa.inspect(op.get_bind())
    tables = inspector.get_table_names()

    if "control_plane_settings" in tables:
        columns = _column_names(inspector, "control_plane_settings")
        if "ai_gateway_public_url" in columns:
            op.alter_column(
                "control_plane_settings",
                "ai_gateway_public_url",
                new_column_name="api_gateway_public_base_url",
            )
        if "api_gateway_lan_base_url" not in columns:
            op.add_column(
                "control_plane_settings",
                sa.Column("api_gateway_lan_base_url", sa.String(length=2048), nullable=True),
            )

    if "desired_inference_services" in tables:
        indexes = {
            index["name"] for index in inspector.get_indexes("desired_inference_services")
        }
        unique_constraints = {
            constraint["name"]
            for constraint in inspector.get_unique_constraints("desired_inference_services")
        }
        if "uq_desired_inference_services_catalog_config_id" in unique_constraints:
            # PostgreSQL holds the uniqueness as a constraint with a backing
            # index; batch_alter_table emits DROP CONSTRAINT there and
            # recreates the table on SQLite, which has no DROP CONSTRAINT.
            with op.batch_alter_table("desired_inference_services") as batch:
                batch.drop_constraint(
                    "uq_desired_inference_services_catalog_config_id", type_="unique"
                )
        elif "uq_desired_inference_services_catalog_config_id" in indexes:
            op.drop_index(
                "uq_desired_inference_services_catalog_config_id",
                table_name="desired_inference_services",
            )

    for table in CATALOG_TABLES:
        if table not in tables:
            continue
        if "catalog_config_id" in _column_names(inspector, table):
            op.alter_column(table, "catalog_config_id", new_column_name="deploy_profile_id")

    if "desired_inference_services" in tables:
        columns = _column_names(inspector, "desired_inference_services")
        indexes = {
            index["name"] for index in inspector.get_indexes("desired_inference_services")
        }
        if "routing_model_id" not in columns:
            op.add_column(
                "desired_inference_services",
                sa.Column("routing_model_id", sa.String(length=255), nullable=True),
            )
        if "ix_desired_inference_services_deploy_profile_id" not in indexes:
            op.create_index(
                "ix_desired_inference_services_deploy_profile_id",
                "desired_inference_services",
                ["deploy_profile_id"],
            )
        if "ix_desired_inference_services_routing_model_id" not in indexes:
            op.create_index(
                "ix_desired_inference_services_routing_model_id",
                "desired_inference_services",
                ["routing_model_id"],
            )


def downgrade() -> None:
    inspector = sa.inspect(op.get_bind())
    tables = inspector.get_table_names()

    if "desired_inference_services" in tables:
        indexes = {
            index["name"] for index in inspector.get_indexes("desired_inference_services")
        }
        if "ix_desired_inference_services_routing_model_id" in indexes:
            op.drop_index(
                "ix_desired_inference_services_routing_model_id",
                table_name="desired_inference_services",
            )
        if "routing_model_id" in _column_names(inspector, "desired_inference_services"):
            op.drop_column("desired_inference_services", "routing_model_id")
        if "ix_desired_inference_services_deploy_profile_id" in indexes:
            op.drop_index(
                "ix_desired_inference_services_deploy_profile_id",
                table_name="desired_inference_services",
            )

    for table in reversed(CATALOG_TABLES):
        if table not in tables:
            continue
        if "deploy_profile_id" in _column_names(inspector, table):
            op.alter_column(table, "deploy_profile_id", new_column_name="catalog_config_id")

    # Recreating the unique constraint fails loudly when the database holds
    # two services from one profile, which the current schema allows; that
    # failure is the downgrade telling the operator the data no longer fits
    # the old shape, not a defect to work around.
    if "desired_inference_services" in tables:
        unique_constraints = {
            constraint["name"]
            for constraint in inspector.get_unique_constraints("desired_inference_services")
        }
        indexes = {
            index["name"] for index in inspector.get_indexes("desired_inference_services")
        }
        if (
            "uq_desired_inference_services_catalog_config_id" not in unique_constraints
            and "uq_desired_inference_services_catalog_config_id" not in indexes
        ):
            with op.batch_alter_table("desired_inference_services") as batch:
                batch.create_unique_constraint(
                    "uq_desired_inference_services_catalog_config_id",
                    ["catalog_config_id"],
                )

    if "control_plane_settings" in tables:
        columns = _column_names(inspector, "control_plane_settings")
        if "api_gateway_lan_base_url" in columns:
            op.drop_column("control_plane_settings", "api_gateway_lan_base_url")
        if "api_gateway_public_base_url" in columns:
            op.alter_column(
                "control_plane_settings",
                "api_gateway_public_base_url",
                new_column_name="ai_gateway_public_url",
            )
