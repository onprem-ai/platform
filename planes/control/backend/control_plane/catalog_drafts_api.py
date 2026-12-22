"""Drafts of a model catalog: create, publish, discard
(``/api/v1/model-catalog/catalogs/drafts/...``).

A draft is a ``drafts/<draft name>`` branch of a catalog's own repository, registered as
a catalog row of its own that names the catalog it drafts for
(``model_catalogs.draft_of_model_catalog_id``). So a draft is imported, checked, listed,
changed with the file routes, and deployed exactly like a catalog, from its own branch,
while everyone else keeps using the published branch. Publishing fast-forwards the
catalog's branch to the draft's head and removes the draft; discarding removes the draft
and its branch. Only a catalog without an upstream has drafts: a catalog that follows an
upstream takes no changes. Proposal: docs/proposals/catalog-drafts.md.
"""

import logging
import re
import uuid
from datetime import UTC, datetime
from http import HTTPStatus
from typing import Any

from fastapi import APIRouter, Depends, HTTPException, Request, Response, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.admin_ui import admin_ui
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.catalog_git import GitCatalogError
from control_plane.catalog_import import (
    ModelCatalogNotFoundError,
    _require_registry_row,
    model_catalog_import_in_progress,
    start_model_catalog_fetch,
)
from control_plane.catalog_repositories import imported_branch
from control_plane.catalog_repository_files import _Scratch, current_branch_commit
from control_plane.catalog_sources import _current_revision_counts, _view_of, unregister_model_catalog
from control_plane.catalog_update_checks import (
    FETCH_UPDATES_WAIT_SECONDS,
    wait_for_model_catalog_import,
)
from control_plane.database import get_session
from control_plane.document_object_store import document_object_store_of
from control_plane.models import ModelCatalogRow
from control_plane.permissions import Permission
from control_plane.request_identity import source_address_of
from control_plane.schemas import User

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/model-catalog/catalogs/drafts", tags=["model-catalog"])

DRAFT_BRANCH_PREFIX = "drafts/"
DRAFT_NAME_PATTERN = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*\Z")


class CreateDraftRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str = Field(
        min_length=1,
        max_length=64,
        description=(
            "Id of the catalog to draft for, as GET /api/v1/model-catalog/catalogs/list "
            "names it. It must have no upstream."
        ),
    )
    draft_name: str = Field(
        min_length=1,
        max_length=64,
        description=(
            "The draft's name: lowercase letters, digits and single hyphens, unique among "
            "the catalog's drafts. Its branch is drafts/<draft_name>."
        ),
    )


class DraftRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    draft_model_catalog_id: str = Field(
        min_length=1,
        max_length=64,
        description=(
            "Id of the draft, as drafts/create answered it and the catalog list names it "
            "(the entry whose draft_of_model_catalog_id is set)."
        ),
    )


class DraftResult(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    #: The catalog the answer is about: the new draft (create), or the catalog the draft
    #: was published to (publish) or discarded from (discard).
    model_catalog: dict[str, Any]
    #: Whether the import that followed finished before the answer.
    import_finished: bool
    #: Only when import_finished is false: how to wait for it.
    import_pending_reason: str | None


async def _registry_row(database_session: AsyncSession, model_catalog_id: str) -> ModelCatalogRow:
    try:
        return await _require_registry_row(database_session, model_catalog_id)
    except ModelCatalogNotFoundError as error:
        raise HTTPException(status_code=HTTPStatus.NOT_FOUND, detail=str(error)) from error


async def _draft_and_catalog(
    database_session: AsyncSession, draft_model_catalog_id: str
) -> tuple[ModelCatalogRow, ModelCatalogRow]:
    draft = await _registry_row(database_session, draft_model_catalog_id)
    if draft.draft_of_model_catalog_id is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"Model catalog {draft_model_catalog_id!r} is a catalog, not a draft. Name "
                "a draft: a catalog list entry whose draft_of_model_catalog_id is set."
            ),
        )
    return draft, await _registry_row(database_session, draft.draft_of_model_catalog_id)


def _refuse_while_importing(*rows: ModelCatalogRow) -> None:
    now = datetime.now(UTC)
    for row in rows:
        if model_catalog_import_in_progress(row, now):
            raise HTTPException(
                status_code=HTTPStatus.CONFLICT,
                detail=(
                    f"An import of model catalog {row.model_catalog_id!r} is running right "
                    "now; wait for it to finish and try again."
                ),
            )


async def _git(scratch: _Scratch, arguments: list[str], what: str) -> bytes:
    return await scratch.git(arguments, what, remote=True)


