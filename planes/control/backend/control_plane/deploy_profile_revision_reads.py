"""The read of one deploy profile's revisions: the commits of its catalog that changed
its directory (docs/proposals/deploy-profile-revisions.md, "The read route").

Its own route, not a part of the profile's record: the history comes from the catalog
git server, never from the built state, so the profile's page reads the two side by
side and neither waits for the other.
"""

from __future__ import annotations

import posixpath
import re
from datetime import datetime
from http import HTTPStatus
from urllib.parse import quote

from fastapi import APIRouter, Depends, HTTPException, Query, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.auth import holds_permission, require_permission
from control_plane.catalog import _enabled_registry_row, built_deploy_profile_or_refusal
from control_plane.database import get_session
from control_plane.deploy_profile_revisions import (
    CatalogHistory,
    CatalogHistoryError,
    catalog_history,
    parse_commit_subject,
)
from control_plane.inference_service_inventory import (
    current_deploy_profile_digests,
    deploy_profile_edited,
    redeploy_unavailable_reason,
)
from control_plane.models import (
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    ModelCatalogRow,
)
from control_plane.permissions import Permission
from control_plane.schemas import User
from control_plane.short_rows import short_rows

router = APIRouter(prefix="/api/v1/model-catalog/deploy-profiles/revisions", tags=["model-catalog"])

#: The most rows one page answers.
DEPLOY_PROFILE_REVISION_LIST_MAXIMUM_LIMIT = 200
#: A catalog whose upstream is a repository on github.com: its commits, pull requests
#: and history have pages to link to.
_GITHUB_REPOSITORY = re.compile(r"^https://github\.com/([^/\s]+)/([^/\s]+?)(?:\.git)?/?$")


class DeployProfileRevisionRow(BaseModel):
    """One commit of the catalog that changed a file of the deploy profile."""

    model_config = ConfigDict(extra="forbid")

    model_catalog_revision_id: str = Field(
        description=(
            "The catalog commit. With applied true, POST /api/v1/inference-services/deploy "
            "and .../redeploy take it as model_catalog_revision_id to run the profile as "
            "this commit holds it."
        )
    )
    committed_at: datetime
    subject: str = Field(description="The commit's subject, as written.")
    change_type: str | None = Field(
        description=(
            "The Conventional Commits type the subject starts with, lower case (feat, fix, "
            "docs, perf, chore, ...); null for a subject without one."
        )
    )
    scope: str | None = Field(
        description=(
            "The scope in parentheses after the type; null when the subject has none, or "
            "one that only repeats 'catalog' or the profile's own name."
        )
    )
    breaking: bool = Field(description="true for a '!' before the subject's colon.")
    text: str = Field(
        description=(
            "The subject without its type, scope, a leading '<profile name>: ' and a "
            "trailing '(#N)': what changed, in the commit's words."
        )
    )
    pull_request_number: int | None = Field(
        description="The N of a trailing '(#N)' in the subject; null without one."
    )
    commit_url: str | None = Field(
        description="The commit's page, for a catalog whose upstream is on github.com; null otherwise."
    )
    pull_request_url: str | None = Field(
        description=(
            "The pull request's page, for a catalog whose upstream is on github.com and a "
            "subject that names one; null otherwise."
        )
    )
    applied: bool = Field(
        description=(
            "true when the catalog's current revision is this commit or a later one: the "
            "profile can be deployed at it. false for a commit the catalog's branch holds "
            "and the catalog has not been updated to yet (POST "
            "/api/v1/model-catalog/catalogs/fetch-updates applies it); it cannot be "
            "deployed before."
        )
    )


class DeployedRevision(BaseModel):
    """One running inference service of this deploy profile, with the catalog commit it
    runs and the row of revisions that commit belongs to."""

    model_config = ConfigDict(extra="forbid")

    inference_service_id: str = Field(
        description=(
            "The running inference service, as GET /api/v1/inference-services/list names "
            "it; POST /api/v1/inference-services/redeploy takes it."
        )
    )
    routing_model_id: str | None = Field(
        description="The model name clients send for this service; null for a service without one."
    )
    model_catalog_revision_id: str = Field(
        description=(
            "The catalog commit the service was deployed at. Often a commit that did not "
            "change this profile."
        )
    )
    shown_on_revision_id: str | None = Field(
        description=(
            "The row of revisions the service runs, as that row's "
            "model_catalog_revision_id: the newest commit that changed the profile and is "
            "that commit or an earlier one. The row may be on another page. null when the "
            "catalog's repository no longer holds the commit."
        )
    )
    replica_count: int = Field(
        description="The service's replicas, without those being removed. At least 1."
    )
    deploy_profile_edited: bool = Field(
        description=(
            "true when the service runs the profile with files an operator replaced at "
            "deploy: its own copy, which started from the row in shown_on_revision_id and "
            "is the content of no revision."
        )
    )
    redeploy_unavailable_reason: str | None = Field(
        description=(
            "Why POST /api/v1/inference-services/redeploy refuses this service, at any "
            "revision, in operator words, as of this read; null when it can be redeployed."
        )
    )


