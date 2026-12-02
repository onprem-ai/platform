"""`google.bytestream.ByteStream`, served beside the management service (docs/architecture/error-reports.md, "Inference node file transfer").

The inference node is the client and this is the third logical connection beside the
management stream and the inference API tunnel, so bulk bytes never delay desired state
or telemetry. There is no transport identity on either service today (both are insecure),
so the **open transfer is the capability**: a `resource_name` this backend instance minted
a `file_transfer_id` for, inside its deadline, from a node holding a management session
here. TLS/mTLS covers both services in one later change.

This module owns no state and touches no row. `Write` stages bytes for an upload the
registry holds -- an error report package or a console log archive -- and hands the two
failures that end a transfer -- the deadline and the cap -- to the failure path of the
coordinator that owns that kind: `fail_transfer` for a package,
`fail_console_log_archive` for an archive.
`Read` serves one deployment plan file from object storage for a transfer
`DeploymentPlanTransfers` holds open.
"""

import asyncio
import logging
import os
import uuid
from collections.abc import AsyncIterator, Awaitable, Callable
from datetime import UTC, datetime
from pathlib import Path
from control_plane.log_expectations import log_expected_exception

import grpc
from grpc import aio

from control_plane.deployment_plan_transfers import (
    DeploymentPlanFileResource,
    DeploymentPlanTransfers,
)
from control_plane.document_object_store import DocumentObjectStore, DocumentObjectStoreError
from control_plane.error_reports.scratch import (
    SCRATCH_DIRECTORY_MODE,
    SCRATCH_FILE_MODE,
)
from control_plane.file_transfers.domain import (
    validate_staging_directory,
    CONSOLE_LOG_ARCHIVE_DEADLINE_REASON,
    CONSOLE_LOG_ARCHIVE_MAXIMUM_BYTES,
    DEADLINE_REASON,
    FILE_TRANSFER_MAXIMUM_BYTES,
    ConsoleLogArchiveTransfer,
    InferenceNodeFileTransfer,
    parse_inference_node_upload_resource,
)
from control_plane.file_transfers.registry import FileTransferRegistry
from control_plane.inference_node_membership import (
    InferenceNodeMembership,
    authenticate_inference_node_call,
)
from onprem_ai.platform.v1 import bytestream_pb2 as bs
from onprem_ai.platform.v1 import bytestream_pb2_grpc as bs_grpc

logger = logging.getLogger("uvicorn.error")

#: The most bytes one `ReadResponse` carries: the chunk size the contract names.
READ_CHUNK_BYTES = 256 * 1024

#: `(file_transfer_id, reason)`; the coordinator marks the row, deletes the staged bytes
#: and closes the registry entry.
FailTransfer = Callable[[str, str], Awaitable[None]]
#: Either upload this server stages.
InferenceNodeUpload = InferenceNodeFileTransfer | ConsoleLogArchiveTransfer


class StagedSizeMismatch(OSError):
    """The staged file holds a different number of bytes than this plane committed.

    `staged_size` and `expected_size` are kept as attributes, not just baked into the
    message, so the operator-facing reason can be built from the two numbers alone --
    the message itself still names `staging_path` (below), which is this host's own path
    and belongs in the log line beside the reason, not inside it.
    """

    def __init__(self, staging_path: Path, staged_size: int, expected_size: int) -> None:
        self.staged_size = staged_size
        self.expected_size = expected_size
        super().__init__(
            f"The staged file {staging_path} for this file transfer holds "
            f"{staged_size} bytes, although {expected_size} bytes were already "
            "committed to it."
        )


