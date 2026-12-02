import asyncio
import posixpath
import re
from collections.abc import Callable
from http import HTTPStatus
from typing import Any

from fastapi import APIRouter, Depends, HTTPException, Query, Request, Response, status
from pydantic import BaseModel, ConfigDict, ValidationError, field_validator
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.database import get_session
from control_plane.document_object_store import (
    DocumentObjectKeyNotFound,
    DocumentObjectStore,
    model_catalog_object_key,
    document_object_store_of,
)
from control_plane.model_weight_providers import (
    ModelWeightSourceModel,
)
from control_plane.deploy_profile_logos import (
    LOGO_MEDIA_TYPES,
    MAX_LOGO_BYTES,
    deploy_profile_logo_url,
    logo_media_type,
    logo_missing_message,
    logo_oversize_message,
    logo_type_message,
)
from control_plane.models import (
    DesiredInferenceServiceRow,
    ModelCatalogDeployProfileRow,
    ModelCatalogRow,
)
from control_plane.deploy_profile_benchmarks import (
    listed_benchmark_rates,
    listed_agentic_benchmark_figures,
    listed_decision_benchmark_figures,
    listed_embedding_benchmark_figures,
    listed_ocr_benchmark_figures,
)
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui

router = APIRouter(prefix="/api/v1/model-catalog", tags=["model-catalog"])


class DeployProfileLoadError(BaseModel):
    deploy_profile_path: str
    file: str
    error: str


class DeployProfileError(Exception):
    """A deploy profile cannot be used; the message carries the complete reason."""


class DeployProfileNotFoundError(DeployProfileError):
    pass


# "<registry/>repository:tag": lowercase path components, an optional registry port, and
# one mandatory tag. Path components use Docker's own separators: one "." or "_", a
# double "__", or one or more "-". The digest is parsed separately so the error can say
# what is missing.
IMAGE_TAG_REFERENCE_PATTERN = re.compile(
    r"^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?::[0-9]+)?"
    r"(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*"
    r":[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}\Z"
)
IMAGE_DIGEST_PATTERN = re.compile(r"^sha256:[0-9a-f]{64}\Z")
IMAGE_REFERENCE_FORM = (
    "<repository>:<tag>, optionally pinned as <repository>:<tag>@sha256:<64 hexadecimal characters>"
)


class CatalogModelImage(BaseModel):
    """One container image a deploy profile deploys: a tagged reference, pinned or not.

    ``image_reference`` (``<repository>:<tag>`` without the digest) is the model image's
    identity across the control plane, its ``model_image_id``. With ``expected_digest``
    the inference node pulls by it and verifies the pulled image against it. Without one
    (None: the profile names the image by its tag only) each inference node resolves the
    tag at its first pull and keeps the digest it got (#187); the deploy profile checker
    reports such an image.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    image_reference: str
    expected_digest: str | None

    @field_validator("image_reference")
    @classmethod
    def _validate_image_reference(cls, value: str) -> str:
        if IMAGE_TAG_REFERENCE_PATTERN.match(value) is None:
            raise ValueError(
                f"image reference {value!r} must have the form '<repository>:<tag>' with a "
                "lowercase repository path and exactly one tag"
            )
        return value

    @field_validator("expected_digest")
    @classmethod
    def _validate_expected_digest(cls, value: str | None) -> str | None:
        if value is not None and IMAGE_DIGEST_PATTERN.match(value) is None:
            raise ValueError(
                f"image digest {value!r} must have the form 'sha256:<64 hexadecimal characters>'"
            )
        return value

    @property
    def model_image_id(self) -> str:
        return self.image_reference


def catalog_model_image_from_reference(image: str, image_context: str) -> CatalogModelImage:
    """Parse one ``<repository>:<tag>`` or ``<repository>:<tag>@sha256:<hex>`` image.

    Raises ``DeployProfileError`` naming the image and where it is declared when it is
    not a usable reference. A reference without a digest is usable: it is a tag-only
    image (``expected_digest`` None).
    """
    image_reference, separator, expected_digest = image.partition("@")
    try:
        return CatalogModelImage(
            image_reference=image_reference,
            expected_digest=expected_digest if separator else None,
        )
    except ValidationError as error:
        reasons = "; ".join(detail["msg"].removeprefix("Value error, ") for detail in error.errors())
        raise DeployProfileError(
            f"{image_context} declares container image {image!r} that is not a usable model "
            f"image ({IMAGE_REFERENCE_FORM}): {reasons}"
        ) from error











class _DeployProfileDocument(BaseModel):
    """One deploy profile as read: the index row, the marker's and the compose file's
    bytes, and what the deploy profile checker read from them (``readable_profile``)."""

    model_config = ConfigDict(extra="forbid", strict=True, arbitrary_types_allowed=True)

    index_row: ModelCatalogDeployProfileRow
    # ``deploy_profile_checks.ReadableProfile``: typed ``Any`` because the checker
    # imports this module, and naming it here would be an import cycle.
    readable: Any
    marker_bytes: bytes
    compose_bytes: bytes
    # The catalog revision the document was read at: the current one, or the one a
    # service was deployed from. Every further file of the profile is read there too.
    model_catalog_revision_id: str


async def _read_deploy_profile_document(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    model_catalog_id: str,
    deploy_profile_path: str,
) -> "_DeployProfileDocument":
    """One deploy profile's index row and parsed document, from the catalog it lives in.

    The index row says which file the profile was imported from and whether it was
    valid; the document's bytes come from the catalog's content in object storage, at
    the catalog's current revision (a running service reads its own snapshot instead,
    ``load_snapshot_profile``). The marker's bytes come back verbatim beside the parse,
    for a deployment plan that carries them as they are.
    Raises ``DeployProfileNotFoundError``/``DeployProfileError`` with the complete
    reason, including when the content changed under the listing.
    """
    registry_row = (
        await database_session.execute(
            select(ModelCatalogRow).where(
                ModelCatalogRow.model_catalog_id == model_catalog_id
            )
        )
    ).scalar_one_or_none()
    if registry_row is None:
        raise DeployProfileNotFoundError(
            f"No model catalog is registered as {model_catalog_id!r}; "
            "Configuration → Catalogs lists every registered one."
        )
    if not registry_row.enabled:
        raise DeployProfileError(
            f"Model catalog {model_catalog_id!r} is disabled; enable it under "
            "Configuration → Catalogs before deploying from it."
        )
    revision_id = registry_row.current_model_catalog_revision_id
    if revision_id is None:
        raise DeployProfileNotFoundError(
            f"Model catalog {model_catalog_id!r} has not been imported yet; check it "
            "for updates under Configuration → Catalogs, then retry."
        )
    index_row = (
        await database_session.execute(
            select(ModelCatalogDeployProfileRow).where(
                ModelCatalogDeployProfileRow.model_catalog_id == model_catalog_id,
                ModelCatalogDeployProfileRow.deploy_profile_path == deploy_profile_path,
            )
        )
    ).scalar_one_or_none()
    if index_row is None:
        raise DeployProfileNotFoundError(
            f"Model catalog {model_catalog_id!r} holds no deploy profile "
            f"{deploy_profile_path!r}; it may have been removed by a content update. "
            "Reload the model list and pick again."
        )
    if not index_row.valid:
        raise DeployProfileError(
            f"Deploy profile {deploy_profile_path!r} of model catalog "
            f"{model_catalog_id!r} cannot be used: {index_row.error}"
        )
    marker_path = index_row.marker_path
    try:
        marker_bytes = await object_store.read_object(
            model_catalog_object_key(model_catalog_id, revision_id, marker_path)
        )
    except DocumentObjectKeyNotFound as exc:
        raise DeployProfileError(
            f"The content of deploy profile {deploy_profile_path!r} changed under the "
            "model catalog's listing: its file is no longer in object storage where "
            "the listing read it. Check the catalog for updates on the Model catalogs "
            "page, then retry."
        ) from exc
    readable, compose_bytes = await _readable_stored_profile(
        object_store,
        model_catalog_id,
        revision_id,
        marker_path,
        marker_bytes,
        f"Deploy profile {deploy_profile_path!r} of model catalog {model_catalog_id!r} "
        f"({marker_path})",
    )
    return _DeployProfileDocument(
        index_row=index_row,
        readable=readable,
        marker_bytes=marker_bytes,
        compose_bytes=compose_bytes,
        model_catalog_revision_id=revision_id,
    )


async def _readable_stored_profile(
    object_store: DocumentObjectStore,
    model_catalog_id: str,
    model_catalog_revision_id: str,
    marker_path: str,
    marker_bytes: bytes,
    where: str,
) -> tuple[Any, bytes]:
    """A stored profile's marker and compose file, read by the deploy profile checker
    (``read_profile``, ``readable_profile``): the one judgement of whether a profile can
    be read. Returns the ``ReadableProfile`` and the compose file's bytes.

    The import listed the profile as readable, so a profile the checker cannot read
    here changed under the listing, and the refusal says so with the next step.
    """
    from control_plane.deploy_profile_checks import UnreadableProfileError, readable_profile
    from control_plane.deploy_profile_checks.profile_files import read_profile

    def changed(reason: str) -> DeployProfileError:
        return DeployProfileError(
            f"{where} changed under the model catalog's listing and can no longer be "
            f"read: {reason}. Check the catalog for updates under Configuration → "
            "Catalogs, then retry."
        )

    marker_name = posixpath.basename(marker_path)
    # The marker names the compose file: the checker reads the marker first, then both.
    marker_only = read_profile({marker_name: marker_bytes}, whole_profile=False)
    if marker_only.marker_error is not None:
        raise changed(marker_only.marker_error)
    assert marker_only.compose_path is not None
    profile_directory = posixpath.dirname(marker_path)
    try:
        compose_bytes = await object_store.read_object(
            model_catalog_object_key(
                model_catalog_id,
                model_catalog_revision_id,
                posixpath.join(profile_directory, marker_only.compose_path)
                if profile_directory
                else marker_only.compose_path,
            )
        )
    except DocumentObjectKeyNotFound as exc:
        raise changed(
            f"its compose file {marker_only.compose_path!r} is no longer in object storage"
        ) from exc
    try:
        readable = readable_profile(
            {marker_name: marker_bytes, marker_only.compose_path: compose_bytes}
        )
    except UnreadableProfileError as exc:
        raise changed(str(exc)) from exc
    return readable, compose_bytes


async def load_deploy_profile(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    model_catalog_id: str,
    deploy_profile_path: str,
) -> dict[str, Any]:
    """One deploy profile's document, read from the model catalog it lives in.

    Raises ``DeployProfileNotFoundError`` when the catalog or the profile does not
    exist and ``DeployProfileError`` when it cannot be read or deployed from; every
    message names the catalog and the profile, and content that changed under the
    listing says so with the next step.
    """
    read = await _read_deploy_profile_document(
        database_session, object_store, model_catalog_id, deploy_profile_path
    )
    return read.readable.marker_document


#: The largest file under a profile's ``container-files/`` the control plane sends to
#: the inference node with a deployment plan: container files are chat templates,
#: tool parsers, and configuration overlays -- small by design, and a bigger file needs
#: a different transport, not a fatter deployment plan. The same bound holds for a file
#: a smoke test's multipart form sends (``multipart[].file``): a short sample request,
#: small by design too.
MAX_CONTAINER_FILE_BYTES = 1 * (1 << 20)
#: The largest total of one profile's container files.
MAX_PROFILE_CONTAINER_FILES_BYTES = 4 * (1 << 20)
#: Why a profile's container files are bounded, for every refusal that names a limit.
CONTAINER_FILES_LIMIT_REASON = (
    "every file under container-files/ is sent to the inference node; keep files the "
    "containers do not use elsewhere in the profile"
)


async def _read_profile_file_bounded(
    object_store: DocumentObjectStore,
    key: str,
    describe_oversize: Callable[[int], str],
) -> bytes:
    """One profile file of at most ``MAX_CONTAINER_FILE_BYTES``, its size checked before
    its bytes are read.

    The unbounded read pulled the whole object into memory before the size
    check ran, so a profile referencing a multi-gigabyte file cost exactly
    that before its refusal; the listing answers the size first (a cheap
    metadata call), and the refusal (``describe_oversize`` of the size) names
    the file without the bytes ever landing.
    """
    # The listing answers keys minus the prefix it was given, so the file's
    # own key as the prefix answers {"" (the key itself): its size}.
    sizes = await object_store.list_keys_with_sizes(key)
    if sizes.get("", 0) > MAX_CONTAINER_FILE_BYTES:
        raise DeployProfileError(describe_oversize(sizes[""]))
    return await object_store.read_object(key)


def container_file_oversize_message(path: str, size_bytes: int) -> str:
    """Why one container file of ``size_bytes`` is refused; ``path`` is relative to the
    profile directory."""
    return (
        f"the container file {path!r} has {size_bytes} bytes, more than the "
        f"{MAX_CONTAINER_FILE_BYTES} the control plane sends for one file; "
        f"{CONTAINER_FILES_LIMIT_REASON}"
    )


def container_files_total_message(total_bytes: int) -> str:
    """Why a profile's container files of ``total_bytes`` together are refused."""
    return (
        f"the files under container-files/ have {total_bytes} bytes together, more "
        f"than the {MAX_PROFILE_CONTAINER_FILES_BYTES} the control plane sends for one "
        f"profile; {CONTAINER_FILES_LIMIT_REASON}"
    )


