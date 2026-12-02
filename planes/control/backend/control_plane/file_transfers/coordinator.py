"""Minting, completing and expiring inference node file transfers (docs/architecture/error-reports.md, "Retrieving a package").

One coordinator per control-plane backend instance. It owns the registry of open
transfers, the staged transfer files under the operating system's temporary directory,
and every transition of the error report row that a transfer causes. What a transfer
delivers ends in object storage, so no instance keeps a package of its own. The
ByteStream server holds no state and edits no row; it calls `fail_transfer` here.
"""

import asyncio
import hashlib
import json
import logging
import time
import uuid
from collections.abc import Collection
from datetime import UTC, datetime, timedelta
from pathlib import Path

import uuid6
from google.protobuf.timestamp_pb2 import Timestamp
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.error_reports.domain import PackageState
from control_plane.error_reports.scratch import (
    remove_scratch_directory,
    scratch_directory_for,
)
from control_plane.error_reports.seed import evict_error_report_packages_over_cap
from control_plane.error_reports.store import (
    next_package_to_retrieve,
    claim_package_for_retrieval,
    get_error_report_record,
    interrupted_retrievals_started_before,
    mark_evicted,
    mark_retrieval_failed,
    mark_retrieved,
    mark_retrieving,
)
from control_plane.file_transfers.domain import (
    DEADLINE_REASON,
    DEADLINE_SWEEP_INTERVAL_SECONDS,
    FILE_TRANSFER_DEADLINE_SECONDS,
    RETRIEVED_FROM_PARTIAL_PREFIX,
    FileTransferResource,
    InferenceNodeFileTransfer,
    create_staging_root,
    staging_root,
)
from control_plane.file_transfers.operator_words import in_operator_words
from control_plane.file_transfers.registry import FileTransferRegistry
from control_plane.file_transfers.unpack import (
    PackageRejected,
    UnpackedPackage,
    unpack_error_report_package,
)
from control_plane.package_store import PackageStore, PackageStoreError
from control_plane.redaction import redact_text
from control_plane.log_expectations import log_expected_exception
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")

#: The node's own code for "the package I was asked for is no longer here".
PACKAGE_EVICTED_CODE = "error-report-package-evicted"
#: The states a package on an inference node can be asked for in (error-reports.md, "Retrieving a package"). A
#: partially collected package is often the one an operator most needs to read.
RETRIEVABLE_PACKAGE_STATES = (PackageState.AVAILABLE, PackageState.PARTIAL)
#: What a file with no description in the package's manifest is shown as.
UNDESCRIBED_FILE = (
    "The inference node's manifest did not describe this file; it is in the package as "
    "the node wrote it."
)
#: What an operator is told about a retrieval whose control-plane backend instance is
#: gone: nothing is bringing the package any more, and the row says so instead of saying
#: it is on its way for ever.
INTERRUPTED_RETRIEVAL_REASON = (
    "Retrieval from the inference node was interrupted and timed out; the package is "
    "still on the node and retrieving it again is safe."
)


def _sha256_of(path: Path) -> str:
    """The digest of the whole staged file. Blocking; run it off the event loop."""
    digest = hashlib.sha256()
    with path.open("rb") as staged_file:
        while chunk := staged_file.read(1 << 20):
            digest.update(chunk)
    return digest.hexdigest()


def _described_by_the_node(package_path: Path) -> dict[str, str]:
    """`{path: description}` from the package's own `manifest.json`, or empty.

    Read out of the scratch directory the package was unpacked into, before its files are
    stored. The manifest is the `ErrorReport` in the protobuf JSON mapping (spec section
    6), so its keys are camelCase; a manifest written with `preserving_proto_field_name`
    is read too, because that is one setting away and a package is not the place to be
    strict. A manifest that cannot be read costs the descriptions and nothing else.
    """
    manifest_path = package_path / "manifest.json"
    try:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        package_files = manifest.get("packageFiles") or manifest.get("package_files") or []
        return {
            entry["path"]: entry.get("description", "")
            for entry in package_files
            if entry.get("path")
        }
    except (OSError, ValueError, KeyError, TypeError) as exc:
        logger.warning(
            "The error report package at %s has no readable manifest (%s): %s; its files "
            "are listed without the inference node's descriptions",
            manifest_path,
            type(exc).__name__,
            exc,
        )
        return {}


