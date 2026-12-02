"""Record every deploy profile that requested a model weight or a model image.

- ``desired_inference_node_model_weight_requests`` and
  ``desired_inference_node_model_image_requests``: one row per (inference node, artifact,
  model catalog, deploy profile), with the catalog revision the profile was read at and
  its name and subtitle as the catalog listed them. A download request and a deploy both
  write them; removing the artifact removes them.
- ``desired_inference_node_model_weights.deploy_profile_id`` and
  ``desired_inference_node_model_images.deploy_profile_id`` are dropped: they recorded
  only the first profile that asked, and the request rows record every one.

The backfill turns each dropped value into one request row. A model weight row records
its catalog, so every weight gets its row. A model image row never did: its row names a
catalog only when exactly one catalog holds a deploy profile with that id, and otherwise
the image has no request row and shows as not linked to a deploy profile, rather than
being assigned a catalog it may not have come from. The revision and the display name of
a backfilled row are NULL: what the profile was when it was requested was never recorded.

The downgrade restores the dropped columns from the earliest request of each artifact.
It refuses when an artifact has no request row, naming each one, because the column it
restores is NOT NULL and nothing records which profile such an artifact belonged to.

Revision ID: 0058_model_artifact_requests
Revises: 0057_gpu_memory_allocation
Create Date: 2026-09-29
"""

from alembic import op
import sqlalchemy as sa

revision = "0058_model_artifact_requests"
down_revision = "0057_gpu_memory_allocation"
branch_labels = None
depends_on = None

WEIGHTS = "desired_inference_node_model_weights"
IMAGES = "desired_inference_node_model_images"
WEIGHT_REQUESTS = "desired_inference_node_model_weight_requests"
IMAGE_REQUESTS = "desired_inference_node_model_image_requests"


