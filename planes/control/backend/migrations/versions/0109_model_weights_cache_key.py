"""Model weights cache keys: the name of a model weight is its model weights cache key,
and its source is stored in typed columns.

Release 5.0 names each desired model weight by the key its provider computes from its
source (``control_plane.model_weight_providers``): ``<repository>[--sel-<7 hex>]`` for
OnPrem AI, ``<org>--<repo>--commit-<7 hex>[--sel-<7 hex>]`` for Hugging Face. This
migration:

- types ``desired_inference_node_model_weights.source`` (JSON) into ``repository``,
  ``revision`` and ``files`` (a text array: NULL downloads every file of the
  repository, an empty array none), and drops the JSON column;
- renames ``model_weight_id`` to ``model_weights_cache_key`` in the desired weights,
  their request rows and the observed directories;
- recomputes every desired weight's key from its source with the providers' rules, in
  the desired weights and their request rows. Two old rows that compute to one key are
  one weight now: the first keeps the row, the others' request rows move to it.

The observed directories keep what the inference nodes reported; each node reports its
directories again under the new keys once it has downloaded them. A replica's
deployment plan, a document, still mounts the old directory: the control plane
redeploys such replicas at its next start
(``control_plane.model_weight_upgrade``). There is no downgrade: the old naming rule is
not kept.

Revision ID: 0109_model_weights_cache_key
Revises: 0108_rename_maps_beta_feature
Create Date: 2026-11-03
"""

import hashlib
from typing import Any

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0109_model_weights_cache_key"
down_revision = "0108_rename_maps_beta_feature"
branch_labels = None
depends_on = None

WEIGHTS = "desired_inference_node_model_weights"
REQUESTS = "desired_inference_node_model_weight_requests"
OBSERVED = "observed_inference_node_model_weight_directories"
REQUESTS_FOREIGN_KEY = "fk_model_weight_requests_model_weight"
TEXT_ARRAY = postgresql.ARRAY(sa.Text()).with_variant(sa.JSON(), "sqlite")
JSON_TYPE = sa.JSON().with_variant(postgresql.JSONB(astext_type=sa.Text()), "postgresql")


def _is_postgresql() -> bool:
    return op.get_bind().dialect.name == "postgresql"


def _source_columns(source: dict[str, Any]) -> tuple[str, str | None, list[str] | None]:
    """The repository, revision and file selection a stored source names. A stored
    source with no ``files`` or an empty one downloaded the whole repository; one with
    ``subdirectory`` or ``exclude`` cannot be stated with the two remaining options."""
    if source.get("subdirectory") or source.get("exclude"):
        raise RuntimeError(
            f"A desired model weight's source {source!r} selects files by a subdirectory or "
            "exclude patterns, which release 5.0 no longer supports; remove the model weight "
            "from its inference node, then upgrade again"
        )
    repository = source.get("repository") or source.get("model_dir_name")
    if not isinstance(repository, str) or not repository:
        raise RuntimeError(f"A desired model weight's source {source!r} names no repository")
    files = source.get("files") or None
    return repository, source.get("revision"), list(files) if files else None


def _cache_key(provider: str, repository: str, revision: str | None, files: list[str] | None) -> str:
    """The release 5.0 key rule, written out here so this migration keeps computing the
    keys it wrote whatever later releases change; the shared cases in
    ``contracts/model-weights/cache-keys.yaml`` pin the same rule for the running code."""
    selection = ""
    if files is not None:
        digest = hashlib.sha256("\n".join(sorted(files)).encode("utf-8")).hexdigest()
        selection = f"--sel-{digest[:7]}"
    if provider == "huggingface":
        if revision is None:
            raise RuntimeError(f"A Hugging Face model weight from {repository!r} has no revision")
        organization, _, name = repository.partition("/")
        return f"{organization}--{name}--commit-{revision[:7]}{selection}"
    if provider == "onprem-ai":
        return f"{repository}{selection}"
    raise RuntimeError(f"A desired model weight names the unknown provider {provider!r}")


