"""One harness for both file transfer test modules: retrieval (Task 2) and completion
(Task 3).

It is the real control plane minus the two things a unit test must not need: a live gRPC
server (the management service is a stub that records what would have been sent) and an
inference node (the tests stage the bytes a node would have uploaded). Everything else --
the router, `require_user`, the SQLite session factory, the coordinator, the registry --
is the production object.
"""

import hashlib
import tempfile
import uuid
import zipfile
from collections.abc import AsyncIterator
from datetime import UTC, datetime
from pathlib import Path

import pytest
from httpx import ASGITransport, AsyncClient
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import (
    CONTROL_PLANE_PLANE,
    INFERENCE_NODE_PLANE,
    ErrorReportRecord,
    PackageLocation,
    PackageState,
    new_error_report_id,
)
from control_plane.error_reports.seed import configure_error_reports
from control_plane.error_reports.store import insert_error_report, mark_available
from control_plane.file_transfers.coordinator import FileTransferCoordinator
from control_plane.file_transfers.domain import staging_root
from control_plane.package_store import MemoryPackageStore
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role


class ManagementServiceStub:
    """Records what would have gone down a node's management stream.

    `connected` and `send_succeeds` are independent: a stream can be connected --
    `has_connected_stream` says so -- yet end between that check and the send, the way a
    node's management stream can drop mid-request. That is `send_succeeds=False`.
    """

    def __init__(self, *, connected: bool = True, send_succeeds: bool = True) -> None:
        self.connected = connected
        self.send_succeeds = send_succeeds
        self.sent: list[tuple[uuid.UUID, pb.FileTransferRequest]] = []

    def has_connected_stream(self, inference_node_id: uuid.UUID) -> bool:
        return self.connected

    async def send_file_transfer_request(
        self, inference_node_id: uuid.UUID, file_transfer_request: pb.FileTransferRequest
    ) -> bool:
        if not self.connected or not self.send_succeeds:
            return False
        self.sent.append((inference_node_id, file_transfer_request))
        return True


class StagedUpload(BaseModel):
    """The zip a test staged where the ByteStream server would have staged it."""

    model_config = ConfigDict(extra="forbid", strict=True, arbitrary_types_allowed=True)

    path: Path
    byte_size: int
    sha256: str


class FileTransferHarness(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True, arbitrary_types_allowed=True)

    client: AsyncClient
    sessions: async_sessionmaker[AsyncSession]
    coordinator: FileTransferCoordinator
    management_service: ManagementServiceStub
    inference_node_id: uuid.UUID
    node_error_report_id: str
    control_plane_error_report_id: str
    package_store: MemoryPackageStore
    staging_directory: Path

    def stage(
        self, file_transfer_id: str, files: dict[str, str], *, finish_write: bool = True
    ) -> StagedUpload:
        """Write the zip an inference node would have uploaded, entry names as given.

        The names are written verbatim, so a test can stage `../../etc/passwd` and prove
        the unpacker refuses it. `finish_write=False` leaves the transfer as an upload
        that stopped mid-stream: the bytes are on disk, but the ByteStream server never
        saw `finish_write`, so the transfer is not complete.
        """
        self.staging_directory.mkdir(parents=True, exist_ok=True)
        path = self.staging_directory / f"{file_transfer_id}.zip"
        with zipfile.ZipFile(path, "w", compression=zipfile.ZIP_DEFLATED) as archive:
            for name, content in files.items():
                archive.writestr(name, content)
        payload = path.read_bytes()
        staged = StagedUpload(
            path=path, byte_size=len(payload), sha256=hashlib.sha256(payload).hexdigest()
        )
        if finish_write:
            self.finish_write(file_transfer_id, staged.byte_size)
        return staged

    def finish_write(self, file_transfer_id: str, committed_size: int) -> None:
        """Leave the open transfer as the ByteStream server's `finish_write` leaves it."""
        transfer = self.coordinator.registry.by_file_transfer_id(file_transfer_id)
        if transfer is not None:
            transfer.committed_size = committed_size
            transfer.complete = True


