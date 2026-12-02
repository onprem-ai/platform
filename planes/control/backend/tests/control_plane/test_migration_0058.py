"""Migration 0058 records every deploy profile that requested a model artifact.

Run against SQLite on the pre-0058 shape of the tables it touches: the backfill turns
each dropped ``deploy_profile_id`` into one request row, an image whose catalog is not
certain gets none rather than a guessed one, and the downgrade restores the column or
refuses, naming the artifacts it cannot restore. Rendered as PostgreSQL SQL, every
table and constraint it creates is one the models declare.
"""

import importlib.util
import io
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0058_model_artifact_requests.py"
)
NODE = "11111111-1111-4111-8111-111111111111"
WEIGHT_REQUESTS = "desired_inference_node_model_weight_requests"
IMAGE_REQUESTS = "desired_inference_node_model_image_requests"
# Tables and constraints migration 0126 renames, by the names this migration created.
MODEL_NAMES_SINCE_0126 = {
    WEIGHT_REQUESTS: "desired_inference_node_cached_file_set_profile_requests",
    "desired_inference_node_model_weights": "desired_inference_node_cached_file_sets",
    "pk_desired_inference_node_model_weight_requests": "pk_desired_inference_node_cached_file_set_profile_requests",
    "fk_model_weight_requests_model_weight": "fk_cached_file_set_profile_requests_cached_file_set",
}


# A model column renamed by a later migration, by the name this migration created.
CREATED_NAMES = {
    "model_weights_cache_key": "model_weight_id",
    "cache_key": "model_weight_id",
    "deploy_profile_path": "deploy_profile_id",
    "deploy_profile_display_subtitle": "deploy_profile_display_name_subtitle",
}


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0058", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _run(connection, direction: str) -> None:
    context = MigrationContext.configure(connection)
    with Operations.context(context):
        getattr(_load_migration(), direction)()


def _render(direction: str) -> str:
    buffer = io.StringIO()
    context = MigrationContext.configure(
        dialect_name="postgresql", opts={"as_sql": True, "output_buffer": buffer}
    )
    with Operations.context(context):
        getattr(_load_migration(), direction)()
    return buffer.getvalue()


