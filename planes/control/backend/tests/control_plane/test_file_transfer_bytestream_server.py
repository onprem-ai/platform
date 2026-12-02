"""The control plane's half of the inference node file transfer (docs/architecture/error-reports.md, "Inference node file transfer").

The node is always the gRPC client, so everything here is driven the way a node drives
it: a `Write` stream of chunks, a `QueryWriteStatus` after a drop, and a second `Write`
that resumes from the committed size. The servicer owns no state of its own: it stages
bytes for a transfer the registry holds, and hands every failure that ends a transfer to
`fail_transfer`, which is the coordinator's (Task 2). What that failure does to the row
is asserted in `test_file_transfer_completion.py`.
"""

import asyncio
import hashlib
import logging
import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path

import grpc
import pytest

from control_plane.deployment_plan_transfers import (
    DEPLOYMENT_PLAN_FILE_TRANSFER_DEADLINE_SECONDS,
    DeploymentPlanTransfers,
)
from control_plane.deployment_plans import deployment_plan_object_key
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.file_transfers.bytestream_server import READ_CHUNK_BYTES, ByteStreamServicer
from control_plane.file_transfers.domain import (
    FILE_TRANSFER_MAXIMUM_BYTES,
    RESOURCE_NAME_GRAMMAR,
    FileTransferResource,
)
from control_plane.file_transfers.registry import FileTransferRegistry
from control_plane.error_reports.domain import PackageState
from control_plane.error_reports.scratch import (
    SCRATCH_DIRECTORY_MODE,
    SCRATCH_FILE_MODE,
)
from control_plane.certificate_authority import issue_inference_node_certificate
from control_plane.inference_node_membership import InferenceNodeMembership
from control_plane.management import InferenceManagementService, ManagementServer
from tests.control_plane.inference_node_tls_support import (
    TestInferenceNodeIdentity,
    certificate_signing_request,
    edge_channel,
    root_certificate_pem,
    use_test_configuration_encryption_key,
)
from tests.control_plane.model_weight_test_support import inference_node_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from onprem_ai.platform.v1 import bytestream_pb2 as bs
from onprem_ai.platform.v1 import bytestream_pb2_grpc as bs_grpc
from onprem_ai.platform.v1 import inference_management_pb2 as pb

INFERENCE_NODE_ID = uuid.UUID("f1ff3c16-cd5b-460d-8816-e3cb9a15a18b")
ERROR_REPORT_ID = "01930f2a-6c1a-7c3f-9b0e-2b8f3d1a4c55"
RESOURCE_NAME = (
    f"inference-nodes/{INFERENCE_NODE_ID}/error-reports/{ERROR_REPORT_ID}/package.zip"
)


class _Aborted(Exception):
    def __init__(self, code: grpc.StatusCode, detail: str) -> None:
        super().__init__(f"{code}: {detail}")
        self.code = code
        self.detail = detail


class _ContextStub:
    """Aborts the way `grpc.aio.ServicerContext` does: by raising out of the handler."""

    async def abort(self, code: grpc.StatusCode, detail: str) -> None:
        raise _Aborted(code, detail)


class _FailureRecorder:
    """Stands in for `FileTransferCoordinator.fail_transfer` (Task 2)."""

    def __init__(self, registry: FileTransferRegistry) -> None:
        self._registry = registry
        self.calls: list[tuple[str, str]] = []

    async def __call__(self, file_transfer_id: str, reason: str) -> None:
        self.calls.append((file_transfer_id, reason))
        self._registry.close(file_transfer_id)


async def _requests(*requests: bs.WriteRequest):
    for request in requests:
        yield request