class DeployProfileRevisionListResponse(BaseModel):
    model_config = ConfigDict(extra="forbid")

    revisions: list[DeployProfileRevisionRow] = Field(description="Newest first; merge commits are left out.")
    read_at_model_catalog_revision_id: str = Field(
        description="The head of the catalog's branch on the catalog git server, which the history was read from."
    )
    catalog_current_model_catalog_revision_id: str = Field(
        description="The commit the catalog is at: what a deploy without a revision reads."
    )
    current_revision_id: str | None = Field(
        description=(
            "The newest applied row, as that row's model_catalog_revision_id: the "
            "revision of the profile a deploy without a revision runs. The same on every "
            "page, so the row may be on another page. null only when no commit changed a "
            "file of the profile."
        )
    )
    deployed_revisions: list[DeployedRevision] | None = Field(
        description=(
            "Every running inference service of this profile, each with the catalog "
            "commit it runs, the row that commit is shown on and its number of replicas. "
            "The same on every page. A service with no replica left but ones being "
            "removed is not listed. Empty when nothing of the profile runs; null when the "
            "caller may not read inference services (inference-services:read)."
        )
    )
    history_url: str | None = Field(
        description=(
            "The upstream's page of the profile directory's history, for a catalog whose "
            "upstream is on github.com; null otherwise."
        )
    )
    next_cursor: str | None = Field(
        description="The cursor of the next page (pass it as cursor); null on the last page."
    )


def _github_repository_url(registry_row: ModelCatalogRow) -> str | None:
    """The web address of the catalog's upstream repository when it is on github.com."""
    if registry_row.source_location is None:
        return None
    matched = _GITHUB_REPOSITORY.match(registry_row.source_location)
    if matched is None:
        return None
    return f"https://github.com/{matched.group(1)}/{matched.group(2)}"


async def _deployed_revisions(
    database_session: AsyncSession,
    history: CatalogHistory,
    model_catalog_id: str,
    deploy_profile_path: str,
) -> list[DeployedRevision]:
    """Each service deployed from this profile that has a replica not being removed,
    with the commit it runs, by model name and then by service."""
    replica_counts = dict(
        (
            await database_session.execute(
                select(DesiredInferenceServiceReplicaRow.inference_service_id, func.count())
                .join(
                    DesiredInferenceServiceRow,
                    DesiredInferenceServiceReplicaRow.inference_service_id
                    == DesiredInferenceServiceRow.inference_service_id,
                )
                .where(
                    DesiredInferenceServiceRow.model_catalog_id == model_catalog_id,
                    DesiredInferenceServiceRow.deploy_profile_path == deploy_profile_path,
                    DesiredInferenceServiceRow.model_catalog_revision_id.is_not(None),
                    DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
                )
                .group_by(DesiredInferenceServiceReplicaRow.inference_service_id)
            )
        )
        .tuples()
        .all()
    )
    if not replica_counts:
        return []
    services = (
        await database_session.scalars(
            select(DesiredInferenceServiceRow).where(
                DesiredInferenceServiceRow.inference_service_id.in_(replica_counts)
            )
        )
    ).all()
    current_digests = await current_deploy_profile_digests(database_session, list(services))
    return [
        DeployedRevision(
            inference_service_id=service.inference_service_id,
            routing_model_id=service.routing_model_id,
            model_catalog_revision_id=commit,
            shown_on_revision_id=history.shown_on(deploy_profile_path, commit),
            replica_count=replica_counts[service.inference_service_id],
            deploy_profile_edited=deploy_profile_edited(service),
            redeploy_unavailable_reason=redeploy_unavailable_reason(service, current_digests),
        )
        for service in sorted(
            services, key=lambda service: (service.routing_model_id or "", service.inference_service_id)
        )
        if (commit := service.model_catalog_revision_id) is not None
    ]


def _history_url(repository_url: str | None, git_ref: str, deploy_profile_path: str) -> str | None:
    """The upstream's page of the profile directory's history, or None for a catalog
    with no page to open. The branch and the path are encoded as a URL path."""
    if not repository_url:
        return None
    branch = quote(git_ref.removeprefix("refs/heads/"), safe="/")
    return f"{repository_url}/commits/{branch}/{quote(deploy_profile_path, safe='/')}"


