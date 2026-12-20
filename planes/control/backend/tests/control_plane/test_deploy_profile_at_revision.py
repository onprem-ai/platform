"""Loading a deploy profile at a named catalog revision: its directory's files at that
commit, read from the catalog git server, loaded the one way every profile is."""

import pytest

import control_plane.catalog_repository_files as catalog_repository_files
from control_plane.catalog import DeployProfileError, DeployProfileNotFoundError, load_ai_deploy_profile
from control_plane.catalog_repository_files import RepositoryFileChangeError, read_repository_directory
from control_plane.models import ModelCatalogRow
from tests.control_plane.catalog_history_test_support import (
    GITHUB,
    PROFILE,
    RevisionCatalogs,
    X1_MARKER,
    revision_catalogs,  # noqa: F401 -- the fixture
)
from tests.control_plane.catalog_test_support import test_profile_compose, test_profile_marker

pytestmark = pytest.mark.asyncio


async def _load(catalogs: RevisionCatalogs, revision: str | None, path: str = PROFILE, catalog: str = GITHUB):
    async with catalogs.sessions() as database_session:
        return await load_ai_deploy_profile(
            database_session, catalogs.object_store, catalog, path, model_catalog_revision_id=revision
        )


async def _row(catalogs: RevisionCatalogs, catalog: str = GITHUB) -> ModelCatalogRow:
    async with catalogs.sessions() as database_session:
        return await database_session.get(ModelCatalogRow, catalog)


async def test_a_directory_is_read_at_a_commit_by_paths_relative_to_it(revision_catalogs: RevisionCatalogs):
    files = await read_repository_directory(
        await _row(revision_catalogs), revision_catalogs.commits["x1"], PROFILE, max_total_bytes=1 << 20
    )

    assert files == {
        "ai-deploy.yaml": X1_MARKER.encode(),
        "compose.yaml": test_profile_compose().encode(),
    }


async def test_a_directory_the_commit_does_not_hold_is_refused_with_the_reason(revision_catalogs: RevisionCatalogs):
    with pytest.raises(RepositoryFileChangeError) as refused:
        await read_repository_directory(
            await _row(revision_catalogs), revision_catalogs.commits["x1"], "gpu-a/model-nobody", max_total_bytes=1 << 20
        )

    assert "gpu-a/model-nobody" in str(refused.value)
    assert revision_catalogs.commits["x1"] in str(refused.value)


async def test_a_directory_larger_than_the_bound_is_refused_before_its_files_are_read(
    revision_catalogs: RevisionCatalogs,
):
    with pytest.raises(RepositoryFileChangeError) as refused:
        await read_repository_directory(
            await _row(revision_catalogs), revision_catalogs.commits["x1"], PROFILE, max_total_bytes=10
        )

    assert "more than the 10" in str(refused.value)


async def test_a_profile_loads_as_an_older_revision_holds_it(revision_catalogs: RevisionCatalogs):
    commits = revision_catalogs.commits

    older = await _load(revision_catalogs, commits["x1"])
    current = await _load(revision_catalogs, None)

    assert older.marker_bytes == X1_MARKER.encode()
    assert older.model_catalog_revision_id == commits["x1"]
    assert older.reference.model_catalog_revision_id == commits["x1"]
    assert older.reference.model_catalog_id == GITHUB
    assert older.reference.deploy_profile_path == PROFILE
    assert older.reference.deploy_profile_display_logo_url is None
    # The digests are of the content that was read: the older one differs from today's.
    assert older.reference.deploy_profile_digest == older.deployed_profile_snapshot_digest
    assert older.deployed_profile_snapshot_digest != current.deployed_profile_snapshot_digest
    assert older.profile_directory == current.profile_directory
    assert current.marker_bytes == test_profile_marker("model-x-3").encode()
    assert current.model_catalog_revision_id == commits["x3"]