async def _servicer_with_one_transfer(
    tmp_path: Path, *, connected: bool = True
) -> tuple[ByteStreamServicer, FileTransferRegistry, _FailureRecorder, object]:
    registry = FileTransferRegistry()
    transfer = await registry.open(
        file_transfer_id=str(uuid.uuid4()),
        resource=FileTransferResource.parse(RESOURCE_NAME),
        staging_directory=tmp_path,
        deadline_seconds=600.0,
        collected_package_state=PackageState.AVAILABLE,
        collected_package_state_reason=None,
    )
    fail_transfer = _FailureRecorder(registry)
    servicer = ByteStreamServicer(
        registry,
        inference_node_is_connected=lambda _inference_node_id: connected,
        fail_transfer=fail_transfer,
        deployment_plan_transfers=DeploymentPlanTransfers(),
        document_object_store=MemoryDocumentObjectStore(),
    )
    return servicer, registry, fail_transfer, transfer


def test_resource_name_grammar_accepts_only_the_contract_shape() -> None:
    resource = FileTransferResource.parse(RESOURCE_NAME)
    assert resource.inference_node_id == INFERENCE_NODE_ID
    assert resource.error_report_id == ERROR_REPORT_ID
    assert resource.resource_name == RESOURCE_NAME

    with pytest.raises(ValueError) as refusal:
        FileTransferResource.parse("inference-nodes/not-a-uuid/error-reports/x/package.zip")
    assert "inference-nodes/not-a-uuid/error-reports/x/package.zip" in str(refusal.value)
    assert (
        "inference-nodes/<inference_node_id>/error-reports/<error_report_id>/package.zip"
        in str(refusal.value)
    )


async def test_write_stages_the_bytes_and_reports_the_committed_size(tmp_path: Path) -> None:
    servicer, registry, _fail_transfer, transfer = await _servicer_with_one_transfer(tmp_path)

    response = await servicer.Write(
        _requests(
            bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=0, data=b"abc"),
            bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=3, data=b"def"),
            bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=6, finish_write=True),
        ),
        _ContextStub(),
    )

    assert response.committed_size == 6
    assert transfer.staging_path.read_bytes() == b"abcdef"
    assert registry.by_file_transfer_id(transfer.file_transfer_id).complete is True


async def test_the_staged_bytes_are_readable_only_by_this_account(tmp_path: Path) -> None:
    """The staged file is a zip of an error report package -- stack traces, logs -- lying
    in a temporary directory shared with whoever else has an account on this host."""
    staging_directory = tmp_path / "onprem-ai-file-transfers"
    servicer, _registry, _fail_transfer, transfer = await _servicer_with_one_transfer(
        staging_directory
    )

    await servicer.Write(
        _requests(
            bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=0, data=b"abc"),
            bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=3, finish_write=True),
        ),
        _ContextStub(),
    )

    assert transfer.staging_path.stat().st_mode & 0o777 == SCRATCH_FILE_MODE
    # The directory `retrieve-package` would have made is not made world-readable by the
    # fallback that covers it having gone missing since.
    assert staging_directory.stat().st_mode & 0o777 == SCRATCH_DIRECTORY_MODE


async def test_query_write_status_resumes_an_interrupted_write(tmp_path: Path) -> None:
    servicer, _registry, _fail_transfer, transfer = await _servicer_with_one_transfer(tmp_path)
    await servicer.Write(
        _requests(bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=0, data=b"abc")),
        _ContextStub(),
    )

    status = await servicer.QueryWriteStatus(
        bs.QueryWriteStatusRequest(resource_name=RESOURCE_NAME), _ContextStub()
    )
    assert status.committed_size == 3
    assert status.complete is False

    response = await servicer.Write(
        _requests(
            bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=3, data=b"def"),
            bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=6, finish_write=True),
        ),
        _ContextStub(),
    )
    assert response.committed_size == 6
    assert transfer.staging_path.read_bytes() == b"abcdef"


