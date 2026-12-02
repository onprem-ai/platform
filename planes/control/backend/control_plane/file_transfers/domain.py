"""What one inference node file transfer is, on the control plane (docs/architecture/error-reports.md, "Inference node file transfer").

The resource name is the contract's own addressing: a path the control plane owns and
the node echoes back. Parsing it here, once, is what keeps a request for someone else's
package from ever reaching the filesystem. The grammar is implemented once per plane --
this module and `lifecycle_manager/transport/file_transfers.py` -- because the two planes
ship separately and the contract, not a shared library, is what keeps them agreeing.
"""

import asyncio
import os
import re
import stat
import tempfile
import uuid
from datetime import datetime
from pathlib import Path

from pydantic import BaseModel, ConfigDict, PrivateAttr

from control_plane.error_reports.domain import PackageState
from control_plane.error_reports.scratch import SCRATCH_DIRECTORY_MODE

_STRICT = ConfigDict(extra="forbid", strict=True)

#: One transfer never exceeds the one-package cap (error-reports.md, "The package").
FILE_TRANSFER_MAXIMUM_BYTES = 200 * (1 << 20)
#: How long an inference node has to deliver a package before the transfer is failed.
FILE_TRANSFER_DEADLINE_SECONDS = 600.0
#: How often overdue transfers are swept.
DEADLINE_SWEEP_INTERVAL_SECONDS = 30.0
SHA256_HEX_LENGTH = 64
#: The one directory staged transfer files live in, under the operating system's
#: temporary directory. A control-plane backend instance has no configured directory: a
#: transfer in flight is scratch, and losing it costs the node one retry within the
#: deadline (error-reports.md, "Retrieving a package").
STAGING_DIRECTORY_NAME = "onprem-ai-file-transfers"
#: What an operator is told when a transfer runs out of time. One sentence, one place.
#: Derived from `FILE_TRANSFER_DEADLINE_SECONDS` so the wording can never drift from the
#: value that actually governs the deadline.
DEADLINE_REASON = (
    "The inference node did not deliver this error report package within "
    f"{int(FILE_TRANSFER_DEADLINE_SECONDS // 60)} minutes, so the transfer was stopped. "
    "The package is still on the node; retrieving it again is safe."
)
#: Task 3 composes the retrieved row's reason from this prefix and the node's own
#: reason, so a package the node only partially collected keeps saying so once it has
#: arrived here (controller ruling, 2026-09-07). Not used before Task 3; defined here so
#: the wording lives in one place from the start.
RETRIEVED_FROM_PARTIAL_PREFIX = "Collected on the inference node as PARTIAL: "


def staging_root() -> Path:
    """Where this process stages the bytes an inference node uploads.

    `tempfile.gettempdir()` and nothing of ours, exactly as the error report scratch
    directory resolves; a test points both at one place by setting `tempfile.tempdir`.
    Bounded string work, so it stays synchronous: the caller creates the directory, and
    that is the part that touches a disk.
    """
    return Path(tempfile.gettempdir()) / STAGING_DIRECTORY_NAME


def create_staging_directory(directory: Path) -> Path:
    """Create the staging directory, fenced, or refuse it. Blocking; run it off the loop.

    An error report package holds a stack trace with every local in it, and this directory
    lives in a temporary directory shared with whoever else has an account on this host,
    under a name that never changes. So the fence is the same one
    `error_reports/scratch.py` puts around scratch, plus the two checks a fixed name in a
    shared parent needs: what is already there must be a real directory this service
    account owns, or another account planted it and the bytes an inference node uploads
    would land where that account can read them.

    `os.mkdir` never follows a symbolic link and never says "fine, it exists", which is
    what makes the check afterwards worth making: the path this validates is the path that
    was just created or was already there, not one a `mkdir` quietly accepted. The `chmod`
    is not the same statement as `mkdir`'s mode -- that mode applies only on the call that
    creates the directory, and is subject to the umask -- so both are done, exactly as
    `scratch.py::_create` does both.
    """
    directory.parent.mkdir(parents=True, exist_ok=True)
    try:
        os.mkdir(directory, SCRATCH_DIRECTORY_MODE)
    except FileExistsError:
        pass
    validate_staging_directory(directory)
    os.chmod(directory, SCRATCH_DIRECTORY_MODE)
    return directory


