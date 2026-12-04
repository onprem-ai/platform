"""What the control plane reads from a model catalog, built once per revision.

A list of deploy profiles, one profile's record and its stored check result are all
derived from one catalog revision's files by one idempotent build. Each control-plane
backend instance builds the state of every enabled catalog once per key and answers
every read from memory (``docs/proposals/model-catalog-built-state.md``):

- the key is the catalog, its current revision, the code version (a digest over the
  control plane's own source and schemas) and the hardware catalog's digest; any
  change of one of them is a new key, and a new build;
- a list never waits: it answers the state the instance holds, with a status saying
  whether it is current, being updated, or failed; when the instance finds its state
  older than PostgreSQL says, it starts the build in the background;
- a read of one profile waits for the build when the instance holds nothing for the
  catalog yet: a few seconds once, never an empty answer;
- one build per key runs at a time on an instance: every caller awaits the same task.

The state is a cache of PostgreSQL's records and the revision's files in object
storage. Losing it costs one build, never a record.
"""

from __future__ import annotations

import asyncio
import hashlib
import logging
import posixpath
import time
from datetime import UTC, datetime
from pathlib import Path
from typing import Any, Literal

from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.deploy_profile_checks.report import CheckReport
from control_plane.document_object_store import (
    DocumentObjectKeyNotFound,
    DocumentObjectStore,
    model_catalog_built_key,
    model_catalog_built_prefix,
    model_catalog_revision_prefix,
)
from control_plane.hardware_catalog import HardwareCatalog, read_hardware_catalog
from control_plane.models import ModelCatalogRow

logger = logging.getLogger("uvicorn.error")

#: How many of a revision's files a build reads from object storage at once.
_CONCURRENT_FILE_READS = 32

#: How long a build that failed for a key waits before a read starts it again: a
#: failure an operator can fix (object storage unreachable) clears without a restart,
#: and a defect is not retried on every page load.
_RETRY_FAILED_BUILD_AFTER_SECONDS = 60.0

#: The files of a profile directory no summary and no check rule reads by content: a
#: build knows them by name and size from the revision's listing and never reads them.
_UNREAD_DIRECTORIES = ("journal/", "licenses/")
_UNREAD_FILE_NAMES = frozenset({"README.md"})

_PACKAGE_DIRECTORY = Path(__file__).resolve().parent


def _code_version_digest() -> str:
    """A digest over every source file and JSON schema of the control plane package.

    A release, or an edit in a development checkout, that changes how summaries,
    figures or checks are computed rebuilds every catalog without a new revision. The
    digest covers the whole package rather than the modules the build runs today: a
    module the build starts to use can never be forgotten, and a rebuild costs seconds.
    """
    digest = hashlib.sha256()
    for path in sorted(_PACKAGE_DIRECTORY.rglob("*")):
        if path.suffix not in {".py", ".json"} or not path.is_file():
            continue
        digest.update(str(path.relative_to(_PACKAGE_DIRECTORY)).encode())
        digest.update(b"\0")
        digest.update(path.read_bytes())
        digest.update(b"\0")
    return digest.hexdigest()[:16]


_code_version: str | None = None


def code_version() -> str:
    """The code version of this instance, computed once. The application computes it
    at start in a worker thread (``prepare_code_version``), since it reads every source
    file; a process that did not (a test, a command) computes it on first use."""
    global _code_version  # noqa: PLW0603 -- computed once per process, then read only
    if _code_version is None:
        _code_version = _code_version_digest()
    return _code_version


async def prepare_code_version() -> str:
    """Compute the code version in a worker thread, so no request reads the package's
    source files on the event loop."""
    global _code_version  # noqa: PLW0603 -- computed once per process, then read only
    if _code_version is None:
        _code_version = await asyncio.to_thread(_code_version_digest)
    return _code_version


class ModelCatalogBuildError(Exception):
    """A catalog build could not read what it builds from; the message is the complete
    reason."""


class ModelCatalogBuildKey(BaseModel):
    """What fully decides one catalog's built state."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    model_catalog_id: str
    model_catalog_revision_id: str
    code_version: str
    hardware_catalog_digest: str


class BuiltDeployProfile(BaseModel):
    """One profile as a build read it: its listing entry and its stored check result
    when it reads, the complete reason when it does not."""

    model_config = ConfigDict(extra="forbid")

    model_catalog_id: str
    model_catalog_revision_id: str
    deploy_profile_path: str
    #: The marker's path relative to the catalog root.
    marker_path: str
    #: The tree digest of every file of the profile's directory, by path relative to
    #: it: what a deploy's snapshot of the profile carries, so the two compare directly.
    deploy_profile_digest: str
    valid: bool
    #: Why the profile does not read; None for a profile that reads.
    error: str | None = None
    #: The entry GET .../deploy-profiles/list answers: the profile's summary, every
    #: figure computed, its logo URL and its check counts. None when it does not read.
    listing_entry: dict[str, Any] | None = None
    #: Everything the checker found when the build ran it. None when it does not read.
    stored_check_result: CheckReport | None = None

    @property
    def summary(self) -> dict[str, Any] | None:
        """The profile's summary, as the list answers it."""
        return self.listing_entry