async def test_a_wrong_offset_is_refused_with_both_numbers(tmp_path: Path) -> None:
    servicer, _registry, fail_transfer, _transfer = await _servicer_with_one_transfer(tmp_path)

    write_requests = _requests(bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=99, data=b"x"))
    write_context = _ContextStub()
    with pytest.raises(_Aborted) as aborted:
        await servicer.Write(write_requests, write_context)
    assert aborted.value.code is grpc.StatusCode.INVALID_ARGUMENT
    assert "write_offset 99" in aborted.value.detail
    assert "committed 0 bytes" in aborted.value.detail
    # A resumable mistake: the transfer stays open so the node can ask and continue.
    assert fail_transfer.calls == []


async def test_an_unknown_resource_is_refused_by_name(tmp_path: Path) -> None:
    registry = FileTransferRegistry()
    servicer = ByteStreamServicer(
        registry,
        inference_node_is_connected=lambda _inference_node_id: True,
        fail_transfer=_FailureRecorder(registry),
        deployment_plan_transfers=DeploymentPlanTransfers(),
        document_object_store=MemoryDocumentObjectStore(),
    )
    write_requests = _requests(bs.WriteRequest(resource_name=RESOURCE_NAME, data=b"abc"))
    write_context = _ContextStub()
    with pytest.raises(_Aborted) as aborted:
        await servicer.Write(
            write_requests, write_context
        )
    assert aborted.value.code is grpc.StatusCode.NOT_FOUND
    assert RESOURCE_NAME in aborted.value.detail
    # The name is quoted, not spliced bare into the sentence.
    assert f"{RESOURCE_NAME!r}" in aborted.value.detail


async def test_an_upload_from_a_node_without_a_management_session_is_refused(
    tmp_path: Path,
) -> None:
    """The open transfer is the capability, and only while the node is connected here."""
    servicer, _registry, fail_transfer, _transfer = await _servicer_with_one_transfer(
        tmp_path, connected=False
    )

    write_requests = _requests(bs.WriteRequest(resource_name=RESOURCE_NAME, data=b"abc"))
    write_context = _ContextStub()
    with pytest.raises(_Aborted) as aborted:
        await servicer.Write(
            write_requests, write_context
        )
    assert aborted.value.code is grpc.StatusCode.PERMISSION_DENIED
    assert str(INFERENCE_NODE_ID) in aborted.value.detail
    assert "has no open connection to this control-plane backend instance" in aborted.value.detail
    # Still open: the node may reconnect and send it before the deadline.
    assert fail_transfer.calls == []


async def test_an_overdue_write_fails_the_transfer_before_it_aborts(tmp_path: Path) -> None:
    servicer, registry, fail_transfer, transfer = await _servicer_with_one_transfer(tmp_path)
    transfer.deadline = datetime.now(UTC) - timedelta(seconds=1)

    write_requests = _requests(bs.WriteRequest(resource_name=RESOURCE_NAME, data=b"abc"))
    write_context = _ContextStub()
    with pytest.raises(_Aborted) as aborted:
        await servicer.Write(
            write_requests, write_context
        )

    assert aborted.value.code is grpc.StatusCode.DEADLINE_EXCEEDED
    failed_id, reason = fail_transfer.calls[0]
    assert failed_id == transfer.file_transfer_id
    assert "10 minutes" in reason
    assert registry.open_file_transfer_ids() == []


async def test_the_two_hundred_mebibyte_cap_fails_the_transfer(tmp_path: Path) -> None:
    servicer, registry, fail_transfer, transfer = await _servicer_with_one_transfer(tmp_path)
    # One byte over the cap, without allocating 200 MiB of test data.
    transfer.committed_size = FILE_TRANSFER_MAXIMUM_BYTES

    with pytest.raises(_Aborted) as aborted:
        await servicer.Write(
            _requests(
                bs.WriteRequest(
                    resource_name=RESOURCE_NAME,
                    write_offset=FILE_TRANSFER_MAXIMUM_BYTES,
                    data=b"x",
                )
            ),
            _ContextStub(),
        )

    assert aborted.value.code is grpc.StatusCode.RESOURCE_EXHAUSTED
    # Operator-facing text: mebibytes, not a raw byte count (this becomes
    # `package_state_reason`).
    cap_mebibytes = FILE_TRANSFER_MAXIMUM_BYTES // (1 << 20)
    assert f"{cap_mebibytes} MiB" in aborted.value.detail
    assert f"{cap_mebibytes} MiB" in fail_transfer.calls[0][1]
    assert registry.open_file_transfer_ids() == []


