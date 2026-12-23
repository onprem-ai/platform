"""The files of a catalog's repository over the API: list, read, change, duplicate.

Against a real git server standing in for the catalog git server (git http-backend,
the control plane's token required): a change is a real commit pushed to it, a
duplicate copies a real directory, and a change against an old revision is refused.
The import that follows a change is recorded, not run: it is tested on its own.
"""

import hashlib
import base64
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
from tests.control_plane.catalog_test_support import hold_built_deploy_profile, patch_catalog_modules
from tests.control_plane.git_https_server import git_http_server
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account

pytestmark = pytest.mark.asyncio

FILES = "/api/v1/model-catalog/catalogs/files"
DRAFTS = "0199e1a2-0000-7000-8000-0000000d4af7"
OTHER = "0199e1a2-0000-7000-8000-00000000074e"
FOLLOWED = "0199e1a2-0000-7000-8000-0000000f0110"


def _bare(root: Path, model_catalog_id: str) -> Path:
    bare = root / "catalogs" / f"{model_catalog_id}.git"
    subprocess.run(["git", "init", "--quiet", "--bare", "--initial-branch", "main", str(bare)], check=True)
    subprocess.run(["git", "--git-dir", str(bare), "config", "http.receivepack", "true"], check=True)
    return bare


def _log(bare: Path, *arguments: str) -> str:
    return subprocess.run(
        ["git", "--git-dir", str(bare), "log", "-1", *arguments], check=True, capture_output=True, text=True
    ).stdout.strip()


