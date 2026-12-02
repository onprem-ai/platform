"""Where one error report package is written before it is stored (docs/architecture/error-reports.md, "Storage on the control plane").

Stage 1 writes the seed files into a scratch directory under the operating system's
temporary directory; stage 2 writes its own files beside them, stores every one of them
in object storage, and deletes the directory. Losing scratch costs a retry and never a
package: the row is in PostgreSQL and the bytes that were stored are in the object store.

The directory is named after the error report rather than recorded on the row, because
the collector runs in its own process and has to find it without being told: one
function, two processes, one answer.
"""

import asyncio
import logging
import os
import shutil
import tempfile
import time
from pathlib import Path
from control_plane.log_expectations import log_expected_exception

logger = logging.getLogger("uvicorn.error")

SCRATCH_DIRECTORY_PREFIX = "onprem-ai-error-report-"
_PROBE_FILE_PREFIX = ".onprem-ai-scratch-probe-"
#: A package holds a stack trace with every local in it, and the temporary directory is
#: shared with whoever else has an account on this host. Nobody but this service account
#: reads one.
SCRATCH_DIRECTORY_MODE = 0o700
SCRATCH_FILE_MODE = 0o600


def scratch_root() -> Path:
    """The temporary directory this process writes scratch into.

    ``tempfile.gettempdir()`` and nothing of ours: ``TMPDIR`` is what an operator or an
    orchestrator sets and what a container image already honours, so there is no second
    setting to disagree with the first. A test points a parent and its collector child at
    one directory by setting ``tempfile.tempdir`` here and ``TMPDIR`` in the child's
    environment; ``gettempdir()`` caches its answer, which is why the in-process knob is
    the module attribute rather than the variable.
    """
    return Path(tempfile.gettempdir())


def scratch_directory_for(error_report_id: str) -> Path:
    """The scratch directory of one error report. Bounded string work; synchronous."""
    return scratch_root() / f"{SCRATCH_DIRECTORY_PREFIX}{error_report_id}"


def _create(directory: Path) -> Path:
    """Runs off the event loop: the temporary directory may be a real disk.

    The ``chmod`` is not the same statement as ``mkdir``'s mode: ``mkdir`` applies its
    mode only when it creates the directory, and it is ignored on the call that finds one
    already there -- which is exactly the call the collector makes. Doing both means the
    fence is the same whichever of the two processes gets there first.
    """
    directory.mkdir(parents=True, exist_ok=True, mode=SCRATCH_DIRECTORY_MODE)
    os.chmod(directory, SCRATCH_DIRECTORY_MODE)
    return directory


def write_scratch_file(path: Path, text: str) -> int:
    """Write one package file into scratch and return its size; runs off the event loop.

    One function for every package file either stage writes, so the mode is applied in one
    place rather than remembered in five.
    """
    path.write_text(text, encoding="utf-8")
    os.chmod(path, SCRATCH_FILE_MODE)
    return path.stat().st_size


async def create_scratch_directory(error_report_id: str) -> Path:
    """The scratch directory of one error report, created. Raises with the whole reason."""
    directory = scratch_directory_for(error_report_id)
    try:
        return await asyncio.to_thread(_create, directory)
    except OSError as exc:
        raise RuntimeError(
            f"The scratch directory {directory} for error report {error_report_id} could "
            f"not be created ({type(exc).__name__}): {exc}"
        ) from exc


async def remove_scratch_directory(error_report_id: str) -> None:
    """Delete one report's scratch, whatever became of its package.

    It never raises, and that is not a swallowed failure: this runs after the row has
    already been written, so there is no outcome left for a failure here to change. What
    it costs is disk until the temporary directory's own cleanup takes the leftovers, and
    the complete reason is logged so an engineer can see a disk filling up.
    """
    directory = scratch_directory_for(error_report_id)
    try:
        await asyncio.to_thread(shutil.rmtree, directory, ignore_errors=False)
    except FileNotFoundError:
        return
    except OSError as exc:
        log_expected_exception(
            "The scratch directory %s of error report %s could not be deleted (%s): %s; "
            "it occupies the temporary directory until that directory's own cleanup "
            "removes it",
            directory,
            error_report_id,
            type(exc).__name__,
            exc,
        )