class BuiltModelCatalog(BaseModel):
    """One catalog's built state."""

    model_config = ConfigDict(extra="forbid")

    key: ModelCatalogBuildKey
    built_at: datetime
    deploy_profiles: list[BuiltDeployProfile]

    def deploy_profile(self, deploy_profile_path: str) -> BuiltDeployProfile | None:
        return next(
            (
                profile
                for profile in self.deploy_profiles
                if profile.deploy_profile_path == deploy_profile_path
            ),
            None,
        )

    def by_path(self) -> dict[str, BuiltDeployProfile]:
        return {profile.deploy_profile_path: profile for profile in self.deploy_profiles}


class ModelCatalogBuildProgress(BaseModel):
    """How far a running build got."""

    model_config = ConfigDict(extra="forbid", strict=True)

    profiles_built: int
    profiles_total: int


class ModelCatalogBuildFailure(BaseModel):
    """Why the last build of a catalog failed, for the operator."""

    model_config = ConfigDict(extra="forbid", strict=True)

    message: str
    # None only when writing the error report failed too; the message says so.
    error_report_id: str | None


ModelCatalogStatus = Literal["current", "updating", "failed"]


class ModelCatalogBuildStatus(BaseModel):
    """Whether the deploy profiles a list answers for one catalog are current."""

    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    #: ``current``: the rows are built from the catalog's current revision with this
    #: release and the current hardware catalog. ``updating``: a newer state is being
    #: built; the rows are the previous state's, or none yet. ``failed``: the last
    #: build failed; the rows are the last good state's, or none.
    status: ModelCatalogStatus
    #: The revision the rows come from; None when the instance holds no rows yet.
    rows_from_revision_id: str | None
    #: The revision being built; None unless ``updating``.
    updating_to_revision_id: str | None
    updating_since: datetime | None
    updating_progress: ModelCatalogBuildProgress | None
    failure: ModelCatalogBuildFailure | None


class _Progress:
    """A running build's counters, written by its worker thread and read by lists."""

    def __init__(self) -> None:
        self.profiles_built = 0
        self.profiles_total = 0


class _RunningBuild:
    def __init__(self, task: asyncio.Task[BuiltModelCatalog | None], progress: _Progress) -> None:
        self.task = task
        self.progress = progress
        self.started_at = datetime.now(UTC)


class _FailedBuild:
    def __init__(self, key: ModelCatalogBuildKey, failure: ModelCatalogBuildFailure) -> None:
        self.key = key
        self.failure = failure
        self.failed_at_monotonic = time.monotonic()


def _read_by_content(path: str, profile_directories: set[str]) -> str | None:
    """The profile directory of a file a build reads by content, or None for a file it
    knows by name only (outside every profile, or documentation no rule reads)."""
    directory = posixpath.dirname(path)
    while directory:
        if directory in profile_directories:
            relative = path[len(directory) + 1 :]
            if relative in _UNREAD_FILE_NAMES or relative.startswith(_UNREAD_DIRECTORIES):
                return None
            return directory
        directory = posixpath.dirname(directory)
    return None


async def _read_revision_files(
    object_store: DocumentObjectStore, prefix: str, paths: list[str]
) -> dict[str, bytes]:
    """The files, by path: one read per file, ``_CONCURRENT_FILE_READS`` at once. The
    first failure cancels the other reads; it is raised as a ``ModelCatalogBuildError``
    naming the file and the complete reason, and how many other reads failed."""
    limit = asyncio.Semaphore(_CONCURRENT_FILE_READS)

    async def read(path: str) -> bytes:
        async with limit:
            try:
                return await object_store.read_object(prefix + path)
            except Exception as error:
                raise ModelCatalogBuildError(
                    f"reading {path} from object storage failed ({type(error).__name__}): {error}"
                ) from error

    try:
        async with asyncio.TaskGroup() as group:
            reads = {path: group.create_task(read(path)) for path in paths}
    except ExceptionGroup as failed:
        # TaskGroup, not gather: the first failed read cancels the rest (fail-fast).
        # Its group says only how many failed; the first one carries the reason.
        first = failed.exceptions[0]
        others = len(failed.exceptions) - 1
        raise ModelCatalogBuildError(
            f"{first}" + (f"; {others} other reads failed as well" if others else "")
        ) from first
    return {path: task.result() for path, task in reads.items()}


class _BuiltProfiles(BaseModel):
    model_config = ConfigDict(arbitrary_types_allowed=True)

    profiles: list[BuiltDeployProfile]
    rule_failures: dict[str, list[tuple[str, Exception]]]