PLAN_BYTES = b"services:\n  ___probe___:\n    image: ___probe___\n" * 20000
PLAN_DIGEST = "tree-" + hashlib.sha256(b"___probe___ deployment plan").hexdigest()


async def _servicer_with_one_plan_file(
    *, connected: bool = True, stored: bytes = PLAN_BYTES
) -> tuple[ByteStreamServicer, str, DeploymentPlanTransfers, list[float]]:
    """A node that was asked to fetch one plan file of ``len(PLAN_BYTES)`` bytes."""
    clock = [1000.0]
    plan_transfers = DeploymentPlanTransfers(monotonic=lambda: clock[0])
    document_object_store = MemoryDocumentObjectStore()
    await document_object_store.write_object(
        deployment_plan_object_key(PLAN_DIGEST, "compose.yaml"), stored
    )
    plan_transfers.observe_held(INFERENCE_NODE_ID, [])
    desired_state = pb.DesiredState()
    replica = desired_state.inference_service_replicas.add()
    replica.deployment_plan.deployment_plan_digest = PLAN_DIGEST
    replica.deployment_plan.files.add(
        relative_path="compose.yaml",
        size_bytes=len(PLAN_BYTES),
        sha256=hashlib.sha256(PLAN_BYTES).hexdigest(),
    )
    [request] = plan_transfers.desire(INFERENCE_NODE_ID, desired_state)
    registry = FileTransferRegistry()
    servicer = ByteStreamServicer(
        registry,
        inference_node_is_connected=lambda _inference_node_id: connected,
        fail_transfer=_FailureRecorder(registry),
        deployment_plan_transfers=plan_transfers,
        document_object_store=document_object_store,
    )
    return servicer, request.resource_name, plan_transfers, clock


async def _read(servicer: ByteStreamServicer, request: bs.ReadRequest) -> list[bytes]:
    return [response.data async for response in servicer.Read(request, _ContextStub())]


