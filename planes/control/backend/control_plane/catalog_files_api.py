"""The files of a model catalog's repository, over the API: list, read, change, and
duplicate a deploy profile (``/api/v1/model-catalog/catalogs/files/...``).

Everything the catalog page and the deploy profile page do with files goes through
these routes, so an agent does the same: create a profile directory, write its
``compose.yaml`` and ``ai-deploy.yaml``, read the check results, change a parameter,
write a journal entry. Each change is one commit on the catalog's own repository
(``control_plane.catalog_repository_files``), imported before the answer, so the answer
carries the new revision and the catalog's import outcome.
"""

import base64
import hashlib
import logging
import posixpath
from http import HTTPStatus
from typing import Any

from fastapi import APIRouter, Depends, HTTPException, Query, Request, Response, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.conditional_permission import conditional_permission
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import holds_permission, permission_refusal, require_permission
from control_plane.catalog_git import GitCatalogError, repository_catalog_id
from control_plane.catalog_import import (
    ModelCatalogNotFoundError,
    _require_registry_row,
    start_model_catalog_fetch,
)
from control_plane.catalog_repository_files import (
    MAX_COMMIT_MESSAGE_LENGTH,
    RepositoryFileChangeError,
    RepositoryDirectoryCopy,
    RepositoryFileConflictError,
    RepositoryFileEntry,
    RepositoryFileWrite,
    commit_repository_change,
    current_branch_commit,
    list_repository_files,
    profile_directory_of,
    read_repository_file,
    validate_repository_path,
)
from control_plane.catalog_sources import _current_revision_counts, _view_of
from control_plane.catalog_update_checks import (
    FETCH_UPDATES_WAIT_SECONDS,
    WAIT_FOR_IMPORT_STEP,
    wait_for_model_catalog_import,
)
from control_plane.database import get_session
from control_plane.deployed_profile_snapshots import (
    DeployedProfileSnapshotError,
    read_deployed_profile_snapshot,
)
from control_plane.document_object_store import document_object_store_of
from control_plane.file_media_types import media_type_of_bytes
from control_plane.model_catalog_built_state import model_catalog_built_states
from control_plane.models import DesiredInferenceServiceRow, ModelCatalogRow
from control_plane.permissions import Permission
from control_plane.request_identity import source_address_of
from control_plane.schemas import User

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/model-catalog/catalogs/files", tags=["model-catalog"])

_CATALOG_ID_DESCRIPTION = (
    "Id of the model catalog, as listed by GET /api/v1/model-catalog/catalogs/list."
)


