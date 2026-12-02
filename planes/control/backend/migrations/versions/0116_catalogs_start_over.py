"""Every catalog starts over: one git catalog, the official one, with a generated id.

A one-time step of the 5.2 release, while the platform is in its closed beta:

- Every inference service is undeployed: its rows are deleted, so each inference
  node's next desired state no longer lists its replicas and the node stops them. The
  model weights and images stay on the nodes, so deploying again downloads nothing.
- Every catalog is removed: its registry row, its revisions, its deploy-profile index,
  and the requests that named a deploy profile of it (the model weights and images
  they asked for stay).
- ``model_catalogs`` takes the shape every catalog has from now on: an id the control
  plane generates (a UUID) and an optional unique ``name``; a git repository on the
  control plane's catalog git server, which may follow an upstream repository
  (``source_location``, optional) at a branch, tag or commit (``git_ref``), below a
  subdirectory (``git_subdirectory``). The ``display_name`` and ``source_type`` columns
  go: every catalog is a git repository.
- ``desired_inference_services`` gains ``deployed_profile_snapshot_digest``: every
  service is deployed from now on with a copy of its deploy profile's directory, so it
  never depends on its catalog again (``control_plane.deployed_profile_snapshots``).
  No service row is left above, so none needs a value.
- A deploy profile's content digest (the tree digest of its directory) is indexed with
  it (``model_catalog_deploy_profiles.deploy_profile_digest``), and the model weight and
  image requests record that digest instead of the catalog revision they were read at:
  whether a profile changed since a download is a comparison of its own content, and no
  request holds a catalog revision back.
- ``model_catalogs.draft_of_model_catalog_id``: a draft is a catalog row naming the
  catalog it drafts for; its content is a ``drafts/<name>`` branch of that catalog's
  repository.
- The official catalog is registered: https://github.com/onprem-ai/deployment-catalog,
  ``main``, the whole repository (no subdirectory: its GPU directories sit at the root).
  The control plane imports it after it starts.

The catalogs' bytes in object storage (``model-catalogs/``) are deleted by the control
plane at its next start (``control_plane.catalog_sources.remove_retired_catalog_content``);
a migration cannot reach object storage.

There is no downgrade: the removed catalogs and services are not kept anywhere. The
update saves the database before its migrations and restores the save when it goes back.

Revision ID: 0116_catalogs_start_over
Revises: 0115_model_weight_providers
Create Date: 2026-11-07
"""

import uuid
from datetime import UTC, datetime

import sqlalchemy as sa
from alembic import op

revision = "0116_catalogs_start_over"
down_revision = "0115_model_weight_providers"
branch_labels = None
depends_on = None

#: The official catalog every installation follows from now on.
OFFICIAL_REPOSITORY_URL = "https://github.com/onprem-ai/deployment-catalog"
OFFICIAL_GIT_REF = "main"
#: None: the whole repository is the catalog.
OFFICIAL_GIT_SUBDIRECTORY = None


def upgrade() -> None:
    now = datetime.now(UTC)
    # Undeploy every inference service by deleting its rows: the nodes stop the
    # replicas their desired state no longer lists. A service row without a snapshot
    # could not take the new column anyway.
    for table in (
        "desired_inference_service_replica_gpu_assignments",
        "desired_inference_service_replica_model_weight_directories",
        "desired_inference_service_replica_model_images",
        "desired_inference_service_replica_env_file_attachments",
        "desired_inference_service_replica_pinned_env_files",
        "desired_inference_service_replicas",
        "desired_inference_service_env_file_attachments",
        "desired_inference_services",
    ):
        op.execute(f"DELETE FROM {table}")
    with op.batch_alter_table("desired_inference_services") as batch:
        batch.add_column(sa.Column("deployed_profile_snapshot_digest", sa.String(length=80), nullable=False))
    # The requests that named a catalog's deploy profile; the weights and images stay.
    op.execute("DELETE FROM desired_inference_node_model_weight_requests")
    op.execute("DELETE FROM desired_inference_node_model_image_requests")
    op.execute("DELETE FROM model_catalog_deploy_profiles")
    with op.batch_alter_table("model_catalog_deploy_profiles") as batch:
        batch.add_column(sa.Column("deploy_profile_digest", sa.String(length=80), nullable=False))
    for table in ("desired_inference_node_model_weight_requests", "desired_inference_node_model_image_requests"):
        with op.batch_alter_table(table) as batch:
            batch.drop_column("model_catalog_revision_id")
            batch.add_column(sa.Column("deploy_profile_digest", sa.String(length=80), nullable=False))
    op.execute("DELETE FROM model_catalog_revisions")
    op.execute("DELETE FROM model_catalogs")

    with op.batch_alter_table("model_catalogs") as batch:
        batch.drop_constraint("ck_model_catalogs_git_fields", type_="check")
        batch.drop_constraint("ck_model_catalogs_source_type", type_="check")
        batch.drop_column("display_name")
        batch.drop_column("source_type")
        batch.add_column(sa.Column("name", sa.String(length=64), nullable=True))
        batch.alter_column("git_ref", existing_type=sa.String(length=255), nullable=False)
        batch.create_unique_constraint("uq_model_catalogs_name", ["name"])
        # A draft is a catalog row that names the catalog it drafts for: its content is
        # a branch of that catalog's repository (docs/proposals/catalog-drafts.md).
        batch.add_column(sa.Column("draft_of_model_catalog_id", sa.String(length=64), nullable=True))
        batch.create_foreign_key(
            "fk_model_catalogs_draft_of",
            "model_catalogs",
            ["draft_of_model_catalog_id"],
            ["model_catalog_id"],
            ondelete="CASCADE",
        )

    op.execute(
        sa.text(
            "INSERT INTO model_catalogs (model_catalog_id, name, source_location, git_ref, "
            "git_subdirectory, retained_revisions, enabled, created_at) VALUES (:model_catalog_id, "
            "NULL, :source_location, :git_ref, :git_subdirectory, 3, :enabled, :now)"
        ).bindparams(
            model_catalog_id=str(uuid.uuid4()),
            source_location=OFFICIAL_REPOSITORY_URL,
            git_ref=OFFICIAL_GIT_REF,
            git_subdirectory=OFFICIAL_GIT_SUBDIRECTORY,
            enabled=True,
            now=now,
        )
    )


def downgrade() -> None:
    raise NotImplementedError(
        "Migration 0116 removed every catalog and undeployed every inference service; it "
        "cannot be reversed. An update saved the database before it ran: restore that save "
        "(state/database-dumps/ in the control plane's install directory)."
    )
