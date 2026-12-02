"""Keep only the inference node data directory in reported directory inventory.

Revision ID: 0018
Revises: 0017
"""

from alembic import op
import sqlalchemy as sa

revision = "0018"
down_revision = "0017"
branch_labels = None
depends_on = None

TABLE = "inference_nodes"
COLUMN = "data_directories"


def upgrade() -> None:
    connection = op.get_bind()
    inference_nodes = sa.table(
        TABLE,
        sa.column("inference_node_id"),
        sa.column(COLUMN, sa.JSON()),
    )
    rows = connection.execute(
        sa.select(inference_nodes.c.inference_node_id, inference_nodes.c.data_directories).where(
            inference_nodes.c.data_directories.is_not(None)
        )
    ).all()
    for inference_node_id, directories in rows:
        connection.execute(
            sa.update(inference_nodes)
            .where(inference_nodes.c.inference_node_id == inference_node_id)
            .values(data_directories={"data_directory": directories.get("data_directory", "")})
        )


def downgrade() -> None:
    # Removed derived paths cannot be reconstructed reliably. Empty values preserve the
    # old contract's explicit "not reported" meaning.
    connection = op.get_bind()
    inference_nodes = sa.table(
        TABLE,
        sa.column("inference_node_id"),
        sa.column(COLUMN, sa.JSON()),
    )
    rows = connection.execute(
        sa.select(inference_nodes.c.inference_node_id, inference_nodes.c.data_directories).where(
            inference_nodes.c.data_directories.is_not(None)
        )
    ).all()
    for inference_node_id, directories in rows:
        connection.execute(
            sa.update(inference_nodes)
            .where(inference_nodes.c.inference_node_id == inference_node_id)
            .values(
                data_directories={
                    "data_directory": directories.get("data_directory", ""),
                    "database_path": "",
                    "model_weights_directory": "",
                    "error_report_package_directory": "",
                }
            )
        )