class DeployProfileReference(BaseModel):
    """Which deploy profile a request was read from, and exactly which content.

    The pair ``(model_catalog_id, deploy_profile_path)`` is the profile's identity; the
    revision is the catalog commit it was read at, the digest its own content (the
    tree digest of its directory), and the display name and subtitle are what the
    catalog listed then, kept so the profile can still be named after an update
    removes it.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    deploy_profile_path: str
    model_catalog_revision_id: str | None
    deploy_profile_digest: str
    deploy_profile_display_name: str | None
    deploy_profile_display_subtitle: str | None
    # Where the browser loads the profile's logo at this revision; None when it has
    # no logo to show, or when the profile was not read from the catalog's listing.
    deploy_profile_display_logo_url: str | None


def deploy_profile_reference(
    index_row: ModelCatalogDeployProfileRow, model_catalog_revision_id: str | None
) -> DeployProfileReference:
    """The reference of one indexed profile, read at the named catalog revision."""
    return DeployProfileReference(
        model_catalog_id=index_row.model_catalog_id,
        deploy_profile_path=index_row.deploy_profile_path,
        model_catalog_revision_id=model_catalog_revision_id,
        deploy_profile_digest=index_row.deploy_profile_digest,
        deploy_profile_display_name=_summary_display_name(index_row),
        deploy_profile_display_subtitle=_summary_display_subtitle(index_row),
        # The logo is served at the revision the listing shows; a profile read at an
        # older revision (a running service's own) has no logo URL of its own.
        deploy_profile_display_logo_url=(
            _summary_display_logo_url(index_row)
            if model_catalog_revision_id == index_row.model_catalog_revision_id
            else None
        ),
    )


def deployed_service_profile_reference(
    inference_service: DesiredInferenceServiceRow,
) -> DeployProfileReference:
    """The reference of the catalog profile a running inference service was deployed
    from, as its row records it, to read the service's deployed profile snapshot with.

    Its digest is the catalog profile's, which differs from the snapshot's exactly when
    the operator replaced files at deploy. No display name, subtitle or logo: the
    service is read from its snapshot, not from the catalog's listing.
    """
    return DeployProfileReference(
        model_catalog_id=inference_service.model_catalog_id,
        deploy_profile_path=inference_service.deploy_profile_path,
        model_catalog_revision_id=inference_service.model_catalog_revision_id,
        deploy_profile_digest=inference_service.deploy_profile_digest,
        deploy_profile_display_name=None,
        deploy_profile_display_subtitle=None,
        deploy_profile_display_logo_url=None,
    )


class LoadedAiDeployProfile(BaseModel):
    """One ai-deploy profile as loaded for a deploy, parsed and verbatim."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # ``AiDeployProfileDocument`` and ``ComposeProfileDocument``: typed ``Any`` because
    # their modules import this one, and naming them here would be an import cycle.
    document: Any
    compose_profile: Any
    # Every file under the profile's ``container-files/`` when the compose file mounts
    # that directory (none otherwise), by its path relative to the profile.
    container_files: dict[str, bytes]
    # The marker's file name (``ai-deploy.yaml`` or one of its spellings) and its bytes.
    marker_file_name: str
    marker_bytes: bytes
    # The compose file's path relative to the profile directory, and its bytes.
    compose_relative_path: str
    compose_bytes: bytes
    model_catalog_revision_id: str | None
    # The profile directory relative to the catalog root at that revision.
    profile_directory: str
    # The profile as the artifacts a deploy writes record it.
    reference: DeployProfileReference
    # Every file of the profile's directory, by its path relative to it: what a
    # deployed profile snapshot keeps (control_plane.deployed_profile_snapshots).
    profile_files: dict[str, bytes]
    # The tree digest of ``profile_files``: the snapshot's address.
    deployed_profile_snapshot_digest: str


