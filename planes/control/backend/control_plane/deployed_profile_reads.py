"""The files a deploy ran, readable after its service is removed
(docs/proposals/deployed-profiles.md).

A deployed profile is named by its snapshot digest (``control_plane.tree_digest``), or
by an inference service or a replica that ran it. The snapshot in object storage holds
the files; the audit log says which deploys ran them, also of removed services.
"""

import asyncio
import difflib
from collections.abc import Collection
from datetime import datetime

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import Text, cast, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import replaced_for_agents, shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.auth import require_permission
from control_plane.catalog import (
    MAX_VIEWABLE_DEPLOY_PROFILE_FILE_BYTES,
    DeployProfileFileNode,
    _default_open_path,
    _deploy_profile_file_tree,
    deploy_profile_file_language,
)
from control_plane.catalog_repository_files import RepositoryFileChangeError, read_repository_directory
from control_plane.database import get_session
from control_plane.deployed_profile_snapshots import (
    MAX_DEPLOYED_PROFILE_SNAPSHOT_BYTES,
    DeployedProfileSnapshotError,
    read_deployed_profile_snapshot,
)
from control_plane.document_object_store import DocumentObjectStore, document_object_store_of
from control_plane.catalog_git import GitCatalogError
from control_plane.models import ControlPlaneAuditLogRow, DesiredInferenceServiceRow, ModelCatalogRow
from control_plane.permissions import Permission
from control_plane.schemas import User
from control_plane.stored_moments import as_utc
from control_plane.tree_digest import tree_digest

router = APIRouter(prefix="/api/v1/inference-services/deployed-profiles", tags=["inference-services"])

_STRICT = ConfigDict(extra="forbid", strict=True)

_DIGEST_PREFIX = "tree-"
_DEPLOY = "inference-service.deploy"
_REDEPLOY = "inference-service.redeploy"
_UPGRADE_REDEPLOY = "inference-service.redeploy-renamed-model-weights"
#: The actions after which a service runs the files their record names.
_DEPLOYS = (_DEPLOY, _REDEPLOY, _UPGRADE_REDEPLOY)
_SET_REPLICAS = "inference-service.set-replicas"

#: The most text of all diffs of one answer, and the most file and deploy rows.
DIFFS_MAXIMUM_CHARACTERS = 3500
FILES_MAXIMUM_ROWS = 20
DEPLOYS_MAXIMUM_ROWS = 3


class GetDeployedProfileRequest(BaseModel):
    model_config = _STRICT

    deployed_profile: str = Field(
        min_length=1,
        max_length=80,
        description=(
            "Which one: the id of an inference service (its newest deploy) or of a replica, "
            "running or removed, or the digest itself (deployed_profile_snapshot_digest, tree-...)."
        ),
    )
    compare_with: str | None = Field(
        default=None,
        min_length=1,
        max_length=80,
        description=(
            "Another deployed profile, named the same way: the diffs are then from that "
            "one (-) to this one (+)."
        ),
    )
    content_paths: list[str] = Field(
        default_factory=list,
        max_length=200,
        description="Also answer the whole content of these files, e.g. ['compose.yaml'].",
    )


class DeployedProfileFile(BaseModel):
    model_config = _STRICT

    path: str
    #: None for a file only the compared version has.
    size_bytes: int | None
    #: edited, added or removed against the compared version; None when it is the same, and
    #: when there is nothing to compare with.
    change: str | None
    diff: str | None
    #: None unless content_paths names the file, and for a file that is not text.
    content: str | None


class DeployOfTheseFiles(BaseModel):
    model_config = _STRICT

    deployed_at: datetime
    inference_service_id: str
    routing_model_id: str | None
    model_catalog_id: str | None
    deploy_profile_path: str | None
    #: The catalog commit; None when the deploy's record does not hold it.
    model_catalog_revision_id: str | None
    #: Whether the service is removed.
    removed: bool


class DeployedProfileAnswer(BaseModel):
    model_config = _STRICT

    deployed_profile_snapshot_digest: str
    #: Whether the operator edited the catalog's files for the deploy; None when no record
    #: says it.
    edited_at_deploy: bool | None
    #: What change and diff compare with: "catalog", the other digest, or None.
    compared_with: str | None
    not_compared_reason: str | None
    #: Why no catalog shows the profile these files came from now, such as its removal;
    #: None when its catalog does.
    catalog_profile_unavailable_reason: str | None
    files: list[DeployedProfileFile]
    files_total: int
    deploys_of_these_files: list[DeployOfTheseFiles]
    deploys_of_these_files_total: int