async def test_an_applied_commit_that_did_not_change_the_profile_loads_what_it_held(
    revision_catalogs: RevisionCatalogs,
):
    loaded = await _load(revision_catalogs, revision_catalogs.commits["readme"])

    assert loaded.marker_bytes == test_profile_marker("model-x-2").encode()
    assert loaded.model_catalog_revision_id == revision_catalogs.commits["readme"]


async def test_the_catalogs_current_revision_is_read_from_its_stored_content_not_from_git(
    revision_catalogs: RevisionCatalogs, monkeypatch: pytest.MonkeyPatch
):
    async def never(*_arguments, **_keywords):
        raise AssertionError("the current revision must not be read from the catalog git server")

    monkeypatch.setattr(catalog_repository_files, "read_repository_directory", never)

    loaded = await _load(revision_catalogs, revision_catalogs.commits["x3"])

    assert loaded.marker_bytes == test_profile_marker("model-x-3").encode()


async def test_a_revision_the_catalog_has_not_been_updated_to_is_refused_naming_the_update(
    revision_catalogs: RevisionCatalogs,
):
    await revision_catalogs.set_current_revision(GITHUB, revision_catalogs.commits["readme"])

    with pytest.raises(DeployProfileError) as refused:
        await _load(revision_catalogs, revision_catalogs.commits["x3"])

    message = str(refused.value)
    assert "has not been updated to" in message
    assert "/api/v1/model-catalog/catalogs/fetch-updates" in message
    assert "/api/v1/model-catalog/deploy-profiles/revisions/list" in message


async def test_a_commit_the_repository_does_not_hold_is_refused(revision_catalogs: RevisionCatalogs):
    with pytest.raises(DeployProfileError) as refused:
        await _load(revision_catalogs, "0" * 40)

    assert "/api/v1/model-catalog/deploy-profiles/revisions/list" in str(refused.value)


async def test_a_revision_that_is_no_commit_id_is_refused(revision_catalogs: RevisionCatalogs):
    with pytest.raises(DeployProfileError) as refused:
        await _load(revision_catalogs, "main")

    assert "40" in str(refused.value)


async def test_a_revision_at_which_the_profile_did_not_exist_is_refused_with_the_reason(
    revision_catalogs: RevisionCatalogs,
):
    repository = revision_catalogs.repositories[GITHUB]
    newer = repository.commit_files(
        {
            "gpu-a/model-new/ai-deploy.yaml": test_profile_marker("model-new"),
            "gpu-a/model-new/compose.yaml": test_profile_compose(),
        },
        "feat(catalog): model-new",
    )
    repository.push()
    await revision_catalogs.set_current_revision(GITHUB, newer)

    with pytest.raises(DeployProfileError) as refused:
        await _load(revision_catalogs, revision_catalogs.commits["x1"], path="gpu-a/model-new")

    assert "gpu-a/model-new" in str(refused.value)
    assert revision_catalogs.commits["x1"] in str(refused.value)


async def test_a_revision_at_which_the_profile_does_not_read_is_refused_with_the_loaders_reason(
    revision_catalogs: RevisionCatalogs,
):
    repository = revision_catalogs.repositories[GITHUB]
    broken = repository.commit(f"{PROFILE}/ai-deploy.yaml", "not: a profile\n", "fix: break model-x")
    mended = repository.commit(f"{PROFILE}/ai-deploy.yaml", test_profile_marker("model-x-5"), "fix: mend model-x")
    repository.push()
    await revision_catalogs.set_current_revision(GITHUB, mended)

    with pytest.raises(DeployProfileError) as refused:
        await _load(revision_catalogs, broken)

    assert "cannot be read" in str(refused.value)
    assert broken in str(refused.value)


async def test_an_unknown_catalog_is_not_found_whatever_the_revision(revision_catalogs: RevisionCatalogs):
    with pytest.raises(DeployProfileNotFoundError):
        await _load(revision_catalogs, revision_catalogs.commits["x1"], catalog="0199e1a2-0000-7000-8000-00000000dead")


