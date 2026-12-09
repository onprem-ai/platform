"""git over HTTPS for catalogs: the control plane checks the person, then forwards.

The real authentication runs (a control plane API key minted the way a person makes
one, presented as git presents it, HTTP Basic), against a fake catalog git server that
records what reached it.
"""

import base64
import hashlib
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
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

SECRET_KEY = "___probe___-object-storage-secret-key"
#: What start-catalog-git.sh derives from the same key: sha256 of "<key>:catalog-git".
TOKEN = hashlib.sha256(f"{SECRET_KEY}:catalog-git".encode()).hexdigest()
#: The test catalogs, with ids in the form the control plane generates: one follows an
#: upstream repository, one has none and takes pushes.
CATALOG_ID = "0199e1a2-0000-7000-8000-0000000ca7a1"
OWN_CATALOG_ID = "0199e1a2-0000-7000-8000-0000000000e1"
#: A draft of the catalog without an upstream: the branch drafts/tune of its repository.
DRAFT_ID = "0199e1a2-0000-7000-8000-000000000d7a"
REFS = f"/git/catalogs/{CATALOG_ID}.git/info/refs"
OWN_PUSH = f"/git/catalogs/{OWN_CATALOG_ID}.git/git-receive-pack"
NO_COMMIT = "0" * 40
COMMIT = "1f" * 20
OTHER_COMMIT = "2e" * 20


def _pkt(data: bytes) -> bytes:
    return f"{len(data) + 4:04x}".encode() + data


def _push(*refs: tuple[str, str], capabilities: str = "report-status side-band-64k") -> bytes:
    """A push as git posts it: one command per ref (the first carries what the client
    can read), a flush, then the pack."""
    body = b""
    for position, (ref, new_commit) in enumerate(refs):
        line = f"{NO_COMMIT} {new_commit} {ref}".encode()
        if position == 0:
            line += b"\0" + capabilities.encode()
        body += _pkt(line + b"\n")
    return body + b"0000" + b"PACK___probe___ pack"


def _took(*refs: str, said: str = "") -> bytes:
    """The catalog git server's answer to a push it took, with side-band: what it says
    on band 2, then the report on band 1."""
    report = _pkt(b"unpack ok\n") + b"".join(_pkt(f"ok {ref}\n".encode()) for ref in refs) + b"0000"
    answer = _pkt(b"\x02" + said.encode()) if said else b""
    return answer + _pkt(b"\x01" + report) + b"0000"


def _read_answer(answer: bytes) -> tuple[str, str]:
    """A side-band answer as git reads it: what the remote said, and the report."""
    said, report, rest = "", b"", answer
    while rest:
        length = int(rest[:4], 16)
        if length == 0:
            assert rest == b"0000", "the answer goes on after its end"
            break
        packet, rest = rest[4:length], rest[length:]
        if packet[:1] == b"\x02":
            said += packet[1:].decode()
        else:
            assert packet[:1] == b"\x01"
            report += packet[1:]
    return said, report.decode()