def loaded_profile_from_files(
    profile_files: dict[str, bytes],
    *,
    where: str,
    reference: DeployProfileReference,
    model_catalog_revision_id: str | None,
    profile_directory: str,
) -> "LoadedAiDeployProfile":
    """One profile loaded from its directory's files, by profile-relative path: the
    one way a profile becomes deployable, for a deploy from a catalog and for a replica
    added to a running service from its snapshot. Raises ``DeployProfileError`` with the
    complete reason when the profile cannot be read or a container file is too large."""
    from control_plane.ai_deploy_compose import CONTAINER_FILES_DIRECTORY, mounts_container_files
    from control_plane.ai_deploy_profiles import AI_DEPLOY_MARKER_FILENAMES
    from control_plane.deploy_profile_checks import UnreadableProfileError, readable_profile
    from control_plane.tree_digest import tree_digest

    markers = sorted(name for name in profile_files if name in AI_DEPLOY_MARKER_FILENAMES)
    if len(markers) != 1:
        raise DeployProfileError(f"{where} cannot be used: its directory holds {len(markers)} marker files, not one")
    try:
        readable = readable_profile(profile_files)
    except UnreadableProfileError as exc:
        raise DeployProfileError(f"{where} cannot be read: {exc}") from exc
    container_files: dict[str, bytes] = {}
    if mounts_container_files(readable.compose_profile):
        prefix = f"{CONTAINER_FILES_DIRECTORY}/"
        total = 0
        for path, content in sorted(profile_files.items()):
            if not path.startswith(prefix):
                continue
            if len(content) > MAX_CONTAINER_FILE_BYTES:
                raise DeployProfileError(f"{where} cannot be used: {container_file_oversize_message(path, len(content))}")
            total += len(content)
            container_files[path] = content
        if total > MAX_PROFILE_CONTAINER_FILES_BYTES:
            raise DeployProfileError(f"{where} cannot be used: {container_files_total_message(total)}")
    return LoadedAiDeployProfile(
        document=readable.document,
        compose_profile=readable.compose_profile,
        container_files=container_files,
        marker_file_name=markers[0],
        marker_bytes=profile_files[markers[0]],
        compose_relative_path=readable.compose_path,
        compose_bytes=profile_files[readable.compose_path],
        model_catalog_revision_id=model_catalog_revision_id,
        profile_directory=profile_directory,
        reference=reference,
        profile_files=profile_files,
        deployed_profile_snapshot_digest=tree_digest(profile_files),
    )


async def load_snapshot_profile(
    object_store: DocumentObjectStore,
    deployed_profile_snapshot_digest: str,
    reference: DeployProfileReference,
) -> "LoadedAiDeployProfile":
    """A running service's profile, read from the snapshot it was deployed with, never
    from its catalog. Raises ``DeployProfileError`` with the complete reason."""
    from control_plane.deployed_profile_snapshots import (
        DeployedProfileSnapshotError,
        read_deployed_profile_snapshot,
    )

    where = (
        f"The deployed copy of deploy profile {reference.deploy_profile_path!r} "
        f"(snapshot {deployed_profile_snapshot_digest})"
    )
    try:
        files = await read_deployed_profile_snapshot(object_store, deployed_profile_snapshot_digest)
    except DeployedProfileSnapshotError as exc:
        raise DeployProfileError(str(exc)) from exc
    return await asyncio.to_thread(
        loaded_profile_from_files,
        files,
        where=where,
        reference=reference,
        model_catalog_revision_id=reference.model_catalog_revision_id,
        profile_directory="",
    )


async def load_ai_deploy_profile(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    model_catalog_id: str,
    deploy_profile_path: str,
) -> "LoadedAiDeployProfile":
    """One ai-deploy profile's parsed marker, its compose file, and its container files.

    The strict marker models, the compose subset models, and the bytes of every file
    under ``container-files/`` when the compose file mounts it (path relative to the
    profile directory), all fully validated so the renderer works only with checked
    input -- and the marker's and compose file's own bytes, verbatim, for a deployment
    plan that carries them. Read at the catalog's current revision.
    Raises ``DeployProfileError`` with the complete reason for anything unusable,
    including an oversized container file and content that changed under the listing.
    """
    read = await _read_deploy_profile_document(
        database_session,
        object_store,
        model_catalog_id,
        deploy_profile_path,
    )
    index_row = read.index_row
    where = (
        f"Deploy profile {deploy_profile_path!r} of model catalog "
        f"{model_catalog_id!r} ({index_row.marker_path})"
    )
    from control_plane.deployed_profile_snapshots import (
        DeployedProfileSnapshotError,
        read_catalog_profile_directory,
    )

    profile_directory = posixpath.dirname(index_row.marker_path)
    try:
        profile_files = await read_catalog_profile_directory(
            object_store, model_catalog_id, read.model_catalog_revision_id, profile_directory
        )
    except DeployedProfileSnapshotError as exc:
        raise DeployProfileError(f"{where} cannot be deployed: {exc}") from exc
    return await asyncio.to_thread(
        loaded_profile_from_files,
        profile_files,
        where=where,
        reference=deploy_profile_reference(index_row, read.model_catalog_revision_id),
        model_catalog_revision_id=read.model_catalog_revision_id,
        profile_directory=profile_directory,
    )


async def load_deploy_profile_sources(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    model_catalog_id: str,
    deploy_profile_path: str,
) -> list[ModelWeightSourceModel]:
    """Resolve one deploy profile's model weight sources; raises DeployProfileError.

    Each source is already identifiable: ``model_weights_cache_key_for`` succeeds for every
    returned source: the ai-deploy profile's ``model.weights`` entries.
    """
    read = await _read_deploy_profile_document(
        database_session, object_store, model_catalog_id, deploy_profile_path
    )
    where = (
        f"Deploy profile {deploy_profile_path!r} of model catalog "
        f"{model_catalog_id!r} ({read.index_row.marker_path})"
    )
    from control_plane.ai_deploy_profiles import AiDeployProfileError, weights_sources

    try:
        return weights_sources(read.readable.document)
    except AiDeployProfileError as exc:
        raise DeployProfileError(f"{where} cannot be used: {exc}") from exc


async def load_deploy_profile_images(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    model_catalog_id: str,
    deploy_profile_path: str,
) -> list[CatalogModelImage]:
    """Resolve one deploy profile's distinct model images; raises DeployProfileError.

    Every returned image is pinned: a container image without a ``@sha256:`` digest is a
    ``DeployProfileError`` naming the image and the deploy profile. A deploy profile that deploys no
    containers has no model images. The images are the ai-deploy profile's compose-file
    service images.
    """
    read = await _read_deploy_profile_document(
        database_session, object_store, model_catalog_id, deploy_profile_path
    )
    where = (
        f"Deploy profile {deploy_profile_path!r} of model catalog "
        f"{model_catalog_id!r} ({read.index_row.marker_path})"
    )
    return _ai_deploy_profile_images(read.readable, where)


class DeployProfileArtifacts(BaseModel):
    """One deploy profile's model weights and model images, read in one pass."""

    model_config = ConfigDict(extra="forbid", strict=True)

    reference: DeployProfileReference
    sources: list[ModelWeightSourceModel]
    images: list[CatalogModelImage]
    # The profile's ``model.weights_disk_size_bytes``: the disk all of its weights take
    # together; None when the profile does not declare it.
    weights_disk_size_bytes: int | None


async def load_deploy_profile_artifacts(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    model_catalog_id: str,
    deploy_profile_path: str,
) -> DeployProfileArtifacts:
    """One deploy profile's weights and images, and the reference they were read at.

    One read of the profile, so the weights, the images and the recorded revision all
    come from the same catalog content even when an import lands meanwhile. Raises
    ``DeployProfileNotFoundError``/``DeployProfileError`` with the complete reason.
    """
    read = await _read_deploy_profile_document(
        database_session, object_store, model_catalog_id, deploy_profile_path
    )
    index_row, document = read.index_row, read.readable.document
    where = (
        f"Deploy profile {deploy_profile_path!r} of model catalog "
        f"{model_catalog_id!r} ({index_row.marker_path})"
    )
    from control_plane.ai_deploy_profiles import AiDeployProfileError, weights_sources

    try:
        sources = weights_sources(document)
    except AiDeployProfileError as exc:
        raise DeployProfileError(f"{where} cannot be used: {exc}") from exc
    images = _ai_deploy_profile_images(read.readable, where)
    return DeployProfileArtifacts(
        reference=deploy_profile_reference(index_row, read.model_catalog_revision_id),
        sources=sources,
        images=images,
        weights_disk_size_bytes=document.model.weights_disk_size_bytes,
    )


def _ai_deploy_profile_images(readable: Any, where: str) -> list[CatalogModelImage]:
    """A readable profile's images, from its compose file.

    An image that is not a usable reference cannot be pulled, so it is refused here,
    with the reasons of ``compose_file_images`` -- the function the deploy profile
    checker's ``compose.images-pinned`` rule reports them from.

    Imported here, not at module scope: the profile format module imports this one
    for the image reference parsing, and a module-level import would be a cycle.
    """
    from control_plane.ai_deploy_profiles import AiDeployProfileError, compose_file_images

    try:
        images, image_errors = compose_file_images(
            readable.compose_document,
            f"{where} compose file {readable.document.runtime.compose}",
        )
    except AiDeployProfileError as exc:
        raise DeployProfileError(f"{where} cannot be used: {exc}") from exc
    if image_errors:
        raise DeployProfileError(
            f"{where} declares container images that cannot be used: "
            + "; ".join(image_errors)
        )
    return images