async def test_a_profile_the_catalog_no_longer_lists_is_not_found_at_an_older_revision(
    revision_catalogs: RevisionCatalogs,
):
    from tests.control_plane.catalog_history_test_support import git

    repository = revision_catalogs.repositories[GITHUB]
    held = repository.commit_files(
        {
            "gpu-a/model-gone/ai-deploy.yaml": test_profile_marker("model-gone"),
            "gpu-a/model-gone/compose.yaml": test_profile_compose(),
        },
        "feat(catalog): model-gone",
    )
    git(repository.work, "rm", "-r", "--quiet", "gpu-a/model-gone")
    git(repository.work, "commit", "--quiet", "-m", "feat(catalog): remove model-gone")
    removed = git(repository.work, "rev-parse", "HEAD")
    repository.push()
    await revision_catalogs.set_current_revision(GITHUB, removed)

    with pytest.raises(DeployProfileNotFoundError) as refused:
        await _load(revision_catalogs, held, path="gpu-a/model-gone")

    assert "gpu-a/model-gone" in str(refused.value)
    assert "does not list" in str(refused.value)


async def test_a_directory_the_catalog_does_not_list_is_not_found_at_a_revision(revision_catalogs: RevisionCatalogs):
    # "gpu-a" exists at the commit and is no profile: a path the catalog does not list
    # is refused before anything is read from git.
    with pytest.raises(DeployProfileNotFoundError):
        await _load(revision_catalogs, revision_catalogs.commits["x1"], path="gpu-a")


async def test_a_profile_that_is_invalid_today_loads_and_lists_its_files_at_an_older_revision(
    revision_catalogs: RevisionCatalogs,
):
    repository = revision_catalogs.repositories[GITHUB]
    broken = repository.commit(f"{PROFILE}/ai-deploy.yaml", "not: a profile\n", "fix: break model-x")
    repository.push()
    await revision_catalogs.set_current_revision(GITHUB, broken)
    x3 = revision_catalogs.commits["x3"]

    loaded = await _load(revision_catalogs, x3)
    listed = await revision_catalogs.client.get(
        "/api/v1/model-catalog/deploy-profiles/list-files",
        params={"model_catalog_id": GITHUB, "deploy_profile_path": PROFILE, "model_catalog_revision_id": x3},
    )
    read = await revision_catalogs.client.get(
        "/api/v1/model-catalog/deploy-profiles/read-file",
        params={
            "model_catalog_id": GITHUB,
            "deploy_profile_path": PROFILE,
            "path": "ai-deploy.yaml",
            "model_catalog_revision_id": x3,
        },
    )

    assert loaded.marker_bytes == test_profile_marker("model-x-3").encode()
    assert listed.status_code == 200, listed.text
    assert listed.json()["model_catalog_revision_id"] == x3
    assert {node["path"] for node in listed.json()["files"]} == {"ai-deploy.yaml", "compose.yaml"}
    assert read.status_code == 200, read.text
    assert read.json()["content"] == test_profile_marker("model-x-3")