async def test_read_serves_a_requested_plan_file_in_contract_sized_chunks() -> None:
    servicer, resource_name, _plan_transfers, _clock = await _servicer_with_one_plan_file()

    chunks = await _read(servicer, bs.ReadRequest(resource_name=resource_name))

    assert b"".join(chunks) == PLAN_BYTES
    assert all(len(chunk) <= READ_CHUNK_BYTES for chunk in chunks)
    assert len(chunks) == -(-len(PLAN_BYTES) // READ_CHUNK_BYTES)


async def test_read_resumes_from_an_offset_and_honours_a_limit() -> None:
    servicer, resource_name, _plan_transfers, _clock = await _servicer_with_one_plan_file()

    chunks = await _read(
        servicer, bs.ReadRequest(resource_name=resource_name, read_offset=7, read_limit=11)
    )

    assert b"".join(chunks) == PLAN_BYTES[7:18]


async def test_read_of_a_file_nobody_asked_the_node_to_fetch_is_not_found() -> None:
    servicer, resource_name, _plan_transfers, _clock = await _servicer_with_one_plan_file()
    other = resource_name.replace("compose.yaml", "ai-deploy.yaml")

    with pytest.raises(_Aborted) as aborted:
        await _read(servicer, bs.ReadRequest(resource_name=other))

    assert aborted.value.code is grpc.StatusCode.NOT_FOUND
    assert f"{other!r}" in aborted.value.detail


async def test_read_after_the_transfer_deadline_is_not_found() -> None:
    servicer, resource_name, _plan_transfers, clock = await _servicer_with_one_plan_file()
    clock[0] += DEPLOYMENT_PLAN_FILE_TRANSFER_DEADLINE_SECONDS

    with pytest.raises(_Aborted) as aborted:
        await _read(servicer, bs.ReadRequest(resource_name=resource_name))

    assert aborted.value.code is grpc.StatusCode.NOT_FOUND
    assert "until that transfer's deadline" in aborted.value.detail


async def test_read_from_a_node_without_a_management_session_is_refused() -> None:
    servicer, resource_name, _plan_transfers, _clock = await _servicer_with_one_plan_file(
        connected=False
    )

    with pytest.raises(_Aborted) as aborted:
        await _read(servicer, bs.ReadRequest(resource_name=resource_name))

    assert aborted.value.code is grpc.StatusCode.PERMISSION_DENIED
    assert str(INFERENCE_NODE_ID) in aborted.value.detail


async def test_read_refuses_a_name_that_is_not_a_plan_file_by_its_grammar() -> None:
    servicer, _resource_name, _plan_transfers, _clock = await _servicer_with_one_plan_file()
    escaping = f"inference-nodes/{INFERENCE_NODE_ID}/deployment-plans/{PLAN_DIGEST}/../x"

    for malformed in (RESOURCE_NAME, escaping):
        with pytest.raises(_Aborted) as aborted:
            await _read(servicer, bs.ReadRequest(resource_name=malformed))
        assert aborted.value.code is grpc.StatusCode.INVALID_ARGUMENT
        assert f"{malformed!r}" in aborted.value.detail


async def test_read_past_the_end_names_the_offset_and_the_size() -> None:
    servicer, resource_name, _plan_transfers, _clock = await _servicer_with_one_plan_file()

    with pytest.raises(_Aborted) as aborted:
        await _read(
            servicer,
            bs.ReadRequest(resource_name=resource_name, read_offset=len(PLAN_BYTES) + 1),
        )

    assert aborted.value.code is grpc.StatusCode.OUT_OF_RANGE
    assert str(len(PLAN_BYTES) + 1) in aborted.value.detail
    assert str(len(PLAN_BYTES)) in aborted.value.detail


async def test_read_of_a_stored_copy_shorter_than_its_plan_is_data_loss() -> None:
    servicer, resource_name, _plan_transfers, _clock = await _servicer_with_one_plan_file(
        stored=PLAN_BYTES[:100]
    )

    with pytest.raises(_Aborted) as aborted:
        await _read(servicer, bs.ReadRequest(resource_name=resource_name))

    assert aborted.value.code is grpc.StatusCode.DATA_LOSS
    assert "ended after 100 bytes" in aborted.value.detail
    assert str(len(PLAN_BYTES)) in aborted.value.detail


# --- Fix round 1: concurrency, completion, disappearance, ordering and wording -------


async def test_a_malformed_resource_name_is_refused_before_the_registry_lookup(
    tmp_path: Path,
) -> None:
    """The grammar is checked first, so a malformed name never reaches the registry and
    never gets the generic "no transfer is open" NOT_FOUND wording."""
    registry = FileTransferRegistry()
    servicer = ByteStreamServicer(
        registry,
        inference_node_is_connected=lambda _inference_node_id: True,
        fail_transfer=_FailureRecorder(registry),
        deployment_plan_transfers=DeploymentPlanTransfers(),
        document_object_store=MemoryDocumentObjectStore(),
    )
    malformed = "inference-nodes/not-a-uuid/error-reports/x/package.zip"

    write_requests = _requests(bs.WriteRequest(resource_name=malformed, data=b"abc"))
    write_context = _ContextStub()
    with pytest.raises(_Aborted) as aborted:
        await servicer.Write(
            write_requests, write_context
        )

    assert aborted.value.code is grpc.StatusCode.INVALID_ARGUMENT
    assert malformed in aborted.value.detail
    assert RESOURCE_NAME_GRAMMAR in aborted.value.detail


async def test_concurrent_writes_to_one_resource_are_serialized(tmp_path: Path) -> None:
    """Two `Write`s racing for the same resource must never interleave into one file."""
    servicer, registry, fail_transfer, transfer = await _servicer_with_one_transfer(tmp_path)

    async def _write(payload: bytes):
        return await servicer.Write(
            _requests(
                bs.WriteRequest(
                    resource_name=RESOURCE_NAME,
                    write_offset=0,
                    data=payload,
                    finish_write=True,
                )
            ),
            _ContextStub(),
        )

    results = await asyncio.gather(
        _write(b"AAAAAAAAAA"), _write(b"BBBBBBBBBB"), return_exceptions=True
    )

    successes = [result for result in results if not isinstance(result, BaseException)]
    failures = [result for result in results if isinstance(result, BaseException)]
    assert len(successes) == 1
    assert len(failures) == 1
    assert isinstance(failures[0], _Aborted)
    assert failures[0].code is grpc.StatusCode.FAILED_PRECONDITION
    # Both offsets: the one this control plane holds, and the one the refused Write sent.
    assert "committed offset 0" in failures[0].detail
    assert "write_offset 0" in failures[0].detail
    staged = transfer.staging_path.read_bytes()
    assert staged in (b"AAAAAAAAAA", b"BBBBBBBBBB")
    assert len(staged) == 10
    assert registry.by_file_transfer_id(transfer.file_transfer_id).committed_size == 10
    assert fail_transfer.calls == []


async def test_a_write_after_finish_write_is_refused(tmp_path: Path) -> None:
    servicer, _registry, fail_transfer, transfer = await _servicer_with_one_transfer(tmp_path)
    await servicer.Write(
        _requests(
            bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=0, data=b"abc"),
            bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=3, finish_write=True),
        ),
        _ContextStub(),
    )
    assert transfer.complete is True

    with pytest.raises(_Aborted) as aborted:
        await servicer.Write(
            _requests(
                bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=3, data=b"def")
            ),
            _ContextStub(),
        )

    assert aborted.value.code is grpc.StatusCode.FAILED_PRECONDITION
    assert "committed" in aborted.value.detail
    assert "3" in aborted.value.detail
    assert transfer.staging_path.read_bytes() == b"abc"
    assert fail_transfer.calls == []


