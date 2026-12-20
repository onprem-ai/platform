"""A catalog's repository with real commits on the test catalog git server, for the
tests of a deploy profile's revisions."""

import subprocess
import uuid
from datetime import UTC, datetime
from pathlib import Path

import pytest
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.catalog import forget_profile_files_at_revisions
from control_plane.catalog_git import catalog_git_token
from control_plane.catalog_import import import_model_catalog_content
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.deploy_profile_revisions import forget_catalog_histories
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.model_catalog_built_state import model_catalog_built_states
from control_plane.models import ModelCatalogRow
from control_plane.permissions import Role
from tests.control_plane.accounts import account
from tests.control_plane.catalog_test_support import test_profile_compose, test_profile_marker
from tests.control_plane.git_https_server import git_http_server
from tests.control_plane.model_weight_test_support import add_desired_inference_service, inference_node_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

#: A catalog that follows a repository on github.com, and one without an upstream. Both
#: hold the same four commits: model-x changed (x1), changed again (x2), a commit that
#: changed only the README (readme), model-x changed once more (x3). The second
#: catalog's commits are named ``pushed-x1`` and so on.
GITHUB = "0199e1a2-0000-7000-8000-0000000d4af7"
PUSHED = "0199e1a2-0000-7000-8000-00000000074e"
PROFILE = "gpu-a/model-x"
#: What x1 holds of model-x: the test profile, booking 4 GiB on its GPU where every
#: later revision books 8 GiB.
X1_MEMORY_BYTES_PER_DEVICE = 4294967296
X1_MARKER = test_profile_marker("model-x-1").replace(
    "memory_bytes_per_device: 8589934592", f"memory_bytes_per_device: {X1_MEMORY_BYTES_PER_DEVICE}"
)
assert X1_MARKER != test_profile_marker("model-x-1")


def git(directory: Path, *arguments: str) -> str:
    """One git call in ``directory`` with a fixed identity; its standard output."""
    return subprocess.run(
        ["git", "-C", str(directory), *arguments],
        check=True,
        capture_output=True,
        text=True,
        env={
            "GIT_AUTHOR_NAME": "___probe___",
            "GIT_AUTHOR_EMAIL": "probe@example.invalid",
            "GIT_COMMITTER_NAME": "___probe___",
            "GIT_COMMITTER_EMAIL": "probe@example.invalid",
            "PATH": "/usr/bin:/bin:/usr/local/bin",
            "HOME": str(directory),
        },
    ).stdout.strip()


class CatalogRepository:
    """One catalog's repository on the test git server (``root`` is what the server
    serves), with a working copy to commit in. Nothing reaches the server before
    ``push``."""

    def __init__(self, root: Path, tmp_path: Path, model_catalog_id: str) -> None:
        self.bare = root / "catalogs" / f"{model_catalog_id}.git"
        subprocess.run(
            ["git", "init", "--quiet", "--bare", "--initial-branch", "main", str(self.bare)], check=True
        )
        # As the catalog git server: a fetch may leave file contents out, so a history
        # read here holds no contents either, as in a deployment.
        subprocess.run(["git", "-C", str(self.bare), "config", "uploadpack.allowFilter", "true"], check=True)
        self.work = tmp_path / f"work-{model_catalog_id}"
        subprocess.run(["git", "init", "--quiet", "--initial-branch", "main", str(self.work)], check=True)

    def commit(self, path: str, content: str, subject: str) -> str:
        return self.commit_files({path: content}, subject)

    def commit_files(self, files: dict[str, str], subject: str) -> str:
        """One commit that writes every named file; the new commit's id."""
        for path, content in files.items():
            target = self.work / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(content, encoding="utf-8")
        git(self.work, "add", "--all")
        git(self.work, "commit", "--quiet", "-m", subject)
        return git(self.work, "rev-parse", "HEAD")

    def push(self) -> None:
        git(self.work, "push", "--quiet", "--force", str(self.bare), "main:main")


class RevisionCatalogs:
    def __init__(self, client, sessions, repositories, commits, server, object_store) -> None:
        self.client = client
        self.sessions = sessions
        self.repositories = repositories
        self.commits = commits
        self.server = server
        self.object_store = object_store

    async def set_current_revision(self, model_catalog_id: str, commit: str) -> None:
        """Import the catalog at ``commit``, as an update to it (or a pin back to it) does."""
        await import_catalog_at(self.sessions, self.object_store, model_catalog_id, commit)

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


async def import_catalog_at(sessions, object_store, model_catalog_id: str, commit: str) -> None:
    async with sessions() as database_session:
        await import_model_catalog_content(database_session, object_store, model_catalog_id, git_commit=commit)


@pytest.fixture
async def revision_catalogs(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    secret_key_file = tmp_path / "object_storage_secret_key"
    secret_key_file.write_text("___probe___-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_file))
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "revisions.sqlite")
    # Two tests may make the same commit ids in the same second: nothing read for
    # another test's repository is kept.
    forget_catalog_histories()
    forget_profile_files_at_revisions()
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
                        f"{PROFILE}/ai-deploy.yaml": X1_MARKER,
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
        await import_catalog_at(sessions, object_store, GITHUB, commits["x3"])
        await import_catalog_at(sessions, object_store, PUSHED, commits["pushed-x3"])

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
                yield RevisionCatalogs(client, sessions, repositories, commits, server, object_store)
        finally:
            fastapi_app.dependency_overrides.clear()
            await engine.dispose()
