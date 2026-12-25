"""The audit record of a deploy, for tests of what still names a removed replica."""

import uuid
from datetime import UTC, datetime

from control_plane.models import ControlPlaneAuditLogRow


def deploy_record(*replica_ids: str, model: str, action: str = "inference-service.deploy") -> ControlPlaneAuditLogRow:
    return ControlPlaneAuditLogRow(
        audit_log_id=uuid.uuid4(),
        occurred_at=datetime(2026, 1, 1, tzinfo=UTC),
        actor_kind="system",
        action=action,
        trigger_kind="internal",
        trigger={},
        routing_model_id=model,
        targets=[{"kind": "inference-service", "id": "___probe___-service"}]
        + [{"kind": "inference-service-replica", "id": each} for each in replica_ids],
        parameters={"deploy_profile_path": f"___probe___-hardware/{model}"},
        outcome="succeeded",
    )
