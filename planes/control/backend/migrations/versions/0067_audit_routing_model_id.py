"""The routing model an audited deploy, restart, or undeploy touched.

``control_plane_audit_log.routing_model_id`` is the model whose lane the Status page's
timeline places the action on, with the record's user, client address, outcome, and
parameters as its details. NULL for every other action.

The existing records are filled where the model is known from the records themselves:
a restart or undeploy wrote it into its parameters, and a deploy names its inference
service, whose model is read from that service while it is still deployed. A deploy
whose service is gone stays NULL: its model is not recorded anywhere, and is never
guessed.

Revision ID: 0067_audit_routing_model_id
Revises: 0066_session_length_key_expiry
Create Date: 2026-10-02
"""

import sqlalchemy as sa
from alembic import op

revision = "0067_audit_routing_model_id"
down_revision = "0066_session_length_key_expiry"
branch_labels = None
depends_on = None

_RESTART_AND_UNDEPLOY = (
    "'inference-service-replica.restart', 'inference-service.undeploy'"
)


def upgrade() -> None:
    op.add_column(
        "control_plane_audit_log",
        sa.Column("routing_model_id", sa.String(255), nullable=True),
    )
    op.create_index(
        "ix_audit_log_routing_model",
        "control_plane_audit_log",
        ["routing_model_id", "occurred_at"],
    )
    op.execute(
        "UPDATE control_plane_audit_log "
        "SET routing_model_id = parameters ->> 'routing_model_id' "
        f"WHERE action IN ({_RESTART_AND_UNDEPLOY}) "
        "AND parameters ->> 'routing_model_id' IS NOT NULL"
    )
    op.execute(
        "UPDATE control_plane_audit_log AS audit "
        "SET routing_model_id = service.routing_model_id "
        "FROM desired_inference_services AS service "
        "WHERE audit.action = 'inference-service.deploy' "
        "AND service.routing_model_id IS NOT NULL "
        "AND service.inference_service_id = ("
        "  SELECT target ->> 'id' FROM json_array_elements(audit.targets) AS target "
        "  WHERE target ->> 'kind' = 'inference-service' LIMIT 1"
        ")"
    )


def downgrade() -> None:
    op.drop_index("ix_audit_log_routing_model", table_name="control_plane_audit_log")
    op.drop_column("control_plane_audit_log", "routing_model_id")