@router.get("/deploy-profiles/list", **admin_ui())
async def list_deploy_profiles(
    request: Request,
    hardware: str | None = Query(
        default=None,
        description=(
            "Optional hardware product id (a GPU product, for example nvidia-h200 or "
            "nvidia-rtx-pro-6000-blackwell) to filter by: only "
            "deploy profiles whose tested_on list names this product are returned. "
            "Omit to list profiles for every hardware product."
        ),
    ),
    model_catalog_id: str | None = Query(
        default=None,
        description=(
            "Optional id of one model catalog, as listed by GET "
            "/api/v1/model-catalog/catalogs/list, to list only its deploy profiles. "
            "Omit to list the profiles of every enabled catalog; an unknown id is refused "
            "with 404 and a disabled catalog with 422."
        ),
    ),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """Every deploy profile of every enabled model catalog, from the index in PostgreSQL.

    Agents: start with GET /api/v1/model-catalog/deploy-profiles/overview, one short row
    per profile; a full entry here is thousands of characters.

    Each profile carries what its catalog card shows under ``display``, with the
    marker's own keys: ``name``, ``subtitle``, ``logo`` (the logo's path in the
    profile, or null when it names none or its file cannot be shown),
    ``short_description``, ``maturity`` and ``author``; and ``logo_url``, the URL of
    GET /api/v1/model-catalog/deploy-profiles/read-logo that answers the logo's
    image, or null when there is no logo to show.

    Each profile carries ``check_errors`` and ``check_warnings``: how many errors and
    warnings the deploy profile checker reports for it (its whole report:
    ``POST /api/v1/model-catalog/deploy-profiles/check``). Information only; nothing
    they count blocks a deploy.

    The envelope is the same one the per-request file loader answered with, so the
    pages that read it change nothing: ``deploy_profiles`` carries each profile's
    summary and ``errors`` carries every profile that could not be parsed or
    validated, with the complete reason, never hidden. A catalog's own fetch status
    lives under Configuration → Catalogs, not in this envelope.

    ``filter_options`` names what the listed profiles can be filtered by (their GPU
    counts and the hardware products they are tested on) and, of those, what the
    registered inference nodes have: the GPU counts that fit on one inference node and
    the hardware products an inference node has a GPU of; and every enabled model
    catalog, with the ids of those that follow the official deployment catalog
    (github.com/onprem-ai/deployment-catalog). It only describes; the list is never
    filtered by it.
    """
    deploy_profiles, errors = await _listed_deploy_profiles(
        request, database_session, hardware, model_catalog_id
    )
    filter_options = await deploy_profile_filter_options(database_session, deploy_profiles)
    return {
        "deploy_profiles": deploy_profiles,
        "errors": [error.model_dump() for error in errors],
        "filter_options": filter_options.model_dump(),
    }


async def _listed_deploy_profiles(
    request: Request,
    database_session: AsyncSession,
    hardware: str | None,
    model_catalog_id: str | None,
) -> tuple[list[dict], list[DeployProfileLoadError]]:
    """The profiles GET .../deploy-profiles/list answers, in its order, and the
    refusals of its filters: what the list and the overview both answer from."""
    try:
        return await _indexed_deploy_profiles(
            database_session, hardware, model_catalog_id, document_object_store_of(request)
        )
    except DeployProfileNotFoundError as error:
        raise HTTPException(status_code=HTTPStatus.NOT_FOUND, detail=str(error)) from error
    except DeployProfileError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)
        ) from error


#: The rows one page of the deploy profile overview answers by default: a page an
#: agent reads whole (about 600 characters a row), and the limit it may raise.
DEPLOY_PROFILE_OVERVIEW_DEFAULT_LIMIT = 25
DEPLOY_PROFILE_OVERVIEW_MAXIMUM_LIMIT = 500


