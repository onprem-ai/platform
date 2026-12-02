"""An inference node's directories report names its cached file set directory.

The directory that holds a node's cached file sets (model weights and benchmark files)
is the cached file set directory: the node reports it as
``NodeDataDirectories.cached_file_set_directory``, and the stored report
(``inference_nodes.data_directories``) carries the same key. A report stored before this
release names it ``model_weights_directory``: the key is renamed, the path kept, so the
Servers page shows it until the node's next snapshot writes the report again.

Revision ID: 0127_cached_file_set_directory
Revises: 0126_cached_file_sets
Create Date: 2026-11-16
"""

import sqlalchemy as sa
from alembic import op

revision = "0127_cached_file_set_directory"
down_revision = "0126_cached_file_sets"
branch_labels = None
depends_on = None


def _rename_key(old_key: str, new_key: str) -> None:
    connection = op.get_bind()
    inference_nodes = sa.table(
        "inference_nodes",
        sa.column("inference_node_id"),
        sa.column("data_directories", sa.JSON()),
    )
    rows = connection.execute(
        sa.select(inference_nodes.c.inference_node_id, inference_nodes.c.data_directories).where(
            inference_nodes.c.data_directories.is_not(None)
        )
    ).all()
    for inference_node_id, directories in rows:
        if old_key not in directories:
            continue
        renamed = {(new_key if key == old_key else key): value for key, value in directories.items()}
        connection.execute(
            sa.update(inference_nodes)
            .where(inference_nodes.c.inference_node_id == inference_node_id)
            .values(data_directories=renamed)
        )


def upgrade() -> None:
    _rename_key("model_weights_directory", "cached_file_set_directory")


def downgrade() -> None:
    _rename_key("cached_file_set_directory", "model_weights_directory")