def _summarize_and_check(
    key: ModelCatalogBuildKey,
    files: dict[str, bytes],
    file_sizes: dict[str, int],
    checksums: dict[str, str],
    git_subdirectory: str | None,
    hardware_catalog: HardwareCatalog,
    progress: _Progress,
) -> _BuiltProfiles:
    """Parse, summarize and check every profile of a revision: bounded CPU work over
    files in memory, run in a worker thread."""
    from control_plane.catalog_import import _parse_catalog_files
    from control_plane.deploy_profile_checks.catalog import files_of_profile
    from control_plane.deploy_profile_checks.registry import run_rules
    from control_plane.tree_digest import tree_digest_of_checksums

    def digest_of(marker_path: str) -> str:
        directory = posixpath.dirname(marker_path)
        prefix = f"{directory}/" if directory else ""
        return tree_digest_of_checksums(
            {path[len(prefix) :]: sha for path, sha in checksums.items() if path.startswith(prefix)}
        )

    entries = _parse_catalog_files(files, git_subdirectory, file_sizes)
    progress.profiles_total = len(entries)
    profiles: list[BuiltDeployProfile] = []
    rule_failures: dict[str, list[tuple[str, Exception]]] = {}
    for entry in entries:
        if not entry.valid or entry.summary is None:
            profiles.append(
                BuiltDeployProfile(
                    model_catalog_id=key.model_catalog_id,
                    model_catalog_revision_id=key.model_catalog_revision_id,
                    deploy_profile_path=entry.deploy_profile_path,
                    marker_path=entry.marker_path,
                    deploy_profile_digest=digest_of(entry.marker_path),
                    valid=False,
                    error=entry.error or "the profile does not read, and no reason was given",
                )
            )
            progress.profiles_built += 1
            continue
        directory = posixpath.dirname(entry.marker_path)
        profile_files = files_of_profile(files, directory)
        other_file_names = frozenset(
            path[len(directory) + 1 :]
            for path in file_sizes
            if path.startswith(directory + "/") and path[len(directory) + 1 :] not in profile_files
        )
        report, failures = run_rules(
            profile_files,
            deploy_profile_path=entry.deploy_profile_path,
            hardware_catalog=hardware_catalog,
            catalog_directory=directory,
            other_file_names=other_file_names,
        )
        report = report.model_copy(update={"model_catalog_revision_id": key.model_catalog_revision_id})
        if failures:
            rule_failures[entry.deploy_profile_path] = failures
        profiles.append(
            BuiltDeployProfile(
                model_catalog_id=key.model_catalog_id,
                model_catalog_revision_id=key.model_catalog_revision_id,
                deploy_profile_path=entry.deploy_profile_path,
                marker_path=entry.marker_path,
                deploy_profile_digest=digest_of(entry.marker_path),
                valid=True,
                listing_entry=listing_entry(key, entry.deploy_profile_path, entry.summary, report),
                stored_check_result=report,
            )
        )
        progress.profiles_built += 1
    return _BuiltProfiles(profiles=profiles, rule_failures=rule_failures)


def listing_entry(
    key: ModelCatalogBuildKey,
    deploy_profile_path: str,
    summary: dict[str, Any],
    report: CheckReport,
) -> dict[str, Any]:
    """The entry the list answers for one profile: its summary with the catalog it
    belongs to, every benchmark kind's figures computed by the one function each page's
    figures come from, its logo's URL at this revision, and its check counts."""
    from control_plane.catalog import summary_display_field
    from control_plane.deploy_profile_benchmarks import (
        listed_agentic_benchmark_figures,
        listed_benchmark_rates,
        listed_decision_benchmark_figures,
        listed_embedding_benchmark_figures,
        listed_ocr_benchmark_figures,
    )
    from control_plane.deploy_profile_logos import deploy_profile_logo_url

    entry = dict(summary)
    entry["model_catalog_id"] = key.model_catalog_id
    entry["deploy_profile_path"] = deploy_profile_path
    entry["benchmarks"] = entry.get("benchmarks") or []
    entry.update(listed_benchmark_rates(entry["benchmarks"], entry.get("shown_benchmark_path")))
    entry.update(
        listed_embedding_benchmark_figures(
            entry.get("embedding_benchmarks") or [], entry.get("shown_embedding_benchmark_path")
        )
    )
    entry.setdefault("shown_embedding_benchmark_path", None)
    entry.update(listed_ocr_benchmark_figures(entry.get("ocr_benchmarks") or [], entry.get("shown_ocr_benchmark_path")))
    entry.setdefault("shown_ocr_benchmark_path", None)
    entry.update(
        listed_decision_benchmark_figures(
            entry.get("decision_benchmarks") or [], entry.get("shown_decision_benchmark_path")
        )
    )
    entry.setdefault("shown_decision_benchmark_path", None)
    entry.update(listed_agentic_benchmark_figures(entry.get("agentic_benchmarks") or [], entry.get("tested_on") or []))
    entry["display"] = {
        **entry.get("display", {}),
        "logo_url": deploy_profile_logo_url(
            key.model_catalog_id,
            deploy_profile_path,
            key.model_catalog_revision_id,
            summary_display_field(summary, "logo"),
        ),
    }
    entry["check_errors"] = len(report.errors)
    entry["check_warnings"] = len(report.warnings)
    return entry


