"""Model catalogs: the routes an operator manages them with
(``/api/v1/model-catalog/catalogs``), and the views those routes and the live channel
answer.

A model catalog is a git repository of deploy profiles on the catalog git server, which
may follow an upstream repository (``control_plane.catalog_repositories``). A catalog's
id is a UUID the control plane generates; its optional ``name`` is the short name a
person chooses. No catalog is special: the official one is added when the control plane
is installed, and is removed like any other. Whether a catalog is official is decided
from its repository's address alone (``is_official_repository``).

The import lives in ``control_plane.catalog_import``, update checks in
``control_plane.catalog_update_checks``. Every change to a catalog needs
``model-catalog:write``, a privileged permission: a catalog's compose files decide what
runs on the inference nodes, so a control plane API key reaches it only when its scopes
name it.
"""


import asyncio
from urllib.parse import urlsplit
import logging
import uuid
from datetime import UTC, datetime
from http import HTTPStatus
from typing import Any

from fastapi import APIRouter, Depends, HTTPException, Query, Request, Response, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import delete, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.catalog_repositories import ensure_catalog_repository
from control_plane.catalog_git import (
    GitCatalogError,
    fetch_git_commit_files,
    resolve_git_commit,
    validate_git_ref,
    validate_git_repository_url,
    validate_git_subdirectory,
)
from control_plane.config import settings
from control_plane.control_plane_addresses import browser_origin_url
from control_plane.database import get_session
from control_plane.document_object_store import (
    document_object_store_of,
    model_catalog_prefix,
)
from control_plane.models import (
    ModelCatalogRevisionRow,
    ModelCatalogRow,
    UserRow,
)
from control_plane.schemas import User
from control_plane.wait_for_change import (
    StateNow,
    WaitedState,
    WaitForChangeRequest,
    wait_for_change,
)
from control_plane.admin_ui import admin_ui

from control_plane.catalog_import import (
    MAX_CATALOG_FILE_BYTES,
    MAX_CATALOG_FILE_COUNT,
    MAX_CATALOG_TOTAL_BYTES,
    MODEL_CATALOG_NAME_PATTERN,
    ModelCatalogError,
    ModelCatalogNotFoundError,
    _announce_model_catalog_inventory,
    _parse_catalog_files,
    _refuse_reserved_paths,
    _require_registry_row,
    model_catalog_import_in_progress,
    start_model_catalog_fetch,
)
from control_plane.catalog_update_checks import (
    CHECK_ALL_UPDATES_MIN_AGE_SECONDS,
    FETCH_UPDATES_WAIT_SECONDS,
    WAIT_FOR_IMPORT_STEP,
    check_every_model_catalog_for_updates,
    check_model_catalog_for_updates,
    wait_for_model_catalog_import,
)

logger = logging.getLogger("uvicorn.error")


logger = logging.getLogger("uvicorn.error")


router = APIRouter(prefix="/api/v1/model-catalog/catalogs", tags=["model-catalog"])


_NAME_DESCRIPTION = (
    "An optional short name for the catalog, unique among the catalogs: lowercase "
    "letters, digits and single hyphens, at most 64 characters, for example "
    "'acme-models'. Shown instead of the id wherever the catalog is named."
)


_REPOSITORY_DESCRIPTION = (
    "The https:// address of an upstream git repository the catalog follows, for "
    "example https://10.0.4.12/acme/catalog.git, without a user name or password: its "
    "commits are fetched, and pushes to the catalog are refused. Omit it for a catalog "
    "without an upstream: its repository lives only on the control plane, and you change "
    "it by git push to the clone URL (GET /api/v1/model-catalog/catalogs/git-access)."
)


_GIT_REF_DESCRIPTION = (
    "The branch, tag, or full 40-character commit the catalog follows, for example "
    "'main'. Updates are checked against it."
)


_RETAINED_DESCRIPTION = (
    "How many imported revisions of the catalog to keep (1 to 100); older revision "
    "records are pruned after each import, never the current one."
)


