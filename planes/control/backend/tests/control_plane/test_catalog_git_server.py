"""git over HTTPS for catalogs: the control plane checks the person, then forwards.

The real authentication runs (a control plane API key minted the way a person makes
one, presented as git presents it, HTTP Basic), against a fake catalog git server that
records what reached it.
"""

import base64
import hashlib
from collections.abc import Callable
from datetime import UTC, datetime
from pathlib import Path

import httpx
import pytest
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient
from starlette.middleware.sessions import SessionMiddleware

import control_plane.catalog_git_server as catalog_git_server
from control_plane.auth import router as auth_router
from control_plane.catalog_git_server import router as catalog_git_server_router
from control_plane.config import settings
from control_plane.control_plane_api_keys import router as control_plane_api_keys_router
from control_plane.database import get_session
from control_plane.models import ModelCatalogRow
from tests.control_plane.catalog_test_support import patch_catalog_modules
from tests.control_plane.sqlite_test_engine import connections_in_use, create_sqlite_sessions

SECRET_KEY = "___probe___-object-storage-secret-key"
#: What start-catalog-git.sh derives from the same key: sha256 of "<key>:catalog-git".
TOKEN = hashlib.sha256(f"{SECRET_KEY}:catalog-git".encode()).hexdigest()
#: The test catalogs, with ids in the form the control plane generates: one follows an
#: upstream repository, one has none and takes pushes.
CATALOG_ID = "0199e1a2-0000-7000-8000-0000000ca7a1"
OWN_CATALOG_ID = "0199e1a2-0000-7000-8000-0000000000e1"
REFS = f"/git/catalogs/{CATALOG_ID}.git/info/refs"


class FakeCatalogGitServer:
    def __init__(self) -> None:
        self.requests: list[httpx.Request] = []
        self.bodies: list[bytes] = []
        #: The database connections in use while a request is forwarded and while its
        #: answer streams, one number each time.
        self.connections_in_use: list[int] = []
        self.count_connections: Callable[[], int] = lambda: 0

    async def handle(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        self.connections_in_use.append(self.count_connections())
        self.bodies.append(await request.aread())
        if request.method == "PUT":
            # walgit's answer to making a repository.
            return httpx.Response(201, text="created")
        # A streamed body, as a real server's answer arrives.
        return httpx.Response(
            200,
            headers={"content-type": "application/x-git-upload-pack-advertisement"},
            stream=_Stream(
                [b"___probe___ ", b"advertisement"],
                lambda: self.connections_in_use.append(self.count_connections()),
            ),
        )


class _Stream(httpx.AsyncByteStream):
    def __init__(self, chunks: list[bytes], before_each: Callable[[], None]) -> None:
        self._chunks = chunks
        self._before_each = before_each

    async def __aiter__(self):
        for chunk in self._chunks:
            self._before_each()
            yield chunk


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    engine, sessions = await create_sqlite_sessions(tmp_path / "catalog-git.sqlite")
    import control_plane.database as database_module

    monkeypatch.setattr(database_module, "session_factory", sessions)
    secret_key_file = tmp_path / "object_storage_secret_key"
    secret_key_file.write_text(SECRET_KEY + "\n", encoding="utf-8")
    monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_file))
    monkeypatch.setattr(settings, "catalog_git_url", "http://catalog-git.invalid:8080")
    fake = FakeCatalogGitServer()
    fake.count_connections = lambda: connections_in_use(engine)
    monkeypatch.setattr(
        catalog_git_server, "catalog_git_transport", lambda: httpx.MockTransport(fake.handle)
    )
    application = FastAPI()
    application.add_middleware(SessionMiddleware, secret_key="___probe___-session-secret")
    application.include_router(auth_router)
    application.include_router(control_plane_api_keys_router)
    application.include_router(catalog_git_server_router)

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    application.dependency_overrides[get_session] = override_get_session
    async with (
        AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as browser,
        AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as git,
    ):
        setup = await browser.post(
            "/api/auth/setup", json={"username": "admin", "password": "a-long-enough-password"}
        )
        assert setup.status_code == status.HTTP_201_CREATED, setup.text
        async with sessions() as database_session:
            database_session.add(
                ModelCatalogRow(
                    model_catalog_id=CATALOG_ID,
                    source_location="https://example.invalid/___probe___.git",
                    git_ref="main",
                    created_at=datetime.now(UTC),
                )
            )
            database_session.add(
                ModelCatalogRow(model_catalog_id=OWN_CATALOG_ID, git_ref="main", created_at=datetime.now(UTC))
            )
            await database_session.commit()
        yield browser, git, fake
    await engine.dispose()