class RepositoryFileList(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    #: The commit listed: the head of the branch the catalog imports, now; null when
    #: nothing was committed to it yet (then ``files`` is empty). A commit names it as
    #: its ``base_model_catalog_revision_id``.
    model_catalog_revision_id: str | None
    #: Whether a change is accepted: false while the catalog follows an upstream.
    changes_accepted: bool
    #: Why a change is refused, and what to do instead; null when it is accepted.
    changes_refused_reason: str | None
    #: The catalog's subdirectory: where its deploy profiles are, from the root.
    git_subdirectory: str | None
    files: list[RepositoryFileEntry]


class RepositoryFileContent(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    model_catalog_revision_id: str
    path: str
    size_bytes: int
    #: SHA-256 of the file's bytes, hexadecimal: compares two files without their content.
    sha256: str
    #: The file as text; null for a file that is not UTF-8 text.
    content: str | None
    #: The bytes of a file that is not UTF-8 text, base64-encoded; null for a text file.
    content_base64: str | None
    #: What a file that is not text is, read from its bytes (image/webp, audio/wav); null
    #: for a text file, and when the bytes identify no format the control plane knows.
    media_type: str | None


class RepositoryCommitRequest(BaseModel):
    """One git commit on the catalog's own repository (no other catalog shares it):
    files to set, files or directories to delete, and the commit message."""

    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str = Field(min_length=1, max_length=64, description=_CATALOG_ID_DESCRIPTION)
    base_model_catalog_revision_id: str | None = Field(
        description=(
            "The commit this commit builds on: the model_catalog_revision_id that list "
            "or read answered. Refused (409) when the branch holds another commit now, "
            "so a concurrent commit is never overwritten unseen; read again and retry. "
            "Null only for the first commit of a catalog nothing was committed to."
        ),
    )
    write_files: list[RepositoryFileWrite] = Field(
        default_factory=list,
        description="Files to create or replace, each with its whole new content.",
    )
    delete_paths: list[str] = Field(
        default_factory=list,
        description=(
            "Files to delete, by path from the repository's root; a path naming a "
            "directory deletes everything under it."
        ),
    )
    message: str = Field(
        min_length=1,
        max_length=MAX_COMMIT_MESSAGE_LENGTH,
        description="The commit message: what the change does and why.",
    )


class RepositoryCommitResult(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    #: The new commit, saved on the catalog's branch whatever the import's outcome.
    model_catalog_revision_id: str
    #: Whether the catalog's import of the new commit finished before the answer. The
    #: import's own outcome is model_catalog.last_fetch_status: a commit whose profiles
    #: do not parse is saved, and its import says why.
    import_finished: bool
    #: The catalog after the import: its current revision, deploy profile counts,
    #: ``last_fetch_status`` and ``last_fetch_reason``.
    model_catalog: dict[str, Any]
    #: Only when import_finished is false: how to wait for the import. Do not commit
    #: again: the commit is saved.
    import_pending_reason: str | None


class DuplicateDeployProfileRequest(BaseModel):
    """Copy one deploy profile's directory to a new directory, in the same catalog or in
    another one without an upstream."""

    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str = Field(
        min_length=1, max_length=64, description="Id of the catalog that holds the profile to copy."
    )
    deploy_profile_path: str = Field(
        min_length=1,
        description="The deploy profile to copy, as GET /api/v1/model-catalog/deploy-profiles/list names it.",
    )
    target_model_catalog_id: str = Field(
        min_length=1,
        max_length=64,
        description=(
            "Id of the catalog the copy goes to: the same catalog, or another one. It "
            "must have no upstream, since a catalog that follows one takes no changes."
        ),
    )
    target_directory: str = Field(
        min_length=1,
        max_length=1024,
        description=(
            "The copy's directory from the target repository's root, such as "
            "'nvidia-rtx-pro-6000-blackwell/my-model'. It must not exist yet. Inside the target "
            "catalog's subdirectory, so the copy is listed as a deploy profile; it is the "
            "copy's deploy_profile_path."
        ),
    )
    target_base_model_catalog_revision_id: str | None = Field(
        description=(
            "The head of the target catalog's branch the copy builds on, as list answers "
            "it for the target; null only for a target nothing was committed to. Refused "
            "(409) when the branch moved."
        ),
    )
    message: str | None = Field(
        default=None,
        max_length=MAX_COMMIT_MESSAGE_LENGTH,
        description="The commit message; without one, it names the source profile.",
    )


class SaveRunningDeployProfileRequest(BaseModel):
    """Save the deploy profile an inference service runs as a new directory of a catalog."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_id: str = Field(
        min_length=1,
        description="The inference service whose own copy of its profile is saved, from GET /api/v1/inference-services/overview.",
    )
    target_model_catalog_id: str = Field(
        min_length=1,
        max_length=64,
        description=(
            "Id of the catalog the profile is saved to. It must have no upstream, since a "
            "catalog that follows one takes no changes."
        ),
    )
    target_directory: str = Field(
        min_length=1,
        max_length=1024,
        description=(
            "The profile's directory from the target repository's root, such as "
            "'nvidia-rtx-pro-6000-blackwell/my-model'. It must not exist yet, and it must be "
            "inside the target catalog's subdirectory; it becomes the deploy_profile_path."
        ),
    )
    target_base_model_catalog_revision_id: str | None = Field(
        description=(
            "The head of the target catalog's branch the commit builds on, as list answers "
            "it for the target; null only for a target nothing was committed to. Refused "
            "(409) when the branch moved."
        ),
    )
    message: str | None = Field(
        default=None,
        max_length=MAX_COMMIT_MESSAGE_LENGTH,
        description="The commit message; without one, it names the inference service.",
    )


class SavedRunningDeployProfile(RepositoryCommitResult):
    #: Whether the service now names the saved profile as the one it runs, so it can be
    #: redeployed after a change there: a service of no catalog, or whose catalog was
    #: removed, does, once the import listed the profile. Any other keeps its catalog.
    inference_service_linked: bool


def _author(user: User) -> tuple[str, str]:
    """Who a commit is by: the account, and the control plane API key when one was used."""
    name = user.username
    if user.control_plane_api_key_id is not None:
        name = f"{user.username} (control plane API key {user.control_plane_api_key_id})"
    return name, user.email or ""


async def _registry_row(database_session: AsyncSession, model_catalog_id: str) -> ModelCatalogRow:
    try:
        return await _require_registry_row(database_session, model_catalog_id)
    except ModelCatalogNotFoundError as error:
        raise HTTPException(status_code=HTTPStatus.NOT_FOUND, detail=str(error)) from error


def _http_error(error: Exception) -> HTTPException:
    if isinstance(error, RepositoryFileConflictError):
        return HTTPException(status_code=HTTPStatus.CONFLICT, detail=str(error))
    if isinstance(error, RepositoryFileChangeError):
        return HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error))
    return HTTPException(
        status_code=status.HTTP_502_BAD_GATEWAY,
        detail=f"The catalog's repository could not be reached: {error}",
    )


async def _import_after_change(
    request: Request,
    response: Response,
    database_session: AsyncSession,
    registry_row: ModelCatalogRow,
    revision: str,
) -> RepositoryCommitResult:
    """Import the new commit and answer with the catalog's outcome."""
    await database_session.commit()
    await start_model_catalog_fetch(registry_row.model_catalog_id, document_object_store_of(request), revision)
    import_finished = await wait_for_model_catalog_import(registry_row.model_catalog_id, FETCH_UPDATES_WAIT_SECONDS)
    await database_session.refresh(registry_row)
    counts = await _current_revision_counts(database_session, registry_row)
    import_pending_reason = None
    if not import_finished:
        response.status_code = HTTPStatus.ACCEPTED
        import_pending_reason = (
            f"The commit {revision} is saved; its import is still running after "
            f"{FETCH_UPDATES_WAIT_SECONDS:.0f} seconds. {WAIT_FOR_IMPORT_STEP}"
        )
    return RepositoryCommitResult(
        model_catalog_revision_id=revision,
        import_finished=import_finished,
        model_catalog=_view_of(registry_row, *counts),
        import_pending_reason=import_pending_reason,
    )


@router.get("/list", **admin_ui(shared_with_agents()))
async def list_catalog_files(
    model_catalog_id: str = Query(..., description=_CATALOG_ID_DESCRIPTION),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> RepositoryFileList:
    """Every file of the catalog's own repository (no other catalog shares it) on the
    branch the catalog imports, by path from the repository's root: deploy profiles,
    journals, anything else. With the commit listed, which a commit names as its
    base_model_catalog_revision_id."""
    registry_row = await _registry_row(database_session, model_catalog_id)
    try:
        revision = await current_branch_commit(registry_row)
        files = [] if revision is None else await list_repository_files(registry_row, revision)
    except (GitCatalogError, RepositoryFileChangeError) as error:
        raise _http_error(error) from error
    from control_plane.catalog_repository_files import UPSTREAM_CHANGE_REFUSED_REASON

    follows_upstream = registry_row.source_location is not None
    return RepositoryFileList(
        model_catalog_id=model_catalog_id,
        model_catalog_revision_id=revision,
        changes_accepted=not follows_upstream,
        changes_refused_reason=UPSTREAM_CHANGE_REFUSED_REASON if follows_upstream else None,
        git_subdirectory=registry_row.git_subdirectory,
        files=files,
    )


@router.get("/read", **shared_with_agents())
async def read_catalog_file(
    model_catalog_id: str = Query(..., description=_CATALOG_ID_DESCRIPTION),
    path: str = Query(..., description="The file's path from the repository's root, as list answers it."),
    model_catalog_revision_id: str | None = Query(
        None,
        description="The commit to read at; without one, the head of the catalog's branch now.",
    ),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> RepositoryFileContent:
    """One file of the catalog's own repository, with the commit it was read at: a text file
    in ``content``, any other file (a logo, a sample audio file) in ``content_base64`` with
    its ``media_type``. A file larger than 1 MiB is refused (422); clone the repository
    with git for that one."""
    registry_row = await _registry_row(database_session, model_catalog_id)
    try:
        commit = model_catalog_revision_id or await current_branch_commit(registry_row)
        if commit is None:
            raise RepositoryFileChangeError("Nothing was committed to this catalog yet, so it holds no files.")
        content = await read_repository_file(registry_row, commit, path)
    except (GitCatalogError, RepositoryFileChangeError) as error:
        raise _http_error(error) from error
    try:
        text = content.decode("utf-8")
    except UnicodeDecodeError:
        text = None  # Not a failure: the file is binary, and answered as one.
    return RepositoryFileContent(
        model_catalog_id=model_catalog_id,
        model_catalog_revision_id=commit,
        path=path,
        size_bytes=len(content),
        sha256=hashlib.sha256(content).hexdigest(),
        content=text,
        content_base64=base64.b64encode(content).decode("ascii") if text is None else None,
        media_type=media_type_of_bytes(content) if text is None else None,
    )


@router.post("/commit", **admin_ui(audited("model-catalog.commit-files")))
async def commit_catalog_files(
    change_request: RepositoryCommitRequest,
    request: Request,
    response: Response,
    authenticated_user: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> RepositoryCommitResult:
    """Make one git commit on the catalog's own repository: create, replace and delete
    files (a directory in delete_paths deletes everything under it), then import the
    commit. Paths are from the repository's root; no other catalog shares the
    repository. 200 once the import finished, with the new model_catalog_revision_id
    and the import's outcome (model_catalog.last_fetch_status). 202 when the import
    still runs after FETCH_UPDATES_WAIT_SECONDS: the commit is saved, so do not commit
    again; import_pending_reason says how to wait. Refused for a catalog that follows an
    upstream (422) and when the branch moved since base_model_catalog_revision_id
    (409). A commit is never undone; a later commit changes it back."""
    registry_row = await _registry_row(database_session, change_request.model_catalog_id)
    author_name, author_email = _author(authenticated_user)
    try:
        revision = await commit_repository_change(
            registry_row,
            base_revision=change_request.base_model_catalog_revision_id,
            writes=change_request.write_files,
            deletes=change_request.delete_paths,
            message=change_request.message,
            author_name=author_name,
            author_email=author_email,
        )
    except (GitCatalogError, RepositoryFileChangeError) as error:
        raise _http_error(error) from error
    await record_audit(
        database_session,
        action="model-catalog.commit-files",
        trigger=AuditTrigger(kind="api", context={"method": "POST", "route": "/api/v1/model-catalog/catalogs/files/commit"}),
        actor=UserActor.of(authenticated_user),
        client_ip=source_address_of(request),
        targets=[AuditTarget(kind="model-catalog", id=registry_row.model_catalog_id)],
        parameters={
            "revision": revision,
            "base_model_catalog_revision_id": change_request.base_model_catalog_revision_id,
            "written_paths": [write.path for write in change_request.write_files],
            "deleted_paths": change_request.delete_paths,
            "message": change_request.message,
        },
        outcome="succeeded",
    )
    return await _import_after_change(request, response, database_session, registry_row, revision)


def _new_profile_directory(target_row: ModelCatalogRow, target_directory: str) -> str:
    """The directory a new profile goes to; refused outside the catalog's subdirectory,
    where nothing would list it."""
    target_directory = target_directory.strip("/")
    validate_repository_path(target_directory)
    if target_row.git_subdirectory and not (
        target_directory == target_row.git_subdirectory
        or target_directory.startswith(f"{target_row.git_subdirectory}/")
    ):
        raise RepositoryFileChangeError(
            f"The directory {target_directory!r} is outside the target catalog's "
            f"subdirectory {target_row.git_subdirectory!r}, so the copy would not be "
            f"listed as a deploy profile. Put it under {target_row.git_subdirectory}/."
        )
    return target_directory


@router.post("/duplicate-deploy-profile", **admin_ui(audited("deploy-profile.duplicate")))
async def duplicate_deploy_profile(
    duplicate_request: DuplicateDeployProfileRequest,
    request: Request,
    response: Response,
    authenticated_user: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> RepositoryCommitResult:
    """Copy one deploy profile's whole directory, as the catalog lists it now (at the
    catalog's current model_catalog_revision_id), to a new directory: in the same
    catalog or in another catalog without an upstream. target_directory is from the
    target repository's root and must not exist; it must be inside the target catalog's
    subdirectory. One git commit on the target catalog, imported before the answer, as
    commit answers. The copy is a new deploy profile; its deploy_profile_path is
    target_directory."""
    source_row = await _registry_row(database_session, duplicate_request.model_catalog_id)
    target_row = await _registry_row(database_session, duplicate_request.target_model_catalog_id)
    from control_plane.catalog import built_deploy_profile_or_refusal

    index_row = await built_deploy_profile_or_refusal(
        database_session, source_row.model_catalog_id, duplicate_request.deploy_profile_path
    )
    if index_row is None:
        raise HTTPException(
            status_code=HTTPStatus.NOT_FOUND,
            detail=(
                f"Model catalog {source_row.model_catalog_id!r} holds no deploy profile "
                f"{duplicate_request.deploy_profile_path!r}. List them with GET "
                "/api/v1/model-catalog/deploy-profiles/list."
            ),
        )
    target_directory = duplicate_request.target_directory
    source_directory = profile_directory_of(index_row.marker_path, source_row.git_subdirectory)
    try:
        target_directory = _new_profile_directory(target_row, target_directory)
        source_revision = index_row.model_catalog_revision_id
        if target_row.model_catalog_id == source_row.model_catalog_id and (
            target_directory == source_directory or target_directory.startswith(f"{source_directory}/")
        ):
            raise RepositoryFileChangeError(
                f"The copy's directory {target_directory!r} is the profile's own directory "
                "or inside it; name a new directory beside it."
            )
        author_name, author_email = _author(authenticated_user)
        revision = await commit_repository_change(
            target_row,
            base_revision=duplicate_request.target_base_model_catalog_revision_id,
            writes=[],
            deletes=[],
            copies=[
                RepositoryDirectoryCopy(
                    source_model_catalog_id=repository_catalog_id(source_row),
                    source_revision=source_revision,
                    source_directory=source_directory,
                    target_directory=target_directory,
                )
            ],
            message=duplicate_request.message
            or (
                f"Duplicate deploy profile {duplicate_request.deploy_profile_path} of catalog "
                f"{source_row.name or source_row.model_catalog_id} at {source_revision[:12]}"
            ),
            author_name=author_name,
            author_email=author_email,
        )
    except (GitCatalogError, RepositoryFileChangeError) as error:
        raise _http_error(error) from error
    await record_audit(
        database_session,
        action="deploy-profile.duplicate",
        trigger=AuditTrigger(
            kind="api",
            context={"method": "POST", "route": "/api/v1/model-catalog/catalogs/files/duplicate-deploy-profile"},
        ),
        actor=UserActor.of(authenticated_user),
        client_ip=source_address_of(request),
        targets=[
            AuditTarget(kind="model-catalog", id=source_row.model_catalog_id),
            AuditTarget(kind="model-catalog", id=target_row.model_catalog_id),
        ],
        parameters={
            "deploy_profile_path": duplicate_request.deploy_profile_path,
            "source_revision": index_row.model_catalog_revision_id,
            "target_directory": target_directory,
            "revision": revision,
        },
        outcome="succeeded",
    )
    return await _import_after_change(request, response, database_session, target_row, revision)


@router.post(
    "/save-running-deploy-profile",
    # No admin_ui(): no page calls it.
    openapi_extra={
        **audited("deploy-profile.save-running")["openapi_extra"],
        **conditional_permission(
            Permission.INFERENCE_SERVICES_READ, "every call: it reads what the service runs"
        )["openapi_extra"],
    },
)
async def save_running_deploy_profile(
    save_request: SaveRunningDeployProfileRequest,
    request: Request,
    response: Response,
    authenticated_user: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> SavedRunningDeployProfile:
    """Save the deploy profile an inference service runs into a catalog without an
    upstream, as a new directory: every file of the service's own copy, byte for byte, in
    one git commit, imported before the answer as commit answers.

    For a service whose profile was sent with its deploy and is in no catalog, whose
    catalog was removed, or whose files were replaced at deploy. What is saved is the copy stored at the deploy, which
    every replica runs; the values of env files are not part of it. The running service is
    not touched: no replica restarts. A service of no catalog, or whose catalog was
    removed, then names the saved profile as the one it runs (``inference_service_linked``
    true), so changing the profile there and POST /api/v1/inference-services/redeploy
    works. A service whose catalog is registered goes on naming that one: deploy the saved profile as a new service to run it from here.
    Refused (422) when the directory exists, lies outside the catalog's subdirectory, or
    the catalog follows an upstream; nothing is committed then."""
    if not holds_permission(authenticated_user, Permission.INFERENCE_SERVICES_READ):
        raise permission_refusal(authenticated_user, Permission.INFERENCE_SERVICES_READ)
    service = await database_session.get(DesiredInferenceServiceRow, save_request.inference_service_id)
    if service is None:
        raise HTTPException(
            status_code=HTTPStatus.NOT_FOUND,
            detail=(
                f"Inference service {save_request.inference_service_id} is not deployed. List "
                "the services with GET /api/v1/inference-services/overview."
            ),
        )
    target_row = await _registry_row(database_session, save_request.target_model_catalog_id)
    snapshot_digest = service.deployed_profile_snapshot_digest
    try:
        files = await read_deployed_profile_snapshot(document_object_store_of(request), snapshot_digest)
    except DeployedProfileSnapshotError as error:
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=f"The deploy profile inference service {service.inference_service_id} runs cannot be read. {error}",
        ) from error
    try:
        target_directory = _new_profile_directory(target_row, save_request.target_directory)
        head = await current_branch_commit(target_row)
        if head is not None and any(
            entry.path == target_directory or entry.path.startswith(f"{target_directory}/")
            for entry in await list_repository_files(target_row, head)
        ):
            raise RepositoryFileChangeError(
                f"The catalog already holds {target_directory!r}; name a directory that does "
                "not exist yet."
            )
        author_name, author_email = _author(authenticated_user)
        revision = await commit_repository_change(
            target_row,
            base_revision=save_request.target_base_model_catalog_revision_id,
            writes=[
                RepositoryFileWrite(
                    path=f"{target_directory}/{path}",
                    content_base64=base64.b64encode(content).decode("ascii"),
                )
                for path, content in sorted(files.items())
            ],
            deletes=[],
            message=save_request.message
            or f"Save the deploy profile inference service {service.inference_service_id} runs",
            author_name=author_name,
            author_email=author_email,
        )
    except (GitCatalogError, RepositoryFileChangeError) as error:
        raise _http_error(error) from error
    await record_audit(
        database_session,
        action="deploy-profile.save-running",
        trigger=AuditTrigger(
            kind="api",
            context={"method": "POST", "route": "/api/v1/model-catalog/catalogs/files/save-running-deploy-profile"},
        ),
        actor=UserActor.of(authenticated_user),
        client_ip=source_address_of(request),
        targets=[
            AuditTarget(kind="inference-service", id=service.inference_service_id),
            AuditTarget(kind="model-catalog", id=target_row.model_catalog_id),
        ],
        parameters={
            "deployed_profile_snapshot_digest": snapshot_digest,
            "target_directory": target_directory,
            "revision": revision,
        },
        outcome="succeeded",
    )
    saved = await _import_after_change(request, response, database_session, target_row, revision)
    linked = await _link_service_to_saved_profile(
        database_session, service, target_row.model_catalog_id, target_directory, revision
    )
    return SavedRunningDeployProfile(**dict(saved), inference_service_linked=linked)


async def _link_service_to_saved_profile(
    database_session: AsyncSession,
    service: DesiredInferenceServiceRow,
    model_catalog_id: str,
    deploy_profile_path: str,
    revision: str,
) -> bool:
    """Name the saved profile on a service of no catalog, or whose catalog was removed,
    once the target catalog lists exactly the content the service runs. Never on a service
    whose catalog is registered: that one stays its source."""
    await database_session.refresh(service)
    if (
        service.model_catalog_id is not None
        and await database_session.get(ModelCatalogRow, service.model_catalog_id) is not None
    ):
        return False
    listed = (
        await model_catalog_built_states.deploy_profiles_of(
            database_session, {model_catalog_id}, skip_failed=True, wait_for_current=True
        )
    ).get((model_catalog_id, deploy_profile_path))
    if listed is None or listed.deploy_profile_digest != service.deployed_profile_snapshot_digest:
        return False
    service.model_catalog_id = model_catalog_id
    service.model_catalog_revision_id = revision
    service.deploy_profile_path = deploy_profile_path
    service.deploy_profile_digest = listed.deploy_profile_digest
    await database_session.commit()
    return True
