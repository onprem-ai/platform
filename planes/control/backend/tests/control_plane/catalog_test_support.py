"""The import step every catalog-consuming API test runs.

A test writes deploy profile files into a directory, then imports the directory as
one commit of a catalog's git repository: the same import the control plane runs,
against the same memory object store and SQLite sessions the test's application is
wired to. The git fetch is answered from the directory, so no test reaches a network.
"""

import hashlib
from datetime import UTC, datetime
from pathlib import Path

from sqlalchemy.ext.asyncio import async_sessionmaker, AsyncSession

from control_plane import catalog_import
from control_plane.catalog_import import import_model_catalog_content
from control_plane.model_weight_providers import (
    OnpremAiModelWeightSource,
    model_weights_cache_key_for,
)
from control_plane.document_object_store import (
    MemoryDocumentObjectStore,
    DocumentObjectStore,
)
from control_plane.models import ModelCatalogRow

#: The catalog the tests deploy from: an id in the form the control plane generates.
TEST_MODEL_CATALOG_ID = "0199e1a2-0000-7000-8000-00000000c0de"
#: The repository the test catalog says it follows; nothing is fetched from it.
TEST_REPOSITORY_URL = "https://192.0.2.10/___probe___/catalog.git"
#: Deploy profiles checked in as test fixtures only: a snapshot the sweeps and the
#: named-profile tests read. Production never reads them; the profiles operators deploy
#: are authored in https://github.com/onprem-ai/deployment-catalog.
DEPLOY_PROFILE_FIXTURES = Path(__file__).resolve().parents[1] / "fixtures" / "deploy-profiles"


class CatalogDirectoryForTests:
    """Where a test writes its catalog's files: ``import_default_model_catalog`` reads
    them as the next commit. A fixture points it at its own temporary directory."""

    path: Path | None = None


def catalog_directory_for_tests() -> Path:
    if CatalogDirectoryForTests.path is None:
        raise RuntimeError(
            "No test catalog directory is set: the fixture sets "
            "catalog_test_support.CatalogDirectoryForTests.path before importing"
        )
    return CatalogDirectoryForTests.path


def directory_files(root: Path) -> dict[str, bytes]:
    """Every file under ``root``, path -> bytes, as one commit holds them."""
    return {
        path.relative_to(root).as_posix(): path.read_bytes()
        for path in sorted(root.rglob("*"))
        if path.is_file()
    }


def commit_of(files: dict[str, bytes]) -> str:
    """A 40-hex commit id that changes with the content, as a real commit does."""
    digest = hashlib.sha1(usedforsecurity=False)
    for path in sorted(files):
        digest.update(path.encode() + b"\0" + files[path])
    return digest.hexdigest()


async def add_test_catalog(
    sessions: async_sessionmaker[AsyncSession], model_catalog_id: str = TEST_MODEL_CATALOG_ID
) -> None:
    """Register the test catalog, unless it is registered."""
    async with sessions() as database_session:
        if await database_session.get(ModelCatalogRow, model_catalog_id) is None:
            database_session.add(
                ModelCatalogRow(
                    model_catalog_id=model_catalog_id,
                    source_location=TEST_REPOSITORY_URL,
                    git_ref="main",
                    retained_revisions=3,
                    enabled=True,
                    created_at=datetime.now(UTC),
                )
            )
            await database_session.commit()


async def import_test_catalog(
    sessions: async_sessionmaker[AsyncSession],
    object_store: DocumentObjectStore,
    root: Path,
    model_catalog_id: str = TEST_MODEL_CATALOG_ID,
) -> None:
    """Import the files under ``root`` as the test catalog's next commit.

    Idempotent per content, so a test that writes another deploy profile file calls
    this again and only the new commit is indexed."""
    files = directory_files(root)
    await add_test_catalog(sessions, model_catalog_id)

    async def files_of_the_directory(_registry_row: ModelCatalogRow, _commit: str) -> dict[str, bytes]:
        return files

    original = catalog_import._files_from_git
    catalog_import._files_from_git = files_of_the_directory  # type: ignore[assignment]
    try:
        async with sessions() as database_session:
            await import_model_catalog_content(
                database_session, object_store, model_catalog_id, git_commit=commit_of(files)
            )
    finally:
        catalog_import._files_from_git = original  # type: ignore[assignment]


