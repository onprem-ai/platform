"""The Catalogs guide's git path, followed as the guide writes it, with git itself.

``docs/guides/models-and-deployments/catalogs.md`` ("With git", "Try changes in a
draft") says: read the clone and push commands from ``catalogs_git_access``, clone,
commit, push, and the push is imported. These tests run exactly that against the real
application, listening on a port of its own: the address and the commands come from
``catalogs_git_access`` over the MCP endpoint, a real ``git`` clones and pushes with a
control plane API key as the password, and the real import reads what was pushed. A
plain git server (``git http-backend``) stands in for the catalog git server.

With ``CATALOG_GIT_SERVER_URL_FOR_TESTS`` set to the address of a running catalog git
server (the ``catalog-git`` image, started for the test with memory storage and the
token of the test's object storage secret key, ``___probe___-secret``), the same tests
run against it instead of the stand-in, so what that server says while it takes a
push is covered too.

So the guide and the product cannot drift apart unseen: a command the guide's path
names that stops working fails here.
"""

import asyncio
import json
import os
import shlex
import subprocess
from collections.abc import AsyncIterator, Iterator
from contextlib import contextmanager
from pathlib import Path
from types import SimpleNamespace

import httpx2
import pytest
import uvicorn
from fastapi import status
from httpx import AsyncClient
from mcp import Client
from mcp.client.streamable_http import streamable_http_client

from control_plane import catalog_import
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.model_catalog_built_state import model_catalog_built_states
from tests.control_plane.catalog_test_support import (
    patch_catalog_modules,
    test_profile_compose as profile_compose,
    test_profile_marker as profile_marker,
)
from tests.control_plane.git_https_server import fake_catalog_git_server
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

pytestmark = pytest.mark.asyncio

CATALOGS = "/api/v1/model-catalog/catalogs"
PROFILE = "nvidia-rtx-pro-6000-blackwell/model-a"


