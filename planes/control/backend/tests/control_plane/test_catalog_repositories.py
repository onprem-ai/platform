"""Each catalog's repository on the catalog git server, in line with its catalog row:
made, set to follow its upstream branch, holding a pinned upstream commit, or neither."""

from datetime import UTC, datetime
from pathlib import Path

import httpx
import pytest

from control_plane import catalog_repositories
from control_plane.catalog_git import catalog_git_token, resolve_git_commit
from control_plane.catalog_repositories import ensure_catalog_repository, follows_a_branch, imported_branch
from control_plane.config import settings
from control_plane.models import ModelCatalogRow
from tests.control_plane.git_https_server import git_http_server, git_https_server, trust_certificate

pytestmark = pytest.mark.asyncio

CATALOG_ID = "0199e1a2-0000-7000-8000-0000000ca7a1"


def catalog(source_location: str | None, git_ref: str = "main") -> ModelCatalogRow:
    return ModelCatalogRow(
        model_catalog_id=CATALOG_ID,
        source_location=source_location,
        git_ref=git_ref,
        retained_revisions=3,
        enabled=True,
        created_at=datetime.now(UTC),
    )


@pytest.fixture
def recorded(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> list[httpx.Request]:
    """The catalog git server's administration API, recorded: what the control plane
    asks of it, with its token."""
    secret_key_file = tmp_path / "object_storage_secret_key"
    secret_key_file.write_text("___probe___-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_file))
    monkeypatch.setattr(settings, "catalog_git_url", "http://catalog-git.invalid:8080")
    requests: list[httpx.Request] = []

    def answer(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        if request.method == "PUT" and request.url.path == f"/catalogs/{CATALOG_ID}":
            return httpx.Response(201, text="created")
        return httpx.Response(200, json={"revision": 1})

    monkeypatch.setattr(catalog_repositories, "catalog_git_transport", lambda: httpx.MockTransport(answer))
    return requests


async def test_a_catalog_following_a_branch_has_its_repository_follow_it(recorded) -> None:
    await ensure_catalog_repository(catalog("https://10.0.4.12/acme/catalog.git", "release"))

    made, settings_put = recorded
    assert (made.method, made.url.path) == ("PUT", f"/catalogs/{CATALOG_ID}")
    assert made.headers["authorization"] == f"Bearer {catalog_git_token()}"
    assert (settings_put.method, settings_put.url.path) == ("PUT", f"/catalogs/{CATALOG_ID}/api/settings")
    document = settings_put.content.decode()
    assert 'git = "https://10.0.4.12/acme/catalog.git"' in document
    assert 'follow = ["refs/heads/release"]' in document


async def test_a_catalog_without_an_upstream_follows_nothing(recorded) -> None:
    await ensure_catalog_repository(catalog(None))

    made, cleared = recorded
    assert made.method == "PUT"
    assert (cleared.method, cleared.url.path) == ("DELETE", f"/catalogs/{CATALOG_ID}/api/settings")


async def test_a_refusal_of_the_catalog_git_server_is_said_with_its_answer(monkeypatch, recorded) -> None:
    def refuse(request: httpx.Request) -> httpx.Response:
        return httpx.Response(403, text="___probe___ not an admin")

    monkeypatch.setattr(catalog_repositories, "catalog_git_transport", lambda: httpx.MockTransport(refuse))
    with pytest.raises(catalog_repositories.GitCatalogError, match="HTTP 403.*___probe___ not an admin"):
        await ensure_catalog_repository(catalog(None))


def test_a_tag_or_a_commit_is_copied_and_a_branch_is_followed() -> None:
    assert follows_a_branch(catalog("https://10.0.4.12/a.git", "main"))
    assert not follows_a_branch(catalog("https://10.0.4.12/a.git", "e" * 40))
    assert not follows_a_branch(catalog("https://10.0.4.12/a.git", "refs/tags/v1.4"))
    assert not follows_a_branch(catalog(None, "main"))
    assert imported_branch(catalog("https://10.0.4.12/a.git", "release")) == "release"
    assert imported_branch(catalog("https://10.0.4.12/a.git", "e" * 40)) == "main"
    assert imported_branch(catalog(None, "drafts")) == "drafts"


async def test_a_pinned_commit_is_copied_into_the_catalogs_repository(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    secret_key_file = tmp_path / "object_storage_secret_key"
    secret_key_file.write_text("___probe___-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_file))
    with git_https_server(tmp_path / "upstream") as upstream, git_http_server(tmp_path / "walgit", catalog_git_token()) as walgit:
        trust_certificate(monkeypatch, tmp_path / "trusted", upstream.certificate_path)
        pinned = upstream.create_repository("catalog", {"a.txt": b"___probe___ one"})
        upstream.commit("catalog", {"a.txt": b"___probe___ two"})
        import subprocess

        (tmp_path / "walgit" / "catalogs").mkdir(parents=True)
        subprocess.run(["git", "init", "--quiet", "--bare", str(tmp_path / "walgit" / "catalogs" / f"{CATALOG_ID}.git")], check=True)
        subprocess.run(["git", "--git-dir", str(tmp_path / "walgit" / "catalogs" / f"{CATALOG_ID}.git"), "config", "http.receivepack", "true"], check=True)
        monkeypatch.setattr(settings, "catalog_git_url", f"http://127.0.0.1:{walgit.port}")

        def answer(request: httpx.Request) -> httpx.Response:
            return httpx.Response(201 if request.method == "PUT" else 200, text="ok")

        monkeypatch.setattr(catalog_repositories, "catalog_git_transport", lambda: httpx.MockTransport(answer))

        await ensure_catalog_repository(catalog(upstream.url("catalog"), pinned))

        held = await resolve_git_commit(
            "", "main", timeout_seconds=30, catalog_git_server=catalog_repositories.catalog_git_repository(CATALOG_ID)
        )
    assert held == pinned