def _package_files_of(unpacked: UnpackedPackage) -> list[dict]:
    """`[{path, byte_size, description}]` for the row, from the package's own manifest.

    Every file that arrived is listed, described or not: a package file nobody can see is
    a package file nobody will look at.
    """
    described = _described_by_the_node(unpacked.package_path)
    return [
        {
            "path": relative_path,
            "byte_size": (unpacked.package_path / relative_path).stat().st_size,
            # The manifest is the inference node's own text and can carry a secret exactly
            # as its error messages can (CLAUDE.md error transparency): redact before it
            # reaches the row, keeping every character that is not the secret.
            "description": (
                redact_text(description)
                if (description := described.get(relative_path))
                else UNDESCRIBED_FILE
            ),
        }
        for relative_path in unpacked.package_file_paths
    ]


class FileTransferCoordinator:
    def __init__(
        self,
        database_sessions: async_sessionmaker[AsyncSession],
        *,
        package_store: PackageStore,
        registry: FileTransferRegistry | None = None,
        deadline_seconds: float = FILE_TRANSFER_DEADLINE_SECONDS,
    ) -> None:
        self._database_sessions = database_sessions
        # Required, not defaulted: there is no build of this control plane that transfers
        # packages without a package store, and a default would be a compatibility shim.
        self._package_store = package_store
        self.registry = registry if registry is not None else FileTransferRegistry()
        self._deadline_seconds = deadline_seconds
        self._sweep_task: asyncio.Task[None] | None = None

    async def request_next_error_report_package(
        self, inference_node_id: uuid.UUID
    ) -> pb.FileTransferRequest | None:
        """Open the transfer of the node's next package (``next_package_to_retrieve``) in
        a transaction of its own, committed before the caller sends the request; None
        when there is nothing to retrieve, or when another control-plane backend instance
        claimed the package first."""
        async with self._database_sessions() as database_session:
            error_report_id = await next_package_to_retrieve(database_session, inference_node_id)
            if error_report_id is None:
                return None
            try:
                file_transfer_request = await self.request_error_report_package(
                    database_session,
                    inference_node_id=inference_node_id,
                    error_report_id=error_report_id,
                    one_retrieval_per_inference_node=True,
                )
            except ValueError as exc:
                # The claim lost a race: another instance or the button took this package,
                # or another of the node's packages, between the read and the claim. That
                # retrieval goes on; nothing to do.
                logger.info(
                    "Error report package %s of inference node %s was not retrieved "
                    "automatically: %s",
                    error_report_id,
                    inference_node_id,
                    exc,
                )
                return None
            try:
                await database_session.commit()
            except Exception as exc:
                self.registry.close(file_transfer_request.file_transfer_id)
                raise RuntimeError(
                    "Could not commit the automatic retrieval of error report package "
                    f"{error_report_id} from inference node {inference_node_id} "
                    f"({type(exc).__name__}): {exc}"
                ) from exc
            return file_transfer_request

    async def request_error_report_package(
        self,
        database_session: AsyncSession,
        *,
        inference_node_id: uuid.UUID,
        error_report_id: str,
        one_retrieval_per_inference_node: bool = False,
    ) -> pb.FileTransferRequest:
        """Open one transfer and build the message the node will be sent.

        ``one_retrieval_per_inference_node`` is the automatic retrieval's rule: the claim
        is lost while another of the node's packages is on its way. An operator's request
        for one package is not held back by it.

        The caller owns the transaction: it marks the row RETRIEVING through this call and
        commits, then hands the message to the node's management stream. Minting before
        sending is what makes the upload acceptable -- the ByteStream server refuses a
        resource no transfer is open for. What the node said about its own package is
        copied onto the transfer here, while the row still says it.
        """
        collected = await get_error_report_record(database_session, error_report_id)
        if collected is None:
            raise LookupError(f"There is no error report {error_report_id}.")
        # `retrieve-package` refuses these with a 409 of its own, in an operator's words.
        # Stated again here because the coordinator is callable without that command in
        # front of it, and minting a transfer for a package that is already on its way --
        # or already here -- supersedes the transfer that is bringing it.
        if collected.package_state not in RETRIEVABLE_PACKAGE_STATES:
            raise ValueError(
                f"Error report package {error_report_id} is "
                f"{collected.package_state.value} and only a package an inference node "
                f"holds as "
                f"{' or '.join(state.value for state in RETRIEVABLE_PACKAGE_STATES)} can "
                "be retrieved from it."
            )
        # The claim is the atomic gate: this row becomes RETRIEVING only if it
        # is still in a retrievable state, in one UPDATE whose WHERE carries
        # the whole check -- so of two concurrent requests for the same
        # package, exactly one mints a transfer. The state check above is the
        # operator's refusal for a row that was never retrievable; this is the
        # race fence for a row that stopped being so between the read and now.
        claim_won = await claim_package_for_retrieval(
            database_session,
            error_report_id,
            retrieval_started_at=datetime.now(UTC),
            retrievable_states=RETRIEVABLE_PACKAGE_STATES,
            only_when_none_retrieving_on=(
                inference_node_id if one_retrieval_per_inference_node else None
            ),
        )
        if not claim_won:
            current = await get_error_report_record(database_session, error_report_id)
            current_state = (
                current.package_state.value if current is not None else "gone"
            )
            raise ValueError(
                f"Error report package {error_report_id} is {current_state} and "
                "another retrieval of it, or of another package of inference node "
                f"{inference_node_id}, is already in flight; only one transfer may bring "
                "a package at a time"
            )
        resource = FileTransferResource.of_error_report_package(
            inference_node_id=inference_node_id, error_report_id=error_report_id
        )
        file_transfer_id = str(uuid6.uuid7())
        # The ByteStream server writes into this directory the moment the node starts
        # uploading, so it exists, and is fenced, before a transfer is minted: a transfer
        # whose bytes cannot be staged safely must not be minted at all. Raises with the
        # directory and the whole reason.
        staging_directory = await create_staging_root()
        transfer = await self.registry.open(
            file_transfer_id=file_transfer_id,
            resource=resource,
            staging_directory=staging_directory,
            deadline_seconds=self._deadline_seconds,
            collected_package_state=collected.package_state,
            collected_package_state_reason=collected.package_state_reason,
        )
        deadline = Timestamp()
        deadline.FromDatetime(transfer.deadline)
        logger.info(
            "Asking inference node %s for error report package %s as file transfer %s "
            "(deadline %s)",
            inference_node_id,
            error_report_id,
            file_transfer_id,
            transfer.deadline.isoformat(),
        )
        return pb.FileTransferRequest(
            file_transfer_id=file_transfer_id,
            direction=pb.FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE,
            resource_name=resource.resource_name,
            deadline=deadline,
        )

    async def fail_transfer(self, file_transfer_id: str, reason: str) -> None:
        """Close one transfer, delete its staged bytes, and tell the operator why.

        The one failure path: the ByteStream server calls it for a deadline that passed
        mid-upload and for a package larger than the cap, the deadline sweep calls it for
        a transfer nobody finished, `aclose` calls it for what is open at shutdown, and
        `retrieve-package` calls it when the node's stream ended before the request could
        be sent. The row returns to what the node's own package was -- AVAILABLE or
        PARTIAL -- carrying `reason` (error-reports.md, "Retrieving a package"). It must be idempotent: the deadline path
        is reachable from both `QueryWriteStatus` and a retried `Write`, so a second call
        for an already-closed transfer is expected.

        No exception ever escapes: the caller may be the ByteStream servicer mid-RPC, and
        an exception there would replace its clean status with an opaque UNKNOWN. The row
        is updated first, in its own committed transaction, so an operator sees why the
        retrieval failed even if the registry or the staged file can no longer be touched
        cleanly; only then is the registry entry closed (closing it earlier and failing
        afterwards would leave the row stuck in RETRIEVING with no registry entry to retry
        or fail again -- unrecoverable). Each step is guarded on its own and logs the
        complete, redacted reason rather than swallowing it.
        """
        transfer = self.registry.by_file_transfer_id(file_transfer_id)
        if transfer is None:
            logger.debug(
                "File transfer %s was already closed when it was failed with: %s",
                file_transfer_id,
                reason,
            )
            return
        try:
            async with self._database_sessions() as database_session:
                await mark_retrieval_failed(
                    database_session,
                    transfer.resource.error_report_id,
                    reason=reason,
                    collected_package_state=transfer.collected_package_state,
                    collected_package_state_reason=transfer.collected_package_state_reason,
                )
                await database_session.commit()
        except Exception as exc:
            detail = redact_text(f"{type(exc).__name__}: {exc}")
            log_expected_exception(
                "File transfer %s failed (%s), but the error report row for %s could not "
                "be updated: %s",
                file_transfer_id,
                reason,
                transfer.resource.error_report_id,
                detail,
            )
        self.registry.close(file_transfer_id)
        await self._delete_staged_file(transfer, occasion=f"failed: {reason}")
        logger.warning("File transfer %s failed: %s", file_transfer_id, reason)

    async def _delete_staged_file(
        self, transfer: InferenceNodeFileTransfer, *, occasion: str
    ) -> None:
        """Delete what a finished transfer staged. Guarded: nothing depends on it.

        Staged bytes are not counted against the package cap, so a file left here costs
        disk until `remove_stale_staged_file_transfers` deletes it at the next start --
        which is a great deal better than an exception on a path whose caller may be a
        ByteStream RPC or an already-committed row.
        """
        try:
            await asyncio.to_thread(transfer.staging_path.unlink, True)
        except OSError as exc:
            detail = redact_text(f"{type(exc).__name__}: {exc}")
            log_expected_exception(
                "File transfer %s %s, but its staged file %s could not be deleted (%s); "
                "it occupies disk until the next start deletes it",
                transfer.file_transfer_id,
                occasion,
                transfer.staging_path,
                detail,
            )

    async def complete_file_transfer(
        self, inference_node_id: uuid.UUID, completed: pb.FileTransferCompleted
    ) -> bool:
        """One `FileTransferCompleted` from an inference node (error-reports.md, "Retrieving a package").

        True when the package was retrieved and stored; False when the transfer failed and
        the row went back to the node's keeping (or was found evicted). The caller asks for
        the node's next package only after a success: after a failure the next package
        would be this one again, uploaded again and again.

        Raises `ValueError` for a completion this control plane cannot attribute -- an
        unknown `file_transfer_id`, or one minted for a different inference node -- so the
        management stream's unprocessable-payload path records it as an error report
        naming the node and what it sent. There is no answer on the wire for a completion:
        the node has said its piece, and what this plane makes of it ends on the row.
        """
        transfer = self.registry.by_file_transfer_id(completed.file_transfer_id)
        if transfer is None:
            raise ValueError(
                f"Inference node {inference_node_id} completed file transfer "
                f"{completed.file_transfer_id} for {completed.resource_name!r}, which this "
                "control-plane backend instance did not ask for or has already closed. A "
                "transfer belongs to the backend instance that holds the node's connection "
                "to the control plane and staged its bytes; nothing here can finish one "
                "another instance started, and the transfer's own deadline returns the "
                "error report package to the node's keeping."
            )
        if transfer.resource.inference_node_id != inference_node_id:
            raise ValueError(
                f"Inference node {inference_node_id} completed file transfer "
                f"{completed.file_transfer_id}, which was asked of inference node "
                f"{transfer.resource.inference_node_id}."
            )
        if completed.HasField("error"):
            await self._fail_from_node(transfer, completed.error)
            return False
        return await self._accept(transfer, completed)

    async def _accept(
        self, transfer: InferenceNodeFileTransfer, completed: pb.FileTransferCompleted
    ) -> bool:
        """Verify the staged bytes, unpack them into scratch, store them, and record them.

        The transfer is claimed -- taken out of the registry -- before a single byte is
        read. Verifying and unpacking a package can take longer than the deadline has
        left, and a sweep that failed this transfer halfway through would return the row
        to the inference node while the package sits in object storage, pointed at by no
        row and counted by no cap sweep. From the claim on, this method is the only thing
        that can end the transfer, so its own failures write the row directly (`_reject`)
        instead of through `fail_transfer`.

        Nothing of the package is left on this instance's disk whichever way it ends: the
        scratch directory it was unpacked into and the staged transfer file both go.
        """
        self.registry.close(transfer.file_transfer_id)
        scratch_path = scratch_directory_for(transfer.resource.error_report_id)
        # The write lock, not the registry, is what a `Write` still in flight holds: a
        # node retrying its upload must not be interleaving bytes into the file being
        # hashed. Held for the verification and the unpacking, and for nothing else.
        async with transfer.write_lock:
            rejection, unpacked = await self._verified_package(
                transfer, completed, scratch_path
            )
        if rejection is not None or unpacked is None:
            await remove_scratch_directory(transfer.resource.error_report_id)
            await self._reject(transfer, rejection or "The package could not be verified.")
            return False
        recorded = False
        try:
            package_files = await asyncio.to_thread(_package_files_of, unpacked)
            stored_reason = await self._store_unpacked_package(transfer, unpacked)
            if stored_reason is not None:
                await self._reject(transfer, stored_reason)
                return False
            package_state_reason = (
                f"{RETRIEVED_FROM_PARTIAL_PREFIX}{transfer.collected_package_state_reason}"
                if transfer.collected_package_state is PackageState.PARTIAL
                and transfer.collected_package_state_reason
                else None
            )
            async with self._database_sessions() as database_session:
                await mark_retrieved(
                    database_session,
                    transfer.resource.error_report_id,
                    package_size_bytes=unpacked.package_size_bytes,
                    package_files=package_files,
                    retrieved_at=datetime.now(UTC),
                    package_state_reason=package_state_reason,
                )
                await database_session.commit()
                recorded = True
        except Exception:
            # The row was never written, so nothing points at what is now in object
            # storage: the row is still RETRIEVING, `reconcile_interrupted_retrievals`
            # returns it to the inference node's keeping, and from there no cap sweep
            # would ever count these package files. They go with the staged bytes.
            if not recorded:
                await self._remove_what_was_stored(transfer.resource.error_report_id)
                await self._delete_staged_file(
                    transfer, occasion="could not be recorded on its error report"
                )
            raise
        finally:
            # Whichever way this ended, the scratch the package was unpacked into is not
            # something a later run comes back for: its files are in object storage or
            # they are nowhere.
            await remove_scratch_directory(transfer.resource.error_report_id)
        await self._delete_staged_file(
            transfer, occasion="delivered its error report package"
        )
        logger.info(
            "Error report package %s was retrieved from inference node %s and stored: "
            "%d bytes in %d package file(s)",
            transfer.resource.error_report_id,
            transfer.resource.inference_node_id,
            unpacked.package_size_bytes,
            len(package_files),
        )
        # The copy counts against this plane's cap from now on (error-reports.md, "Retrieving a package").
        await evict_error_report_packages_over_cap(
            self._database_sessions,
            package_store=self._package_store,
            occasion=(
                f"after error report package {transfer.resource.error_report_id} was "
                "retrieved from an inference node"
            ),
        )
        return True

    async def _verified_package(
        self,
        transfer: InferenceNodeFileTransfer,
        completed: pb.FileTransferCompleted,
        destination: Path,
    ) -> tuple[str | None, UnpackedPackage | None]:
        """Everything that must be true of the bytes before a row may point at them.

        Returns the operator's reason for refusing them, or the unpacked package. Nothing
        here touches a row: the caller owns that, once, whichever way this ends.
        """
        if not transfer.complete:
            return (
                f"The inference node reported this error report package as sent, but its "
                f"upload was never finished: this control plane committed "
                f"{transfer.committed_size} of the {completed.byte_size} bytes the node "
                "reported and never received the end of the stream.",
                None,
            )
        try:
            staged_size = await asyncio.to_thread(
                lambda: transfer.staging_path.stat().st_size
            )
        except OSError as exc:
            # The path is this host's, not the operator's: they cannot act on it and it
            # is not theirs to quote. The file transfer id is what they can quote, and
            # the path is in the log line, where an engineer with a shell here reads it.
            log_expected_exception(
                "File transfer %s staged its bytes at %s and they could not be measured "
                "(%s): %s",
                transfer.file_transfer_id,
                transfer.staging_path,
                type(exc).__name__,
                exc,
            )
            return (
                f"The inference node reported the error report package as sent, but this "
                f"control plane holds no bytes for file transfer "
                f"{transfer.file_transfer_id} ({in_operator_words(exc)}).",
                None,
            )
        if staged_size != completed.byte_size:
            return (
                f"The inference node reported {completed.byte_size} bytes for this error "
                f"report package and this control plane received {staged_size}.",
                None,
            )
        try:
            digest = await asyncio.to_thread(_sha256_of, transfer.staging_path)
        except OSError as exc:
            log_expected_exception(
                "The bytes file transfer %s staged at %s could not be read back (%s): %s",
                transfer.file_transfer_id,
                transfer.staging_path,
                type(exc).__name__,
                exc,
            )
            return (
                f"The error report package that arrived for file transfer "
                f"{transfer.file_transfer_id} could not be read back to check the "
                f"inference node's checksum ({in_operator_words(exc)}).",
                None,
            )
        if digest != completed.sha256.lower():
            return (
                "The error report package that arrived does not match the inference "
                f"node's checksum: the node reported sha256 {completed.sha256} and this "
                f"control plane computed {digest}. Nothing was kept.",
                None,
            )
        try:
            return None, await asyncio.to_thread(
                unpack_error_report_package, transfer.staging_path, destination
            )
        except (PackageRejected, OSError) as exc:
            log_expected_exception(
                "File transfer %s could not unpack the error report package it staged at "
                "%s into %s (%s): %s",
                transfer.file_transfer_id,
                transfer.staging_path,
                destination,
                type(exc).__name__,
                exc,
            )
            return (
                f"The error report package that arrived for file transfer "
                f"{transfer.file_transfer_id} could not be unpacked "
                f"({in_operator_words(exc)}).",
                None,
            )

    async def _store_unpacked_package(
        self, transfer: InferenceNodeFileTransfer, unpacked: UnpackedPackage
    ) -> str | None:
        """Put every file of the unpacked package in object storage; the reason it could
        not be, or `None`.

        A package that cannot be stored is not half-recorded: the row goes back to the
        inference node's keeping with the object storage reason, and the node's own copy
        is still there to be retrieved again (`_reject`). What was already stored goes
        with it -- once the row says INFERENCE_NODE, no eviction sweep of this plane ever
        looks at those package files again, so leaving them would leave them for good.
        """
        for relative_path in unpacked.package_file_paths:
            try:
                await self._package_store.put_file(
                    transfer.resource.error_report_id,
                    relative_path,
                    unpacked.package_path / relative_path,
                )
            except PackageStoreError as exc:
                log_expected_exception(
                    "File transfer %s could not store the error report package it "
                    "unpacked: %s",
                    transfer.file_transfer_id,
                    exc,
                )
                await self._remove_what_was_stored(transfer.resource.error_report_id)
                return (
                    "The error report package arrived from the inference node but could "
                    f"not be put into object storage: {exc}"
                )
        return None

    async def _remove_what_was_stored(self, error_report_id: str) -> None:
        """Take back the package files a retrieval stored before it failed.

        Guarded, and that is not a swallowed failure: the retrieval has already failed for
        its own reason, which is what the operator is told, and there is no outcome left
        for a failure here to change. What it costs is object storage occupied by files no
        row names, and the complete reason is logged so an engineer can see it happening.
        """
        try:
            await self._package_store.delete_package(error_report_id)
        except PackageStoreError as exc:
            log_expected_exception(
                "The error report package files stored for %s before its retrieval failed "
                "could not be deleted from object storage (%s): %s; they occupy the store "
                "until this error report is retrieved again",
                error_report_id,
                type(exc).__name__,
                exc,
            )

    async def _reject(self, transfer: InferenceNodeFileTransfer, reason: str) -> None:
        """`fail_transfer` for a transfer this coordinator has already claimed.

        Same order, same guarantees: the row first, in its own committed transaction, so
        an operator learns why even if the staged file can no longer be touched; then the
        bytes. The registry entry is already gone -- the claim in `_accept` took it --
        which is why this cannot go through `fail_transfer`, whose first act is to look
        the transfer up and return when it is not there.
        """
        try:
            async with self._database_sessions() as database_session:
                await mark_retrieval_failed(
                    database_session,
                    transfer.resource.error_report_id,
                    reason=reason,
                    collected_package_state=transfer.collected_package_state,
                    collected_package_state_reason=transfer.collected_package_state_reason,
                )
                await database_session.commit()
        except Exception as exc:
            detail = redact_text(f"{type(exc).__name__}: {exc}")
            log_expected_exception(
                "File transfer %s failed (%s), but the error report row for %s could not "
                "be updated: %s; the deadline sweep returns it to the inference node",
                transfer.file_transfer_id,
                reason,
                transfer.resource.error_report_id,
                detail,
            )
        await self._delete_staged_file(transfer, occasion=f"failed: {reason}")
        logger.warning("File transfer %s failed: %s", transfer.file_transfer_id, reason)

    async def fail_transfer_for_evicted_package(
        self,
        *,
        inference_node_id: uuid.UUID,
        error_report_id: str,
        reason: str,
    ) -> None:
        """The inference node deleted a package this instance is retrieving (error-reports.md, "Retrieving a package").

        A node says its package is gone in two ways, and either may arrive first: the
        `FileTransferCompleted.error` answering the request, and its own error report
        re-sent with `package_state = EVICTED`. The report reaches the ingest, which is
        persistence and cannot end a transfer, so the management service hands it here.
        Both endings are the same ending, and this is `_end_with_the_package_gone` for a
        transfer addressed by what the report carries rather than by a `file_transfer_id`.

        Idempotent -- a transfer already closed, or one this backend instance never held,
        is a no-op that says so -- and it never raises: the caller is the management
        stream's inbound loop, where an exception would cost the node's whole payload.
        """
        try:
            resource = FileTransferResource.of_error_report_package(
                inference_node_id=inference_node_id, error_report_id=error_report_id
            )
            transfer = self.registry.by_resource_name(resource.resource_name)
            if transfer is None:
                logger.info(
                    "Inference node %s reported error report package %s as evicted, and "
                    "this control-plane backend instance holds no file transfer for it; "
                    "the row is left as it is and the deadline sweep returns it to the "
                    "node's keeping. The node's reason: %s",
                    inference_node_id,
                    error_report_id,
                    reason,
                )
                return
            await self._end_with_the_package_gone(transfer, reason)
        except Exception as exc:
            detail = redact_text(f"{type(exc).__name__}: {exc}")
            log_expected_exception(
                "Inference node %s reported error report package %s as evicted while it "
                "was being retrieved, and the file transfer could not be ended (%s); the "
                "deadline sweep returns the row to the node's keeping. The node's "
                "reason: %s",
                inference_node_id,
                error_report_id,
                detail,
                reason,
            )

    async def _fail_from_node(
        self, transfer: InferenceNodeFileTransfer, error: pb.ErrorDetail
    ) -> None:
        """The node could not send it, and said why (error-reports.md, "Retrieving a package").

        One code means the package itself is gone, which is a fact about the package and
        makes the row EVICTED carrying the node's own words. Everything else is a fact
        about this attempt, so the row goes back to AVAILABLE with the reason.
        """
        if error.code != PACKAGE_EVICTED_CODE:
            await self.fail_transfer(
                transfer.file_transfer_id,
                f"The inference node could not send this error report package "
                f"({error.code}): {error.message}",
            )
            return
        await self._end_with_the_package_gone(transfer, error.message)

    async def _end_with_the_package_gone(
        self, transfer: InferenceNodeFileTransfer, reason: str
    ) -> None:
        """Close one transfer whose package no longer exists on the inference node.

        The row becomes EVICTED carrying the node's own words: the package is not coming,
        now or later, and returning the row to AVAILABLE would tell an operator to ask
        again for something that is gone.
        """
        # `fail_transfer`'s order, for the reason its docstring gives: the row first, in
        # its own committed transaction, then the registry entry, then the staged bytes.
        # Closing the entry before the row is written would leave a row stuck in
        # RETRIEVING with nothing left to retry or fail it.
        try:
            async with self._database_sessions() as database_session:
                await mark_evicted(
                    database_session, transfer.resource.error_report_id, reason=reason
                )
                await database_session.commit()
        except Exception as exc:
            detail = redact_text(f"{type(exc).__name__}: {exc}")
            log_expected_exception(
                "Inference node %s no longer holds error report package %s, but the row "
                "could not be updated (%s); the deadline sweep returns it to the node's "
                "keeping and an operator will be told the package is there when it is not",
                transfer.resource.inference_node_id,
                transfer.resource.error_report_id,
                detail,
            )
        self.registry.close(transfer.file_transfer_id)
        await self._delete_staged_file(
            transfer, occasion="ended with the package gone from the inference node"
        )
        logger.warning(
            "Inference node %s no longer holds error report package %s: %s",
            transfer.resource.inference_node_id,
            transfer.resource.error_report_id,
            reason,
        )

    async def sweep_deadlines(self) -> None:
        """Fail every transfer whose deadline passed; the row returns to AVAILABLE.

        A node that went offline, an upload that stalled, and a node whose connection ended
        mid-transfer all end here, which is why a row never stays RETRIEVING. The rows this
        instance holds no transfer for are swept too: `fail_transfer` may have been unable
        to reach the database, and a backend instance that restarted took its registry
        with it (controller ruling, 2026-09-07).
        """
        for transfer in self.registry.overdue(now=datetime.now(UTC)):
            await self.fail_transfer(transfer.file_transfer_id, DEADLINE_REASON)
        still_open = [
            self.registry.by_file_transfer_id(file_transfer_id)
            for file_transfer_id in self.registry.open_file_transfer_ids()
        ]
        await reconcile_interrupted_retrievals(
            self._database_sessions,
            except_error_report_ids=[
                transfer.resource.error_report_id
                for transfer in still_open
                if transfer is not None
            ],
        )

    async def _sweep_forever(self) -> None:
        """Sweep on an interval; one failing sweep never ends the loop."""
        while True:
            await asyncio.sleep(DEADLINE_SWEEP_INTERVAL_SECONDS)
            try:
                await self.sweep_deadlines()
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                log_expected_exception(
                    "The inference node file transfer deadline sweep failed (%s): %s; the "
                    "next sweep runs in %.0f seconds",
                    type(exc).__name__,
                    exc,
                    DEADLINE_SWEEP_INTERVAL_SECONDS,
                )

    async def start(self) -> None:
        self._sweep_task = asyncio.create_task(
            self._sweep_forever(), name="file-transfer-deadlines"
        )

    async def aclose(self) -> None:
        """Stop the sweep and fail every open transfer, so no row is left RETRIEVING."""
        if self._sweep_task is not None:
            self._sweep_task.cancel()
            await asyncio.gather(self._sweep_task, return_exceptions=True)
            self._sweep_task = None
        for file_transfer_id in self.registry.open_file_transfer_ids():
            await self.fail_transfer(
                file_transfer_id,
                "The control-plane backend instance that was retrieving this error report "
                "package stopped. The package is still on the inference node; retrieving "
                "it again is safe.",
            )


