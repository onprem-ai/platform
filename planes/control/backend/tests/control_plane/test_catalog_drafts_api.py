"""Drafts of a catalog over the API, against a real git server standing in for the
catalog git server: a draft is a branch, changed with the file routes under its own id,
published by a fast-forward, discarded with its branch."""

import subprocess
import uuid
from datetime import UTC, datetime
from pathlib import Path

import pytest
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select

from control_plane.auth import require_user
from control_plane.catalog_git import catalog_git_token
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.models import ModelCatalogRow
from control_plane.permissions import Role
from tests.control_plane.accounts import account
from tests.control_plane.catalog_test_support import patch_catalog_modules
from tests.control_plane.git_https_server import git_http_server
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

pytestmark = pytest.mark.asyncio

FILES = "/api/v1/model-catalog/catalogs/files"
DRAFTS = "/api/v1/model-catalog/catalogs/drafts"
CATALOG = "0199e1a2-0000-7000-8000-0000000c47a1"
FOLLOWED = "0199e1a2-0000-7000-8000-0000000f0110"


def _heads(bare: Path) -> dict[str, str]:
    listing = subprocess.run(
        ["git", "--git-dir", str(bare), "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/"],
        check=True,
        capture_output=True,
        text=True,
    ).stdout
    return dict(line.split(" ", 1) for line in listing.splitlines())


@pytest.fixture
async def drafts_api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    secret_key_file = tmp_path / "object_storage_secret_key"
    secret_key_file.write_text("___probe___-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_file))
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "drafts.sqlite")
    root = tmp_path / "walgit"
    with git_http_server(root, catalog_git_token()) as server:
        monkeypatch.setattr(settings, "catalog_git_url", f"http://127.0.0.1:{server.port}")
        bare = root / "catalogs" / f"{CATALOG}.git"
        subprocess.run(["git", "init", "--quiet", "--bare", "--initial-branch", "main", str(bare)], check=True)
        subprocess.run(["git", "--git-dir", str(bare), "config", "http.receivepack", "true"], check=True)
        async with sessions() as database_session:
            for catalog_id, source in ((CATALOG, None), (FOLLOWED, "https://10.0.4.12/acme/catalog.git")):
                database_session.add(
                    ModelCatalogRow(
                        model_catalog_id=catalog_id,
                        name=None,
                        source_location=source,
                        git_ref="main",
                        git_subdirectory=None,
                        retained_revisions=3,
                        enabled=True,
                        created_at=datetime.now(UTC),
                    )
                )
            await database_session.commit()

        async def override_get_session():
            async with sessions() as database_session:
                yield database_session

        from control_plane.main import fastapi_app

        fastapi_app.dependency_overrides[require_user] = lambda: account(
            "___probe___-admin", Role.ADMINISTRATOR, user_id=uuid.uuid4()
        )
        fastapi_app.dependency_overrides[get_session] = override_get_session
        object_store = MemoryDocumentObjectStore()
        fastapi_app.state.document_object_store = object_store
        imported: list[str] = []

        async def record_fetch(model_catalog_id: str, _store, _git_commit: str | None = None) -> bool:
            imported.append(model_catalog_id)
            return True

        async def finished(_model_catalog_id: str, _timeout: float) -> bool:
            return True

        patch_catalog_modules(monkeypatch, "start_model_catalog_fetch", record_fetch)
        import control_plane.catalog_drafts_api as catalog_drafts_api
        import control_plane.catalog_files_api as catalog_files_api

        for module in (catalog_drafts_api, catalog_files_api):
            monkeypatch.setattr(module, "start_model_catalog_fetch", record_fetch)
            monkeypatch.setattr(module, "wait_for_model_catalog_import", finished)
        try:
            async with AsyncClient(transport=ASGITransport(app=fastapi_app), base_url="http://test") as client:
                first = await client.post(
                    f"{FILES}/commit",
                    json={
                        "model_catalog_id": CATALOG,
                        "base_model_catalog_revision_id": None,
                        "write_files": [{"path": "m/compose.yaml", "content": "services: {}\n"}],
                        "message": "___probe___ first",
                    },
                )
                assert first.status_code == 200, first.text
                yield client, sessions, bare, imported, object_store
        finally:
            fastapi_app.dependency_overrides.clear()
            await engine.dispose()


async def _draft(client, name: str = "tune-batch") -> str:
    created = await client.post(f"{DRAFTS}/create", json={"model_catalog_id": CATALOG, "draft_name": name})
    assert created.status_code == 200, created.text
    view = created.json()["model_catalog"]
    assert view["draft_of_model_catalog_id"] == CATALOG
    assert view["git_ref"] == f"drafts/{name}"
    return view["model_catalog_id"]


