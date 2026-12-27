"""The model catalog import: one commit of a catalog's own repository in, its revision
in object storage and its deploy-profile index out.

The import reads the catalog's repository on the catalog git server
(``control_plane.catalog_repositories``), parses every profile directory (one invalid
profile is recorded with its complete reason instead of hiding its siblings), stores the
commit's files under ``model-catalogs/<model_catalog_id>/revisions/<revision>/`` once,
rebuilds the index rows with each profile's content digest, and prunes old revisions.
One import of a catalog runs at a time, whichever control-plane backend instance runs
it (a lease on the catalog's row). At start, every catalog's repository is set up and
every catalog never imported is imported.

PostgreSQL is authoritative for the registry (``model_catalogs``), the imported
revisions (``model_catalog_revisions``) and the index (``model_catalog_deploy_profiles``);
object storage holds only bytes.
"""


import asyncio
import logging
import posixpath
import re
from datetime import UTC, datetime, timedelta
from typing import Any

from pydantic import BaseModel, ConfigDict
from sqlalchemy import delete, or_, select, update
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.ai_deploy_profiles import (
    AI_DEPLOY_MARKER_FILENAMES,
    AiDeployProfileError,
    deployment_profile_summary,
)
from control_plane.log_expectations import log_expected_exception
from control_plane.catalog_checksums import (
    SHA256SUMS_FILENAME,
    CatalogChecksumsError,
    catalog_checksums,
    parse_sha256sums,
    render_sha256sums,
    require_safe_catalog_path,
)
from control_plane.catalog_repositories import ensure_catalog_repository, follows_a_branch, imported_branch
from control_plane.catalog_git import (
    GitCatalogError,
    catalog_git_repository,
    repository_catalog_id,
    repository_path,
    fetch_git_commit_files,
    resolve_git_commit,
)
from control_plane.config import settings
from control_plane.database import end_transaction_before_waiting, session_factory
from control_plane.atomicity import (
    conditional_update,
)
from control_plane.document_object_store import (
    DocumentObjectKeyNotFound,
    DocumentObjectStore,
    model_catalog_object_key,
    model_catalog_prefix,
    model_catalog_built_prefix,
    model_catalog_revision_prefix,
    MODEL_CATALOGS_OBJECT_STORAGE_PREFIX,
)
from control_plane.models import (
    ModelCatalogRevisionRow,
    ModelCatalogRow,
)
from control_plane.redaction import redact_text


logger = logging.getLogger("uvicorn.error")


#: Every filename that makes a directory a profile. Exactly one per directory.
PROFILE_MARKER_FILENAMES = AI_DEPLOY_MARKER_FILENAMES


DEFAULT_RETAINED_REVISIONS = 3


#: Bounds on one catalog's content, so a pathological catalog is refused with a
#: reason instead of exhausting memory: files, one file, and the whole tree.
MAX_CATALOG_FILE_COUNT = 20_000


MAX_CATALOG_FILE_BYTES = 64 * (1 << 20)


MAX_CATALOG_TOTAL_BYTES = 256 * (1 << 20)


class ModelCatalogError(Exception):
    """A model catalog cannot be used; the message carries the complete reason."""


class ModelCatalogNotFoundError(ModelCatalogError):
    """No model catalog is registered under that id."""


class ModelCatalogImportError(ModelCatalogError):
    """A catalog's content could not be imported; the message is the whole reason."""


class ModelCatalogImportResult(BaseModel):
    """What one import did, for logs and tests; the registry row is the record."""

    model_config = ConfigDict(extra="forbid", frozen=True)

    model_catalog_id: str
    model_catalog_revision_id: str
    up_to_date: bool
    deploy_profile_count: int
    invalid_deploy_profile_count: int


def _normalized_optional_text(value: str | None) -> str | None:
    """A trimmed value, with blank as NULL: a whitespace-only identity or issuer is
    not set, and storing it as text would hide that behind a value that parses."""
    if value is None:
        return None
    trimmed = value.strip()
    return trimmed or None


class ParsedModelCatalogProfile(BaseModel):
    """One profile file of one catalog as the import parsed it, valid or not."""

    model_config = ConfigDict(extra="forbid", frozen=True)

    deploy_profile_path: str
    marker_path: str
    valid: bool
    error: str | None = None
    summary: dict[str, Any] | None = None