async def test_a_profile_in_a_catalog_subdirectory_loads_at_an_older_revision(
    revision_catalogs: RevisionCatalogs, tmp_path
):
    from datetime import UTC, datetime

    from tests.control_plane.catalog_history_test_support import CatalogRepository, import_catalog_at

    catalog_id = "___probe___-subdirectory"
    root = revision_catalogs.repositories[GITHUB].bare.parent.parent
    repository = CatalogRepository(root, tmp_path, catalog_id)
    first = repository.commit_files(
        {
            f"catalog/{PROFILE}/ai-deploy.yaml": X1_MARKER,
            f"catalog/{PROFILE}/compose.yaml": test_profile_compose(),
        },
        "feat(catalog): model-x: first",
    )
    second = repository.commit(
        f"catalog/{PROFILE}/ai-deploy.yaml", test_profile_marker("model-x-2"), "fix(catalog): model-x: second"
    )
    repository.push()
    async with revision_catalogs.sessions() as database_session:
        database_session.add(
            ModelCatalogRow(
                model_catalog_id=catalog_id,
                source_location=None,
                git_ref="main",
                git_subdirectory="catalog",
                retained_revisions=3,
                enabled=True,
                created_at=datetime.now(UTC),
            )
        )
        await database_session.commit()
    await import_catalog_at(revision_catalogs.sessions, revision_catalogs.object_store, catalog_id, second)
    path = f"catalog/{PROFILE}"

    older = await _load(revision_catalogs, first, path=path, catalog=catalog_id)
    current = await _load(revision_catalogs, None, path=path, catalog=catalog_id)

    assert older.marker_bytes == X1_MARKER.encode()
    assert current.marker_bytes == test_profile_marker("model-x-2").encode()
    assert older.profile_directory == current.profile_directory
    assert older.reference.deploy_profile_path == path


async def test_a_profile_read_at_a_revision_is_read_from_git_once(
    revision_catalogs: RevisionCatalogs, monkeypatch: pytest.MonkeyPatch
):
    reads: list[str] = []
    real = catalog_repository_files.read_repository_directory

    async def counted(registry_row, commit, directory, **keywords):
        reads.append(commit)
        return await real(registry_row, commit, directory, **keywords)

    monkeypatch.setattr(catalog_repository_files, "read_repository_directory", counted)
    x1 = revision_catalogs.commits["x1"]

    first = await _load(revision_catalogs, x1)
    second = await _load(revision_catalogs, x1)

    assert reads == [x1]
    assert first.marker_bytes == second.marker_bytes == X1_MARKER.encode()


async def test_a_history_read_that_fails_for_any_reason_is_read_again_by_the_next_caller(
    revision_catalogs: RevisionCatalogs, monkeypatch: pytest.MonkeyPatch
):
    import control_plane.deploy_profile_revisions as deploy_profile_revisions
    from control_plane.models import ModelCatalogRow
    from tests.control_plane.catalog_history_test_support import GITHUB as github_catalog

    async with revision_catalogs.sessions() as database_session:
        registry_row = await database_session.get(ModelCatalogRow, github_catalog)
    deploy_profile_revisions.forget_catalog_histories()
    real = deploy_profile_revisions._read_catalog_history

    async def no_space(*_arguments, **_keywords):
        raise OSError(28, "___probe___ no space left on device")

    monkeypatch.setattr(deploy_profile_revisions, "_read_catalog_history", no_space)
    with pytest.raises(OSError, match="___probe___ no space left"):
        await deploy_profile_revisions.catalog_history(registry_row)
    monkeypatch.setattr(deploy_profile_revisions, "_read_catalog_history", real)

    history = await deploy_profile_revisions.catalog_history(registry_row)

    assert history.is_applied(revision_catalogs.commits["x1"])


async def test_a_commit_that_moves_a_file_is_read_without_the_contents_the_history_fetch_leaves_out(
    revision_catalogs: RevisionCatalogs,
):
    # A file removed and a like one added in one commit makes git compare contents to
    # detect a rename; the history is fetched without contents, so git must not ask.
    import control_plane.deploy_profile_revisions as deploy_profile_revisions
    from tests.control_plane.catalog_history_test_support import git

    repository = revision_catalogs.repositories[GITHUB]
    notes = "\n".join(f"line {number} of the notes" for number in range(40)) + "\n"
    repository.commit(f"{PROFILE}/container-files/notes.txt", notes, "feat(catalog): model-x: notes")
    git(repository.work, "mv", f"{PROFILE}/container-files/notes.txt", f"{PROFILE}/container-files/moved.txt")
    # Edited as well as moved: only comparing the two contents can call it a rename.
    (repository.work / PROFILE / "container-files" / "moved.txt").write_text(notes + "one more line\n", encoding="utf-8")
    git(repository.work, "add", "--all")
    git(repository.work, "commit", "--quiet", "-m", "refactor(catalog): model-x: move the notes")
    moved = git(repository.work, "rev-parse", "HEAD")
    repository.push()
    await revision_catalogs.set_current_revision(GITHUB, moved)

    history = await deploy_profile_revisions.catalog_history(await _row(revision_catalogs))

    assert history.commits_of(PROFILE)[0].model_catalog_revision_id == moved