class ModelCatalogAddRequest(BaseModel):
    """Add one model catalog: a git repository on the control plane, following an
    upstream repository or not. The control plane gives it an id (a UUID); a catalog
    with an upstream is imported at once, one without waits for its first push."""

    model_config = ConfigDict(extra="forbid", strict=True)

    name: str | None = Field(default=None, min_length=1, max_length=64, description=_NAME_DESCRIPTION)
    source_location: str | None = Field(
        default=None, min_length=1, max_length=2048, description=_REPOSITORY_DESCRIPTION
    )
    git_ref: str = Field(default="main", min_length=1, max_length=255, description=_GIT_REF_DESCRIPTION)
    git_subdirectory: str | None = Field(
        default=None,
        min_length=1,
        max_length=1024,
        description=(
            "The directory inside the repository that is the catalog's root, written from "
            "the repository's root, for example 'nvidia-rtx-pro-6000-blackwell'. Only the deploy "
            "profiles "
            "below it are imported, and their ids are their paths relative to it "
            "('nvidia-rtx-pro-6000-blackwell/gemma' lists as 'gemma'), so one repository can be "
            "added "
            "several times, each with its own git_ref and git_subdirectory. A directory "
            "the commit does not hold fails the import. Omit for the whole repository. It "
            "cannot be changed later."
        ),
    )
    credential_secret_file: str | None = Field(
        default=None,
        max_length=1024,
        description=(
            "Path of the file holding the credential for the repository. Not supported "
            "yet: catalogs are fetched without sign-in, so leave it out."
        ),
    )
    retained_revisions: int = Field(default=3, ge=1, le=100, description=_RETAINED_DESCRIPTION)
    enabled: bool = Field(
        default=True,
        description="false to add the catalog disabled: its deploy profiles are not listed and nothing is imported.",
    )
    dry_run: bool = Field(
        default=False,
        description=(
            "true to read the repository without adding anything: the answer names the "
            "commit the git ref points at, how many deploy profiles it holds, and the "
            "ones that cannot be read with their reasons. A repository that cannot be "
            "read (a wrong address, ref or subdirectory) is refused with the reason, as "
            "the import would."
        ),
    )


class ModelCatalogUpdateRequest(BaseModel):
    """Change one catalog's settings. Every field left out keeps its value. A change of
    the upstream, the subdirectory or the branch is imported at once and replaces the
    catalog's deploy profiles; services deployed from it keep running from their own
    copy of their profile."""

    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str = Field(
        min_length=1,
        max_length=64,
        description="Id of the catalog to change, as listed by GET /api/v1/model-catalog/catalogs/list.",
    )
    name: str | None = Field(
        default=None,
        min_length=1,
        max_length=64,
        description=_NAME_DESCRIPTION + " Omit to keep the current name.",
    )
    remove_name: bool = Field(
        default=False,
        description="true to remove the catalog's name, so it is shown by its id. Refused together with name.",
    )
    source_location: str | None = Field(
        default=None,
        min_length=1,
        max_length=2048,
        description=_REPOSITORY_DESCRIPTION + " Omit to keep the current upstream.",
    )
    remove_upstream: bool = Field(
        default=False,
        description=(
            "true to stop following the upstream repository: the catalog's repository on "
            "the control plane then takes git pushes. Refused together with source_location."
        ),
    )
    git_subdirectory: str | None = Field(
        default=None,
        min_length=1,
        max_length=1024,
        description=(
            "The directory inside the repository that is the catalog's root. Omit to keep "
            "the current one."
        ),
    )
    whole_repository: bool = Field(
        default=False,
        description="true to use the whole repository instead of a subdirectory. Refused together with git_subdirectory.",
    )
    git_ref: str | None = Field(
        default=None,
        min_length=1,
        max_length=255,
        description=_GIT_REF_DESCRIPTION + " Omit to keep the current one; a change is imported at the next update.",
    )
    retained_revisions: int | None = Field(
        default=None, ge=1, le=100, description=_RETAINED_DESCRIPTION + " Omit to keep the current value."
    )
    enabled: bool | None = Field(
        default=None,
        description=(
            "true to enable the catalog (its deploy profiles are listed and an import "
            "starts), false to disable it. Omit to keep the current state."
        ),
    )


class ModelCatalogRemoveRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str = Field(
        min_length=1,
        max_length=64,
        description=(
            "Id of the model catalog to remove, as listed by GET "
            "/api/v1/model-catalog/catalogs/list."
        ),
    )


class ModelCatalogCheckAllUpdatesRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    force: bool = Field(
        default=False,
        description=(
            "Ask every enabled catalog's source, also one checked within the last 120 "
            "seconds. False (the default) skips those, so a page may call this every "
            "time it opens."
        ),
    )


class ModelCatalogFetchUpdatesRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str = Field(
        min_length=1,
        max_length=64,
        description=(
            "Id of the registered, enabled model catalog to check for new content, as "
            "listed by GET /api/v1/model-catalog/catalogs/list."
        ),
    )


async def model_catalog_views(database_session: AsyncSession) -> list[dict[str, Any]]:
    """Every registered catalog as the list endpoint and the live channel show it."""
    registry_rows = (
        (
            await database_session.execute(
                select(ModelCatalogRow).order_by(ModelCatalogRow.model_catalog_id)
            )
        )
        .scalars()
        .all()
    )
    counts: dict[tuple[str, str], tuple[int, int]] = {}
    if registry_rows:
        revision_rows = (
            (
                await database_session.execute(
                    select(ModelCatalogRevisionRow).where(
                        ModelCatalogRevisionRow.model_catalog_id.in_(
                            [row.model_catalog_id for row in registry_rows]
                        )
                    )
                )
            )
            .scalars()
            .all()
        )
        counts = {
            (row.model_catalog_id, row.model_catalog_revision_id): (
                row.deploy_profile_count,
                row.invalid_deploy_profile_count,
            )
            for row in revision_rows
        }
    views = [
        _view_of(
            row,
            *counts.get(
                (row.model_catalog_id, row.current_model_catalog_revision_id or ""), (0, 0)
            ),
        )
        for row in registry_rows
    ]
    # Official catalogs first, then by name (a catalog without one by its id); each
    # catalog's drafts right after it, by name.
    def catalog_order(view: dict[str, Any]) -> tuple[bool, bool, str]:
        return (
            not view["is_official"],
            view["name"] is None,
            str(view["name"] or view["model_catalog_id"]).lower(),
        )

    by_id = {view["model_catalog_id"]: view for view in views}
    views.sort(
        key=lambda view: (
            catalog_order(by_id.get(view["draft_of_model_catalog_id"] or "", view)),
            view["draft_of_model_catalog_id"] is not None,
            str(view["name"] or view["model_catalog_id"]).lower(),
        )
    )
    return views


