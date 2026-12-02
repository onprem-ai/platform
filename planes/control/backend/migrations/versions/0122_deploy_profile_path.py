"""A deploy profile is named by its path: ``deploy_profile_id`` becomes ``deploy_profile_path``.

A deploy profile was named by its directory below the catalog's root with ``--`` between
the parts (``rtx6k--qwen3``). It is now named by its directory's path from the
repository's root, the catalog's ``git_subdirectory`` included, with its slashes
(``profiles/rtx6k/qwen3``): the path git and its hosting sites show for the same
directory. This migration, in the four tables that hold the name
(``model_catalog_deploy_profiles``, ``desired_inference_services`` and both
``desired_inference_node_model_*_requests`` tables):

- renames the column ``deploy_profile_id`` to ``deploy_profile_path``, and the index
  ``ix_desired_inference_services_deploy_profile_id`` to
  ``ix_desired_inference_services_deploy_profile_path``;
- rewrites every value. An index row's new value is computed from its own
  ``marker_path`` and its catalog's ``git_subdirectory``, exactly. A service or a
  request row takes the value of the index row its catalog lists under the old name;
  a row whose profile its catalog no longer lists takes the old name with each ``--``
  read as ``/`` below the catalog's subdirectory (the import wrote ``--`` only between
  the parts);
- drops the ``id`` key from each index row's stored listing summary: the listing adds
  the row's own ``deploy_profile_path`` when it answers.

The audit log and the error reports keep the names they recorded: they are written once.

The downgrade writes the old names back the same way (the path below the catalog's
subdirectory, ``--`` between its parts; a marker at the catalog root by its file's
stem) and restores the column and index names and each summary's ``id``.

Revision ID: 0122_deploy_profile_path
Revises: 0121_api_gateway_retries
"""

from __future__ import annotations

import posixpath
from typing import Any

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0122_deploy_profile_path"
down_revision = "0121_api_gateway_retries"
branch_labels = None
depends_on = None

INDEX_TABLE = "model_catalog_deploy_profiles"
#: The tables that name a deploy profile and are not its index.
REFERENCING_TABLES = (
    "desired_inference_services",
    "desired_inference_node_model_weight_requests",
    "desired_inference_node_model_image_requests",
)
TABLES = (INDEX_TABLE, *REFERENCING_TABLES)
SERVICES_INDEX_OLD = "ix_desired_inference_services_deploy_profile_id"
SERVICES_INDEX_NEW = "ix_desired_inference_services_deploy_profile_path"
NAME_LENGTH = 1024
JSON_TYPE = sa.JSON().with_variant(postgresql.JSONB(astext_type=sa.Text()), "postgresql")


def _repository_path(catalog_path: str, git_subdirectory: str | None) -> str:
    """The path from the repository's root of a path relative to the catalog's root,
    written out here so this migration keeps computing what it wrote."""
    if not git_subdirectory:
        return catalog_path
    return posixpath.join(git_subdirectory, catalog_path) if catalog_path else git_subdirectory


def _path_of_index_row(marker_path: str, git_subdirectory: str | None) -> str:
    directory = posixpath.dirname(marker_path)
    # A marker at the catalog root has no directory: the row is named by the marker.
    return _repository_path(directory or marker_path, git_subdirectory)


def _path_of_old_name(old_name: str, git_subdirectory: str | None) -> str:
    return _repository_path(old_name.replace("--", "/"), git_subdirectory)


def _old_name_of_index_row(marker_path: str) -> str:
    directory = posixpath.dirname(marker_path)
    if not directory:
        return posixpath.splitext(posixpath.basename(marker_path))[0]
    return "--".join(directory.split("/"))


def _old_name_of_path(path: str, git_subdirectory: str | None) -> str:
    relative = path
    if git_subdirectory:
        if path == git_subdirectory:
            relative = ""
        elif path.startswith(f"{git_subdirectory}/"):
            relative = path[len(git_subdirectory) + 1 :]
    return "--".join(relative.split("/")) if relative else path


def _rename_columns(old: str, new: str, old_index: str, new_index: str) -> None:
    op.drop_index(old_index, table_name="desired_inference_services")
    for table in TABLES:
        with op.batch_alter_table(table) as batch_op:
            batch_op.alter_column(
                old,
                new_column_name=new,
                existing_type=sa.String(length=NAME_LENGTH),
                existing_nullable=False,
            )
    op.create_index(new_index, "desired_inference_services", [new])