async def _files_from_git(registry_row: ModelCatalogRow, commit: str) -> dict[str, bytes]:
    """One commit of the catalog's own repository on the catalog git server, bounded
    like any catalog: every file, or with a subdirectory, the files below it with paths
    relative to it. The upstream is never read here: the catalog git server holds its
    copy (control_plane.catalog_repositories)."""
    try:
        return await fetch_git_commit_files(
            "",
            commit,
            timeout_seconds=settings.catalog_git_timeout_seconds,
            max_file_count=MAX_CATALOG_FILE_COUNT,
            max_file_bytes=MAX_CATALOG_FILE_BYTES,
            max_total_bytes=MAX_CATALOG_TOTAL_BYTES,
            subdirectory=registry_row.git_subdirectory,
            catalog_git_server=catalog_git_repository(repository_catalog_id(registry_row)),
        )
    except GitCatalogError as exc:
        raise ModelCatalogImportError(str(exc)) from exc


async def offered_model_catalog_revision_id(registry_row: ModelCatalogRow) -> str:
    """The commit the catalog's own repository on the catalog git server holds now, on
    the branch the import reads, without importing it: a look-up of a few hundred bytes
    that never leaves the control plane. Raises `ModelCatalogImportError` with the
    complete reason when the repository cannot say."""
    try:
        return await resolve_git_commit(
            "",
            imported_branch(registry_row),
            timeout_seconds=settings.catalog_git_timeout_seconds,
            catalog_git_server=catalog_git_repository(repository_catalog_id(registry_row)),
        )
    except GitCatalogError as exc:
        raise ModelCatalogImportError(str(exc)) from exc


#: How long the first import of a catalog that follows an upstream branch waits for the
#: catalog git server's first copy of it: one follow round (its interval) and margin.
FIRST_COPY_WAIT_SECONDS = 150.0


_FIRST_COPY_POLL_SECONDS = 5.0


async def _offered_revision_waiting_for_the_first_copy(registry_row: ModelCatalogRow) -> str:
    """The revision the catalog's own repository offers; for a catalog that follows an
    upstream branch, waiting for the catalog git server's first copy when there is none
    yet. Raises ``ModelCatalogImportError`` with the reason when none arrives."""
    deadline = asyncio.get_running_loop().time() + FIRST_COPY_WAIT_SECONDS
    while True:
        try:
            return await offered_model_catalog_revision_id(registry_row)
        except ModelCatalogImportError as error:
            nothing_yet = "Nothing was pushed to this catalog's branch" in str(error)
            if not (nothing_yet and follows_a_branch(registry_row)):
                raise
            if asyncio.get_running_loop().time() >= deadline:
                raise ModelCatalogImportError(
                    f"The control plane's catalog git server has not copied branch "
                    f"{registry_row.git_ref!r} of {registry_row.source_location} after "
                    f"{FIRST_COPY_WAIT_SECONDS:.0f} seconds. Check that the repository and "
                    "the branch exist and are readable without sign-in from the control "
                    "plane's network, through its outbound proxy when it has one. The control "
                    "plane tries the import again every few minutes."
                ) from error
        await asyncio.sleep(_FIRST_COPY_POLL_SECONDS)


def _parse_catalog_files(
    files: dict[str, bytes],
    git_subdirectory: str | None,
    file_sizes: dict[str, int] | None = None,
) -> list[ParsedModelCatalogProfile]:
    """Every profile directory in one catalog's content, parsed and summarized.

    ``files`` are by path relative to the catalog root (the catalog's
    ``git_subdirectory``, or the repository root). A profile is named by its deploy
    profile path: its directory from the repository's root, the subdirectory included,
    so the same path names the same directory in the repository, in the API and in the
    page's address.

    A directory is a profile when it holds exactly one ai-deploy marker. A directory
    with several is refused naming all of them -- one marker per directory. A profile
    that cannot be parsed or validated becomes an invalid entry carrying the complete
    reason; it never hides its sibling profiles.

    ``file_sizes`` are every file's size by the same paths, when ``files`` holds only
    the files read by content (a catalog build); without it the sizes are the files'
    own.
    """
    sizes = file_sizes if file_sizes is not None else {path: len(data) for path, data in files.items()}
    markers_by_directory: dict[str, list[str]] = {}
    for path in sorted(files):
        if posixpath.basename(path) in PROFILE_MARKER_FILENAMES:
            markers_by_directory.setdefault(posixpath.dirname(path), []).append(path)

    entries: list[ParsedModelCatalogProfile] = []
    for directory, marker_paths in sorted(markers_by_directory.items()):
        if not directory:
            # A marker at the catalog root has no directory of its own; the marker
            # file's repository path keeps the row addressable while the reason says
            # what to do.
            entries.append(
                ParsedModelCatalogProfile(
                    deploy_profile_path=repository_path(marker_paths[0], git_subdirectory),
                    marker_path=marker_paths[0],
                    valid=False,
                    error=(
                        "its profile file sits at the catalog root, so it has no "
                        "profile directory to be listed under; move it into a "
                        "directory"
                    ),
                )
            )
            continue
        deploy_profile_path = repository_path(directory, git_subdirectory)
        if len(marker_paths) > 1:
            entries.append(
                ParsedModelCatalogProfile(
                    deploy_profile_path=deploy_profile_path,
                    marker_path=marker_paths[0],
                    valid=False,
                    error=(
                        "its directory holds more than one profile marker ("
                        + ", ".join(marker_paths)
                        + "); one marker per directory -- ai-deploy.yaml, or one of "
                        "its .yml/.json spellings, but never two"
                    ),
                )
            )
            continue
        entries.append(
            _parse_ai_deploy_profile_marker(deploy_profile_path, marker_paths[0], files, sizes)
        )
    return sorted(entries, key=lambda entry: entry.marker_path)