async def test_a_write_after_the_staged_file_disappears_is_refused(
    tmp_path: Path, caplog: pytest.LogCaptureFixture
) -> None:
    """A file the control plane already reported bytes for must never be silently
    recreated from empty -- that would regress `committed_size`, which the contract
    guarantees is non-decreasing.

    The reason an operator reads names the file transfer and the committed size only --
    the staging path is this host's own and not theirs to quote in a ticket -- and is
    logged beside it (CLAUDE.md error transparency).
    """
    servicer, registry, fail_transfer, transfer = await _servicer_with_one_transfer(tmp_path)
    await servicer.Write(
        _requests(bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=0, data=b"abc")),
        _ContextStub(),
    )
    assert transfer.committed_size == 3
    staging_path = transfer.staging_path
    staging_path.unlink()

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        with pytest.raises(_Aborted) as aborted:
            await servicer.Write(
                _requests(
                    bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=3, data=b"def")
                ),
                _ContextStub(),
            )

    assert aborted.value.code is grpc.StatusCode.NOT_FOUND
    assert "3" in aborted.value.detail
    assert str(staging_path) not in aborted.value.detail
    assert transfer.committed_size == 3
    assert transfer.staging_path.exists() is False
    failed_id, reason = fail_transfer.calls[0]
    assert failed_id == transfer.file_transfer_id
    assert str(transfer.file_transfer_id) in reason
    assert "3" in reason
    assert str(staging_path) not in reason
    assert any(str(staging_path) in line.getMessage() for line in caplog.records)


