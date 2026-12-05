"""An inference node's software update request records how it ended.

- ``inference_node_software_update_requests`` gains ``from_version``, ``outcome``
  (``healthy``, ``failed`` or ``rolled-back``), ``outcome_message``, ``finished_at``
  and ``error_report_id``. Every existing request keeps NULL in all five: how it
  ended is not known, and nothing invents it.
- ``software_update_notices`` gains ``inference_node_software_update_request_id``, the
  request the node named in a notice, verbatim and with no foreign key: it is the
  node's statement, and a request the control plane does not hold may be named.
- ``desired_inference_node_lifecycle_manager_releases`` gains
  ``inference_node_software_update_request_id``, the request that wrote the pin, a
  foreign key to it. Every existing row of both tables: NULL.
- ``desired_inference_node_lifecycle_manager_releases.rolled_back_at`` becomes
  ``withdrawn_at``: a pin is withdrawn after a failed update too, not only after a
  rollback. The values stay.
- the same table gains ``withdrawal_announced_at``, when the node was told its pin was
  withdrawn. A pin withdrawn before this migration has NULL there: the control plane
  announces its withdrawal once more and then marks it.

The downgrade reverses all of it; the outcome columns and the links are lost.

Revision ID: 0137_update_request_outcome
Revises: 0136_drop_deploy_profile_index
"""

import sqlalchemy as sa
from alembic import op

revision = "0137_update_request_outcome"
down_revision = "0136_drop_deploy_profile_index"
branch_labels = None
depends_on = None

REQUESTS = "inference_node_software_update_requests"
REQUEST_ID = "inference_node_software_update_request_id"
NOTICES = "software_update_notices"
PINS = "desired_inference_node_lifecycle_manager_releases"
OUTCOME_CHECK = "ck_inference_node_software_update_requests_outcome"
PIN_REQUEST_FK = "fk_desired_lifecycle_manager_releases_update_request"


def upgrade() -> None:
    with op.batch_alter_table(REQUESTS) as batch_op:
        batch_op.add_column(sa.Column("from_version", sa.String(length=64), nullable=True))
        batch_op.add_column(sa.Column("outcome", sa.String(length=32), nullable=True))
        batch_op.add_column(sa.Column("outcome_message", sa.Text(), nullable=True))
        batch_op.add_column(sa.Column("finished_at", sa.DateTime(timezone=True), nullable=True))
        batch_op.add_column(sa.Column("error_report_id", sa.String(length=64), nullable=True))
        batch_op.create_check_constraint(
            OUTCOME_CHECK, "outcome IS NULL OR outcome IN ('healthy', 'failed', 'rolled-back')"
        )
    with op.batch_alter_table(NOTICES) as batch_op:
        batch_op.add_column(sa.Column(REQUEST_ID, sa.Uuid(), nullable=True))
    with op.batch_alter_table(PINS) as batch_op:
        batch_op.alter_column("rolled_back_at", new_column_name="withdrawn_at")
        batch_op.add_column(sa.Column("withdrawal_announced_at", sa.DateTime(timezone=True), nullable=True))
        batch_op.add_column(sa.Column(REQUEST_ID, sa.Uuid(), nullable=True))
        batch_op.create_foreign_key(PIN_REQUEST_FK, REQUESTS, [REQUEST_ID], [REQUEST_ID])


def downgrade() -> None:
    with op.batch_alter_table(PINS) as batch_op:
        batch_op.drop_constraint(PIN_REQUEST_FK, type_="foreignkey")
        batch_op.drop_column(REQUEST_ID)
        batch_op.drop_column("withdrawal_announced_at")
        batch_op.alter_column("withdrawn_at", new_column_name="rolled_back_at")
    with op.batch_alter_table(NOTICES) as batch_op:
        batch_op.drop_column(REQUEST_ID)
    with op.batch_alter_table(REQUESTS) as batch_op:
        batch_op.drop_constraint(OUTCOME_CHECK, type_="check")
        for column in ("error_report_id", "finished_at", "outcome_message", "outcome", "from_version"):
            batch_op.drop_column(column)