class DeployProfileOverview(BaseModel):
    """One deploy profile as the overview answers it: the facts the Models page's table
    shows, under the names an entry of GET /api/v1/model-catalog/deploy-profiles/list
    gives them.

    Every scalar here is the list entry's own field; the part of ``display`` a person
    scans is flattened into fields named after its path. The benchmarks, sources,
    images, license, passthrough smoke test and the card's descriptions and logo are
    left to GET /api/v1/model-catalog/deploy-profiles/detail and the list.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    deploy_profile_path: str
    routing_model_id: str
    # display.name, display.subtitle and display.maturity of the list entry.
    display_name: str | None
    display_subtitle: str | None
    display_maturity: str | None
    tested_on: list[str]
    gpu_count: int
    runtime: str | None
    weight_format: str | None
    speculative_decoding: str | None
    params_b: int | float | None
    active_params_b: int | float | None
    context_length: int | None
    release_date: str | None
    tps_decode: int | float | None
    tps_prefill: int | float | None
    check_errors: int
    check_warnings: int


class DeployProfileOverviewResponse(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    deploy_profiles: list[DeployProfileOverview]
    # How many profiles match the filters, on every page together.
    total: int
    # The cursor of the next page (pass it as ``cursor``); None on the last page.
    next_cursor: str | None
    # Every profile that could not be parsed or validated, with the complete reason,
    # as the list's ``errors`` carries them: never hidden.
    errors: list[DeployProfileLoadError]


def deploy_profile_overview_of(summary: dict[str, Any]) -> DeployProfileOverview:
    """The overview row of one profile, projected from its list entry so the two can
    never disagree."""
    display = summary.get("display")
    display = display if isinstance(display, dict) else {}
    return DeployProfileOverview(
        model_catalog_id=summary["model_catalog_id"],
        deploy_profile_path=summary["deploy_profile_path"],
        routing_model_id=summary["routing_model_id"],
        display_name=display.get("name"),
        display_subtitle=display.get("subtitle"),
        display_maturity=display.get("maturity"),
        tested_on=list(summary["tested_on"]),
        gpu_count=summary["gpu_count"],
        runtime=summary.get("runtime"),
        weight_format=summary.get("weight_format"),
        speculative_decoding=summary.get("speculative_decoding"),
        params_b=summary.get("params_b"),
        active_params_b=summary.get("active_params_b"),
        context_length=summary.get("context_length"),
        release_date=summary.get("release_date"),
        tps_decode=summary.get("tps_decode"),
        tps_prefill=summary.get("tps_prefill"),
        check_errors=summary["check_errors"],
        check_warnings=summary["check_warnings"],
    )


@router.get("/deploy-profiles/overview")
async def overview_deploy_profiles(
    request: Request,
    hardware: str | None = Query(
        default=None,
        description=(
            "Optional hardware product id (a GPU product, for example nvidia-h200 or "
            "nvidia-rtx-pro-6000-blackwell) to filter by: only "
            "deploy profiles whose tested_on list names this product are answered. "
            "Omit to answer profiles for every hardware product."
        ),
    ),
    model_catalog_id: str | None = Query(
        default=None,
        description=(
            "Optional id of one model catalog, as listed by GET "
            "/api/v1/model-catalog/catalogs/list, to answer only its deploy profiles. "
            "Omit to answer the profiles of every enabled catalog; an unknown id is "
            "refused with 404 and a disabled catalog with 422."
        ),
    ),
    limit: int = Query(
        default=DEPLOY_PROFILE_OVERVIEW_DEFAULT_LIMIT,
        ge=1,
        le=DEPLOY_PROFILE_OVERVIEW_MAXIMUM_LIMIT,
        description=(
            f"How many rows one page answers, 1 to {DEPLOY_PROFILE_OVERVIEW_MAXIMUM_LIMIT}; "
            f"{DEPLOY_PROFILE_OVERVIEW_DEFAULT_LIMIT} when left out."
        ),
    ),
    cursor: str | None = Query(
        default=None,
        description="The next_cursor of the previous page; omit for the first page.",
    ),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileOverviewResponse:
    """Every deploy profile of every enabled model catalog in one short row. tested_on
    and the hardware filter are hardware product ids (nvidia-h200,
    nvidia-rtx-pro-6000-blackwell); tps_decode and tps_prefill are the card's single-user
    tokens per second (one request at a time). Paged: `limit` rows (25 by default), the
    next page with `cursor`; `total` counts every match.

    Read-only. Each row carries the profile's catalog and path (the pair every other
    deploy profile operation takes), its routing model id, its card's name, subtitle and
    maturity, the hardware products it is tested on and its GPU count, its runtime,
    weight format and speculative decoding, its parameter counts in billions, context
    length and release date, the card's single-user decode and prefill tokens per
    second, and how many errors and warnings the deploy profile checker reports for it
    (the report: POST /api/v1/model-catalog/deploy-profiles/check). The same profiles,
    filters and order as GET /api/v1/model-catalog/deploy-profiles/list, under the same
    field names (``display_name`` is the entry's ``display.name``, and so on); the
    benchmarks, sources, images and license that make a full entry long are left to
    GET /api/v1/model-catalog/deploy-profiles/detail for one profile's full document.
    ``errors`` carries every profile that could not be parsed or validated.
    """
    deploy_profiles, errors = await _listed_deploy_profiles(
        request, database_session, hardware, model_catalog_id
    )
    rows = [deploy_profile_overview_of(summary) for summary in deploy_profiles]
    keys = [_overview_cursor_of(row) for row in rows]
    start = 0
    if cursor is not None:
        if cursor not in keys:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"The cursor {cursor!r} names no deploy profile of this overview: pass the "
                    "next_cursor of the previous page with the same filters, or omit it for "
                    "the first page."
                ),
            )
        start = keys.index(cursor) + 1
    page = rows[start : start + limit]
    more = start + limit < len(rows)
    return DeployProfileOverviewResponse(
        deploy_profiles=page,
        total=len(rows),
        next_cursor=_overview_cursor_of(page[-1]) if more and page else None,
        errors=errors,
    )


def _overview_cursor_of(row: DeployProfileOverview) -> str:
    """A row's place in the overview: its catalog and path, the pair that names it."""
    return f"{row.model_catalog_id}:{row.deploy_profile_path}"


class HardwareProductFilterOption(BaseModel):
    """One hardware product a listed deploy profile is tested on."""

    model_config = ConfigDict(extra="forbid", strict=True)

    hardware_product_id: str
    # The hardware catalog's name for it; None when the hardware catalog lists no
    # product with this id.
    display_name: str | None


class ModelCatalogFilterOption(BaseModel):
    """One enabled model catalog the deploy profile list can be filtered by, with what
    names it the way Configuration -> Catalogs names it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    # The catalog's optional short name; None when it has none.
    name: str | None
    # Set on a draft: the catalog it drafts for; None on a catalog.
    draft_of_model_catalog_id: str | None
    # A draft's branch (drafts/<name>); the catalog's git ref otherwise.
    git_ref: str


class DeployProfileFilterOptions(BaseModel):
    """What the deploy profile list can be filtered by, and what the registered
    inference nodes have. The list itself is never filtered by these values; a client
    applies them (the Models page preselects the inference nodes' values and the
    official deployment catalog)."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # Every enabled model catalog: the official deployment catalog first, then by name.
    model_catalogs: list[ModelCatalogFilterOption]
    # The ids of ``model_catalogs`` that follow the official deployment catalog's
    # repository (github.com/onprem-ai/deployment-catalog); the Models page shows only
    # their profiles by default. Empty when no enabled catalog follows it.
    official_deployment_catalog_ids: list[str]

    # Every ``gpu_count`` a listed profile declares, ascending (0: the profile uses no GPU).
    gpu_counts: list[int]
    # Every hardware product a listed profile names in ``tested_on``, by id.
    hardware_products: list[HardwareProductFilterOption]
    # The values of ``gpu_counts`` that one registered inference node has enough GPUs
    # for: a profile's replica runs on one inference node. Empty when no inference node
    # reported its GPUs.
    gpu_counts_that_fit_an_inference_node: list[int]
    # The ids of ``hardware_products`` that a registered inference node has a GPU of.
    hardware_product_ids_on_inference_nodes: list[str]


def follows_the_official_deployment_catalog(source_location: str | None) -> bool:
    """Whether a catalog's upstream is the official deployment catalog's repository
    (``OFFICIAL_REPOSITORY_URL``), written with or without ``.git``, a trailing slash or
    capitals."""
    from control_plane.catalog_import import OFFICIAL_REPOSITORY_URL

    if not source_location:
        return False

    def normalized(url: str) -> str:
        return url.strip().rstrip("/").lower().removesuffix(".git")

    return normalized(source_location) == normalized(OFFICIAL_REPOSITORY_URL)


async def deploy_profile_filter_options(
    database_session: AsyncSession, deploy_profiles: list[dict]
) -> DeployProfileFilterOptions:
    """The filter options of the listed profiles, beside what the inference nodes have.

    An inference node counts while it is registered (not removed), whatever its
    connection: a node offline for a moment keeps its GPUs. MIG slices are not counted
    as GPUs of their own.
    """
    from control_plane.hardware_catalog import read_hardware_catalog
    from control_plane.hardware_inventory import (
        ComputeDeviceKind,
        node_hardware_inventory_from_storage,
    )
    from control_plane.inference_node_administrative_state import (
        InferenceNodeAdministrativeState,
    )
    from control_plane.models import InferenceNodeRow

    gpu_counts = sorted({int(summary.get("gpu_count") or 0) for summary in deploy_profiles})
    tested_on_ids = sorted(
        {str(product) for summary in deploy_profiles for product in summary.get("tested_on", [])}
    )
    hardware_catalog = await read_hardware_catalog(database_session)
    hardware_products = [
        HardwareProductFilterOption(
            hardware_product_id=product_id,
            display_name=(
                product.display_name
                if (product := hardware_catalog.product(product_id)) is not None
                else None
            ),
        )
        for product_id in tested_on_ids
    ]
    inference_nodes = (
        await database_session.scalars(
            select(InferenceNodeRow).where(
                InferenceNodeRow.administrative_state != InferenceNodeAdministrativeState.REMOVED
            )
        )
    ).all()
    largest_gpu_count: int | None = None
    product_ids_on_nodes: set[str] = set()
    for inference_node in inference_nodes:
        if inference_node.hardware_inventory is None:
            continue
        inventory = node_hardware_inventory_from_storage(inference_node.hardware_inventory)
        gpus = [
            device
            for device in inventory.compute_devices
            if device.kind == ComputeDeviceKind.GPU and device.parent_compute_device_id is None
        ]
        largest_gpu_count = max(largest_gpu_count or 0, len(gpus))
        for gpu in gpus:
            product = hardware_catalog.resolve(gpu.display_name)
            if product is not None:
                product_ids_on_nodes.add(product.hardware_product_id)
    enabled_catalogs = (
        await database_session.scalars(select(ModelCatalogRow).where(ModelCatalogRow.enabled))
    ).all()
    official_ids = {
        row.model_catalog_id
        for row in enabled_catalogs
        if follows_the_official_deployment_catalog(row.source_location)
    }
    enabled_catalogs = sorted(
        enabled_catalogs,
        key=lambda row: (
            row.model_catalog_id not in official_ids,
            row.name is None,
            str(row.name or row.model_catalog_id).lower(),
        ),
    )
    return DeployProfileFilterOptions(
        model_catalogs=[
            ModelCatalogFilterOption(
                model_catalog_id=row.model_catalog_id,
                name=row.name,
                draft_of_model_catalog_id=row.draft_of_model_catalog_id,
                git_ref=row.git_ref,
            )
            for row in enabled_catalogs
        ],
        official_deployment_catalog_ids=[
            row.model_catalog_id for row in enabled_catalogs if row.model_catalog_id in official_ids
        ],
        gpu_counts=gpu_counts,
        hardware_products=hardware_products,
        gpu_counts_that_fit_an_inference_node=(
            []
            if largest_gpu_count is None
            else [count for count in gpu_counts if count <= largest_gpu_count]
        ),
        hardware_product_ids_on_inference_nodes=[
            product_id for product_id in tested_on_ids if product_id in product_ids_on_nodes
        ],
    )


async def _indexed_deploy_profiles(
    database_session: AsyncSession,
    hardware: str | None,
    model_catalog_id: str | None,
    object_store: DocumentObjectStore,
) -> tuple[list[dict], list[DeployProfileLoadError]]:
    """The listing, read from the index rows of the enabled model catalogs."""
    if model_catalog_id is None:
        registry_rows = (
            (
                await database_session.execute(
                    select(ModelCatalogRow).where(ModelCatalogRow.enabled)
                )
            )
            .scalars()
            .all()
        )
    else:
        registry_row = (
            await database_session.execute(
                select(ModelCatalogRow).where(
                    ModelCatalogRow.model_catalog_id == model_catalog_id
                )
            )
        ).scalar_one_or_none()
        if registry_row is None:
            raise DeployProfileNotFoundError(
                f"No model catalog is registered as {model_catalog_id!r}; "
                "Configuration → Catalogs lists every registered one."
            )
        if not registry_row.enabled:
            raise DeployProfileError(
                f"Model catalog {model_catalog_id!r} is disabled; enable it under "
                "Configuration → Catalogs to list its deploy profiles."
            )
        registry_rows = [registry_row]
    if not registry_rows:
        return [], []
    index_rows = (
        (
            await database_session.execute(
                select(ModelCatalogDeployProfileRow).where(
                    ModelCatalogDeployProfileRow.model_catalog_id.in_(
                        [row.model_catalog_id for row in registry_rows]
                    )
                )
            )
        )
        .scalars()
        .all()
    )
    deploy_profiles: list[dict] = []
    errors: list[DeployProfileLoadError] = []
    from control_plane.hardware_catalog import read_hardware_catalog

    from control_plane.deploy_profile_checks.listing import (
        check_counts,
        hardware_catalog_digest,
    )

    hardware_catalog = await read_hardware_catalog(database_session)
    hardware_catalog_key = hardware_catalog_digest(hardware_catalog)
    for index_row in index_rows:
        if index_row.valid and index_row.summary is not None:
            if hardware is not None and hardware not in index_row.summary.get(
                "tested_on", []
            ):
                continue
            # Which catalog this profile belongs to, added at read time so the stored
            # summary stays the profile's own: the pages need the pair (catalog,
            # profile) to deploy it or drill into it, never a concatenated id.
            summary = dict(index_row.summary)
            summary["model_catalog_id"] = index_row.model_catalog_id
            summary["deploy_profile_path"] = index_row.deploy_profile_path
            # A summary stored before profiles kept benchmark files carries null here;
            # it is rebuilt at the catalog's next import, and until then has none.
            if summary.get("benchmarks") is None:
                summary["benchmarks"] = []
            # Each benchmark's highest rates and the card's two figures, computed at
            # read time from the stored benchmarks by the one function both pages'
            # figures come from, so a summary stored by an older release answers the
            # same values as a new import.
            summary.update(listed_benchmark_rates(summary["benchmarks"], summary.get("shown_benchmark_path")))
            # A summary stored before profiles kept embeddings benchmark files has none.
            summary.update(
                listed_embedding_benchmark_figures(
                    summary.get("embedding_benchmarks") or [], summary.get("shown_embedding_benchmark_path")
                )
            )
            summary.setdefault("shown_embedding_benchmark_path", None)
            # A summary stored before profiles kept OCR benchmark files has none.
            summary.update(
                listed_ocr_benchmark_figures(summary.get("ocr_benchmarks") or [], summary.get("shown_ocr_benchmark_path"))
            )
            summary.setdefault("shown_ocr_benchmark_path", None)
            # A summary stored before profiles kept decision benchmark files has none.
            summary.update(
                listed_decision_benchmark_figures(
                    summary.get("decision_benchmarks") or [], summary.get("shown_decision_benchmark_path")
                )
            )
            summary.setdefault("shown_decision_benchmark_path", None)
            # A summary stored before profiles kept agentic benchmark files has none.
            # The results shown per suite are computed here too; a summary stored by the
            # release that showed one file per suite still carries that file's key.
            summary.update(
                listed_agentic_benchmark_figures(summary.get("agentic_benchmarks") or [], summary.get("tested_on") or [])
            )
            summary.pop("shown_agentic_benchmark_path_by_suite", None)
            # Where the browser loads the card's logo from: the profile's own file at
            # the revision this row was read from.
            summary["display"] = {
                **summary.get("display", {}),
                "logo_url": _summary_display_logo_url(index_row),
            }
            # What the deploy profile checker finds, its GPU rules checked against the
            # hardware catalog as it is now: a product added later checks every profile.
            counts = await check_counts(
                object_store,
                model_catalog_id=index_row.model_catalog_id,
                model_catalog_revision_id=index_row.model_catalog_revision_id,
                deploy_profile_path=index_row.deploy_profile_path,
                marker_path=index_row.marker_path,
                hardware_catalog=hardware_catalog,
                hardware_catalog_key=hardware_catalog_key,
            )
            summary["check_errors"] = counts.errors
            summary["check_warnings"] = counts.warnings
            deploy_profiles.append(summary)
        else:
            errors.append(
                DeployProfileLoadError(
                    deploy_profile_path=index_row.deploy_profile_path,
                    file=index_row.marker_path,
                    error=index_row.error
                    or "no reason was recorded when this profile was imported",
                )
            )
    # By name, with the deploy profile path as the tiebreak so two profiles sharing a
    # name answer in a stable order.
    deploy_profiles.sort(
        key=lambda summary: (
            (summary_display_field(summary, "name") or "").lower(),
            str(summary["deploy_profile_path"]),
        )
    )
    errors.sort(key=lambda error: error.deploy_profile_path)
    return deploy_profiles, errors


async def _enabled_registry_row(database_session: AsyncSession, model_catalog_id: str) -> ModelCatalogRow:
    """The registry row of an enabled model catalog, or the refusal with its next step."""
    registry_row = (
        await database_session.execute(
            select(ModelCatalogRow).where(
                ModelCatalogRow.model_catalog_id == model_catalog_id
            )
        )
    ).scalar_one_or_none()
    if registry_row is None:
        raise HTTPException(
            status_code=HTTPStatus.NOT_FOUND,
            detail=(
                f"No model catalog is registered as {model_catalog_id!r}; "
                "Configuration → Catalogs lists every registered one."
            ),
        )
    if not registry_row.enabled:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"Model catalog {model_catalog_id!r} is disabled; enable it under "
                "Configuration → Catalogs first."
            ),
        )
    return registry_row


