"""Migration 0109: a desired model weight is named by its model weights cache key, and
its source is stored in typed columns.

The upgrade reads each stored JSON source into ``repository``, ``revision`` and
``files``, drops the JSON column, renames ``model_weight_id`` to
``model_weights_cache_key`` in the desired weights, their request rows and the observed
directories, and recomputes every key with the release 5.0 rule. Two old rows that
compute one key merge into one weight. There is no downgrade."""

import hashlib
import importlib.util
import uuid
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0109_model_weights_cache_key.py"
)

WEIGHTS = "desired_inference_node_model_weights"
REQUESTS = "desired_inference_node_model_weight_requests"
OBSERVED = "observed_inference_node_model_weight_directories"

NODE = uuid.UUID("00000000-0000-4000-8000-000000000107")
REVISION = "0123456789abcdef0123456789abcdef01234567"
CATALOG = "___probe___catalog"
PROFILE = "___probe___profile"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0109", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _selection(files: list[str]) -> str:
    return hashlib.sha256("\n".join(sorted(files)).encode("utf-8")).hexdigest()[:7]


def _pre_0107_tables() -> tuple[sa.MetaData, sa.Table, sa.Table, sa.Table]:
    """The three tables as release 4 declared them: a JSON source and model_weight_id."""
    metadata = sa.MetaData()
    weights = sa.Table(
        WEIGHTS,
        metadata,
        sa.Column("inference_node_id", sa.Uuid(), primary_key=True),
        sa.Column("provider", sa.String(64), primary_key=True),
        sa.Column("model_weight_id", sa.String(255), primary_key=True),
        sa.Column("model_catalog_id", sa.String(64), nullable=False),
        sa.Column("source", sa.JSON(), nullable=False),
        sa.Column("retention_policy", sa.String(64), nullable=False),
        sa.Column("requested_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("requested_by_user_id", sa.Uuid(), nullable=True),
    )
    requests = sa.Table(
        REQUESTS,
        metadata,
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("provider", sa.String(64), nullable=False),
        sa.Column("model_weight_id", sa.String(255), nullable=False),
        sa.Column("model_catalog_id", sa.String(64), nullable=False),
        sa.Column("deploy_profile_id", sa.String(255), nullable=False),
        sa.Column("model_catalog_revision_id", sa.String(80), nullable=True),
        sa.Column("deploy_profile_display_name", sa.String(255), nullable=True),
        sa.Column("deploy_profile_display_name_subtitle", sa.String(255), nullable=True),
        sa.PrimaryKeyConstraint(
            "inference_node_id",
            "provider",
            "model_weight_id",
            "model_catalog_id",
            "deploy_profile_id",
            name="pk_desired_inference_node_model_weight_requests",
        ),
        sa.ForeignKeyConstraint(
            ["inference_node_id", "provider", "model_weight_id"],
            [f"{WEIGHTS}.inference_node_id", f"{WEIGHTS}.provider", f"{WEIGHTS}.model_weight_id"],
            name="fk_model_weight_requests_model_weight",
        ),
    )
    observed = sa.Table(
        OBSERVED,
        metadata,
        sa.Column("inference_node_id", sa.Uuid(), primary_key=True),
        sa.Column("provider", sa.String(64), primary_key=True),
        sa.Column("directory_name", sa.String(255), primary_key=True),
        sa.Column("model_weight_id", sa.String(255), nullable=True),
        sa.Column("size_bytes", sa.BigInteger(), nullable=False),
        sa.Column("phase", sa.String(64), nullable=False),
        sa.Column("error", sa.JSON(), nullable=True),
        sa.Column("observed_at", sa.DateTime(timezone=True), nullable=False),
    )
    return metadata, weights, requests, observed


def _weight(model_weight_id: str, provider: str, source: dict) -> dict:
    return {
        "inference_node_id": NODE,
        "provider": provider,
        "model_weight_id": model_weight_id,
        "model_catalog_id": CATALOG,
        "source": source,
        "retention_policy": "RETENTION_POLICY_RETAIN",
        "requested_at": sa.func.now(),
        "requested_by_user_id": None,
    }


def _request(model_weight_id: str, provider: str, deploy_profile_id: str = PROFILE) -> dict:
    return {
        "inference_node_id": NODE,
        "provider": provider,
        "model_weight_id": model_weight_id,
        "model_catalog_id": CATALOG,
        "deploy_profile_id": deploy_profile_id,
    }


def _upgrade(weights: list[dict], requests: list[dict], connection) -> None:
    metadata, weights_table, requests_table, observed_table = _pre_0107_tables()
    metadata.create_all(connection)
    for row in weights:
        connection.execute(sa.insert(weights_table).values(**row))
    for row in requests:
        connection.execute(sa.insert(requests_table).values(**row))
    connection.execute(
        sa.insert(observed_table).values(
            inference_node_id=NODE,
            provider="onprem-ai",
            directory_name="___probe___observed",
            model_weight_id="___probe___observed",
            size_bytes=1,
            phase="RESOURCE_PHASE_READY",
            error=None,
            observed_at=sa.func.now(),
        )
    )
    migration = _load()
    with Operations.context(MigrationContext.configure(connection)):
        migration.upgrade()


def _weight_rows(connection) -> dict[tuple[str, str], tuple]:
    """The upgraded weights, with ``files`` read through its declared type (a text array,
    JSON on SQLite), so a NULL selection reads as None on both databases."""
    weights = sa.table(
        WEIGHTS,
        sa.column("provider", sa.String()),
        sa.column("model_weights_cache_key", sa.String()),
        sa.column("repository", sa.String()),
        sa.column("revision", sa.String()),
        sa.column("files", _load().TEXT_ARRAY),
    )
    rows = connection.execute(sa.select(weights)).all()
    return {(row[0], row[1]): tuple(row[2:]) for row in rows}


def _request_rows(connection) -> list[tuple[str, str, str]]:
    return sorted(
        connection.exec_driver_sql(
            f"SELECT provider, model_weights_cache_key, deploy_profile_id FROM {REQUESTS}"
        ).all()
    )


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def test_the_revision_follows_0106() -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0109_model_weights_cache_key",
        "0108_rename_maps_beta_feature",
    )
    assert len(migration.revision) <= 32