class ModelCatalogView(BaseModel):
    """One registered model catalog as Configuration → Catalogs shows it: the list
    endpoint's item and the live channel's item, one model so both serialize it the
    same way (the live channel's JSON encoder knows no datetime)."""

    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    #: The optional short name; null when the catalog has none.
    name: str | None
    #: Set on a draft: the catalog it drafts for. A draft is listed right after its
    #: catalog; its git_ref is its branch (drafts/<name>) of that catalog's repository,
    #: and it is published with drafts/publish. Null on a catalog.
    draft_of_model_catalog_id: str | None
    #: The https:// address of the upstream repository the catalog follows; null for a
    #: catalog without an upstream, changed by git push to the control plane.
    source_location: str | None
    git_ref: str
    git_subdirectory: str | None
    enabled: bool
    #: Whether the catalog is an official OnPrem AI catalog: its repository is under
    #: https://github.com/onprem-ai/, or on onprem.ai or one of its subdomains, any port
    #: (``is_official_repository``). Decided from the address alone; nothing configures it.
    is_official: bool
    #: The credential's presence, never its value: the file is read only while a
    #: fetch runs and nothing stores what it holds.
    credential_configured: bool
    retained_revisions: int
    current_model_catalog_revision_id: str | None
    deploy_profile_count: int
    invalid_deploy_profile_count: int
    last_fetch_started_at: datetime | None
    last_fetch_finished_at: datetime | None
    last_fetch_status: str | None
    last_fetch_reason: str | None
    #: The newest revision the catalog's repository offers, as of available_checked_at;
    #: equal to current_model_catalog_revision_id when there is nothing to apply.
    available_model_catalog_revision_id: str | None
    available_checked_at: datetime | None
    #: Whether a newer revision than the current one is offered: the card's "Update
    #: available", decided here so the page computes nothing.
    update_available: bool
    last_check_status: str | None
    last_check_reason: str | None
    #: When the import running now began, on whichever control-plane backend instance
    #: runs it; null when none runs.
    import_started_at: datetime | None


#: The GitHub account whose repositories are OnPrem AI's own.
_OFFICIAL_GITHUB_ACCOUNT = "onprem-ai"


#: The domain whose hosts (and itself) serve OnPrem AI's own repositories.
_OFFICIAL_DOMAIN = "onprem.ai"


def is_official_repository(repository_url: str | None) -> bool:
    """Whether a catalog's repository is OnPrem AI's own: an https:// address under
    github.com/onprem-ai/, or on onprem.ai or any of its subdomains, any port. Hard-coded
    on purpose: it is a statement about who publishes the repository, not a setting."""
    if not repository_url:
        return False
    parsed = urlsplit(repository_url.strip())
    if parsed.scheme != "https" or parsed.hostname is None:
        return False
    host = parsed.hostname.lower().rstrip(".")
    if host == _OFFICIAL_DOMAIN or host.endswith("." + _OFFICIAL_DOMAIN):
        return True
    owner = parsed.path.strip("/").split("/", 1)[0].lower()
    return host == "github.com" and owner == _OFFICIAL_GITHUB_ACCOUNT


def _view_of(
    registry_row: ModelCatalogRow,
    deploy_profile_count: int,
    invalid_deploy_profile_count: int,
) -> dict[str, Any]:
    """One catalog's view in its JSON form, the shape the list endpoint and the live
    channel both send."""
    return ModelCatalogView(
        model_catalog_id=registry_row.model_catalog_id,
        name=registry_row.name,
        draft_of_model_catalog_id=registry_row.draft_of_model_catalog_id,
        source_location=registry_row.source_location,
        git_ref=registry_row.git_ref,
        git_subdirectory=registry_row.git_subdirectory,
        enabled=registry_row.enabled,
        is_official=is_official_repository(registry_row.source_location),
        credential_configured=registry_row.credential_secret_file is not None,
        retained_revisions=registry_row.retained_revisions,
        current_model_catalog_revision_id=registry_row.current_model_catalog_revision_id,
        deploy_profile_count=deploy_profile_count,
        invalid_deploy_profile_count=invalid_deploy_profile_count,
        last_fetch_started_at=registry_row.last_fetch_started_at,
        last_fetch_finished_at=registry_row.last_fetch_finished_at,
        last_fetch_status=registry_row.last_fetch_status,
        last_fetch_reason=registry_row.last_fetch_reason,
        available_model_catalog_revision_id=registry_row.available_model_catalog_revision_id,
        available_checked_at=registry_row.available_checked_at,
        update_available=(
            registry_row.available_model_catalog_revision_id is not None
            and registry_row.available_model_catalog_revision_id
            != registry_row.current_model_catalog_revision_id
        ),
        last_check_status=registry_row.last_check_status,
        last_check_reason=registry_row.last_check_reason,
        import_started_at=(
            registry_row.import_started_at
            if model_catalog_import_in_progress(registry_row, datetime.now(UTC))
            else None
        ),
    ).model_dump(mode="json")