async def _usable_deploy_profile_index_row(
    database_session: AsyncSession, model_catalog_id: str, deploy_profile_path: str
) -> ModelCatalogDeployProfileRow:
    """The index row of one usable deploy profile of an enabled model catalog.

    Every read of one profile's content starts here, so an unknown or disabled
    catalog and an unknown or invalid profile are refused with the same next step
    whichever of the profile's views the operator opened.
    """
    await _enabled_registry_row(database_session, model_catalog_id)
    index_row = (
        await database_session.execute(
            select(ModelCatalogDeployProfileRow).where(
                ModelCatalogDeployProfileRow.model_catalog_id == model_catalog_id,
                ModelCatalogDeployProfileRow.deploy_profile_path == deploy_profile_path,
            )
        )
    ).scalar_one_or_none()
    if index_row is None:
        raise HTTPException(
            status_code=HTTPStatus.NOT_FOUND,
            detail=(
                f"Model catalog {model_catalog_id!r} holds no deploy profile "
                f"{deploy_profile_path!r}; it may have been removed by a content "
                "update. Reload the model list and pick again."
            ),
        )
    if not index_row.valid or index_row.summary is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"Deploy profile {deploy_profile_path!r} of model catalog "
                f"{model_catalog_id!r} cannot be used: {index_row.error}"
            ),
        )
    return index_row


