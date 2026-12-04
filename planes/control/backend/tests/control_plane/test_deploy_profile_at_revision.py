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
        "ai-deploy.yaml": test_profile_marker("model-x-1").encode(),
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

    assert older.marker_bytes == test_profile_marker("model-x-1").encode()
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