def _parse_ai_deploy_profile_marker(
    deploy_profile_path: str,
    marker_path: str,
    files: dict[str, bytes],
    file_sizes: dict[str, int] | None = None,
) -> ParsedModelCatalogProfile:
    """One ai-deploy marker, read and summarized for the listing.

    Whether the profile can be read is the deploy profile checker's judgement
    (``readable_profile``): a profile it cannot read is listed with the checker's
    reason and is never deployable. Every other rule is the checker's report, which
    never makes a profile unreadable (#186). The listing summary is built from the
    files the checker read.
    """
    from control_plane.deploy_profile_checks import UnreadableProfileError, readable_profile
    from control_plane.deploy_profile_checks.catalog import files_of_profile
    from control_plane.deploy_profile_logos import shown_logo_path

    profile_directory = posixpath.dirname(marker_path)
    profile_files = files_of_profile(files, profile_directory)
    if file_sizes is None:
        file_sizes = {path: len(data) for path, data in files.items()}
    try:
        readable = readable_profile(profile_files, deploy_profile_path)
        summary = deployment_profile_summary(
            deploy_profile_path,
            readable.document,
            readable.compose_document,
            {
                path[len(profile_directory) + 1 :]: size
                for path, size in file_sizes.items()
                if path.startswith(profile_directory + "/")
            },
            shown_logo_path=shown_logo_path(readable.document.display.logo, profile_files),
            profile_file_bytes=profile_files,
        )
    except (UnreadableProfileError, AiDeployProfileError) as exc:
        return ParsedModelCatalogProfile(
            deploy_profile_path=deploy_profile_path,
            marker_path=marker_path,
            valid=False,
            error=str(exc),
        )
    return ParsedModelCatalogProfile(
        deploy_profile_path=deploy_profile_path,
        marker_path=marker_path,
        valid=True,
        summary=summary,
    )


async def _publish_revision_content(
    object_store: DocumentObjectStore,
    model_catalog_id: str,
    model_catalog_revision_id: str,
    files: dict[str, bytes],
) -> None:
    """Write one revision's files under the revision's own prefix.

    Runs before any row names the revision, so a revision a row points at is always
    whole; the prefix is named by the revision id and never written again, so a reader
    of an older revision is never disturbed by an import and needs no lock. Writing a
    revision a crashed import already began is the same bytes again under the same
    keys; anything a crash left behind under a revision no row names is removed by the
    next pruning.
    """
    for path in sorted(files):
        await object_store.write_object(
            model_catalog_object_key(model_catalog_id, model_catalog_revision_id, path),
            files[path],
        )
    # Last, so a revision whose SHA256SUMS is present has every file it lists.
    await object_store.write_object(
        model_catalog_object_key(model_catalog_id, model_catalog_revision_id, SHA256SUMS_FILENAME),
        render_sha256sums(catalog_checksums(files)),
    )


#: Object storage reads at once when a revision stored without a SHA256SUMS has its
#: list computed from its files (about a thousand files for a large catalog).
_CONCURRENT_CHECKSUM_FILE_READS = 32