def upgrade() -> None:
    bind = op.get_bind()
    with op.batch_alter_table(WEIGHTS) as batch_op:
        batch_op.add_column(sa.Column("repository", sa.String(length=255), nullable=True))
        batch_op.add_column(sa.Column("revision", sa.String(length=64), nullable=True))
        batch_op.add_column(sa.Column("files", TEXT_ARRAY, nullable=True))

    weights = sa.table(
        WEIGHTS,
        sa.column("inference_node_id", sa.Uuid()),
        sa.column("provider", sa.String(length=64)),
        sa.column("model_weight_id", sa.String(length=255)),
        sa.column("source", JSON_TYPE),
        sa.column("repository", sa.String(length=255)),
        sa.column("revision", sa.String(length=64)),
        sa.column("files", TEXT_ARRAY),
    )
    requests = sa.table(
        REQUESTS,
        sa.column("inference_node_id", sa.Uuid()),
        sa.column("provider", sa.String(length=64)),
        sa.column("model_weight_id", sa.String(length=255)),
        sa.column("model_catalog_id", sa.String(length=64)),
        sa.column("deploy_profile_id", sa.String(length=255)),
    )

    # Every row's new key, computed before anything moves.
    rows = bind.execute(
        sa.select(
            weights.c.inference_node_id,
            weights.c.provider,
            weights.c.model_weight_id,
            weights.c.source,
        )
    ).all()
    new_key: dict[tuple[Any, str, str], str] = {}
    columns: dict[tuple[Any, str, str], tuple[str, str | None, list[str] | None]] = {}
    for row in rows:
        old = (row.inference_node_id, row.provider, row.model_weight_id)
        repository, revision_value, files = _source_columns(dict(row.source))
        new_key[old] = _cache_key(row.provider, repository, revision_value, files)
        columns[old] = (repository, revision_value, files)

    # The request rows reference the weights by key; the reference is dropped while the
    # keys move, and restored after.
    with op.batch_alter_table(REQUESTS) as batch_op:
        batch_op.drop_constraint(REQUESTS_FOREIGN_KEY, type_="foreignkey")

    kept: dict[tuple[Any, str, str], tuple[Any, str, str]] = {}
    for old in sorted(new_key, key=lambda key: (str(key[0]), key[1], key[2])):
        target = (old[0], old[1], new_key[old])
        survivor = kept.setdefault(target, old)
        weight_row = (
            (weights.c.inference_node_id == old[0])
            & (weights.c.provider == old[1])
            & (weights.c.model_weight_id == old[2])
        )
        if survivor != old:
            bind.execute(sa.delete(weights).where(weight_row))
        else:
            repository, revision_value, files = columns[old]
            bind.execute(
                sa.update(weights)
                .where(weight_row)
                .values(
                    model_weight_id=target[2],
                    repository=repository,
                    revision=revision_value,
                    files=files,
                )
            )
        request_rows = (
            (requests.c.inference_node_id == old[0])
            & (requests.c.provider == old[1])
            & (requests.c.model_weight_id == old[2])
        )
        for request in bind.execute(
            sa.select(requests.c.model_catalog_id, requests.c.deploy_profile_id).where(request_rows)
        ).all():
            duplicate = bind.execute(
                sa.select(sa.func.count())
                .select_from(requests)
                .where(
                    (requests.c.inference_node_id == target[0])
                    & (requests.c.provider == target[1])
                    & (requests.c.model_weight_id == target[2])
                    & (requests.c.model_catalog_id == request.model_catalog_id)
                    & (requests.c.deploy_profile_id == request.deploy_profile_id)
                )
            ).scalar_one()
            one_request = request_rows & (
                (requests.c.model_catalog_id == request.model_catalog_id)
                & (requests.c.deploy_profile_id == request.deploy_profile_id)
            )
            if duplicate and target != old:
                bind.execute(sa.delete(requests).where(one_request))
            else:
                bind.execute(sa.update(requests).where(one_request).values(model_weight_id=target[2]))

    with op.batch_alter_table(WEIGHTS) as batch_op:
        batch_op.alter_column("repository", existing_type=sa.String(length=255), nullable=False)
        batch_op.drop_column("source")
        batch_op.alter_column(
            "model_weight_id",
            new_column_name="model_weights_cache_key",
            existing_type=sa.String(length=255),
            existing_nullable=False,
        )
    with op.batch_alter_table(REQUESTS) as batch_op:
        batch_op.alter_column(
            "model_weight_id",
            new_column_name="model_weights_cache_key",
            existing_type=sa.String(length=255),
            existing_nullable=False,
        )
    # A second batch: SQLite's batch mode recreates the table for the rename and would
    # drop a foreign key created in the same batch.
    with op.batch_alter_table(REQUESTS) as batch_op:
        batch_op.create_foreign_key(
            REQUESTS_FOREIGN_KEY,
            WEIGHTS,
            ["inference_node_id", "provider", "model_weights_cache_key"],
            ["inference_node_id", "provider", "model_weights_cache_key"],
        )
    with op.batch_alter_table(OBSERVED) as batch_op:
        batch_op.alter_column(
            "model_weight_id",
            new_column_name="model_weights_cache_key",
            existing_type=sa.String(length=255),
            existing_nullable=True,
        )


def downgrade() -> None:
    raise RuntimeError(
        "Migration 0109 has no downgrade: release 5.0 renamed every model weight by its "
        "model weights cache key, and the earlier naming rule is not kept. Restore the "
        "database backup taken before the upgrade instead."
    )