def _remove_files_older_than(directory: Path, cutoff: float) -> int:
    """Delete regular files last modified before `cutoff`; returns how many. Blocking."""
    if not directory.is_dir():
        return 0
    removed = 0
    for path in directory.iterdir():
        try:
            if not path.is_file() or path.stat().st_mtime >= cutoff:
                continue
            path.unlink()
            removed += 1
        except OSError as exc:
            log_expected_exception(
                "Could not delete the staged inference node file transfer %s (%s): %s; it "
                "occupies disk until the next start",
                path,
                type(exc).__name__,
                exc,
            )
    return removed


async def remove_stale_staged_file_transfers() -> None:
    """Delete staged file transfers older than one deadline, once at startup.

    A staged file belongs to a transfer that lived in one process's memory; when that
    process is gone, no completion can arrive for it and the deadline sweep that would
    have closed it went with the process. Staged bytes live in the operating system's
    temporary directory and are not counted against the package cap (controller ruling,
    2026-09-07), so this is the only thing that ever removes one. Guarded from end to end:
    a backend instance must start even when this cannot be done.
    """
    try:
        staging_directory = staging_root()
        cutoff = time.time() - FILE_TRANSFER_DEADLINE_SECONDS
        removed = await asyncio.to_thread(_remove_files_older_than, staging_directory, cutoff)
        if removed:
            logger.info(
                "Deleted %d staged inference node file transfer(s) left by a stopped "
                "control-plane backend instance from %s",
                removed,
                staging_directory,
            )
    except Exception as exc:
        detail = redact_text(f"{type(exc).__name__}: {exc}")
        log_expected_exception(
            "Could not delete staged inference node file transfers (%s); they occupy disk "
            "until the next start",
            detail,
        )