async def test_a_child_commit_is_listed_before_its_parent_whatever_their_clocks_say(
    revision_catalogs: RevisionCatalogs,
):
    # A parent dated after its child, reached first through another branch: by date
    # alone the parent would be listed as the newer revision of the profile.
    import subprocess

    import control_plane.deploy_profile_revisions as deploy_profile_revisions
    from tests.control_plane.catalog_history_test_support import git

    repository = revision_catalogs.repositories[GITHUB]
    work = repository.work

    def commit_dated(date: str, subject: str) -> str:
        subprocess.run(
            ["git", "-C", str(work), "commit", "--quiet", "-m", subject],
            check=True,
            env={
                "GIT_AUTHOR_NAME": "___probe___",
                "GIT_AUTHOR_EMAIL": "probe@example.invalid",
                "GIT_COMMITTER_NAME": "___probe___",
                "GIT_COMMITTER_EMAIL": "probe@example.invalid",
                "GIT_AUTHOR_DATE": date,
                "GIT_COMMITTER_DATE": date,
                "PATH": "/usr/bin:/bin:/usr/local/bin",
                "HOME": str(work),
            },
        )
        return git(work, "rev-parse", "HEAD")

    marker = work / PROFILE / "ai-deploy.yaml"
    marker.write_text(test_profile_marker("model-x-parent"), encoding="utf-8")
    git(work, "add", "--all")
    parent = commit_dated("2030-01-01T00:00:00+00:00", "feat(catalog): model-x: parent with a late clock")
    git(work, "checkout", "--quiet", "-b", "side")
    marker.write_text(test_profile_marker("model-x-child"), encoding="utf-8")
    git(work, "add", "--all")
    child = commit_dated("2000-01-01T00:00:00+00:00", "feat(catalog): model-x: child with an early clock")
    git(work, "checkout", "--quiet", "main")
    (work / "README.md").write_text("other words\n", encoding="utf-8")
    git(work, "add", "--all")
    commit_dated("2020-01-01T00:00:00+00:00", "docs: readme again")
    git(work, "merge", "--quiet", "--no-ff", "-m", "Merge side", "side")
    merged = git(work, "rev-parse", "HEAD")
    repository.push()
    await revision_catalogs.set_current_revision(GITHUB, merged)

    history = await deploy_profile_revisions.catalog_history(await _row(revision_catalogs))

    listed = [commit.model_catalog_revision_id for commit in history.commits_of(PROFILE)]
    assert listed.index(child) < listed.index(parent)
    assert history.shown_on(PROFILE, merged) == child


async def test_a_refusal_at_a_revision_is_laid_out_in_keyword_lines_with_the_place_in_the_ui(
    revision_catalogs: RevisionCatalogs,
):
    await revision_catalogs.set_current_revision(GITHUB, revision_catalogs.commits["readme"])

    with pytest.raises(DeployProfileError) as not_applied:
        await _load(revision_catalogs, revision_catalogs.commits["x3"])
    with pytest.raises(DeployProfileError) as no_commit_id:
        await _load(revision_catalogs, "main")

    for refused in (not_applied, no_commit_id):
        lines = str(refused.value).splitlines()
        assert any(line.startswith("Cause: ") for line in lines), lines
        assert "Fix:" in lines, lines
        assert any(line.startswith("1. ") for line in lines), lines
        assert "Revisions" in str(refused.value)
    assert "Update catalog" in str(not_applied.value)
    assert len(str(not_applied.value)) < 1000