async def _require_unused_name(
    database_session: AsyncSession, name: str, model_catalog_id: str | None
) -> None:
    """Refuse a name that is not in the name's form or that another catalog has."""
    if MODEL_CATALOG_NAME_PATTERN.match(name) is None:
        raise ModelCatalogError(
            f"The catalog name {name!r} cannot be used: it must be lowercase letters, "
            "digits, and single hyphens, starting and ending with a letter or digit, for "
            "example 'acme-models'."
        )
    holder = await database_session.scalar(
        select(ModelCatalogRow.model_catalog_id).where(ModelCatalogRow.name == name)
    )
    if holder is not None and holder != model_catalog_id:
        raise ModelCatalogError(
            f"Another catalog ({holder}) is named {name!r}. Choose another name, or "
            "leave the name out."
        )


def _validated_repository(add_request: ModelCatalogAddRequest) -> None:
    """Refuse a repository address, ref or subdirectory the import could not use."""
    if add_request.credential_secret_file is not None:
        raise ModelCatalogError(
            "Catalogs whose repository needs sign-in are not supported yet, so a "
            "credential file cannot be set. Make the repository readable without sign-in."
        )
    try:
        if add_request.source_location is not None:
            validate_git_repository_url(add_request.source_location)
        validate_git_ref(add_request.git_ref)
        if add_request.git_subdirectory is not None:
            validate_git_subdirectory(add_request.git_subdirectory)
    except GitCatalogError as error:
        raise ModelCatalogError(str(error)) from error


async def _current_revision_counts(
    database_session: AsyncSession, registry_row: ModelCatalogRow
) -> tuple[int, int]:
    """The current revision's profile counts, or zero before the first import."""
    if registry_row.current_model_catalog_revision_id is None:
        return 0, 0
    revision_row = (
        await database_session.execute(
            select(ModelCatalogRevisionRow).where(
                ModelCatalogRevisionRow.model_catalog_id
                == registry_row.model_catalog_id,
                ModelCatalogRevisionRow.model_catalog_revision_id
                == registry_row.current_model_catalog_revision_id,
            )
        )
    ).scalar_one_or_none()
    if revision_row is None:
        return 0, 0
    return (
        revision_row.deploy_profile_count,
        revision_row.invalid_deploy_profile_count,
    )