@pytest.fixture
async def files_api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    secret_key_file = tmp_path / "object_storage_secret_key"
    secret_key_file.write_text("___probe___-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_file))
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "files.sqlite")
    root = tmp_path / "walgit"
    with git_http_server(root, catalog_git_token()) as server:
        monkeypatch.setattr(settings, "catalog_git_url", f"http://127.0.0.1:{server.port}")
        bares = {catalog_id: _bare(root, catalog_id) for catalog_id in (DRAFTS, OTHER, FOLLOWED)}
        async with sessions() as database_session:
            for catalog_id, source, subdirectory in (
                (DRAFTS, None, "profiles"),
                (OTHER, None, None),
                (FOLLOWED, "https://10.0.4.12/acme/catalog.git", None),
            ):
                database_session.add(
                    ModelCatalogRow(
                        model_catalog_id=catalog_id,
                        source_location=source,
                        git_ref="main",
                        git_subdirectory=subdirectory,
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
        fastapi_app.state.document_object_store = MemoryDocumentObjectStore()
        imported: list[tuple[str, str | None]] = []

        async def record_fetch(model_catalog_id: str, _store, git_commit: str | None = None) -> bool:
            imported.append((model_catalog_id, git_commit))
            return True

        async def finished(_model_catalog_id: str, _timeout: float) -> bool:
            return True

        patch_catalog_modules(monkeypatch, "start_model_catalog_fetch", record_fetch)
        import control_plane.catalog_files_api as catalog_files_api

        monkeypatch.setattr(catalog_files_api, "start_model_catalog_fetch", record_fetch)
        monkeypatch.setattr(catalog_files_api, "wait_for_model_catalog_import", finished)
        try:
            async with AsyncClient(transport=ASGITransport(app=fastapi_app), base_url="http://test") as client:
                yield client, sessions, bares, imported
        finally:
            fastapi_app.dependency_overrides.clear()
            await engine.dispose()


async def _change(client, model_catalog_id: str, base_revision, writes=(), deletes=(), message="___probe___ change"):
    return await client.post(
        f"{FILES}/commit",
        json={
            "model_catalog_id": model_catalog_id,
            "base_model_catalog_revision_id": base_revision,
            "write_files": [{"path": path, "content": content} for path, content in writes],
            "delete_paths": list(deletes),
            "message": message,
        },
    )


async def test_files_are_created_listed_read_and_deleted_as_commits(files_api) -> None:
    client, _sessions, bares, imported = files_api
    empty = (await client.get(f"{FILES}/list", params={"model_catalog_id": DRAFTS})).json()
    assert (empty["model_catalog_revision_id"], empty["files"], empty["changes_accepted"]) == (None, [], True)

    created = await _change(
        client,
        DRAFTS,
        None,
        writes=[
            ("profiles/rtx6k/my-model/compose.yaml", "services: {}\n"),
            ("profiles/rtx6k/my-model/journal/2026-11-08.md", "# ___probe___ first try\n"),
        ],
    )

    assert created.status_code == 200, created.text
    first = created.json()["model_catalog_revision_id"]
    assert imported == [(DRAFTS, first)]
    # The commit is by the person who asked, with their message.
    assert _log(bares[DRAFTS], "--format=%H %an %s") == f"{first} ___probe___-admin ___probe___ change"
    listing = (await client.get(f"{FILES}/list", params={"model_catalog_id": DRAFTS})).json()
    assert listing["model_catalog_revision_id"] == first
    assert [entry["path"] for entry in listing["files"]] == [
        "profiles/rtx6k/my-model/compose.yaml",
        "profiles/rtx6k/my-model/journal/2026-11-08.md",
    ]
    read = (
        await client.get(f"{FILES}/read", params={"model_catalog_id": DRAFTS, "path": "profiles/rtx6k/my-model/compose.yaml"})
    ).json()
    assert (read["content"], read["model_catalog_revision_id"]) == ("services: {}\n", first)

    deleted = await _change(client, DRAFTS, first, deletes=["profiles/rtx6k/my-model/journal"])
    assert deleted.status_code == 200, deleted.text
    remaining = (await client.get(f"{FILES}/list", params={"model_catalog_id": DRAFTS})).json()["files"]
    assert [entry["path"] for entry in remaining] == ["profiles/rtx6k/my-model/compose.yaml"]


async def test_a_change_against_an_old_revision_is_refused_and_writes_nothing(files_api) -> None:
    client, _sessions, bares, _imported = files_api
    first = (await _change(client, DRAFTS, None, writes=[("a.txt", "one")])).json()["model_catalog_revision_id"]
    await _change(client, DRAFTS, first, writes=[("a.txt", "two")])

    stale = await _change(client, DRAFTS, first, writes=[("a.txt", "three")])

    assert stale.status_code == 409
    assert "moved since the change was made" in stale.json()["detail"]
    assert "Read the files again" in stale.json()["detail"]
    read = (await client.get(f"{FILES}/read", params={"model_catalog_id": DRAFTS, "path": "a.txt"})).json()
    assert read["content"] == "two"


async def test_a_catalog_that_follows_an_upstream_refuses_changes_naming_the_way(files_api) -> None:
    client, *_ = files_api
    refused = await _change(client, FOLLOWED, None, writes=[("a.txt", "one")])
    assert refused.status_code == 422
    assert "duplicate the deploy profile into a catalog without an upstream" in refused.json()["detail"]
    listing = (await client.get(f"{FILES}/list", params={"model_catalog_id": FOLLOWED})).json()
    assert listing["changes_accepted"] is False


@pytest.mark.parametrize("path", ["/etc/passwd", "../outside.txt", ".git/config", "a/../../b"])
async def test_a_path_outside_the_repository_is_refused(files_api, path: str) -> None:
    client, *_ = files_api
    refused = await _change(client, DRAFTS, None, writes=[(path, "___probe___")])
    assert refused.status_code == 422, refused.text


async def test_a_profile_is_duplicated_into_its_own_catalog_and_into_another(files_api) -> None:
    client, sessions, bares, _imported = files_api
    source = (
        await _change(
            client,
            DRAFTS,
            None,
            writes=[
                ("profiles/rtx6k/my-model/ai-deploy.yaml", "api: {}\n"),
                ("profiles/rtx6k/my-model/container-files/chat.jinja", "{{ ___probe___ }}\n"),
            ],
        )
    ).json()["model_catalog_revision_id"]
    # The built state the import would have made for it.
    hold_built_deploy_profile(
        DRAFTS,
        "rtx6k/my-model",
        None,
        marker_path="rtx6k/my-model/ai-deploy.yaml",
        model_catalog_revision_id=source,
    )

    same = await client.post(
        f"{FILES}/duplicate-deploy-profile",
        json={
            "model_catalog_id": DRAFTS,
            "deploy_profile_path": "rtx6k/my-model",
            "target_model_catalog_id": DRAFTS,
            "target_directory": "profiles/rtx6k/my-model-tuned",
            "target_base_model_catalog_revision_id": source,
        },
    )
    assert same.status_code == 200, same.text
    paths = [entry["path"] for entry in (await client.get(f"{FILES}/list", params={"model_catalog_id": DRAFTS})).json()["files"]]
    assert "profiles/rtx6k/my-model-tuned/container-files/chat.jinja" in paths
    assert "profiles/rtx6k/my-model/ai-deploy.yaml" in paths

    other = await client.post(
        f"{FILES}/duplicate-deploy-profile",
        json={
            "model_catalog_id": DRAFTS,
            "deploy_profile_path": "rtx6k/my-model",
            "target_model_catalog_id": OTHER,
            "target_directory": "my-model",
            "target_base_model_catalog_revision_id": None,
        },
    )
    assert other.status_code == 200, other.text
    copied = (await client.get(f"{FILES}/read", params={"model_catalog_id": OTHER, "path": "my-model/ai-deploy.yaml"})).json()
    assert copied["content"] == "api: {}\n"
    assert "Duplicate deploy profile rtx6k/my-model" in _log(bares[OTHER], "--format=%s")

    # A directory that exists already is refused, and so is a catalog with an upstream.
    taken = await client.post(
        f"{FILES}/duplicate-deploy-profile",
        json={
            "model_catalog_id": DRAFTS,
            "deploy_profile_path": "rtx6k/my-model",
            "target_model_catalog_id": OTHER,
            "target_directory": "my-model",
            "target_base_model_catalog_revision_id": other.json()["model_catalog_revision_id"],
        },
    )
    assert taken.status_code == 422
    assert "already holds 'my-model'" in taken.json()["detail"]
    followed = await client.post(
        f"{FILES}/duplicate-deploy-profile",
        json={
            "model_catalog_id": DRAFTS,
            "deploy_profile_path": "rtx6k/my-model",
            "target_model_catalog_id": FOLLOWED,
            "target_directory": "my-model",
            "target_base_model_catalog_revision_id": None,
        },
    )
    assert followed.status_code == 422


async def test_a_copy_outside_the_target_catalogs_subdirectory_is_refused(files_api) -> None:
    client, sessions, _bares, _imported = files_api
    source = (await _change(client, OTHER, None, writes=[("m/ai-deploy.yaml", "api: {}\n")])).json()["model_catalog_revision_id"]
    hold_built_deploy_profile(OTHER, "m", None, marker_path="m/ai-deploy.yaml", model_catalog_revision_id=source)
    refused = await client.post(
        f"{FILES}/duplicate-deploy-profile",
        json={
            "model_catalog_id": OTHER,
            "deploy_profile_path": "m",
            "target_model_catalog_id": DRAFTS,
            "target_directory": "elsewhere/m",
            "target_base_model_catalog_revision_id": None,
        },
    )
    assert refused.status_code == 422
    assert "Put it under profiles/" in refused.json()["detail"]


async def test_every_change_is_audited_with_its_paths(files_api) -> None:
    client, sessions, *_ = files_api
    from control_plane.models import ControlPlaneAuditLogRow

    await _change(client, DRAFTS, None, writes=[("a.txt", "one")])
    async with sessions() as database_session:
        record = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == "model-catalog.commit-files")
            )
        ).one()
    assert record.parameters["written_paths"] == ["a.txt"]
    assert record.outcome == "succeeded"


