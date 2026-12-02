"""Unpacking one error report package that arrived from an inference node.

A zip from another machine is untrusted input even when that machine is ours: an entry
whose path escapes the destination, or a symbolic link, would put a file from a node
anywhere on this host, and an entry that expands to far more than it weighs would fill
this host's disk. All three are refused by name, with the entry in the message, and
nothing is left half-written -- the package is built in a temporary directory beside its
destination and moved into the report's scratch directory, from which every file is
stored, only when every entry passed.
"""

import logging
import os
import shutil
import zipfile
from pathlib import Path
from control_plane.log_expectations import log_expected_exception

from pydantic import BaseModel, ConfigDict

from control_plane.error_reports.scratch import SCRATCH_DIRECTORY_MODE
from control_plane.file_transfers.domain import FILE_TRANSFER_MAXIMUM_BYTES
from control_plane.file_transfers.operator_words import in_operator_words

logger = logging.getLogger("uvicorn.error")

#: How much is read from one entry at a time; the cap is checked between chunks.
_COPY_CHUNK_BYTES = 1 << 20

#: How many files one error report package may hold. The byte cap cannot bound this:
#: an archive of a hundred thousand empty entries weighs nothing and still costs this
#: host an inode, a directory entry and a `stat` for each one. The two stages of spec
#: section 6 write tens of files, so this is orders of magnitude above any package an
#: inference node writes and only ever catches an archive that is not one.
MAXIMUM_PACKAGE_ENTRIES = 5000

_SYMLINK_MODE = 0o120000
_FILE_TYPE_MASK = 0o170000


class UnpackedPackage(BaseModel):
    """What the destination holds after unpacking."""

    model_config = ConfigDict(extra="forbid", strict=True, arbitrary_types_allowed=True)

    #: Where the files are right now. A scratch directory, deleted as soon as its files
    #: are in object storage.
    package_path: Path
    package_size_bytes: int
    package_file_paths: list[str]


class PackageRejected(Exception):
    """The archive is not an error report package this control plane will unpack."""


def unpack_error_report_package(
    archive_path: Path,
    destination: Path,
    *,
    maximum_bytes: int = FILE_TRANSFER_MAXIMUM_BYTES,
    maximum_entries: int = MAXIMUM_PACKAGE_ENTRIES,
) -> UnpackedPackage:
    """Unpack `archive_path` into `destination`. Blocking; run it off the event loop.

    `maximum_bytes` bounds what the archive expands to, not what it weighs: a transfer is
    already capped on the wire, and an entry that decompresses far past that cap is not a
    package an inference node wrote. Tests pass a small one; nothing else should.
    `maximum_entries` bounds the other dimension, which no byte cap can see.
    """
    staging = destination.parent / f".{destination.name}.incoming"
    shutil.rmtree(staging, ignore_errors=True)
    # The same fence `error_reports/scratch.py` puts around a scratch directory, applied
    # here because this is the directory that becomes one: a package holds a stack trace
    # with every local in it, and the temporary directory it is built in is shared with
    # whoever else has an account on this host. `mkdir`'s mode is subject to the umask, so
    # the `chmod` is what actually settles it, and it survives the rename below.
    staging.mkdir(parents=True, mode=SCRATCH_DIRECTORY_MODE)
    os.chmod(staging, SCRATCH_DIRECTORY_MODE)
    unpacked_bytes = 0
    try:
        with zipfile.ZipFile(archive_path) as archive:
            entries = archive.infolist()
            # Before the first entry is read: the count is known from the archive's own
            # directory, and an archive that fails this is never worth walking.
            if len(entries) > maximum_entries:
                raise PackageRejected(
                    f"The error report package holds {len(entries)} entries, more than "
                    f"the {maximum_entries} files a package may hold; nothing was "
                    "unpacked."
                )
            for entry in entries:
                if entry.is_dir():
                    continue
                if (entry.external_attr >> 16) & _FILE_TYPE_MASK == _SYMLINK_MODE:
                    raise PackageRejected(
                        f"The error report package holds a symbolic link at "
                        f"{entry.filename!r}; a package holds only the files the "
                        "inference node wrote into it, so nothing was unpacked."
                    )
                target = (staging / entry.filename).resolve()
                if not target.is_relative_to(staging.resolve()):
                    raise PackageRejected(
                        f"The error report package holds {entry.filename!r}, which "
                        "resolves outside the directory the package is unpacked into; "
                        "nothing was unpacked."
                    )
                target.parent.mkdir(parents=True, exist_ok=True)
                with archive.open(entry) as source, target.open("wb") as unpacked:
                    while chunk := source.read(_COPY_CHUNK_BYTES):
                        unpacked_bytes += len(chunk)
                        if unpacked_bytes > maximum_bytes:
                            raise PackageRejected(
                                f"The error report package expands to more than the "
                                f"{maximum_bytes} bytes a transfer may carry "
                                f"({unpacked_bytes} bytes and still going at "
                                f"{entry.filename!r}); nothing was unpacked."
                            )
                        unpacked.write(chunk)
        package_file_paths = sorted(
            str(path.relative_to(staging)) for path in staging.rglob("*") if path.is_file()
        )
        package_size_bytes = sum(
            (staging / relative_path).stat().st_size for relative_path in package_file_paths
        )
        shutil.rmtree(destination, ignore_errors=True)
        staging.replace(destination)
        logger.info(
            "Unpacked an error report package of %d bytes in %d file(s) into %s",
            package_size_bytes,
            len(package_file_paths),
            destination,
        )
        return UnpackedPackage(
            package_path=destination,
            package_size_bytes=package_size_bytes,
            package_file_paths=package_file_paths,
        )
    except (zipfile.BadZipFile, RuntimeError, OSError) as exc:
        # Everything `zipfile` raises for an archive it will not read: a broken or
        # truncated zip, an entry flagged encrypted (`RuntimeError`), a compression method
        # this build has no decompressor for (`NotImplementedError`), and the disk itself
        # (`OSError`). Each one keeps its own message, which is the only thing that tells
        # an operator which of them happened -- except `OSError`, whose message repeats
        # this host's own staging path (`staging`, below), not the operator's to quote in
        # a ticket; that path is logged beside the reason instead (CLAUDE.md error
        # transparency).
        if isinstance(exc, OSError):
            log_expected_exception(
                "The error report package could not be unpacked into %s (%s): %s",
                staging,
                type(exc).__name__,
                exc,
            )
        raise PackageRejected(
            f"The error report package could not be unpacked ({in_operator_words(exc)})."
        ) from exc
    finally:
        shutil.rmtree(staging, ignore_errors=True)
