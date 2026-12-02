"""A key's scope names the logs it reads by where they are kept.

``console-log-streams:read`` and ``console-log-streams:write`` are now
``inference-node-logs:read`` and ``inference-node-logs:write``: every log they open is
an inference node's (its operations' logs and its replicas' output), and the log
permissions are named by where a log is kept. A control plane API key's scopes name
permissions, so a key that held the old names holds the new ones.

Revision ID: 0117_inference_node_logs_scope
Revises: 0116_catalogs_start_over
"""

from __future__ import annotations

from alembic import op

revision = "0117_inference_node_logs_scope"
down_revision = "0116_catalogs_start_over"
branch_labels = None
depends_on = None

#: The old scope name and the new one, in the direction of the upgrade.
RENAMED_SCOPES = (
    ("console-log-streams:read", "inference-node-logs:read"),
    ("console-log-streams:write", "inference-node-logs:write"),
)


def _rename(old: str, new: str) -> None:
    op.execute(
        f"UPDATE control_plane_api_keys SET scopes = array_replace(scopes, '{old}', '{new}') "
        f"WHERE '{old}' = ANY(scopes)"
    )


def upgrade() -> None:
    for old, new in RENAMED_SCOPES:
        _rename(old, new)


def downgrade() -> None:
    for old, new in RENAMED_SCOPES:
        _rename(new, old)