async def test_bytestream_is_served_on_the_real_management_grpc_server(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Proves `ByteStream` rides the real management gRPC server -- not just this
    module's direct in-process calls to the servicer -- by driving it through an actual
    `grpc.aio` channel the way the edge proxy forwards a node's call: plaintext HTTP/2
    carrying the inference node certificate, issued from a test root, in its metadata."""
    use_test_configuration_encryption_key(tmp_path, monkeypatch)
    engine, sessions = await create_sqlite_sessions(tmp_path / "bytestream-server.sqlite")
    await root_certificate_pem(sessions)
    inference_node_id = uuid.UUID(RESOURCE_NAME.split("/")[1])
    csr_pem, key_pem = certificate_signing_request()
    async with sessions() as database_session:
        database_session.add(inference_node_row(inference_node_id))
        await database_session.flush()
        issued = await issue_inference_node_certificate(
            database_session, inference_node_id, csr_pem, 30
        )
        await database_session.commit()
    identity = TestInferenceNodeIdentity(
        inference_node_id=inference_node_id,
        private_key_pem=key_pem,
        certificate_pem=issued.certificate_pem,
    )
    membership = InferenceNodeMembership(sessions)
    registry = FileTransferRegistry()
    servicer = ByteStreamServicer(
        registry,
        inference_node_is_connected=lambda _inference_node_id: True,
        fail_transfer=_FailureRecorder(registry),
        deployment_plan_transfers=DeploymentPlanTransfers(),
        document_object_store=MemoryDocumentObjectStore(),
        inference_node_membership=membership,
    )
    service = InferenceManagementService(
        desired_state_builder=object(), inference_node_membership=membership
    )
    server = ManagementServer(
        service=service,
        host="127.0.0.1",
        port=0,
        enrollment_port=0,
        byte_stream_servicer=servicer,
    )
    await server.start()
    channel = edge_channel(server.port, identity)
    try:
        stub = bs_grpc.ByteStreamStub(channel)
        with pytest.raises(grpc.RpcError) as error:
            await stub.QueryWriteStatus(
                bs.QueryWriteStatusRequest(resource_name=RESOURCE_NAME)
            )
        assert error.value.code() == grpc.StatusCode.NOT_FOUND
        assert RESOURCE_NAME in error.value.details()
    finally:
        await channel.close()
        await server.stop()
        await engine.dispose()


async def test_a_write_onto_a_truncated_staged_file_is_refused_with_both_sizes(
    tmp_path: Path, caplog: pytest.LogCaptureFixture
) -> None:
    """A staged file that lost bytes is as unusable as one that vanished.

    Appending to it would commit a size the file cannot back -- and a `QueryWriteStatus`
    has already promised the node the larger number -- so the transfer is stopped rather
    than continued over a hole. Both sizes are in the refusal: what the file holds and
    what this control plane had committed. The staging path is this host's own, not the
    operator's, so it is logged beside the reason instead of being named inside it
    (CLAUDE.md error transparency).
    """
    servicer, _registry, fail_transfer, transfer = await _servicer_with_one_transfer(tmp_path)
    await servicer.Write(
        _requests(
            bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=0, data=b"abcdefghij")
        ),
        _ContextStub(),
    )
    assert transfer.committed_size == 10
    staging_path = transfer.staging_path
    with staging_path.open("r+b") as staged_file:
        staged_file.truncate(4)

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        with pytest.raises(_Aborted) as aborted:
            await servicer.Write(
                _requests(
                    bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=10, data=b"klm")
                ),
                _ContextStub(),
            )

    assert aborted.value.code is grpc.StatusCode.NOT_FOUND
    assert "10" in aborted.value.detail
    assert "4" in aborted.value.detail
    assert str(staging_path) not in aborted.value.detail
    # `committed_size` never goes backwards, and the transfer is over.
    assert transfer.committed_size == 10
    failed_id, reason = fail_transfer.calls[0]
    assert failed_id == transfer.file_transfer_id
    assert str(transfer.file_transfer_id) in reason
    assert "10" in reason
    assert "4" in reason
    assert str(staging_path) not in reason
    assert any(str(staging_path) in line.getMessage() for line in caplog.records)


async def test_a_write_into_a_transfer_closed_underneath_leaves_no_staged_file(
    tmp_path: Path,
) -> None:
    """A first chunk creates the staged file; if the transfer was closed while that write
    was in flight, the file it just created belongs to nothing and nothing else would
    delete it -- staged bytes are not counted against the package cap."""
    servicer, registry, _fail_transfer, transfer = await _servicer_with_one_transfer(tmp_path)

    async def _closes_the_transfer_after_the_first_chunk():
        yield bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=0, data=b"abc")

    registry_close = registry.close

    class _ClosingRegistry:
        """Closes the transfer at the moment the servicer re-checks it, which is the race
        a superseding retrieval and the deadline sweep both create."""

        def __getattr__(self, name):
            return getattr(registry, name)

        def by_file_transfer_id(self, file_transfer_id: str):
            registry_close(file_transfer_id)
            return None

    servicer._registry = _ClosingRegistry()

    with pytest.raises(_Aborted) as aborted:
        await servicer.Write(_closes_the_transfer_after_the_first_chunk(), _ContextStub())

    assert aborted.value.code is grpc.StatusCode.NOT_FOUND
    assert repr(RESOURCE_NAME) in aborted.value.detail
    assert not transfer.staging_path.exists()


async def test_an_empty_finish_write_into_a_closed_transfer_is_refused(
    tmp_path: Path,
) -> None:
    """The recheck an empty-data finish_write used to skip: a closed transfer
    must not be marked complete by a Write that carries no bytes."""
    servicer, registry, _fail_transfer, transfer = await _servicer_with_one_transfer(tmp_path)

    async def _closes_between_requests():
        yield bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=0, data=b"abc")
        registry.close(transfer.file_transfer_id)
        yield bs.WriteRequest(
            resource_name=RESOURCE_NAME, write_offset=3, data=b"", finish_write=True
        )

    with pytest.raises(_Aborted) as aborted:
        await servicer.Write(_closes_between_requests(), _ContextStub())

    assert aborted.value.code is grpc.StatusCode.NOT_FOUND
    assert "was closed by this control-plane backend instance" in aborted.value.detail


async def test_a_staging_directory_replaced_under_the_transfer_is_refused(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The fence holds per write: a staging directory deleted and recreated by
    another account between two writes refuses the second write, not stages
    into the stranger's directory."""
    servicer, registry, _fail_transfer, transfer = await _servicer_with_one_transfer(tmp_path)
    await servicer.Write(
        _requests(bs.WriteRequest(resource_name=RESOURCE_NAME, write_offset=0, data=b"abc")),
        _ContextStub(),
    )
    # The fenced directory is replaced by a symlink pointing elsewhere --
    # exactly what a non-sticky temporary directory allows another account to
    # plant, and what the fence's per-write lstat exists to refuse.
    import shutil as shutil_module

    shutil_module.rmtree(transfer.staging_path.parent)
    # The target is irrelevant -- the fence refuses the link itself -- so an
    # existing directory outside the test tree keeps the link honest.
    transfer.staging_path.parent.symlink_to("/tmp")

    with pytest.raises(_Aborted) as aborted:
        await servicer.Write(
            _requests(
                bs.WriteRequest(
                    resource_name=RESOURCE_NAME,
                    write_offset=3,
                    data=b"def",
                    finish_write=True,
                )
            ),
            _ContextStub(),
        )

    assert aborted.value.code is grpc.StatusCode.RESOURCE_EXHAUSTED
    assert "could not stage its bytes" in aborted.value.detail
