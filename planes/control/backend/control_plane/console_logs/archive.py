"""The console log archive: request, receive, verify, store, record, retain.

When a console log stream that writes a log file finishes, the control-plane backend
instance holding the node's management stream -- the one that ingested the terminal
chunk -- asks the node for the file through the inference node file transfer
(`contracts/file-transfer.md`):

```text
inference-nodes/<inference_node_id>/console-log-archives/<console_log_stream_id>/console.log
```

The node uploads the raw file over ByteStream into this instance's staging directory,
and its `FileTransferCompleted` lands here. The size and SHA-256 are verified off the
event loop, the file is stored in object storage under
`console-log-archives/<console_log_stream_id>/console.log`, the reference is written on
the stream's registry row, and every instance's subscribers learn the new state through
the console log bus.

A missing archive is expected, never a defect: the node was disconnected, its own
retention swept the file, the upload failed or did not verify. The row then keeps no
archive reference and says why in `archive_unavailable_reason`, in operator words, and
the staged bytes are always deleted.

The transfer shares the registry and the ByteStream server with error report packages,
but every transition of a console log archive is this coordinator's: nothing here
touches an error report row, and nothing in the error report coordinator touches a
console log stream.
"""

import asyncio
import hashlib
import logging
import uuid
from datetime import UTC, datetime
from pathlib import Path

import uuid6
from google.protobuf.timestamp_pb2 import Timestamp
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.console_logs.bus import ConsoleLogBus
from control_plane.console_logs.domain import CONSOLE_LOG_SOURCE_WITHOUT_ARCHIVE
from control_plane.console_logs.registry import (
    console_log_archives_beyond_newest,
    mark_console_log_archive_unavailable,
    read_console_log_archive_reference,
    read_console_log_stream_state,
    record_console_log_archive,
)
from control_plane.document_object_store import DocumentObjectStore, DocumentObjectStoreError
from control_plane.file_transfers.domain import (
    CONSOLE_LOG_ARCHIVE_DEADLINE_REASON,
    DEADLINE_SWEEP_INTERVAL_SECONDS,
    FILE_TRANSFER_DEADLINE_SECONDS,
    ConsoleLogArchiveResource,
    ConsoleLogArchiveTransfer,
    create_staging_root,
)
from control_plane.file_transfers.operator_words import in_operator_words
from control_plane.file_transfers.registry import FileTransferRegistry
from control_plane.log_expectations import log_expected_exception
from control_plane.redaction import redact_text
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")

#: The one top-level object-storage prefix every console log archive lives under.
CONSOLE_LOG_ARCHIVES_OBJECT_STORAGE_PREFIX = "console-log-archives"
#: The node's own code for "the file you asked for is no longer here".
CONSOLE_LOG_ARCHIVE_UNAVAILABLE_CODE = "console-log-archive-unavailable"
#: How many console log archives the control plane keeps. A bound with a reason, not a
#: setting: an archive is a debugging aid, not a record the platform depends on, and
#: no operator acts on the number. A thousand runs reach back weeks of deployments,
#: while even at the archive cap the total stays bounded in object storage.
CONSOLE_LOG_ARCHIVE_RETENTION_COUNT = 1000
#: What an operator reads for an archive retention removed.
CONSOLE_LOG_ARCHIVE_RETENTION_REASON = (
    f"It was removed to keep the newest {CONSOLE_LOG_ARCHIVE_RETENTION_COUNT} console "
    "logs. Newer runs are archived as usual."
)
#: What an operator reads when the request could not reach the node.
CONSOLE_LOG_ARCHIVE_NOT_REQUESTED_REASON = (
    "The inference node lost its connection to the control plane as this console log "
    "finished, so the control plane could not ask for it. The node keeps its own copy "
    "for a while; the next run of this operation is archived as usual."
)


