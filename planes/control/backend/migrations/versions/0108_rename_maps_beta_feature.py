"""The beta feature "maps" is now "locations", the name of the page it switches on.

An administrator who switched the feature on under Configuration -> Beta features keeps
it on: the stored name in ``control_plane_settings.beta_features_enabled`` is rewritten.
The downgrade writes the earlier name back.

Revision ID: 0108_rename_maps_beta_feature
Revises: 0107_machine_locations
Create Date: 2026-11-03
"""

import json

import sqlalchemy as sa
from alembic import op

revision = "0108_rename_maps_beta_feature"
down_revision = "0107_machine_locations"
branch_labels = None
depends_on = None


def _rename(old_name: str, new_name: str) -> None:
    connection = op.get_bind()
    if connection.dialect.name == "postgresql":
        # array_replace, then drop a duplicate if both names were somehow stored.
        connection.execute(
            sa.text(
                "UPDATE control_plane_settings SET beta_features_enabled = ARRAY("
                "SELECT DISTINCT unnest(array_replace(beta_features_enabled, :old, :new)) "
                "ORDER BY 1) WHERE :old = ANY(beta_features_enabled)"
            ).bindparams(old=old_name, new=new_name)
        )
        return
    # The tests' SQLite stores the list as JSON text.
    rows = connection.execute(
        sa.text("SELECT singleton_key, beta_features_enabled FROM control_plane_settings")
    ).all()
    for singleton_key, stored in rows:
        names = json.loads(stored) if isinstance(stored, str) else list(stored or [])
        if old_name not in names:
            continue
        renamed = sorted({new_name if name == old_name else name for name in names})
        connection.execute(
            sa.text(
                "UPDATE control_plane_settings SET beta_features_enabled = :names "
                "WHERE singleton_key = :key"
            ).bindparams(names=json.dumps(renamed), key=singleton_key)
        )


def upgrade() -> None:
    _rename("maps", "locations")


def downgrade() -> None:
    _rename("locations", "maps")