class _Deploy(BaseModel):
    """One audit record that says which files a service ran from then on."""

    model_config = _STRICT

    row: DeployOfTheseFiles
    digest: str
    catalog_digest: str | None


def _target_ids(row: ControlPlaneAuditLogRow, kind: str) -> list[str]:
    return [target["id"] for target in row.targets if target.get("kind") == kind]


async def _records(
    database_session: AsyncSession, actions: Collection[str], text_column: object, text: str
) -> list[ControlPlaneAuditLogRow]:
    """The successful records of these actions whose targets or parameters hold the text,
    the oldest first."""
    audit = ControlPlaneAuditLogRow
    return list(
        await database_session.scalars(
            select(audit)
            .where(audit.action.in_(actions), audit.outcome == "succeeded")
            .where(cast(text_column, Text).contains(text, autoescape=True))  # type: ignore[arg-type]
            .order_by(audit.occurred_at)
        )
    )


def _deploy_of(row: ControlPlaneAuditLogRow, running: Collection[str]) -> _Deploy | None:
    parameters = row.parameters or {}
    digest = parameters.get("deployed_profile_snapshot_digest")
    services = _target_ids(row, "inference-service")
    occurred_at = as_utc(row.occurred_at)
    if digest is None or not services or occurred_at is None:
        return None
    return _Deploy(
        row=DeployOfTheseFiles(
            deployed_at=occurred_at,
            inference_service_id=services[0],
            routing_model_id=row.routing_model_id,
            model_catalog_id=parameters.get("model_catalog_id"),
            deploy_profile_path=parameters.get("deploy_profile_path"),
            model_catalog_revision_id=parameters.get("model_catalog_revision_id"),
            removed=services[0] not in running,
        ),
        digest=digest,
        # A redeploy runs the catalog's files as they are; an edited service refuses it.
        catalog_digest=digest if row.action == _REDEPLOY else parameters.get("deploy_profile_digest"),
    )


async def _digest_named(database_session: AsyncSession, name: str) -> str:
    """The digest of the deployed profile a digest, a service id or a replica id names."""
    if name.startswith(_DIGEST_PREFIX):
        return name
    audit = ControlPlaneAuditLogRow
    service_id: str | None = None
    before: datetime | None = None
    created = [
        row
        for row in await _records(database_session, (*_DEPLOYS, _SET_REPLICAS), audit.targets, name)
        if name in _target_ids(row, "inference-service-replica") + _target_ids(row, "inference-service")
    ]
    for row in created:
        if name in _target_ids(row, "inference-service"):
            service_id = name
            break
        # The oldest record that names a replica created it; a later one can remove it.
        found = _deploy_of(row, ())
        if found is not None:
            return found.digest
        if row.action != _SET_REPLICAS:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail=f"The record of the deploy that created replica {name!r} does not say which files it ran.",
            )
        service_id, before = _target_ids(row, "inference-service")[0], row.occurred_at
        break
    if service_id is not None:
        # The newest deploy of the service, or the one before the replica was added.
        deploys = [
            found
            for row in await _records(database_session, _DEPLOYS, audit.targets, service_id)
            if (before is None or row.occurred_at <= before) and (found := _deploy_of(row, ())) is not None
        ]
        if deploys:
            return deploys[-1].digest
    running = await database_session.get(DesiredInferenceServiceRow, name)
    if running is not None:
        return running.deployed_profile_snapshot_digest
    raise HTTPException(
        status_code=status.HTTP_404_NOT_FOUND,
        detail=(
            f"No deploy names {name!r}. Give a digest (tree-...), or the full id of an "
            "inference service or replica, as inference_services replica_events_search answers them."
        ),
    )


async def _files_of(object_store: DocumentObjectStore, digest: str) -> dict[str, bytes] | None:
    try:
        return await read_deployed_profile_snapshot(object_store, digest)
    except DeployedProfileSnapshotError:
        return None


async def _catalog_files(
    database_session: AsyncSession, object_store: DocumentObjectStore, deploy: _Deploy
) -> dict[str, bytes] | None:
    """The catalog's version a deploy edited: the copy kept beside it, else the catalog's
    repository, at the deploy's commit or the current one, when its digest matches."""
    if deploy.catalog_digest is None:
        return None
    kept = await _files_of(object_store, deploy.catalog_digest)
    if kept is not None:
        return kept
    row = deploy.row
    if row.model_catalog_id is None or row.deploy_profile_path is None:
        return None
    catalog = await database_session.get(ModelCatalogRow, row.model_catalog_id)
    if catalog is None:
        return None
    for commit in (row.model_catalog_revision_id, catalog.current_model_catalog_revision_id):
        if commit is None:
            continue
        try:
            files = await read_repository_directory(
                catalog, commit, row.deploy_profile_path, max_total_bytes=MAX_DEPLOYED_PROFILE_SNAPSHOT_BYTES
            )
        except (GitCatalogError, RepositoryFileChangeError):
            continue  # Said in the answer: not_compared_reason.
        if await asyncio.to_thread(tree_digest, files) == deploy.catalog_digest:
            return files
    return None


