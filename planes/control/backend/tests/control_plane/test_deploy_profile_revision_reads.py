"""GET /api/v1/model-catalog/deploy-profiles/revisions/list over the API, against a real
git server standing in for the catalog git server."""

import uuid
from datetime import UTC, datetime
from pathlib import Path

import pytest
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.catalog_git import catalog_git_token
from control_plane.config import settings
from control_plane.catalog_import import import_model_catalog_content
from control_plane.database import get_session
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.model_catalog_built_state import model_catalog_built_states
from control_plane.models import ModelCatalogRow
from control_plane.permissions import Permission, Role
from tests.control_plane.accounts import account
from tests.control_plane.catalog_history_test_support import CatalogRepository
from tests.control_plane.catalog_test_support import test_profile_compose, test_profile_marker
from tests.control_plane.git_https_server import git_http_server
from tests.control_plane.model_weight_test_support import add_desired_inference_service, inference_node_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

pytestmark = pytest.mark.asyncio

LIST = "/api/v1/model-catalog/deploy-profiles/revisions/list"
GITHUB = "0199e1a2-0000-7000-8000-0000000d4af7"
PUSHED = "0199e1a2-0000-7000-8000-00000000074e"
PROFILE = "gpu-a/model-x"


class _Harness:
    def __init__(self, client, sessions, repositories, commits, server, object_store) -> None:
        self.client = client
        self.sessions = sessions
        self.repositories = repositories
        self.commits = commits
        self.server = server
        self.object_store = object_store

    async def set_current_revision(self, model_catalog_id: str, commit: str) -> None:
        """Import the catalog at ``commit``, as an update to it (or a pin back to it) does."""
        await _import_at(self.sessions, self.object_store, model_catalog_id, commit)

    async def deploy_at(self, model_catalog_id: str, commit: str, *, removed: bool = False) -> str:
        """One service of PROFILE with one replica, recorded as deployed at ``commit``."""
        async with self.sessions() as database_session:
            inference_node_id = uuid.uuid4()
            database_session.add(inference_node_row(inference_node_id, display_name=f"gpu-{inference_node_id}"))
            await database_session.flush()
            service, replica = await add_desired_inference_service(
                database_session,
                inference_node_id,
                model_catalog_id=model_catalog_id,
                deploy_profile_path=PROFILE,
            )
            service.model_catalog_revision_id = commit
            if removed:
                replica.removal_requested_at = datetime.now(UTC)
            await database_session.commit()
            return service.inference_service_id


async def _import_at(sessions, object_store, model_catalog_id: str, commit: str) -> None:
    async with sessions() as database_session:
        await import_model_catalog_content(database_session, object_store, model_catalog_id, git_commit=commit)


