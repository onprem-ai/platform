"""Each catalog's repository on the catalog git server (walgit, the catalog-git service).

Every catalog is a git repository there, ``catalogs/<model_catalog_id>``, and the import
reads only that repository: the control plane itself never fetches from the network.
What fills the repository depends on the catalog:

- **No upstream:** people push to it (``control_plane.catalog_git_server``).
- **An upstream at a branch:** the catalog git server follows it on its own, a
  fast-forward copy of ``refs/heads/<branch>`` every follow interval, set through the
  repository's settings (``[upstream] git`` and ``follow``).
- **An upstream at a tag or a full commit:** nothing moves, so the control plane copies
  that one commit into the repository's ``main`` once (``git fetch`` from the upstream,
  ``git push`` to the catalog git server) and the catalog follows ``main`` there.

``ensure_catalog_repository`` brings a repository in line with its catalog row; it is
idempotent, run when a catalog is added or its upstream changes, and at start for every
catalog. The branch the import reads in the catalog's own repository is
``imported_branch``.
"""

import tempfile
from pathlib import Path

import httpx

from control_plane.catalog_git import (
    GIT_COMMIT_PATTERN,
    GitCatalogError,
    _run_git,
    _trusted_certificate_authorities,
    catalog_git_repository,
    repository_catalog_id,
    catalog_git_token,
    validate_git_ref,
    validate_git_repository_url,
)
from control_plane.config import settings
from control_plane.models import ModelCatalogRow
from control_plane.outbound_http import AsyncHttpClient, internal_service_http_client

#: The catalog repositories' namespace on the catalog git server.
CATALOG_REPOSITORY_OWNER = "catalogs"
#: The branch of a catalog's own repository a pinned upstream commit is copied to.
PINNED_BRANCH = "main"


def catalog_git_transport() -> httpx.AsyncBaseTransport | None:
    """The transport to the catalog git server: the network, unless a test replaces it."""
    return None


async def _client() -> AsyncHttpClient:
    """The client to the catalog git server, one of the control plane's own services
    (``settings.catalog_git_url``): never through the operator's proxy. The
    transport stays the seam a test replaces (``catalog_git_transport``)."""
    return await internal_service_http_client(
        base_url=settings.catalog_git_url,
        transport=catalog_git_transport(),
        timeout=httpx.Timeout(30.0),
        headers={"authorization": "Bearer " + catalog_git_token()},
    )


def follows_a_branch(registry_row: ModelCatalogRow) -> bool:
    """Whether the catalog's upstream ref moves (a branch the catalog git server
    follows), as opposed to a tag or a full commit, which are copied once."""
    return registry_row.source_location is not None and GIT_COMMIT_PATTERN.match(registry_row.git_ref) is None and not registry_row.git_ref.startswith("refs/tags/")


def imported_branch(registry_row: ModelCatalogRow) -> str:
    """The branch of the catalog's own repository the import reads: the followed or
    pushed branch, or ``main`` for a copied tag or commit."""
    if registry_row.source_location is None or follows_a_branch(registry_row):
        return registry_row.git_ref.removeprefix("refs/heads/")
    return PINNED_BRANCH


async def _request(method: str, path: str, what: str, **kwargs) -> httpx.Response:
    async with await _client() as client:
        try:
            return await client.request(method, path, **kwargs)
        except httpx.HTTPError as exc:
            raise GitCatalogError(
                f"The control plane's catalog git server does not answer while {what} "
                f"({type(exc).__name__}: {exc}). Check that the control plane's services all "
                "run (sudo onprem-ai-ctl status), then try again."
            ) from exc


def _refused(answer: httpx.Response, what: str) -> GitCatalogError:
    return GitCatalogError(
        f"The control plane's catalog git server refused {what} (HTTP {answer.status_code}): "
        f"{answer.text[:500]}"
    )


async def ensure_catalog_repository(registry_row: ModelCatalogRow) -> None:
    """Bring the catalog's repository on the catalog git server in line with its row:
    made when missing, following its upstream branch, or holding its pinned upstream
    commit, or neither when it has no upstream. Raises ``GitCatalogError`` with the
    complete reason. A draft has no repository of its own (it is a branch of its
    catalog's), so there is nothing to set up for it."""
    if registry_row.draft_of_model_catalog_id is not None:
        return
    model_catalog_id = registry_row.model_catalog_id
    repository = f"/{CATALOG_REPOSITORY_OWNER}/{model_catalog_id}"
    made = await _request("PUT", repository, "making the catalog's repository")
    if made.status_code not in (201, 409):
        raise _refused(made, "to make the catalog's repository")
    if follows_a_branch(registry_row):
        assert registry_row.source_location is not None
        validate_git_repository_url(registry_row.source_location)
        validate_git_ref(registry_row.git_ref)
        branch = registry_row.git_ref.removeprefix("refs/heads/")
        document = (
            "[upstream]\n"
            f'git = "{registry_row.source_location}"\n'
            f'follow = ["refs/heads/{branch}"]\n'
        )
        answer = await _request(
            "PUT",
            f"{repository}/api/settings",
            "setting the catalog's upstream",
            content=document,
            headers={"content-type": "application/toml"},
            params={"message": f"follow {registry_row.source_location} {branch}"},
        )
        if answer.status_code != 200:
            raise _refused(answer, "the catalog's upstream")
        return
    # No upstream, or one pinned to a tag or a commit: nothing is followed.
    cleared = await _request("DELETE", f"{repository}/api/settings", "clearing the catalog's upstream")
    if cleared.status_code != 200:
        raise _refused(cleared, "to clear the catalog's upstream")
    if registry_row.source_location is not None:
        await _copy_pinned_commit(registry_row)


async def _copy_pinned_commit(registry_row: ModelCatalogRow) -> None:
    """Copy the one commit a tag or full commit names upstream into the catalog's own
    repository, as its ``main``: fetched from the upstream, pushed to the catalog git
    server. Forced: the pin is the catalog's whole content."""
    from control_plane.catalog_git import resolve_git_commit

    assert registry_row.source_location is not None
    commit = await resolve_git_commit(
        registry_row.source_location,
        registry_row.git_ref,
        timeout_seconds=settings.catalog_git_timeout_seconds,
    )
    own = catalog_git_repository(repository_catalog_id(registry_row))
    with tempfile.TemporaryDirectory(prefix="catalog-pin-") as scratch_name:
        scratch = Path(scratch_name)
        home = scratch / "home"
        home.mkdir()
        checkout = scratch / "repository"
        trusted = await _trusted_certificate_authorities(scratch)
        timeout = settings.catalog_git_timeout_seconds
        await _run_git(
            ["init", "--quiet", "--bare", "--", str(checkout)],
            cwd=scratch, home=home, timeout_seconds=timeout, what="preparing the copy",
            trusted_certificate_authorities=trusted,
        )
        await _run_git(
            ["-C", str(checkout), "fetch", "--quiet", "--no-tags", "--", registry_row.source_location, commit],
            cwd=scratch, home=home, timeout_seconds=timeout, what=f"fetching commit {commit}",
            trusted_certificate_authorities=trusted,
        )
        await _run_git(
            ["-C", str(checkout), "push", "--quiet", "--force", "--", own.repository_url, f"{commit}:refs/heads/{PINNED_BRANCH}"],
            cwd=scratch, home=home, timeout_seconds=timeout, what=f"copying commit {commit} to the catalog's repository",
            trusted_certificate_authorities=trusted, catalog_git_server=own,
        )
