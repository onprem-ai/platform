"""A deploy profile's commit history, read from the catalog git server.

Against a real git server standing in for the catalog git server: the repository holds
real commits, a real merge, and a commit outside every profile, and the history is what
``git log`` on the profile's directory answers.
"""

import subprocess
from datetime import UTC, datetime
from pathlib import Path

import pytest

import control_plane.deploy_profile_revisions as deploy_profile_revisions
from control_plane.catalog_git import catalog_git_token
from control_plane.catalog_repository_files import _Scratch
from control_plane.config import settings
from control_plane.deploy_profile_revisions import (
    CatalogHistoryError,
    catalog_history,
    parse_commit_subject,
)
from control_plane.models import ModelCatalogRow
from tests.control_plane.git_https_server import git_http_server

CATALOG = "0199e1a2-0000-7000-8000-0000000d4af7"
SUBDIRECTORY_CATALOG = "0199e1a2-0000-7000-8000-00000000074e"


@pytest.mark.parametrize(
    ("subject", "profile", "expected"),
    [
        (
            "fix(catalog): drop shm_size from ten more profiles that do not use /dev/shm (#79)",
            "inkling-2-mini-nvfp4",
            ("fix", None, False, "Drop shm_size from ten more profiles that do not use /dev/shm", 79),
        ),
        (
            "feat(catalog): inkling-2-mini-nvfp4: host memory limit 20G",
            "inkling-2-mini-nvfp4",
            ("feat", None, False, "Host memory limit 20G", None),
        ),
        (
            "docs: story descriptions for all catalog models",
            "x",
            ("docs", None, False, "Story descriptions for all catalog models", None),
        ),
        ("feat(engine)!: new flag", "x", ("feat", "engine", True, "New flag", None)),
        ("feat(inkling-2-mini-nvfp4): logo", "inkling-2-mini-nvfp4", ("feat", None, False, "Logo", None)),
        ("Update README", "x", (None, None, False, "Update README", None)),
        ("vLLM 0.9 pin", "x", (None, None, False, "vLLM 0.9 pin", None)),
        ("FIX: upper case type", "x", ("fix", None, False, "Upper case type", None)),
    ],
)
def test_a_commit_subject_is_parsed_as_the_website_parses_it(subject, profile, expected):
    parsed = parse_commit_subject(subject, profile)

    assert parsed.subject == subject
    assert (
        parsed.change_type,
        parsed.scope,
        parsed.breaking,
        parsed.text,
        parsed.pull_request_number,
    ) == expected


def _git(directory: Path, *arguments: str) -> str:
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


def _commit(work: Path, path: str, content: str, subject: str) -> str:
    target = work / path
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(content, encoding="utf-8")
    _git(work, "add", "--all")
    _git(work, "commit", "--quiet", "-m", subject)
    return _git(work, "rev-parse", "HEAD")


class _Repository:
    """One catalog's repository on the test git server, with a working copy to commit in."""

    def __init__(self, root: Path, tmp_path: Path, model_catalog_id: str) -> None:
        self.bare = root / "catalogs" / f"{model_catalog_id}.git"
        subprocess.run(
            ["git", "init", "--quiet", "--bare", "--initial-branch", "main", str(self.bare)], check=True
        )
        self.work = tmp_path / f"work-{model_catalog_id}"
        subprocess.run(["git", "init", "--quiet", "--initial-branch", "main", str(self.work)], check=True)

    def commit(self, path: str, content: str, subject: str) -> str:
        return _commit(self.work, path, content, subject)

    def push(self) -> None:
        _git(self.work, "push", "--quiet", "--force", str(self.bare), "main:main")


def _row(model_catalog_id: str, current_revision: str | None, subdirectory: str | None = None) -> ModelCatalogRow:
    return ModelCatalogRow(
        model_catalog_id=model_catalog_id,
        source_location=None,
        git_ref="main",
        git_subdirectory=subdirectory,
        current_model_catalog_revision_id=current_revision,
        retained_revisions=3,
        enabled=True,
        created_at=datetime.now(UTC),
    )