@pytest.fixture
async def revisions(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    secret_key_file = tmp_path / "object_storage_secret_key"
    secret_key_file.write_text("___probe___-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_file))
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "revisions.sqlite")
    root = tmp_path / "walgit"
    with git_http_server(root, catalog_git_token()) as server:
        monkeypatch.setattr(settings, "catalog_git_url", f"http://127.0.0.1:{server.port}")
        repositories: dict[str, CatalogRepository] = {}
        commits: dict[str, str] = {}
        for catalog_id in (GITHUB, PUSHED):
            repository = CatalogRepository(root, tmp_path, catalog_id)
            commits_here = {
                "x1": repository.commit_files(
                    {
                        f"{PROFILE}/ai-deploy.yaml": test_profile_marker("model-x-1"),
                        f"{PROFILE}/compose.yaml": test_profile_compose(),
                    },
                    "feat(catalog): model-x: first",
                ),
                "x2": repository.commit(
                    f"{PROFILE}/ai-deploy.yaml",
                    test_profile_marker("model-x-2"),
                    "fix(catalog): drop shm_size from model-x (#79)",
                ),
                "readme": repository.commit("README.md", "words\n", "docs: readme"),
                "x3": repository.commit(
                    f"{PROFILE}/ai-deploy.yaml", test_profile_marker("model-x-3"), "Update model-x by hand"
                ),
            }
            repository.push()
            repositories[catalog_id] = repository
            if catalog_id == GITHUB:
                commits = commits_here
            else:
                commits.update({f"pushed-{name}": commit for name, commit in commits_here.items()})
        async with sessions() as database_session:
            for catalog_id, source in (
                (GITHUB, "https://github.com/acme/deployment-catalog.git"),
                (PUSHED, None),
            ):
                database_session.add(
                    ModelCatalogRow(
                        model_catalog_id=catalog_id,
                        source_location=source,
                        git_ref="main",
                        git_subdirectory=None,
                        retained_revisions=3,
                        enabled=True,
                        created_at=datetime.now(UTC),
                    )
                )
            await database_session.commit()
        object_store = MemoryDocumentObjectStore()
        model_catalog_built_states.use_object_store(object_store)
        await _import_at(sessions, object_store, GITHUB, commits["x3"])
        await _import_at(sessions, object_store, PUSHED, commits["pushed-x3"])

        async def override_get_session():
            async with sessions() as database_session:
                yield database_session

        from control_plane.main import fastapi_app

        fastapi_app.dependency_overrides[require_user] = lambda: account(
            "___probe___-admin", Role.ADMINISTRATOR, user_id=uuid.uuid4()
        )
        fastapi_app.dependency_overrides[get_session] = override_get_session
        fastapi_app.state.document_object_store = object_store
        try:
            async with AsyncClient(transport=ASGITransport(app=fastapi_app), base_url="http://test") as client:
                yield _Harness(client, sessions, repositories, commits, server, object_store)
        finally:
            fastapi_app.dependency_overrides.clear()
            await engine.dispose()


async def _list(harness: _Harness, model_catalog_id: str = GITHUB, deploy_profile_path: str = PROFILE, **query):
    return await harness.client.get(
        LIST, params={"model_catalog_id": model_catalog_id, "deploy_profile_path": deploy_profile_path, **query}
    )


async def test_the_revisions_of_a_profile_newest_first_with_their_parsed_subjects(revisions: _Harness):
    response = await _list(revisions)

    assert response.status_code == 200, response.text
    body = response.json()
    commits = revisions.commits
    assert [row["model_catalog_revision_id"] for row in body["revisions"]] == [
        commits["x3"],
        commits["x2"],
        commits["x1"],
    ]
    newest, fix, first = body["revisions"]
    assert newest["subject"] == "Update model-x by hand"
    assert (newest["change_type"], newest["text"], newest["pull_request_number"]) == (
        None,
        "Update model-x by hand",
        None,
    )
    assert (fix["change_type"], fix["scope"], fix["breaking"], fix["text"], fix["pull_request_number"]) == (
        "fix",
        None,
        False,
        "Drop shm_size from model-x",
        79,
    )
    assert (first["change_type"], first["text"]) == ("feat", "First")
    assert all(row["applied"] for row in body["revisions"])
    assert datetime.fromisoformat(first["committed_at"]).tzinfo is not None
    assert body["read_at_model_catalog_revision_id"] == commits["x3"]
    assert body["catalog_current_model_catalog_revision_id"] == commits["x3"]
    assert body["current_revision_id"] == commits["x3"]
    assert body["next_cursor"] is None


async def test_a_catalog_from_github_links_each_commit_its_pull_request_and_the_history(revisions: _Harness):
    body = (await _list(revisions)).json()

    repository = "https://github.com/acme/deployment-catalog"
    fix = body["revisions"][1]
    assert fix["commit_url"] == f"{repository}/commit/{revisions.commits['x2']}"
    assert fix["pull_request_url"] == f"{repository}/pull/79"
    assert body["revisions"][0]["pull_request_url"] is None
    assert body["history_url"] == f"{repository}/commits/main/{PROFILE}"


async def test_a_catalog_without_an_upstream_has_no_links(revisions: _Harness):
    body = (await _list(revisions, PUSHED)).json()

    assert [row["commit_url"] for row in body["revisions"]] == [None, None, None]
    assert [row["pull_request_url"] for row in body["revisions"]] == [None, None, None]
    assert body["revisions"][1]["pull_request_number"] == 79
    assert body["history_url"] is None


async def test_revisions_the_catalog_has_not_been_updated_to_are_listed_as_not_applied(revisions: _Harness):
    await revisions.set_current_revision(GITHUB, revisions.commits["readme"])

    body = (await _list(revisions)).json()

    assert [(row["model_catalog_revision_id"], row["applied"]) for row in body["revisions"]] == [
        (revisions.commits["x3"], False),
        (revisions.commits["x2"], True),
        (revisions.commits["x1"], True),
    ]
    assert body["read_at_model_catalog_revision_id"] == revisions.commits["x3"]
    assert body["catalog_current_model_catalog_revision_id"] == revisions.commits["readme"]
    assert body["current_revision_id"] == revisions.commits["x2"]


async def test_a_deployed_commit_is_shown_on_the_profile_revision_it_runs(revisions: _Harness):
    await revisions.deploy_at(GITHUB, revisions.commits["readme"])
    await revisions.deploy_at(GITHUB, revisions.commits["readme"])
    await revisions.deploy_at(GITHUB, revisions.commits["x3"])
    await revisions.deploy_at(GITHUB, "0" * 40)
    await revisions.deploy_at(GITHUB, revisions.commits["x1"], removed=True)
    await revisions.deploy_at(PUSHED, revisions.commits["pushed-x1"])

    body = (await _list(revisions)).json()

    assert sorted(body["deployed_revisions"], key=lambda entry: entry["model_catalog_revision_id"]) == sorted(
        [
            {"model_catalog_revision_id": revisions.commits["readme"], "shown_on_revision_id": revisions.commits["x2"]},
            {"model_catalog_revision_id": revisions.commits["x3"], "shown_on_revision_id": revisions.commits["x3"]},
            {"model_catalog_revision_id": "0" * 40, "shown_on_revision_id": None},
        ],
        key=lambda entry: entry["model_catalog_revision_id"],
    )


async def test_a_profile_nothing_runs_has_an_empty_list_of_deployed_revisions(revisions: _Harness):
    assert (await _list(revisions)).json()["deployed_revisions"] == []


async def test_an_account_that_cannot_read_inference_services_gets_the_history_without_deployments(
    revisions: _Harness,
):
    from control_plane.main import fastapi_app

    await revisions.deploy_at(GITHUB, revisions.commits["x3"])
    reader = account("___probe___-catalog-reader", Role.VIEWER, user_id=uuid.uuid4())
    reader = reader.model_copy(update={"permissions": [Permission.MODEL_CATALOG_READ.value]})
    fastapi_app.dependency_overrides[require_user] = lambda: reader

    response = await _list(revisions)

    assert response.status_code == 200, response.text
    assert response.json()["deployed_revisions"] is None
    assert len(response.json()["revisions"]) == 3


async def test_an_account_that_cannot_read_the_catalog_is_refused(revisions: _Harness):
    from control_plane.main import fastapi_app

    stranger = account("___probe___-stranger", Role.VIEWER, user_id=uuid.uuid4())
    stranger = stranger.model_copy(update={"permissions": [Permission.INFERENCE_SERVICES_READ.value]})
    fastapi_app.dependency_overrides[require_user] = lambda: stranger

    assert (await _list(revisions)).status_code == 403


async def test_the_list_pages_by_the_last_rows_commit(revisions: _Harness):
    first = (await _list(revisions, limit=2)).json()

    assert [row["model_catalog_revision_id"] for row in first["revisions"]] == [
        revisions.commits["x3"],
        revisions.commits["x2"],
    ]
    assert first["next_cursor"] == revisions.commits["x2"]

    second = (await _list(revisions, limit=2, cursor=first["next_cursor"])).json()

    assert [row["model_catalog_revision_id"] for row in second["revisions"]] == [revisions.commits["x1"]]
    assert second["next_cursor"] is None
    # What does not depend on the page is the same on every page.
    assert second["current_revision_id"] == revisions.commits["x3"]


async def test_a_cursor_that_is_no_row_of_the_list_is_refused(revisions: _Harness):
    response = await _list(revisions, cursor="f" * 40)

    assert response.status_code == 422
    assert "next_cursor" in response.json()["detail"]


async def test_a_profile_that_does_not_read_still_has_its_history(revisions: _Harness):
    repository = revisions.repositories[GITHUB]
    broken = repository.commit("gpu-a/model-broken/ai-deploy.yaml", "not: a profile\n", "feat: broken")
    repository.push()
    await revisions.set_current_revision(GITHUB, broken)

    response = await _list(revisions, deploy_profile_path="gpu-a/model-broken")

    assert response.status_code == 200, response.text
    assert [row["model_catalog_revision_id"] for row in response.json()["revisions"]] == [broken]


async def test_an_unknown_catalog_and_an_unknown_profile_are_not_found(revisions: _Harness):
    unknown_catalog = await _list(revisions, "0199e1a2-0000-7000-8000-00000000dead")
    unknown_profile = await _list(revisions, deploy_profile_path="gpu-a/model-nobody-has")

    assert unknown_catalog.status_code == 404
    assert unknown_profile.status_code == 404
    assert "gpu-a/model-nobody-has" in unknown_profile.json()["detail"]


async def test_a_git_server_that_does_not_answer_is_a_503_with_the_reason(
    revisions: _Harness, monkeypatch: pytest.MonkeyPatch
):
    monkeypatch.setattr(settings, "catalog_git_url", "http://127.0.0.1:9")

    response = await _list(revisions)

    assert response.status_code == 503
    assert "catalog git server" in response.json()["detail"]