async def _key(browser: AsyncClient, name: str, scopes: list[str] | None = None) -> str:
    body: dict = {"name": name}
    if scopes is not None:
        body["scopes"] = scopes
    response = await browser.post("/api/v1/control-plane/api-keys/create", json=body)
    assert response.status_code == status.HTTP_201_CREATED, response.text
    return response.json()["key"]


def _basic(key: str) -> dict[str, str]:
    return {"Authorization": "Basic " + base64.b64encode(f"git:{key}".encode()).decode()}


async def test_without_credentials_git_is_asked_for_them_with_a_basic_challenge(harness) -> None:
    _, git, fake = harness

    answer = await git.get(REFS, params={"service": "git-upload-pack"})

    assert answer.status_code == status.HTTP_401_UNAUTHORIZED
    assert answer.headers["www-authenticate"].startswith("Basic")
    assert "control plane API key" in answer.json()["detail"]
    assert fake.requests == []


async def test_a_wrong_key_is_refused_with_the_same_challenge(harness) -> None:
    _, git, fake = harness

    answer = await git.get(REFS, params={"service": "git-upload-pack"}, headers=_basic("___probe___-wrong"))

    assert answer.status_code == status.HTTP_401_UNAUTHORIZED
    assert answer.headers["www-authenticate"].startswith("Basic")
    assert fake.requests == []


async def test_a_clone_is_forwarded_with_the_control_planes_token_and_the_persons_name(
    harness,
) -> None:
    browser, git, fake = harness
    key = await _key(browser, "cloner")

    answer = await git.get(
        REFS, params={"service": "git-upload-pack"}, headers={**_basic(key), "Git-Protocol": "version=2"}
    )

    assert answer.status_code == status.HTTP_200_OK, answer.text
    assert answer.content == b"___probe___ advertisement"
    (forwarded,) = fake.requests
    assert forwarded.url.path == f"/catalogs/{CATALOG_ID}.git/info/refs"
    assert forwarded.url.params["service"] == "git-upload-pack"
    assert forwarded.headers["authorization"] == f"Bearer {TOKEN}"
    assert forwarded.headers["x-walgit-principal"] == "admin"
    assert forwarded.headers["git-protocol"] == "version=2"
    assert key not in str(forwarded.headers)


async def test_no_database_transaction_is_open_while_git_transfers(harness) -> None:
    """A transfer can take hours; a transaction open for it holds a lock on every table
    the permission check read, and a database update waits for it."""
    browser, git, fake = harness
    key = await _key(browser, "cloner")

    answer = await git.get(REFS, params={"service": "git-upload-pack"}, headers=_basic(key))

    assert answer.status_code == status.HTTP_200_OK, answer.text
    assert fake.connections_in_use == [0, 0, 0]


async def test_a_push_without_model_catalog_write_is_refused_naming_it(harness) -> None:
    browser, git, fake = harness
    default_key = await _key(browser, "reader")

    refused = await git.get(REFS, params={"service": "git-receive-pack"}, headers=_basic(default_key))
    refused_pack = await git.post(
        f"/git/catalogs/{CATALOG_ID}.git/git-receive-pack",
        content=b"___probe___ pack",
        headers=_basic(default_key),
    )

    assert refused.status_code == status.HTTP_403_FORBIDDEN
    assert "model-catalog:write" in refused.json()["detail"]
    assert refused_pack.status_code == status.HTTP_403_FORBIDDEN
    assert fake.requests == []