def _text(content: bytes | None) -> str | None:
    if content is None:
        return ""
    try:
        return content.decode("utf-8")
    except UnicodeDecodeError:
        return None


def _change(before: bytes | None, after: bytes | None) -> str | None:
    if before == after:
        return None
    return "added" if before is None else "removed" if after is None else "edited"


def _diff(before: bytes | None, after: bytes | None, context_lines: int = 1) -> str | None:
    old, new = _text(before), _text(after)
    if old is None or new is None:
        return None
    lines = difflib.unified_diff(old.splitlines(), new.splitlines(), lineterm="", n=context_lines)
    return "\n".join(list(lines)[2:])  # without the two file name lines: the row names it


def deployed_profile_files(
    files: dict[str, bytes], compared: dict[str, bytes] | None, content_paths: Collection[str]
) -> list[DeployedProfileFile]:
    """The rows, the changed files first; the diffs together at most
    DIFFS_MAXIMUM_CHARACTERS, a cut one saying so."""
    left = DIFFS_MAXIMUM_CHARACTERS
    rows: list[DeployedProfileFile] = []
    changes = {
        path: _change(compared.get(path), files.get(path)) if compared is not None else None
        for path in {*files, *(compared or {})}
    }
    for path in sorted(changes, key=lambda path: (changes[path] is None, path)):
        content = files.get(path)
        diff = None
        if changes[path] is not None and compared is not None:
            diff = _diff(compared.get(path), content)
            if diff is not None and len(diff) > left:
                diff = f"{diff[:left]}\n[diff cut: content_paths answers the file]"
            left = max(0, left - len(diff or ""))
        rows.append(
            DeployedProfileFile(
                path=path,
                size_bytes=len(content) if content is not None else None,
                change=changes[path],
                diff=diff,
                content=_text(content) if path in content_paths and content is not None else None,
            )
        )
    return rows


async def _deploys_of(database_session: AsyncSession, digest: str) -> list[_Deploy]:
    """Every deploy that ran exactly these files, the newest first."""
    running = set(await database_session.scalars(select(DesiredInferenceServiceRow.inference_service_id)))
    return [
        found
        for row in await _records(
            database_session, _DEPLOYS, ControlPlaneAuditLogRow.parameters, digest
        )
        if (found := _deploy_of(row, running)) is not None and found.digest == digest
    ][::-1]


def _edited_at_deploy(digest: str, deploys: list[_Deploy]) -> bool | None:
    """None when no record says it."""
    if not deploys or deploys[0].catalog_digest is None:
        return None
    return deploys[0].catalog_digest != digest


async def _catalog_version(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    files: dict[str, bytes],
    digest: str,
    deploys: list[_Deploy],
) -> tuple[dict[str, bytes] | None, str | None]:
    """The catalog's version of the files the newest deploy ran, or why it is not known."""
    if not deploys:
        return None, "No audit record names the deploy, so the catalog's version is not known."
    if deploys[0].row.model_catalog_id is None:
        return None, "The files were sent with the deploy: they are in no catalog."
    if _edited_at_deploy(digest, deploys) is False:
        return files, None
    compared = await _catalog_files(database_session, object_store, deploys[0])
    if compared is None:
        return None, "The catalog no longer holds the version that was deployed."
    return compared, None


