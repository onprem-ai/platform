"""What becomes of an error report package the inference node sent (docs/architecture/error-reports.md, "Retrieving a package")."""

import asyncio
import hashlib
import io
import json
import logging
import os
import threading
import uuid
import zipfile
from collections.abc import AsyncIterator, Callable
from datetime import UTC, datetime, timedelta
from pathlib import Path

import grpc
import pytest
from pydantic import BaseModel, ConfigDict

from control_plane.deployment_plan_transfers import DeploymentPlanTransfers
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.error_reports.domain import PackageLocation, PackageState
from control_plane.error_reports.scratch import (
    SCRATCH_DIRECTORY_MODE,
    scratch_directory_for,
)
from control_plane.error_reports.store import (
    get_error_report_record,
    mark_partial,
    record_error_report_from_inference_node,
)
from control_plane.file_transfers import coordinator as coordinator_module
from control_plane.file_transfers.bytestream_server import ByteStreamServicer
from control_plane.file_transfers.coordinator import (
    reconcile_interrupted_retrievals,
    remove_stale_staged_file_transfers,
)
from control_plane.file_transfers.domain import (
    FILE_TRANSFER_DEADLINE_SECONDS,
    staging_root,
)
from control_plane.file_transfers.unpack import (
    MAXIMUM_PACKAGE_ENTRIES,
    PackageRejected,
    unpack_error_report_package,
)
from control_plane.management import InferenceManagementService
from control_plane.models import ErrorReportRow
from control_plane.package_store import PackageStoreError
from onprem_ai.platform.v1 import bytestream_pb2 as bs
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.file_transfer_test_support import (
    FileTransferHarness,
    StagedUpload,
    build_harness,
)
from tests.control_plane.test_file_transfer_bytestream_server import _Aborted, _ContextStub
from tests.control_plane.test_management_desired_state import (
    _ContextStub as _ManagementContextStub,
)
from tests.control_plane.test_management_desired_state import _DesiredStateBuilderStub


class Completion(BaseModel):
    """A harness with one transfer already open, as `retrieve-package` left it."""

    model_config = ConfigDict(extra="forbid", strict=True, arbitrary_types_allowed=True)

    harness: FileTransferHarness
    file_transfer_id: str
    resource_name: str

    def stage_package(
        self, files: dict[str, str], *, finish_write: bool = True
    ) -> StagedUpload:
        return self.harness.stage(
            self.file_transfer_id, files, finish_write=finish_write
        )

    async def record(self):
        async with self.harness.sessions() as session:
            return await get_error_report_record(session, self.harness.node_error_report_id)


async def _open_transfer(harness: FileTransferHarness) -> Completion:
    response = await harness.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": harness.node_error_report_id},
    )
    assert response.status_code == 202
    body = response.json()
    return Completion(
        harness=harness,
        file_transfer_id=body["file_transfer_id"],
        resource_name=body["resource_name"],
    )


async def _abandon_the_transfer(completion: Completion) -> None:
    """Lose the registry entry and backdate the row, as a stopped instance leaves it.

    The row stays RETRIEVING with nothing in this instance's memory that could ever
    finish or fail it: exactly what a backend instance that restarted mid-retrieval --
    or one whose `fail_transfer` could not reach the database -- leaves behind.
    """
    completion.harness.coordinator.registry.close(completion.file_transfer_id)
    async with completion.harness.sessions() as session:
        row = await session.get(ErrorReportRow, completion.harness.node_error_report_id)
        row.retrieval_started_at = datetime.now(UTC) - timedelta(
            seconds=FILE_TRANSFER_DEADLINE_SECONDS + 1
        )
        await session.commit()