def _append(staging_path: Path, data: bytes, expected_size: int) -> int:
    """Append one chunk after confirming the staged file still holds what this control
    plane already committed; returns the file's size afterwards. Runs off the event loop.

    A truly new transfer's first chunk creates the file. Every later chunk requires the
    file to already exist *and to be exactly `expected_size` bytes long* -- if it is not
    (deleted out from under the transfer, truncated, superseded, or otherwise), this
    raises rather than appending onto whatever is there, because `committed_size` would
    then name bytes the file does not hold and would regress below what
    `QueryWriteStatus` already promised the node; the contract guarantees that value
    never decreases.

    The staged file is a zip of an error report package -- stack traces, logs, whatever the
    inference node put in it -- lying in a temporary directory shared with whoever else has
    an account on this host, so it is created readable by this service account alone. The
    directory is `retrieve-package`'s to create and fence before the transfer is minted;
    the `mkdir` here only covers the case of it having gone missing since, which is why it
    carries the mode but does not repeat the whole fence.
    """
    if expected_size == 0:
        staging_path.parent.mkdir(parents=True, exist_ok=True, mode=SCRATCH_DIRECTORY_MODE)
        # The fence holds per write, not per creation: whatever sits at the
        # staging directory's name right now must still be a real directory
        # this service account owns, or the first chunk recreates a planted
        # one and every later byte lands in another account's hands.
        validate_staging_directory(staging_path.parent)
        descriptor = os.open(
            staging_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, SCRATCH_FILE_MODE
        )
        with os.fdopen(descriptor, "wb") as staged_file:
            # `os.open`'s mode is subject to the umask and applies only when it creates
            # the file; the `fchmod` is what settles it either way, on the descriptor
            # rather than the path so no other name for this file can be hit instead.
            os.fchmod(staged_file.fileno(), SCRATCH_FILE_MODE)
            staged_file.write(data)
            return staged_file.tell()
    # Per write, not per creation: whatever sits at the staging directory's
    # name right now must still be a real directory this service account
    # owns, or the bytes of this append land wherever a replacement points.
    validate_staging_directory(staging_path.parent)
    if not staging_path.exists():
        raise FileNotFoundError(
            f"The staged file {staging_path} for this file transfer is missing, "
            f"although {expected_size} bytes were already committed to it."
        )
    staged_size = staging_path.stat().st_size
    if staged_size != expected_size:
        raise StagedSizeMismatch(staging_path, staged_size, expected_size)
    with staging_path.open("r+b") as staged_file:
        staged_file.seek(0, 2)
        staged_file.write(data)
        return staged_file.tell()