async def build_model_catalog(
    key: ModelCatalogBuildKey,
    git_subdirectory: str | None,
    object_store: DocumentObjectStore,
    hardware_catalog: HardwareCatalog,
    progress: _Progress | None = None,
) -> BuiltModelCatalog:
    """Build one catalog's state for ``key``: list the revision's files, read the ones
    a summary or a rule reads by content, then parse, summarize and check every profile
    in a worker thread. Raises the complete reason when the files cannot be read."""
    from control_plane.catalog_import import PROFILE_MARKER_FILENAMES, read_revision_checksums
    from control_plane.deploy_profile_checks.registry import report_rule_failures

    progress = progress if progress is not None else _Progress()
    prefix = model_catalog_revision_prefix(key.model_catalog_id, key.model_catalog_revision_id)
    file_sizes = await object_store.list_keys_with_sizes(prefix)
    profile_directories = {
        posixpath.dirname(path)
        for path in file_sizes
        if posixpath.basename(path) in PROFILE_MARKER_FILENAMES
    }
    read_paths = sorted(
        path for path in file_sizes if _read_by_content(path, profile_directories) is not None
    )
    # A marker at the catalog root has no profile directory; the parse reports it.
    read_paths += sorted(
        path for path in file_sizes if "/" not in path and path in PROFILE_MARKER_FILENAMES
    )
    files = await _read_revision_files(object_store, prefix, read_paths)
    checksums = await read_revision_checksums(object_store, key.model_catalog_id, key.model_catalog_revision_id)
    built = await asyncio.to_thread(
        _summarize_and_check, key, files, file_sizes, checksums, git_subdirectory, hardware_catalog, progress
    )
    profiles = built.profiles
    if built.rule_failures:
        reported: list[BuiltDeployProfile] = []
        for profile in profiles:
            failures = built.rule_failures.get(profile.deploy_profile_path)
            if not failures or profile.stored_check_result is None:
                reported.append(profile)
                continue
            report = await report_rule_failures(
                profile.stored_check_result, failures, profile.deploy_profile_path
            )
            reported.append(profile.model_copy(update={"stored_check_result": report}))
        profiles = reported
    return BuiltModelCatalog(key=key, built_at=datetime.now(UTC), deploy_profiles=profiles)


