"""Catalog content is stored per revision, and a revision is kept while a record reads it.

A record that names a catalog revision (an inference service deployed from it, a model
weight or model image request made from it) must be able to read that revision's files
after any number of later imports: a replica added to a running service runs exactly
what the others run. These tests pin that guarantee and the pruning around it
(``docs/architecture/catalogs.md``, "Storage: one prefix per revision").
"""

import uuid
from datetime import UTC, datetime
from pathlib import Path

import pytest
from sqlalchemy import select

from control_plane.catalog import load_ai_deploy_profile
from control_plane import catalog_import
from control_plane.catalog_import import import_model_catalog_content
from control_plane.document_object_store import (
    MemoryDocumentObjectStore,
    model_catalog_object_key,
    model_catalog_prefix,
    model_catalog_revision_prefix,
)
from control_plane.models import ModelCatalogRevisionRow, ModelCatalogRow
from tests.control_plane.model_weight_test_support import (
    add_desired_inference_service,
    inference_node_row,
)
from tests.control_plane.catalog_test_support import commit_of
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_model_catalog_sources import (
    AI_DEPLOY_COMPOSE_TEMPLATE,
    profile_file,
)

PROFILE_ID = "rtx6k/model-a"
MARKER_PATH = "rtx6k/model-a/ai-deploy.yaml"


@pytest.fixture
async def catalog(tmp_path: Path):
    engine, sessions = await create_sqlite_sessions(tmp_path / "revisions.sqlite")
    object_store = MemoryDocumentObjectStore()
    async with sessions() as database_session:
        database_session.add(
            ModelCatalogRow(
                model_catalog_id="acme",
                source_location="https://192.0.2.10/___probe___/catalog.git",
                git_ref="main",
                retained_revisions=1,
                enabled=True,
                created_at=datetime.now(UTC),
            )
        )
        await database_session.commit()
    try:
        yield sessions, object_store
    finally:
        await engine.dispose()


#: The content the next push carries: exactly one profile, named by the last ``sync``.
_PUSHED: dict[int, dict[str, bytes]] = {}


def sync(object_store: MemoryDocumentObjectStore, routing_model_id: str) -> None:
    """The next push's content: exactly one profile, with this name."""
    _PUSHED[id(object_store)] = {
        MARKER_PATH: profile_file(routing_model_id).encode(),
        "rtx6k/model-a/compose.yaml": AI_DEPLOY_COMPOSE_TEMPLATE.encode(),
    }


async def import_now(sessions, object_store) -> str:
    """Import the synced content as the repository's next commit."""
    files = dict(_PUSHED[id(object_store)])

    async def the_synced_content(_registry_row, _commit: str) -> dict[str, bytes]:
        return files

    original = catalog_import._files_from_git
    catalog_import._files_from_git = the_synced_content  # type: ignore[assignment]
    try:
        async with sessions() as database_session:
            result = await import_model_catalog_content(
                database_session, object_store, "acme", git_commit=commit_of(files)
            )
    finally:
        catalog_import._files_from_git = original  # type: ignore[assignment]
    return result.model_catalog_revision_id


def stored_revision_ids(object_store: MemoryDocumentObjectStore) -> set[str]:
    revisions = f"{model_catalog_prefix('acme')}revisions/"
    return {
        key[len(revisions) :].split("/", 1)[0]
        for key in object_store._objects
        if key.startswith(revisions)
    }


async def test_an_import_writes_the_revision_and_its_checksums_under_its_own_prefix(
    catalog,
) -> None:
    sessions, object_store = catalog
    sync(object_store, "model-a")
    revision_id = await import_now(sessions, object_store)
    assert object_store._objects[
        model_catalog_object_key("acme", revision_id, MARKER_PATH)
    ] == profile_file("model-a").encode()
    sums = object_store._objects[model_catalog_object_key("acme", revision_id, "SHA256SUMS")]
    assert f"  {MARKER_PATH}\n".encode() in sums


async def test_a_deployed_service_holds_back_no_revision(catalog) -> None:
    """A service runs from its deployed profile snapshot, so the revision it was
    deployed from is pruned like any other; a pinned read still finds a kept one."""
    sessions, object_store = catalog
    sync(object_store, "model-a")
    deployed_revision_id = await import_now(sessions, object_store)
    async with sessions() as database_session:
        node = inference_node_row(uuid.uuid4())
        database_session.add(node)
        await database_session.flush()
        service, _ = await add_desired_inference_service(
            database_session,
            node.inference_node_id,
            model_catalog_id="acme",
            deploy_profile_path=PROFILE_ID,
        )
        service.model_catalog_revision_id = deployed_revision_id
        await database_session.commit()

    # Two more revisions with retained_revisions=1.
    sync(object_store, "model-b")
    await import_now(sessions, object_store)
    sync(object_store, "model-c")
    current_revision_id = await import_now(sessions, object_store)

    assert stored_revision_ids(object_store) == {current_revision_id}
    async with sessions() as database_session:
        current = await load_ai_deploy_profile(database_session, object_store, "acme", PROFILE_ID)
    assert current.document.api.routing_model_id == "model-c"


async def test_an_unreferenced_old_revision_is_pruned_with_its_files(catalog) -> None:
    sessions, object_store = catalog
    sync(object_store, "model-a")
    first = await import_now(sessions, object_store)
    sync(object_store, "model-b")
    second = await import_now(sessions, object_store)
    assert stored_revision_ids(object_store) == {second}
    async with sessions() as database_session:
        revision_ids = set(
            (
                await database_session.scalars(
                    select(ModelCatalogRevisionRow.model_catalog_revision_id).where(
                        ModelCatalogRevisionRow.model_catalog_id == "acme"
                    )
                )
            ).all()
        )
    assert revision_ids == {second}
    assert first not in stored_revision_ids(object_store)


async def test_files_a_crashed_import_left_without_a_row_are_pruned(catalog) -> None:
    sessions, object_store = catalog
    orphan = model_catalog_revision_prefix("acme", "0" * 40)
    object_store._objects[f"{orphan}{MARKER_PATH}"] = b"left by an interrupted import"
    sync(object_store, "model-a")
    revision_id = await import_now(sessions, object_store)
    assert stored_revision_ids(object_store) == {revision_id}


async def test_returning_to_a_pruned_revision_writes_its_files_again(catalog) -> None:
    sessions, object_store = catalog
    sync(object_store, "model-a")
    first = await import_now(sessions, object_store)
    sync(object_store, "model-b")
    await import_now(sessions, object_store)
    assert first not in stored_revision_ids(object_store)
    sync(object_store, "model-a")
    again = await import_now(sessions, object_store)
    assert again == first
    async with sessions() as database_session:
        loaded = await load_ai_deploy_profile(
            database_session, object_store, "acme", PROFILE_ID
        )
    assert loaded.document.api.routing_model_id == "model-a"