@router.get("/deploy-profiles/detail", **admin_ui())
async def deploy_profile_detail(
    request: Request,
    model_catalog_id: str = Query(
        ...,
        description=(
            "Id of the model catalog that holds the deploy profile, as listed by GET "
            "/api/v1/model-catalog/catalogs/list (also the model_catalog_id field of each "
            "entry of GET /api/v1/model-catalog/deploy-profiles/list). The catalog must be "
            "registered and enabled."
        ),
    ),
    deploy_profile_path: str = Query(
        ...,
        description=(
            "The deploy profile's path in that model catalog: its directory's path from the "
            "repository's root, for example 'nvidia-rtx-pro-6000-blackwell/qwen3' (the "
            "deploy_profile_path "
            "field of an entry of GET /api/v1/model-catalog/deploy-profiles/list). The "
            "profile must have been imported as valid."
        ),
    ),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """One deploy profile's full document, plus its journal and license file names.

    The summary the list carries is the catalog card; this is the whole profile, read
    from the catalog's content in object storage, plus the names a journal or license
    dialog can open. Content that changed under the index is refused with the next
    step, never served half-fresh.
    """
    index_row = await _usable_deploy_profile_index_row(
        database_session, model_catalog_id, deploy_profile_path
    )
    object_store = document_object_store_of(request)
    try:
        marker_bytes = await object_store.read_object(
            model_catalog_object_key(
                model_catalog_id, index_row.model_catalog_revision_id, index_row.marker_path
            )
        )
    except DocumentObjectKeyNotFound as exc:
        raise HTTPException(
            status_code=HTTPStatus.CONFLICT,
            detail=(
                f"The content of deploy profile {deploy_profile_path!r} changed under "
                "the model catalog's listing: its file is no longer in object "
                "storage where the listing read it. Check the catalog for updates "
                "under Configuration → Catalogs, then retry."
            ),
        ) from exc
    try:
        readable, _compose_bytes = await _readable_stored_profile(
            object_store,
            model_catalog_id,
            index_row.model_catalog_revision_id,
            index_row.marker_path,
            marker_bytes,
            f"Deploy profile {deploy_profile_path!r} of model catalog {model_catalog_id!r}",
        )
    except DeployProfileError as exc:
        raise HTTPException(status_code=HTTPStatus.CONFLICT, detail=str(exc)) from exc
    parsed = readable.marker_document
    profile_directory = index_row.marker_path.rsplit("/", 1)[0]
    content_prefix = model_catalog_object_key(
        model_catalog_id, index_row.model_catalog_revision_id, f"{profile_directory}/"
    )
    journal_names = sorted(
        await object_store.list_keys_with_sizes(f"{content_prefix}journal/")
    )
    license_names = sorted(
        await object_store.list_keys_with_sizes(f"{content_prefix}licenses/")
    )
    return {
        "model_catalog_id": model_catalog_id,
        "deploy_profile_path": deploy_profile_path,
        "deploy_profile": parsed,
        "journal": journal_names,
        "licenses": license_names,
    }


#: The file types the manifest view renders, by extension, with the editor language
#: each one is highlighted as. Everything else is listed in the tree but not opened.
DEPLOY_PROFILE_FILE_LANGUAGES: dict[str, str] = {
    ".yaml": "yaml",
    ".yml": "yaml",
    ".json": "json",
    ".md": "markdown",
    ".txt": "text",
}
#: The largest file the manifest view opens. Profile files are hand-written
#: configuration and notes; a bigger file is not something to read in a browser editor.
MAX_VIEWABLE_DEPLOY_PROFILE_FILE_BYTES = 1 * (1 << 20)


class DeployProfileFileNode(BaseModel):
    """One entry of a deploy profile's directory: a file, or a directory of entries."""

    model_config = ConfigDict(extra="forbid", strict=True)

    name: str
    # Relative to the profile directory, "/"-separated; what read-file takes.
    path: str
    kind: str  # "directory" | "file"
    # A file's size; None for a directory, which has no size of its own.
    size_bytes: int | None
    # A file's editor language when its type is one the view renders; None otherwise.
    language: str | None
    # Whether read-file serves this file: a rendered type within the size limit.
    viewable: bool
    children: list["DeployProfileFileNode"]


class DeployProfileFiles(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    # The profile directory's path from the catalog repository's root, the catalog's
    # git_subdirectory included: where its files are in git, and for GET/POST
    # /api/v1/model-catalog/catalogs/files/*.
    deploy_profile_path: str
    # The name the profile's card shows (the marker's display.name), so a page opened
    # from a link can title itself.
    deploy_profile_display_name: str | None
    # The line the card shows under that name (display.subtitle), when the author wrote one.
    deploy_profile_display_subtitle: str | None
    # Where the browser loads the logo the card shows beside the name (the profile's
    # display.logo file, through GET /api/v1/model-catalog/deploy-profiles/read-logo),
    # or None when the profile has no logo to show.
    deploy_profile_display_logo_url: str | None
    # The profile's marker file, relative to the profile directory.
    marker_path: str
    # The catalog revision the listing shows: a commit through catalogs/files/commit
    # names it as its base_model_catalog_revision_id.
    model_catalog_revision_id: str
    # The file the view opens when no file is named: the first viewable one of
    # README.md, compose.yaml, app.yaml in the profile directory, else the marker file.
    default_open_path: str
    files: list[DeployProfileFileNode]


class DeployProfileFileContent(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    path: str
    language: str
    content: str


def summary_display_field(summary: dict[str, Any] | None, field: str) -> str | None:
    """One text field of a listing summary's ``display`` block (the marker's own
    ``display``), or None when the summary carries none."""
    display = (summary or {}).get("display")
    value = display.get(field) if isinstance(display, dict) else None
    return value if isinstance(value, str) and value else None


def _summary_display_name(index_row: ModelCatalogDeployProfileRow) -> str | None:
    return summary_display_field(index_row.summary, "name")


def _summary_display_subtitle(index_row: ModelCatalogDeployProfileRow) -> str | None:
    return summary_display_field(index_row.summary, "subtitle")


def _summary_display_logo_url(index_row: ModelCatalogDeployProfileRow) -> str | None:
    return deploy_profile_logo_url(
        index_row.model_catalog_id,
        index_row.deploy_profile_path,
        index_row.model_catalog_revision_id,
        summary_display_field(index_row.summary, "logo"),
    )


#: The files the manifest view opens first, in order of preference, before the marker:
#: the profile's own description, then what it runs.
_DEFAULT_OPEN_FILE_NAMES = ("README.md", "compose.yaml", "app.yaml")


def _default_open_path(files: list[DeployProfileFileNode], marker_path: str) -> str:
    """The first viewable preferred file at the top of the profile directory, else the
    marker file."""
    viewable_top_level = {
        node.name for node in files if node.kind == "file" and node.viewable
    }
    return next(
        (name for name in _DEFAULT_OPEN_FILE_NAMES if name in viewable_top_level),
        marker_path,
    )


def deploy_profile_file_language(path: str) -> str | None:
    return DEPLOY_PROFILE_FILE_LANGUAGES.get(posixpath.splitext(path)[1].lower())


def _deploy_profile_directory_prefix(
    model_catalog_id: str, index_row: ModelCatalogDeployProfileRow
) -> str:
    """The listed profile's directory in the revision the index row was parsed from:
    the views show the profile as the catalog lists it."""
    profile_directory = posixpath.dirname(index_row.marker_path)
    return model_catalog_object_key(
        model_catalog_id,
        index_row.model_catalog_revision_id,
        f"{profile_directory}/" if profile_directory else "",
    )


def _deploy_profile_file_tree(sizes: dict[str, int]) -> list[DeployProfileFileNode]:
    """The flat key listing nested into directories: directories first, then by name."""
    root: list[DeployProfileFileNode] = []
    directories: dict[str, DeployProfileFileNode] = {}
    for path in sorted(sizes):
        parent_children = root
        parts = path.split("/")
        for depth, part in enumerate(parts[:-1]):
            directory_path = "/".join(parts[: depth + 1])
            directory = directories.get(directory_path)
            if directory is None:
                directory = DeployProfileFileNode(
                    name=part,
                    path=directory_path,
                    kind="directory",
                    size_bytes=None,
                    language=None,
                    viewable=False,
                    children=[],
                )
                directories[directory_path] = directory
                parent_children.append(directory)
            parent_children = directory.children
        language = deploy_profile_file_language(path)
        parent_children.append(
            DeployProfileFileNode(
                name=parts[-1],
                path=path,
                kind="file",
                size_bytes=sizes[path],
                language=language,
                viewable=language is not None
                and sizes[path] <= MAX_VIEWABLE_DEPLOY_PROFILE_FILE_BYTES,
                children=[],
            )
        )

    def ordered(nodes: list[DeployProfileFileNode]) -> list[DeployProfileFileNode]:
        for node in nodes:
            node.children = ordered(node.children)
        return sorted(nodes, key=lambda node: (node.kind != "directory", node.name.lower()))

    return ordered(root)


@router.get("/deploy-profiles/list-files", **admin_ui())
async def list_deploy_profile_files(
    request: Request,
    model_catalog_id: str = Query(
        ...,
        description=(
            "Id of the model catalog that holds the deploy profile, as listed by GET "
            "/api/v1/model-catalog/catalogs/list (also the model_catalog_id field of each "
            "entry of GET /api/v1/model-catalog/deploy-profiles/list). The catalog must be "
            "registered and enabled."
        ),
    ),
    deploy_profile_path: str = Query(
        ...,
        description=(
            "The deploy profile's path in that model catalog: its directory's path from the "
            "repository's root, for example 'nvidia-rtx-pro-6000-blackwell/qwen3' (the "
            "deploy_profile_path "
            "field of an entry of GET /api/v1/model-catalog/deploy-profiles/list). The "
            "profile must have been imported as valid."
        ),
    ),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileFiles:
    """Every file of one deploy profile's directory, nested, as the manifest view's tree.

    Each file says whether the view can open it, so the tree greys out the rest
    without the browser deciding by extension or size.
    """
    index_row = await _usable_deploy_profile_index_row(
        database_session, model_catalog_id, deploy_profile_path
    )
    object_store = document_object_store_of(request)
    sizes = await object_store.list_keys_with_sizes(
        _deploy_profile_directory_prefix(model_catalog_id, index_row)
    )
    files = _deploy_profile_file_tree(sizes)
    marker_path = posixpath.basename(index_row.marker_path)
    return DeployProfileFiles(
        model_catalog_id=model_catalog_id,
        deploy_profile_path=deploy_profile_path,
        deploy_profile_display_name=_summary_display_name(index_row),
        deploy_profile_display_subtitle=_summary_display_subtitle(index_row),
        deploy_profile_display_logo_url=_summary_display_logo_url(index_row),
        marker_path=marker_path,
        model_catalog_revision_id=index_row.model_catalog_revision_id,
        default_open_path=_default_open_path(files, marker_path),
        files=files,
    )


@router.get("/deploy-profiles/read-file", **admin_ui())
async def read_deploy_profile_file(
    request: Request,
    model_catalog_id: str = Query(
        ...,
        description=(
            "Id of the model catalog that holds the deploy profile, as listed by GET "
            "/api/v1/model-catalog/catalogs/list (also the model_catalog_id field of each "
            "entry of GET /api/v1/model-catalog/deploy-profiles/list). The catalog must be "
            "registered and enabled."
        ),
    ),
    deploy_profile_path: str = Query(
        ...,
        description=(
            "The deploy profile's path in that model catalog: its directory's path from the "
            "repository's root, for example 'nvidia-rtx-pro-6000-blackwell/qwen3' (the "
            "deploy_profile_path "
            "field of an entry of GET /api/v1/model-catalog/deploy-profiles/list). The "
            "profile must have been imported as valid."
        ),
    ),
    path: str = Query(
        ...,
        description=(
            "Path of the file relative to the deploy profile's directory, exactly as the "
            "path field of a file node returned by GET "
            "/api/v1/model-catalog/deploy-profiles/list-files. Only files that listing "
            "marks viewable (YAML, JSON, Markdown, or text within the size limit) can be read."
        ),
    ),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileFileContent:
    """One file of a deploy profile's directory, as text, for the manifest view.

    ``path`` is served only when it is a file the directory's listing holds, so no
    spelling of it reaches outside the profile; its size is checked from the listing
    before a byte is read.
    """
    index_row = await _usable_deploy_profile_index_row(
        database_session, model_catalog_id, deploy_profile_path
    )
    object_store = document_object_store_of(request)
    prefix = _deploy_profile_directory_prefix(model_catalog_id, index_row)
    sizes = await object_store.list_keys_with_sizes(prefix)
    if path not in sizes:
        raise HTTPException(
            status_code=HTTPStatus.NOT_FOUND,
            detail=(
                f"Deploy profile {deploy_profile_path!r} holds no file {path!r}; the "
                "model catalog may have been updated since the file list was shown. "
                "Reload the page to see the current files."
            ),
        )
    language = deploy_profile_file_language(path)
    if language is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The file {path!r} is not a type Show definition displays; it shows "
                "YAML, JSON, Markdown, and text files."
            ),
        )
    if sizes[path] > MAX_VIEWABLE_DEPLOY_PROFILE_FILE_BYTES:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The file {path!r} is {sizes[path]} bytes, more than the "
                f"{MAX_VIEWABLE_DEPLOY_PROFILE_FILE_BYTES} bytes Show definition "
                "displays."
            ),
        )
    try:
        content_bytes = await object_store.read_object(f"{prefix}{path}")
    except DocumentObjectKeyNotFound as exc:
        raise HTTPException(
            status_code=HTTPStatus.CONFLICT,
            detail=(
                f"The file {path!r} of deploy profile {deploy_profile_path!r} was "
                "removed while it was being opened; the model catalog is being "
                "updated. Reload the page, then pick the file again."
            ),
        ) from exc
    try:
        content = content_bytes.decode("utf-8")
    except UnicodeDecodeError as exc:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The file {path!r} is not UTF-8 text ({exc}), so Show definition "
                "cannot display it."
            ),
        ) from exc
    return DeployProfileFileContent(path=path, language=language, content=content)