class ModelCatalogBuiltStates:
    """The built state of every catalog this instance has built, and the builds it runs.

    One instance per process (``model_catalog_built_states``). Every method runs on the
    event loop; a build's CPU work runs in a worker thread."""

    def __init__(self) -> None:
        self._held: dict[str, BuiltModelCatalog] = {}
        self._running: dict[ModelCatalogBuildKey, _RunningBuild] = {}
        self._failed: dict[str, _FailedBuild] = {}
        # The newest key each catalog's state was asked for on this instance. A build
        # finishing for another key (an older revision, code version or hardware
        # catalog, started before the newer one was asked for) never replaces the held
        # state, whatever order the builds finish in; a catalog forgotten while its
        # build runs has no entry, so the build is neither held nor stored.
        self._wanted: dict[str, ModelCatalogBuildKey] = {}
        self._object_store: DocumentObjectStore | None = None

    def use_object_store(self, object_store: DocumentObjectStore) -> None:
        """The object storage builds read from when a reader passes none (the
        application's one store; set at start, and by every build started with one)."""
        self._object_store = object_store

    def _store_for(self, object_store: DocumentObjectStore | None) -> DocumentObjectStore:
        if object_store is not None:
            self._object_store = object_store
            return object_store
        if self._object_store is None:
            raise ModelCatalogBuildError(
                "no object storage is set for building model catalogs; this is a defect"
            )
        return self._object_store

    def clear(self) -> None:
        """Forget every built state (tests). Running builds finish unobserved."""
        self._held.clear()
        self._running.clear()
        self._failed.clear()
        self._wanted.clear()
        self._object_store = None

    def forget(self, model_catalog_id: str) -> None:
        """Drop one removed catalog's held state and failure. A build still running for
        it finishes unobserved: it is neither held nor stored, so it writes nothing
        under the removed catalog's prefix."""
        self._held.pop(model_catalog_id, None)
        self._failed.pop(model_catalog_id, None)
        self._wanted.pop(model_catalog_id, None)

    def _want(self, keys: dict[str, ModelCatalogBuildKey]) -> None:
        self._wanted.update(keys)

    def held(self, model_catalog_id: str) -> BuiltModelCatalog | None:
        return self._held.get(model_catalog_id)

    def _start(
        self,
        key: ModelCatalogBuildKey,
        git_subdirectory: str | None,
        object_store: DocumentObjectStore,
        hardware_catalog: HardwareCatalog,
    ) -> _RunningBuild:
        running = self._running.get(key)
        if running is not None:
            return running
        progress = _Progress()
        task = asyncio.create_task(
            self._run(key, git_subdirectory, object_store, hardware_catalog, progress),
            name=f"model-catalog-build-{key.model_catalog_id}",
        )
        running = _RunningBuild(task, progress)
        self._running[key] = running
        return running

    async def _run(
        self,
        key: ModelCatalogBuildKey,
        git_subdirectory: str | None,
        object_store: DocumentObjectStore,
        hardware_catalog: HardwareCatalog,
        progress: _Progress,
    ) -> BuiltModelCatalog | None:
        """One build; None when it failed, after reporting it and keeping the failure
        on the catalog's status (the task is awaited by any number of readers, or by
        none, so it never raises)."""
        started = time.monotonic()
        try:
            built = await _load_stored(key, object_store)
            if built is None:
                built = await build_model_catalog(
                    key, git_subdirectory, object_store, hardware_catalog, progress
                )
                # A catalog removed while it was built gets no file under its prefix.
                if key.model_catalog_id in self._wanted:
                    await _store(built, object_store)
        except Exception as error:  # noqa: BLE001 -- reported with its complete reason and kept on the catalog's status
            failure = await _reported_build_failure(key, error)
            self._failed[key.model_catalog_id] = _FailedBuild(key, failure)
            return None
        finally:
            self._running.pop(key, None)
        wanted = self._wanted.get(key.model_catalog_id)
        held = self._held.get(key.model_catalog_id)
        # Held only when it is the state asked for last (a build of an older key that
        # finishes after a newer one never replaces it), or when nothing is held yet
        # for a catalog that was not removed meanwhile.
        if wanted == key or (held is None and wanted is not None):
            self._held[key.model_catalog_id] = built
        failed = self._failed.get(key.model_catalog_id)
        if failed is not None and failed.key == key:
            del self._failed[key.model_catalog_id]
        logger.info(
            "Built model catalog %s at revision %s: %d deploy profiles in %.2f s (built at %s).",
            key.model_catalog_id,
            key.model_catalog_revision_id,
            len(built.deploy_profiles),
            time.monotonic() - started,
            built.built_at.isoformat(),
        )
        await _announce_built(key)
        return built

    def status(
        self, registry_row: ModelCatalogRow, key: ModelCatalogBuildKey | None
    ) -> ModelCatalogBuildStatus:
        """The status of one catalog's rows on this instance, for ``key`` (None for a
        catalog with no current revision yet)."""
        held = self._held.get(registry_row.model_catalog_id)
        rows_from = held.key.model_catalog_revision_id if held is not None else None
        running = self._running.get(key) if key is not None else None
        failed = self._failed.get(registry_row.model_catalog_id)
        if key is not None and held is not None and held.key == key:
            status: ModelCatalogStatus = "current"
        elif running is not None or key is None:
            status = "updating"
        elif failed is not None and failed.key == key:
            status = "failed"
        else:
            status = "updating"
        return ModelCatalogBuildStatus(
            model_catalog_id=registry_row.model_catalog_id,
            status=status,
            rows_from_revision_id=rows_from,
            updating_to_revision_id=key.model_catalog_revision_id if status == "updating" and key else None,
            updating_since=running.started_at if running is not None and status == "updating" else None,
            updating_progress=(
                ModelCatalogBuildProgress(
                    profiles_built=running.progress.profiles_built,
                    profiles_total=running.progress.profiles_total,
                )
                if running is not None and status == "updating"
                else None
            ),
            failure=failed.failure if status == "failed" and failed is not None else None,
        )

    async def current_or_held(
        self,
        database_session: AsyncSession,
        registry_rows: list[ModelCatalogRow],
        object_store: DocumentObjectStore,
    ) -> list[tuple[BuiltModelCatalog | None, ModelCatalogBuildStatus]]:
        """For each catalog: the state this instance holds now and its status, without
        waiting. A catalog whose held state is older than its key gets its build started
        in the background."""
        hardware_catalog, keys = await _keys(database_session, registry_rows)
        self._want(keys)
        answers: list[tuple[BuiltModelCatalog | None, ModelCatalogBuildStatus]] = []
        for registry_row in registry_rows:
            key = keys.get(registry_row.model_catalog_id)
            held = self._held.get(registry_row.model_catalog_id)
            if key is not None and (held is None or held.key != key):
                self._maybe_start(key, registry_row, object_store, hardware_catalog)
            answers.append((held, self.status(registry_row, key)))
        return answers

    def _maybe_start(
        self,
        key: ModelCatalogBuildKey,
        registry_row: ModelCatalogRow,
        object_store: DocumentObjectStore | None,
        hardware_catalog: HardwareCatalog,
    ) -> _RunningBuild | None:
        store = self._store_for(object_store)
        failed = self._failed.get(key.model_catalog_id)
        if (
            failed is not None
            and failed.key == key
            and time.monotonic() - failed.failed_at_monotonic < _RETRY_FAILED_BUILD_AFTER_SECONDS
            and key not in self._running
        ):
            return None
        return self._start(key, registry_row.git_subdirectory, store, hardware_catalog)

    async def built(
        self,
        database_session: AsyncSession,
        registry_row: ModelCatalogRow,
        object_store: DocumentObjectStore | None = None,
        *,
        wait_for_current: bool = True,
    ) -> BuiltModelCatalog | None:
        """The catalog's state for one profile's read: the held state when it is
        current; otherwise the running build's, awaited, falling back to the held
        state when the build fails. With ``wait_for_current=False`` a held state of an
        earlier key answers at once while the current one builds in the background
        (a periodic reader; it waits only when nothing is held). None for a catalog
        with no revision yet, or with no state and a failed build. Never raises for a
        failed build: its status carries the reason."""
        hardware_catalog, keys = await _keys(database_session, [registry_row])
        self._want(keys)
        key = keys.get(registry_row.model_catalog_id)
        held = self._held.get(registry_row.model_catalog_id)
        if key is None or (held is not None and held.key == key):
            return held
        running = self._maybe_start(key, registry_row, object_store, hardware_catalog)
        if running is None or (held is not None and not wait_for_current):
            return held
        built = await asyncio.shield(running.task)
        if built is not None and built.key == self._wanted.get(registry_row.model_catalog_id):
            return built
        return self._held.get(registry_row.model_catalog_id)

    async def built_or_refusal(
        self,
        database_session: AsyncSession,
        registry_row: ModelCatalogRow,
        object_store: DocumentObjectStore | None = None,
        *,
        wait_for_current: bool = True,
        require_current_revision: bool = False,
    ) -> BuiltModelCatalog | None:
        """``built``, for a read that needs the catalog's profiles: None only for a
        catalog with no revision yet. A catalog whose build failed with no earlier state
        to answer from raises ``ModelCatalogBuildError`` with the failure's operator
        message and its error report. With ``require_current_revision`` (a deploy), an
        earlier revision's state never answers: a failed build of the current revision
        raises its failure even when an earlier state is held."""
        built = await self.built(
            database_session, registry_row, object_store, wait_for_current=wait_for_current
        )
        failed = self._failed.get(registry_row.model_catalog_id)
        if (
            require_current_revision
            and built is not None
            and built.key.model_catalog_revision_id != registry_row.current_model_catalog_revision_id
        ):
            if failed is not None:
                raise ModelCatalogBuildError(failed.failure.message)
            raise ModelCatalogBuildError(
                f"model catalog {registry_row.model_catalog_id} answered revision "
                f"{built.key.model_catalog_revision_id} while its current revision is "
                f"{registry_row.current_model_catalog_revision_id}, with no build failure; "
                "this is a defect"
            )
        if built is not None or registry_row.current_model_catalog_revision_id is None:
            return built
        if failed is not None:
            raise ModelCatalogBuildError(failed.failure.message)
        raise ModelCatalogBuildError(
            f"model catalog {registry_row.model_catalog_id} has no built state and no build "
            "failure; this is a defect"
        )

    async def deploy_profile(
        self,
        database_session: AsyncSession,
        model_catalog_id: str,
        deploy_profile_path: str,
        object_store: DocumentObjectStore | None = None,
        *,
        require_current_revision: bool = False,
    ) -> BuiltDeployProfile | None:
        """One profile of a catalog's current state, built first when this instance
        holds none; None when the catalog is not registered or does not hold the
        profile. Raises ``ModelCatalogBuildError`` as ``built_or_refusal``."""
        profile, _built = await self.deploy_profile_and_state(
            database_session,
            model_catalog_id,
            deploy_profile_path,
            object_store,
            require_current_revision=require_current_revision,
        )
        return profile

    async def deploy_profile_and_state(
        self,
        database_session: AsyncSession,
        model_catalog_id: str,
        deploy_profile_path: str,
        object_store: DocumentObjectStore | None = None,
        *,
        require_current_revision: bool = False,
    ) -> tuple[BuiltDeployProfile | None, BuiltModelCatalog | None]:
        """``deploy_profile``, with the catalog state the profile was taken from (its
        ``built_at`` is when the profile's stored check result was made)."""
        registry_row = await database_session.get(ModelCatalogRow, model_catalog_id)
        if registry_row is None:
            return None, None
        built = await self.built_or_refusal(
            database_session,
            registry_row,
            object_store,
            require_current_revision=require_current_revision,
        )
        if built is None:
            return None, None
        return built.deploy_profile(deploy_profile_path), built

    async def deploy_profiles_of(
        self,
        database_session: AsyncSession,
        model_catalog_ids: set[str],
        object_store: DocumentObjectStore | None = None,
        *,
        skip_failed: bool = False,
        wait_for_current: bool = True,
    ) -> dict[tuple[str, str], BuiltDeployProfile]:
        """Every profile of the catalogs' current states, by (catalog, path), each
        catalog built first when this instance holds none. A catalog that is not
        registered contributes nothing; one whose build failed with no earlier state
        raises ``ModelCatalogBuildError``, or with ``skip_failed`` contributes nothing (a
        periodic snapshot that must not fail for it: the failure has its error report,
        and the list's status for the catalog says it failed). With
        ``wait_for_current=False`` a held state answers at once while the current one
        builds (see ``built``)."""
        if not model_catalog_ids:
            return {}
        registry_rows = (
            await database_session.scalars(
                select(ModelCatalogRow).where(ModelCatalogRow.model_catalog_id.in_(sorted(model_catalog_ids)))
            )
        ).all()
        profiles: dict[tuple[str, str], BuiltDeployProfile] = {}
        for registry_row in registry_rows:
            try:
                built = await self.built_or_refusal(
                    database_session, registry_row, object_store, wait_for_current=wait_for_current
                )
            except ModelCatalogBuildError:
                if skip_failed:
                    continue
                raise
            if built is None:
                continue
            for profile in built.deploy_profiles:
                profiles[(profile.model_catalog_id, profile.deploy_profile_path)] = profile
        return profiles

    async def build_now(
        self, database_session: AsyncSession, model_catalog_id: str, object_store: DocumentObjectStore
    ) -> None:
        """Build one catalog's current state and wait for it (after an import on this
        instance, so its answer means the import is listed here). A failed build is
        reported and kept on the status; it never fails the caller."""
        registry_row = await database_session.get(ModelCatalogRow, model_catalog_id)
        if registry_row is None or not registry_row.enabled:
            return
        await self.built(database_session, registry_row, object_store)

    async def build_enabled(self, database_session: AsyncSession, object_store: DocumentObjectStore) -> None:
        """Start the build of every enabled catalog whose state this instance does not
        hold (at start), without waiting."""
        registry_rows = list(
            (await database_session.scalars(select(ModelCatalogRow).where(ModelCatalogRow.enabled))).all()
        )
        await self.current_or_held(database_session, registry_rows, object_store)