def validate_staging_directory(directory: Path) -> None:
    """The staging fence's checks, on the directory as it stands right now.

    Creation runs them once, and every append runs them again: a fence trusted
    after creation is a fence for a moment only -- on a temporary directory
    without the sticky bit, the directory this process fenced can be replaced
    by another account between two writes (deleted and recreated, or planted
    as a symbolic link), and the bytes of an inference node's package would
    land where that account can read them. The lstat is kernel memory; the
    per-append cost is the fence actually holding.
    """
    entry = os.lstat(directory)
    if stat.S_ISLNK(entry.st_mode):
        raise PermissionError(
            f"{directory} is a symbolic link, not a directory. Error report packages are "
            "not staged through one: it would put an inference node's package wherever "
            "the link points. Delete it and let this control-plane backend instance "
            "create the directory itself."
        )
    if not stat.S_ISDIR(entry.st_mode):
        raise NotADirectoryError(
            f"{directory} is not a directory, so error report packages cannot be staged "
            "in it. Delete it and let this control-plane backend instance create the "
            "directory itself."
        )
    if entry.st_uid != os.getuid():
        raise PermissionError(
            f"{directory} is owned by uid {entry.st_uid} and this control-plane backend "
            f"instance runs as uid {os.getuid()}. An error report package holds a stack "
            "trace, and staging one in a directory another account owns would hand it to "
            "that account. Delete the directory and let this backend instance create it."
        )


async def create_staging_root() -> Path:
    """The directory this process stages uploads into, created and fenced.

    Raises with the whole reason: a transfer whose bytes cannot be staged safely must not
    be minted at all.
    """
    directory = staging_root()
    try:
        return await asyncio.to_thread(create_staging_directory, directory)
    except OSError as exc:
        raise RuntimeError(
            f"The directory {directory} that error report packages are staged in could "
            f"not be prepared ({type(exc).__name__}): {exc}"
        ) from exc


RESOURCE_NAME_GRAMMAR = (
    "inference-nodes/<inference_node_id>/error-reports/<error_report_id>/package.zip"
)
_RESOURCE_NAME = re.compile(
    r"^inference-nodes/(?P<inference_node_id>[0-9a-fA-F-]{36})"
    r"/error-reports/(?P<error_report_id>[0-9a-fA-F-]{36})/package\.zip\Z"
)


class FileTransferResource(BaseModel):
    """One `resource_name`, parsed. Both ids are UUIDs or the name is not ours."""

    model_config = _STRICT

    inference_node_id: uuid.UUID
    error_report_id: str
    resource_name: str

    @classmethod
    def parse(cls, resource_name: str) -> "FileTransferResource":
        match = _RESOURCE_NAME.match(resource_name)
        if match is None:
            raise ValueError(
                f"The resource name {resource_name!r} is not an error report package. "
                f"This control plane transfers {RESOURCE_NAME_GRAMMAR}, where both ids "
                "are UUIDs."
            )
        try:
            inference_node_id = uuid.UUID(match["inference_node_id"])
            error_report_id = str(uuid.UUID(match["error_report_id"]))
        except ValueError as exc:
            raise ValueError(
                f"The resource name {resource_name!r} does not name two UUIDs "
                f"({type(exc).__name__}): {exc}. This control plane transfers "
                f"{RESOURCE_NAME_GRAMMAR}."
            ) from exc
        return cls(
            inference_node_id=inference_node_id,
            error_report_id=error_report_id,
            resource_name=resource_name,
        )

    @classmethod
    def of_error_report_package(
        cls, *, inference_node_id: uuid.UUID, error_report_id: str
    ) -> "FileTransferResource":
        return cls.parse(
            f"inference-nodes/{inference_node_id}/error-reports/{error_report_id}/package.zip"
        )


class InferenceNodeFileTransfer(BaseModel):
    """One transfer this control-plane backend instance is expecting, in memory.

    It exists from the moment `retrieve-package` mints it until the package is unpacked,
    the node reports a failure, or the deadline passes. Its existence is what authorizes
    the upload. `collected_package_state` and `collected_package_state_reason` are what
    the inference node said about its own copy when the transfer was minted, so a package
    the node collected only partially keeps that reason after it arrives here (controller
    ruling, 2026-09-07) without a second read of the row.
    """

    model_config = ConfigDict(extra="forbid", strict=True, arbitrary_types_allowed=True)

    file_transfer_id: str
    resource: FileTransferResource
    staging_path: Path
    deadline: datetime
    collected_package_state: PackageState
    collected_package_state_reason: str | None = None
    committed_size: int = 0
    complete: bool = False

    # A private attribute, not a field: it guards concurrent `Write`s to the same
    # resource against interleaving into the staged file, and has no meaning as data --
    # it is never read from the wire, never persisted, and excluded from equality and
    # serialization the way every other field here is not.
    _write_lock: asyncio.Lock = PrivateAttr(default_factory=asyncio.Lock)

    @property
    def write_lock(self) -> asyncio.Lock:
        return self._write_lock