@pytest.mark.parametrize(
    ("path", "content", "media_type"),
    [
        ("profiles/a/logo.webp", b"RIFF\x04\x00\x00\x00WEBPVP8 \xff\xfe", "image/webp"),
        ("profiles/a/smoke-test/hello.wav", b"RIFF\x04\x00\x00\x00WAVEfmt \xff\xfe", "audio/wav"),
        ("profiles/a/direction.npz", b"\x00\x01\xff\xfe___probe___", None),
    ],
)
async def test_a_binary_file_is_committed_and_read_back_byte_for_byte(
    files_api, path: str, content: bytes, media_type: str | None
) -> None:
    """Issue #100."""
    client, _sessions, bares, _imported = files_api
    encoded = base64.b64encode(content).decode("ascii")
    committed = await client.post(
        f"{FILES}/commit",
        json={
            "model_catalog_id": DRAFTS,
            "base_model_catalog_revision_id": None,
            "write_files": [{"path": path, "content_base64": encoded}],
            "message": "___probe___ binary",
        },
    )
    assert committed.status_code == 200, committed.text
    stored = subprocess.run(
        ["git", "--git-dir", str(bares[DRAFTS]), "cat-file", "blob", f"main:{path}"],
        check=True,
        capture_output=True,
    ).stdout
    assert stored == content

    read = await client.get(f"{FILES}/read", params={"model_catalog_id": DRAFTS, "path": path})
    assert read.status_code == 200, read.text
    answer = read.json()
    assert answer["content"] is None
    assert answer["content_base64"] == encoded
    assert (answer["size_bytes"], answer["media_type"]) == (len(content), media_type)
    assert answer["sha256"] == hashlib.sha256(content).hexdigest()