async def _load_stored(key: ModelCatalogBuildKey, object_store: DocumentObjectStore) -> BuiltModelCatalog | None:
    """The state another instance, or this one before a restart, built for ``key`` and
    stored; None when there is none. A stored file that does not load (written by a
    defect, or cut short) is not used: the caller builds and writes it again, and the
    reason is logged."""
    stored_key = model_catalog_built_key(
        key.model_catalog_id, key.model_catalog_revision_id, key.code_version, key.hardware_catalog_digest
    )
    try:
        data = await object_store.read_object(stored_key)
    except DocumentObjectKeyNotFound:
        return None
    try:
        built = await asyncio.to_thread(BuiltModelCatalog.model_validate_json, data)
    except ValueError as error:
        logger.warning(
            "The stored state of model catalog %s at %s does not load (%s): %s; building it again",
            key.model_catalog_id,
            stored_key,
            type(error).__name__,
            str(error)[:2000],
        )
        return None
    if built.key != key:
        logger.warning(
            "The stored state %s names another key (%s); building it again", stored_key, built.key
        )
        return None
    return built


async def _store(built: BuiltModelCatalog, object_store: DocumentObjectStore) -> None:
    """Write the state to its file, then delete the revision's other states (an older
    code version or hardware catalog), so a revision keeps one. A write that fails is
    logged with its reason: this instance answers from memory, and the next instance
    that starts builds again."""
    key = built.key
    stored_key = model_catalog_built_key(
        key.model_catalog_id, key.model_catalog_revision_id, key.code_version, key.hardware_catalog_digest
    )
    prefix = model_catalog_built_prefix(key.model_catalog_id, key.model_catalog_revision_id)
    try:
        data = await asyncio.to_thread(built.model_dump_json)
        await object_store.write_object(stored_key, data.encode())
        for name in await object_store.list_keys_with_sizes(prefix):
            if prefix + name != stored_key:
                await object_store.delete_prefix(prefix + name)
    except Exception as error:  # noqa: BLE001 -- logged with its complete reason; the build in memory stands
        logger.warning(
            "Could not store the built state of model catalog %s at %s (%s): %s",
            key.model_catalog_id,
            stored_key,
            type(error).__name__,
            error,
        )