async def read_revision_checksums(
    object_store: DocumentObjectStore, model_catalog_id: str, model_catalog_revision_id: str
) -> dict[str, str]:
    """The checksums one stored revision lists in its SHA256SUMS, by path.

    A revision stored before revisions carried a SHA256SUMS has its list computed from
    its files once and stored beside them: the files are the revision, the list only
    describes them, so writing it changes nothing a reader of the revision sees.
    """
    key = model_catalog_object_key(
        model_catalog_id, model_catalog_revision_id, SHA256SUMS_FILENAME
    )
    try:
        data = await object_store.read_object(key)
    except DocumentObjectKeyNotFound:
        prefix = model_catalog_revision_prefix(model_catalog_id, model_catalog_revision_id)
        sizes = await object_store.list_keys_with_sizes(prefix)
        if not sizes:
            raise ModelCatalogImportError(
                f"Revision {model_catalog_revision_id} of model catalog {model_catalog_id!r} "
                "has no files in object storage. This is a defect, not a problem with your "
                "catalog; an error report has been generated, so contact support with its id."
            ) from None
        limit = asyncio.Semaphore(_CONCURRENT_CHECKSUM_FILE_READS)

        async def read(name: str) -> bytes:
            async with limit:
                return await object_store.read_object(f"{prefix}{name}")

        # TaskGroup, not gather: the first failed read cancels the others (fail-fast),
        # and the reader sees the first failure's own exception.
        try:
            async with asyncio.TaskGroup() as group:
                reads = {name: group.create_task(read(name)) for name in sorted(sizes)}
        except ExceptionGroup as failed:
            raise failed.exceptions[0] from failed
        files = {name: task.result() for name, task in reads.items()}
        data = render_sha256sums(catalog_checksums(files))
        await object_store.write_object(key, data)
    try:
        return parse_sha256sums(data, context=key)
    except CatalogChecksumsError as exc:
        raise ModelCatalogImportError(
            f"{exc} This is a defect, not a problem with your catalog; an error report has "
            "been generated, so contact support with its id."
        ) from exc


def _refuse_reserved_paths(files: dict[str, bytes], source_description: str) -> None:
    """A catalog's own files may not take the revision's SHA256SUMS name, nor any path
    that is not a plain relative path."""
    for path in sorted(files):
        try:
            require_safe_catalog_path(path, context=source_description)
        except CatalogChecksumsError as exc:
            raise ModelCatalogImportError(str(exc)) from exc


async def _require_registry_row(
    database_session: AsyncSession, model_catalog_id: str
) -> ModelCatalogRow:
    registry_row = (
        await database_session.execute(
            select(ModelCatalogRow).where(
                ModelCatalogRow.model_catalog_id == model_catalog_id
            )
        )
    ).scalar_one_or_none()
    if registry_row is None:
        raise ModelCatalogNotFoundError(
            f"No model catalog is registered as {model_catalog_id!r}; add it under "
            "Configuration → Catalogs first."
        )
    return registry_row


async def _record_failed_fetch(
    database_session: AsyncSession, model_catalog_id: str, exc: Exception
) -> None:
    """Put the failed fetch on the registry row, so the next listing shows the reason.

    The original exception is always re-raised by the caller; this only records. If
    the session that failed is itself unusable, a fresh one gets one more try, and a
    recording that also fails is logged with its own complete reason rather than
    masking the original.
    """
    reason = redact_text(
        f"Importing model catalog {model_catalog_id!r} failed: {exc}"
    )
    finished_at = datetime.now(UTC)

    async def _write_on(session: AsyncSession) -> None:
        await session.rollback()
        await session.execute(
            update(ModelCatalogRow)
            .where(ModelCatalogRow.model_catalog_id == model_catalog_id)
            .values(
                last_fetch_finished_at=finished_at,
                last_fetch_status="failed",
                last_fetch_reason=reason,
            )
        )
        await session.commit()

    try:
        await _write_on(database_session)
    except Exception as record_failure:
        log_expected_exception(
            "Could not record the failed import of model catalog %s on the session it "
            "failed on (%s): %s; trying a fresh session",
            model_catalog_id,
            type(record_failure).__name__,
            record_failure,
        )
        try:
            async with session_factory() as fresh_session:
                await _write_on(fresh_session)
        except Exception as fresh_failure:
            log_expected_exception(
                "Could not record the failed import of model catalog %s at all (%s): "
                "%s; the reason stays in this log line: %s",
                model_catalog_id,
                type(fresh_failure).__name__,
                fresh_failure,
                reason,
            )


async def _prune_revisions(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    registry_row: ModelCatalogRow,
) -> None:
    """Keep the newest ``retained_revisions`` revisions and the current one; delete the
    rest, their files with their rows. No record reads an older revision: a deployed
    service reads its snapshot, and a download records the profile's content digest.

    A revision's files go first and its row after: a row never names a revision whose
    files are gone, while files a crash left without a row (an import interrupted
    after writing them, a pruning interrupted before the row) are found here as
    prefixes no row names, and deleted too.
    """
    model_catalog_id = registry_row.model_catalog_id
    revision_rows = (
        (
            await database_session.execute(
                select(ModelCatalogRevisionRow)
                .where(ModelCatalogRevisionRow.model_catalog_id == model_catalog_id)
                .order_by(
                    ModelCatalogRevisionRow.fetched_at.desc(),
                    ModelCatalogRevisionRow.model_catalog_revision_id.desc(),
                )
            )
        )
        .scalars()
        .all()
    )
    kept = {registry_row.current_model_catalog_revision_id}
    kept |= {
        row.model_catalog_revision_id for row in revision_rows[: registry_row.retained_revisions]
    }
    stored_revision_ids = {
        name.split("/", 1)[0]
        for name in await object_store.list_keys_with_sizes(
            f"{model_catalog_prefix(model_catalog_id)}revisions/"
        )
    }
    pruned = [row for row in revision_rows if row.model_catalog_revision_id not in kept]
    row_revision_ids = {row.model_catalog_revision_id for row in revision_rows}
    stored_built_revision_ids = {
        name.split("/", 1)[0]
        for name in await object_store.list_keys_with_sizes(
            f"{model_catalog_prefix(model_catalog_id)}built/"
        )
    }
    for revision_id in sorted(
        {row.model_catalog_revision_id for row in pruned}
        | ((stored_revision_ids | stored_built_revision_ids) - row_revision_ids - kept)
    ):
        await object_store.delete_prefix(
            model_catalog_revision_prefix(model_catalog_id, revision_id)
        )
        # The revision's built states go with its content.
        await object_store.delete_prefix(
            model_catalog_built_prefix(model_catalog_id, revision_id)
        )
    for row in pruned:
        await database_session.delete(row)