async def ensure_scratch_writable() -> Path:
    """Prove at startup that this process can write scratch (error-reports.md, "Storage on the control plane").

    The temporary directory is the only disk this plane writes: a control plane that
    cannot write scratch cannot collect a single error report, and finding that out at the
    first failure is finding it out too late.
    """
    root = scratch_root()

    def _probe() -> None:
        root.mkdir(parents=True, exist_ok=True)
        # An unpredictable name the operating system itself guarantees is new
        # (O_EXCL), created and removed in one step: a predictable probe path
        # is a file an attacker can pre-place or symlink at (CWE-377), and a
        # write-then-unlink over it is the race that follows.
        with tempfile.NamedTemporaryFile(
            prefix=_PROBE_FILE_PREFIX, dir=root
        ) as probe:
            probe.write(b"")

    try:
        await asyncio.to_thread(_probe)
    except OSError as exc:
        raise RuntimeError(
            f"The temporary directory {root} is not writable, so error report packages "
            f"cannot be collected ({type(exc).__name__}): {exc}"
        ) from exc
    return root


def _orphaned_scratch_directories(root: Path, older_than_seconds: float) -> list[Path]:
    """Scratch nothing is collecting into any more; runs off the event loop.

    Age is the whole test, and it is the collector's own time limit: a directory younger
    than that belongs to a collection that may still be running in another process, and
    taking it would break a package that was about to be stored.
    """
    cutoff = time.time() - older_than_seconds
    # One path at a time, each guarded: a directory another process removes
    # between the listing and the stat is one path skipped, not the sweep
    # aborted -- an unguarded comprehension turned that race into "nothing
    # was listed" for every start until the next one.
    orphaned: list[Path] = []
    for path in root.iterdir():
        try:
            if (
                path.name.startswith(SCRATCH_DIRECTORY_PREFIX)
                and path.is_dir()
                and path.stat().st_mtime < cutoff
            ):
                orphaned.append(path)
        except FileNotFoundError:
            continue
    return sorted(orphaned)


async def remove_orphaned_scratch_directories(*, older_than_seconds: float) -> list[Path]:
    """Delete the scratch a stopped backend instance left behind; returns what went.

    A collector is a child of one backend instance, and an instance that is destroyed
    mid-collection leaves a directory nothing will ever come back for. Nothing else
    removes it either -- a container's temporary directory has no sweeper -- so a plane
    whose instances are replaced often would fill its disk with packages that are already
    in object storage or already lost.

    Guarded from end to end, and per directory: a backend instance must start even when
    this cannot be done, and one directory that cannot go must not keep the next one from
    going. Every failure is logged with its complete reason (CLAUDE.md).
    """
    root = scratch_root()
    try:
        orphaned = await asyncio.to_thread(
            _orphaned_scratch_directories, root, older_than_seconds
        )
    except OSError as exc:
        log_expected_exception(
            "The temporary directory %s could not be listed for error report scratch left "
            "by a stopped control-plane backend instance (%s): %s; whatever is in it stays "
            "until the next start",
            root,
            type(exc).__name__,
            exc,
        )
        return []
    removed: list[Path] = []
    for directory in orphaned:
        try:
            await asyncio.to_thread(shutil.rmtree, directory, ignore_errors=False)
        except FileNotFoundError:
            # Another backend instance starting at the same moment took it first, which is
            # the outcome this wanted.
            removed.append(directory)
        except OSError as exc:
            log_expected_exception(
                "The scratch directory %s, left behind by a control-plane backend instance "
                "that stopped mid-collection, could not be deleted (%s): %s; it occupies "
                "the temporary directory until a later start removes it",
                directory,
                type(exc).__name__,
                exc,
            )
        else:
            removed.append(directory)
    if removed:
        logger.warning(
            "%d error report scratch director(ies) left behind by a stopped control-plane "
            "backend instance were deleted: %s",
            len(removed),
            ", ".join(str(directory) for directory in removed),
        )
    return removed