async def reconcile_interrupted_retrievals(
    database_sessions: async_sessionmaker[AsyncSession],
    *,
    except_error_report_ids: Collection[str] = (),
) -> None:
    """Return rows left RETRIEVING by a transfer nobody holds to what the node has.

    Run once at startup, beside `remove_stale_staged_file_transfers` and package 2's
    `reconcile_interrupted_collections`, and again on every deadline sweep. A retrieval
    lives in one backend instance's memory: an instance that stopped mid-retrieval, and a
    `fail_transfer` that could not reach this table, both leave a row saying a package is
    on its way when nothing is bringing it. Only rows older than one transfer deadline are
    touched, so a retrieval another backend instance is legitimately running is left to
    it, and `except_error_report_ids` keeps this instance's own open transfers out of it.

    Guarded from end to end: a backend instance must start even when this cannot be done.
    """
    try:
        cutoff = datetime.now(UTC) - timedelta(seconds=FILE_TRANSFER_DEADLINE_SECONDS)
        held = set(except_error_report_ids)
        async with database_sessions() as database_session:
            interrupted = [
                retrieval
                for retrieval in await interrupted_retrievals_started_before(
                    database_session, cutoff=cutoff
                )
                if retrieval.error_report_id not in held
            ]
            for retrieval in interrupted:
                # The reason is composed here rather than left to `mark_retrieval_failed`:
                # nothing failed on the wire, so "Retrieval from the inference node
                # failed:" would be wrong in front of it. What the node said about its own
                # copy still leads, because it is still true.
                reason = (
                    f"{retrieval.collected_package_state_reason} "
                    f"{INTERRUPTED_RETRIEVAL_REASON}"
                    if retrieval.collected_package_state is PackageState.PARTIAL
                    and retrieval.collected_package_state_reason
                    else INTERRUPTED_RETRIEVAL_REASON
                )
                await mark_retrieval_failed(
                    database_session,
                    retrieval.error_report_id,
                    reason=reason,
                    collected_package_state=retrieval.collected_package_state,
                    collected_package_state_reason=None,
                )
            await database_session.commit()
        if interrupted:
            logger.warning(
                "%d error report package(s) were being retrieved from an inference node "
                "when the control-plane backend instance doing it stopped; they are back "
                "in the state the node collected them in: %s",
                len(interrupted),
                ", ".join(retrieval.error_report_id for retrieval in interrupted),
            )
    except Exception as exc:
        detail = redact_text(f"{type(exc).__name__}: {exc}")
        log_expected_exception(
            "Could not return error report packages left mid-retrieval by a stopped "
            "control-plane backend instance to the state the inference node collected "
            "them in (%s); they stay in retrieval until the next sweep",
            detail,
        )