def _request_columns() -> list[sa.Column]:
    """The columns both request tables share after their artifact key."""
    return [
        sa.Column("model_catalog_id", sa.String(length=64), nullable=False),
        sa.Column("deploy_profile_id", sa.String(length=255), nullable=False),
        sa.Column("model_catalog_revision_id", sa.String(length=80), nullable=True),
        sa.Column("deploy_profile_display_name", sa.String(length=255), nullable=True),
        sa.Column(
            "deploy_profile_display_name_subtitle", sa.String(length=255), nullable=True
        ),
        sa.Column("requested_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("requested_by_user_id", sa.Uuid(), nullable=True),
    ]


def upgrade() -> None:
    op.create_table(
        WEIGHT_REQUESTS,
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("provider", sa.String(length=64), nullable=False),
        sa.Column("model_weight_id", sa.String(length=255), nullable=False),
        *_request_columns(),
        sa.PrimaryKeyConstraint(
            "inference_node_id",
            "provider",
            "model_weight_id",
            "model_catalog_id",
            "deploy_profile_id",
            name="pk_desired_inference_node_model_weight_requests",
        ),
        sa.ForeignKeyConstraint(
            ["inference_node_id", "provider", "model_weight_id"],
            [f"{WEIGHTS}.inference_node_id", f"{WEIGHTS}.provider", f"{WEIGHTS}.model_weight_id"],
            name="fk_model_weight_requests_model_weight",
        ),
    )
    op.create_table(
        IMAGE_REQUESTS,
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("model_image_id", sa.String(length=512), nullable=False),
        *_request_columns(),
        sa.PrimaryKeyConstraint(
            "inference_node_id",
            "model_image_id",
            "model_catalog_id",
            "deploy_profile_id",
            name="pk_desired_inference_node_model_image_requests",
        ),
        sa.ForeignKeyConstraint(
            ["inference_node_id", "model_image_id"],
            [f"{IMAGES}.inference_node_id", f"{IMAGES}.model_image_id"],
            name="fk_model_image_requests_model_image",
        ),
    )
    op.execute(
        f"INSERT INTO {WEIGHT_REQUESTS} "
        "(inference_node_id, provider, model_weight_id, model_catalog_id, deploy_profile_id, "
        "model_catalog_revision_id, deploy_profile_display_name, "
        "deploy_profile_display_name_subtitle, requested_at, requested_by_user_id) "
        "SELECT inference_node_id, provider, model_weight_id, model_catalog_id, "
        "deploy_profile_id, NULL, NULL, NULL, requested_at, requested_by_user_id "
        f"FROM {WEIGHTS}"
    )
    # An image's catalog is the one catalog holding a profile with its id; an id two
    # catalogs hold, or none does, leaves the image without a request row.
    op.execute(
        f"INSERT INTO {IMAGE_REQUESTS} "
        "(inference_node_id, model_image_id, model_catalog_id, deploy_profile_id, "
        "model_catalog_revision_id, deploy_profile_display_name, "
        "deploy_profile_display_name_subtitle, requested_at, requested_by_user_id) "
        "SELECT images.inference_node_id, images.model_image_id, "
        "profiles.model_catalog_id, images.deploy_profile_id, NULL, NULL, NULL, "
        "images.requested_at, images.requested_by_user_id "
        f"FROM {IMAGES} AS images "
        "JOIN model_catalog_deploy_profiles AS profiles "
        "ON profiles.deploy_profile_id = images.deploy_profile_id "
        "WHERE (SELECT COUNT(*) FROM model_catalog_deploy_profiles AS others "
        "WHERE others.deploy_profile_id = images.deploy_profile_id) = 1"
    )
    with op.batch_alter_table(WEIGHTS) as batch:
        batch.drop_column("deploy_profile_id")
    with op.batch_alter_table(IMAGES) as batch:
        batch.drop_column("deploy_profile_id")


def _refuse_artifacts_without_a_request(connection: sa.Connection) -> None:
    unlinked_weights = connection.execute(
        sa.text(
            f"SELECT provider, model_weight_id FROM {WEIGHTS} AS weights "
            f"WHERE NOT EXISTS (SELECT 1 FROM {WEIGHT_REQUESTS} AS requests "
            "WHERE requests.inference_node_id = weights.inference_node_id "
            "AND requests.provider = weights.provider "
            "AND requests.model_weight_id = weights.model_weight_id)"
        )
    ).all()
    unlinked_images = connection.execute(
        sa.text(
            f"SELECT model_image_id FROM {IMAGES} AS images "
            f"WHERE NOT EXISTS (SELECT 1 FROM {IMAGE_REQUESTS} AS requests "
            "WHERE requests.inference_node_id = images.inference_node_id "
            "AND requests.model_image_id = images.model_image_id)"
        )
    ).all()
    if unlinked_weights or unlinked_images:
        names = [f"model weight {provider}/{model_weight_id}" for provider, model_weight_id in unlinked_weights]
        names += [f"model image {model_image_id}" for (model_image_id,) in unlinked_images]
        raise RuntimeError(
            "Migration 0058 cannot be downgraded: the restored deploy_profile_id column "
            "is NOT NULL, and no deploy profile is recorded for "
            + ", ".join(sorted(set(names)))
            + ". Remove these artifacts from their inference nodes, then downgrade again."
        )


def _earliest_request_profile(requests: str, key_columns: tuple[str, ...], artifacts: str) -> str:
    """The deploy profile of an artifact's earliest request, as a correlated subquery."""
    matches = " AND ".join(f"requests.{column} = {artifacts}.{column}" for column in key_columns)
    return (
        f"(SELECT requests.deploy_profile_id FROM {requests} AS requests WHERE {matches} "
        "ORDER BY requests.requested_at, requests.model_catalog_id, requests.deploy_profile_id "
        "LIMIT 1)"
    )


def downgrade() -> None:
    _refuse_artifacts_without_a_request(op.get_bind())
    op.add_column(WEIGHTS, sa.Column("deploy_profile_id", sa.String(length=255), nullable=True))
    op.add_column(IMAGES, sa.Column("deploy_profile_id", sa.String(length=255), nullable=True))
    op.execute(
        f"UPDATE {WEIGHTS} SET deploy_profile_id = "
        + _earliest_request_profile(
            WEIGHT_REQUESTS, ("inference_node_id", "provider", "model_weight_id"), WEIGHTS
        )
    )
    op.execute(
        f"UPDATE {IMAGES} SET deploy_profile_id = "
        + _earliest_request_profile(IMAGE_REQUESTS, ("inference_node_id", "model_image_id"), IMAGES)
    )
    with op.batch_alter_table(WEIGHTS) as batch:
        batch.alter_column("deploy_profile_id", existing_type=sa.String(length=255), nullable=False)
    with op.batch_alter_table(IMAGES) as batch:
        batch.alter_column("deploy_profile_id", existing_type=sa.String(length=255), nullable=False)
    op.drop_table(IMAGE_REQUESTS)
    op.drop_table(WEIGHT_REQUESTS)
