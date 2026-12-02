"""A git model catalog end to end: registered, imported, checked for updates, updated.

The upstream is a real git server over HTTPS (``git_https_server``) and the catalog git
server a real git server over http (``fake_catalog_git_server``), whose follow a test
runs (``catalog_git.follow``): the import reads the catalog's own repository and records
the commit as the revision; a check reads its branch and records the commit as available
without importing; fetch-updates applies it. Neither ever reaches the upstream.
"""

from datetime import UTC, datetime, timedelta
from pathlib import Path
from types import SimpleNamespace

import pytest

from control_plane.catalog import load_ai_deploy_profile
from control_plane import catalog_import
from control_plane import catalog_sources
from control_plane.catalog_import import (
    ModelCatalogError,
    import_model_catalog_content,
)
from control_plane.catalog_update_checks import (
    check_every_model_catalog_for_updates,
    check_model_catalog_for_updates,
)
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.config import settings
from control_plane.models import ModelCatalogRow
from tests.control_plane.catalog_test_support import patch_catalog_modules
from tests.control_plane.git_https_server import fake_catalog_git_server, git_https_server, trust_certificate
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_model_catalog_sources import (
    AI_DEPLOY_COMPOSE_TEMPLATE,
    profile_file,
)

pytestmark = pytest.mark.asyncio


def catalog_files(routing_model_id: str) -> dict[str, bytes]:
    return {
        "rtx6k/model-a/ai-deploy.yaml": profile_file(routing_model_id).encode(),
        "rtx6k/model-a/compose.yaml": AI_DEPLOY_COMPOSE_TEMPLATE.encode(),
    }


class FollowedServer:
    """The upstream server, whose every commit the catalog git server copies at once:
    what walgit's follow does each interval."""

    def __init__(self, server, catalog_git, model_catalog_ids: list[str]) -> None:
        self._server = server
        self._catalog_git = catalog_git
        self.model_catalog_ids = model_catalog_ids

    def __getattr__(self, name):
        return getattr(self._server, name)

    def _copy(self, name: str) -> None:
        for model_catalog_id in self.model_catalog_ids:
            self._catalog_git.follow(model_catalog_id, self._server.root / f"{name}.git")

    def create_repository(self, name: str, files, branch: str = "main") -> str:
        commit = self._server.create_repository(name, files, branch)
        self._copy(name)
        return commit

    def commit(self, name: str, files, branch: str = "main", **kwargs) -> str:
        commit = self._server.commit(name, files, branch, **kwargs)
        self._copy(name)
        return commit