def _subdirectories(bind) -> dict[str, str | None]:
    catalogs = sa.table(
        "model_catalogs",
        sa.column("model_catalog_id", sa.String()),
        sa.column("git_subdirectory", sa.String()),
    )
    return {
        row.model_catalog_id: row.git_subdirectory
        for row in bind.execute(sa.select(catalogs.c.model_catalog_id, catalogs.c.git_subdirectory))
    }


def _index_table(column: str) -> sa.TableClause:
    return sa.table(
        INDEX_TABLE,
        sa.column("model_catalog_id", sa.String()),
        sa.column(column, sa.String()),
        sa.column("marker_path", sa.String()),
        sa.column("summary", JSON_TYPE),
    )


def _rewrite_referencing_rows(bind, column: str, renamed: dict[tuple[str, str], str], fallback) -> None:
    """Every referencing row's name, from ``renamed`` by (catalog, old name), else from
    ``fallback(old_name, catalog_id)``. Rows are rewritten one distinct pair at a time,
    so a key shared by several rows moves together."""
    for table_name in REFERENCING_TABLES:
        table = sa.table(
            table_name,
            sa.column("model_catalog_id", sa.String()),
            sa.column(column, sa.String()),
        )
        pairs = bind.execute(
            sa.select(table.c.model_catalog_id, table.c[column]).distinct()
        ).all()
        for model_catalog_id, old_name in pairs:
            new_name = renamed.get((model_catalog_id, old_name)) or fallback(old_name, model_catalog_id)
            if new_name == old_name:
                continue
            bind.execute(
                sa.update(table)
                .where(
                    (table.c.model_catalog_id == model_catalog_id) & (table.c[column] == old_name)
                )
                .values({column: new_name})
            )


def upgrade() -> None:
    bind = op.get_bind()
    _rename_columns("deploy_profile_id", "deploy_profile_path", SERVICES_INDEX_OLD, SERVICES_INDEX_NEW)
    subdirectories = _subdirectories(bind)
    index = _index_table("deploy_profile_path")
    renamed: dict[tuple[str, str], str] = {}
    for row in bind.execute(
        sa.select(index.c.model_catalog_id, index.c.deploy_profile_path, index.c.marker_path, index.c.summary)
    ).all():
        new_path = _path_of_index_row(row.marker_path, subdirectories.get(row.model_catalog_id))
        renamed[(row.model_catalog_id, row.deploy_profile_path)] = new_path
        summary: dict[str, Any] | None = dict(row.summary) if row.summary is not None else None
        if summary is not None:
            summary.pop("id", None)
        bind.execute(
            sa.update(index)
            .where(
                (index.c.model_catalog_id == row.model_catalog_id)
                & (index.c.deploy_profile_path == row.deploy_profile_path)
            )
            # A row without a summary keeps its SQL NULL: writing None through the JSON
            # type would store a JSON null instead.
            .values(deploy_profile_path=new_path, **({} if summary is None else {"summary": summary}))
        )
    _rewrite_referencing_rows(
        bind,
        "deploy_profile_path",
        renamed,
        lambda old_name, model_catalog_id: _path_of_old_name(old_name, subdirectories.get(model_catalog_id)),
    )


def downgrade() -> None:
    bind = op.get_bind()
    subdirectories = _subdirectories(bind)
    index = _index_table("deploy_profile_path")
    renamed: dict[tuple[str, str], str] = {}
    for row in bind.execute(
        sa.select(index.c.model_catalog_id, index.c.deploy_profile_path, index.c.marker_path, index.c.summary)
    ).all():
        old_name = _old_name_of_index_row(row.marker_path)
        renamed[(row.model_catalog_id, row.deploy_profile_path)] = old_name
        summary: dict[str, Any] | None = dict(row.summary) if row.summary is not None else None
        if summary is not None:
            summary["id"] = old_name
        bind.execute(
            sa.update(index)
            .where(
                (index.c.model_catalog_id == row.model_catalog_id)
                & (index.c.deploy_profile_path == row.deploy_profile_path)
            )
            .values(deploy_profile_path=old_name, **({} if summary is None else {"summary": summary}))
        )
    _rewrite_referencing_rows(
        bind,
        "deploy_profile_path",
        renamed,
        lambda path, model_catalog_id: _old_name_of_path(path, subdirectories.get(model_catalog_id)),
    )
    _rename_columns("deploy_profile_path", "deploy_profile_id", SERVICES_INDEX_NEW, SERVICES_INDEX_OLD)