@router.get("/list", **admin_ui(shared_with_agents()))
async def list_model_catalogs(
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """Every registered model catalog with its status, for Configuration → Catalogs."""
    return {"model_catalogs": await model_catalog_views(database_session)}


class ModelCatalogGitAccess(BaseModel):
    """How to reach one catalog with git, for the catalog's page: where to clone it,
    and whether a push to it is accepted."""

    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    #: Where to clone the catalog: its upstream repository when it follows one (pushes
    #: to the control plane are refused, so changes go to the upstream or a fork of
    #: it); otherwise ``https://<the control plane's address>/git/catalogs/<id>.git``,
    #: null when the request named no address (no Host header), never a guessed one.
    git_clone_url: str | None
    #: Whether a git push to the catalog is accepted: false while it follows an upstream.
    git_push_accepted: bool
    #: Why a push is refused, and what to do instead; null when it is accepted.
    git_push_refused_reason: str | None


#: Why a catalog that follows an upstream refuses pushes. The same sentence answers a
#: refused push (control_plane.catalog_git_server).
UPSTREAM_PUSH_REFUSED_REASON = (
    "This catalog follows an upstream repository, so pushes to it are refused: the next "
    "fetch from the upstream would overwrite them. Push to the upstream repository, or "
    "fork it and add the fork as a catalog."
)


@router.get("/git-access", **admin_ui(shared_with_agents()))
async def get_model_catalog_git_access(
    request: Request,
    model_catalog_id: str = Query(
        min_length=1,
        max_length=64,
        description="Id of the registered model catalog, as listed by GET /api/v1/model-catalog/catalogs/list.",
    ),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelCatalogGitAccess:
    """Where to clone one catalog (its upstream, or the control plane), and whether it
    accepts a push."""
    try:
        registry_row = await _require_registry_row(database_session, model_catalog_id)
    except ModelCatalogNotFoundError as error:
        raise HTTPException(status_code=HTTPStatus.NOT_FOUND, detail=str(error)) from error
    follows_upstream = registry_row.source_location is not None
    return ModelCatalogGitAccess(
        model_catalog_id=registry_row.model_catalog_id,
        git_clone_url=(
            registry_row.source_location
            if follows_upstream
            else browser_origin_url(request, f"/git/catalogs/{registry_row.model_catalog_id}.git")
        ),
        git_push_accepted=not follows_upstream,
        git_push_refused_reason=UPSTREAM_PUSH_REFUSED_REASON if follows_upstream else None,
    )


@router.post("/add", status_code=HTTPStatus.ACCEPTED, **admin_ui())
async def add_model_catalog(
    add_request: ModelCatalogAddRequest,
    request: Request,
    response: Response,
    admin_user: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """Add one model catalog, a git repository the control plane follows, under a new
    id, and start its first import.

    The import runs after the answer, so a slow repository cannot hold the request; its
    outcome lands on the catalog's status, live under Configuration → Catalogs.
    """
    try:
        _validated_repository(add_request)
        if add_request.name is not None and not add_request.dry_run:
            await _require_unused_name(database_session, add_request.name, None)
    except ModelCatalogError as error:
        raise HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)) from error
    if add_request.dry_run:
        # Read and answered at once: nothing was accepted for later.
        response.status_code = HTTPStatus.OK
        return {"dry_run": await _dry_run_source(add_request)}
    requested_by_user_id = await database_session.scalar(
        select(UserRow.user_id).where(UserRow.username == admin_user.username)
    )
    registry_row = ModelCatalogRow(
        model_catalog_id=str(uuid.uuid4()),
        name=add_request.name,
        source_location=add_request.source_location,
        git_ref=add_request.git_ref,
        git_subdirectory=add_request.git_subdirectory,
        retained_revisions=add_request.retained_revisions,
        enabled=add_request.enabled,
        created_at=datetime.now(UTC),
        created_by_user_id=requested_by_user_id,
    )
    # The catalog's repository on the catalog git server, following its upstream or
    # ready for pushes; nothing is registered when that fails.
    try:
        await ensure_catalog_repository(registry_row)
    except GitCatalogError as error:
        raise HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY, detail=f"The catalog was not added: {error}"
        ) from error
    database_session.add(registry_row)
    await database_session.commit()
    # A catalog without an upstream holds nothing until its first push, which imports it.
    if registry_row.enabled and registry_row.source_location is not None:
        await start_model_catalog_fetch(registry_row.model_catalog_id, document_object_store_of(request))
        await database_session.refresh(registry_row)
    # Counts are zero in this answer on purpose: the import has only just started,
    # and the page reads the real ones from the next list answer or the live update.
    return {"model_catalog": _view_of(registry_row, 0, 0)}


@router.post("/update", **admin_ui())
async def update_model_catalog(
    update_request: ModelCatalogUpdateRequest,
    request: Request,
    _admin: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """Change one catalog's settings: its name, the branch or tag it follows, the
    revisions it keeps, and whether it is enabled. Enabling a catalog starts an import."""
    try:
        registry_row = await _require_registry_row(database_session, update_request.model_catalog_id)
    except ModelCatalogNotFoundError as error:
        raise HTTPException(status_code=HTTPStatus.NOT_FOUND, detail=str(error)) from error
    try:
        if update_request.name is not None and update_request.remove_name:
            raise ModelCatalogError("Set a name or remove it, not both in one request.")
        if update_request.source_location is not None and update_request.remove_upstream:
            raise ModelCatalogError("Set an upstream or remove it, not both in one request.")
        if update_request.git_subdirectory is not None and update_request.whole_repository:
            raise ModelCatalogError("Set a subdirectory or use the whole repository, not both in one request.")
        if update_request.name is not None:
            await _require_unused_name(database_session, update_request.name, registry_row.model_catalog_id)
        if update_request.git_ref is not None:
            validate_git_ref(update_request.git_ref)
        if update_request.source_location is not None:
            validate_git_repository_url(update_request.source_location)
        if update_request.git_subdirectory is not None:
            validate_git_subdirectory(update_request.git_subdirectory)
    except (ModelCatalogError, GitCatalogError) as error:
        raise HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)) from error
    if model_catalog_import_in_progress(registry_row, datetime.now(UTC)):
        raise HTTPException(
            status_code=HTTPStatus.CONFLICT,
            detail=(
                f"An import of model catalog {registry_row.model_catalog_id!r} is running right "
                "now; wait for it to finish and save again."
            ),
        )
    if registry_row.draft_of_model_catalog_id is not None and (
        update_request.source_location is not None
        or update_request.remove_upstream
        or update_request.git_subdirectory is not None
        or update_request.whole_repository
        or update_request.git_ref is not None
    ):
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                "A draft's repository, subdirectory and branch are its catalog's and its own "
                "drafts/ branch; they cannot change. Publish or discard the draft instead."
            ),
        )
    becomes_enabled = update_request.enabled is True and not registry_row.enabled
    content_moves = (
        (update_request.source_location is not None and update_request.source_location != registry_row.source_location)
        or (update_request.remove_upstream and registry_row.source_location is not None)
        or (update_request.git_subdirectory is not None and update_request.git_subdirectory != registry_row.git_subdirectory)
        or (update_request.whole_repository and registry_row.git_subdirectory is not None)
        or (update_request.git_ref is not None and update_request.git_ref != registry_row.git_ref)
    )
    if update_request.name is not None:
        registry_row.name = update_request.name
    if update_request.remove_name:
        registry_row.name = None
    if update_request.git_ref is not None:
        registry_row.git_ref = update_request.git_ref
    if update_request.source_location is not None:
        registry_row.source_location = update_request.source_location
    if update_request.remove_upstream:
        registry_row.source_location = None
    if update_request.git_subdirectory is not None:
        registry_row.git_subdirectory = update_request.git_subdirectory
    if update_request.whole_repository:
        registry_row.git_subdirectory = None
    if content_moves:
        # The catalog's repository follows the new upstream, holds the new pin, or
        # takes pushes; nothing is saved when that fails.
        try:
            await ensure_catalog_repository(registry_row)
        except GitCatalogError as error:
            await database_session.rollback()
            raise HTTPException(
                status_code=status.HTTP_502_BAD_GATEWAY, detail=f"The catalog was not changed: {error}"
            ) from error
        # What was found for the old source says nothing about the new one.
        registry_row.available_model_catalog_revision_id = None
        registry_row.available_checked_at = None
        registry_row.last_check_status = None
        registry_row.last_check_reason = None
    if update_request.retained_revisions is not None:
        registry_row.retained_revisions = update_request.retained_revisions
    if update_request.enabled is not None:
        registry_row.enabled = update_request.enabled
    await database_session.commit()
    if registry_row.enabled and (becomes_enabled or content_moves):
        await start_model_catalog_fetch(registry_row.model_catalog_id, document_object_store_of(request))
        await database_session.refresh(registry_row)
    counts = await _current_revision_counts(database_session, registry_row)
    return {"model_catalog": _view_of(registry_row, *counts)}


