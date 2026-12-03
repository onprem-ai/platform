"""The checker over HTTP and MCP: check a deploy profile's files, or a catalog profile.

``POST /api/v1/model-catalog/deploy-profiles/check`` runs the deploy profile checker on
either the files a caller sends (a profile being written, before any push) or a profile
already in a catalog (by its catalog and id), and answers the whole report. It reads
only: nothing is stored, and nothing it finds blocks anything. Being a JSON command
route, it is also the MCP tool an agent writing a profile calls
(``mcp_endpoint``: every such route is one).
"""

from __future__ import annotations

import base64
import binascii
from typing import Annotated

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field, model_validator
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.admin_ui import admin_ui
from control_plane.auth import Permission, User, require_permission
from control_plane.database import get_session
from control_plane.deploy_profile_checks.catalog import files_of_profile
from control_plane.deploy_profile_checks.registry import check_profile
from control_plane.deploy_profile_checks.report import CheckReport
from control_plane.document_object_store import (
    document_object_store_of,
    model_catalog_object_key,
)
from control_plane.models import ModelCatalogRow

router = APIRouter(prefix="/api/v1/model-catalog/deploy-profiles", tags=["model-catalog"])

#: The bounds on files sent to be checked: a deploy profile is a marker, a compose
#: file, a few OpenAPI documents and small container files.
MAX_CHECKED_FILE_COUNT = 200
MAX_CHECKED_TOTAL_BYTES = 8 * (1 << 20)


class CheckDeployProfileRequest(BaseModel):
    """Either the profile's files, or a profile in a catalog -- exactly one."""

    model_config = ConfigDict(extra="forbid", strict=True)

    files: dict[str, str] | None = Field(
        default=None,
        description=(
            "The profile's files by their path relative to the profile directory "
            "(ai-deploy.yaml, compose.yaml, api/..., container-files/...), each as its UTF-8 "
            "text. Send this to check a profile being written, before any push. A "
            "binary file is sent in files_base64 instead."
        ),
    )
    files_base64: dict[str, str] | None = Field(
        default=None,
        description="Binary files of the profile, by relative path, each base64-encoded.",
    )
    model_catalog_id: str | None = Field(
        default=None,
        description=(
            "Check a profile already in this catalog, at the catalog's current "
            "revision (from GET /api/v1/model-catalog/catalogs/list)."
        ),
    )
    deploy_profile_path: str | None = Field(
        default=None,
        description=(
            "With model_catalog_id: the profile in that catalog, by its directory's path from "
            "the repository's root (the deploy_profile_path of an entry of GET "
            "/api/v1/model-catalog/deploy-profiles/list). With files: optional, only the "
            "path the report carries; the files are always one profile."
        ),
    )

    @model_validator(mode="after")
    def _one_source(self) -> CheckDeployProfileRequest:
        sends_files = self.files is not None or self.files_base64 is not None
        names_catalog = self.model_catalog_id is not None
        if sends_files == names_catalog:
            raise ValueError(
                "send either the profile's files (files, files_base64) or a catalog "
                "profile (model_catalog_id and deploy_profile_path), not both and not neither"
            )
        if names_catalog and self.deploy_profile_path is None:
            raise ValueError("a catalog profile needs its deploy_profile_path")
        return self


def _sent_files(check_request: CheckDeployProfileRequest) -> dict[str, bytes]:
    files: dict[str, bytes] = {
        path: text.encode("utf-8") for path, text in (check_request.files or {}).items()
    }
    for path, encoded in (check_request.files_base64 or {}).items():
        try:
            files[path] = base64.b64decode(encoded, validate=True)
        except binascii.Error as error:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=f"files_base64[{path!r}] is not base64 ({error}); encode the file's bytes",
            ) from error
    total = sum(len(data) for data in files.values())
    if len(files) > MAX_CHECKED_FILE_COUNT or total > MAX_CHECKED_TOTAL_BYTES:
        raise HTTPException(
            status_code=status.HTTP_413_CONTENT_TOO_LARGE,
            detail=(
                f"The files sent to be checked are {len(files)} files and {total} bytes; "
                f"a deploy profile is checked up to {MAX_CHECKED_FILE_COUNT} files and "
                f"{MAX_CHECKED_TOTAL_BYTES} bytes. Send the profile's own directory only."
            ),
        )
    return files


async def _catalog_profile_files(
    request: Request,
    database_session: AsyncSession,
    model_catalog_id: str,
    deploy_profile_path: str,
) -> tuple[str, str, dict[str, bytes]]:
    """The catalog's current revision, the profile's directory in the catalog, and the
    profile's files read at that revision."""
    catalog = await database_session.get(ModelCatalogRow, model_catalog_id)
    if catalog is None or catalog.current_model_catalog_revision_id is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No model catalog {model_catalog_id!r} with imported content; "
                "Configuration → Catalogs lists every registered one."
            ),
        )
    from control_plane.catalog import built_deploy_profile_or_refusal

    index_row = await built_deploy_profile_or_refusal(database_session, model_catalog_id, deploy_profile_path)
    if index_row is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"Model catalog {model_catalog_id!r} holds no deploy profile "
                f"{deploy_profile_path!r}; GET /api/v1/model-catalog/deploy-profiles/list "
                "lists its profiles."
            ),
        )
    # The revision the profile was built from: the one the model list shows.
    revision_id = index_row.model_catalog_revision_id
    directory = index_row.marker_path.rsplit("/", 1)[0]
    object_store = document_object_store_of(request)
    prefix = model_catalog_object_key(model_catalog_id, revision_id, f"{directory}/")
    sizes = await object_store.list_keys_with_sizes(prefix)
    catalog_files = {
        f"{directory}/{relative}": await object_store.read_object(prefix + relative)
        for relative in sorted(sizes)
    }
    return revision_id, directory, files_of_profile(catalog_files, directory)


@router.post("/check", **admin_ui())
async def check_deploy_profile(
    check_request: CheckDeployProfileRequest,
    request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.MODEL_CATALOG_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> CheckReport:
    """Run the deploy profile checker on one profile and answer its whole report.

    The report lists every error (a deploy of the profile as written cannot work),
    warning and hint with its file (relative to the profile; null for the profile as a
    whole), line (null when the rule cannot name one), message and next step; every
    rule that passed; and every rule that could not run, with the reason. A catalog
    profile is read at the revision the model list shows it from, which the report
    names; the rules run now, so a report differs from the record's only when the
    checker, the hardware catalog or a rule's outside facts changed since.

    The check result stored with the catalog's build, which the list's counts come
    from, is ``stored_check_result`` of GET /api/v1/model-catalog/deploy-profiles/get;
    this call does not replace it.

    The answer is 200 whatever the profile's findings: an error finding is about the
    profile, not about this call. Nothing it finds blocks a push or a deploy. It
    writes nothing, except an error report when a rule itself fails (a defect of the
    checker), whose id the report then carries.
    """
    revision_id: str | None = None
    catalog_directory: str | None = None
    if check_request.model_catalog_id is not None:
        assert check_request.deploy_profile_path is not None
        revision_id, catalog_directory, files = await _catalog_profile_files(
            request,
            database_session,
            check_request.model_catalog_id,
            check_request.deploy_profile_path,
        )
    else:
        files = _sent_files(check_request)
    from control_plane.hardware_catalog import read_hardware_catalog

    report = await check_profile(
        files,
        deploy_profile_path=check_request.deploy_profile_path,
        hardware_catalog=await read_hardware_catalog(database_session),
        catalog_directory=catalog_directory,
    )
    return report.model_copy(update={"model_catalog_revision_id": revision_id})


__all__ = ["router"]