@router.get("/list", **admin_ui(short_rows(), shared_with_agents()))
async def list_deploy_profile_revisions(
    model_catalog_id: str = Query(
        ...,
        description=(
            "Id of the model catalog that holds the deploy profile, as listed by GET "
            "/api/v1/model-catalog/catalogs/list. The catalog must be registered and enabled."
        ),
    ),
    deploy_profile_path: str = Query(
        ...,
        description=(
            "The deploy profile's path in that model catalog: its directory's path from the "
            "repository's root (the deploy_profile_path of a row of GET "
            "/api/v1/model-catalog/deploy-profiles/list)."
        ),
    ),
    limit: int = Query(
        default=100,
        ge=1,
        le=DEPLOY_PROFILE_REVISION_LIST_MAXIMUM_LIMIT,
        description=f"Page size, 1 to {DEPLOY_PROFILE_REVISION_LIST_MAXIMUM_LIMIT}.",
    ),
    cursor: str | None = Query(
        default=None,
        description="The next_cursor of the previous page; omit for the first page.",
    ),
    user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileRevisionListResponse:
    """The revisions of one deploy profile: every commit of its catalog that changed a
    file under the profile's directory, newest first, each with its subject as written
    and as its parts.

    Read-only: it reads the catalog's history from the control plane's own catalog git
    server and writes nothing; the catalog stays at its revision. Rows with applied
    false are commits the catalog's branch holds and the catalog has not been updated
    to yet. deployed_revisions names each running inference service of this profile, the
    commit it runs, the row that commit belongs to and its number of replicas; each
    replica's own record is in GET /api/v1/inference-services/list.

    To run the profile as a row holds it: POST /api/v1/inference-services/deploy (a new
    service) or .../redeploy (a running one) with the row's model_catalog_revision_id.
    404 for a catalog or a profile the catalog does not hold at its current revision;
    a profile the catalog lists as invalid still answers its revisions. A deploy at a
    row with applied false is refused with 422. 503 with the reason when the
    catalog git server does not answer.
    """
    registry_row = await _enabled_registry_row(database_session, model_catalog_id)
    if await built_deploy_profile_or_refusal(database_session, model_catalog_id, deploy_profile_path) is None:
        raise HTTPException(
            status_code=HTTPStatus.NOT_FOUND,
            detail=(
                f"Model catalog {model_catalog_id!r} holds no deploy profile "
                f"{deploy_profile_path!r}; it may have been removed by a content update. "
                "GET /api/v1/model-catalog/deploy-profiles/list names every profile it holds."
            ),
        )
    try:
        history = await catalog_history(registry_row)
    except CatalogHistoryError as error:
        raise HTTPException(status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(error)) from error
    commits = history.commits_of(deploy_profile_path)
    start = 0
    if cursor is not None:
        position = next(
            (index for index, commit in enumerate(commits) if commit.model_catalog_revision_id == cursor),
            None,
        )
        if position is None:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"The cursor {cursor!r} is no row of this list. Pass the next_cursor of "
                    "the previous page unchanged, or omit cursor for the first page."
                ),
            )
        start = position + 1
    page = commits[start : start + limit]
    repository_url = _github_repository_url(registry_row)
    profile_name = posixpath.basename(deploy_profile_path)
    rows: list[DeployProfileRevisionRow] = []
    for commit in page:
        parsed = parse_commit_subject(commit.subject, profile_name)
        rows.append(
            DeployProfileRevisionRow(
                model_catalog_revision_id=commit.model_catalog_revision_id,
                committed_at=commit.committed_at,
                subject=parsed.subject,
                change_type=parsed.change_type,
                scope=parsed.scope,
                breaking=parsed.breaking,
                text=parsed.text,
                pull_request_number=parsed.pull_request_number,
                commit_url=(
                    f"{repository_url}/commit/{commit.model_catalog_revision_id}" if repository_url else None
                ),
                pull_request_url=(
                    f"{repository_url}/pull/{parsed.pull_request_number}"
                    if repository_url and parsed.pull_request_number is not None
                    else None
                ),
                applied=commit.applied,
            )
        )
    return DeployProfileRevisionListResponse(
        revisions=rows,
        read_at_model_catalog_revision_id=history.branch_head,
        catalog_current_model_catalog_revision_id=history.current_revision_id,
        current_revision_id=next(
            (commit.model_catalog_revision_id for commit in commits if commit.applied), None
        ),
        deployed_revisions=(
            await _deployed_revisions(database_session, history, model_catalog_id, deploy_profile_path)
            if holds_permission(user, Permission.INFERENCE_SERVICES_READ)
            else None
        ),
        history_url=_history_url(repository_url, registry_row.git_ref, deploy_profile_path),
        next_cursor=(
            page[-1].model_catalog_revision_id if page and start + limit < len(commits) else None
        ),
    )