def _create_pre_0058_schema(connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_node_model_weights ("
        "inference_node_id CHAR(32) NOT NULL, provider VARCHAR(64) NOT NULL, "
        "model_weight_id VARCHAR(255) NOT NULL, model_catalog_id VARCHAR(64) NOT NULL, "
        "deploy_profile_id VARCHAR(255) NOT NULL, source JSON NOT NULL, "
        "retention_policy VARCHAR(64) NOT NULL, requested_at DATETIME NOT NULL, "
        "requested_by_user_id CHAR(32), "
        "PRIMARY KEY (inference_node_id, provider, model_weight_id))"
    )
    connection.exec_driver_sql(
        "CREATE TABLE desired_inference_node_model_images ("
        "inference_node_id CHAR(32) NOT NULL, model_image_id VARCHAR(512) NOT NULL, "
        "image_reference VARCHAR(512) NOT NULL, expected_digest VARCHAR(80) NOT NULL, "
        "deploy_profile_id VARCHAR(255) NOT NULL, retention_policy VARCHAR(64) NOT NULL, "
        "requested_at DATETIME NOT NULL, requested_by_user_id CHAR(32), "
        "PRIMARY KEY (inference_node_id, model_image_id))"
    )
    connection.exec_driver_sql(
        "CREATE TABLE model_catalog_deploy_profiles ("
        "model_catalog_id VARCHAR(64) NOT NULL, deploy_profile_id VARCHAR(255) NOT NULL, "
        "PRIMARY KEY (model_catalog_id, deploy_profile_id))"
    )


def _insert_weight(connection, model_weight_id: str, deploy_profile_id: str) -> None:
    connection.exec_driver_sql(
        "INSERT INTO desired_inference_node_model_weights VALUES "
        "(?, 'onprem-ai', ?, 'onprem-ai', ?, '{}', 'RETENTION_POLICY_RETAIN', "
        "'2026-09-01 10:00:00', NULL)",
        (NODE, model_weight_id, deploy_profile_id),
    )


def _insert_image(connection, model_image_id: str, deploy_profile_id: str) -> None:
    connection.exec_driver_sql(
        "INSERT INTO desired_inference_node_model_images VALUES "
        "(?, ?, ?, 'sha256:00', ?, 'RETENTION_POLICY_RETAIN', '2026-09-01 10:00:00', NULL)",
        (NODE, model_image_id, model_image_id, deploy_profile_id),
    )


def _insert_profile(connection, model_catalog_id: str, deploy_profile_id: str) -> None:
    connection.exec_driver_sql(
        "INSERT INTO model_catalog_deploy_profiles VALUES (?, ?)",
        (model_catalog_id, deploy_profile_id),
    )


def _columns(connection, table: str) -> set[str]:
    return {column["name"] for column in sa.inspect(connection).get_columns(table)}


def _seeded(connection) -> None:
    _create_pre_0058_schema(connection)
    _insert_profile(connection, "onprem-ai", "rtx6k--model-a")
    # The same profile id in two catalogs: an image naming it has no certain catalog.
    _insert_profile(connection, "onprem-ai", "rtx6k--shared")
    _insert_profile(connection, "acme-models", "rtx6k--shared")
    _insert_weight(connection, "org--model-a--model", "rtx6k--model-a")
    _insert_image(connection, "vllm/vllm-openai:v1", "rtx6k--model-a")
    _insert_image(connection, "lmsysorg/sglang:v1", "rtx6k--shared")
    _insert_image(connection, "gone/image:v1", "rtx6k--no-longer-listed")


def test_the_migration_follows_0057() -> None:
    migration = _load_migration()
    assert migration.revision == "0058_model_artifact_requests"
    assert migration.down_revision == "0057_gpu_memory_allocation"


def test_the_upgrade_backfills_one_request_per_artifact_and_never_guesses_a_catalog() -> None:
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _seeded(connection)
        _run(connection, "upgrade")

        assert "deploy_profile_id" not in _columns(connection, "desired_inference_node_model_weights")
        assert "deploy_profile_id" not in _columns(connection, "desired_inference_node_model_images")
        weights = connection.exec_driver_sql(
            f"SELECT model_weight_id, model_catalog_id, deploy_profile_id, "
            f"model_catalog_revision_id, deploy_profile_display_name FROM {WEIGHT_REQUESTS}"
        ).fetchall()
        assert [tuple(row) for row in weights] == [
            ("org--model-a--model", "onprem-ai", "rtx6k--model-a", None, None)
        ]
        images = connection.exec_driver_sql(
            f"SELECT model_image_id, model_catalog_id, deploy_profile_id FROM {IMAGE_REQUESTS}"
        ).fetchall()
        # Only the image whose profile id one catalog holds is linked; the ambiguous and
        # the unlisted ones are left without a request, shown as not linked.
        assert [tuple(row) for row in images] == [
            ("vllm/vllm-openai:v1", "onprem-ai", "rtx6k--model-a")
        ]


def test_the_downgrade_restores_the_column_from_the_earliest_request() -> None:
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _create_pre_0058_schema(connection)
        _insert_profile(connection, "onprem-ai", "rtx6k--model-a")
        _insert_weight(connection, "org--model-a--model", "rtx6k--model-a")
        _insert_image(connection, "vllm/vllm-openai:v1", "rtx6k--model-a")
        _run(connection, "upgrade")
        # A second, later profile requesting the same image.
        connection.exec_driver_sql(
            f"INSERT INTO {IMAGE_REQUESTS} (inference_node_id, model_image_id, model_catalog_id, "
            "deploy_profile_id, requested_at) VALUES (?, 'vllm/vllm-openai:v1', 'onprem-ai', "
            "'rtx6k--later', '2026-09-02 10:00:00')",
            (NODE,),
        )
        _run(connection, "downgrade")
        restored = connection.exec_driver_sql(
            "SELECT deploy_profile_id FROM desired_inference_node_model_images"
        ).fetchall()
        assert [row[0] for row in restored] == ["rtx6k--model-a"]
        assert WEIGHT_REQUESTS not in sa.inspect(connection).get_table_names()


def test_the_downgrade_refuses_and_names_every_artifact_without_a_request() -> None:
    engine = sa.create_engine("sqlite://")
    with engine.connect() as connection:
        _seeded(connection)
        _run(connection, "upgrade")
        with pytest.raises(RuntimeError) as refused:
            _run(connection, "downgrade")
    message = str(refused.value)
    assert "model image lmsysorg/sglang:v1" in message
    assert "model image gone/image:v1" in message
    assert "Remove these artifacts" in message


#: Columns a later migration adds to these tables (0116: the profile's content digest).
ADDED_LATER = {"deploy_profile_digest"}


def test_every_created_table_and_constraint_is_one_the_models_declare() -> None:
    sql = _render("upgrade")
    for table, constraints in (
        (
            WEIGHT_REQUESTS,
            ("pk_desired_inference_node_model_weight_requests", "fk_model_weight_requests_model_weight"),
        ),
        (
            IMAGE_REQUESTS,
            ("pk_desired_inference_node_model_image_requests", "fk_model_image_requests_model_image"),
        ),
    ):
        assert f"CREATE TABLE {table}" in sql
        model_table = Base.metadata.tables[MODEL_NAMES_SINCE_0126.get(table, table)]
        declared = {constraint.name for constraint in model_table.constraints}
        for name in constraints:
            assert MODEL_NAMES_SINCE_0126.get(name, name) in declared and name in sql
        for column in model_table.columns:
            # Migrations 0109, 0110 and 0122 rename columns this migration creates; it creates
            # them under the names they had then.
            if column.name in ADDED_LATER:
                continue
            created_name = CREATED_NAMES.get(column.name, column.name)
            assert created_name in sql
    for table in ("desired_inference_node_model_weights", "desired_inference_node_model_images"):
        assert "deploy_profile_id" not in Base.metadata.tables[MODEL_NAMES_SINCE_0126.get(table, table)].columns
        assert f"ALTER TABLE {table} DROP COLUMN deploy_profile_id" in sql