async def _commit(client, model_catalog_id: str, path: str, content: str) -> str:
    listing = (await client.get(f"{FILES}/list", params={"model_catalog_id": model_catalog_id})).json()
    committed = await client.post(
        f"{FILES}/commit",
        json={
            "model_catalog_id": model_catalog_id,
            "base_model_catalog_revision_id": listing["model_catalog_revision_id"],
            "write_files": [{"path": path, "content": content}],
            "message": f"___probe___ {path}",
        },
    )
    assert committed.status_code == 200, committed.text
    return committed.json()["model_catalog_revision_id"]


async def test_a_draft_is_changed_apart_and_published_by_a_fast_forward(drafts_api) -> None:
    client, sessions, bare, imported, _store = drafts_api
    published_before = _heads(bare)["refs/heads/main"]
    draft_id = await _draft(client)

    draft_head = await _commit(client, draft_id, "m/compose.yaml", "services: {tuned: {}}\n")

    # The catalog's own branch is untouched while the draft changes.
    assert _heads(bare)["refs/heads/main"] == published_before
    catalog_file = (await client.get(f"{FILES}/read", params={"model_catalog_id": CATALOG, "path": "m/compose.yaml"})).json()
    assert catalog_file["content"] == "services: {}\n"
    listed = (await client.get("/api/v1/model-catalog/catalogs/list")).json()["model_catalogs"]
    ids = [view["model_catalog_id"] for view in listed]
    assert ids.index(draft_id) == ids.index(CATALOG) + 1

    published = await client.post(f"{DRAFTS}/publish", json={"draft_model_catalog_id": draft_id})

    assert published.status_code == 200, published.text
    assert _heads(bare) == {"refs/heads/main": draft_head}
    assert imported[-1] == CATALOG
    async with sessions() as database_session:
        assert await database_session.get(ModelCatalogRow, draft_id) is None


async def test_publishing_a_draft_behind_its_catalog_is_refused(drafts_api) -> None:
    client, _sessions, bare, _imported, _store = drafts_api
    draft_id = await _draft(client)
    await _commit(client, draft_id, "m/draft.md", "draft\n")
    moved = await _commit(client, CATALOG, "m/elsewhere.md", "catalog\n")

    refused = await client.post(f"{DRAFTS}/publish", json={"draft_model_catalog_id": draft_id})

    assert refused.status_code == 409
    assert "moved since the draft started" in refused.json()["detail"]
    assert _heads(bare)["refs/heads/main"] == moved


async def test_discarding_a_draft_removes_its_branch_and_registration(drafts_api) -> None:
    client, sessions, bare, _imported, _store = drafts_api
    draft_id = await _draft(client, "throwaway")
    assert "refs/heads/drafts/throwaway" in _heads(bare)

    discarded = await client.post(f"{DRAFTS}/discard", json={"draft_model_catalog_id": draft_id})

    assert discarded.status_code == 200, discarded.text
    assert "refs/heads/drafts/throwaway" not in _heads(bare)
    async with sessions() as database_session:
        assert await database_session.get(ModelCatalogRow, draft_id) is None


async def test_drafts_are_refused_for_a_followed_catalog_a_draft_and_a_taken_name(drafts_api) -> None:
    client, *_ = drafts_api
    followed = await client.post(f"{DRAFTS}/create", json={"model_catalog_id": FOLLOWED, "draft_name": "x"})
    assert followed.status_code == 422
    assert "follows an upstream repository" in followed.json()["detail"]
    draft_id = await _draft(client, "one")
    of_draft = await client.post(f"{DRAFTS}/create", json={"model_catalog_id": draft_id, "draft_name": "x"})
    assert of_draft.status_code == 422
    taken = await client.post(f"{DRAFTS}/create", json={"model_catalog_id": CATALOG, "draft_name": "one"})
    assert taken.status_code == 409
    bad = await client.post(f"{DRAFTS}/create", json={"model_catalog_id": CATALOG, "draft_name": "Not_OK"})
    assert bad.status_code == 422
    # A draft's source is its catalog's branch; it cannot be pointed elsewhere.
    moved = await client.post(
        "/api/v1/model-catalog/catalogs/update", json={"model_catalog_id": draft_id, "git_ref": "main"}
    )
    assert moved.status_code == 422


async def test_removing_a_catalog_removes_its_drafts(drafts_api) -> None:
    client, sessions, *_ = drafts_api
    draft_id = await _draft(client)

    removed = await client.post("/api/v1/model-catalog/catalogs/remove", json={"model_catalog_id": CATALOG})

    assert removed.status_code == 200, removed.text
    async with sessions() as database_session:
        remaining = (await database_session.scalars(select(ModelCatalogRow.model_catalog_id))).all()
    assert draft_id not in remaining and CATALOG not in remaining
