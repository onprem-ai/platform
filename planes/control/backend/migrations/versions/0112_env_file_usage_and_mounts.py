"""Env files carry their full filename and a usage, and a replica can mount one.

- ``env_files.env_file_name`` is the filename a replica sees, extension included
  (``hf-token.txt``, ``engine.env``), up to 128 characters. Every existing name gets
  the ``.env`` its deployment plans already rendered, so nothing a replica sees changes.
- ``env_files.env_file_usage`` says how a replica uses the file: ``variables`` (``KEY=value``
  lines, read into the containers' environment; every existing env file) or ``mounted``
  (any content, put into the containers read-only at a path chosen per replica).
- ``container_path`` on a replica's attachments and on its pinned env files is where a
  ``mounted`` env file appears in the containers; NULL for a ``variables`` env file.
- ``desired_inference_service_replica_pinned_env_files.env_file_name_as_rendered`` grows to
  128 characters with the name.

The downgrade refuses while a ``mounted`` env file or a name that is not ``<name>.env``
exists: the older schema cannot hold either.

Revision ID: 0112_env_file_usage_and_mounts
Revises: 0111_users_password_changed_at
Create Date: 2026-11-06
"""

import sqlalchemy as sa
from alembic import op

revision = "0112_env_file_usage_and_mounts"
down_revision = "0111_users_password_changed_at"
branch_labels = None
depends_on = None

_REPLICA_ATTACHMENTS = "desired_inference_service_replica_env_file_attachments"
_REPLICA_PINS = "desired_inference_service_replica_pinned_env_files"


def upgrade() -> None:
    op.alter_column(
        "env_files", "env_file_name", type_=sa.String(128), existing_type=sa.String(64)
    )
    op.execute("UPDATE env_files SET env_file_name = env_file_name || '.env'")
    op.add_column(
        "env_files",
        sa.Column(
            "env_file_usage", sa.String(16), nullable=False, server_default="variables"
        ),
    )
    op.alter_column("env_files", "env_file_usage", server_default=None)
    op.create_check_constraint(
        "ck_env_files_env_file_usage",
        "env_files",
        "env_file_usage IN ('variables', 'mounted')",
    )
    op.alter_column(
        _REPLICA_PINS,
        "env_file_name_as_rendered",
        type_=sa.String(128),
        existing_type=sa.String(80),
    )
    for table, constraint_name in (
        (_REPLICA_ATTACHMENTS, "ck_replica_env_file_attachments_container_path"),
        (_REPLICA_PINS, "ck_replica_pinned_env_files_container_path"),
    ):
        op.add_column(table, sa.Column("container_path", sa.String(512), nullable=True))
        op.create_check_constraint(
            constraint_name, table, "container_path IS NULL OR container_path LIKE '/%'"
        )


def downgrade() -> None:
    connection = op.get_bind()
    blocking = connection.scalar(
        sa.text(
            "SELECT count(*) FROM env_files WHERE env_file_usage <> 'variables' "
            "OR env_file_name !~ '^[a-z0-9_-]{1,64}\\.env$'"
        )
    )
    if blocking:
        raise RuntimeError(
            f"{blocking} env file(s) are mounted env files or have a filename other than "
            "<name>.env, which the older schema cannot hold; delete or rename them first"
        )
    op.drop_constraint(
        "ck_replica_pinned_env_files_container_path", _REPLICA_PINS, type_="check"
    )
    op.drop_column(_REPLICA_PINS, "container_path")
    op.drop_constraint(
        "ck_replica_env_file_attachments_container_path", _REPLICA_ATTACHMENTS, type_="check"
    )
    op.drop_column(_REPLICA_ATTACHMENTS, "container_path")
    op.alter_column(
        _REPLICA_PINS,
        "env_file_name_as_rendered",
        type_=sa.String(80),
        existing_type=sa.String(128),
    )
    op.drop_constraint("ck_env_files_env_file_usage", "env_files", type_="check")
    op.drop_column("env_files", "env_file_usage")
    op.execute("UPDATE env_files SET env_file_name = left(env_file_name, -4)")
    op.alter_column(
        "env_files", "env_file_name", type_=sa.String(64), existing_type=sa.String(128)
    )
