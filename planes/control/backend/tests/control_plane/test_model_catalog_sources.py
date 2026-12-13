"""Model catalog sources: the registry, the import, and every way a request is refused.

The route path is ``/api/v1/model-catalog/catalogs/<method-name>``. The import tests
run the real functions against a SQLite session and the memory object store; the route
tests run the real application with the auth and session dependencies overridden, a
recorder in place of the background fetch task, and the memory object store on the
application state -- the same objects production uses, wired for the test.
"""

import asyncio
from datetime import UTC, datetime
from pathlib import Path
from types import SimpleNamespace

import pytest
import uuid
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select

from control_plane import catalog_import
from control_plane import catalog_sources
from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.catalog_import import (
    ModelCatalogImportError,
    ModelCatalogNotFoundError,
    import_model_catalog_content,
)
from control_plane.document_object_store import (
    MemoryDocumentObjectStore,
    model_catalog_object_key,
    model_catalog_prefix,
)
from control_plane.model_weight_providers import (
    HuggingFaceModelWeightSource,
    model_weight_display,
    model_weights_cache_key_for,
)
from control_plane.models import (
    DesiredInferenceServiceRow,
    ModelCatalogRevisionRow,
    ModelCatalogRow,
    CachedFileSetProviderSigningPolicyRow,
)
from tests.control_plane.catalog_test_support import (
    built_deploy_profile_paths,
    invalid_built_deploy_profiles,
    patch_catalog_modules,
)
from tests.control_plane.model_weight_test_support import (
    add_desired_inference_service,
    inference_node_row,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role

CATALOGS = "/api/v1/model-catalog/catalogs"
REVISION = "e9b17a517caa151279eeaf05fc973b3a11d9e0f9"
PINNED_IMAGE = f"vllm/vllm-openai:v0.19.1-cu130@sha256:{'2c' * 32}"


AI_DEPLOY_MARKER_TEMPLATE = """
$schema: https://schemas.onprem.ai/ai-deploy-profiles/v1/ai-deploy.schema.json
display:
  name: Test Model
  short_description: A profile for tests.
  maturity: stable
  author: onprem-ai
hardware:
  gpu:
    product: nvidia-rtx-pro-6000-blackwell
    count: 1
    memory_bytes_per_device: 8589934592
runtime:
  engine: vllm
  compose: compose.yaml
api:
  routing_model_id: "{routing_model_id}"
  openai:
    container: inference
    port: 8080
model:
  format: safetensors
  quantization: fp8
  capabilities:
    input: [text]
    output: [text]
    max_context_length: 131072
  weights:
    model:
      provider: onprem-ai
      repository: "org--{routing_model_id}--model"
"""

AI_DEPLOY_COMPOSE_TEMPLATE = f"""
services:
  inference:
    image: "{PINNED_IMAGE}"
    command: ["vllm", "serve", "/models/model", "--port", "8080"]
    volumes:
      - model:/models/model:ro
    expose: ["8080"]
    healthcheck:
      test: ["CMD", "curl", "--fail", "http://127.0.0.1:8080/health"]
    deploy:
      resources:
        reservations:
          devices:
            - driver: nvidia
              count: 1
              capabilities: [gpu]
volumes:
  model:
    x-ai-deploy:
      weights: model
"""


def profile_file(routing_model_id: str = "model-a") -> str:
    """One valid ai-deploy marker for a test profile."""
    return AI_DEPLOY_MARKER_TEMPLATE.format(routing_model_id=routing_model_id)


def profile_compose() -> str:
    """One valid compose file for a test profile."""
    return AI_DEPLOY_COMPOSE_TEMPLATE


#: Each test catalog's next commit, by object store and catalog id: the import tests
#: stage content, and the git fetch is answered from here.
_STAGED: dict[tuple[int, str], dict[str, bytes]] = {}
#: The object store each staged catalog belongs to, by catalog id, for the fetch.
_STORE_OF: dict[str, int] = {}


@pytest.fixture(autouse=True)
def _no_staged_content_outlives_its_test(monkeypatch: pytest.MonkeyPatch):
    """Answer every git fetch from the staged content, and clear it after every test.
    It is keyed by the object store's id(), and Python gives a freed object's id to a
    new one: without the clearing, a later test's store found an earlier test's
    staged files as its own commit."""

    async def staged_commit(registry_row: ModelCatalogRow, _commit: str) -> dict[str, bytes]:
        key = (_STORE_OF.get(registry_row.model_catalog_id, -1), registry_row.model_catalog_id)
        if key not in _STAGED:
            raise ModelCatalogImportError(
                f"___probe___ the repository of {registry_row.model_catalog_id} holds no commit"
            )
        return dict(_STAGED[key])

    patch_catalog_modules(monkeypatch, "_files_from_git", staged_commit)
    yield
    _STAGED.clear()
    _STORE_OF.clear()


def commit_of(files: dict[str, bytes]) -> str:
    """A 40-hex commit id that changes with the content, as a real commit does."""
    import hashlib

    digest = hashlib.sha1(usedforsecurity=False)
    for path in sorted(files):
        digest.update(path.encode() + b"\0" + files[path])
    return digest.hexdigest()


def synced_directory_catalog(
    object_store: MemoryDocumentObjectStore,
    model_catalog_id: str,
    files: dict[str, bytes],
) -> None:
    """Stage a catalog's next commit: the files, each profile with its compose file.
    ``import_catalog`` imports exactly these."""
    resolved = dict(files)
    marker_paths = {
        path for path in files
        if path.endswith(("ai-deploy.yaml", "ai-deploy.yml", "ai-deploy.json"))
    }
    for marker_path in marker_paths:
        compose_path = marker_path.rsplit("/", 1)[0] + "/compose.yaml"
        if compose_path not in resolved:
            resolved[compose_path] = AI_DEPLOY_COMPOSE_TEMPLATE.encode()
    _STAGED[(id(object_store), model_catalog_id)] = resolved
    _STORE_OF[model_catalog_id] = id(object_store)


def drop_staged_file(object_store, model_catalog_id: str, path: str) -> None:
    """Leave one file out of the staged content: the next commit no longer holds it."""
    del _STAGED[(id(object_store), model_catalog_id)][path]


async def import_catalog(database_session, object_store, model_catalog_id: str):
    """Import the staged content of a catalog as its next commit."""
    staged = _STAGED.get((id(object_store), model_catalog_id))
    return await import_model_catalog_content(
        database_session,
        object_store,
        model_catalog_id,
        git_commit=commit_of(staged) if staged is not None else REVISION,
    )


#: Test catalog ids, in the form the control plane generates.
ACME = "0199e1a2-0000-7000-8000-0000000ac3e0"
OTHER = "0199e1a2-0000-7000-8000-0000000b0b00"
GIT_REPOSITORY = "https://192.0.2.10/acme/catalog.git"


async def add_registry_row(sessions, model_catalog_id: str, **overrides) -> None:
    async with sessions() as database_session:
        row = ModelCatalogRow(
            model_catalog_id=model_catalog_id,
            name=overrides.pop("name", None),
            source_location=overrides.pop("source_location", GIT_REPOSITORY),
            git_ref=overrides.pop("git_ref", "main"),
            retained_revisions=overrides.pop("retained_revisions", 3),
            enabled=overrides.pop("enabled", True),
            created_at=datetime.now(UTC),
        )
        for name, value in overrides.items():
            setattr(row, name, value)
        database_session.add(row)
        await database_session.commit()


# --------------------------------------------------------------------------------------
# The import: content in, index rows out
# --------------------------------------------------------------------------------------


@pytest.fixture
async def imported(tmp_path: Path):
    engine, sessions = await create_sqlite_sessions(tmp_path / "imported.sqlite")
    object_store = MemoryDocumentObjectStore()
    try:
        yield sessions, object_store
    finally:
        await engine.dispose()


async def test_an_import_of_unchanged_content_is_recognized_as_up_to_date(imported) -> None:
    sessions, object_store = imported
    await add_registry_row(sessions, ACME)
    synced_directory_catalog(
        object_store, ACME, {"rtx6k/model-a/ai-deploy.yaml": profile_file().encode()}
    )
    async with sessions() as database_session:
        first = await import_catalog(database_session, object_store, ACME)
        assert first.up_to_date is False
        assert first.deploy_profile_count == 1
        second = await import_catalog(database_session, object_store, ACME)
    assert second.up_to_date is True
    assert second.model_catalog_revision_id == first.model_catalog_revision_id


async def test_a_changed_file_is_a_new_revision_and_the_old_profiles_are_replaced(imported) -> None:
    sessions, object_store = imported
    await add_registry_row(sessions, ACME)
    synced_directory_catalog(
        object_store, ACME, {"rtx6k/model-a/ai-deploy.yaml": profile_file().encode()}
    )
    async with sessions() as database_session:
        first = await import_catalog(database_session, object_store, ACME)
    synced_directory_catalog(
        object_store,
        ACME,
        {"rtx6k/model-b/ai-deploy.yaml": profile_file("model-b").encode()},
    )
    async with sessions() as database_session:
        second = await import_catalog(database_session, object_store, ACME)
        assert second.up_to_date is False
        assert second.model_catalog_revision_id != first.model_catalog_revision_id
    # The built state is the current revision, in full: model-a is gone, not lingering.
    assert built_deploy_profile_paths(ACME) == ["rtx6k/model-b"]


async def test_retention_keeps_only_the_newest_revisions(imported) -> None:
    sessions, object_store = imported
    await add_registry_row(sessions, ACME, retained_revisions=1)
    for routing_model_id in ("model-a", "model-b", "model-c"):
        synced_directory_catalog(
            object_store,
            ACME,
            {"rtx6k/current/ai-deploy.yaml": profile_file(routing_model_id).encode()},
        )
        async with sessions() as database_session:
            await import_catalog(database_session, object_store, ACME)
    async with sessions() as database_session:
        revision_rows = (
            (
                await database_session.execute(
                    select(ModelCatalogRevisionRow).where(
                        ModelCatalogRevisionRow.model_catalog_id == ACME
                    )
                )
            )
            .scalars()
            .all()
        )
    assert len(revision_rows) == 1


async def test_each_commit_is_published_beside_the_ones_before(imported) -> None:
    sessions, object_store = imported
    await add_registry_row(sessions, ACME)
    synced_directory_catalog(object_store, ACME, {"rtx6k/model-a/ai-deploy.yaml": profile_file().encode()})
    async with sessions() as database_session:
        first = await import_catalog(database_session, object_store, ACME)
    assert model_catalog_object_key(
        ACME, first.model_catalog_revision_id, "rtx6k/model-a/ai-deploy.yaml"
    ) in object_store._objects

    # The next revision is written beside the first, never over it: a file removed
    # from the repository is absent from the new revision, and the first revision's
    # files stay exactly as they were for whatever still reads them.
    synced_directory_catalog(
        object_store, ACME, {"rtx6k/model-b/ai-deploy.yaml": profile_file("model-b").encode()}
    )
    async with sessions() as database_session:
        second = await import_catalog(database_session, object_store, ACME)
    assert model_catalog_object_key(
        ACME, second.model_catalog_revision_id, "rtx6k/model-a/ai-deploy.yaml"
    ) not in object_store._objects
    assert model_catalog_object_key(
        ACME, second.model_catalog_revision_id, "rtx6k/model-b/ai-deploy.yaml"
    ) in object_store._objects
    assert model_catalog_object_key(
        ACME, first.model_catalog_revision_id, "rtx6k/model-a/ai-deploy.yaml"
    ) in object_store._objects


async def test_a_repository_that_cannot_be_read_is_recorded_on_the_catalog(imported) -> None:
    sessions, object_store = imported
    await add_registry_row(sessions, ACME)
    async with sessions() as database_session:
        with pytest.raises(ModelCatalogImportError) as failure:
            await import_catalog(database_session, object_store, ACME)
    assert "holds no commit" in str(failure.value)
    async with sessions() as database_session:
        registry_row = await database_session.get(ModelCatalogRow, ACME)
        assert registry_row is not None
        assert registry_row.last_fetch_status == "failed"
        assert "holds no commit" in (registry_row.last_fetch_reason or "")


async def test_two_directories_are_two_deploy_profile_paths_whatever_their_names(imported) -> None:
    sessions, object_store = imported
    await add_registry_row(sessions, ACME)
    # A deploy profile path is the directory's own path, so "a--b" and "a/b" are two
    # profiles; nothing joins their parts into one name that could collide.
    synced_directory_catalog(
        object_store,
        ACME,
        {
            "a--b/ai-deploy.yaml": profile_file().encode(),
            "a/b/ai-deploy.yaml": profile_file("model-b").encode(),
        },
    )
    async with sessions() as database_session:
        result = await import_catalog(database_session, object_store, ACME)
        assert result.deploy_profile_count == 2
        assert result.invalid_deploy_profile_count == 0
    assert set(built_deploy_profile_paths(ACME)) == {"a--b", "a/b"}


async def test_a_profile_file_at_the_catalog_root_is_refused(imported) -> None:
    sessions, object_store = imported
    await add_registry_row(sessions, ACME)
    synced_directory_catalog(
        object_store, ACME, {"ai-deploy.yaml": profile_file().encode()}
    )
    async with sessions() as database_session:
        result = await import_catalog(database_session, object_store, ACME)
        assert result.deploy_profile_count == 0
        assert result.invalid_deploy_profile_count == 1


AI_DEPLOY_MARKER = f"""
$schema: https://schemas.onprem.ai/ai-deploy-profiles/v1/ai-deploy.schema.json
display:
  name: Converted Model
  short_description: A profile in the new format, listed beside legacy ones.
  maturity: stable
  author: onprem-ai
hardware:
  gpu:
    product: nvidia-rtx-pro-6000-blackwell
    count: 1
    memory_bytes_per_device: 8589934592
runtime:
  engine: vllm
  compose: compose.yaml
api:
  routing_model_id: converted-model
  openai:
    container: inference
    port: 8080
model:
  parameter_count: 27000000000
  format: safetensors
  quantization: nvfp4
  capabilities:
    input: [text]
    output: [text]
    max_context_length: 131072
  weights:
    model:
      provider: huggingface
      repository: org/Converted-Model
      revision: "{REVISION}"
      files:
      - model.safetensors
      - config.json
"""

AI_DEPLOY_COMPOSE = f"""
services:
  inference:
    image: "{PINNED_IMAGE}"
    command: ["vllm", "serve", "/models/model"]
    volumes:
      - model:/models/model:ro
    expose: ["8080"]
    deploy:
      resources:
        reservations:
          devices:
            - driver: nvidia
              count: 1
              capabilities: [gpu]
volumes:
  model:
    x-ai-deploy:
      weights: model
"""


async def test_every_ai_deploy_profile_of_a_catalog_is_listed(imported) -> None:
    sessions, object_store = imported
    await add_registry_row(sessions, ACME)
    synced_directory_catalog(
        object_store,
        ACME,
        {
            "rtx6k/converted/ai-deploy.yaml": AI_DEPLOY_MARKER.encode(),
            "rtx6k/converted/compose.yaml": AI_DEPLOY_COMPOSE.encode(),
            "rtx6k/second/ai-deploy.yaml": profile_file().encode(),
        },
    )
    from control_plane.catalog import _indexed_deploy_profiles

    async with sessions() as database_session:
        result = await import_catalog(database_session, object_store, ACME)
        assert result.deploy_profile_count == 2
        assert result.invalid_deploy_profile_count == 0
        deploy_profiles, errors, _catalog_statuses = await _indexed_deploy_profiles(
            database_session, None, None, object_store
        )
    assert errors == []
    converted = next(p for p in deploy_profiles if p["deploy_profile_path"] == "rtx6k/converted")
    assert converted["display"]["name"] == "Converted Model"
    assert converted["runtime"] == "vllm"
    assert converted["routing_model_id"] == "converted-model"
    assert converted["params_b"] == 27
    assert converted["context_length"] == 131072
    source = HuggingFaceModelWeightSource(
        repository="org/Converted-Model", revision=REVISION, files=["model.safetensors", "config.json"]
    )
    assert converted["sources"] == [
        {
            "provider": "huggingface",
            "model_weights_cache_key": model_weights_cache_key_for(source),
            "display": model_weight_display(source).model_dump(mode="json"),
        }
    ]
    assert converted["images"] == [{"model_image_id": "vllm/vllm-openai:v0.19.1-cu130"}]
    # The second entry beside it lists exactly the same way.
    second = next(p for p in deploy_profiles if p["deploy_profile_path"] == "rtx6k/second")
    assert second["display"]["name"] == "Test Model"


async def test_a_directory_with_two_profile_files_is_refused(imported) -> None:
    sessions, object_store = imported
    await add_registry_row(sessions, ACME)
    synced_directory_catalog(
        object_store,
        ACME,
        {
            "rtx6k/both/ai-deploy.yaml": profile_file().encode(),
            "rtx6k/both/ai-deploy.yml": profile_file().encode(),
        },
    )
    async with sessions() as database_session:
        result = await import_catalog(database_session, object_store, ACME)
        assert result.deploy_profile_count == 0
        assert result.invalid_deploy_profile_count == 1
    (invalid_row,) = invalid_built_deploy_profiles(ACME)
    error = invalid_row.error or ""
    assert "ai-deploy.yaml" in error
    assert "ai-deploy.yml" in error
    assert "one marker per directory" in error


async def test_a_compose_profile_without_its_compose_file_is_refused(imported) -> None:
    sessions, object_store = imported
    await add_registry_row(sessions, ACME)
    # Staged directly: the helper would add the missing compose.
    _STORE_OF[ACME] = id(object_store)
    _STAGED[(id(object_store), ACME)] = {
        "rtx6k/converted/ai-deploy.yaml": AI_DEPLOY_MARKER.encode()
    }
    async with sessions() as database_session:
        result = await import_catalog(database_session, object_store, ACME)
        assert result.invalid_deploy_profile_count == 1
    (invalid_row,) = invalid_built_deploy_profiles(ACME)
    assert "is not part of the profile's content" in (invalid_row.error or "")


_MULTIPART_SMOKE_TEST_MARKER = AI_DEPLOY_MARKER.replace(
    "  openai:\n    container: inference\n    port: 8080\n",
    "  openai:\n    container: inference\n    port: 8080\n"
    "    smoke_test:\n"
    "      request:\n"
    "        multipart:\n"
    "        - name: file\n"
    "          file: smoke-test/hello.wav\n"
    "          content_type: audio/wav\n"
    "      expect:\n"
    "        status: 200\n",
)


async def _imported_profile_row(imported, files: dict[str, bytes]):
    sessions, object_store = imported
    await add_registry_row(sessions, ACME)
    synced_directory_catalog(object_store, ACME, files)
    async with sessions() as database_session:
        result = await import_catalog(database_session, object_store, ACME)
    from control_plane.model_catalog_built_state import model_catalog_built_states

    built = model_catalog_built_states.held(ACME)
    assert built is not None
    (row,) = built.deploy_profiles
    return result, row, object_store


async def test_a_smoke_test_file_is_stored_with_the_profile_it_belongs_to(imported) -> None:
    from control_plane.document_object_store import model_catalog_object_key

    result, row, object_store = await _imported_profile_row(
        imported,
        {
            "rtx6k/converted/ai-deploy.yaml": _MULTIPART_SMOKE_TEST_MARKER.encode(),
            "rtx6k/converted/compose.yaml": AI_DEPLOY_COMPOSE.encode(),
            "rtx6k/converted/smoke-test/hello.wav": b"RIFF___probe___",
        },
    )
    assert (row.valid, row.error) == (True, None)
    # The file is in the revision the import stored, where the smoke test reads it.
    stored = await object_store.read_object(
        model_catalog_object_key(ACME, result.model_catalog_revision_id, "rtx6k/converted/smoke-test/hello.wav")
    )
    assert stored == b"RIFF___probe___"


_CONTAINER_FILES_COMPOSE = AI_DEPLOY_COMPOSE.replace(
    "      - model:/models/model:ro\n",
    "      - model:/models/model:ro\n      - ./container-files:/opt/profile-files:ro\n",
)


def _profile_findings_cases() -> list:
    """Each case: the profile's files, the checker rule that judges it, and the words
    its finding carries. None of them makes the profile unreadable."""
    from control_plane.catalog import MAX_CONTAINER_FILE_BYTES, MAX_PROFILE_CONTAINER_FILES_BYTES

    openapi_marker = AI_DEPLOY_MARKER.replace(
        "  openai:\n    container: inference\n    port: 8080\n",
        "  openai:\n    container: inference\n    port: 8080\n"
        "    openapi: api/custom.yaml\n",
    )
    total_count = MAX_PROFILE_CONTAINER_FILES_BYTES // MAX_CONTAINER_FILE_BYTES + 1
    return [
        pytest.param(
            {
                "rtx6k/converted/ai-deploy.yaml": openapi_marker.encode(),
                "rtx6k/converted/compose.yaml": AI_DEPLOY_COMPOSE.encode(),
            },
            "marker.openapi-files",
            "api/custom.yaml",
            id="openapi-file-missing",
        ),
        pytest.param(
            {
                "rtx6k/converted/ai-deploy.yaml": _MULTIPART_SMOKE_TEST_MARKER.encode(),
                "rtx6k/converted/compose.yaml": AI_DEPLOY_COMPOSE.encode(),
            },
            "marker.smoke-test-files",
            "api.openai.smoke_test.request.multipart[0].file names the file "
            "'smoke-test/hello.wav', which is not part of the profile's content",
            id="smoke-test-file-missing",
        ),
        pytest.param(
            {
                "rtx6k/converted/ai-deploy.yaml": _MULTIPART_SMOKE_TEST_MARKER.encode(),
                "rtx6k/converted/compose.yaml": AI_DEPLOY_COMPOSE.encode(),
                "rtx6k/converted/smoke-test/hello.wav": b"x" * (MAX_CONTAINER_FILE_BYTES + 1),
            },
            "marker.smoke-test-files",
            f"more than the {MAX_CONTAINER_FILE_BYTES} a smoke test sends",
            id="smoke-test-file-too-big",
        ),
        pytest.param(
            {
                "rtx6k/converted/ai-deploy.yaml": AI_DEPLOY_MARKER.encode(),
                "rtx6k/converted/compose.yaml": _CONTAINER_FILES_COMPOSE.encode(),
                "rtx6k/converted/container-files/chat_template.jinja": b"{{ messages }}",
                "rtx6k/converted/container-files/screenshot.png": b"x"
                * (MAX_CONTAINER_FILE_BYTES + 1),
            },
            "compose.container-files",
            "the container file 'container-files/screenshot.png' has "
            f"{MAX_CONTAINER_FILE_BYTES + 1} bytes",
            id="container-file-too-big",
        ),
        pytest.param(
            {
                "rtx6k/converted/ai-deploy.yaml": AI_DEPLOY_MARKER.encode(),
                "rtx6k/converted/compose.yaml": _CONTAINER_FILES_COMPOSE.encode(),
            }
            | {
                f"rtx6k/converted/container-files/part-{index}.bin": b"x"
                * MAX_CONTAINER_FILE_BYTES
                for index in range(total_count)
            },
            "compose.container-files",
            f"more than the {MAX_PROFILE_CONTAINER_FILES_BYTES}",
            id="container-files-over-total",
        ),
    ]


#: The format's parsers. Only the deploy profile checker calls them to decide whether
#: a profile can be read (``read_profile``, ``readable_profile``); every other reader of
#: a profile -- import, deploy, the document view -- takes the checker's parse.
PROFILE_PARSERS = (
    "parse_ai_deploy_profile(",
    "parse_compose_profile(",
    "parse_compose_file(",
    "load_profile_yaml(",
)


def test_only_the_checker_reads_a_profile() -> None:
    """One judgement of whether a profile can be read, and one parse of it: the
    checker's. A second parser call outside it is a second validation that drifts."""
    root = Path(__file__).resolve().parents[2] / "control_plane"
    checker = root / "deploy_profile_checks"
    # The parsers' own module defines them; the format module parses a compose file's
    # images from the document it is handed, never from bytes.
    defining = {root / "ai_deploy_profiles.py", root / "ai_deploy_compose.py", root / "ai_deploy_schema.py"}
    offenders = []
    for path in sorted(root.rglob("*.py")):
        if checker in path.parents or path in defining:
            continue
        text = path.read_text(encoding="utf-8")
        offenders.extend(
            f"{path.relative_to(root)}: {parser}" for parser in PROFILE_PARSERS if parser in text
        )
    assert offenders == [], (
        "a profile is parsed outside the deploy profile checker; read it with "
        f"readable_profile instead: {offenders}"
    )


def test_the_import_judges_nothing_itself() -> None:
    """The import asks the checker whether a profile can be read, and summarizes it;
    it holds no rule, refusal or parser of its own."""
    import inspect

    from control_plane.catalog_import import _parse_ai_deploy_profile_marker

    source = inspect.getsource(_parse_ai_deploy_profile_marker)
    assert "readable_profile(" in source
    assert "raise " not in source, "a refusal in the import: is it a checker rule?"


@pytest.mark.parametrize(("files", "rule_id", "words"), _profile_findings_cases())
async def test_a_profile_finding_is_the_checkers_and_the_profile_stays_readable(
    imported, files: dict[str, bytes], rule_id: str, words: str
) -> None:
    """The import makes a profile unreadable only when its files cannot be read as a
    profile; every other rule is the deploy profile checker's, which reports the
    finding with its file and its words and blocks nothing (#186)."""
    from control_plane.deploy_profile_checks import check_catalog

    _, row, _ = await _imported_profile_row(imported, files)
    assert (row.valid, row.error) == (True, None)

    (check,) = await check_catalog(files, None)
    findings = [problem for problem in check.report.problems if problem.rule_id == rule_id]
    assert findings, check.report.problems
    assert any(words in problem.message for problem in findings), findings


async def test_container_files_the_compose_file_does_not_mount_are_not_bounded(imported) -> None:
    from control_plane.catalog import MAX_CONTAINER_FILE_BYTES

    _, row, _ = await _imported_profile_row(
        imported,
        {
            "rtx6k/converted/ai-deploy.yaml": AI_DEPLOY_MARKER.encode(),
            "rtx6k/converted/compose.yaml": AI_DEPLOY_COMPOSE.encode(),
            "rtx6k/converted/container-files/large.bin": b"x" * (MAX_CONTAINER_FILE_BYTES + 1),
        },
    )
    assert row.valid is True, row.error


async def test_a_tag_only_compose_image_is_listed_beside_the_profile(imported) -> None:
    sessions, object_store = imported
    await add_registry_row(sessions, ACME)
    compose = AI_DEPLOY_COMPOSE.replace(PINNED_IMAGE, "onpremai/engine:unpinned")
    synced_directory_catalog(
        object_store,
        ACME,
        {
            "rtx6k/converted/ai-deploy.yaml": AI_DEPLOY_MARKER.encode(),
            "rtx6k/converted/compose.yaml": compose.encode(),
        },
    )
    from control_plane.catalog import _indexed_deploy_profiles

    async with sessions() as database_session:
        result = await import_catalog(database_session, object_store, ACME)
        assert result.deploy_profile_count == 1
        assert result.invalid_deploy_profile_count == 0
        deploy_profiles, _errors, _catalog_statuses = await _indexed_deploy_profiles(
            database_session, None, None, object_store
        )
    (converted,) = deploy_profiles
    # A tag-only image is listed like any other; the checker reports it (#187).
    assert converted["image_errors"] == []
    assert {"model_image_id": "onpremai/engine:unpinned"} in converted["images"]


async def test_an_unknown_catalog_is_reported_as_such(imported) -> None:
    sessions, object_store = imported
    async with sessions() as database_session:
        with pytest.raises(ModelCatalogNotFoundError, match="nope"):
            await import_catalog(database_session, object_store, "nope")


# --------------------------------------------------------------------------------------
# At start: the first import of a catalog that has none, the bytes of removed ones
# --------------------------------------------------------------------------------------


@pytest.fixture
async def starting(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    engine, sessions = await create_sqlite_sessions(tmp_path / "starting.sqlite")
    object_store = MemoryDocumentObjectStore()
    patch_catalog_modules(monkeypatch, "session_factory", sessions)
    started: list[str] = []

    async def record_fetch(model_catalog_id: str, store, git_commit: str | None = None) -> bool:
        started.append(model_catalog_id)
        return True

    patch_catalog_modules(monkeypatch, "start_model_catalog_fetch", record_fetch)

    async def no_repository(_registry_row) -> None:
        return None

    patch_catalog_modules(monkeypatch, "ensure_catalog_repository", no_repository)
    try:
        yield sessions, object_store, started
    finally:
        await engine.dispose()


async def test_the_start_imports_each_enabled_catalog_that_was_never_imported(starting) -> None:
    sessions, object_store, started = starting
    await add_registry_row(sessions, ACME)
    await add_registry_row(sessions, OTHER, enabled=False)
    imported_before = "0199e1a2-0000-7000-8000-0000000d0e00"
    await add_registry_row(
        sessions, imported_before, current_model_catalog_revision_id=REVISION, last_fetch_started_at=datetime.now(UTC)
    )

    await catalog_import.prepare_model_catalogs_at_start(object_store)

    assert started == [ACME]
    async with sessions() as database_session:
        # Downloads verify the OnPrem AI signer out of the box: the identity alone, as
        # our certificates carry no OIDC issuer. The policy is the provider's.
        provider_row = await database_session.get(CachedFileSetProviderSigningPolicyRow, "onprem-ai")
    assert provider_row is not None
    assert provider_row.verify_signatures is True
    assert provider_row.sigstore_identity == "https://onprem.ai/signing/model-weights"
    assert provider_row.sigstore_issuer is None


async def test_the_start_deletes_the_stored_content_of_catalogs_no_longer_registered(starting) -> None:
    sessions, object_store, _started = starting
    await add_registry_row(sessions, ACME)
    await object_store.write_object(model_catalog_object_key(ACME, REVISION, "a.yaml"), b"___probe___")
    await object_store.write_object(model_catalog_object_key("onprem-ai", REVISION, "a.yaml"), b"___probe___")

    await catalog_import.prepare_model_catalogs_at_start(object_store)

    assert model_catalog_object_key(ACME, REVISION, "a.yaml") in object_store._objects
    assert not [key for key in object_store._objects if key.startswith(model_catalog_prefix("onprem-ai"))]


# --------------------------------------------------------------------------------------
# The routes: what an operator can ask for, and every way it is refused
# --------------------------------------------------------------------------------------


@pytest.fixture
async def api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "catalogs.sqlite")
    object_store = MemoryDocumentObjectStore()

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    from control_plane.main import fastapi_app

    # The catalog commands are an administrator's; a test that is about an Operator
    # signs in as ``api.operator``.
    operator = account("operator", Role.OPERATOR, user_id=uuid.uuid4())
    admin = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = lambda: admin
    fastapi_app.dependency_overrides[get_session] = override_get_session
    fastapi_app.state.document_object_store = object_store

    started_fetches: list[tuple[str, MemoryDocumentObjectStore]] = []

    async def record_fetch(model_catalog_id: str, store, git_commit: str | None = None) -> bool:
        # The real claim on the catalog's row, without running the import: the routes'
        # answers read the claim, and the import itself is tested on its own.
        started_fetches.append((model_catalog_id, store))
        claimed = await catalog_import.claim_model_catalog_import(model_catalog_id)
        if claimed:
            # The recorded import finishes at once, as a real one does when it is done.
            async with sessions() as database_session:
                started_at = await database_session.scalar(
                    select(ModelCatalogRow.import_started_at).where(
                        ModelCatalogRow.model_catalog_id == model_catalog_id
                    )
                )
            await catalog_import._release_model_catalog_import(model_catalog_id, started_at)
        return claimed

    patch_catalog_modules(monkeypatch, "start_model_catalog_fetch", record_fetch)
    patch_catalog_modules(monkeypatch, "session_factory", sessions)
    # The catalog git server's side of an add or a change: recorded, not run (its own
    # tests are in test_catalog_repositories.py).
    repositories: list[tuple[str, str | None, str]] = []

    async def record_repository(registry_row) -> None:
        repositories.append((registry_row.model_catalog_id, registry_row.source_location, registry_row.git_ref))

    patch_catalog_modules(monkeypatch, "ensure_catalog_repository", record_repository)

    try:
        async with AsyncClient(
            transport=ASGITransport(app=fastapi_app), base_url="http://test"
        ) as client:
            yield SimpleNamespace(
                app=fastapi_app,
                client=client,
                operator=operator,
                sessions=sessions,
                object_store=object_store,
                started_fetches=started_fetches,
                repositories=repositories,
            )
    finally:
        fastapi_app.dependency_overrides.clear()
        del fastapi_app.state.document_object_store
        await engine.dispose()


def git_add(**fields: object) -> dict[str, object]:
    """The add request of a catalog."""
    return {"source_location": GIT_REPOSITORY, "git_ref": "main", **fields}


def is_generated_id(value: str) -> bool:
    try:
        return str(uuid.UUID(value)) == value
    except ValueError:
        return False


async def test_add_gives_the_catalog_an_id_and_starts_its_first_fetch(api) -> None:
    response = await api.client.post(f"{CATALOGS}/add", json=git_add())
    assert response.status_code == 202, response.text
    catalog = response.json()["model_catalog"]
    assert is_generated_id(catalog["model_catalog_id"])
    assert catalog["name"] is None
    assert (catalog["source_location"], catalog["git_ref"], catalog["git_subdirectory"]) == (
        GIT_REPOSITORY,
        "main",
        None,
    )
    assert catalog["enabled"] is True
    assert catalog["is_official"] is False
    assert catalog["credential_configured"] is False
    assert catalog["retained_revisions"] == 3
    assert catalog["last_fetch_started_at"] is not None
    assert api.started_fetches == [(catalog["model_catalog_id"], api.object_store)]
    listed = await api.client.get(f"{CATALOGS}/list")
    assert [view["model_catalog_id"] for view in listed.json()["model_catalogs"]] == [
        catalog["model_catalog_id"]
    ]


async def test_one_repository_can_be_added_twice_each_with_its_own_id(api) -> None:
    first = await api.client.post(f"{CATALOGS}/add", json=git_add(git_subdirectory="profiles/rtx6k"))
    second = await api.client.post(f"{CATALOGS}/add", json=git_add(git_subdirectory="profiles/h200"))
    assert first.status_code == second.status_code == 202
    ids = {first.json()["model_catalog"]["model_catalog_id"], second.json()["model_catalog"]["model_catalog_id"]}
    assert len(ids) == 2
    listed = (await api.client.get(f"{CATALOGS}/list")).json()["model_catalogs"]
    assert sorted(view["git_subdirectory"] for view in listed) == ["profiles/h200", "profiles/rtx6k"]


async def test_a_name_is_optional_unique_and_in_its_form(api) -> None:
    named = await api.client.post(f"{CATALOGS}/add", json=git_add(name="acme-models"))
    assert named.status_code == 202
    assert named.json()["model_catalog"]["name"] == "acme-models"
    taken = await api.client.post(f"{CATALOGS}/add", json=git_add(name="acme-models"))
    assert taken.status_code == 422
    assert "is named 'acme-models'" in taken.json()["detail"]
    for bad_name in ("Acme", "acme_models", "acme--models", "-acme", "acme-"):
        response = await api.client.post(f"{CATALOGS}/add", json=git_add(name=bad_name))
        assert response.status_code == 422, bad_name
        assert "lowercase letters, digits, and single hyphens" in response.json()["detail"], bad_name
    assert len(api.started_fetches) == 1


async def test_a_catalog_without_an_upstream_waits_for_its_first_push(api) -> None:
    response = await api.client.post(f"{CATALOGS}/add", json={"name": "my-drafts"})
    assert response.status_code == 202, response.text
    catalog = response.json()["model_catalog"]
    assert (catalog["source_location"], catalog["git_ref"]) == (None, "main")
    assert catalog["is_official"] is False
    # Its repository is made at once, so it can be cloned; nothing to import until a push.
    assert api.repositories == [(catalog["model_catalog_id"], None, "main")]
    assert api.started_fetches == []
    access = await api.client.get(
        f"{CATALOGS}/git-access", params={"model_catalog_id": catalog["model_catalog_id"]}
    )
    assert access.json()["git_push_accepted"] is True
    assert access.json()["git_push_refused_reason"] is None
    clone_url = f"http://test/git/catalogs/{catalog['model_catalog_id']}.git"
    assert access.json()["git_clone_url"] == clone_url
    assert access.json()["git_branch"] == "main"
    # Nothing was pushed yet, so there is no branch to name in the clone.
    assert access.json()["git_clone_command"] == f"git clone {clone_url}"
    assert access.json()["git_push_command"] == "git push origin HEAD:main"
    check = await api.client.post(f"{CATALOGS}/add", json={"dry_run": True})
    assert check.status_code == 422
    assert "set source_location" in check.json()["detail"]


async def test_a_catalog_with_an_upstream_refuses_pushes_naming_the_fork(api) -> None:
    added = (await api.client.post(f"{CATALOGS}/add", json=git_add())).json()["model_catalog"]
    access = await api.client.get(f"{CATALOGS}/git-access", params={"model_catalog_id": added["model_catalog_id"]})
    assert access.json()["git_push_accepted"] is False
    assert "fork it" in access.json()["git_push_refused_reason"]
    # Changes go to the upstream, so that is where to clone it.
    assert access.json()["git_clone_url"] == GIT_REPOSITORY
    assert access.json()["git_branch"] == "main"
    assert access.json()["git_clone_command"] == f"git clone --branch main {GIT_REPOSITORY}"
    assert access.json()["git_push_command"] is None


async def test_git_access_answers_the_address_the_caller_reached_the_control_plane_at(api) -> None:
    """The clone address is the caller's own way to the control plane: the Host the
    request named, with the scheme the edge proxy states, never an internal name."""
    catalog = (await api.client.post(f"{CATALOGS}/add", json={"name": "pushed"})).json()["model_catalog"]

    access = await api.client.get(
        f"{CATALOGS}/git-access",
        params={"model_catalog_id": catalog["model_catalog_id"]},
        headers={"Host": "192.0.2.10:3443", "X-Forwarded-Proto": "https"},
    )

    assert access.json()["git_clone_url"] == (
        f"https://192.0.2.10:3443/git/catalogs/{catalog['model_catalog_id']}.git"
    )


async def test_git_access_for_a_draft_answers_its_catalogs_repository_and_the_drafts_branch(api) -> None:
    """A draft has an id of its own and no repository of its own: its git access is
    its catalog's repository and the branch drafts/<draft name>, with the commands that
    clone that branch and push to it."""
    catalog = (await api.client.post(f"{CATALOGS}/add", json={"name": "pushed"})).json()["model_catalog"]
    draft_id = "0199e1a2-0000-7000-8000-000000000d7a"
    async with api.sessions() as database_session:
        database_session.add(
            ModelCatalogRow(
                model_catalog_id=draft_id,
                draft_of_model_catalog_id=catalog["model_catalog_id"],
                git_ref="drafts/tune-batch",
                current_model_catalog_revision_id=REVISION,
                created_at=datetime.now(UTC),
            )
        )
        await database_session.commit()

    access = (await api.client.get(f"{CATALOGS}/git-access", params={"model_catalog_id": draft_id})).json()

    clone_url = f"http://test/git/catalogs/{catalog['model_catalog_id']}.git"
    assert access["model_catalog_id"] == draft_id
    assert access["git_clone_url"] == clone_url
    assert access["git_branch"] == "drafts/tune-batch"
    assert access["git_clone_command"] == f"git clone --branch drafts/tune-batch {clone_url}"
    assert access["git_push_command"] == "git push origin HEAD:drafts/tune-batch"
    assert access["git_push_accepted"] is True


async def test_add_takes_no_id(api) -> None:
    response = await api.client.post(f"{CATALOGS}/add", json=git_add(model_catalog_id="acme"))
    assert response.status_code == 422
    assert api.started_fetches == []


@pytest.mark.parametrize(
    ("fields", "expected"),
    [
        ({"source_location": "http://10.0.4.12/a.git"}, "https://"),
        ({"source_location": "https://u:hunter2@10.0.4.12/a.git"}, "user name or password"),
        ({"git_ref": "-x"}, "branch, tag or commit"),
        ({"credential_secret_file": "/run/secrets/token"}, "sign-in are not supported yet"),
        ({"git_subdirectory": "../outside"}, "repository's root"),
    ],
)
async def test_add_refuses_an_unsafe_repository_naming_the_fix(
    api, fields: dict[str, str], expected: str
) -> None:
    response = await api.client.post(f"{CATALOGS}/add", json=git_add(**fields))
    assert response.status_code == 422
    assert expected in response.json()["detail"]
    assert "hunter2" not in response.json()["detail"]
    assert api.started_fetches == []


async def test_update_changes_the_settings_and_nothing_else(api) -> None:
    added = (await api.client.post(f"{CATALOGS}/add", json=git_add(git_subdirectory="profiles"))).json()
    model_catalog_id = added["model_catalog"]["model_catalog_id"]

    response = await api.client.post(
        f"{CATALOGS}/update",
        json={"model_catalog_id": model_catalog_id, "name": "acme", "git_ref": "v1.4", "retained_revisions": 5},
    )

    assert response.status_code == 200, response.text
    view = response.json()["model_catalog"]
    assert (view["name"], view["git_ref"], view["retained_revisions"]) == ("acme", "v1.4", 5)
    assert (view["source_location"], view["git_subdirectory"]) == (GIT_REPOSITORY, "profiles")
    removed = await api.client.post(f"{CATALOGS}/update", json={"model_catalog_id": model_catalog_id, "remove_name": True})
    assert removed.json()["model_catalog"]["name"] is None


async def test_moving_a_catalog_to_another_repository_or_path_imports_it_again(api) -> None:
    added = (await api.client.post(f"{CATALOGS}/add", json=git_add(git_subdirectory="profiles"))).json()
    model_catalog_id = added["model_catalog"]["model_catalog_id"]
    assert len(api.started_fetches) == 1

    moved = await api.client.post(
        f"{CATALOGS}/update",
        json={
            "model_catalog_id": model_catalog_id,
            "source_location": "https://10.0.4.12/acme/other.git",
            "whole_repository": True,
        },
    )

    assert moved.status_code == 200, moved.text
    view = moved.json()["model_catalog"]
    assert (view["source_location"], view["git_subdirectory"]) == ("https://10.0.4.12/acme/other.git", None)
    # The catalog git server follows the new upstream, and the move is imported at
    # once; a name-only change touches neither.
    assert api.repositories[-1] == (model_catalog_id, "https://10.0.4.12/acme/other.git", "main")
    assert len(api.started_fetches) == 2
    await api.client.post(f"{CATALOGS}/update", json={"model_catalog_id": model_catalog_id, "name": "acme"})
    assert len(api.started_fetches) == 2
    refused = await api.client.post(
        f"{CATALOGS}/update",
        json={"model_catalog_id": model_catalog_id, "source_location": "http://10.0.4.12/a.git"},
    )
    assert refused.status_code == 422
    assert "https://" in refused.json()["detail"]


async def test_a_catalog_can_be_removed_while_models_deployed_from_it_run(api) -> None:
    await add_registry_row(api.sessions, ACME)
    async with api.sessions() as database_session:
        node = inference_node_row(uuid.uuid4())
        database_session.add(node)
        await database_session.flush()
        await add_desired_inference_service(
            database_session, node.inference_node_id, model_catalog_id=ACME, deploy_profile_path="rtx6k/model-a"
        )
        await database_session.commit()

    response = await api.client.post(f"{CATALOGS}/remove", json={"model_catalog_id": ACME})

    assert response.status_code == 200, response.text
    async with api.sessions() as database_session:
        # The service keeps running: it reads its own copy of the profile.
        assert len((await database_session.scalars(select(DesiredInferenceServiceRow))).all()) == 1


async def test_disabling_starts_nothing_and_enabling_starts_an_import(api) -> None:
    added = (await api.client.post(f"{CATALOGS}/add", json=git_add())).json()
    model_catalog_id = added["model_catalog"]["model_catalog_id"]
    assert len(api.started_fetches) == 1

    disabled = await api.client.post(f"{CATALOGS}/update", json={"model_catalog_id": model_catalog_id, "enabled": False})
    assert disabled.json()["model_catalog"]["enabled"] is False
    assert len(api.started_fetches) == 1

    await api.client.post(f"{CATALOGS}/update", json={"model_catalog_id": model_catalog_id, "enabled": True})
    assert len(api.started_fetches) == 2


async def test_catalog_management_requires_an_administrator(api) -> None:
    # Signed in as an Operator, who does not hold model-catalog:write: the management
    # commands must answer 403, not act.
    api.app.dependency_overrides[require_user] = lambda: api.operator
    response = await api.client.post(f"{CATALOGS}/add", json=git_add())
    assert response.status_code == 403
    assert "model-catalog:write" in response.json()["detail"]
    assert api.started_fetches == []


async def test_remove_deletes_the_catalog_its_index_and_its_content(api) -> None:
    await add_registry_row(api.sessions, ACME, source_location="https://github.com/onprem-ai/deployment-catalog")
    synced_directory_catalog(api.object_store, ACME, {"rtx6k/model-a/ai-deploy.yaml": profile_file().encode()})
    async with api.sessions() as database_session:
        await import_catalog(database_session, api.object_store, ACME)

    # Official or not, every catalog can be removed.
    response = await api.client.post(f"{CATALOGS}/remove", json={"model_catalog_id": ACME})

    assert response.status_code == 200
    assert response.json()["model_catalogs"] == []
    async with api.sessions() as database_session:
        assert await database_session.get(ModelCatalogRow, ACME) is None
    from control_plane.model_catalog_built_state import model_catalog_built_states

    assert model_catalog_built_states.held(ACME) is None
    assert not [key for key in api.object_store._objects if key.startswith(model_catalog_prefix(ACME))]


async def test_remove_names_an_unknown_catalog(api) -> None:
    response = await api.client.post(f"{CATALOGS}/remove", json={"model_catalog_id": "nope"})
    assert response.status_code == 404
    assert "nope" in response.json()["detail"]


async def test_fetch_updates_starts_one_import_of_one_catalog(api) -> None:
    await add_registry_row(api.sessions, ACME)
    synced_directory_catalog(api.object_store, ACME, {"rtx6k/model-a/ai-deploy.yaml": profile_file().encode()})
    async with api.sessions() as database_session:
        await import_catalog(database_session, api.object_store, ACME)

    response = await api.client.post(f"{CATALOGS}/fetch-updates", json={"model_catalog_id": ACME})

    # Answered once the import is done: 200, with its outcome.
    assert response.status_code == 200
    assert response.json()["import_finished"] is True
    assert "message" not in response.json()
    catalog = response.json()["model_catalog"]
    assert catalog["import_started_at"] is None
    # The counts are the current revision's, so the page answers what it listed.
    assert catalog["deploy_profile_count"] == 1
    assert catalog["invalid_deploy_profile_count"] == 0
    assert catalog["current_model_catalog_revision_id"] is not None
    assert api.started_fetches == [(ACME, api.object_store)]


async def test_fetch_updates_answers_after_the_import_with_the_new_revision(api, monkeypatch) -> None:
    """The answer is the import's outcome, never the state from before it: a caller
    that changed a profile reads the new revision's counts in the same answer."""
    await add_registry_row(api.sessions, ACME)
    synced_directory_catalog(api.object_store, ACME, {"rtx6k/model-a/ai-deploy.yaml": profile_file().encode()})
    async with api.sessions() as database_session:
        await import_catalog(database_session, api.object_store, ACME)
    # The repository gains a second profile; the import this request starts takes it in.
    synced_directory_catalog(
        api.object_store,
        ACME,
        {
            "rtx6k/model-a/ai-deploy.yaml": profile_file().encode(),
            "rtx6k/model-b/ai-deploy.yaml": profile_file(routing_model_id="model-b").encode(),
        },
    )

    async def import_while_claimed(model_catalog_id, store, git_commit=None) -> bool:
        claimed = await catalog_import.claim_model_catalog_import(model_catalog_id)
        async with api.sessions() as database_session:
            started_at = await database_session.scalar(
                select(ModelCatalogRow.import_started_at).where(ModelCatalogRow.model_catalog_id == model_catalog_id)
            )

        async def run() -> None:
            async with api.sessions() as database_session:
                await import_catalog(database_session, store, model_catalog_id)
            await catalog_import._release_model_catalog_import(model_catalog_id, started_at)

        # Runs after the route returned from the start, as a real import does.
        task = asyncio.create_task(run())
        background.append(task)
        return claimed

    background: list[asyncio.Task[None]] = []
    patch_catalog_modules(monkeypatch, "start_model_catalog_fetch", import_while_claimed)
    patch_catalog_modules(monkeypatch, "_IMPORT_WAIT_POLL_SECONDS", 0.0)

    response = await api.client.post(f"{CATALOGS}/fetch-updates", json={"model_catalog_id": ACME})
    await asyncio.gather(*background)

    assert response.status_code == 200, response.text
    assert response.json()["import_finished"] is True
    catalog = response.json()["model_catalog"]
    assert catalog["deploy_profile_count"] == 2
    assert catalog["last_fetch_status"] == "ok"
    assert catalog["import_started_at"] is None


async def test_fetch_updates_says_how_to_wait_for_an_import_still_running(api, monkeypatch) -> None:
    await add_registry_row(api.sessions, ACME)

    async def claim_and_keep(model_catalog_id, store, git_commit=None) -> bool:
        # An import that does not finish while the request waits.
        return await catalog_import.claim_model_catalog_import(model_catalog_id)

    patch_catalog_modules(monkeypatch, "start_model_catalog_fetch", claim_and_keep)
    patch_catalog_modules(monkeypatch, "FETCH_UPDATES_WAIT_SECONDS", 0.0)

    response = await api.client.post(f"{CATALOGS}/fetch-updates", json={"model_catalog_id": ACME})

    assert response.status_code == 202, response.text
    answer = response.json()
    assert answer["import_finished"] is False
    assert answer["model_catalog"]["import_started_at"] is not None
    assert "still running" in answer["message"]
    assert "Call fetch-updates again" in answer["message"]
    assert "import_started_at is null" in answer["message"]


async def test_fetch_updates_refuses_a_disabled_catalog_and_names_an_unknown_one(api) -> None:
    await add_registry_row(api.sessions, ACME, enabled=False)
    response = await api.client.post(f"{CATALOGS}/fetch-updates", json={"model_catalog_id": ACME})
    assert response.status_code == 422
    assert "disabled" in response.json()["detail"]

    unknown = await api.client.post(f"{CATALOGS}/fetch-updates", json={"model_catalog_id": "nope"})
    assert unknown.status_code == 404
    assert "nope" in unknown.json()["detail"]


async def test_the_catalogs_list_is_readable_by_every_signed_in_operator(api) -> None:
    # model-catalog:read, which the Operator holds, guards the list: seeing where
    # profiles come from is everyone's; managing sources is an administrator's.
    api.app.dependency_overrides[require_user] = lambda: api.operator
    await add_registry_row(api.sessions, ACME)
    response = await api.client.get(f"{CATALOGS}/list")
    assert response.status_code == 200
    (view,) = response.json()["model_catalogs"]
    assert view["model_catalog_id"] == ACME
    assert view["deploy_profile_count"] == 0
    assert view["last_fetch_status"] is None


class TestNoServerPathsOrInternalsInImportReasons:
    def test_a_profile_parse_failure_records_the_reason_without_class_names(
        self,
    ) -> None:
        """The per-profile reason is the complete message, not a class-name
        prefix over it."""
        from control_plane.catalog_import import _parse_ai_deploy_profile_marker

        parsed = _parse_ai_deploy_profile_marker(
            "bad-profile",
            "bad-profile/ai-deploy.yaml",
            {"bad-profile/ai-deploy.yaml": b"not: a marker"},
        )
        assert parsed.valid is False
        assert parsed.error is not None
        # The class-name prefix over the reason is gone; the reason itself
        # stays, complete. (The message the profile parser builds may still
        # name its own validation vocabulary -- that wording is the parser's
        # deliberate refusal text, not this recording layer's leak.)
        assert "AiDeployProfileError:" not in parsed.error
        assert "yaml.YAMLError:" not in parsed.error
        assert len(parsed.error) > 10


class TestTheBoundedProfileFileRead:
    async def test_an_oversized_profile_file_is_refused_before_its_bytes_are_read(
        self, tmp_path
    ) -> None:
        """The size gate runs on the listing, so a multi-gigabyte profile file never
        lands in memory before the refusal that names it."""
        from control_plane.catalog import MAX_CONTAINER_FILE_BYTES, _read_profile_file_bounded
        from control_plane.document_object_store import MemoryDocumentObjectStore

        store = MemoryDocumentObjectStore()
        huge = b"x" * (MAX_CONTAINER_FILE_BYTES + 1)
        read_keys: list[str] = []
        original_read = store.read_object

        async def recording_read(key: str) -> bytes:
            read_keys.append(key)
            return await original_read(key)

        store.read_object = recording_read  # type: ignore[method-assign]
        await store.write_object("catalog/profiles/p/container-files/huge.txt", huge)

        from control_plane.catalog import DeployProfileError

        with pytest.raises(DeployProfileError, match="huge.txt"):
            await _read_profile_file_bounded(
                store,
                "catalog/profiles/p/container-files/huge.txt",
                lambda size_bytes: f"container-files/huge.txt is {size_bytes} bytes",
            )
        assert read_keys == []  # the bytes were never read


class TestStrictnessLandsAtImport:
    """The runtime-independent checks run at import, on the profile's index
    row, where the operator still has a cheap retry -- not first at deploy."""

    def test_an_invalid_healthcheck_url_is_refused_at_parse(self) -> None:
        from control_plane.ai_deploy_compose import (
            AiDeployComposeError,
            parse_compose_profile,
        )

        compose = (
            b"services:\n"
            b"  engine:\n"
            b"    image: vllm/vllm-openai:latest\n"
            b"    healthcheck:\n"
            b"      test: ['CMD', 'curl', '--fail', 'ftp://127.0.0.1:8000/v1/health']\n"
        )
        with pytest.raises(AiDeployComposeError, match="not a plain http URL"):
            parse_compose_profile(compose, "the compose file")

    def test_an_overflowing_memory_value_is_refused_at_parse(self) -> None:
        from control_plane.ai_deploy_compose import (
            AiDeployComposeError,
            parse_compose_profile,
        )

        compose = (
            b"services:\n"
            b"  engine:\n"
            b"    image: vllm/vllm-openai:latest\n"
            b"    deploy:\n"
            b"      resources:\n"
            b"        limits:\n"
            b"          memory: 18446744073709551616g\n"
        )
        with pytest.raises(AiDeployComposeError, match="more memory than a container"):
            parse_compose_profile(compose, "the compose file")

    def test_a_marker_with_an_invalid_healthcheck_url_is_recorded_invalid(self) -> None:
        """The import path itself: the entry's index row carries the named
        refusal, and the operator retries from Configuration → Catalogs."""
        from control_plane.catalog_import import _parse_ai_deploy_profile_marker

        import json

        from tests.control_plane.test_ai_deploy_profiles import marker_document

        marker = marker_document()
        compose = (
            b"services:\n"
            b"  engine:\n"
            b"    image: vllm/vllm-openai:latest\n"
            b"    healthcheck:\n"
            b"      test: ['CMD', 'curl', '--fail', 'ftp://127.0.0.1:8000/v1/health']\n"
        )
        parsed = _parse_ai_deploy_profile_marker(
            "bad-healthcheck",
            "bad-healthcheck/ai-deploy.yaml",
            {
                "bad-healthcheck/ai-deploy.yaml": json.dumps(marker).encode(),
                "bad-healthcheck/compose.yaml": compose,
            },
        )
        assert parsed.valid is False
        assert "not a plain http URL" in (parsed.error or "")


class TestGpuDeviceReservations:
    """A profile requests GPUs in Compose's own spelling, so it runs under plain
    Docker Compose, and that request agrees with ai-deploy.yaml's count. The deploy
    profile checker judges the request (``compose.gpu-count``, ``compose.plan-fields``);
    the import keeps such a profile readable and lists the finding in its report."""

    @staticmethod
    def _compose(devices: str) -> bytes:
        return (
            "services:\n"
            "  engine:\n"
            "    image: vllm/vllm-openai:latest\n"
            "    deploy:\n"
            "      resources:\n"
            "        reservations:\n"
            "          devices:\n"
            f"{devices}"
        ).encode()

    @staticmethod
    async def _judged(compose: bytes, rule_id: str) -> list[str]:
        """The import's verdict, which must keep the profile readable, and the messages
        of the checker's findings of ``rule_id``."""
        import json

        from control_plane.catalog_import import _parse_ai_deploy_profile_marker
        from control_plane.deploy_profile_checks import check_catalog
        from tests.control_plane.test_ai_deploy_profiles import marker_document

        files = {
            "gpus/ai-deploy.yaml": json.dumps(marker_document()).encode(),
            "gpus/compose.yaml": compose,
        }
        parsed = _parse_ai_deploy_profile_marker("gpus", "gpus/ai-deploy.yaml", files)
        assert parsed.valid is True, parsed.error
        (check,) = await check_catalog(files, None)
        return [
            problem.message for problem in check.report.problems if problem.rule_id == rule_id
        ]

    async def test_a_matching_count_is_accepted(self) -> None:
        findings = await self._judged(
            self._compose(
                "            - driver: nvidia\n"
                "              count: 1\n"
                "              capabilities: [gpu]\n"
            ),
            "compose.gpu-count",
        )
        assert findings == []

    async def test_a_count_disagreeing_with_the_marker_is_a_finding_naming_both(self) -> None:
        (finding,) = await self._judged(
            self._compose(
                "            - driver: nvidia\n"
                "              count: 2\n"
                "              capabilities: [gpu]\n"
            ),
            "compose.gpu-count",
        )
        assert "reserves 2 GPU(s)" in finding
        assert "hardware.gpu.count 1" in finding

    async def test_device_ids_in_a_profile_are_a_finding(self) -> None:
        (finding,) = await self._judged(
            self._compose(
                "            - driver: nvidia\n"
                "              device_ids: [GPU-00000000-0000-0000-0000-000000000000]\n"
                "              capabilities: [gpu]\n"
            ),
            "compose.gpu-count",
        )
        assert "the GPUs are chosen at deploy" in finding

    async def test_a_weight_directory_in_a_profile_is_a_finding(self) -> None:
        compose = (
            self._compose(
                "            - driver: nvidia\n"
                "              count: 1\n"
                "              capabilities: [gpu]\n"
            ).decode()
            + "    volumes:\n"
            "      - model:/models/model:ro\n"
            "volumes:\n"
            "  model:\n"
            "    x-ai-deploy:\n"
            "      weights: model\n"
            "      model_weight_directory: huggingface/org--Test-Model\n"
        )
        (finding,) = await self._judged(compose.encode(), "compose.plan-fields")
        assert "names model_weight_directory, which a deploy profile never does" in finding
        assert "drop the field" in finding

    async def test_a_profile_naming_env_file_is_a_finding(self) -> None:
        compose = (
            self._compose(
                "            - driver: nvidia\n"
                "              count: 1\n"
                "              capabilities: [gpu]\n"
            ).decode()
            + "    env_file:\n"
            "      - tokens.env\n"
        )
        (finding,) = await self._judged(compose.encode(), "compose.plan-fields")
        assert "names env_file, which a deploy profile never does" in finding
        assert "drop the field" in finding

    def test_count_and_device_ids_together_are_refused(self) -> None:
        """A device request Compose itself refuses does not parse: the profile is
        unreadable, not judged."""
        from control_plane.ai_deploy_compose import (
            AiDeployComposeError,
            parse_compose_profile,
        )

        compose = self._compose(
            "            - driver: nvidia\n"
            "              count: 1\n"
            "              device_ids: [GPU-00000000-0000-0000-0000-000000000000]\n"
            "              capabilities: [gpu]\n"
        )
        with pytest.raises(AiDeployComposeError, match="Compose refuses both together"):
            parse_compose_profile(compose, "the compose file")

    async def test_a_gpu_profile_without_any_reservation_is_a_finding(self) -> None:
        (finding,) = await self._judged(
            b"services:\n  engine:\n    image: vllm/vllm-openai:latest\n",
            "compose.gpu-count",
        )
        assert "no service reserves a GPU" in finding


async def test_a_fetched_catalog_reaches_the_live_channel_as_json(imported) -> None:
    """A catalog that has fetched carries its fetch times, and the live channel's
    encoder (Socket.IO's json.dumps) knows no datetime: the view is the JSON form,
    so subscribing to Configuration → Catalogs never fails. A catalog whose fetch
    finished once wrote an unexpected error report on every subscription."""
    import json

    sessions, _object_store = imported
    finished_at = datetime(2026, 10, 2, 6, 1, 30, 266197, tzinfo=UTC)
    await add_registry_row(sessions, ACME,
        last_fetch_started_at=finished_at,
        last_fetch_finished_at=finished_at,
        last_fetch_status="ok",
    )
    async with sessions() as database_session:
        (view,) = await catalog_sources.model_catalog_views(database_session)
    encoded = json.loads(json.dumps({"model_catalogs": [view]}))
    assert encoded["model_catalogs"][0]["last_fetch_finished_at"].startswith("2026-10-02T06:01:30")
    assert encoded["model_catalogs"][0]["last_fetch_status"] == "ok"


@pytest.mark.parametrize(
    ("repository_url", "official"),
    [
        ("https://github.com/onprem-ai/deployment-catalog.git", True),
        ("https://github.com/OnPrem-AI/deployment-catalog", True),
        ("https://onprem.ai/catalogs/x.git", True),
        ("https://git.onprem.ai:8080/team/catalog.git", True),
        ("https://github.com/onprem-ai-fork/deployment-catalog.git", False),
        ("https://github.com/acme/onprem-ai.git", False),
        ("https://notonprem.ai/catalog.git", False),
        ("https://onprem.ai.example.invalid/catalog.git", False),
        ("http://github.com/onprem-ai/deployment-catalog.git", False),
        ("https://10.0.4.12/onprem-ai/catalog.git", False),
        (None, False),
    ],
)
def test_a_catalog_is_official_by_its_repository_address_alone(
    repository_url: str | None, official: bool
) -> None:
    assert catalog_sources.is_official_repository(repository_url) is official