def _record_offered_revision(
    registry_row: ModelCatalogRow, revision_id: str, checked_at: datetime
) -> None:
    """An import of the source's content is also an answer to "what does the source
    offer now": at this moment, exactly the revision just imported."""
    registry_row.available_model_catalog_revision_id = revision_id
    registry_row.available_checked_at = checked_at
    registry_row.last_check_status = "ok"
    registry_row.last_check_reason = None


async def import_model_catalog_content(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    model_catalog_id: str,
    git_commit: str | None = None,
) -> ModelCatalogImportResult:
    """Import one catalog's content (``_import_model_catalog_content``), then build its
    state on this instance and wait for it, so an import's answer means its profiles are
    listed here. A failed build never fails the import: the list's status for the
    catalog carries its reason and error report."""
    result = await _import_model_catalog_content(database_session, object_store, model_catalog_id, git_commit)
    from control_plane.model_catalog_built_state import model_catalog_built_states

    await model_catalog_built_states.build_now(database_session, model_catalog_id, object_store)
    return result


async def _import_model_catalog_content(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    model_catalog_id: str,
    git_commit: str | None = None,
) -> ModelCatalogImportResult:
    """Import one catalog's content and make it the indexed revision.

    The catalog imports ``git_commit`` when one is named (the revision an update check
    found), and otherwise the commit its ref names now. Raises `ModelCatalogNotFoundError` for an unregistered id
    and `ModelCatalogError` (or an object-store error) when the content cannot be read,
    published, or parsed; every failure is recorded on the registry row as the last
    fetch's outcome with the complete sanitized reason. Importing unchanged content is
    a recognized no-op.
    """
    registry_row = await _require_registry_row(database_session, model_catalog_id)
    now = datetime.now(UTC)
    registry_row.last_fetch_started_at = now
    await database_session.commit()
    try:
        # A revision is its commit: resolved first, so the files fetched are exactly
        # the commit recorded, whatever the branch does meanwhile. A branch the catalog
        # git server has not copied yet (a catalog just added) is waited for.
        revision_id = git_commit or await _offered_revision_waiting_for_the_first_copy(registry_row)
        files = await _files_from_git(registry_row, revision_id)
        _refuse_reserved_paths(files, f"The content of model catalog {model_catalog_id!r}")
        entries = _parse_catalog_files(files, registry_row.git_subdirectory)
        existing = (
            await database_session.execute(
                select(ModelCatalogRevisionRow).where(
                    ModelCatalogRevisionRow.model_catalog_id == model_catalog_id,
                    ModelCatalogRevisionRow.model_catalog_revision_id == revision_id,
                )
            )
        ).scalar_one_or_none()
        # The revision's files first, then the rows that name it. A revision seen
        # before is written again too: its files may have been pruned while it was not
        # current, and writing the same bytes under the same keys changes nothing a
        # reader of it could notice.
        await end_transaction_before_waiting(database_session)
        await _publish_revision_content(object_store, model_catalog_id, revision_id, files)
        finished_at = datetime.now(UTC)
        if existing is not None:
            registry_row.current_model_catalog_revision_id = revision_id
            registry_row.last_fetch_finished_at = finished_at
            registry_row.last_fetch_status = "ok"
            registry_row.last_fetch_reason = None
            _record_offered_revision(registry_row, revision_id, finished_at)
            # The revision row's counts are what the import returns: they come
            # from the revision the registry points at now (a revert, A then B
            # then A again, lands here).
            valid_count = sum(1 for entry in entries if entry.valid)
            if (valid_count, len(entries) - valid_count) != (
                existing.deploy_profile_count,
                existing.invalid_deploy_profile_count,
            ):
                existing.deploy_profile_count = valid_count
                existing.invalid_deploy_profile_count = len(entries) - valid_count
            await _prune_revisions(database_session, object_store, registry_row)
            await database_session.commit()
            return ModelCatalogImportResult(
                model_catalog_id=model_catalog_id,
                model_catalog_revision_id=revision_id,
                up_to_date=True,
                deploy_profile_count=existing.deploy_profile_count,
                invalid_deploy_profile_count=existing.invalid_deploy_profile_count,
            )
        valid_count = sum(1 for entry in entries if entry.valid)
        database_session.add(
            ModelCatalogRevisionRow(
                model_catalog_id=model_catalog_id,
                model_catalog_revision_id=revision_id,
                fetched_at=now,
                deploy_profile_count=valid_count,
                invalid_deploy_profile_count=len(entries) - valid_count,
                imported_by_release=None,
            )
        )
        registry_row.current_model_catalog_revision_id = revision_id
        registry_row.last_fetch_finished_at = finished_at
        registry_row.last_fetch_status = "ok"
        registry_row.last_fetch_reason = None
        _record_offered_revision(registry_row, revision_id, finished_at)
        await _prune_revisions(database_session, object_store, registry_row)
        await database_session.commit()
        return ModelCatalogImportResult(
            model_catalog_id=model_catalog_id,
            model_catalog_revision_id=revision_id,
            up_to_date=False,
            deploy_profile_count=valid_count,
            invalid_deploy_profile_count=len(entries) - valid_count,
        )
    except Exception as exc:
        await _record_failed_fetch(database_session, model_catalog_id, exc)
        raise