def console_log_archive_prefix(console_log_stream_id: uuid.UUID) -> str:
    """Every object of one console log archive, and nothing of any other."""
    return f"{CONSOLE_LOG_ARCHIVES_OBJECT_STORAGE_PREFIX}/{console_log_stream_id}/"


def console_log_archive_object_key(console_log_stream_id: uuid.UUID) -> str:
    """The one key a console log archive is stored under."""
    return f"{console_log_archive_prefix(console_log_stream_id)}console.log"


def is_archived_console_log_source(console_log_source: str) -> bool:
    """Whether a stream of this source writes a log file on the node to archive.

    A followed stream (``CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_OUTPUT``) writes
    none: it is observation of a log the container engine already keeps.
    """
    return console_log_source != CONSOLE_LOG_SOURCE_WITHOUT_ARCHIVE


def _size_and_sha256_of(path: Path) -> tuple[int, str]:
    """The staged file's size and digest. Blocking; run it off the event loop."""
    digest = hashlib.sha256()
    byte_size = 0
    with path.open("rb") as staged_file:
        while chunk := staged_file.read(1 << 20):
            digest.update(chunk)
            byte_size += len(chunk)
    return byte_size, digest.hexdigest()


class ConsoleLogArchiveCoordinator:
    """Every console log archive this control-plane backend instance requests.

    One per instance. Transfers live in the shared in-memory `FileTransferRegistry`,
    so the ByteStream server authorizes their uploads exactly as it does error report
    packages; the registry row in PostgreSQL stays authoritative for what an operator
    sees.
    """

    def __init__(
        self,
        database_sessions: async_sessionmaker[AsyncSession],
        *,
        document_object_store: DocumentObjectStore,
        console_log_bus: ConsoleLogBus | None,
        registry: FileTransferRegistry,
        deadline_seconds: float = FILE_TRANSFER_DEADLINE_SECONDS,
        retention_count: int = CONSOLE_LOG_ARCHIVE_RETENTION_COUNT,
    ) -> None:
        self._database_sessions = database_sessions
        self._document_object_store = document_object_store
        self._console_log_bus = console_log_bus
        self.registry = registry
        self._deadline_seconds = deadline_seconds
        self._retention_count = retention_count
        self._sweep_task: asyncio.Task[None] | None = None

    def holds_file_transfer(self, file_transfer_id: str) -> bool:
        return self.registry.console_log_archive_by_file_transfer_id(file_transfer_id) is not None

    async def request_console_log_archive(
        self, *, inference_node_id: uuid.UUID, console_log_stream_id: uuid.UUID
    ) -> pb.FileTransferRequest | None:
        """Open one archive transfer and build the message the node will be sent.

        ``None`` when there is nothing to ask for: the row already points at an archive,
        or a transfer for this archive is already open here -- a terminal chunk re-sent
        after a management-stream redial must not request the file twice.
        """
        resource = ConsoleLogArchiveResource.of_console_log_archive(
            inference_node_id=inference_node_id, console_log_stream_id=console_log_stream_id
        )
        if self.registry.console_log_archive_by_resource_name(resource.resource_name):
            logger.info(
                "Console log stream %s finished again, and its archive is already being "
                "requested from inference node %s; not asking twice",
                console_log_stream_id,
                inference_node_id,
            )
            return None
        async with self._database_sessions() as database_session:
            reference = await read_console_log_archive_reference(
                database_session, console_log_stream_id
            )
        if reference is not None and reference.archive_object_key is not None:
            logger.info(
                "Console log stream %s finished again, and its archive is already "
                "stored at %s; not asking inference node %s twice",
                console_log_stream_id,
                reference.archive_object_key,
                inference_node_id,
            )
            return None
        staging_directory = await create_staging_root()
        file_transfer_id = str(uuid6.uuid7())
        transfer = self.registry.open_console_log_archive(
            file_transfer_id=file_transfer_id,
            resource=resource,
            staging_directory=staging_directory,
            deadline_seconds=self._deadline_seconds,
        )
        deadline = Timestamp()
        deadline.FromDatetime(transfer.deadline)
        logger.info(
            "Asking inference node %s for the console log archive of stream %s as file "
            "transfer %s (deadline %s)",
            inference_node_id,
            console_log_stream_id,
            file_transfer_id,
            transfer.deadline.isoformat(),
        )
        return pb.FileTransferRequest(
            file_transfer_id=file_transfer_id,
            direction=pb.FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE,
            resource_name=resource.resource_name,
            deadline=deadline,
        )

    async def fail_console_log_archive(self, file_transfer_id: str, reason: str) -> None:
        """Close one archive transfer, delete its staged bytes, and record why.

        The one failure path for a transfer that is still open: the ByteStream server
        calls it for a deadline passed mid-upload and for a file over the cap, the sweep
        for a transfer nobody finished, the request path for a request the node's stream
        never took. Idempotent, and it never raises: the caller may be mid-RPC.
        """
        transfer = self.registry.close_console_log_archive(file_transfer_id)
        if transfer is None:
            logger.debug(
                "Console log archive transfer %s was already closed when it was failed "
                "with: %s",
                file_transfer_id,
                reason,
            )
            return
        await self._end_without_archive(transfer, reason)

    async def complete_console_log_archive(
        self, inference_node_id: uuid.UUID, completed: pb.FileTransferCompleted
    ) -> None:
        """One `FileTransferCompleted` for a console log archive.

        Raises `ValueError` for a completion this instance cannot attribute, so the
        management stream's unprocessable-payload path records it with what the node
        sent.
        """
        transfer = self.registry.console_log_archive_by_file_transfer_id(
            completed.file_transfer_id
        )
        if transfer is None:
            raise ValueError(
                f"Inference node {inference_node_id} completed file transfer "
                f"{completed.file_transfer_id} for {completed.resource_name!r}, which this "
                "control-plane backend instance did not ask for or has already closed."
            )
        if transfer.resource.inference_node_id != inference_node_id:
            raise ValueError(
                f"Inference node {inference_node_id} completed file transfer "
                f"{completed.file_transfer_id}, which was asked of inference node "
                f"{transfer.resource.inference_node_id}."
            )
        # Claimed before a byte is read: from here on only this method ends the transfer,
        # so a deadline sweep cannot fail it halfway through verification.
        self.registry.close_console_log_archive(transfer.file_transfer_id)
        if completed.HasField("error"):
            if completed.error.code == CONSOLE_LOG_ARCHIVE_UNAVAILABLE_CODE:
                reason = redact_text(completed.error.message)
            else:
                reason = redact_text(
                    "The inference node could not send this console log "
                    f"({completed.error.code}): {completed.error.message}"
                )
            await self._end_without_archive(transfer, reason)
            return
        async with transfer.write_lock:
            rejection, verified = await self._verified_archive(transfer, completed)
        if rejection is not None or verified is None:
            await self._end_without_archive(
                transfer, rejection or "The console log could not be verified."
            )
            return
        byte_size, sha256 = verified
        object_key = console_log_archive_object_key(transfer.resource.console_log_stream_id)
        try:
            await self._document_object_store.write_object_from_file(
                object_key, transfer.staging_path
            )
        except DocumentObjectStoreError as exc:
            log_expected_exception(
                "Console log archive transfer %s could not store the archive of stream "
                "%s (%s): %s",
                transfer.file_transfer_id,
                transfer.resource.console_log_stream_id,
                type(exc).__name__,
                exc,
            )
            await self._end_without_archive(
                transfer,
                "The console log arrived from the inference node but could not be put "
                f"into object storage: {exc} Check object storage under Configuration; "
                "the next run of this operation is archived as usual.",
            )
            return
        try:
            async with self._database_sessions() as database_session:
                await record_console_log_archive(
                    database_session,
                    transfer.resource.console_log_stream_id,
                    archive_object_key=object_key,
                    archive_byte_size=byte_size,
                    archive_sha256=sha256,
                )
                await database_session.commit()
        except Exception:
            # Nothing points at the stored object, so it goes with the staged bytes;
            # the original failure is re-raised for the payload guard to report.
            await self._delete_archive_object(transfer.resource.console_log_stream_id)
            await self._delete_staged_file(transfer)
            raise
        await self._delete_staged_file(transfer)
        logger.info(
            "Console log archive of stream %s was retrieved from inference node %s and "
            "stored at %s: %d bytes, sha256 %s",
            transfer.resource.console_log_stream_id,
            transfer.resource.inference_node_id,
            object_key,
            byte_size,
            sha256,
        )
        await self._publish_stream_state(transfer.resource.console_log_stream_id)
        await self.remove_archives_beyond_retention()

    async def _verified_archive(
        self, transfer: ConsoleLogArchiveTransfer, completed: pb.FileTransferCompleted
    ) -> tuple[str | None, tuple[int, str] | None]:
        """The operator's reason for refusing the staged bytes, or their size and digest."""
        if not transfer.complete:
            return (
                "The inference node reported this console log as sent, but its upload "
                f"was never finished: {transfer.committed_size} of the "
                f"{completed.byte_size} bytes the node reported arrived.",
                None,
            )
        try:
            byte_size, digest = await asyncio.to_thread(
                _size_and_sha256_of, transfer.staging_path
            )
        except OSError as exc:
            log_expected_exception(
                "Console log archive transfer %s staged its bytes at %s and they could "
                "not be read back (%s): %s",
                transfer.file_transfer_id,
                transfer.staging_path,
                type(exc).__name__,
                exc,
            )
            return (
                "The console log arrived but could not be read back to check the "
                f"inference node's checksum ({in_operator_words(exc)}).",
                None,
            )
        if byte_size != completed.byte_size:
            return (
                f"The inference node reported {completed.byte_size} bytes for this "
                f"console log and the control plane received {byte_size}, so it was not "
                "kept.",
                None,
            )
        if digest != completed.sha256.lower():
            return (
                "The console log that arrived does not match the inference node's "
                f"checksum (the node reported sha256 {completed.sha256}, the control "
                f"plane computed {digest}), so it was not kept.",
                None,
            )
        return None, (byte_size, digest)

    async def _end_without_archive(
        self, transfer: ConsoleLogArchiveTransfer, reason: str
    ) -> None:
        """Record why the stream has no archive, delete the staged bytes, tell viewers.

        Expected, never a defect: logged with the whole reason as a warning. Every step
        is guarded on its own, and none raises: the caller may be a ByteStream RPC.
        """
        logger.warning(
            "Console log stream %s from inference node %s has no archive (file transfer "
            "%s): %s",
            transfer.resource.console_log_stream_id,
            transfer.resource.inference_node_id,
            transfer.file_transfer_id,
            reason,
        )
        try:
            async with self._database_sessions() as database_session:
                await mark_console_log_archive_unavailable(
                    database_session, transfer.resource.console_log_stream_id, reason=reason
                )
                await database_session.commit()
        except Exception as exc:
            log_expected_exception(
                "Console log stream %s has no archive (%s), and the reason could not be "
                "recorded on its registry row (%s)",
                transfer.resource.console_log_stream_id,
                reason,
                redact_text(f"{type(exc).__name__}: {exc}"),
            )
        await self._delete_staged_file(transfer)
        await self._publish_stream_state(transfer.resource.console_log_stream_id)

    async def _delete_staged_file(self, transfer: ConsoleLogArchiveTransfer) -> None:
        try:
            await asyncio.to_thread(transfer.staging_path.unlink, True)
        except OSError as exc:
            log_expected_exception(
                "The staged console log archive %s of file transfer %s could not be "
                "deleted (%s): %s; it occupies disk until the next start deletes it",
                transfer.staging_path,
                transfer.file_transfer_id,
                type(exc).__name__,
                exc,
            )

    async def _delete_archive_object(self, console_log_stream_id: uuid.UUID) -> None:
        try:
            await self._document_object_store.delete_prefix(
                console_log_archive_prefix(console_log_stream_id)
            )
        except DocumentObjectStoreError as exc:
            log_expected_exception(
                "The console log archive of stream %s could not be deleted from object "
                "storage (%s): %s",
                console_log_stream_id,
                type(exc).__name__,
                exc,
            )

    async def _publish_stream_state(self, console_log_stream_id: uuid.UUID) -> None:
        """Every instance's subscribers learn the new state; guarded, it never raises."""
        if self._console_log_bus is None:
            return
        try:
            async with self._database_sessions() as database_session:
                state = await read_console_log_stream_state(
                    database_session, console_log_stream_id
                )
        except Exception as exc:
            log_expected_exception(
                "The new state of console log stream %s could not be read to tell its "
                "viewers (%s): %s; they read it when they open the console log again",
                console_log_stream_id,
                type(exc).__name__,
                exc,
            )
            return
        await self._console_log_bus.publish_stream_state(state)

    async def remove_archives_beyond_retention(self) -> None:
        """Delete every archive older than the newest retained ones, and clear their
        references. Guarded: a failure costs object storage, never a stored archive."""
        try:
            async with self._database_sessions() as database_session:
                beyond = await console_log_archives_beyond_newest(
                    database_session, keep=self._retention_count
                )
        except Exception as exc:
            log_expected_exception(
                "The console log archive retention sweep could not list the archives "
                "(%s): %s; the next stored archive sweeps again",
                type(exc).__name__,
                exc,
            )
            return
        for console_log_stream_id, archive_object_key in beyond:
            try:
                await self._document_object_store.delete_prefix(
                    console_log_archive_prefix(console_log_stream_id)
                )
                async with self._database_sessions() as database_session:
                    await mark_console_log_archive_unavailable(
                        database_session,
                        console_log_stream_id,
                        reason=CONSOLE_LOG_ARCHIVE_RETENTION_REASON,
                    )
                    await database_session.commit()
            except Exception as exc:
                log_expected_exception(
                    "The console log archive %s could not be removed by retention (%s): "
                    "%s; the next stored archive sweeps again",
                    archive_object_key,
                    type(exc).__name__,
                    exc,
                )
                continue
            logger.info(
                "Removed console log archive %s to keep the newest %d",
                archive_object_key,
                self._retention_count,
            )
            await self._publish_stream_state(console_log_stream_id)

    async def sweep_deadlines(self) -> None:
        for transfer in self.registry.overdue_console_log_archives(now=datetime.now(UTC)):
            await self.fail_console_log_archive(
                transfer.file_transfer_id, CONSOLE_LOG_ARCHIVE_DEADLINE_REASON
            )

    async def _sweep_forever(self) -> None:
        while True:
            await asyncio.sleep(DEADLINE_SWEEP_INTERVAL_SECONDS)
            try:
                await self.sweep_deadlines()
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                log_expected_exception(
                    "The console log archive deadline sweep failed (%s): %s; the next "
                    "sweep runs in %.0f seconds",
                    type(exc).__name__,
                    exc,
                    DEADLINE_SWEEP_INTERVAL_SECONDS,
                )

    async def start(self) -> None:
        self._sweep_task = asyncio.create_task(
            self._sweep_forever(), name="console-log-archive-deadlines"
        )

    async def aclose(self) -> None:
        """Stop the sweep and end every open archive transfer with its reason."""
        if self._sweep_task is not None:
            self._sweep_task.cancel()
            await asyncio.gather(self._sweep_task, return_exceptions=True)
            self._sweep_task = None
        for file_transfer_id in self.registry.open_console_log_archive_file_transfer_ids():
            await self.fail_console_log_archive(
                file_transfer_id,
                "The control plane restarted while this console log was being delivered, "
                "so it was not archived. The next run of this operation is archived as "
                "usual.",
            )