@pytest.fixture
def git_server(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    secret_key_file = tmp_path / "object_storage_secret_key"
    secret_key_file.write_text("___probe___-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_file))
    deploy_profile_revisions.forget_catalog_histories()
    root = tmp_path / "walgit"
    with git_http_server(root, catalog_git_token()) as server:
        monkeypatch.setattr(settings, "catalog_git_url", f"http://127.0.0.1:{server.port}")
        yield root, server
    deploy_profile_revisions.forget_catalog_histories()


@pytest.fixture
def history_repository(git_server, tmp_path: Path):
    """model-x changed twice, then a README-only commit, then a merged branch that
    changed model-y, then model-x once more."""
    root, _server = git_server
    repository = _Repository(root, tmp_path, CATALOG)
    commits = {
        "x1": repository.commit("gpu-a/model-x/ai-deploy.yaml", "one\n", "feat(catalog): model-x: first"),
        "x2": repository.commit("gpu-a/model-x/compose.yaml", "two\n", "fix(catalog): model-x: second (#7)"),
        "readme": repository.commit("README.md", "words\n", "docs: readme"),
    }
    _git(repository.work, "checkout", "--quiet", "-b", "side")
    commits["y1"] = repository.commit("gpu-a/model-y/ai-deploy.yaml", "y\n", "feat(catalog): model-y: first")
    _git(repository.work, "checkout", "--quiet", "main")
    _git(repository.work, "merge", "--quiet", "--no-ff", "-m", "Merge pull request #8 from side", "side")
    commits["merge"] = _git(repository.work, "rev-parse", "HEAD")
    commits["x3"] = repository.commit("gpu-a/model-x/ai-deploy.yaml", "three\n", "feat(catalog): model-x: third")
    repository.push()
    return repository, commits


@pytest.mark.asyncio
async def test_a_profiles_history_is_the_commits_that_changed_its_directory(history_repository):
    _repository, commits = history_repository

    history = await catalog_history(_row(CATALOG, commits["x3"]))

    rows = history.commits_of("gpu-a/model-x")
    assert [row.model_catalog_revision_id for row in rows] == [commits["x3"], commits["x2"], commits["x1"]]
    assert [row.subject for row in rows] == [
        "feat(catalog): model-x: third",
        "fix(catalog): model-x: second (#7)",
        "feat(catalog): model-x: first",
    ]
    assert all(row.applied for row in rows)
    assert all(row.committed_at.tzinfo is not None for row in rows)
    assert history.branch_head == commits["x3"]
    assert history.current_revision_id == commits["x3"]


@pytest.mark.asyncio
async def test_a_merge_commit_is_not_a_revision_and_the_merged_commit_is(history_repository):
    _repository, commits = history_repository

    history = await catalog_history(_row(CATALOG, commits["x3"]))

    assert [row.model_catalog_revision_id for row in history.commits_of("gpu-a/model-y")] == [commits["y1"]]


@pytest.mark.asyncio
async def test_a_directory_no_commit_changed_has_no_history(history_repository):
    _repository, commits = history_repository

    history = await catalog_history(_row(CATALOG, commits["x3"]))

    assert history.commits_of("gpu-a/model-z") == []
    # A directory whose name another one starts with is not that directory.
    assert history.commits_of("gpu-a/model") == []


@pytest.mark.asyncio
async def test_commits_the_catalog_has_not_been_updated_to_are_available_not_applied(history_repository):
    _repository, commits = history_repository

    history = await catalog_history(_row(CATALOG, commits["readme"]))

    rows = history.commits_of("gpu-a/model-x")
    assert [(row.model_catalog_revision_id, row.applied) for row in rows] == [
        (commits["x3"], False),
        (commits["x2"], True),
        (commits["x1"], True),
    ]
    assert history.is_applied(commits["x2"]) is True
    assert history.is_applied(commits["readme"]) is True
    assert history.is_applied(commits["x3"]) is False
    assert history.branch_head == commits["x3"]
    assert history.current_revision_id == commits["readme"]


@pytest.mark.asyncio
async def test_a_service_is_shown_on_the_newest_profile_commit_at_or_before_its_own(history_repository):
    _repository, commits = history_repository

    history = await catalog_history(_row(CATALOG, commits["x3"]))

    assert history.shown_on("gpu-a/model-x", commits["readme"]) == commits["x2"]
    assert history.shown_on("gpu-a/model-x", commits["merge"]) == commits["x2"]
    assert history.shown_on("gpu-a/model-x", commits["x3"]) == commits["x3"]
    assert history.shown_on("gpu-a/model-x", commits["x1"]) == commits["x1"]
    # model-y did not exist at x2: nothing to show it on.
    assert history.shown_on("gpu-a/model-y", commits["x2"]) is None


@pytest.mark.asyncio
async def test_a_commit_the_repository_does_not_hold_is_neither_applied_nor_shown(history_repository):
    _repository, commits = history_repository

    history = await catalog_history(_row(CATALOG, commits["x3"]))

    assert history.is_applied("0" * 40) is False
    assert history.shown_on("gpu-a/model-x", "0" * 40) is None


@pytest.mark.asyncio
async def test_the_history_is_fetched_once_per_branch_head_and_current_revision(
    history_repository, monkeypatch: pytest.MonkeyPatch
):
    repository, commits = history_repository
    fetches: list[str] = []
    fetch_history = _Scratch.fetch_history

    async def counted(self, commit: str) -> None:
        fetches.append(commit)
        await fetch_history(self, commit)

    monkeypatch.setattr(_Scratch, "fetch_history", counted)

    first = await catalog_history(_row(CATALOG, commits["x3"]))
    second = await catalog_history(_row(CATALOG, commits["x3"]))
    assert second is first
    assert fetches == [commits["x3"]]

    newer = repository.commit("gpu-a/model-x/ai-deploy.yaml", "four\n", "fix(catalog): model-x: fourth")
    repository.push()
    third = await catalog_history(_row(CATALOG, commits["x3"]))
    assert third.branch_head == newer
    assert fetches == [commits["x3"], newer]


@pytest.mark.asyncio
async def test_a_rewritten_branch_gives_the_history_of_the_current_revision_alone(history_repository):
    repository, commits = history_repository
    # The branch is rewritten to a history that does not contain the current revision;
    # the current revision is still in the repository under another ref.
    _git(repository.work, "push", "--quiet", str(repository.bare), f"{commits['x3']}:refs/heads/kept")
    _git(repository.work, "checkout", "--quiet", "--orphan", "rewritten")
    rewritten = repository.commit("gpu-a/model-x/ai-deploy.yaml", "other\n", "feat(catalog): model-x: rewritten")
    _git(repository.work, "push", "--quiet", "--force", str(repository.bare), "rewritten:main")

    history = await catalog_history(_row(CATALOG, commits["x3"]))

    rows = history.commits_of("gpu-a/model-x")
    assert [row.model_catalog_revision_id for row in rows] == [commits["x3"], commits["x2"], commits["x1"]]
    assert all(row.applied for row in rows)
    assert history.is_applied(rewritten) is False


@pytest.mark.asyncio
async def test_a_catalog_in_a_subdirectory_is_read_by_the_path_from_the_repository_root(git_server, tmp_path: Path):
    root, _server = git_server
    repository = _Repository(root, tmp_path, SUBDIRECTORY_CATALOG)
    first = repository.commit("profiles/model-z/ai-deploy.yaml", "z\n", "feat: model-z")
    repository.commit("elsewhere/model-z/ai-deploy.yaml", "no\n", "feat: not the catalog")
    repository.push()
    head = _git(repository.work, "rev-parse", "HEAD")

    history = await catalog_history(_row(SUBDIRECTORY_CATALOG, head, subdirectory="profiles"))

    assert [row.model_catalog_revision_id for row in history.commits_of("profiles/model-z")] == [first]


@pytest.mark.asyncio
async def test_a_git_server_that_does_not_answer_is_the_reason_not_an_empty_history(
    git_server, monkeypatch: pytest.MonkeyPatch
):
    monkeypatch.setattr(settings, "catalog_git_url", "http://127.0.0.1:9")

    with pytest.raises(CatalogHistoryError) as refused:
        await catalog_history(_row(CATALOG, "a" * 40))

    assert "catalog git server" in str(refused.value)


@pytest.mark.asyncio
async def test_a_catalog_that_was_never_imported_has_no_history_to_read(git_server):
    with pytest.raises(CatalogHistoryError) as refused:
        await catalog_history(_row(CATALOG, None))

    assert "has not been imported yet" in str(refused.value)
