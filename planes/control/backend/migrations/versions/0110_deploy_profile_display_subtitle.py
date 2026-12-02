"""A deploy profile's card fields are named as the marker names them.

- The subtitle recorded on a deploy profile's requests is
  ``deploy_profile_display_subtitle`` (the marker's ``display.subtitle``), beside
  ``deploy_profile_display_name``: the column ``deploy_profile_display_name_subtitle`` is
  renamed in both request tables, ``desired_inference_node_model_weight_requests`` and
  ``desired_inference_node_model_image_requests``. Its values stay.
- The listing summary stored for each indexed deploy profile
  (``model_catalog_deploy_profiles.summary``) carries the card fields in a ``display``
  object with the marker's own keys: ``name``, ``subtitle``, ``logo``,
  ``short_description``, ``maturity`` and ``author``. Every stored summary is rewritten
  into that shape here, so no reader meets the flat one. A stored summary does not hold
  the author, so ``display.author`` is NULL until the catalog is imported again; the
  built-in catalog is imported again at every start.

The downgrade renames the columns back and flattens the stored summaries again.

Revision ID: 0110_profile_display_subtitle
Revises: 0109_model_weights_cache_key
Create Date: 2026-11-04
"""

from collections.abc import Callable
from typing import Any

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0110_profile_display_subtitle"
down_revision = "0109_model_weights_cache_key"
branch_labels = None
depends_on = None

REQUEST_TABLES = (
    "desired_inference_node_model_weight_requests",
    "desired_inference_node_model_image_requests",
)
OLD_COLUMN = "deploy_profile_display_name_subtitle"
NEW_COLUMN = "deploy_profile_display_subtitle"
INDEX_TABLE = "model_catalog_deploy_profiles"
JSON_TYPE = sa.JSON().with_variant(postgresql.JSONB(astext_type=sa.Text()), "postgresql")

#: Each card field of the flat summary, by its key in the ``display`` object.
FLAT_KEY_BY_DISPLAY_KEY = {
    "name": "name",
    "subtitle": "display_name_subtitle",
    "logo": "logo",
    "short_description": "description",
    "maturity": "maturity",
}


def nested_summary(summary: dict[str, Any]) -> dict[str, Any]:
    """A flat stored summary with its card fields moved into ``display``."""
    if "display" in summary:
        return summary
    reshaped = {
        key: value
        for key, value in summary.items()
        if key not in FLAT_KEY_BY_DISPLAY_KEY.values()
    }
    display = {
        display_key: summary.get(flat_key)
        for display_key, flat_key in FLAT_KEY_BY_DISPLAY_KEY.items()
    }
    display["author"] = None
    reshaped["display"] = display
    return reshaped


def flat_summary(summary: dict[str, Any]) -> dict[str, Any]:
    """A stored summary with its ``display`` object spread into the flat card fields."""
    display = summary.get("display")
    if not isinstance(display, dict):
        return summary
    reshaped = {key: value for key, value in summary.items() if key != "display"}
    for display_key, flat_key in FLAT_KEY_BY_DISPLAY_KEY.items():
        reshaped[flat_key] = display.get(display_key)
    return reshaped


def _rewrite_summaries(reshape: Callable[[dict[str, Any]], dict[str, Any]]) -> None:
    bind = op.get_bind()
    index = sa.table(
        INDEX_TABLE,
        sa.column("model_catalog_id", sa.String(length=64)),
        sa.column("deploy_profile_id", sa.String(length=255)),
        sa.column("summary", JSON_TYPE),
    )
    rows = bind.execute(
        sa.select(index.c.model_catalog_id, index.c.deploy_profile_id, index.c.summary)
    ).all()
    for row in rows:
        if row.summary is None:
            continue
        summary = dict(row.summary)
        reshaped = reshape(summary)
        if reshaped == summary:
            continue
        bind.execute(
            sa.update(index)
            .where(
                (index.c.model_catalog_id == row.model_catalog_id)
                & (index.c.deploy_profile_id == row.deploy_profile_id)
            )
            .values(summary=reshaped)
        )


def upgrade() -> None:
    for table in REQUEST_TABLES:
        with op.batch_alter_table(table) as batch_op:
            batch_op.alter_column(OLD_COLUMN, new_column_name=NEW_COLUMN)
    _rewrite_summaries(nested_summary)


def downgrade() -> None:
    for table in REQUEST_TABLES:
        with op.batch_alter_table(table) as batch_op:
            batch_op.alter_column(NEW_COLUMN, new_column_name=OLD_COLUMN)
    _rewrite_summaries(flat_summary)