class FakeCatalogGitServer:
    def __init__(self) -> None:
        self.requests: list[httpx.Request] = []
        self.bodies: list[bytes] = []
        #: What a push is answered with.
        self.push_answer = _took("refs/heads/main")

    async def handle(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        self.bodies.append(await request.aread())
        if request.method == "PUT":
            # walgit's answer to making a repository.
            return httpx.Response(201, text="created")
        if request.url.path.endswith("/git-receive-pack"):
            # In small pieces, so no packet arrives whole.
            return httpx.Response(
                200,
                headers={"content-type": "application/x-git-receive-pack-result"},
                stream=_Stream([self.push_answer[at : at + 7] for at in range(0, len(self.push_answer), 7)]),
            )
        # A streamed body, as a real server's answer arrives.
        return httpx.Response(
            200,
            headers={"content-type": "application/x-git-upload-pack-advertisement"},
            stream=_Stream([b"___probe___ ", b"advertisement"]),
        )


class _Stream(httpx.AsyncByteStream):
    def __init__(self, chunks: list[bytes]) -> None:
        self._chunks = chunks

    async def __aiter__(self):
        for chunk in self._chunks:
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
                ModelCatalogRow(
                    model_catalog_id=OWN_CATALOG_ID, name="acme-models", git_ref="main", created_at=datetime.now(UTC)
                )
            )
            await database_session.commit()
            database_session.add(
                ModelCatalogRow(
                    model_catalog_id=DRAFT_ID,
                    draft_of_model_catalog_id=OWN_CATALOG_ID,
                    git_ref="drafts/tune",
                    created_at=datetime.now(UTC),
                )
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


@pytest.fixture
async def pushing(harness, monkeypatch: pytest.MonkeyPatch):
    """A key that may push, and the imports a push starts: each import makes its commit
    the catalog's current revision, as a real one does."""
    browser, git, fake = harness
    writer_key = await _key(browser, "pusher", ["all-of-account", "model-catalog:write"])
    import control_plane.database as database_module

    sessions = database_module.session_factory
    imported: list[tuple[str, str | None]] = []

    async def record_import(model_catalog_id: str, _store, git_commit: str | None = None) -> bool:
        imported.append((model_catalog_id, git_commit))
        async with sessions() as database_session:
            catalog = await database_session.get(ModelCatalogRow, model_catalog_id)
            assert catalog is not None
            catalog.current_model_catalog_revision_id = git_commit
            catalog.last_fetch_status = "ok"
            await database_session.commit()
        return True

    async def finished(_model_catalog_id: str, _timeout: float) -> bool:
        return True

    patch_catalog_modules(monkeypatch, "start_model_catalog_fetch", record_import)
    patch_catalog_modules(monkeypatch, "wait_for_model_catalog_import", finished)
    patch_catalog_modules(monkeypatch, "session_factory", sessions)
    git._transport.app.state.document_object_store = object()  # type: ignore[attr-defined]
    headers = {**_basic(writer_key), "Content-Type": "application/x-git-receive-pack-request"}
    return git, fake, imported, headers


async def test_a_push_to_a_catalog_without_an_upstream_is_forwarded_and_imported(pushing) -> None:
    """No upstream: the catalog's repository is the control plane's, a key with
    model-catalog:write pushes to its branch, the push is forwarded byte for byte, and
    the commit it names is imported before git's answer ends, with the outcome in it."""
    git, fake, imported, headers = pushing
    request = _push(("refs/heads/main", COMMIT))

    answer = await git.post(OWN_PUSH, content=request, headers=headers)

    assert answer.status_code == status.HTTP_200_OK, answer.text
    assert fake.bodies == [request]
    assert imported == [(OWN_CATALOG_ID, COMMIT)]
    said, report = _read_answer(answer.content)
    assert "ok refs/heads/main" in report
    assert f"imported commit {COMMIT[:12]} into catalog acme-models" in said


async def test_a_push_to_a_drafts_branch_imports_the_draft(pushing) -> None:
    """A draft is the branch drafts/<name> of its catalog's repository: a push to that
    branch is imported into the draft, under the draft's own id, and not into the
    catalog."""
    git, fake, imported, headers = pushing
    fake.push_answer = _took("refs/heads/drafts/tune")

    answer = await git.post(OWN_PUSH, content=_push(("refs/heads/drafts/tune", COMMIT)), headers=headers)

    assert answer.status_code == status.HTTP_200_OK, answer.text
    assert imported == [(DRAFT_ID, COMMIT)]
    said, _report = _read_answer(answer.content)
    assert f"imported commit {COMMIT[:12]} into draft 'tune' of catalog acme-models" in said
    assert DRAFT_ID in said  # where the check results are read


async def test_one_push_to_the_catalog_and_a_draft_imports_both(pushing) -> None:
    git, fake, imported, headers = pushing
    fake.push_answer = _took("refs/heads/main", "refs/heads/drafts/tune")

    await git.post(
        OWN_PUSH,
        content=_push(("refs/heads/main", COMMIT), ("refs/heads/drafts/tune", OTHER_COMMIT)),
        headers=headers,
    )

    assert imported == [(OWN_CATALOG_ID, COMMIT), (DRAFT_ID, OTHER_COMMIT)]


@pytest.mark.parametrize(
    ("ref", "new_commit", "reason", "next_step"),
    [
        ("refs/heads/drafts/nobody", COMMIT, "the catalog has no draft named 'nobody'", "drafts/create"),
        ("refs/heads/feature", COMMIT, "only the branch 'main' and the drafts' branches are imported", "HEAD:main"),
        ("refs/tags/v1", COMMIT, "only the branch 'main' and the drafts' branches are imported", "HEAD:main"),
        ("refs/heads/drafts/tune", NO_COMMIT, "a draft's branch is deleted by discarding the draft", "drafts/discard"),
        ("refs/heads/main", NO_COMMIT, "the catalog's branch cannot be deleted", "catalogs/remove"),
    ],
)
async def test_a_push_that_would_not_be_imported_is_refused_in_gits_own_answer(
    pushing, ref: str, new_commit: str, reason: str, next_step: str
) -> None:
    """Nothing pushed is stored and then not imported: a ref the control plane imports
    nothing from is refused before the catalog git server sees the push, in the answer
    git prints: the reason per ref, and the next step."""
    git, fake, imported, headers = pushing

    answer = await git.post(
        OWN_PUSH, content=_push(("refs/heads/main", OTHER_COMMIT), (ref, new_commit)), headers=headers
    )

    assert answer.status_code == status.HTTP_200_OK, answer.text
    assert answer.headers["content-type"].startswith("application/x-git-receive-pack-result")
    assert fake.requests == []
    assert imported == []
    said, report = _read_answer(answer.content)
    assert f"ng {ref} {reason}\n" in report
    # The whole push is refused, so the ref that could be taken says why it was not.
    if ref != "refs/heads/main":
        assert "ng refs/heads/main not stored: another ref of this push was refused\n" in report
    assert "was refused. Nothing was stored." in said
    assert f"Cause: {reason}." in said
    assert next_step in said


async def test_a_refused_push_is_answered_without_side_band_to_a_client_that_reads_none(pushing) -> None:
    git, fake, _imported, headers = pushing

    answer = await git.post(
        OWN_PUSH, content=_push(("refs/heads/feature", COMMIT), capabilities="report-status"), headers=headers
    )

    assert fake.requests == []
    assert answer.content == (
        _pkt(b"unpack ok\n")
        + _pkt(b"ng refs/heads/feature only the branch 'main' and the drafts' branches are imported\n")
        + b"0000"
    )


async def test_gits_output_names_the_product_and_not_the_catalog_git_server(pushing) -> None:
    """What the catalog git server says while it takes a push reaches the person in the
    product's words: no internal name, no em dash."""
    git, fake, _imported, headers = pushing
    fake.push_answer = _took(
        "refs/heads/main", said=f"* walgit: catalogs/{OWN_CATALOG_ID} — push by admin\n"
    )

    answer = await git.post(OWN_PUSH, content=_push(("refs/heads/main", COMMIT)), headers=headers)

    said, _report = _read_answer(answer.content)
    assert "* OnPrem AI control plane: push to catalog acme-models by admin\n" in said
    assert "walgit" not in answer.text
    assert "—" not in answer.text


async def test_a_ref_the_catalog_git_server_refused_is_not_imported(pushing) -> None:
    git, fake, imported, headers = pushing
    report = _pkt(b"unpack ok\n") + _pkt(b"ng refs/heads/main walgit: sync failed: ___probe___\n") + b"0000"
    fake.push_answer = _pkt(b"\x01" + report) + b"0000"

    answer = await git.post(OWN_PUSH, content=_push(("refs/heads/main", COMMIT)), headers=headers)

    assert imported == []
    _said, answered_report = _read_answer(answer.content)
    assert "ng refs/heads/main catalog git server: sync failed: ___probe___" in answered_report


async def test_a_failed_import_is_said_in_gits_output_with_its_reason(
    pushing, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The commit is stored, and its import failed: git's output says so with the
    import's own reason, so the push never looks imported when it is not."""
    git, _fake, _imported, headers = pushing
    import control_plane.database as database_module

    async def failing_import(model_catalog_id: str, _store, _git_commit: str | None = None) -> bool:
        async with database_module.session_factory() as database_session:
            catalog = await database_session.get(ModelCatalogRow, model_catalog_id)
            assert catalog is not None
            catalog.last_fetch_status = "failed"
            catalog.last_fetch_reason = "___probe___ the commit holds a file at the catalog root"
            await database_session.commit()
        return True

    patch_catalog_modules(monkeypatch, "start_model_catalog_fetch", failing_import)

    answer = await git.post(OWN_PUSH, content=_push(("refs/heads/main", COMMIT)), headers=headers)

    said, report = _read_answer(answer.content)
    assert "ok refs/heads/main" in report
    assert f"commit {COMMIT[:12]} is stored in catalog acme-models, but its import failed" in said
    assert "Cause: ___probe___ the commit holds a file at the catalog root" in said


async def test_gits_probe_before_a_large_push_is_forwarded_as_it_is(pushing) -> None:
    """Before a push larger than its buffer, git posts a flush alone to see whether it
    may push. It names no ref: forwarded, nothing imported."""
    git, fake, imported, headers = pushing
    fake.push_answer = b"0000"

    answer = await git.post(OWN_PUSH, content=b"0000", headers=headers)

    assert answer.status_code == status.HTTP_200_OK
    assert fake.bodies == [b"0000"]
    assert answer.content == b"0000"
    assert imported == []


async def test_a_compressed_push_is_read_and_forwarded_as_its_bytes(pushing) -> None:
    """git may gzip what it posts. The control plane reads the refs from the bytes and
    forwards the bytes, without the encoding it took off."""
    import gzip

    git, fake, imported, headers = pushing
    request = _push(("refs/heads/main", COMMIT))

    answer = await git.post(
        OWN_PUSH, content=gzip.compress(request), headers={**headers, "Content-Encoding": "gzip"}
    )

    assert answer.status_code == status.HTTP_200_OK, answer.text
    assert fake.bodies == [request]
    assert "content-encoding" not in fake.requests[0].headers
    assert imported == [(OWN_CATALOG_ID, COMMIT)]


async def test_a_request_that_is_no_push_is_refused_with_the_reason(pushing) -> None:
    git, fake, _imported, headers = pushing

    answer = await git.post(OWN_PUSH, content=b"___probe___ pack", headers=headers)

    assert answer.status_code == status.HTTP_400_BAD_REQUEST
    assert "nothing was stored" in answer.json()["detail"]
    assert fake.requests == []


async def test_a_drafts_own_id_is_no_repository_and_the_answer_names_the_catalogs(harness) -> None:
    """A draft is listed with an id of its own, but it is a branch of its catalog's
    repository: its id as a git address is refused, naming the repository and the
    branch, before the catalog git server sees it (a push would make a stray one)."""
    browser, git, fake = harness
    writer_key = await _key(browser, "pusher", ["all-of-account", "model-catalog:write"])

    for service in ("git-upload-pack", "git-receive-pack"):
        answer = await git.get(
            f"/git/catalogs/{DRAFT_ID}.git/info/refs", params={"service": service}, headers=_basic(writer_key)
        )
        assert answer.status_code == status.HTTP_404_NOT_FOUND
        assert f"/git/catalogs/{OWN_CATALOG_ID}.git" in answer.json()["detail"]
        assert "'drafts/tune'" in answer.json()["detail"]
    assert fake.requests == []