@pytest.fixture
async def git_catalog(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    with git_https_server(tmp_path / "served") as upstream, fake_catalog_git_server(tmp_path / "catalog-git", monkeypatch) as catalog_git:
        trust_certificate(monkeypatch, tmp_path / "trusted", upstream.certificate_path)
        server = FollowedServer(upstream, catalog_git, ["acme", "off"])
        first_commit = server.create_repository("catalog", catalog_files("model-a"))
        engine, sessions = await create_sqlite_sessions(tmp_path / "git.sqlite")
        async with sessions() as database_session:
            database_session.add(
                ModelCatalogRow(
                    model_catalog_id="acme",
                    source_location=server.url("catalog"),
                    git_ref="main",
                    retained_revisions=3,
                    enabled=True,
                    created_at=datetime.now(UTC),
                )
            )
            await database_session.commit()
        try:
            yield server, sessions, MemoryDocumentObjectStore(), first_commit
        finally:
            await engine.dispose()


async def registry_row(sessions) -> ModelCatalogRow:
    async with sessions() as database_session:
        return await database_session.get(ModelCatalogRow, "acme")


async def test_an_import_records_the_commit_its_ref_names_as_the_revision(git_catalog) -> None:
    _, sessions, object_store, first_commit = git_catalog
    async with sessions() as database_session:
        result = await import_model_catalog_content(database_session, object_store, "acme")
        loaded = await load_ai_deploy_profile(
            database_session, object_store, "acme", "rtx6k/model-a"
        )
    assert result.model_catalog_revision_id == first_commit
    assert result.deploy_profile_count == 1
    assert loaded.document.api.routing_model_id == "model-a"
    row = await registry_row(sessions)
    assert row.current_model_catalog_revision_id == first_commit
    assert row.available_model_catalog_revision_id == first_commit


async def test_a_check_finds_the_new_commit_without_importing_it_and_fetch_applies_it(
    git_catalog,
) -> None:
    server, sessions, object_store, first_commit = git_catalog
    async with sessions() as database_session:
        await import_model_catalog_content(database_session, object_store, "acme")
    second_commit = server.commit("catalog", catalog_files("model-b"))

    async with sessions() as database_session:
        row = await database_session.get(ModelCatalogRow, "acme")
        await check_model_catalog_for_updates(database_session, object_store, row)
    row = await registry_row(sessions)
    assert row.available_model_catalog_revision_id == second_commit
    assert row.current_model_catalog_revision_id == first_commit
    assert row.last_check_status == "ok"

    async with sessions() as database_session:
        result = await import_model_catalog_content(
            database_session, object_store, "acme", git_commit=second_commit
        )
        loaded = await load_ai_deploy_profile(
            database_session, object_store, "acme", "rtx6k/model-a"
        )
    assert result.model_catalog_revision_id == second_commit
    assert loaded.document.api.routing_model_id == "model-b"


async def test_a_branch_that_vanished_is_a_failed_check_naming_the_ref(git_catalog) -> None:
    _, sessions, object_store, _ = git_catalog
    async with sessions() as database_session:
        row = await database_session.get(ModelCatalogRow, "acme")
        row.git_ref = "release"
        await database_session.commit()
        await check_model_catalog_for_updates(database_session, object_store, row)
    row = await registry_row(sessions)
    assert row.last_check_status == "failed"
    assert "'release'" in (row.last_check_reason or "")
    assert "Configuration → Catalogs" in (row.last_check_reason or "")


async def test_a_round_checks_every_enabled_catalog_and_skips_a_disabled_one(
    git_catalog, monkeypatch: pytest.MonkeyPatch
) -> None:
    server, sessions, object_store, _ = git_catalog
    async with sessions() as database_session:
        database_session.add(
            ModelCatalogRow(
                model_catalog_id="off",
                source_location=server.url("catalog"),
                git_ref="main",
                retained_revisions=3,
                enabled=False,
                created_at=datetime.now(UTC),
            )
        )
        await database_session.commit()
    second_commit = server.commit("catalog", catalog_files("model-b"))
    patch_catalog_modules(monkeypatch, "session_factory", sessions)
    announced: list[bool] = []

    async def record_announcement() -> None:
        announced.append(True)

    patch_catalog_modules(monkeypatch, "_announce_model_catalog_inventory", record_announcement)

    assert await check_every_model_catalog_for_updates(object_store) == ["acme"]
    async with sessions() as database_session:
        checked = await database_session.get(ModelCatalogRow, "acme")
        skipped = await database_session.get(ModelCatalogRow, "off")
    assert checked.available_model_catalog_revision_id == second_commit
    assert checked.current_model_catalog_revision_id is None
    assert skipped.available_checked_at is None
    assert announced == [True]


async def test_a_round_with_a_minimum_age_skips_a_catalog_checked_recently(
    git_catalog, monkeypatch: pytest.MonkeyPatch
) -> None:
    server, sessions, object_store, _ = git_catalog
    patch_catalog_modules(monkeypatch, "session_factory", sessions)

    async def record_announcement() -> None:
        return None

    patch_catalog_modules(monkeypatch, "_announce_model_catalog_inventory", record_announcement)

    assert await check_every_model_catalog_for_updates(object_store, min_age_seconds=120) == [
        "acme"
    ]
    second_commit = server.commit("catalog", catalog_files("model-b"))
    # Checked a moment ago: the source is not asked again, and the answer stays.
    assert await check_every_model_catalog_for_updates(object_store, min_age_seconds=120) == []
    async with sessions() as database_session:
        row = await database_session.get(ModelCatalogRow, "acme")
    assert row.available_model_catalog_revision_id != second_commit
    # Without a minimum age the periodic round asks it again and finds the new commit.
    assert await check_every_model_catalog_for_updates(object_store) == ["acme"]
    async with sessions() as database_session:
        row = await database_session.get(ModelCatalogRow, "acme")
    assert row.available_model_catalog_revision_id == second_commit


async def test_check_all_updates_answers_every_catalog_and_the_ones_it_asked(
    git_catalog, monkeypatch: pytest.MonkeyPatch
) -> None:
    server, sessions, object_store, _ = git_catalog
    patch_catalog_modules(monkeypatch, "session_factory", sessions)

    async def record_announcement() -> None:
        return None

    patch_catalog_modules(monkeypatch, "_announce_model_catalog_inventory", record_announcement)
    async with sessions() as database_session:
        await import_model_catalog_content(database_session, object_store, "acme")
        # The import was also a check; ten minutes ago, so this call asks again.
        row = await database_session.get(ModelCatalogRow, "acme")
        row.available_checked_at = datetime.now(UTC) - timedelta(minutes=10)
        await database_session.commit()
    second_commit = server.commit("catalog", catalog_files("model-b"))
    request = SimpleNamespace(
        app=SimpleNamespace(state=SimpleNamespace(document_object_store=object_store))
    )

    async with sessions() as database_session:
        first = await catalog_sources.check_all_model_catalog_updates(
            check_request=catalog_sources.ModelCatalogCheckAllUpdatesRequest(),
            request=request, _user=SimpleNamespace(username="operator"),
            database_session=database_session,
        )
    assert first["check_ran"] is True
    assert first["checked_model_catalog_ids"] == ["acme"]
    # The one enabled catalog was checked just now: that check is the answer's time.
    assert first["every_catalog_checked_at"] is not None
    assert datetime.now(UTC) - first["every_catalog_checked_at"] < timedelta(minutes=1)
    (view,) = first["model_catalogs"]
    assert view["update_available"] is True
    assert view["available_model_catalog_revision_id"] == second_commit

    # Opened again a moment later: nothing is asked, the answer is the same.
    async with sessions() as database_session:
        second = await catalog_sources.check_all_model_catalog_updates(
            check_request=catalog_sources.ModelCatalogCheckAllUpdatesRequest(),
            request=request, _user=SimpleNamespace(username="operator"),
            database_session=database_session,
        )
    assert second["checked_model_catalog_ids"] == []
    assert second["model_catalogs"][0]["update_available"] is True
    # Not asked again, so the time is still the first call's check.
    assert second["every_catalog_checked_at"] == first["every_catalog_checked_at"]

    # An operator's explicit check asks again however recent the last one is.
    async with sessions() as database_session:
        forced = await catalog_sources.check_all_model_catalog_updates(
            check_request=catalog_sources.ModelCatalogCheckAllUpdatesRequest(force=True),
            request=request, _user=SimpleNamespace(username="operator"),
            database_session=database_session,
        )
    assert forced["checked_model_catalog_ids"] == ["acme"]


def _view(enabled: bool, available_checked_at: str | None) -> dict:
    return {"enabled": enabled, "available_checked_at": available_checked_at}


@pytest.mark.parametrize(
    ("views", "expected"),
    [
        (
            [
                _view(True, "2026-11-03T04:10:00Z"),
                _view(True, "2026-11-03T04:00:00Z"),
                # A disabled catalog is never checked, so it does not hold the time back.
                _view(False, None),
            ],
            datetime(2026, 11, 3, 4, 0, tzinfo=UTC),
        ),
        # One enabled catalog never checked: no time is true for every catalog.
        ([_view(True, "2026-11-03T04:10:00Z"), _view(True, None)], None),
        ([_view(False, "2026-11-03T04:10:00Z")], None),
    ],
)
async def test_every_catalog_checked_at_is_the_oldest_check_of_an_enabled_catalog(
    views: list[dict], expected: datetime | None
) -> None:
    assert catalog_sources._every_catalog_checked_at(views) == expected


async def test_one_repository_registered_twice_by_subdirectory_imports_each_part(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Two catalogs on one repository and one ref, each with its own subdirectory: each
    imports only the deploy profiles below its subdirectory, each named by its path from
    the repository's root, and both record the same commit as their revision."""
    with git_https_server(tmp_path / "served") as upstream, fake_catalog_git_server(tmp_path / "catalog-git", monkeypatch) as catalog_git:
        trust_certificate(monkeypatch, tmp_path / "trusted", upstream.certificate_path)
        server = FollowedServer(upstream, catalog_git, ["acme-rtx6k", "acme-h200"])
        commit = server.create_repository(
            "catalog",
            {
                "profiles/rtx6k/model-a/ai-deploy.yaml": profile_file("model-a").encode(),
                "profiles/rtx6k/model-a/compose.yaml": AI_DEPLOY_COMPOSE_TEMPLATE.encode(),
                "profiles/h200/model-b/ai-deploy.yaml": profile_file("model-b").encode(),
                "profiles/h200/model-b/compose.yaml": AI_DEPLOY_COMPOSE_TEMPLATE.encode(),
            },
        )
        engine, sessions = await create_sqlite_sessions(tmp_path / "git.sqlite")
        object_store = MemoryDocumentObjectStore()
        try:
            async with sessions() as database_session:
                for model_catalog_id, subdirectory in (
                    ("acme-rtx6k", "profiles/rtx6k"),
                    ("acme-h200", "profiles/h200"),
                ):
                    database_session.add(
                        ModelCatalogRow(
                            model_catalog_id=model_catalog_id,
                            source_location=server.url("catalog"),
                            git_ref="main",
                            git_subdirectory=subdirectory,
                            retained_revisions=3,
                            enabled=True,
                            created_at=datetime.now(UTC),
                        )
                    )
                await database_session.commit()
            async with sessions() as database_session:
                rtx6k = await import_model_catalog_content(
                    database_session, object_store, "acme-rtx6k"
                )
                h200 = await import_model_catalog_content(
                    database_session, object_store, "acme-h200"
                )
                loaded_a = await load_ai_deploy_profile(
                    database_session, object_store, "acme-rtx6k", "profiles/rtx6k/model-a"
                )
                loaded_b = await load_ai_deploy_profile(
                    database_session, object_store, "acme-h200", "profiles/h200/model-b"
                )
        finally:
            await engine.dispose()
    assert (rtx6k.model_catalog_revision_id, h200.model_catalog_revision_id) == (commit, commit)
    assert (rtx6k.deploy_profile_count, h200.deploy_profile_count) == (1, 1)
    assert loaded_a.document.api.routing_model_id == "model-a"
    assert loaded_b.document.api.routing_model_id == "model-b"


async def test_a_file_path_too_long_for_object_storage_fails_the_import_naming_it(
    git_catalog,
) -> None:
    """The import's own guard behind the checker's rule: a file whose object key would
    pass object storage's 1024 bytes refuses the revision, and the catalog keeps the one
    it had."""
    server, sessions, object_store, first_commit = git_catalog
    async with sessions() as database_session:
        await import_model_catalog_content(database_session, object_store, "acme")
    # Several levels: one directory name is at most 255 bytes on a file system.
    deep = "rtx6k/" + "/".join(["d" * 200] * 5)
    server.commit(
        "catalog",
        {
            **catalog_files("model-a"),
            f"{deep}/ai-deploy.yaml": profile_file("model-b").encode(),
            f"{deep}/compose.yaml": AI_DEPLOY_COMPOSE_TEMPLATE.encode(),
        },
    )
    async with sessions() as database_session:
        with pytest.raises(ModelCatalogError) as refusal:
            await import_model_catalog_content(database_session, object_store, "acme")
    assert "more than the 864 a catalog file's path can have" in str(refusal.value)
    assert "Shorten" in str(refusal.value)
    row = await registry_row(sessions)
    assert row.current_model_catalog_revision_id == first_commit


async def test_a_dry_run_reads_the_source_and_registers_nothing(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Check source in the Add dialog: the commit the ref names, the profiles below the
    subdirectory, the unreadable ones with their reasons; no catalog is registered. A
    subdirectory the commit does not hold is refused with the import's reason."""
    import uuid

    from fastapi import status
    from httpx import ASGITransport, AsyncClient

    from control_plane.auth import require_user
    from control_plane.database import get_session
    from control_plane.permissions import Role
    from tests.control_plane.accounts import account

    session_secret = tmp_path / "session-key"
    session_secret.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret))
    with git_https_server(tmp_path / "served") as server:
        trust_certificate(monkeypatch, tmp_path / "trusted", server.certificate_path)
        commit = server.create_repository(
            "catalog",
            {
                "profiles/model-a/ai-deploy.yaml": profile_file("model-a").encode(),
                "profiles/model-a/compose.yaml": AI_DEPLOY_COMPOSE_TEMPLATE.encode(),
                "profiles/broken/ai-deploy.yaml": b"___probe___: [not a profile\n",
            },
        )
        engine, sessions = await create_sqlite_sessions(tmp_path / "git.sqlite")

        async def override_get_session():
            async with sessions() as database_session:
                yield database_session

        from control_plane.main import fastapi_app

        fastapi_app.dependency_overrides[require_user] = lambda: account(
            "admin", Role.ADMINISTRATOR, user_id=uuid.uuid4()
        )
        fastapi_app.dependency_overrides[get_session] = override_get_session
        request = {
            "source_location": server.url("catalog"),
            "git_ref": "main",
            "git_subdirectory": "profiles",
            "dry_run": True,
        }
        try:
            async with AsyncClient(transport=ASGITransport(app=fastapi_app), base_url="http://test") as client:
                checked = await client.post("/api/v1/model-catalog/catalogs/add", json=request)
                missing = await client.post(
                    "/api/v1/model-catalog/catalogs/add", json={**request, "git_subdirectory": "nothing-here"}
                )
        finally:
            fastapi_app.dependency_overrides.clear()
        async with sessions() as database_session:
            registered = await database_session.get(ModelCatalogRow, "acme")
        await engine.dispose()

    assert checked.status_code == 200, checked.text
    dry_run = checked.json()["dry_run"]
    assert dry_run["revision"] == commit
    assert dry_run["deploy_profile_count"] == 1
    (invalid,) = dry_run["invalid_deploy_profiles"]
    assert invalid["deploy_profile_path"] == "profiles/broken"
    assert invalid["reason"]
    assert missing.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "nothing-here" in missing.json()["detail"]
    assert registered is None


async def test_a_catalog_without_an_upstream_imports_what_was_pushed_to_its_own_repository(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """No upstream: the import reads the catalog's own repository on the catalog git
    server, over its internal address, with the control plane's token; nothing pushed
    yet is said with the next step."""
    from tests.control_plane.git_https_server import git_http_server

    model_catalog_id = "0199e1a2-0000-7000-8000-0000000c0a7a"
    secret_key_file = tmp_path / "object_storage_secret_key"
    secret_key_file.write_text("___probe___-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_file))
    from control_plane.catalog_git import catalog_git_token

    with git_http_server(tmp_path / "walgit", catalog_git_token()) as server:
        monkeypatch.setattr(settings, "catalog_git_url", f"http://127.0.0.1:{server.port}")
        engine, sessions = await create_sqlite_sessions(tmp_path / "own.sqlite")
        object_store = MemoryDocumentObjectStore()
        async with sessions() as database_session:
            database_session.add(
                ModelCatalogRow(
                    model_catalog_id=model_catalog_id,
                    git_ref="main",
                    retained_revisions=3,
                    enabled=True,
                    created_at=datetime.now(UTC),
                )
            )
            await database_session.commit()
        try:
            (tmp_path / "walgit" / "catalogs").mkdir(parents=True)
            server.root = tmp_path / "walgit"
            with pytest.raises(catalog_import.ModelCatalogImportError) as nothing_yet:
                async with sessions() as database_session:
                    await import_model_catalog_content(database_session, object_store, model_catalog_id)
            commit = server.create_repository(f"catalogs/{model_catalog_id}", catalog_files("model-a"))
            async with sessions() as database_session:
                result = await import_model_catalog_content(database_session, object_store, model_catalog_id)
        finally:
            await engine.dispose()

    assert "Nothing was pushed to this catalog's branch 'main' yet" in str(nothing_yet.value)
    assert result.model_catalog_revision_id == commit
    assert result.deploy_profile_count == 1