@router.post("/get", **shared_with_agents())
async def get_deployed_profile(
    get_request: GetDeployedProfileRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployedProfileAnswer:
    """The files a deploy ran, the operator's edits included; kept after the service is
    removed. Each edited file with its diff from the version it was deployed from (- catalog,
    + deployed), or not_compared_reason. catalog_profile_unavailable_reason is null while the
    catalog still shows the profile. content is null until content_paths names the file.

    Holds no secrets: env files are not part of a profile. deploys_of_these_files = every
    deploy that ran exactly these files, newest first.
    """
    object_store = document_object_store_of(request)
    digest, files = await _kept_files(database_session, object_store, get_request.deployed_profile)
    unknown = sorted(set(get_request.content_paths) - set(files))
    if unknown:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=f"It holds no file {', '.join(unknown)}. Its files: {', '.join(sorted(files))}.",
        )
    deploys = await _deploys_of(database_session, digest)
    edited = _edited_at_deploy(digest, deploys)
    compared: dict[str, bytes] | None = None
    compared_with: str | None = None
    reason: str | None = None
    if get_request.compare_with is not None:
        compared_with, compared = await _kept_files(database_session, object_store, get_request.compare_with)
    else:
        compared, reason = await _catalog_version(database_session, object_store, files, digest, deploys)
        compared_with = "catalog" if compared is not None else None
    catalog_profile = await _catalog_profile_of(database_session, deploys)
    rows = deployed_profile_files(files, compared, get_request.content_paths)
    shown = [row for index, row in enumerate(rows) if index < FILES_MAXIMUM_ROWS or row.content is not None]
    return DeployedProfileAnswer(
        deployed_profile_snapshot_digest=digest,
        edited_at_deploy=edited,
        compared_with=compared_with,
        not_compared_reason=reason,
        catalog_profile_unavailable_reason=(
            catalog_profile.unavailable_reason
            if catalog_profile is not None
            else "No record names a catalog these files came from."
        ),
        files=shown,
        files_total=len(rows),
        deploys_of_these_files=[each.row for each in deploys[:DEPLOYS_MAXIMUM_ROWS]],
        deploys_of_these_files_total=len(deploys),
    )


class ListDeployedProfileFilesRequest(BaseModel):
    model_config = _STRICT

    deployed_profile: str = Field(
        min_length=1,
        max_length=80,
        description="Its digest, or the id of an inference service or a replica that ran it.",
    )


class CatalogProfileOfDeploy(BaseModel):
    """The deploy profile the files came from, at the commit they were deployed from."""

    model_config = _STRICT

    model_catalog_id: str
    deploy_profile_path: str
    #: None when the deploy's record does not hold it.
    model_catalog_revision_id: str | None
    #: Why the catalog cannot show the profile now, such as its removal; None when it can.
    unavailable_reason: str | None


class DeployedProfileFiles(BaseModel):
    model_config = _STRICT

    deployed_profile_snapshot_digest: str
    edited_at_deploy: bool | None
    #: Why there are no changes to show; None when the files were compared with the
    #: catalog's version.
    not_compared_reason: str | None
    #: edited, added or removed, by path; a file it does not name is the catalog's.
    changes: dict[str, str]
    #: The first changed file the page can show, else the one a deploy profile opens with.
    default_open_path: str
    #: The files that ran, and those the operator removed.
    files: list[DeployProfileFileNode]
    #: None for files that came from no catalog, and when no record names the deploy.
    catalog_profile: CatalogProfileOfDeploy | None
    deploys_of_these_files: list[DeployOfTheseFiles]
    deploys_of_these_files_total: int


class ReadDeployedProfileFileRequest(BaseModel):
    model_config = _STRICT

    deployed_profile: str = Field(
        min_length=1,
        max_length=80,
        description="Its digest, or the id of an inference service or a replica that ran it.",
    )
    path: str = Field(min_length=1, max_length=2048, description="A file's path, as list-files answers it.")


class DeployedProfileFileContent(BaseModel):
    model_config = _STRICT

    path: str
    language: str
    #: The file as it ran; None for one the operator removed.
    content: str | None
    #: edited, added or removed; None when it is the catalog's file, and when there was
    #: nothing to compare with (not_compared_reason).
    change: str | None
    #: The whole diff from the catalog's file (-) to the deployed one (+), like `diff -u`
    #: without its two file name lines; None when change is.
    diff: str | None
    not_compared_reason: str | None


#: The most deploys the page lists.
PAGE_DEPLOYS_MAXIMUM_ROWS = 50


async def _catalog_profile_of(
    database_session: AsyncSession, deploys: list[_Deploy]
) -> CatalogProfileOfDeploy | None:
    """The profile the newest deploy came from, and whether its catalog still shows it."""
    row = deploys[0].row if deploys else None
    if row is None or row.model_catalog_id is None or row.deploy_profile_path is None:
        return None
    from control_plane.model_catalog_built_state import ModelCatalogBuildError, model_catalog_built_states

    catalog = await database_session.get(ModelCatalogRow, row.model_catalog_id)
    reason: str | None = None
    if catalog is None:
        reason = "Its model catalog was removed."
    elif not catalog.enabled:
        reason = "Its model catalog is disabled."
    else:
        try:
            listed = await model_catalog_built_states.deploy_profiles_of(
                database_session, {row.model_catalog_id}
            )
        except ModelCatalogBuildError as error:
            reason = f"Its model catalog could not be read: {error}"
        else:
            if (row.model_catalog_id, row.deploy_profile_path) not in listed:
                reason = "The profile was removed from its model catalog."
    commit = row.model_catalog_revision_id
    if commit is None:
        # An older record lacks the commit; a service that still runs these files has it.
        service = await database_session.get(DesiredInferenceServiceRow, row.inference_service_id)
        if service is not None and service.deployed_profile_snapshot_digest == deploys[0].digest:
            commit = service.model_catalog_revision_id
    return CatalogProfileOfDeploy(
        model_catalog_id=row.model_catalog_id,
        deploy_profile_path=row.deploy_profile_path,
        model_catalog_revision_id=commit,
        unavailable_reason=reason,
    )