#: How long a claimed import stays claimed without a renewal: long enough that a slow
#: database never makes the running instance lose it, short enough that an import whose
#: instance died is taken over soon.
IMPORT_LEASE_SECONDS = 120.0


#: How often the running instance renews its claim.
_IMPORT_LEASE_RENEWAL_SECONDS = IMPORT_LEASE_SECONDS / 4


def model_catalog_import_in_progress(registry_row: ModelCatalogRow, now: datetime) -> bool:
    """Whether an import of this catalog runs now, on any control-plane backend
    instance: its claim on the catalog's row has not expired."""
    expires_at = registry_row.import_lease_expires_at
    if expires_at is None:
        return False
    if expires_at.tzinfo is None:
        # SQLite hands timezone-aware columns back naive; they were written in UTC.
        expires_at = expires_at.replace(tzinfo=UTC)
    return expires_at > now


async def claim_model_catalog_import(model_catalog_id: str) -> bool:
    """Claim the import of one catalog for this instance; False when another instance
    holds a claim that has not expired.

    One conditional UPDATE: of any number of instances asked at once, exactly one wins,
    with no lock held between the check and the write (``conditional_update``).
    """
    now = datetime.now(UTC)
    async with session_factory() as database_session:
        claimed = await conditional_update(
            database_session,
            ModelCatalogRow,
            {
                "import_started_at": now,
                "import_lease_expires_at": now + timedelta(seconds=IMPORT_LEASE_SECONDS),
                "last_fetch_started_at": now,
            },
            ModelCatalogRow.model_catalog_id == model_catalog_id,
            or_(
                ModelCatalogRow.import_lease_expires_at.is_(None),
                ModelCatalogRow.import_lease_expires_at < now,
            ),
        )
        await database_session.commit()
    return claimed


async def _renew_model_catalog_import(model_catalog_id: str, started_at: datetime) -> None:
    """Keep this instance's claim while its import runs; stops when the claim is no
    longer this import's (it was released, or taken over after a stall)."""
    while True:
        await asyncio.sleep(_IMPORT_LEASE_RENEWAL_SECONDS)
        async with session_factory() as database_session:
            renewed = await conditional_update(
                database_session,
                ModelCatalogRow,
                {
                    "import_lease_expires_at": datetime.now(UTC)
                    + timedelta(seconds=IMPORT_LEASE_SECONDS)
                },
                ModelCatalogRow.model_catalog_id == model_catalog_id,
                ModelCatalogRow.import_started_at == started_at,
            )
            await database_session.commit()
        if not renewed:
            return


async def _release_model_catalog_import(model_catalog_id: str, started_at: datetime) -> None:
    """End this import's claim, and only this import's: one taken over after a stall
    belongs to the instance that took it."""
    async with session_factory() as database_session:
        await conditional_update(
            database_session,
            ModelCatalogRow,
            {"import_started_at": None, "import_lease_expires_at": None},
            ModelCatalogRow.model_catalog_id == model_catalog_id,
            ModelCatalogRow.import_started_at == started_at,
        )
        await database_session.commit()