async def import_default_model_catalog(
    sessions: async_sessionmaker[AsyncSession], object_store: DocumentObjectStore
) -> None:
    """Import the test catalog directory (``CatalogDirectoryForTests.path``) as the test
    catalog's next commit."""
    await import_test_catalog(sessions, object_store, catalog_directory_for_tests())


__all__ = [
    "MemoryDocumentObjectStore",
    "TEST_MODEL_CATALOG_ID",
    "CatalogDirectoryForTests",
    "import_default_model_catalog",
    "import_test_catalog",
    "catalog_directory_for_tests",
]


#: One valid ai-deploy marker for a test profile, with the routing model id
#: and the weights source parameterizable.
AI_DEPLOY_MARKER_TEMPLATE = """
$schema: https://schemas.onprem.ai/ai-deploy-profiles/v1/ai-deploy.schema.json
display:
  name: Test Model
  subtitle: Test subtitle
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
      files: [config.json, model.safetensors]
"""

#: One valid compose file, with the image parameterizable.
AI_DEPLOY_COMPOSE_TEMPLATE = """
services:
  inference:
    image: "{image}"
    command: ["vllm", "serve", "/models/model", "--port", "8080", "--gpu-memory-utilization", "0.08"]
    environment:
      VLLM_ENGINE_READY_TIMEOUT_S: "1200"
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

#: The pinned test image every fixture uses.
PINNED_TEST_IMAGE = "vllm/vllm-openai:v0.19.1-cu130@sha256:" + "2c" * 32


#: The files the test profile's weights entry lists.
TEST_PROFILE_WEIGHT_FILES = ["config.json", "model.safetensors"]


def profile_model_weights_cache_key(routing_model_id: str = "model-a") -> str:
    """The model weights cache key of the test profile's weights for ``routing_model_id``."""
    return model_weights_cache_key_for(
        OnpremAiModelWeightSource(
            repository=f"org--{routing_model_id}--model", files=TEST_PROFILE_WEIGHT_FILES
        )
    )


def test_profile_marker(routing_model_id: str = "model-a") -> str:
    """One valid ai-deploy marker for a test profile."""
    return AI_DEPLOY_MARKER_TEMPLATE.format(routing_model_id=routing_model_id)


def test_profile_compose(image: str = PINNED_TEST_IMAGE) -> str:
    """One valid compose file for a test profile."""
    return AI_DEPLOY_COMPOSE_TEMPLATE.format(image=image)


#: The modules of the model catalog: routes, import, update checks. A name several of
#: them use (the session factory, a function one calls of another) is patched in each.
CATALOG_MODULES = (
    "control_plane.catalog_sources",
    "control_plane.catalog_import",
    "control_plane.catalog_update_checks",
)


def patch_catalog_modules(monkeypatch, name: str, value) -> None:
    """Replace ``name`` in every catalog module that has it, for one test."""
    import importlib

    patched = False
    for module_name in CATALOG_MODULES:
        module = importlib.import_module(module_name)
        if hasattr(module, name):
            monkeypatch.setattr(module, name, value)
            patched = True
    if not patched:
        raise AttributeError(f"no catalog module has {name!r}")


def built_deploy_profile(model_catalog_id: str, deploy_profile_path: str):
    """The profile as this instance's held built state lists it (after an import, which
    builds and waits); None when the held state does not list it."""
    from control_plane.model_catalog_built_state import model_catalog_built_states

    built = model_catalog_built_states.held(model_catalog_id)
    return built.deploy_profile(deploy_profile_path) if built is not None else None