@pytest.fixture
async def completion(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[Completion]:
    async for harness in build_harness(tmp_path, monkeypatch):
        yield await _open_transfer(harness)



def _stage_archive(
    completion: Completion,
    build: Callable[[zipfile.ZipFile], None],
    *,
    patch: Callable[[bytes], bytes] | None = None,
) -> StagedUpload:
    """Stage a zip a test writes entry by entry, for what `stage` cannot express.

    A symbolic link, an entry flagged encrypted: things an inference node's packager would
    never write, which is exactly why the unpacker has to refuse them. `patch` rewrites
    the finished bytes, for a header `zipfile` will not write itself.
    """
    completion.harness.staging_directory.mkdir(parents=True, exist_ok=True)
    path = completion.harness.staging_directory / f"{completion.file_transfer_id}.zip"
    with zipfile.ZipFile(path, "w", compression=zipfile.ZIP_DEFLATED) as archive:
        build(archive)
    if patch is not None:
        path.write_bytes(patch(path.read_bytes()))
    payload = path.read_bytes()
    completion.harness.finish_write(completion.file_transfer_id, len(payload))
    return StagedUpload(
        path=path, byte_size=len(payload), sha256=hashlib.sha256(payload).hexdigest()
    )


async def _complete(completion: Completion, staged: StagedUpload) -> None:
    await completion.harness.coordinator.complete_file_transfer(
        completion.harness.inference_node_id,
        pb.FileTransferCompleted(
            file_transfer_id=completion.file_transfer_id,
            resource_name=completion.resource_name,
            byte_size=staged.byte_size,
            sha256=staged.sha256,
        ),
    )


def _unlink_always_fails(monkeypatch: pytest.MonkeyPatch) -> None:
    """A staging directory this process may no longer delete from."""

    def _refuse(self: Path, missing_ok: bool = False) -> None:
        raise OSError(13, "Permission denied")

    monkeypatch.setattr(Path, "unlink", _refuse)


async def test_a_verified_package_is_stored_and_the_row_says_the_control_plane_holds_it(
    completion: Completion,
) -> None:
    """`CONTROL_PLANE` now means "in object storage", so any backend instance serves it
    (error-reports.md, "Retrieving a package")."""
    staged = completion.stage_package(
        {
            "manifest.json": json.dumps(
                {
                    "errorReportId": completion.harness.node_error_report_id,
                    "packageFiles": [
                        {
                            "path": "containers/vllm.log",
                            "byteSize": 8,
                            "description": "The last 5000 lines of the container's log.",
                        }
                    ],
                }
            ),
            "stack_trace.txt": "Traceback (most recent call last):\n",
            "containers/vllm.log": "started\n",
        }
    )

    await completion.harness.coordinator.complete_file_transfer(
        completion.harness.inference_node_id,
        pb.FileTransferCompleted(
            file_transfer_id=completion.file_transfer_id,
            resource_name=completion.resource_name,
            byte_size=staged.byte_size,
            sha256=staged.sha256,
        ),
    )

    record = await completion.record()
    assert record.package_location is PackageLocation.CONTROL_PLANE
    assert record.package_state is PackageState.RETRIEVED
    assert record.package_state_reason is None
    assert record.retrieved_at is not None
    # The bytes are in object storage and no instance owns them: what the row carries is
    # the index, and object storage is what has to hold every file it names.
    store = completion.harness.package_store
    error_report_id = completion.harness.node_error_report_id
    assert sorted(await store.list_names(error_report_id)) == [
        "containers/vllm.log",
        "manifest.json",
        "stack_trace.txt",
    ]
    assert (
        await store.read_text(error_report_id, "containers/vllm.log", limit=100)
        == "started\n"
    )
    assert record.package_size_bytes == sum(
        (await store.list_names_with_sizes(error_report_id)).values()
    )
    described = {file.path: file.description for file in record.package_files}
    assert set(described) == {"manifest.json", "stack_trace.txt", "containers/vllm.log"}
    # The node's own description survives; a file the manifest does not name says so.
    assert described["containers/vllm.log"] == "The last 5000 lines of the container's log."
    assert described["stack_trace.txt"] != ""
    assert not staged.path.exists()
    assert completion.harness.coordinator.registry.open_file_transfer_ids() == []


async def test_a_minted_transfer_has_its_staging_root_ready_and_fenced(
    completion: Completion,
) -> None:
    """`retrieve-package` creates the directory, before the ByteStream server writes.

    Nothing has been staged in this test, so the directory exists because
    `request_error_report_package` made it and for no other reason. It is fenced the way
    scratch is fenced: the name under the shared temporary directory never changes, so
    another account could have been sitting on it.
    """
    staging_directory = completion.harness.staging_directory
    assert staging_directory.is_dir()
    assert staging_directory.stat().st_mode & 0o777 == SCRATCH_DIRECTORY_MODE
    assert list(staging_directory.iterdir()) == []


async def test_a_package_that_cannot_be_recorded_leaves_nothing_behind(
    completion: Completion, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The row is what makes a stored package findable; without it nothing may be kept.

    The row stays RETRIEVING and `reconcile_interrupted_retrievals` returns it to the
    inference node's keeping, from where no eviction sweep of this plane would ever count
    the package files this retrieval stored -- so they go, with the scratch directory and
    the staged zip.
    """

    async def _refuse(*_arguments, **_keyword_arguments) -> None:
        raise RuntimeError("The error reports table could not be written: disk I/O error")

    monkeypatch.setattr(coordinator_module, "mark_retrieved", _refuse)
    staged = completion.stage_package({"manifest.json": "{}", "stack_trace.txt": "frames"})

    with pytest.raises(RuntimeError, match="disk I/O error"):
        await _complete(completion, staged)

    error_report_id = completion.harness.node_error_report_id
    assert await completion.harness.package_store.list_names(error_report_id) == []
    assert not scratch_directory_for(error_report_id).exists()
    assert not staged.path.exists()


async def test_nothing_of_the_package_is_left_on_this_instances_disk(
    completion: Completion,
) -> None:
    """Local disk is scratch: the staged transfer file and the scratch directory both go."""
    staged = completion.stage_package({"manifest.json": "{}"})

    await _complete(completion, staged)

    assert (await completion.record()).package_state is PackageState.RETRIEVED
    assert not staged.path.exists()
    assert not scratch_directory_for(completion.harness.node_error_report_id).exists()


async def test_a_package_that_cannot_be_stored_leaves_it_on_the_inference_node(
    completion: Completion, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The operator is told the object storage reason, and the node's copy is still theirs
    to retrieve again (CLAUDE.md error transparency)."""

    store = completion.harness.package_store
    put_file = store.put_file
    stored_before_the_failure = 2

    async def _refuse_the_third(*arguments, **keyword_arguments) -> int:
        if len(store.package_files) >= stored_before_the_failure:
            raise PackageStoreError(
                "Object storage at http://object-storage:9000 could not store "
                "r/containers/vllm.log in bucket onprem-ai-control-plane (HTTP 507, "
                "InsufficientStorage): the cluster is out of space"
            )
        return await put_file(*arguments, **keyword_arguments)

    monkeypatch.setattr(store, "put_file", _refuse_the_third)
    staged = completion.stage_package(
        {
            "manifest.json": "{}",
            "stack_trace.txt": "frames",
            "containers/vllm.log": "started\n",
        }
    )

    await _complete(completion, staged)

    record = await completion.record()
    assert record.package_location is PackageLocation.INFERENCE_NODE
    assert record.package_state is PackageState.AVAILABLE
    assert "InsufficientStorage" in record.package_state_reason
    assert "out of space" in record.package_state_reason
    assert "HTTP 507" in record.package_state_reason
    # The two files that did reach the store go with it: the row now says the package is
    # the inference node's, and no eviction sweep of this plane would ever look at them.
    assert await store.list_names(completion.harness.node_error_report_id) == []
    assert not scratch_directory_for(completion.harness.node_error_report_id).exists()
    assert not staged.path.exists()


def test_the_directory_a_package_is_unpacked_into_is_readable_only_by_this_account(
    tmp_path: Path,
) -> None:
    """A package holds a stack trace with every local in it, and it is unpacked in a
    temporary directory shared with whoever else has an account on this host
    (`error_reports/scratch.py`)."""
    archive_path = tmp_path / "package.zip"
    with zipfile.ZipFile(archive_path, "w", compression=zipfile.ZIP_DEFLATED) as archive:
        archive.writestr("manifest.json", "{}")
        archive.writestr("containers/vllm.log", "started\n")

    unpacked = unpack_error_report_package(archive_path, tmp_path / "scratch")

    assert unpacked.package_path.stat().st_mode & 0o777 == SCRATCH_DIRECTORY_MODE


async def test_a_package_the_node_collected_partially_keeps_its_reason(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The real sequence: a PARTIAL row, retrieve-package, then the completion."""
    async for harness in build_harness(tmp_path, monkeypatch):
        async with harness.sessions() as session:
            await mark_partial(
                session,
                harness.node_error_report_id,
                reason="The collector was killed after 60 seconds.",
            )
            await session.commit()
        opened = await _open_transfer(harness)
        staged = opened.stage_package({"manifest.json": "{}"})

        await harness.coordinator.complete_file_transfer(
            harness.inference_node_id,
            pb.FileTransferCompleted(
                file_transfer_id=opened.file_transfer_id,
                resource_name=opened.resource_name,
                byte_size=staged.byte_size,
                sha256=staged.sha256,
            ),
        )

        record = await opened.record()
        assert record.package_state is PackageState.RETRIEVED
        assert record.package_state_reason == (
            "Collected on the inference node as PARTIAL: The collector was killed after "
            "60 seconds."
        )


async def test_a_digest_that_does_not_match_leaves_the_package_on_the_node(
    completion: Completion,
) -> None:
    staged = completion.stage_package({"manifest.json": "{}"})
    await completion.harness.coordinator.complete_file_transfer(
        completion.harness.inference_node_id,
        pb.FileTransferCompleted(
            file_transfer_id=completion.file_transfer_id,
            resource_name=completion.resource_name,
            byte_size=staged.byte_size,
            sha256="0" * 64,
        ),
    )
    record = await completion.record()
    assert record.package_location is PackageLocation.INFERENCE_NODE
    assert record.package_state is PackageState.AVAILABLE
    # Both digests, in full: an operator forwarding this to a developer needs both.
    assert staged.sha256 in record.package_state_reason
    assert "0" * 64 in record.package_state_reason
    assert not staged.path.exists()


async def test_a_failed_completion_answers_false_and_records_when_it_failed(
    completion: Completion,
) -> None:
    """The caller asks for the node's next package only after a success, and the row
    carries the failure's time so the automatic retrieval waits before asking again."""
    staged = completion.stage_package({"manifest.json": "{}"})
    retrieved = await completion.harness.coordinator.complete_file_transfer(
        completion.harness.inference_node_id,
        pb.FileTransferCompleted(
            file_transfer_id=completion.file_transfer_id,
            resource_name=completion.resource_name,
            byte_size=staged.byte_size,
            sha256="0" * 64,
        ),
    )
    assert retrieved is False
    async with completion.harness.sessions() as session:
        row = await session.get(ErrorReportRow, completion.harness.node_error_report_id)
        assert row is not None
        assert row.package_state == PackageState.AVAILABLE.value
        assert row.retrieval_failed_at is not None
        assert "checksum" in (row.package_state_reason or "")


async def test_a_byte_size_that_does_not_match_says_both_numbers(
    completion: Completion,
) -> None:
    staged = completion.stage_package({"manifest.json": "{}"})
    await completion.harness.coordinator.complete_file_transfer(
        completion.harness.inference_node_id,
        pb.FileTransferCompleted(
            file_transfer_id=completion.file_transfer_id,
            resource_name=completion.resource_name,
            byte_size=staged.byte_size + 17,
            sha256=staged.sha256,
        ),
    )
    record = await completion.record()
    assert record.package_state is PackageState.AVAILABLE
    assert str(staged.byte_size + 17) in record.package_state_reason
    assert str(staged.byte_size) in record.package_state_reason


async def test_a_node_that_evicted_the_package_makes_the_row_evicted(
    completion: Completion,
) -> None:
    await completion.harness.coordinator.complete_file_transfer(
        completion.harness.inference_node_id,
        pb.FileTransferCompleted(
            file_transfer_id=completion.file_transfer_id,
            resource_name=completion.resource_name,
            error=pb.ErrorDetail(
                code="error-report-package-evicted",
                message=(
                    "The files were deleted on 2026-09-07 to keep error report packages "
                    "under the configured cap of 2147483648 bytes."
                ),
                retryable=False,
            ),
        ),
    )
    record = await completion.record()
    assert record.package_state is PackageState.EVICTED
    assert "under the configured cap" in record.package_state_reason


async def test_any_other_node_failure_returns_the_row_to_available_with_the_reason(
    completion: Completion,
) -> None:
    await completion.harness.coordinator.complete_file_transfer(
        completion.harness.inference_node_id,
        pb.FileTransferCompleted(
            file_transfer_id=completion.file_transfer_id,
            resource_name=completion.resource_name,
            error=pb.ErrorDetail(
                code="file-transfer-failed",
                message=(
                    "This inference node could not send the error report package after 5 "
                    "attempts; the last one ended with StatusCode.UNAVAILABLE: connection "
                    "reset."
                ),
                retryable=True,
            ),
        ),
    )
    record = await completion.record()
    assert record.package_state is PackageState.AVAILABLE
    assert record.package_location is PackageLocation.INFERENCE_NODE
    assert "connection reset" in record.package_state_reason
    assert "file-transfer-failed" in record.package_state_reason


async def test_an_entry_escaping_the_scratch_directory_is_refused(
    completion: Completion,
) -> None:
    staged = completion.stage_package({"../../etc/passwd": "root:x:0:0", "manifest.json": "{}"})
    await completion.harness.coordinator.complete_file_transfer(
        completion.harness.inference_node_id,
        pb.FileTransferCompleted(
            file_transfer_id=completion.file_transfer_id,
            resource_name=completion.resource_name,
            byte_size=staged.byte_size,
            sha256=staged.sha256,
        ),
    )
    record = await completion.record()
    assert record.package_state is PackageState.AVAILABLE
    assert "../../etc/passwd" in record.package_state_reason
    scratch_path = scratch_directory_for(completion.harness.node_error_report_id)
    assert not (scratch_path.parent / "etc").exists()
    assert not scratch_path.exists()
    assert await completion.harness.package_store.list_names(
        completion.harness.node_error_report_id
    ) == []


async def test_an_overdue_transfer_returns_the_row_to_available(
    completion: Completion,
) -> None:
    """Both ways it can be noticed: an upload that arrives late, and the sweep."""
    transfer = completion.harness.coordinator.registry.by_file_transfer_id(
        completion.file_transfer_id
    )
    transfer.deadline = datetime.now(UTC) - timedelta(seconds=1)
    servicer = ByteStreamServicer(
        completion.harness.coordinator.registry,
        inference_node_is_connected=lambda _inference_node_id: True,
        fail_transfer=completion.harness.coordinator.fail_transfer,
        deployment_plan_transfers=DeploymentPlanTransfers(),
        document_object_store=MemoryDocumentObjectStore(),
    )

    async def _requests():
        yield bs.WriteRequest(resource_name=completion.resource_name, data=b"late")

    with pytest.raises(_Aborted) as aborted:
        await servicer.Write(_requests(), _ContextStub())

    assert aborted.value.code is grpc.StatusCode.DEADLINE_EXCEEDED
    record = await completion.record()
    assert record.package_state is PackageState.AVAILABLE
    assert record.package_location is PackageLocation.INFERENCE_NODE
    assert "did not deliver" in record.package_state_reason
    assert "10 minutes" in record.package_state_reason
    assert completion.harness.coordinator.registry.open_file_transfer_ids() == []
    # And the sweep is the fallback for a transfer nobody ever writes to again.
    await completion.harness.coordinator.sweep_deadlines()
    assert (await completion.record()).package_state is PackageState.AVAILABLE


async def test_the_sweep_fails_a_transfer_whose_deadline_passed(
    completion: Completion,
) -> None:
    """The transfer nobody ever writes to again: only the sweep can end it."""
    transfer = completion.harness.coordinator.registry.by_file_transfer_id(
        completion.file_transfer_id
    )
    transfer.deadline = datetime.now(UTC) - timedelta(seconds=1)

    await completion.harness.coordinator.sweep_deadlines()

    record = await completion.record()
    assert record.package_state is PackageState.AVAILABLE
    assert record.package_location is PackageLocation.INFERENCE_NODE
    assert "did not deliver" in record.package_state_reason
    assert completion.harness.coordinator.registry.open_file_transfer_ids() == []


async def test_the_sweep_returns_a_row_no_transfer_is_open_for_to_available(
    completion: Completion,
) -> None:
    """A row RETRIEVING past the deadline with nothing in memory to end it.

    Reachable two ways: `fail_transfer` could not update the row, and a backend instance
    that restarted lost the registry the transfer lived in. Either way the row would say
    "being retrieved" for ever without this.
    """
    await _abandon_the_transfer(completion)

    await completion.harness.coordinator.sweep_deadlines()

    record = await completion.record()
    assert record.package_state is PackageState.AVAILABLE
    assert record.package_location is PackageLocation.INFERENCE_NODE
    assert "interrupted and timed out" in record.package_state_reason


async def test_the_sweep_leaves_a_row_whose_transfer_is_still_running_alone(
    completion: Completion,
) -> None:
    """The deadline bound is what makes the row-based sweep safe on one instance and on
    another: a transfer inside its deadline is somebody's, and stays theirs."""
    await completion.harness.coordinator.sweep_deadlines()

    record = await completion.record()
    assert record.package_state is PackageState.RETRIEVING
    assert completion.harness.coordinator.registry.open_file_transfer_ids() == [
        completion.file_transfer_id
    ]


async def test_startup_returns_an_interrupted_retrieval_to_what_the_node_holds(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A backend instance that stopped mid-retrieval left the row RETRIEVING; the next
    one returns it to the state the node's own package was collected in."""
    async for harness in build_harness(tmp_path, monkeypatch):
        async with harness.sessions() as session:
            await mark_partial(
                session,
                harness.node_error_report_id,
                reason="The collector was killed after 60 seconds.",
            )
            await session.commit()
        opened = await _open_transfer(harness)
        await _abandon_the_transfer(opened)

        await reconcile_interrupted_retrievals(harness.sessions)

        record = await opened.record()
        assert record.package_state is PackageState.PARTIAL
        assert record.package_location is PackageLocation.INFERENCE_NODE
        assert record.package_state_reason.startswith(
            "The collector was killed after 60 seconds."
        )
        assert "interrupted and timed out" in record.package_state_reason


async def test_startup_leaves_a_retrieval_inside_its_deadline_alone(
    completion: Completion,
) -> None:
    await reconcile_interrupted_retrievals(completion.harness.sessions)

    assert (await completion.record()).package_state is PackageState.RETRIEVING


async def test_a_completion_for_another_node_is_refused(completion: Completion) -> None:
    with pytest.raises(ValueError) as refusal:
        await completion.harness.coordinator.complete_file_transfer(
            uuid.uuid4(),
            pb.FileTransferCompleted(
                file_transfer_id=completion.file_transfer_id,
                resource_name=completion.resource_name,
                byte_size=1,
                sha256="a" * 64,
            ),
        )
    assert completion.file_transfer_id in str(refusal.value)
    assert str(completion.harness.inference_node_id) in str(refusal.value)
    # The transfer the right node was asked for is untouched.
    assert completion.harness.coordinator.registry.open_file_transfer_ids() == [
        completion.file_transfer_id
    ]


async def test_a_completion_this_instance_never_minted_is_refused(
    completion: Completion,
) -> None:
    """On the wire there is no response, so the refusal is a raise the management stream
    turns into an error report naming the node and what it sent."""
    unknown_file_transfer_id = str(uuid.uuid4())
    with pytest.raises(ValueError) as refusal:
        await completion.harness.coordinator.complete_file_transfer(
            completion.harness.inference_node_id,
            pb.FileTransferCompleted(
                file_transfer_id=unknown_file_transfer_id,
                resource_name=completion.resource_name,
                byte_size=1,
                sha256="a" * 64,
            ),
        )
    assert unknown_file_transfer_id in str(refusal.value)
    assert str(completion.harness.inference_node_id) in str(refusal.value)
    # The error report an operator reads is written in operator words: this sentence says
    # "the node's connection to the control plane", never "management stream" (CLAUDE.md).
    assert "connection to the control plane" in str(refusal.value)
    assert "management stream" not in str(refusal.value)
    assert (await completion.record()).package_state is PackageState.RETRIEVING


async def test_stale_staged_bytes_are_deleted_at_startup(completion: Completion) -> None:
    """A backend instance that stopped mid-transfer leaves a staged zip; nothing else
    would ever delete it, and it is not counted against the cap.

    The staged bytes live in the operating system's temporary directory now, and the sweep
    looks there rather than under any configured directory (error-reports.md, "Retrieving a package").
    """
    assert completion.harness.staging_directory == staging_root()
    completion.harness.staging_directory.mkdir(parents=True, exist_ok=True)
    stale = completion.harness.staging_directory / f"{uuid.uuid4()}.zip"
    stale.write_bytes(b"half an error report package")
    os.utime(stale, (0, 0))
    fresh = completion.harness.staging_directory / f"{uuid.uuid4()}.zip"
    fresh.write_bytes(b"a transfer that is running")

    await remove_stale_staged_file_transfers()

    assert not stale.exists()
    assert fresh.exists()


async def test_the_management_stream_dispatches_a_completion() -> None:
    """The payload reaches the coordinator, and a failure in it costs that payload only.

    Driven the way `tests/control_plane/test_management_desired_state.py` drives every
    other payload: `InferenceManagementService.Connect` over an async iterator of
    messages, with its `_ContextStub` and `_DesiredStateBuilderStub`. The completion is
    answered in its own task -- verifying and unpacking a package must not stall the
    node's inbound loop -- so the stream is held open until that task has run.
    """
    inference_node_id = uuid.uuid4()
    completions: list[tuple[uuid.UUID, pb.FileTransferCompleted]] = []
    dispatched = asyncio.Event()

    class _CoordinatorStub:
        async def complete_file_transfer(self, node_id, completed) -> None:
            completions.append((node_id, completed))
            dispatched.set()
            raise ValueError("this control-plane backend instance did not ask for that")

    service = InferenceManagementService(
        inference_node_registry=None,
        desired_state_builder=_DesiredStateBuilderStub(),
        file_transfer_coordinator=_CoordinatorStub(),
    )

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )
        yield pb.InferenceNodeMessage(
            file_transfer_completed=pb.FileTransferCompleted(
                file_transfer_id="01930f2a-6c1a-7c3f-9b0e-2b8f3d1a4c55",
                resource_name=(
                    f"inference-nodes/{inference_node_id}/error-reports/"
                    "01930f2a-6c1a-7c3f-9b0e-2b8f3d1a4c56/package.zip"
                ),
                byte_size=10,
                sha256="a" * 64,
            )
        )
        # The node's stream stays open while the completion is being answered, the way a
        # real one does; ending it here would cancel the task before it ever ran.
        await asyncio.wait_for(dispatched.wait(), timeout=5)

    sent = [
        message async for message in service.Connect(messages(), _ManagementContextStub())
    ]

    assert completions[0][0] == inference_node_id
    assert completions[0][1].byte_size == 10
    # The stream stayed open through the failure: hello and desired state still went out.
    assert [message.WhichOneof("payload") for message in sent] == ["hello", "desired_state"]


async def test_a_failed_retrieval_does_not_make_the_next_one_partial(
    completion: Completion,
) -> None:
    """The whole sequence, on a package the node holds in full.

    Retrieve, the node cannot send it, retrieve again, and this backend instance stops
    mid-retrieval. Nothing about the package was ever partial, so the row must come back
    AVAILABLE -- not PARTIAL carrying the first attempt's failure text, which is what
    reading the collected state off `package_state_reason` would make of it.
    """
    await completion.harness.coordinator.complete_file_transfer(
        completion.harness.inference_node_id,
        pb.FileTransferCompleted(
            file_transfer_id=completion.file_transfer_id,
            resource_name=completion.resource_name,
            error=pb.ErrorDetail(
                code="file-transfer-failed",
                message="The connection to the control plane was reset.",
                retryable=True,
            ),
        ),
    )
    failed = await completion.record()
    assert failed.package_state is PackageState.AVAILABLE
    assert "connection to the control plane was reset" in failed.package_state_reason

    retried = await _open_transfer(completion.harness)
    await _abandon_the_transfer(retried)
    await reconcile_interrupted_retrievals(retried.harness.sessions)

    record = await retried.record()
    assert record.package_state is PackageState.AVAILABLE
    assert record.package_location is PackageLocation.INFERENCE_NODE
    assert record.package_state_reason == (
        "Retrieval from the inference node was interrupted and timed out; the package is "
        "still on the node and retrieving it again is safe."
    )


async def test_a_retrieval_that_ended_leaves_no_collected_state_behind(
    completion: Completion,
) -> None:
    """The retrieval columns belong to the retrieval that is running, and to no other."""
    staged = completion.stage_package({"manifest.json": "{}"})
    await _complete(completion, staged)

    async with completion.harness.sessions() as session:
        row = await session.get(ErrorReportRow, completion.harness.node_error_report_id)
        assert row.package_state == PackageState.RETRIEVED.value
        assert row.retrieval_started_at is None
        assert row.retrieval_collected_package_state is None
        assert row.retrieval_collected_package_state_reason is None


async def test_a_completion_racing_the_deadline_sweep_keeps_the_package(
    completion: Completion, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Verifying and unpacking 200 MiB takes longer than a deadline can have left.

    The transfer is claimed before the first byte is read, so a sweep that runs while the
    package is being verified cannot fail it underneath: the alternative is a RETRIEVED
    row flipped back to the inference node while the unpacked package sits on this
    plane's disk, counted by nothing and pointed at by no row.
    """
    staged = completion.stage_package({"manifest.json": "{}"})
    transfer = completion.harness.coordinator.registry.by_file_transfer_id(
        completion.file_transfer_id
    )
    transfer.deadline = datetime.now(UTC) - timedelta(seconds=1)
    # The sweep is made to run at the worst moment there is: the digest of the staged
    # file is half computed, in the thread it is computed in.
    hashing = threading.Event()
    resume = threading.Event()
    digest_of = coordinator_module._sha256_of

    def _hash_while_the_sweep_runs(path: Path) -> str:
        hashing.set()
        assert resume.wait(timeout=5)
        return digest_of(path)

    monkeypatch.setattr(coordinator_module, "_sha256_of", _hash_while_the_sweep_runs)

    accepting = asyncio.create_task(_complete(completion, staged))
    assert await asyncio.to_thread(hashing.wait, 5)
    await completion.harness.coordinator.sweep_deadlines()
    resume.set()
    await accepting

    record = await completion.record()
    assert record.package_state is PackageState.RETRIEVED
    assert record.package_location is PackageLocation.CONTROL_PLANE
    assert await completion.harness.package_store.list_names(
        completion.harness.node_error_report_id
    ) == ["manifest.json"]


async def test_a_completion_whose_upload_never_finished_is_refused(
    completion: Completion,
) -> None:
    """`finish_write` is what says the bytes on disk are all of them."""
    staged = completion.stage_package({"manifest.json": "{}"}, finish_write=False)

    await _complete(completion, staged)

    record = await completion.record()
    assert record.package_state is PackageState.AVAILABLE
    assert record.package_location is PackageLocation.INFERENCE_NODE
    # Both numbers: what this plane committed, and what the node says it sent.
    assert "0" in record.package_state_reason
    assert str(staged.byte_size) in record.package_state_reason
    assert not staged.path.exists()


async def test_a_symbolic_link_in_the_package_is_refused(completion: Completion) -> None:
    def _with_a_symbolic_link(archive: zipfile.ZipFile) -> None:
        archive.writestr("manifest.json", "{}")
        link = zipfile.ZipInfo("containers/vllm.log")
        link.external_attr = (0o120777 << 16) | 0o200000
        archive.writestr(link, "/etc/shadow")

    staged = _stage_archive(completion, _with_a_symbolic_link)

    await _complete(completion, staged)

    record = await completion.record()
    assert record.package_state is PackageState.AVAILABLE
    assert "containers/vllm.log" in record.package_state_reason
    assert "symbolic link" in record.package_state_reason
    assert not scratch_directory_for(completion.harness.node_error_report_id).exists()


async def test_an_entry_this_plane_cannot_read_is_refused_with_the_reason(
    completion: Completion,
) -> None:
    """An entry flagged encrypted: `zipfile` raises `RuntimeError`, not `BadZipFile`."""

    def _two_entries(archive: zipfile.ZipFile) -> None:
        archive.writestr("manifest.json", "{}")
        archive.writestr("stack_trace.txt", "Traceback (most recent call last):\n")

    def _flag_every_entry_encrypted(payload: bytes) -> bytes:
        # `zipfile` clears the flag it is asked to write, so the bit is set afterwards,
        # in the central directory entries (`PK\x01\x02`) that a reader trusts.
        patched = bytearray(payload)
        at = patched.find(b"PK\x01\x02")
        while at != -1:
            patched[at + 8] |= 0x01
            at = patched.find(b"PK\x01\x02", at + 4)
        return bytes(patched)

    staged = _stage_archive(
        completion, _two_entries, patch=_flag_every_entry_encrypted
    )

    await _complete(completion, staged)

    record = await completion.record()
    assert record.package_state is PackageState.AVAILABLE
    assert "encrypted" in record.package_state_reason
    assert "RuntimeError" in record.package_state_reason


def _copying_an_entry_out_always_fails(monkeypatch: pytest.MonkeyPatch) -> None:
    """The disk cannot be written to while an entry is being copied out of the archive."""
    original_open = Path.open

    def _refuse(self: Path, mode: str = "r", *args, **kwargs):
        if mode == "wb":
            # A real disk error names the path the kernel refused, the way `open()`
            # itself would set `filename` on the `OSError` it raises.
            raise OSError(28, "No space left on device", str(self))
        return original_open(self, mode, *args, **kwargs)

    monkeypatch.setattr(Path, "open", _refuse)


async def test_an_os_error_while_unpacking_is_refused_without_the_staging_path(
    completion: Completion, monkeypatch: pytest.MonkeyPatch, caplog
) -> None:
    """The internal staging directory `unpack_error_report_package` builds its output in
    is this host's own path, not the operator's; the errno and its text are the whole
    actionable part, and the path is logged beside the reason instead of being repeated
    inside it (CLAUDE.md error transparency)."""
    staged = completion.stage_package({"manifest.json": "{}", "stack_trace.txt": "abc"})
    _copying_an_entry_out_always_fails(monkeypatch)
    scratch_path = scratch_directory_for(completion.harness.node_error_report_id)
    incoming_staging_directory = scratch_path.parent / f".{scratch_path.name}.incoming"

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        await _complete(completion, staged)

    record = await completion.record()
    assert record.package_state is PackageState.AVAILABLE
    assert "OSError 28" in record.package_state_reason
    assert "No space left on device" in record.package_state_reason
    assert str(incoming_staging_directory) not in record.package_state_reason
    assert any(
        str(incoming_staging_directory) in line.getMessage() for line in caplog.records
    )


def test_a_package_that_expands_past_the_cap_is_refused(tmp_path: Path) -> None:
    """A zip bomb is bounded by what a transfer may carry, not by the disk."""
    archive_path = tmp_path / "package.zip"
    with zipfile.ZipFile(archive_path, "w", compression=zipfile.ZIP_DEFLATED) as archive:
        archive.writestr("manifest.json", "{}")
        archive.writestr("containers/vllm.log", "A" * (1 << 20))

    with pytest.raises(PackageRejected) as rejected:
        unpack_error_report_package(
            archive_path, tmp_path / "unpacked", maximum_bytes=4096
        )

    assert "4096" in str(rejected.value)
    assert "containers/vllm.log" in str(rejected.value)
    assert not (tmp_path / "unpacked").exists()


async def test_a_description_from_the_node_is_redacted(completion: Completion) -> None:
    """The manifest is the node's own text, and node text is redacted before it is stored."""
    staged = completion.stage_package(
        {
            "manifest.json": json.dumps(
                {
                    "packageFiles": [
                        {
                            "path": "stack_trace.txt",
                            "description": (
                                "The traceback of the request that failed with "
                                "Authorization: Bearer sk-live-4f9c2b7e."
                            ),
                        }
                    ]
                }
            ),
            "stack_trace.txt": "Traceback (most recent call last):\n",
        }
    )

    await _complete(completion, staged)

    record = await completion.record()
    described = {file.path: file.description for file in record.package_files}
    assert "sk-live-4f9c2b7e" not in described["stack_trace.txt"]
    assert "[REDACTED]" in described["stack_trace.txt"]
    # Everything that is not the secret survives.
    assert "The traceback of the request that failed" in described["stack_trace.txt"]


async def test_a_retrieved_package_survives_a_staged_file_that_cannot_be_deleted(
    completion: Completion, monkeypatch: pytest.MonkeyPatch, caplog
) -> None:
    staged = completion.stage_package({"manifest.json": "{}"})
    _unlink_always_fails(monkeypatch)

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        await _complete(completion, staged)

    record = await completion.record()
    assert record.package_state is PackageState.RETRIEVED
    assert any(
        "Permission denied" in line.getMessage() and str(staged.path) in line.getMessage()
        for line in caplog.records
    )


async def test_an_eviction_survives_a_staged_file_that_cannot_be_deleted(
    completion: Completion, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The row is written first, so what the node said reaches the operator regardless."""
    completion.stage_package({"manifest.json": "{}"})
    _unlink_always_fails(monkeypatch)

    await completion.harness.coordinator.complete_file_transfer(
        completion.harness.inference_node_id,
        pb.FileTransferCompleted(
            file_transfer_id=completion.file_transfer_id,
            resource_name=completion.resource_name,
            error=pb.ErrorDetail(
                code="error-report-package-evicted",
                message="The files were deleted to stay under the configured cap.",
                retryable=False,
            ),
        ),
    )

    record = await completion.record()
    assert record.package_state is PackageState.EVICTED
    assert "under the configured cap" in record.package_state_reason
    assert completion.harness.coordinator.registry.open_file_transfer_ids() == []


async def test_the_sweep_loop_survives_a_failing_sweep(
    completion: Completion, monkeypatch: pytest.MonkeyPatch, caplog
) -> None:
    """One sweep that raises must not end the loop; nothing else ever ends a transfer."""
    monkeypatch.setattr(coordinator_module, "DEADLINE_SWEEP_INTERVAL_SECONDS", 0.01)
    swept = asyncio.Event()
    sweeps: list[int] = []

    async def _sweep() -> None:
        sweeps.append(1)
        if len(sweeps) == 1:
            raise RuntimeError("the database was not reachable")
        swept.set()

    monkeypatch.setattr(completion.harness.coordinator, "sweep_deadlines", _sweep)

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        await completion.harness.coordinator.start()
        await asyncio.wait_for(swept.wait(), timeout=5)

    assert len(sweeps) >= 2
    assert any(
        "the database was not reachable" in record.getMessage() for record in caplog.records
    )


async def test_a_node_eviction_mid_retrieval_ends_the_transfer_and_evicts_the_row(
    completion: Completion,
) -> None:
    """The node evicts the package it is being asked for, and says so on its own report.

    The ingest cannot end a transfer, so it hands the eviction here: the same ending a
    `FileTransferCompleted` carrying `error-report-package-evicted` gets. The row says
    the package is gone, with the node's own words, and nothing is left staged.
    """
    staged = completion.stage_package({"manifest.json": "{}"}, finish_write=False)
    assert staged.path.exists()

    await completion.harness.coordinator.fail_transfer_for_evicted_package(
        inference_node_id=completion.harness.inference_node_id,
        error_report_id=completion.harness.node_error_report_id,
        reason="Deleted to stay under this inference node's 2 GiB package cap",
    )

    record = await completion.record()
    assert record.package_state is PackageState.EVICTED
    assert record.package_location is PackageLocation.INFERENCE_NODE
    assert record.package_state_reason == (
        "Deleted to stay under this inference node's 2 GiB package cap"
    )
    assert record.package_size_bytes == 0
    assert completion.harness.coordinator.registry.open_file_transfer_ids() == []
    assert not staged.path.exists()
    async with completion.harness.sessions() as session:
        row = await session.get(ErrorReportRow, completion.harness.node_error_report_id)
        assert row.retrieval_started_at is None
        assert row.retrieval_collected_package_state is None

    # Idempotent, and never an exception: the node's report and a `FileTransferCompleted`
    # for the same eviction can both arrive, in either order.
    await completion.harness.coordinator.fail_transfer_for_evicted_package(
        inference_node_id=completion.harness.inference_node_id,
        error_report_id=completion.harness.node_error_report_id,
        reason="Deleted to stay under this inference node's 2 GiB package cap",
    )
    assert (await completion.record()).package_state is PackageState.EVICTED


async def test_a_node_eviction_after_the_retrieval_leaves_the_download_alone(
    completion: Completion,
) -> None:
    """The node deletes its own copy once the package is here; ours stays downloadable.

    The node's report arrives again -- it evicted the package it had just uploaded -- and
    the row this plane holds must not follow it to EVICTED: the package would be stranded
    in object storage, downloadable by nobody and counted by no cap sweep.
    """
    staged = completion.stage_package({"manifest.json": "{}", "stack_trace.txt": "frames"})
    await _complete(completion, staged)
    assert (await completion.record()).package_state is PackageState.RETRIEVED

    async with completion.harness.sessions() as session:
        evicted_on_the_node = pb.ErrorReport(
            error_report_id=completion.harness.node_error_report_id,
            plane=pb.ERROR_REPORT_PLANE_INFERENCE_NODE,
            domain="inference-services",
            operation="reconcile inference service replica",
            error=pb.ErrorDetail(code="container-exited", message="exited 1", retryable=False),
            package_state=pb.ERROR_REPORT_PACKAGE_STATE_EVICTED,
            package_state_reason="Deleted to stay under this node's package cap",
            package_size_bytes=0,
            occurrence_count=2,
            event_sequence=12,
        )
        evicted_on_the_node.occurred_at.FromDatetime(datetime(2026, 9, 7, 10, 0, tzinfo=UTC))
        outcome = await record_error_report_from_inference_node(
            session, evicted_on_the_node, completion.harness.inference_node_id
        )
        await session.commit()
    assert not outcome.inserted
    assert not outcome.package_evicted_during_retrieval

    record = await completion.record()
    assert record.package_location is PackageLocation.CONTROL_PLANE
    assert record.package_state is PackageState.RETRIEVED
    assert record.package_size_bytes > 0

    download = await completion.harness.client.get(
        "/api/v1/error-reports/download-package",
        params={"error_report_id": completion.harness.node_error_report_id},
    )
    assert download.status_code == 200, download.text
    with zipfile.ZipFile(io.BytesIO(download.content)) as archive:
        assert "manifest.json" in archive.namelist()


def test_a_package_of_more_entries_than_a_package_holds_is_refused(tmp_path: Path) -> None:
    """The byte cap cannot see this one: a hundred thousand empty entries weigh nothing.

    Every entry costs a `stat`, a directory entry and an inode on this host, so the count
    is bounded before the first entry is read, and the refusal names both numbers.
    """
    archive_path = tmp_path / "package.zip"
    with zipfile.ZipFile(archive_path, "w", compression=zipfile.ZIP_DEFLATED) as archive:
        for entry in range(MAXIMUM_PACKAGE_ENTRIES + 1):
            archive.writestr(f"entries/{entry}.txt", "")

    with pytest.raises(PackageRejected) as rejected:
        unpack_error_report_package(archive_path, tmp_path / "unpacked")

    assert str(MAXIMUM_PACKAGE_ENTRIES + 1) in str(rejected.value)
    assert str(MAXIMUM_PACKAGE_ENTRIES) in str(rejected.value)
    assert not (tmp_path / "unpacked").exists()


async def test_a_retrieval_of_a_package_in_no_state_to_be_retrieved_says_which(
    completion: Completion,
) -> None:
    """The coordinator is callable without the command in front of it -- an integration
    test, another instance's code path -- so it states its own precondition."""
    async with completion.harness.sessions() as session:
        with pytest.raises(ValueError) as refused:
            await completion.harness.coordinator.request_error_report_package(
                session,
                inference_node_id=completion.harness.inference_node_id,
                error_report_id=completion.harness.node_error_report_id,
            )
    assert PackageState.RETRIEVING.value in str(refused.value)
    assert PackageState.AVAILABLE.value in str(refused.value)
    assert PackageState.PARTIAL.value in str(refused.value)
    assert completion.harness.node_error_report_id in str(refused.value)


async def test_a_rejection_names_the_file_transfer_and_not_this_hosts_paths(
    completion: Completion, caplog: pytest.LogCaptureFixture
) -> None:
    """A completion with no staged bytes, in the words the operator gets.

    They read `package_state_reason`: this plane's staging paths are not theirs to act on
    and not theirs to quote, and the file transfer id is what they can. The complete
    failure -- the errno and its text -- is still there, and the path is on the log line,
    where an engineer with a shell on this host is the one reading.
    """
    staged = completion.stage_package({"manifest.json": "{}"})
    staged.path.unlink()

    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await _complete(completion, staged)

    record = await completion.record()
    assert record.package_state is PackageState.AVAILABLE
    assert completion.file_transfer_id in record.package_state_reason
    assert "FileNotFoundError" in record.package_state_reason
    assert "No such file or directory" in record.package_state_reason
    assert str(completion.harness.staging_directory) not in record.package_state_reason
    assert str(completion.harness.staging_directory) in caplog.text