#: The imports this instance runs, held only so the tasks are not garbage-collected
#: while they run; whether an import runs is the catalog row's answer, never this map's.
_import_tasks: set[asyncio.Task[None]] = set()


async def start_model_catalog_fetch(
    model_catalog_id: str,
    object_store: DocumentObjectStore,
    git_commit: str | None = None,
) -> bool:
    """Start the import of one catalog on this instance if no instance runs one;
    whether this call started it. An import already running anywhere is joined: its
    outcome lands on the catalog's row like any other."""
    if not await claim_model_catalog_import(model_catalog_id):
        return False
    async with session_factory() as database_session:
        started_at = await database_session.scalar(
            select(ModelCatalogRow.import_started_at).where(
                ModelCatalogRow.model_catalog_id == model_catalog_id
            )
        )
    if started_at is None:
        # The claim was just written by this instance; a row without it is a broken
        # invariant, never an import to skip quietly.
        raise RuntimeError(
            f"Model catalog {model_catalog_id!r} was claimed for an import but its row "
            "carries no import start; the import cannot be tracked"
        )
    task = asyncio.create_task(
        _run_model_catalog_fetch(model_catalog_id, object_store, git_commit, started_at)
    )
    _import_tasks.add(task)
    task.add_done_callback(_import_tasks.discard)
    return True


async def _run_model_catalog_fetch(
    model_catalog_id: str,
    object_store: DocumentObjectStore,
    git_commit: str | None,
    started_at: datetime,
) -> None:
    renewal = asyncio.create_task(_renew_model_catalog_import(model_catalog_id, started_at))
    try:
        async with session_factory() as database_session:
            await import_model_catalog_content(
                database_session, object_store, model_catalog_id, git_commit
            )
    except Exception as exc:
        # The failed fetch is already recorded on the registry row with the complete
        # reason; this line is for the operator watching this instance's output.
        log_expected_exception(
            "Importing model catalog %s failed (%s): %s",
            model_catalog_id,
            type(exc).__name__,
            exc,
        )
    finally:
        renewal.cancel()
        await asyncio.gather(renewal, return_exceptions=True)
        await _release_model_catalog_import(model_catalog_id, started_at)
    await _announce_model_catalog_inventory()


async def _announce_model_catalog_inventory() -> None:
    """Tell every connected browser the model catalog inventory changed.

    Imported here, not at module scope: the socket server imports this module for the
    inventory builder, and a module-level import would be a cycle.
    """
    from control_plane.socketio_server import announce_model_catalog_inventory

    await announce_model_catalog_inventory()


async def remove_content_of_removed_catalogs(object_store: DocumentObjectStore) -> None:
    """Delete the stored content of every catalog that is no longer registered: the
    objects under ``model-catalogs/<id>/`` whose id has no ``model_catalogs`` row.

    A removal deletes its catalog's content itself; this catches what a removal could
    not finish (object storage unreachable at that moment) and what a migration removed
    from the database, which cannot reach object storage."""
    # The keys come back relative to the prefix: "<id>/revisions/...".
    keys = await object_store.list_keys_with_sizes(f"{MODEL_CATALOGS_OBJECT_STORAGE_PREFIX}/")
    stored_ids = {key.split("/", 1)[0] for key in keys if "/" in key}
    if not stored_ids:
        return
    async with session_factory() as database_session:
        registered = set((await database_session.scalars(select(ModelCatalogRow.model_catalog_id))).all())
    for model_catalog_id in sorted(stored_ids - registered):
        await object_store.delete_prefix(model_catalog_prefix(model_catalog_id))
        logger.info(
            "Removed the stored content of model catalog %s, which is no longer registered.",
            model_catalog_id,
        )


#: How often the control plane tries again to import the catalogs that have an upstream
#: and no imported content yet.
FIRST_IMPORT_RETRY_SECONDS = 300.0


async def _start_missing_first_imports(
    database_session: AsyncSession, object_store: DocumentObjectStore, *, never_tried_too: bool
) -> list[str]:
    """Start the import of every enabled catalog that has an upstream and no imported
    content: its import failed, or ended with the instance that ran it. With
    ``never_tried_too``, also of every other catalog no import was ever started for.
    Returns the ids of the catalogs whose import this call started.

    A catalog that has content is not touched: a newer revision is imported when a person
    asks for it."""
    wanted = [ModelCatalogRow.source_location.is_not(None)]
    if never_tried_too:
        wanted.append(ModelCatalogRow.last_fetch_started_at.is_(None))
    missing = (
        await database_session.scalars(
            select(ModelCatalogRow.model_catalog_id).where(
                ModelCatalogRow.enabled.is_(True),
                ModelCatalogRow.current_model_catalog_revision_id.is_(None),
                or_(*wanted),
            )
        )
    ).all()
    await end_transaction_before_waiting(database_session)
    return [
        model_catalog_id
        for model_catalog_id in missing
        if await start_model_catalog_fetch(model_catalog_id, object_store)
    ]


