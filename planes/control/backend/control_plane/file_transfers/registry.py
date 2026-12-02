"""Every inference node file transfer this backend instance is expecting.

In memory and per backend instance on purpose: a transfer is bound to the management
stream that requested it and to the disk the bytes are staged on, both of which live in
one process. PostgreSQL stays authoritative for what an operator sees -- the row moves to
RETRIEVING and back -- and nothing here outlives a restart. A backend instance that
restarts mid-transfer leaves a row in RETRIEVING that the deadline sweep returns to
AVAILABLE, and a staged file that `remove_stale_staged_file_transfers` deletes at the
next start (both Task 3).
"""

import asyncio
import logging
from datetime import UTC, datetime, timedelta
from pathlib import Path

from control_plane.error_reports.domain import PackageState
from control_plane.file_transfers.domain import (
    ConsoleLogArchiveResource,
    ConsoleLogArchiveTransfer,
    FileTransferResource,
    InferenceNodeFileTransfer,
)

logger = logging.getLogger("uvicorn.error")


class FileTransferRegistry:
    """Open transfers, addressable by both keys the wire uses.

    `ByteStream` messages carry only the `resource_name`; `FileTransferCompleted` carries
    the `file_transfer_id`. Both must find the same object, so both are indexed.
    """

    def __init__(self) -> None:
        self._by_file_transfer_id: dict[str, InferenceNodeFileTransfer] = {}
        self._by_resource_name: dict[str, InferenceNodeFileTransfer] = {}
        # Console log archives are the second kind of upload. They are kept apart from
        # error report packages because every transition of one is the console log
        # archive coordinator's, never the error report coordinator's, and a lookup by
        # id must not hand either the other's transfer.
        self._console_log_archives_by_file_transfer_id: dict[
            str, ConsoleLogArchiveTransfer
        ] = {}
        self._console_log_archives_by_resource_name: dict[
            str, ConsoleLogArchiveTransfer
        ] = {}

    async def open(
        self,
        *,
        file_transfer_id: str,
        resource: FileTransferResource,
        staging_directory: Path,
        deadline_seconds: float,
        collected_package_state: PackageState,
        collected_package_state_reason: str | None,
    ) -> InferenceNodeFileTransfer:
        """Expect one upload. A second transfer for the same resource replaces the first.

        Replacing rather than refusing is deliberate: an operator who clicked retrieve,
        watched it stall and clicked again must get the new transfer, and the old one can
        no longer complete -- its `file_transfer_id` is gone from the node's request. The
        superseded transfer's staged bytes are deleted here, because nothing else will
        ever look at them again.
        """
        superseded = self._by_resource_name.get(resource.resource_name)
        if superseded is not None:
            self.close(superseded.file_transfer_id)
            await asyncio.to_thread(superseded.staging_path.unlink, True)
            logger.info(
                "File transfer %s for %s is superseded by %s; its %d staged bytes were "
                "deleted",
                superseded.file_transfer_id,
                resource.resource_name,
                file_transfer_id,
                superseded.committed_size,
            )
        transfer = InferenceNodeFileTransfer(
            file_transfer_id=file_transfer_id,
            resource=resource,
            staging_path=staging_directory / f"{file_transfer_id}.zip",
            deadline=datetime.now(UTC) + timedelta(seconds=deadline_seconds),
            collected_package_state=collected_package_state,
            collected_package_state_reason=collected_package_state_reason,
        )
        self._by_file_transfer_id[file_transfer_id] = transfer
        self._by_resource_name[resource.resource_name] = transfer
        return transfer

    def by_file_transfer_id(self, file_transfer_id: str) -> InferenceNodeFileTransfer | None:
        return self._by_file_transfer_id.get(file_transfer_id)

    def by_resource_name(self, resource_name: str) -> InferenceNodeFileTransfer | None:
        return self._by_resource_name.get(resource_name)

    def close(self, file_transfer_id: str) -> InferenceNodeFileTransfer | None:
        """Forget one transfer; deleting its staged bytes is the caller's."""
        transfer = self._by_file_transfer_id.pop(file_transfer_id, None)
        if transfer is not None:
            self._by_resource_name.pop(transfer.resource.resource_name, None)
        return transfer

    def overdue(self, *, now: datetime) -> list[InferenceNodeFileTransfer]:
        return [
            transfer
            for transfer in self._by_file_transfer_id.values()
            if transfer.deadline <= now
        ]

    def open_file_transfer_ids(self) -> list[str]:
        return list(self._by_file_transfer_id)

    def open_console_log_archive(
        self,
        *,
        file_transfer_id: str,
        resource: ConsoleLogArchiveResource,
        staging_directory: Path,
        deadline_seconds: float,
    ) -> ConsoleLogArchiveTransfer:
        """Expect one console log archive upload.

        The caller refuses a second request for a resource that is already open, so an
        archive is never requested twice; there is nothing to supersede.
        """
        transfer = ConsoleLogArchiveTransfer(
            file_transfer_id=file_transfer_id,
            resource=resource,
            staging_path=staging_directory / f"{file_transfer_id}.log",
            deadline=datetime.now(UTC) + timedelta(seconds=deadline_seconds),
        )
        self._console_log_archives_by_file_transfer_id[file_transfer_id] = transfer
        self._console_log_archives_by_resource_name[resource.resource_name] = transfer
        return transfer

    def console_log_archive_by_file_transfer_id(
        self, file_transfer_id: str
    ) -> ConsoleLogArchiveTransfer | None:
        return self._console_log_archives_by_file_transfer_id.get(file_transfer_id)

    def console_log_archive_by_resource_name(
        self, resource_name: str
    ) -> ConsoleLogArchiveTransfer | None:
        return self._console_log_archives_by_resource_name.get(resource_name)

    def close_console_log_archive(
        self, file_transfer_id: str
    ) -> ConsoleLogArchiveTransfer | None:
        """Forget one console log archive transfer; deleting its staged bytes is the
        caller's."""
        transfer = self._console_log_archives_by_file_transfer_id.pop(file_transfer_id, None)
        if transfer is not None:
            self._console_log_archives_by_resource_name.pop(
                transfer.resource.resource_name, None
            )
        return transfer

    def overdue_console_log_archives(
        self, *, now: datetime
    ) -> list[ConsoleLogArchiveTransfer]:
        return [
            transfer
            for transfer in self._console_log_archives_by_file_transfer_id.values()
            if transfer.deadline <= now
        ]

    def open_console_log_archive_file_transfer_ids(self) -> list[str]:
        return list(self._console_log_archives_by_file_transfer_id)