@pytest.mark.parametrize(
    ("write", "reason"),
    [
        ({"path": "a.bin"}, "once: a text file in content"),
        ({"path": "a.bin", "content": "x", "content_base64": "eA=="}, "once: a text file in content"),
        ({"path": "a.bin", "content_base64": "not base64"}, "content_base64 of 'a.bin' is not base64"),
        (
            {"path": "a.bin", "content_base64": base64.b64encode(b"\xff" * ((1 << 20) + 1)).decode()},
            "more than 1048576 bytes",
        ),
    ],
)
async def test_a_file_without_exactly_one_usable_content_is_refused(files_api, write, reason) -> None:
    client, _sessions, _bares, imported = files_api
    refused = await client.post(
        f"{FILES}/commit",
        json={
            "model_catalog_id": DRAFTS,
            "base_model_catalog_revision_id": None,
            "write_files": [write],
            "message": "___probe___",
        },
    )
    assert refused.status_code == 422
    assert reason in refused.text
    assert imported == []


@pytest.mark.parametrize("source", ["no catalog", "a removed catalog", "a registered catalog"])
async def test_the_profile_a_service_runs_is_saved_byte_for_byte_and_linked(
    files_api, monkeypatch: pytest.MonkeyPatch, source: str
) -> None:
    """Issue #83: a profile sent with its deploy gets a home, and the service names it."""
    client, sessions, bares, _imported = files_api
    from control_plane import catalog_files_api
    from control_plane.deployed_profile_snapshots import store_deployed_profile_snapshot
    from control_plane.main import fastapi_app
    from control_plane.models import DesiredInferenceServiceRow

    source_catalog_id = {"no catalog": None, "a removed catalog": "___probe___-removed"}.get(source, OTHER)
    from_a_catalog = source == "a registered catalog"
    files = {"ai-deploy.yaml": b"display: {}\n", "compose.yaml": b"services: {}\n", "logo.png": b"\x89PNG\xff"}
    digest = await store_deployed_profile_snapshot(fastapi_app.state.document_object_store, files)
    async with sessions() as session:
        session.add(
            DesiredInferenceServiceRow(
                inference_service_id="___probe___-service",
                model_catalog_id=source_catalog_id,
                deploy_profile_path="sent/model",
                deployed_profile_snapshot_digest=digest,
                deploy_profile_digest=digest,
                requested_at=datetime.now(UTC),
                deploy_request_id=uuid.uuid4(),
            )
        )
        await session.commit()

    class Listed:
        deploy_profile_digest = digest

    async def deploy_profiles_of(*_arguments, **_options):
        return {(DRAFTS, "profiles/saved"): Listed()}

    monkeypatch.setattr(catalog_files_api.model_catalog_built_states, "deploy_profiles_of", deploy_profiles_of)
    body = {
        "inference_service_id": "___probe___-service",
        "target_model_catalog_id": DRAFTS,
        "target_directory": "profiles/saved",
        "target_base_model_catalog_revision_id": None,
    }
    saved = await client.post(f"{FILES}/save-running-deploy-profile", json=body)
    assert saved.status_code == 200, saved.text
    revision = saved.json()["model_catalog_revision_id"]
    assert saved.json()["inference_service_linked"] is not from_a_catalog
    for path, content in files.items():
        stored = subprocess.run(
            ["git", "--git-dir", str(bares[DRAFTS]), "cat-file", "blob", f"main:profiles/saved/{path}"],
            check=True,
            capture_output=True,
        ).stdout
        assert stored == content
    async with sessions() as session:
        service = await session.get(DesiredInferenceServiceRow, "___probe___-service")
        named = (service.model_catalog_id, service.deploy_profile_path, service.model_catalog_revision_id)
    assert named == ((OTHER, "sent/model", None) if from_a_catalog else (DRAFTS, "profiles/saved", revision))

    again = await client.post(
        f"{FILES}/save-running-deploy-profile", json={**body, "target_base_model_catalog_revision_id": revision}
    )
    assert again.status_code == 422 and "already holds" in again.json()["detail"]
    outside = await client.post(
        f"{FILES}/save-running-deploy-profile", json={**body, "target_directory": "elsewhere/saved"}
    )
    assert outside.status_code == 422 and "outside the target catalog" in outside.json()["detail"]
    absent = await client.post(f"{FILES}/save-running-deploy-profile", json={**body, "inference_service_id": "no"})
    assert absent.status_code == 404
