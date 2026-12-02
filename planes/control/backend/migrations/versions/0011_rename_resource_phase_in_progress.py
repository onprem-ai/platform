"""Rename the stored resource phase RECONCILING to IN_PROGRESS.

``ResourcePhase`` is persisted as its Protobuf enum name in the ``phase`` column of the
observed model weight directory and model image tables. The contract renamed
``RESOURCE_PHASE_RECONCILING`` to ``RESOURCE_PHASE_IN_PROGRESS`` (states are named for
the reader, not for the process); stored rows follow so the frontend never sees a name
that no longer exists. Table renames to the ``desired_``/``observed_`` scheme come with
the inference services migration. Run this migration after every control-plane backend
instance carries the renamed bindings; an older instance would keep writing the old
name, which the frontend does not recognise.

Revision ID: 0011
Revises: 0010
"""

from alembic import op

revision = "0011"
down_revision = "0010"
branch_labels = None
depends_on = None


def upgrade() -> None:
    for table in ("inference_node_model_weight_directories", "inference_node_observed_model_images"):
        op.execute(
            f"UPDATE \"{table}\" SET phase = 'RESOURCE_PHASE_IN_PROGRESS' "
            "WHERE phase = 'RESOURCE_PHASE_RECONCILING'"
        )


def downgrade() -> None:
    for table in ("inference_node_model_weight_directories", "inference_node_observed_model_images"):
        op.execute(
            f"UPDATE \"{table}\" SET phase = 'RESOURCE_PHASE_RECONCILING' "
            "WHERE phase = 'RESOURCE_PHASE_IN_PROGRESS'"
        )