def test_every_weight_gets_its_cache_key_and_typed_source_columns() -> None:
    files = ["___probe___b.safetensors", "___probe___a.json"]
    hf_files = ["___probe___config.json"]
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _upgrade(
            [
                _weight(
                    "___probe___old-selected",
                    "onprem-ai",
                    {"provider": "onprem-ai", "repository": "___probe___org--selected--model", "files": files},
                ),
                _weight(
                    "___probe___old-whole",
                    "onprem-ai",
                    {"provider": "onprem-ai", "repository": "___probe___org--whole--model"},
                ),
                _weight(
                    "___probe___old-dir-name",
                    "onprem-ai",
                    {"provider": "onprem-ai", "model_dir_name": "___probe___org--legacy--model"},
                ),
                _weight(
                    "___probe___old-hf",
                    "huggingface",
                    {
                        "provider": "huggingface",
                        "repository": "___probe___org/___probe___repo",
                        "revision": REVISION,
                        "files": hf_files,
                    },
                ),
            ],
            [
                _request("___probe___old-selected", "onprem-ai"),
                _request("___probe___old-whole", "onprem-ai"),
                _request("___probe___old-dir-name", "onprem-ai"),
                _request("___probe___old-hf", "huggingface"),
            ],
            connection,
        )

        selected_key = f"___probe___org--selected--model--sel-{_selection(files)}"
        hf_key = f"___probe___org--___probe___repo--commit-0123456--sel-{_selection(hf_files)}"
        stored = _weight_rows(connection)
        assert set(stored) == {
            ("onprem-ai", selected_key),
            ("onprem-ai", "___probe___org--whole--model"),
            ("onprem-ai", "___probe___org--legacy--model"),
            ("huggingface", hf_key),
        }
        repository, revision, stored_files = stored[("onprem-ai", selected_key)]
        assert (repository, revision) == ("___probe___org--selected--model", None)
        assert sorted(stored_files) == sorted(files)
        # A source without files downloads the whole repository: files is NULL.
        assert stored[("onprem-ai", "___probe___org--whole--model")] == (
            "___probe___org--whole--model",
            None,
            None,
        )
        # A source that named its repository as model_dir_name is read the same way.
        assert stored[("onprem-ai", "___probe___org--legacy--model")][0] == "___probe___org--legacy--model"
        assert stored[("huggingface", hf_key)][:2] == ("___probe___org/___probe___repo", REVISION)

        # The request rows follow their weight to its new key.
        assert _request_rows(connection) == sorted(
            [
                ("onprem-ai", selected_key, PROFILE),
                ("onprem-ai", "___probe___org--whole--model", PROFILE),
                ("onprem-ai", "___probe___org--legacy--model", PROFILE),
                ("huggingface", hf_key, PROFILE),
            ]
        )

        weight_columns = _columns(connection, WEIGHTS)
        assert "source" not in weight_columns and "model_weight_id" not in weight_columns
        assert {"repository", "revision", "files", "model_weights_cache_key"} <= weight_columns
        for table in (REQUESTS, OBSERVED):
            columns = _columns(connection, table)
            assert "model_weights_cache_key" in columns and "model_weight_id" not in columns
        # The observed directories keep what the inference node reported.
        assert connection.exec_driver_sql(
            f"SELECT directory_name, model_weights_cache_key FROM {OBSERVED}"
        ).all() == [("___probe___observed", "___probe___observed")]
        # The request rows reference their weight by the renamed column again.
        (foreign_key,) = sa.inspect(connection).get_foreign_keys(REQUESTS)
        assert foreign_key["name"] == "fk_model_weight_requests_model_weight"
        assert foreign_key["referred_table"] == WEIGHTS
        assert foreign_key["constrained_columns"] == [
            "inference_node_id",
            "provider",
            "model_weights_cache_key",
        ]