async def _dry_run_source(add_request: ModelCatalogAddRequest) -> dict[str, Any]:
    """What the repository an add names holds now, read the way the import reads it and
    written nowhere: the commit, and each deploy profile valid or with its reason."""
    location = add_request.source_location
    if location is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                "Check source reads an upstream repository: set source_location. A catalog "
                "without an upstream holds nothing until its first push."
            ),
        )
    try:
        commit = await resolve_git_commit(location, add_request.git_ref, timeout_seconds=settings.catalog_git_timeout_seconds)
        files = await fetch_git_commit_files(
            location,
            commit,
            timeout_seconds=settings.catalog_git_timeout_seconds,
            max_file_count=MAX_CATALOG_FILE_COUNT,
            max_file_bytes=MAX_CATALOG_FILE_BYTES,
            max_total_bytes=MAX_CATALOG_TOTAL_BYTES,
            subdirectory=add_request.git_subdirectory,
        )
        _refuse_reserved_paths(files, f"Commit {commit[:12]} of {location}")
    except (GitCatalogError, ModelCatalogError) as error:
        raise HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)) from error
    entries = await asyncio.to_thread(_parse_catalog_files, files, add_request.git_subdirectory)
    invalid = [entry for entry in entries if not entry.valid]
    return {
        "revision": commit,
        "deploy_profile_count": len(entries) - len(invalid),
        "invalid_deploy_profiles": [
            {"deploy_profile_path": entry.deploy_profile_path, "reason": entry.error} for entry in invalid
        ],
    }


async def unregister_model_catalog(
    database_session: AsyncSession, object_store, registry_row: ModelCatalogRow
) -> None:
    """Remove one catalog's rows (its drafts' first) and its stored content; commits.
    Its repository on the catalog git server stays: a draft's branch is its parent's
    to delete, and a removed catalog's repository is kept as its history."""
    drafts = (
        await database_session.scalars(
            select(ModelCatalogRow).where(
                ModelCatalogRow.draft_of_model_catalog_id == registry_row.model_catalog_id
            )
        )
    ).all()
    removed_ids = [draft.model_catalog_id for draft in drafts] + [registry_row.model_catalog_id]
    await database_session.execute(
        delete(ModelCatalogRevisionRow).where(ModelCatalogRevisionRow.model_catalog_id.in_(removed_ids))
    )
    for draft in drafts:
        await database_session.delete(draft)
    await database_session.flush()
    await database_session.delete(registry_row)
    await database_session.commit()
    from control_plane.model_catalog_built_state import model_catalog_built_states

    for model_catalog_id in removed_ids:
        model_catalog_built_states.forget(model_catalog_id)
    for model_catalog_id in removed_ids:
        try:
            await object_store.delete_prefix(model_catalog_prefix(model_catalog_id))
        except Exception as exc:
            # The registry rows are gone; the bytes are not. Said as it is, with the
            # complete store reason, because a silent leftover is worse than a loud one.
            raise HTTPException(
                status_code=HTTPStatus.INTERNAL_SERVER_ERROR,
                detail=(
                    f"Model catalog {model_catalog_id!r} was removed from the registry, "
                    f"but its content under {model_catalog_prefix(model_catalog_id)} "
                    "could not be deleted from object storage, so the control plane no "
                    "longer lists it; the control plane deletes the bytes at its next "
                    "start. The store's own refusal is in the generated error report."
                ),
            ) from exc