class DeployProfileFoundByPath(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    # The deploy profile whose directory holds the path: its directory's path from the
    # repository's root.
    deploy_profile_path: str
    # The rest of the path below that directory (a file or a directory inside the
    # profile), as the path field of GET /api/v1/model-catalog/deploy-profiles/list-files
    # names it; None when the path is the profile's directory itself. Not checked to
    # exist: read-file answers whether it does.
    path_in_profile: str | None


def deploy_profile_holding(
    deploy_profile_paths: list[str], repository_path: str
) -> tuple[str, str | None] | None:
    """The profile whose directory is ``repository_path`` or holds it, with the path below
    that directory (None for the directory itself); None when no listed profile holds it.
    The longest match wins, so the answer never depends on the listing's order."""
    for deploy_profile_path in sorted(deploy_profile_paths, key=len, reverse=True):
        if repository_path == deploy_profile_path:
            return deploy_profile_path, None
        if repository_path.startswith(f"{deploy_profile_path}/"):
            return deploy_profile_path, repository_path[len(deploy_profile_path) + 1 :]
    return None


@router.get("/deploy-profiles/find-by-path", **admin_ui())
async def find_deploy_profile_by_path(
    model_catalog_id: str = Query(
        ...,
        description=(
            "Id of the model catalog to look in, as listed by GET "
            "/api/v1/model-catalog/catalogs/list. The catalog must be registered and enabled."
        ),
    ),
    path: str = Query(
        ...,
        min_length=1,
        max_length=2048,
        description=(
            "A path from the catalog repository's root: a deploy profile's directory, for "
            "example 'nvidia-rtx-pro-6000-blackwell/qwen3', or a file or directory inside one, for "
            "example "
            "'nvidia-rtx-pro-6000-blackwell/qwen3/compose.yaml'. A leading or trailing '/' is "
            "ignored."
        ),
    ),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileFoundByPath:
    """Which one deploy profile of the catalog holds a path, and the rest of the path
    below the profile's directory: how a page address with a file's full path
    (``/blob/<path>``) finds its profile. Reads only the catalog's deploy profile list at
    its current revision, the one GET /api/v1/model-catalog/deploy-profiles/list
    answers; the rest of the path is not checked to exist. Profiles do not nest; were
    one inside another, the deepest one holding the path answers. Refusals name their
    reason: 404 for an unknown catalog or a path no profile holds, 422 for a disabled
    catalog."""
    await _enabled_registry_row(database_session, model_catalog_id)
    wanted = path.strip("/")
    deploy_profile_paths = list(
        (
            await database_session.execute(
                select(ModelCatalogDeployProfileRow.deploy_profile_path).where(
                    ModelCatalogDeployProfileRow.model_catalog_id == model_catalog_id
                )
            )
        )
        .scalars()
        .all()
    )
    found = deploy_profile_holding(deploy_profile_paths, wanted)
    if found is None:
        raise HTTPException(
            status_code=HTTPStatus.NOT_FOUND,
            detail=(
                f"No deploy profile of model catalog {model_catalog_id!r} holds {wanted!r}. "
                "A deploy profile is a directory with an ai-deploy.yaml file; write its path, "
                "or the path of a file inside it, from the repository's root. Each entry of "
                "GET /api/v1/model-catalog/deploy-profiles/list names one as "
                "deploy_profile_path."
            ),
        )
    deploy_profile_path, path_in_profile = found
    return DeployProfileFoundByPath(
        model_catalog_id=model_catalog_id,
        deploy_profile_path=deploy_profile_path,
        path_in_profile=path_in_profile,
    )


#: How a logo is served. ``nosniff`` keeps the browser to the type the control plane
#: read from the bytes; the content security policy lets an SVG draw and nothing more
#: (no script, no request anywhere), also when someone opens its URL on its own.
_LOGO_RESPONSE_HEADERS = {
    "X-Content-Type-Options": "nosniff",
    "Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; sandbox",
    # The URL names the catalog revision, and a revision never changes.
    "Cache-Control": "private, max-age=31536000, immutable",
}


@router.get(
    "/deploy-profiles/read-logo",
    response_class=Response,
    responses={
        200: {
            "content": {media_type: {} for media_type in LOGO_MEDIA_TYPES},
            "description": "The logo's image.",
        }
    },
    **admin_ui(),
)
async def read_deploy_profile_logo(
    request: Request,
    model_catalog_id: str = Query(
        ...,
        description=(
            "Id of the model catalog that holds the deploy profile: the model_catalog_id "
            "field of an entry of GET /api/v1/model-catalog/deploy-profiles/list. The "
            "catalog must be registered and enabled."
        ),
    ),
    deploy_profile_path: str = Query(
        ...,
        description=(
            "The deploy profile's path in that model catalog: its directory's path from the "
            "repository's root (the deploy_profile_path field of an entry of GET "
            "/api/v1/model-catalog/deploy-profiles/list)."
        ),
    ),
    model_catalog_revision_id: str = Query(
        ...,
        description=(
            "The catalog revision the logo is read at. Use the URL a listing gives "
            "(display.logo_url, deploy_profile_display_logo_url), which names the "
            "revision the listing shows; another revision is refused with 404."
        ),
    ),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> Response:
    """The logo a deploy profile's catalog card shows: the image file its display.logo
    names, from the catalog revision the control plane imported.

    Read only. Answers the image's bytes with its type (SVG, PNG or WebP, read from the
    bytes), cacheable for good because the URL names the revision. 404 when the
    profile names no logo, its file is missing, or the revision is not the one listed;
    422 when the file is not an image a logo may be or is too large. The deploy profile
    checker reports the same problems (rule marker.logo-file).
    """
    index_row = await _usable_deploy_profile_index_row(
        database_session, model_catalog_id, deploy_profile_path
    )
    if index_row.model_catalog_revision_id != model_catalog_revision_id:
        raise HTTPException(
            status_code=HTTPStatus.NOT_FOUND,
            detail=(
                f"Deploy profile {deploy_profile_path!r} is listed at catalog revision "
                f"{index_row.model_catalog_revision_id!r}, not "
                f"{model_catalog_revision_id!r}; the catalog was updated since the page "
                "was loaded. Reload the page to see the current logo."
            ),
        )
    logo_path = summary_display_field(index_row.summary, "logo")
    if logo_path is None:
        raise HTTPException(
            status_code=HTTPStatus.NOT_FOUND,
            detail=(
                f"Deploy profile {deploy_profile_path!r} has no logo to show: its "
                "display.logo names none, or names a file the deploy profile checker "
                "reports (rule marker.logo-file)."
            ),
        )
    object_store = document_object_store_of(request)
    key = f"{_deploy_profile_directory_prefix(model_catalog_id, index_row)}{logo_path}"
    # The size from the listing first, so an oversized file is refused unread. The
    # listing answers keys minus the prefix it was given: the file itself is "".
    size_bytes = (await object_store.list_keys_with_sizes(key)).get("")
    if size_bytes is None:
        raise HTTPException(
            status_code=HTTPStatus.NOT_FOUND,
            detail=f"Deploy profile {deploy_profile_path!r}: {logo_missing_message(logo_path)}.",
        )
    if size_bytes > MAX_LOGO_BYTES:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"Deploy profile {deploy_profile_path!r}: "
                f"{logo_oversize_message(logo_path, size_bytes)}."
            ),
        )
    try:
        content = await object_store.read_object(key)
    except DocumentObjectKeyNotFound as exc:
        raise HTTPException(
            status_code=HTTPStatus.CONFLICT,
            detail=(
                f"The logo of deploy profile {deploy_profile_path!r} was removed while it "
                "was being read; the model catalog is being updated. Reload the page."
            ),
        ) from exc
    media_type = logo_media_type(content)
    if media_type is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=f"Deploy profile {deploy_profile_path!r}: {logo_type_message(logo_path)}.",
        )
    return Response(content=content, media_type=media_type, headers=_LOGO_RESPONSE_HEADERS)