async def _announce_built(key: ModelCatalogBuildKey) -> None:
    """Tell the pages the catalog's rows changed: the model catalog channel's live
    event, on which they read the list again. A notice that cannot be sent never fails
    the build; it is logged with its reason, and the pages that poll an ``updating``
    status still see the new rows."""
    from control_plane.catalog_import import _announce_model_catalog_inventory

    try:
        await _announce_model_catalog_inventory()
    except Exception as error:  # noqa: BLE001 -- logged with its complete reason; the build stands
        logger.warning(
            "Could not tell the pages that model catalog %s was built (%s): %s",
            key.model_catalog_id,
            type(error).__name__,
            error,
        )


async def _keys(
    database_session: AsyncSession, registry_rows: list[ModelCatalogRow]
) -> tuple[HardwareCatalog, dict[str, ModelCatalogBuildKey]]:
    from control_plane.deploy_profile_checks.listing import hardware_catalog_digest

    hardware_catalog = await read_hardware_catalog(database_session)
    hardware_digest = hardware_catalog_digest(hardware_catalog)
    keys = {
        row.model_catalog_id: ModelCatalogBuildKey(
            model_catalog_id=row.model_catalog_id,
            model_catalog_revision_id=row.current_model_catalog_revision_id,
            code_version=code_version(),
            hardware_catalog_digest=hardware_digest,
        )
        for row in registry_rows
        if row.current_model_catalog_revision_id is not None
    }
    return hardware_catalog, keys