async def _import_and_answer(
    request: Request,
    response: Response,
    database_session: AsyncSession,
    registry_row: ModelCatalogRow,
) -> DraftResult:
    await database_session.commit()
    await start_model_catalog_fetch(registry_row.model_catalog_id, document_object_store_of(request), None)
    import_finished = await wait_for_model_catalog_import(registry_row.model_catalog_id, FETCH_UPDATES_WAIT_SECONDS)
    await database_session.refresh(registry_row)
    counts = await _current_revision_counts(database_session, registry_row)
    reason = None
    if not import_finished:
        response.status_code = HTTPStatus.ACCEPTED
        reason = (
            f"The import of model catalog {registry_row.model_catalog_id!r} still runs after "
            f"{FETCH_UPDATES_WAIT_SECONDS:.0f} seconds. Read GET "
            "/api/v1/model-catalog/catalogs/list until its import_started_at is null."
        )
    return DraftResult(
        model_catalog=_view_of(registry_row, *counts),
        import_finished=import_finished,
        import_pending_reason=reason,
    )


async def _audit(
    database_session: AsyncSession,
    request: Request,
    user: User,
    action: str,
    route: str,
    catalog: ModelCatalogRow,
    draft_model_catalog_id: str,
    parameters: dict[str, Any],
) -> None:
    await record_audit(
        database_session,
        action=action,
        trigger=AuditTrigger(kind="api", context={"method": "POST", "route": route}),
        actor=UserActor.of(user),
        client_ip=source_address_of(request),
        targets=[
            AuditTarget(kind="model-catalog", id=catalog.model_catalog_id),
            AuditTarget(kind="model-catalog", id=draft_model_catalog_id),
        ],
        parameters=parameters,
        outcome="succeeded",
    )


@router.post("/create", **admin_ui(audited("model-catalog.create-draft")))
async def create_draft(
    create_request: CreateDraftRequest,
    request: Request,
    response: Response,
    authenticated_user: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> DraftResult:
    """Start a draft of a catalog without an upstream: the branch drafts/<draft_name> is
    made from the catalog's published branch, and the draft is registered as a catalog
    of its own (draft_of_model_catalog_id = the catalog) and imported. Change it with the
    file routes under its own model_catalog_id, deploy from it, then publish or discard
    it. Refused for a catalog that follows an upstream, for a draft, and for a name the
    catalog's drafts already use."""
    catalog = await _registry_row(database_session, create_request.model_catalog_id)
    if catalog.draft_of_model_catalog_id is not None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail="A draft has no drafts of its own; start the draft from its catalog.",
        )
    if catalog.source_location is not None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                "This catalog follows an upstream repository, so it has no drafts: its "
                "content is the upstream's. Duplicate the deploy profile into a catalog "
                "without an upstream and start a draft there."
            ),
        )
    if DRAFT_NAME_PATTERN.match(create_request.draft_name) is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The draft name {create_request.draft_name!r} cannot be used: it must be "
                "lowercase letters, digits and single hyphens, such as 'tune-batch-size'."
            ),
        )
    branch = f"{DRAFT_BRANCH_PREFIX}{create_request.draft_name}"
    taken = await database_session.scalar(
        select(ModelCatalogRow.model_catalog_id).where(
            ModelCatalogRow.draft_of_model_catalog_id == catalog.model_catalog_id,
            ModelCatalogRow.git_ref == branch,
        )
    )
    if taken is not None:
        raise HTTPException(
            status_code=HTTPStatus.CONFLICT,
            detail=f"The catalog already has a draft named {create_request.draft_name!r} ({taken}).",
        )
    try:
        head = await current_branch_commit(catalog)
        if head is None:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    "Nothing was committed to this catalog yet, so there is nothing to draft "
                    "from. Commit the first files to the catalog itself."
                ),
            )
        async with _Scratch(catalog) as scratch:
            await scratch.fetch(head)
            await _git(
                scratch,
                ["push", "--quiet", "--", scratch.own.repository_url, f"{head}:refs/heads/{branch}"],
                f"making the branch {branch}",
            )
    except GitCatalogError as error:
        raise HTTPException(status_code=status.HTTP_502_BAD_GATEWAY, detail=str(error)) from error
    draft = ModelCatalogRow(
        model_catalog_id=str(uuid.uuid4()),
        name=None,
        draft_of_model_catalog_id=catalog.model_catalog_id,
        source_location=None,
        git_ref=branch,
        git_subdirectory=catalog.git_subdirectory,
        retained_revisions=catalog.retained_revisions,
        enabled=True,
        created_at=datetime.now(UTC),
    )
    database_session.add(draft)
    await database_session.flush()
    await _audit(
        database_session,
        request,
        authenticated_user,
        "model-catalog.create-draft",
        "/api/v1/model-catalog/catalogs/drafts/create",
        catalog,
        draft.model_catalog_id,
        {"draft_name": create_request.draft_name, "branch": branch, "from_model_catalog_revision_id": head},
    )
    return await _import_and_answer(request, response, database_session, draft)