def node_report(inference_node_id: uuid.UUID, error_report_id: str) -> ErrorReportRecord:
    """One error report an inference node wrote, as its row arrived through the ingest."""
    occurred_at = datetime(2026, 9, 7, 10, 0, tzinfo=UTC)
    return ErrorReportRecord(
        error_report_id=error_report_id,
        occurred_at=occurred_at,
        last_occurred_at=occurred_at,
        plane=INFERENCE_NODE_PLANE,
        inference_node_id=inference_node_id,
        domain="inference-services",
        operation="reconcile inference service replica",
        error=ErrorDetailView(
            code="container-exited", message="The container exited with status 1.",
            retryable=False, context={},
        ),
        involved_object_ids={},
        package_location=PackageLocation.INFERENCE_NODE,
        package_state=PackageState.AVAILABLE,
    )


async def build_harness(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    *,
    connected: bool = True,
    send_succeeds: bool = True,
) -> AsyncIterator[FileTransferHarness]:
    """The harness, as an async generator a fixture yields from."""
    from control_plane.config import settings

    # The same secret every fixture in this suite writes (see test_error_report_commands.py):
    # `control_plane.main` reads it once, at import time, to build `SessionMiddleware`.
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    # One temporary directory for this test: staged transfer files and the scratch a
    # package is unpacked into both resolve through `tempfile.gettempdir()`, so pointing
    # it here is what makes `stage()` write where the ByteStream server writes.
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    _engine, sessions = await create_sqlite_sessions(tmp_path / "control-plane.sqlite")
    inference_node_id = uuid.uuid4()
    node_error_report_id = new_error_report_id()
    control_plane_error_report_id = new_error_report_id()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        await insert_error_report(session, node_report(inference_node_id, node_error_report_id))
        control_plane_record = node_report(inference_node_id, control_plane_error_report_id)
        await insert_error_report(
            session,
            control_plane_record.model_copy(
                update={
                    "plane": CONTROL_PLANE_PLANE,
                    "inference_node_id": None,
                    "package_location": PackageLocation.CONTROL_PLANE,
                }
            ),
        )
        await mark_available(
            session, control_plane_error_report_id, package_size_bytes=10, package_files=[]
        )
        await session.commit()

    package_store = MemoryPackageStore()
    # The same store the lifespan hands the process, so `download-package` and `get` read
    # back exactly what a completed transfer stored (docs/architecture/error-reports.md, "Retrieving a package").
    configure_error_reports(package_store=package_store)
    coordinator = FileTransferCoordinator(sessions, package_store=package_store)
    management_service = ManagementServiceStub(
        connected=connected, send_succeeds=send_succeeds
    )
    fastapi_app.state.file_transfer_coordinator = coordinator
    fastapi_app.state.inference_management_service = management_service

    async def _session_override() -> AsyncIterator[AsyncSession]:
        async with sessions() as session:
            yield session

    fastapi_app.dependency_overrides[get_session] = _session_override
    administrator = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = lambda: administrator
    try:
        async with AsyncClient(
            transport=ASGITransport(app=fastapi_app), base_url="http://control-plane"
        ) as client:
            yield FileTransferHarness(
                client=client,
                sessions=sessions,
                coordinator=coordinator,
                management_service=management_service,
                inference_node_id=inference_node_id,
                node_error_report_id=node_error_report_id,
                control_plane_error_report_id=control_plane_error_report_id,
                package_store=package_store,
                staging_directory=staging_root(),
            )
    finally:
        await coordinator.aclose()
        configure_error_reports()
        fastapi_app.dependency_overrides.clear()
        for attribute in ("file_transfer_coordinator", "inference_management_service"):
            if hasattr(fastapi_app.state, attribute):
                delattr(fastapi_app.state, attribute)