async def _reported_build_failure(key: ModelCatalogBuildKey, error: Exception) -> ModelCatalogBuildFailure:
    """The failure of a build, with its error report; when writing the report fails
    too, the failure still stands on the catalog's status with both reasons (the build
    task never raises, and the retry window still applies)."""
    try:
        return await _report_build_failure(key, error)
    except Exception as report_error:  # noqa: BLE001 -- kept with its complete reason beside the build's
        logger.exception(
            "Writing the error report of model catalog %s's failed build failed", key.model_catalog_id
        )
        message = (
            "The control plane could not prepare this catalog's model list.\n"
            f"Cause: {type(error).__name__}: {error}; writing its error report failed too "
            f"({type(report_error).__name__}: {report_error})\n"
            "Fix:\n"
            "1. Wait one minute; the control plane tries again on the next page load.\n"
            "2. If it fails again, send the control plane's log to support."
        )
        return ModelCatalogBuildFailure(message=message[:1000], error_report_id=None)


async def _report_build_failure(key: ModelCatalogBuildKey, error: Exception) -> ModelCatalogBuildFailure:
    """One error report for a failed build (coalesced by cause), and the operator's
    message naming it."""
    from control_plane.error_detail import ErrorDetailView
    from control_plane.error_reports.domain import UNEXPECTED_EXCEPTION_CODE
    from control_plane.error_reports.seed import record_error_report

    detail = f"{type(error).__name__}: {error}"
    logger.error(
        "Building model catalog %s at revision %s failed (%s)",
        key.model_catalog_id,
        key.model_catalog_revision_id,
        detail,
    )
    error_report_id = await record_error_report(
        domain="model-catalog",
        operation="build model catalog",
        error=ErrorDetailView(
            code=UNEXPECTED_EXCEPTION_CODE,
            message=(
                f"Building model catalog {key.model_catalog_id} at revision "
                f"{key.model_catalog_revision_id} failed ({detail})"
            ),
            retryable=True,
            context={},
        ),
        exception=error,
        involved_object_ids={
            "model_catalog_id": key.model_catalog_id,
            "model_catalog_revision_id": key.model_catalog_revision_id,
        },
        request_capture=None,
        authenticated_user_id=None,
        client_ip=None,
    )
    message = (
        "The control plane could not prepare this catalog's model list.\n"
        f"Cause: {detail}\n"
        "Fix:\n"
        "1. Wait one minute; the control plane tries again on the next page load.\n"
        "2. If it fails again, send the error report to support.\n"
        f"Report: {error_report_id}"
    )
    return ModelCatalogBuildFailure(message=message[:1000], error_report_id=error_report_id)


model_catalog_built_states = ModelCatalogBuiltStates()


__all__ = [
    "BuiltDeployProfile",
    "ModelCatalogBuildError",
    "BuiltModelCatalog",
    "ModelCatalogBuildFailure",
    "ModelCatalogBuildKey",
    "ModelCatalogBuildProgress",
    "ModelCatalogBuildStatus",
    "ModelCatalogBuiltStates",
    "build_model_catalog",
    "code_version",
    "listing_entry",
    "model_catalog_built_states",
]