@pytest.fixture
async def control_plane(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[SimpleNamespace]:
    """The real application on a loopback port, with a control plane API key that may
    change catalogs, and a git server behind it as the catalog git server."""
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane import main
    import control_plane.database as database_module

    engine, sessions = await create_sqlite_sessions(tmp_path / "guide-path.sqlite")
    monkeypatch.setattr(database_module, "session_factory", sessions)
    patch_catalog_modules(monkeypatch, "session_factory", sessions)

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    async def no_browser_to_tell() -> None:
        return None

    # The import tells the connected browsers; there are none here.
    monkeypatch.setattr(catalog_import, "_announce_model_catalog_inventory", no_browser_to_tell)
    object_store = MemoryDocumentObjectStore()
    model_catalog_built_states.use_object_store(object_store)
    main.fastapi_app.dependency_overrides[get_session] = override_get_session
    main.fastapi_app.state.document_object_store = object_store
    # `log_config=None`: the server does not own this process's logging.
    server = uvicorn.Server(
        uvicorn.Config(main.fastapi_app, host="127.0.0.1", port=0, lifespan="off", log_config=None)
    )
    with _catalog_git_server(tmp_path, monkeypatch) as catalog_git_root:
        serving = asyncio.create_task(server.serve())
        try:
            while not server.started:
                if serving.done():
                    serving.result()
                    raise RuntimeError("The control plane stopped before it began listening.")
                await asyncio.sleep(0.01)
            address = f"http://127.0.0.1:{server.servers[0].sockets[0].getsockname()[1]}"
            async with AsyncClient(base_url=address) as browser:
                setup = await browser.post(
                    "/api/auth/setup", json={"username": "admin", "password": "a-long-enough-password"}
                )
                assert setup.status_code == status.HTTP_201_CREATED, setup.text
                created = await browser.post(
                    "/api/v1/control-plane/api-keys/create",
                    json={"name": "git", "scopes": ["all-of-account", "model-catalog:write"]},
                )
                assert created.status_code == status.HTTP_201_CREATED, created.text
            key = created.json()["key"]
            # git asks for a user name and a password; the password is the key.
            askpass = tmp_path / "askpass.sh"
            askpass.write_text(f"#!/bin/sh\necho '{key}'\n", encoding="utf-8")
            askpass.chmod(0o700)
            home = tmp_path / "home"
            home.mkdir()
            async with AsyncClient(
                base_url=address, headers={"Authorization": f"Bearer {key}"}, timeout=120.0
            ) as api:
                yield SimpleNamespace(
                    main=main,
                    address=address,
                    api=api,
                    key=key,
                    catalog_git_root=catalog_git_root,
                    work=tmp_path,
                    git_environment={
                        # GIT_TRACE_PACKET and its relatives pass through, to see a failure.
                        **{name: value for name, value in os.environ.items() if name.startswith("GIT_TRACE")},
                        "PATH": "/usr/local/bin:/usr/bin:/bin",
                        "HOME": str(home),
                        "GIT_CONFIG_NOSYSTEM": "1",
                        "GIT_CONFIG_GLOBAL": "/dev/null",
                        "GIT_TERMINAL_PROMPT": "0",
                        "GIT_ASKPASS": str(askpass),
                        "GIT_AUTHOR_NAME": "___probe___",
                        "GIT_AUTHOR_EMAIL": "___probe___@example.invalid",
                        "GIT_COMMITTER_NAME": "___probe___",
                        "GIT_COMMITTER_EMAIL": "___probe___@example.invalid",
                    },
                )
        finally:
            server.should_exit = True
            await asyncio.gather(serving, return_exceptions=True)
            main.fastapi_app.dependency_overrides.clear()
            del main.fastapi_app.state.document_object_store
            await engine.dispose()


@contextmanager
def _catalog_git_server(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Iterator[Path | None]:
    """The catalog git server behind the control plane: the stand-in, with the
    directory that holds its repositories, or the running one the environment names
    (None: its repositories are not on this machine's disk)."""
    running = os.environ.get("CATALOG_GIT_SERVER_URL_FOR_TESTS")
    if not running:
        with fake_catalog_git_server(tmp_path / "catalog-git-server", monkeypatch) as catalog_git:
            yield catalog_git.server.root
        return
    secret_key_file = tmp_path / "object_storage_secret_key"
    secret_key_file.write_text("___probe___-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_file))
    monkeypatch.setattr(settings, "catalog_git_url", running)
    yield None


async def _git_access(control_plane: SimpleNamespace, model_catalog_id: str) -> dict:
    """``catalogs_git_access`` as an agent reads it: over the MCP endpoint, with the key.
    The endpoint's session manager runs for the call, entered and left in this task (an
    anyio task group must be left in the task that entered it)."""
    http_client = httpx2.AsyncClient(headers={"Authorization": f"Bearer {control_plane.key}"})
    async with control_plane.main.run_mcp_session_manager():
        async with Client(
            streamable_http_client(f"{control_plane.address}/mcp", http_client=http_client)
        ) as client:
            result = await client.call_tool(
                "model_catalog_read",
                {"operation": "catalogs_git_access", "arguments": {"model_catalog_id": model_catalog_id}},
            )
    text = "".join(item.text for item in result.content if getattr(item, "type", "") == "text")
    assert not result.is_error, text
    return json.loads(text)


async def _run(control_plane: SimpleNamespace, command: str | list[str], directory: Path) -> tuple[int, str]:
    """Run one git command as a person types it; its exit code and everything it printed."""
    arguments = shlex.split(command) if isinstance(command, str) else command
    assert arguments[0] == "git", command
    process = await asyncio.create_subprocess_exec(
        *arguments,
        cwd=directory,
        env=control_plane.git_environment,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.STDOUT,
    )
    output, _ = await process.communicate()
    assert process.returncode is not None
    return process.returncode, output.decode("utf-8", errors="replace")


async def _done(control_plane: SimpleNamespace, command: str | list[str], directory: Path) -> str:
    code, output = await _run(control_plane, command, directory)
    assert code == 0, f"{command} failed:\n{output}"
    return output


async def _commit(control_plane: SimpleNamespace, clone: Path, files: dict[str, str], message: str) -> str:
    for path, content in files.items():
        target = clone / path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(content, encoding="utf-8")
    await _done(control_plane, "git add --all", clone)
    await _done(control_plane, ["git", "commit", "--quiet", "-m", message], clone)
    return (await _done(control_plane, "git rev-parse HEAD", clone)).strip()


async def _catalog(control_plane: SimpleNamespace, model_catalog_id: str) -> dict:
    listed = (await control_plane.api.get(f"{CATALOGS}/list")).json()["model_catalogs"]
    return next(view for view in listed if view["model_catalog_id"] == model_catalog_id)


async def _add_catalog_without_an_upstream(control_plane: SimpleNamespace) -> str:
    added = await control_plane.api.post(f"{CATALOGS}/add", json={"name": "acme-models"})
    assert added.status_code == status.HTTP_202_ACCEPTED, added.text
    model_catalog_id = added.json()["model_catalog"]["model_catalog_id"]
    if control_plane.catalog_git_root is None:
        return model_catalog_id
    # The catalog git server makes the catalog's repository when the catalog is added;
    # the git server standing in for it gets the same empty repository here.
    bare = control_plane.catalog_git_root / "catalogs" / f"{model_catalog_id}.git"
    subprocess.run(["git", "init", "--quiet", "--bare", "--initial-branch", "main", str(bare)], check=True)
    subprocess.run(["git", "--git-dir", str(bare), "config", "http.receivepack", "true"], check=True)
    return model_catalog_id


async def _push_the_first_profile(control_plane: SimpleNamespace, model_catalog_id: str) -> tuple[Path, str, str]:
    """Clone the empty catalog, commit one profile and push it, with the commands
    ``catalogs_git_access`` answers; the clone, the commit and what the push printed."""
    access = await _git_access(control_plane, model_catalog_id)
    assert access["git_clone_url"] == f"{control_plane.address}/git/catalogs/{model_catalog_id}.git"
    clone = control_plane.work / "catalog-clone"
    await _done(control_plane, [*shlex.split(access["git_clone_command"]), str(clone)], control_plane.work)
    commit = await _commit(
        control_plane,
        clone,
        {f"{PROFILE}/ai-deploy.yaml": profile_marker("model-a"), f"{PROFILE}/compose.yaml": profile_compose()},
        "feat(catalog): add model-a",
    )
    printed = await _done(control_plane, access["git_push_command"], clone)
    return clone, commit, printed


async def test_a_catalog_is_cloned_pushed_and_imported_with_the_commands_git_access_answers(
    control_plane: SimpleNamespace,
) -> None:
    """ "With git": the catalog's clone command, a commit, the push command, and the
    push is imported at once. git prints the import's outcome in the product's name."""
    model_catalog_id = await _add_catalog_without_an_upstream(control_plane)

    _clone, commit, printed = await _push_the_first_profile(control_plane, model_catalog_id)

    assert f"remote: OnPrem AI control plane: imported commit {commit[:12]} into catalog acme-models" in printed
    assert "1 deploy profile checked" in printed
    assert "walgit" not in printed and "—" not in printed
    catalog = await _catalog(control_plane, model_catalog_id)
    assert catalog["current_model_catalog_revision_id"] == commit
    assert catalog["last_fetch_status"] == "ok"
    assert (catalog["deploy_profile_count"], catalog["invalid_deploy_profile_count"]) == (1, 0)
    # Once the catalog holds a commit, its clone command names the branch, and a new
    # clone holds what was pushed.
    access = await _git_access(control_plane, model_catalog_id)
    assert access["git_clone_command"] == f"git clone --branch main {access['git_clone_url']}"
    again = control_plane.work / "catalog-clone-again"
    await _done(control_plane, [*shlex.split(access["git_clone_command"]), str(again)], control_plane.work)
    assert (again / PROFILE / "ai-deploy.yaml").read_text(encoding="utf-8") == profile_marker("model-a")


async def test_a_draft_is_cloned_pushed_and_imported_with_the_commands_git_access_answers(
    control_plane: SimpleNamespace,
) -> None:
    """ "Try changes in a draft": the draft's git access names its catalog's repository
    and the branch drafts/<draft name>; a push to that branch is imported into the
    draft, and the catalog stays as it is."""
    model_catalog_id = await _add_catalog_without_an_upstream(control_plane)
    _clone, published, _printed = await _push_the_first_profile(control_plane, model_catalog_id)
    created = await control_plane.api.post(
        f"{CATALOGS}/drafts/create", json={"model_catalog_id": model_catalog_id, "draft_name": "tune-batch"}
    )
    assert created.status_code == status.HTTP_200_OK, created.text
    draft_id = created.json()["model_catalog"]["model_catalog_id"]

    access = await _git_access(control_plane, draft_id)
    assert access["git_clone_url"] == f"{control_plane.address}/git/catalogs/{model_catalog_id}.git"
    assert access["git_branch"] == "drafts/tune-batch"
    draft_clone = control_plane.work / "draft-clone"
    await _done(control_plane, [*shlex.split(access["git_clone_command"]), str(draft_clone)], control_plane.work)
    commit = await _commit(
        control_plane,
        draft_clone,
        {f"{PROFILE}/ai-deploy.yaml": profile_marker("model-a-tuned"), f"{PROFILE}/journal/2026-12-06.md": "tuned\n"},
        "feat(catalog): tune model-a",
    )
    printed = await _done(control_plane, access["git_push_command"], draft_clone)

    assert (
        f"remote: OnPrem AI control plane: imported commit {commit[:12]} into draft 'tune-batch' "
        "of catalog acme-models" in printed
    )
    draft = await _catalog(control_plane, draft_id)
    assert draft["current_model_catalog_revision_id"] == commit
    assert draft["last_fetch_status"] == "ok"
    assert draft["deploy_profile_count"] == 1
    marker = await control_plane.api.get(
        f"{CATALOGS}/files/read", params={"model_catalog_id": draft_id, "path": f"{PROFILE}/ai-deploy.yaml"}
    )
    assert marker.json()["content"] == profile_marker("model-a-tuned")
    # Everyone else keeps the catalog as it was.
    assert (await _catalog(control_plane, model_catalog_id))["current_model_catalog_revision_id"] == published


async def test_a_push_the_control_plane_would_not_import_is_refused_with_the_reason_in_gits_output(
    control_plane: SimpleNamespace,
) -> None:
    """A branch no draft has is not imported, so it is not stored either: git says
    ``[remote rejected]`` with the reason, and the next step as ``remote:`` lines."""
    model_catalog_id = await _add_catalog_without_an_upstream(control_plane)
    clone, _commit_id, _printed = await _push_the_first_profile(control_plane, model_catalog_id)

    code, printed = await _run(control_plane, "git push origin HEAD:refs/heads/drafts/never-started", clone)

    assert code != 0
    assert "[remote rejected]" in printed
    assert "the catalog has no draft named 'never-started'" in printed
    assert "remote: Fix: Start the draft first" in printed
    listed = await _done(control_plane, "git ls-remote --heads origin", clone)
    assert [line.split("\t")[1] for line in listed.splitlines()] == ["refs/heads/main"]


async def test_a_drafts_own_id_is_not_a_git_address(control_plane: SimpleNamespace) -> None:
    """The draft is listed under an id of its own; git with that id fails, and nothing
    is made on the catalog git server under it."""
    model_catalog_id = await _add_catalog_without_an_upstream(control_plane)
    await _push_the_first_profile(control_plane, model_catalog_id)
    created = await control_plane.api.post(
        f"{CATALOGS}/drafts/create", json={"model_catalog_id": model_catalog_id, "draft_name": "tune-batch"}
    )
    draft_id = created.json()["model_catalog"]["model_catalog_id"]

    code, _printed = await _run(
        control_plane, f"git ls-remote {control_plane.address}/git/catalogs/{draft_id}.git", control_plane.work
    )

    assert code != 0
    if control_plane.catalog_git_root is not None:
        assert not (control_plane.catalog_git_root / "catalogs" / f"{draft_id}.git").exists()