async def _set_up_catalog_repository(registry_row: ModelCatalogRow) -> None:
    """The catalog's repository in line with its row; a failure is logged with its
    reason, and the import that follows records it on the catalog."""
    try:
        await ensure_catalog_repository(registry_row)
    except GitCatalogError as exc:
        log_expected_exception(
            "The repository of model catalog %s could not be set up: %s; "
            "its import says so, and the control plane tries both again.",
            registry_row.model_catalog_id,
            exc,
        )


async def run_first_import_retries(object_store: DocumentObjectStore) -> None:
    """Try again, every FIRST_IMPORT_RETRY_SECONDS, to import the catalogs whose first
    import failed, for as long as this control-plane backend instance runs: once the
    network or the outbound proxy is corrected, the catalogs arrive without anyone
    starting them. The claim on the catalog's row lets one instance run each import.

    Self-guarding: a round that fails logs its complete reason and the next one runs on
    schedule."""
    while True:
        await asyncio.sleep(FIRST_IMPORT_RETRY_SECONDS)
        try:
            await retry_first_imports(object_store)
        except Exception as exc:  # noqa: BLE001 -- the round's self-guard; the reason is logged whole
            log_expected_exception(
                "Trying the first import of the model catalogs again failed (%s): %s; the "
                "next try runs in %s seconds.",
                type(exc).__name__,
                exc,
                FIRST_IMPORT_RETRY_SECONDS,
            )


async def retry_first_imports(object_store: DocumentObjectStore) -> list[str]:
    """One round of ``run_first_import_retries``; the ids of the catalogs it started."""
    async with session_factory() as database_session:
        without_content = (
            await database_session.scalars(
                select(ModelCatalogRow).where(
                    ModelCatalogRow.enabled.is_(True),
                    ModelCatalogRow.current_model_catalog_revision_id.is_(None),
                    ModelCatalogRow.source_location.is_not(None),
                )
            )
        ).all()
        await end_transaction_before_waiting(database_session)
        now = datetime.now(UTC)
        for registry_row in without_content:
            # A pinned tag or commit is copied when the repository is set up.
            if not model_catalog_import_in_progress(registry_row, now):
                await _set_up_catalog_repository(registry_row)
        return await _start_missing_first_imports(database_session, object_store, never_tried_too=False)


async def prepare_model_catalogs_at_start(object_store: DocumentObjectStore) -> None:
    """At start: the providers' rows, every catalog's repository on the catalog git
    server in line with its row (following its upstream, after an installation or the
    5.2 update made the row), the content of removed catalogs deleted, and the first
    import of every enabled catalog that has no content yet, whether it was never tried
    or failed.

    Self-guarding, on purpose: startup does not depend on it. A step that fails logs
    the complete reason; an import's failure is recorded on its catalog, and
    ``run_first_import_retries`` tries it again."""
    try:
        async with session_factory() as database_session:
            # Every model weight provider's row, with the installation's signing policy
            # settings as its first policy; a row that exists is left as it is.
            from control_plane.model_weight_providers_api import ensure_model_weight_provider_rows

            await ensure_model_weight_provider_rows(database_session)
            every_catalog = (await database_session.scalars(select(ModelCatalogRow))).all()
            await end_transaction_before_waiting(database_session)
            for registry_row in every_catalog:
                await _set_up_catalog_repository(registry_row)
        await remove_content_of_removed_catalogs(object_store)
        async with session_factory() as database_session:
            await _start_missing_first_imports(database_session, object_store, never_tried_too=True)
        # Every enabled catalog's state, built in the background so the first list
        # this instance answers is current.
        from control_plane.model_catalog_built_state import model_catalog_built_states

        async with session_factory() as database_session:
            await model_catalog_built_states.build_enabled(database_session, object_store)
    except Exception as exc:
        log_expected_exception(
            "Preparing the model catalogs at start failed (%s): %s; a catalog that was not "
            "imported is imported with Check for updates under Configuration -> Catalogs.",
            type(exc).__name__,
            exc,
        )


#: A catalog's optional short name: lowercase letters, digits and single hyphens.
MODEL_CATALOG_NAME_PATTERN = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*\Z")


#: The official catalog, added when the control plane is installed.
OFFICIAL_REPOSITORY_URL = "https://github.com/onprem-ai/deployment-catalog"


OFFICIAL_GIT_REF = "main"


#: None: the whole repository is the catalog; its GPU directories sit at the root.
OFFICIAL_GIT_SUBDIRECTORY = None