@router.post("/remove", **admin_ui())
async def remove_model_catalog(
    remove_request: ModelCatalogRemoveRequest,
    request: Request,
    _admin: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """Unregister one model catalog, its drafts, its index, and its content in object
    storage.

    Inference services deployed from its profiles keep running and can still be given
    replicas: each runs from the copy of its profile taken when it was deployed.
    """
    try:
        registry_row = await _require_registry_row(
            database_session, remove_request.model_catalog_id
        )
    except ModelCatalogNotFoundError as error:
        raise HTTPException(status_code=HTTPStatus.NOT_FOUND, detail=str(error)) from error
    if model_catalog_import_in_progress(registry_row, datetime.now(UTC)):
        raise HTTPException(
            status_code=HTTPStatus.CONFLICT,
            detail=(
                f"An import of model catalog {registry_row.model_catalog_id!r} is "
                "running right now; wait for it to finish and remove the catalog "
                "again."
            ),
        )
    await unregister_model_catalog(database_session, document_object_store_of(request), registry_row)
    return {"model_catalogs": await model_catalog_views(database_session)}


@router.post("/fetch-updates", **admin_ui())
async def fetch_model_catalog_updates(
    fetch_request: ModelCatalogFetchUpdatesRequest,
    request: Request,
    response: Response,
    _admin: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """Import one catalog's newest content, if it changed: the commit a git catalog's
    ref names now, a directory's synced source, the built-in content.

    Per catalog on purpose: no bulk mode, because the operator watching one catalog's
    update should not wait behind another's. A fetch already running is joined, not
    refused: the answer is the same either way, and the outcome lands on the status.

    Answers 200 once the import is done, with its outcome on the catalog's view
    (``last_fetch_status``, ``last_fetch_reason``) and the new revision's counts. An
    import still running after FETCH_UPDATES_WAIT_SECONDS is answered 202 with
    ``import_finished`` false and a message naming how to wait for it.
    """
    try:
        registry_row = await _require_registry_row(
            database_session, fetch_request.model_catalog_id
        )
    except ModelCatalogNotFoundError as error:
        raise HTTPException(status_code=HTTPStatus.NOT_FOUND, detail=str(error)) from error
    if not registry_row.enabled:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"Model catalog {registry_row.model_catalog_id!r} is disabled; enable "
                "it under Configuration → Catalogs before checking it for updates."
            ),
        )
    # The catalog applies the revision the last check found, so what the card offered is
    # what lands; with no check yet, the import resolves the ref itself. An import
    # already running on any instance is joined: its outcome lands on the row.
    await start_model_catalog_fetch(
        registry_row.model_catalog_id,
        document_object_store_of(request),
        registry_row.available_model_catalog_revision_id
        if registry_row.last_check_status == "ok"
        else None,
    )
    # Answered when the import is done, so the answer carries its outcome and the new
    # revision's counts, not the previous ones. The request's own transaction ends
    # first: the wait holds no database connection.
    await database_session.commit()
    import_finished = await wait_for_model_catalog_import(
        registry_row.model_catalog_id, FETCH_UPDATES_WAIT_SECONDS
    )
    await database_session.refresh(registry_row)
    counts = await _current_revision_counts(database_session, registry_row)
    answer: dict[str, Any] = {
        "model_catalog": _view_of(registry_row, *counts),
        "import_finished": import_finished,
    }
    if not import_finished:
        response.status_code = HTTPStatus.ACCEPTED
        answer["message"] = (
            f"The import of model catalog {registry_row.model_catalog_id!r} is still "
            f"running after {FETCH_UPDATES_WAIT_SECONDS:.0f} seconds. {WAIT_FOR_IMPORT_STEP}"
        )
    return answer


class WaitForCatalogImportChangeRequest(WaitForChangeRequest):
    model_catalog_id: str = Field(
        description="The model catalog, from GET /api/v1/model-catalog/catalogs/list."
    )


_CATALOG_WAIT_POLL_SECONDS = 1.0


def _import_state(registry_row: ModelCatalogRow) -> StateNow:
    """Where the catalog's import is: running, or how the last one ended and which
    revision is current."""
    revision = registry_row.current_model_catalog_revision_id
    current = f"at revision {revision}" if revision is not None else "with no revision imported yet"
    if model_catalog_import_in_progress(registry_row, datetime.now(UTC)):
        return StateNow(progress="running", state=f"importing, {current}", detail=None)
    if registry_row.last_fetch_status == "failed":
        return StateNow(
            progress="failed", state=f"import failed, {current}", detail=registry_row.last_fetch_reason
        )
    return StateNow(progress="finished", state=f"no import running, {current}", detail=None)