async def _kept_files(
    database_session: AsyncSession, object_store: DocumentObjectStore, name: str
) -> tuple[str, dict[str, bytes]]:
    """The digest a name stands for, and the files kept under it; 404 when there are none."""
    digest = await _digest_named(database_session, name)
    files = await _files_of(object_store, digest)
    if files is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"The control plane keeps no deployed profile {digest!r}. Give the whole digest.",
        )
    return digest, files


def _first_viewable(nodes: list[DeployProfileFileNode], changes: Collection[str]) -> str | None:
    """The first changed file the page can show, in the tree's order."""
    for node in nodes:
        if node.kind == "directory":
            found = _first_viewable(node.children, changes)
            if found is not None:
                return found
        elif node.viewable and node.path in changes:
            return node.path
    return None


@router.post("/list-files", **admin_ui(replaced_for_agents("inference_services.deployed_profiles_get")))
async def list_deployed_profile_files(
    list_request: ListDeployedProfileFilesRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployedProfileFiles:
    """The files a deploy ran as a tree, which of them the operator changed, and whether
    the deploy profile they came from is still in its catalog. Reads only; answers after
    the service, the profile or the catalog is removed."""
    object_store = document_object_store_of(request)
    digest, files = await _kept_files(database_session, object_store, list_request.deployed_profile)
    deploys = await _deploys_of(database_session, digest)
    compared, reason = await _catalog_version(database_session, object_store, files, digest, deploys)
    every = {**(compared or {}), **files}
    changes = {
        path: change
        for path in sorted(every)
        if compared is not None and (change := _change(compared.get(path), files.get(path))) is not None
    }
    tree = _deploy_profile_file_tree({path: len(content) for path, content in every.items()})
    return DeployedProfileFiles(
        deployed_profile_snapshot_digest=digest,
        edited_at_deploy=_edited_at_deploy(digest, deploys),
        not_compared_reason=reason,
        changes=changes,
        default_open_path=_first_viewable(tree, changes) or _default_open_path(tree, "ai-deploy.yaml"),
        files=tree,
        catalog_profile=await _catalog_profile_of(database_session, deploys),
        deploys_of_these_files=[each.row for each in deploys[:PAGE_DEPLOYS_MAXIMUM_ROWS]],
        deploys_of_these_files_total=len(deploys),
    )


@router.post("/read-file", **admin_ui(replaced_for_agents("inference_services.deployed_profiles_get")))
async def read_deployed_profile_file(
    read_request: ReadDeployedProfileFileRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployedProfileFileContent:
    """One file a deploy ran, whole, with its whole diff from the catalog's version. Reads only."""
    object_store = document_object_store_of(request)
    digest, files = await _kept_files(database_session, object_store, read_request.deployed_profile)
    compared, reason = await _catalog_version(
        database_session, object_store, files, digest, await _deploys_of(database_session, digest)
    )
    path = read_request.path
    after, before = files.get(path), (compared or {}).get(path)
    if after is None and before is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"The deployed profile holds no file {path!r}. Its files: {', '.join(sorted(files))}.",
        )
    language = deploy_profile_file_language(path)
    size = max(len(after or b""), len(before or b""))
    refusal: str | None = None
    if language is None:
        refusal = "is not a type this page displays; it shows YAML, JSON, Markdown and text files."
    elif size > MAX_VIEWABLE_DEPLOY_PROFILE_FILE_BYTES:
        refusal = f"is {size} bytes, more than the {MAX_VIEWABLE_DEPLOY_PROFILE_FILE_BYTES} bytes this page displays."
    elif _text(after) is None or _text(before) is None:
        refusal = "is not UTF-8 text, so this page cannot display it."
    if language is None or refusal is not None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=f"The file {path!r} {refusal}"
        )
    change = _change(before, after) if compared is not None else None
    return DeployedProfileFileContent(
        path=path,
        language=language,
        content=_text(after) if after is not None else None,
        change=change,
        diff=_diff(before, after, context_lines=3) if change is not None else None,
        not_compared_reason=reason,
    )