#: One console log archive never exceeds this. A console log line is capped at 500
#: characters by the node's redactor, so 64 MiB is well over a hundred thousand full
#: lines -- far beyond any operation's run -- while it keeps one runaway producer from
#: filling this instance's scratch disk and object storage with one file.
CONSOLE_LOG_ARCHIVE_MAXIMUM_BYTES = 64 * (1 << 20)
#: What an operator is told when a console log archive does not arrive in time.
CONSOLE_LOG_ARCHIVE_DEADLINE_REASON = (
    "The inference node did not deliver this console log within "
    f"{int(FILE_TRANSFER_DEADLINE_SECONDS // 60)} minutes, so it was not archived. "
    "Check under Servers that the node is connected; the next run of this operation "
    "is archived as usual."
)
CONSOLE_LOG_ARCHIVE_RESOURCE_NAME_GRAMMAR = (
    "inference-nodes/<inference_node_id>/console-log-archives/<console_log_stream_id>"
    "/console.log"
)
_CONSOLE_LOG_ARCHIVE_RESOURCE_NAME = re.compile(
    r"^inference-nodes/(?P<inference_node_id>[0-9a-fA-F-]{36})"
    r"/console-log-archives/(?P<console_log_stream_id>[0-9a-fA-F-]{36})/console\.log\Z"
)


class ConsoleLogArchiveResource(BaseModel):
    """One console log archive `resource_name`, parsed. Both ids are UUIDs or the name
    is not one."""

    model_config = _STRICT

    inference_node_id: uuid.UUID
    console_log_stream_id: uuid.UUID
    resource_name: str

    @classmethod
    def parse(cls, resource_name: str) -> "ConsoleLogArchiveResource":
        match = _CONSOLE_LOG_ARCHIVE_RESOURCE_NAME.match(resource_name)
        if match is None:
            raise ValueError(
                f"The resource name {resource_name!r} is not a console log archive. "
                f"This control plane receives {CONSOLE_LOG_ARCHIVE_RESOURCE_NAME_GRAMMAR}, "
                "where both ids are UUIDs."
            )
        try:
            inference_node_id = uuid.UUID(match["inference_node_id"])
            console_log_stream_id = uuid.UUID(match["console_log_stream_id"])
        except ValueError as exc:
            raise ValueError(
                f"The resource name {resource_name!r} does not name two UUIDs "
                f"({type(exc).__name__}): {exc}. This control plane receives "
                f"{CONSOLE_LOG_ARCHIVE_RESOURCE_NAME_GRAMMAR}."
            ) from exc
        return cls(
            inference_node_id=inference_node_id,
            console_log_stream_id=console_log_stream_id,
            resource_name=resource_name,
        )

    @classmethod
    def of_console_log_archive(
        cls, *, inference_node_id: uuid.UUID, console_log_stream_id: uuid.UUID
    ) -> "ConsoleLogArchiveResource":
        return cls.parse(
            f"inference-nodes/{inference_node_id}/console-log-archives/"
            f"{console_log_stream_id}/console.log"
        )


def is_console_log_archive_resource_name(resource_name: str) -> bool:
    """Whether a name has the console log archive shape; the full parse still decides."""
    return "/console-log-archives/" in resource_name


def parse_inference_node_upload_resource(
    resource_name: str,
) -> "FileTransferResource | ConsoleLogArchiveResource":
    """The upload a `resource_name` names: an error report package or a console log
    archive. Raises `ValueError` naming both grammars for anything else."""
    if is_console_log_archive_resource_name(resource_name):
        return ConsoleLogArchiveResource.parse(resource_name)
    try:
        return FileTransferResource.parse(resource_name)
    except ValueError as exc:
        raise ValueError(
            f"{exc} It also receives {CONSOLE_LOG_ARCHIVE_RESOURCE_NAME_GRAMMAR}."
        ) from exc


class ConsoleLogArchiveTransfer(BaseModel):
    """One console log archive upload this control-plane backend instance is expecting.

    Held in the same registry as error report package transfers, and authorized the
    same way: its existence is the capability to upload. It exists from the moment the
    finished stream's archive is requested until the file is stored, the node reports
    it cannot send it, or the deadline passes.
    """

    model_config = ConfigDict(extra="forbid", strict=True, arbitrary_types_allowed=True)

    file_transfer_id: str
    resource: ConsoleLogArchiveResource
    staging_path: Path
    deadline: datetime
    committed_size: int = 0
    complete: bool = False

    _write_lock: asyncio.Lock = PrivateAttr(default_factory=asyncio.Lock)

    @property
    def write_lock(self) -> asyncio.Lock:
        return self._write_lock