@router.post("/wait-for-change", **shared_with_agents())
async def wait_for_model_catalog_import_change(
    wait_request: WaitForCatalogImportChangeRequest,
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> WaitedState:
    """Wait until a catalog's import starts or ends, and answer where it is in short.

    For an import that still ran when fetch-updates or a commit answered 202, and to see
    a git push arrive. It answers as soon as ``state`` is another than ``known_state``, or
    after ``wait_seconds`` with the state as it still is. ``state`` names whether an import
    runs, whether the last one failed, and the catalog's current revision; ``detail`` is
    why it failed. ``finished`` says that no import runs and the last one succeeded: your
    own commit is in when ``state`` names its revision, and an import is running from the
    moment the 202 was answered. Reads only: it starts no import and checks no upstream
    (fetch-updates and check-updates do). 404 for a catalog that is not registered."""

    async def read() -> StateNow:
        try:
            registry_row = await _require_registry_row(database_session, wait_request.model_catalog_id)
        except ModelCatalogNotFoundError as error:
            raise HTTPException(status_code=HTTPStatus.NOT_FOUND, detail=str(error)) from error
        now = _import_state(registry_row)
        # Ends the transaction: the wait holds no connection.
        await database_session.rollback()
        return now

    return await wait_for_change(
        read, wait_request.known_state, wait_request.wait_seconds, poll_seconds=_CATALOG_WAIT_POLL_SECONDS
    )


@router.post("/check-updates", **admin_ui())
async def check_model_catalog_updates(
    check_request: ModelCatalogFetchUpdatesRequest,
    request: Request,
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """Ask one catalog's source whether it offers a newer revision; import nothing.

    The answer is on the catalog's view: ``available_model_catalog_revision_id`` (equal
    to ``current_model_catalog_revision_id`` when there is nothing to apply),
    ``available_checked_at``, and ``last_check_status``/``last_check_reason``. POST
    /api/v1/model-catalog/catalogs/fetch-updates applies what is available.
    """
    try:
        registry_row = await _require_registry_row(
            database_session, check_request.model_catalog_id
        )
    except ModelCatalogNotFoundError as error:
        raise HTTPException(status_code=HTTPStatus.NOT_FOUND, detail=str(error)) from error
    if not registry_row.enabled:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"Model catalog {registry_row.model_catalog_id!r} is disabled; enable "
                "it under Configuration → Catalogs before checking it for updates."
            ),
        )
    await check_model_catalog_for_updates(
        database_session, document_object_store_of(request), registry_row
    )
    counts = await _current_revision_counts(database_session, registry_row)
    view = _view_of(registry_row, *counts)
    await _announce_model_catalog_inventory()
    return {"model_catalog": view}


@router.post("/check-all-updates", **admin_ui())
async def check_all_model_catalog_updates(
    check_request: ModelCatalogCheckAllUpdatesRequest,
    request: Request,
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """Ask the source of every enabled model catalog whether it offers a newer
    revision; import nothing.

    Without ``force``, a catalog whose last check is less than
    CHECK_ALL_UPDATES_MIN_AGE_SECONDS (120) old is not asked again, so pages may call
    this every time they open. A source that
    cannot answer records its reason on its catalog (``last_check_status``,
    ``last_check_reason``) and the others are still asked. While another request or the
    periodic round is checking, nothing is asked and ``check_ran`` is false.

    Answers every registered catalog's view, as GET
    /api/v1/model-catalog/catalogs/list does, with ``checked_model_catalog_ids``, the
    catalogs this call asked, and ``every_catalog_checked_at``: the oldest last check
    among the enabled catalogs, so every one of them was checked at or after it (null
    when one was never checked, or no catalog is enabled). POST
    /api/v1/model-catalog/catalogs/fetch-updates applies what a catalog offers
    (``update_available``).
    """
    # The request's own transaction ends first: the round uses sessions of its own.
    await database_session.commit()
    checked_model_catalog_ids = await check_every_model_catalog_for_updates(
        document_object_store_of(request),
        min_age_seconds=None if check_request.force else CHECK_ALL_UPDATES_MIN_AGE_SECONDS,
    )
    views = await model_catalog_views(database_session)
    return {
        "model_catalogs": views,
        "check_ran": checked_model_catalog_ids is not None,
        "checked_model_catalog_ids": checked_model_catalog_ids or [],
        "every_catalog_checked_at": _every_catalog_checked_at(views),
    }


def _every_catalog_checked_at(views: list[dict[str, Any]]) -> datetime | None:
    """The oldest last check among the enabled catalogs; None when one of them was
    never checked or none is enabled."""
    # The views are in their JSON form: each time is an ISO 8601 string or None.
    checked_at = [view["available_checked_at"] for view in views if view["enabled"]]
    if not checked_at or any(value is None for value in checked_at):
        return None
    parsed = (datetime.fromisoformat(value) for value in checked_at)
    return min(
        value if value.tzinfo is not None else value.replace(tzinfo=UTC) for value in parsed
    )