@router.post("/publish", **admin_ui(audited("model-catalog.publish-draft")))
async def publish_draft(
    draft_request: DraftRequest,
    request: Request,
    response: Response,
    authenticated_user: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> DraftResult:
    """Publish a draft: its catalog's branch moves to the draft's head (a fast-forward),
    the catalog imports it, and the draft and its branch are removed. Refused (409) when
    the catalog's branch moved since the draft started from it; the answer names how to
    carry the changes over. Models deployed from the draft keep running from their own
    copy of their profile, and keep naming the draft's model_catalog_id after it is
    gone, like models of a removed catalog."""
    draft, catalog = await _draft_and_catalog(database_session, draft_request.draft_model_catalog_id)
    _refuse_while_importing(draft, catalog)
    published_branch = imported_branch(catalog)
    try:
        draft_head = await current_branch_commit(draft)
        published_head = await current_branch_commit(catalog)
        if draft_head is None:
            raise HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail="The draft's branch holds no commit.")
        async with _Scratch(catalog) as scratch:
            await _git(scratch, ["fetch", "--quiet", "--", scratch.own.repository_url, draft_head], "fetching the draft")
            if published_head is not None:
                await _git(scratch, ["fetch", "--quiet", "--", scratch.own.repository_url, published_head], "fetching the catalog")
                try:
                    await scratch.git(["merge-base", "--is-ancestor", published_head, draft_head], "comparing the draft")
                except GitCatalogError as error:
                    raise HTTPException(
                        status_code=HTTPStatus.CONFLICT,
                        detail=(
                            f"The catalog's branch {published_branch!r} moved since the draft "
                            f"started from it (it holds {published_head} now), so publishing "
                            "would drop those changes. Start a new draft from the catalog as it "
                            "is now (drafts/create), copy the draft's changed files into it "
                            "(files/read, files/commit), publish that one, and discard this one."
                        ),
                    ) from error
            # Never forced: a branch that moved meanwhile refuses the push.
            await _git(
                scratch,
                ["push", "--quiet", "--", scratch.own.repository_url, f"{draft_head}:refs/heads/{published_branch}"],
                f"publishing the draft to {published_branch}",
            )
            await _git(
                scratch,
                ["push", "--quiet", "--", scratch.own.repository_url, f":refs/heads/{draft.git_ref}"],
                f"deleting the branch {draft.git_ref}",
            )
    except GitCatalogError as error:
        raise HTTPException(status_code=status.HTTP_502_BAD_GATEWAY, detail=str(error)) from error
    draft_model_catalog_id = draft.model_catalog_id
    draft_branch = draft.git_ref
    await _audit(
        database_session,
        request,
        authenticated_user,
        "model-catalog.publish-draft",
        "/api/v1/model-catalog/catalogs/drafts/publish",
        catalog,
        draft_model_catalog_id,
        {"branch": draft_branch, "published_model_catalog_revision_id": draft_head, "previous_model_catalog_revision_id": published_head},
    )
    await unregister_model_catalog(database_session, document_object_store_of(request), draft)
    return await _import_and_answer(request, response, database_session, catalog)


@router.post("/discard", **admin_ui(audited("model-catalog.discard-draft")))
async def discard_draft(
    draft_request: DraftRequest,
    request: Request,
    response: Response,
    authenticated_user: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> DraftResult:
    """Discard a draft: its branch, its registration and its imported content are
    removed; the catalog is unchanged. This cannot be undone. Models deployed from the
    draft keep running from their own copy of their profile."""
    draft, catalog = await _draft_and_catalog(database_session, draft_request.draft_model_catalog_id)
    _refuse_while_importing(draft)
    try:
        async with _Scratch(catalog) as scratch:
            await _git(
                scratch,
                ["push", "--quiet", "--", scratch.own.repository_url, f":refs/heads/{draft.git_ref}"],
                f"deleting the branch {draft.git_ref}",
            )
    except GitCatalogError as error:
        if "remote ref does not exist" not in str(error):
            raise HTTPException(status_code=status.HTTP_502_BAD_GATEWAY, detail=str(error)) from error
    await _audit(
        database_session,
        request,
        authenticated_user,
        "model-catalog.discard-draft",
        "/api/v1/model-catalog/catalogs/drafts/discard",
        catalog,
        draft.model_catalog_id,
        {"branch": draft.git_ref},
    )
    await unregister_model_catalog(database_session, document_object_store_of(request), draft)
    await database_session.refresh(catalog)
    counts = await _current_revision_counts(database_session, catalog)
    return DraftResult(model_catalog=_view_of(catalog, *counts), import_finished=True, import_pending_reason=None)