class ByteStreamServicer(bs_grpc.ByteStreamServicer):
    def __init__(
        self,
        registry: FileTransferRegistry,
        *,
        inference_node_is_connected: Callable[[uuid.UUID], bool],
        fail_transfer: FailTransfer,
        deployment_plan_transfers: DeploymentPlanTransfers,
        document_object_store: DocumentObjectStore,
        fail_console_log_archive: FailTransfer | None = None,
        inference_node_membership: InferenceNodeMembership | None = None,
    ) -> None:
        self._registry = registry
        # Authenticates every call by the inference node certificate its connection
        # presented: a node reads and writes only its own transfers. The management
        # server refuses to serve this servicer without it; only tests that drive the
        # handlers directly leave it out.
        self.inference_node_membership = inference_node_membership
        self._inference_node_is_connected = inference_node_is_connected
        self._fail_transfer = fail_transfer
        self._fail_console_log_archive = fail_console_log_archive
        self._deployment_plan_transfers = deployment_plan_transfers
        self._document_object_store = document_object_store

    def _open_upload(self, resource_name: str) -> InferenceNodeUpload | None:
        return self._registry.by_resource_name(
            resource_name
        ) or self._registry.console_log_archive_by_resource_name(resource_name)

    def _is_still_open(self, transfer: InferenceNodeUpload) -> bool:
        if isinstance(transfer, ConsoleLogArchiveTransfer):
            return (
                self._registry.console_log_archive_by_file_transfer_id(
                    transfer.file_transfer_id
                )
                is not None
            )
        return self._registry.by_file_transfer_id(transfer.file_transfer_id) is not None

    async def _fail(self, transfer: InferenceNodeUpload, reason: str) -> None:
        """The failure path of the coordinator that owns this kind of upload."""
        if isinstance(transfer, ConsoleLogArchiveTransfer):
            if self._fail_console_log_archive is not None:
                await self._fail_console_log_archive(transfer.file_transfer_id, reason)
            else:
                self._registry.close_console_log_archive(transfer.file_transfer_id)
                await self._delete_the_staged_file(transfer)
            return
        await self._fail_transfer(transfer.file_transfer_id, reason)

    @staticmethod
    def _deadline_reason(transfer: InferenceNodeUpload) -> str:
        if isinstance(transfer, ConsoleLogArchiveTransfer):
            return CONSOLE_LOG_ARCHIVE_DEADLINE_REASON
        return DEADLINE_REASON

    @staticmethod
    def _over_the_cap_reason(transfer: InferenceNodeUpload) -> str:
        """What the operator is told about an upload past its kind's cap."""
        if isinstance(transfer, ConsoleLogArchiveTransfer):
            cap_mebibytes = CONSOLE_LOG_ARCHIVE_MAXIMUM_BYTES // (1 << 20)
            return (
                "The inference node sent more than the "
                f"{cap_mebibytes} MiB one console log archive may hold, so the transfer "
                "was stopped and nothing was kept. The whole log is still on the node."
            )
        cap_mebibytes = FILE_TRANSFER_MAXIMUM_BYTES // (1 << 20)
        return (
            "The inference node sent more than the "
            f"{cap_mebibytes} MiB one error report package may hold, so "
            "the transfer was stopped and nothing was kept."
        )

    @staticmethod
    def _byte_cap(transfer: InferenceNodeUpload) -> int:
        if isinstance(transfer, ConsoleLogArchiveTransfer):
            return CONSOLE_LOG_ARCHIVE_MAXIMUM_BYTES
        return FILE_TRANSFER_MAXIMUM_BYTES

    async def _delete_the_staged_file(self, transfer: InferenceNodeUpload) -> None:
        """Delete the bytes of a transfer that is over. Guarded: nothing depends on it."""
        try:
            await asyncio.to_thread(transfer.staging_path.unlink, True)
        except OSError as exc:
            log_expected_exception(
                "The file transfer for %r was closed while a Write was in flight and its "
                "staged file %s could not be deleted (%s): %s; it occupies disk until the "
                "next start deletes it",
                transfer.resource.resource_name,
                transfer.staging_path,
                type(exc).__name__,
                exc,
            )

    async def _authenticate(
        self, context: aio.ServicerContext
    ) -> tuple[uuid.UUID | None, uuid.UUID | None]:
        """The node the call's certificate names, before anything is looked up; a
        connection without a valid certificate, or of a removed node, is refused."""
        if self.inference_node_membership is None:
            return None, None
        return await authenticate_inference_node_call(
            self.inference_node_membership, context, None
        )

    async def _require_own_transfer(
        self,
        context: aio.ServicerContext,
        authenticated_inference_node_id: uuid.UUID | None,
        transfer_inference_node_id: uuid.UUID,
    ) -> None:
        """A node reads and writes only its own transfers: the transfer's node must be the
        certificate's (or the registration an operator confirmed it to be)."""
        if (
            self.inference_node_membership is None
            or authenticated_inference_node_id == transfer_inference_node_id
        ):
            return
        await authenticate_inference_node_call(
            self.inference_node_membership, context, transfer_inference_node_id
        )

    async def _require_transfer(
        self, resource_name: str, context: aio.ServicerContext
    ) -> InferenceNodeUpload:
        authenticated_inference_node_id, _named = await self._authenticate(context)
        try:
            parse_inference_node_upload_resource(resource_name)
        except ValueError as malformed:
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, str(malformed))
        transfer = self._open_upload(resource_name)
        if transfer is None:
            await context.abort(
                grpc.StatusCode.NOT_FOUND,
                f"No file transfer is open for {resource_name!r} on this control-plane "
                "backend instance. It accepts only the transfer it asked an inference "
                "node for, on the connection that node holds here, and only until that "
                "transfer's deadline.",
            )
        await self._require_own_transfer(
            context, authenticated_inference_node_id, transfer.resource.inference_node_id
        )
        if transfer.deadline <= datetime.now(UTC):
            deadline_reason = self._deadline_reason(transfer)
            await self._fail(transfer, deadline_reason)
            await context.abort(
                grpc.StatusCode.DEADLINE_EXCEEDED,
                f"The file transfer for {resource_name!r} passed its deadline of "
                f"{transfer.deadline.isoformat()} and was closed. {deadline_reason}",
            )
        if not self._inference_node_is_connected(transfer.resource.inference_node_id):
            await context.abort(
                grpc.StatusCode.PERMISSION_DENIED,
                f"Inference node {transfer.resource.inference_node_id} has no open "
                "connection to this control-plane backend instance, so it cannot send a "
                "file to it. The transfer stays open until its deadline; the node may "
                "reconnect and send it then.",
            )
        return transfer

    async def Write(
        self,
        request_iterator: AsyncIterator[bs.WriteRequest],
        context: aio.ServicerContext,
    ) -> bs.WriteResponse:
        transfer: InferenceNodeUpload | None = None
        lock_held = False
        try:
            async for request in request_iterator:
                if transfer is None:
                    transfer = await self._require_transfer(request.resource_name, context)
                    if transfer.complete:
                        await context.abort(
                            grpc.StatusCode.FAILED_PRECONDITION,
                            f"The file transfer for {transfer.resource.resource_name!r} "
                            f"already completed with {transfer.committed_size} bytes "
                            "committed; it does not accept a further Write.",
                        )
                    if transfer.write_lock.locked():
                        await context.abort(
                            grpc.StatusCode.FAILED_PRECONDITION,
                            "Another Write for "
                            f"{transfer.resource.resource_name!r} is already in progress at "
                            f"committed offset {transfer.committed_size}; this Write's "
                            f"write_offset {request.write_offset} was refused rather than "
                            "risk corrupting the staged bytes. Wait for the other Write to "
                            "finish, or QueryWriteStatus, before retrying.",
                        )
                    await transfer.write_lock.acquire()
                    lock_held = True
                elif (
                    request.resource_name
                    and request.resource_name != transfer.resource.resource_name
                ):
                    await context.abort(
                        grpc.StatusCode.INVALID_ARGUMENT,
                        f"This Write began for {transfer.resource.resource_name!r} and "
                        f"then named {request.resource_name!r}; one Write carries one "
                        "resource.",
                    )
                if not self._is_still_open(transfer):
                    # Every request checks, an empty finish_write included: a
                    # transfer this backend instance closed (superseded by a
                    # newer retrieval, failed, or its deadline passed) must
                    # not be marked complete by a Write that carries no bytes
                    # -- the node would believe an upload finished that this
                    # control plane discarded.
                    await self._delete_the_staged_file(transfer)
                    await context.abort(
                        grpc.StatusCode.NOT_FOUND,
                        f"The file transfer for {transfer.resource.resource_name!r} "
                        "was closed by this control-plane backend instance while "
                        "this Write was in flight (superseded by a newer retrieval, "
                        "failed, or its deadline passed); the bytes just written "
                        "were discarded with it.",
                    )
                if request.write_offset != transfer.committed_size:
                    await context.abort(
                        grpc.StatusCode.INVALID_ARGUMENT,
                        f"write_offset {request.write_offset} does not continue "
                        f"{transfer.resource.resource_name!r}, of which this control "
                        f"plane "
                        f"has committed {transfer.committed_size} bytes. Resume from the "
                        "committed size QueryWriteStatus reports.",
                    )
                if request.data:
                    if (
                        transfer.committed_size + len(request.data)
                        > self._byte_cap(transfer)
                    ):
                        reason = self._over_the_cap_reason(transfer)
                        await self._fail(transfer, reason)
                        await context.abort(grpc.StatusCode.RESOURCE_EXHAUSTED, reason)
                    expected_size = transfer.committed_size
                    try:
                        new_size = await asyncio.to_thread(
                            _append, transfer.staging_path, request.data, expected_size
                        )
                    except (FileNotFoundError, StagedSizeMismatch) as unusable:
                        # The staging path is this host's own, not the operator's, and
                        # not theirs to quote in a ticket; it is logged beside the
                        # reason instead of inside it (CLAUDE.md error transparency),
                        # the same pattern as the coordinator's `in_operator_words`.
                        log_expected_exception(
                            "File transfer %s could not append to the staged file at "
                            "%s (%s): %s",
                            transfer.file_transfer_id,
                            transfer.staging_path,
                            type(unusable).__name__,
                            unusable,
                        )
                        if isinstance(unusable, StagedSizeMismatch):
                            reason = (
                                f"The staged file for file transfer "
                                f"{transfer.file_transfer_id} holds "
                                f"{unusable.staged_size} bytes, although this control "
                                f"plane had already committed {unusable.expected_size} "
                                "bytes to it. The transfer was stopped rather than let "
                                "the committed size go backwards."
                            )
                        else:
                            reason = (
                                f"The staged file for file transfer "
                                f"{transfer.file_transfer_id} no longer exists, "
                                f"although this control plane had already committed "
                                f"{expected_size} bytes to it. The transfer was stopped "
                                "rather than silently restart it from zero."
                            )
                        await self._fail(transfer, reason)
                        await context.abort(grpc.StatusCode.NOT_FOUND, reason)
                    except OSError as unusable:
                        # The staging surface itself refused: disk full, a
                        # permission the fence did not predict, a fenced
                        # directory replaced under the transfer. The operator
                        # gets the whole reason; the path stays in the log.
                        log_expected_exception(
                            "File transfer %s could not append to the staged file at "
                            "%s (%s): %s",
                            transfer.file_transfer_id,
                            transfer.staging_path,
                            type(unusable).__name__,
                            unusable,
                        )
                        reason = (
                            f"The file transfer {transfer.file_transfer_id} of "
                            f"{transfer.resource.resource_name!r} could not stage its "
                            f"bytes on this control plane ({type(unusable).__name__}); "
                            "the transfer was stopped. Retry the retrieval; if it keeps "
                            "failing, the control plane's host is out of disk or its "
                            "staging directory was tampered with."
                        )
                        await self._fail(transfer, reason)
                        await context.abort(
                            grpc.StatusCode.RESOURCE_EXHAUSTED, reason
                        )

                        await context.abort(
                            grpc.StatusCode.NOT_FOUND,
                            f"The file transfer for {transfer.resource.resource_name!r} "
                            "was closed by this control-plane backend instance while "
                            "this Write was in flight (superseded by a newer retrieval, "
                            "failed, or its deadline passed); the bytes just written "
                            "were discarded with it.",
                        )
                    transfer.committed_size = new_size
                if request.finish_write:
                    transfer.complete = True
                    logger.info(
                        "Inference node file transfer %s received %d bytes for %s",
                        transfer.file_transfer_id,
                        transfer.committed_size,
                        transfer.resource.resource_name,
                    )
                    break
            if transfer is None:
                await context.abort(
                    grpc.StatusCode.INVALID_ARGUMENT,
                    "A Write must carry at least one request naming its resource_name.",
                )
            return bs.WriteResponse(committed_size=transfer.committed_size)
        finally:
            if lock_held and transfer is not None:
                transfer.write_lock.release()

    async def QueryWriteStatus(
        self, request: bs.QueryWriteStatusRequest, context: aio.ServicerContext
    ) -> bs.QueryWriteStatusResponse:
        transfer = await self._require_transfer(request.resource_name, context)
        return bs.QueryWriteStatusResponse(
            committed_size=transfer.committed_size, complete=transfer.complete
        )

    async def Read(
        self, request: bs.ReadRequest, context: aio.ServicerContext
    ) -> AsyncIterator[bs.ReadResponse]:
        """One deployment plan file, from `read_offset`, in chunks.

        Authorized exactly as an upload is: a transfer for this resource is open on this
        backend instance, inside its deadline, and the node the resource names holds its
        connection here. The file is read from object storage a chunk at a time and
        never beyond the size the plan's file index recorded.
        """
        authenticated_inference_node_id, _named = await self._authenticate(context)
        try:
            DeploymentPlanFileResource.parse(request.resource_name)
        except ValueError as malformed:
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, str(malformed))
        transfer = self._deployment_plan_transfers.open_transfer(request.resource_name)
        if transfer is None:
            await context.abort(
                grpc.StatusCode.NOT_FOUND,
                f"No file transfer is open for {request.resource_name!r} on this "
                "control-plane backend instance. It serves only the deployment plan files "
                "it asked an inference node to fetch, on the connection that node holds "
                "here, and only until that transfer's deadline.",
            )
        await self._require_own_transfer(
            context, authenticated_inference_node_id, transfer.resource.inference_node_id
        )
        if not self._inference_node_is_connected(transfer.resource.inference_node_id):
            await context.abort(
                grpc.StatusCode.PERMISSION_DENIED,
                f"Inference node {transfer.resource.inference_node_id} has no open "
                "connection to this control-plane backend instance, so it cannot fetch a "
                "file from it.",
            )
        if request.read_offset < 0 or request.read_offset > transfer.size_bytes:
            await context.abort(
                grpc.StatusCode.OUT_OF_RANGE,
                f"read_offset {request.read_offset} is outside {request.resource_name!r}, "
                f"which is {transfer.size_bytes} bytes long.",
            )
        if request.read_limit < 0:
            await context.abort(
                grpc.StatusCode.INVALID_ARGUMENT,
                f"read_limit {request.read_limit} is negative; zero reads to the end.",
            )
        end = transfer.size_bytes
        if request.read_limit:
            end = min(end, request.read_offset + request.read_limit)
        offset = request.read_offset
        while offset < end:
            length = min(READ_CHUNK_BYTES, end - offset)
            try:
                data = await self._document_object_store.read_object_range(
                    transfer.resource.object_key, offset, length
                )
            except DocumentObjectStoreError as unreadable:
                await context.abort(grpc.StatusCode.UNAVAILABLE, str(unreadable))
            if len(data) != length:
                await context.abort(
                    grpc.StatusCode.DATA_LOSS,
                    f"The stored copy of {request.resource_name!r} ended after "
                    f"{offset + len(data)} bytes, although its plan records "
                    f"{transfer.size_bytes}; the inference node keeps nothing that "
                    "differs, and deploying the inference service again stores the plan "
                    "anew.",
                )
            yield bs.ReadResponse(data=data)
            offset += length