def test_two_old_rows_that_compute_one_key_merge_into_one_weight() -> None:
    source = {"provider": "onprem-ai", "repository": "___probe___org--shared--model"}
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _upgrade(
            [
                _weight("___probe___old-a", "onprem-ai", source),
                _weight("___probe___old-b", "onprem-ai", source),
            ],
            [
                # One profile requested both old rows: one request row remains.
                _request("___probe___old-a", "onprem-ai"),
                _request("___probe___old-b", "onprem-ai"),
                # Another profile requested only the second: its row moves to the survivor.
                _request("___probe___old-b", "onprem-ai", "___probe___other-profile"),
            ],
            connection,
        )
        assert list(_weight_rows(connection)) == [("onprem-ai", "___probe___org--shared--model")]
        assert _request_rows(connection) == sorted(
            [
                ("onprem-ai", "___probe___org--shared--model", PROFILE),
                ("onprem-ai", "___probe___org--shared--model", "___probe___other-profile"),
            ]
        )


@pytest.mark.parametrize("option", [{"subdirectory": "___probe___sub"}, {"exclude": ["*.bin"]}])
def test_a_source_with_a_subdirectory_or_exclude_refuses_the_upgrade(option: dict) -> None:
    source = {"provider": "onprem-ai", "repository": "___probe___org--narrow--model", **option}
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        with pytest.raises(RuntimeError) as refused:
            _upgrade([_weight("___probe___old-narrow", "onprem-ai", source)], [], connection)
    message = str(refused.value)
    assert "no longer supports" in message
    # The message names the next step.
    assert "remove the model weight from its inference node, then upgrade again" in message


def test_the_downgrade_refuses_and_names_the_backup() -> None:
    migration = _load()
    with pytest.raises(RuntimeError) as refused:
        migration.downgrade()
    assert "no downgrade" in str(refused.value)
    assert "Restore the database backup" in str(refused.value)