def built_deploy_profile_paths(model_catalog_id: str) -> list[str]:
    """Every profile path the held built state lists, sorted."""
    from control_plane.model_catalog_built_state import model_catalog_built_states

    built = model_catalog_built_states.held(model_catalog_id)
    assert built is not None, f"model catalog {model_catalog_id} has no built state on this instance"
    return sorted(profile.deploy_profile_path for profile in built.deploy_profiles)


def invalid_built_deploy_profiles(model_catalog_id: str) -> list:
    """The profiles the held built state lists as not readable."""
    from control_plane.model_catalog_built_state import model_catalog_built_states

    built = model_catalog_built_states.held(model_catalog_id)
    assert built is not None, f"model catalog {model_catalog_id} has no built state on this instance"
    return [profile for profile in built.deploy_profiles if not profile.valid]


def change_built_deploy_profile(model_catalog_id: str, deploy_profile_path: str, **changes) -> None:
    """Replace fields of one profile in the held built state (its key unchanged, so no
    reader rebuilds it): how a test makes the catalog say something else now."""
    from control_plane.model_catalog_built_state import model_catalog_built_states

    built = model_catalog_built_states.held(model_catalog_id)
    assert built is not None, f"model catalog {model_catalog_id} has no built state on this instance"
    assert built.deploy_profile(deploy_profile_path) is not None, deploy_profile_path
    model_catalog_built_states._held[model_catalog_id] = built.model_copy(
        update={
            "deploy_profiles": [
                profile.model_copy(update=changes) if profile.deploy_profile_path == deploy_profile_path else profile
                for profile in built.deploy_profiles
            ]
        }
    )


def remove_built_deploy_profiles(model_catalog_id: str, *deploy_profile_paths: str) -> None:
    """Drop profiles from the held built state (all of them when no path is named): the
    catalog no longer lists them."""
    from control_plane.model_catalog_built_state import model_catalog_built_states

    built = model_catalog_built_states.held(model_catalog_id)
    assert built is not None, f"model catalog {model_catalog_id} has no built state on this instance"
    model_catalog_built_states._held[model_catalog_id] = built.model_copy(
        update={
            "deploy_profiles": [
                profile
                for profile in built.deploy_profiles
                if deploy_profile_paths and profile.deploy_profile_path not in deploy_profile_paths
            ]
        }
    )


def hold_built_deploy_profile(
    model_catalog_id: str,
    deploy_profile_path: str,
    summary: dict | None,
    *,
    valid: bool = True,
    marker_path: str | None = None,
    model_catalog_revision_id: str | None = None,
) -> None:
    """Put one profile into this instance's held built state of a catalog, creating the
    state when there is none: for a test whose catalog was never imported."""
    from datetime import UTC, datetime

    from control_plane.model_catalog_built_state import (
        BuiltDeployProfile,
        BuiltModelCatalog,
        ModelCatalogBuildKey,
        model_catalog_built_states,
    )

    held = model_catalog_built_states.held(model_catalog_id)
    if held is None:
        held = BuiltModelCatalog(
            key=ModelCatalogBuildKey(
                model_catalog_id=model_catalog_id,
                model_catalog_revision_id=model_catalog_revision_id or "tree-" + "0" * 64,
                code_version="0" * 16,
                hardware_catalog_digest="0" * 16,
            ),
            built_at=datetime.now(UTC),
            deploy_profiles=[],
        )
    profile = BuiltDeployProfile(
        model_catalog_id=model_catalog_id,
        model_catalog_revision_id=model_catalog_revision_id or held.key.model_catalog_revision_id,
        deploy_profile_path=deploy_profile_path,
        marker_path=marker_path or f"{deploy_profile_path}/ai-deploy.yaml",
        deploy_profile_digest="tree-" + "0" * 64,
        valid=valid,
        error=None if valid else "___probe___ refused",
        listing_entry=summary,
    )
    model_catalog_built_states._held[model_catalog_id] = held.model_copy(
        update={"deploy_profiles": [*held.deploy_profiles, profile]}
    )