async def test_an_address_that_is_not_a_catalogs_repository_is_refused_naming_the_right_one(
    harness,
) -> None:
    browser, git, fake = harness
    key = await _key(browser, "cloner")

    answer = await git.get("/git/other/thing.git/info/refs", headers=_basic(key))

    assert answer.status_code == status.HTTP_404_NOT_FOUND
    assert "/git/catalogs/<model catalog id>.git" in answer.json()["detail"]
    assert fake.requests == []


async def test_a_catalog_id_the_control_plane_does_not_have_is_refused_before_git_sees_it(
    harness,
) -> None:
    browser, git, fake = harness
    key = await _key(browser, "pusher", ["all-of-account", "model-catalog:write"])

    unknown = "0199e1a2-0000-7000-8000-00000000dead"
    answer = await git.post(
        f"/git/catalogs/{unknown}.git/git-upload-pack", content=b"x", headers=_basic(key)
    )

    assert answer.status_code == status.HTTP_404_NOT_FOUND
    assert unknown in answer.json()["detail"]
    assert "Catalogs page" in answer.json()["detail"]
    assert fake.requests == []


async def test_an_unreachable_catalog_git_server_is_answered_with_the_reason(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    browser, git, _ = harness
    key = await _key(browser, "cloner")

    async def refuse(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("___probe___ connection refused", request=request)

    monkeypatch.setattr(catalog_git_server, "catalog_git_transport", lambda: httpx.MockTransport(refuse))

    answer = await git.get(REFS, params={"service": "git-upload-pack"}, headers=_basic(key))

    assert answer.status_code == status.HTTP_502_BAD_GATEWAY
    assert "___probe___ connection refused" in answer.json()["detail"]
    assert "onprem-ai-ctl status" in answer.json()["detail"]


async def test_a_push_to_a_catalog_that_follows_an_upstream_is_refused_with_the_fork_step(
    harness,
) -> None:
    """The fixture's catalog follows a git upstream: a clone works, a push is refused
    before the catalog git server sees it, naming the fork."""
    browser, git, fake = harness
    writer_key = await _key(browser, "pusher", ["all-of-account", "model-catalog:write"])

    clone = await git.get(REFS, params={"service": "git-upload-pack"}, headers=_basic(writer_key))
    fake.requests.clear()
    push = await git.get(REFS, params={"service": "git-receive-pack"}, headers=_basic(writer_key))

    assert clone.status_code == status.HTTP_200_OK
    assert push.status_code == status.HTTP_403_FORBIDDEN
    assert "follows an upstream repository" in push.json()["detail"]
    assert "fork it and add the fork as a catalog" in push.json()["detail"]
    assert fake.requests == []


async def test_a_push_to_a_catalog_without_an_upstream_is_forwarded_and_imported(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """No upstream: the catalog's repository is the control plane's, a key with
    model-catalog:write pushes to it, and the push starts the catalog's import."""
    browser, git, fake = harness
    writer_key = await _key(browser, "pusher", ["all-of-account", "model-catalog:write"])
    imported: list[str] = []

    async def record_import(model_catalog_id: str, _store) -> bool:
        imported.append(model_catalog_id)
        return True

    
    patch_catalog_modules(monkeypatch, "start_model_catalog_fetch", record_import)
    browser_app = git._transport.app  # type: ignore[attr-defined]
    browser_app.state.document_object_store = object()

    answer = await git.post(
        f"/git/catalogs/{OWN_CATALOG_ID}.git/git-receive-pack",
        content=b"___probe___ pack",
        headers={**_basic(writer_key), "Content-Type": "application/x-git-receive-pack-request"},
    )

    assert answer.status_code == status.HTTP_200_OK, answer.text
    assert fake.bodies == [b"___probe___ pack"]
    assert imported == [OWN_CATALOG_ID]
