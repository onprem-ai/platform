"""Direct unit tests of `FileTransferCoordinator`, underneath `retrieve-package` (docs/architecture/error-reports.md, "Retrieving a package").

`test_file_transfer_retrieve_package.py` exercises the coordinator through the HTTP
route; these tests exercise two guarantees the route depends on but cannot itself force:
`fail_transfer` never lets an exception escape -- the ByteStream servicer and the
deadline sweep both call it unguarded, and an exception there would replace a clean gRPC
status with an opaque UNKNOWN -- and `request_error_report_package` refuses to mint a
transfer for a row that does not exist.
"""

import logging
import os
import tempfile
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime
from pathlib import Path

import pytest

from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import (
    INFERENCE_NODE_PLANE,
    ErrorReportRecord,
    PackageLocation,
    PackageState,
    new_error_report_id,
)
from control_plane.error_reports.scratch import SCRATCH_DIRECTORY_MODE
from control_plane.error_reports.store import get_error_report_record, insert_error_report
from control_plane.file_transfers.coordinator import FileTransferCoordinator
from control_plane.file_transfers.domain import create_staging_root, staging_root
from control_plane.package_store import MemoryPackageStore

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


def _record(inference_node_id: uuid.UUID, error_report_id: str) -> ErrorReportRecord:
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
            code="container-exited",
            message="The container exited with status 1.",
            retryable=False,
            context={},
        ),
        involved_object_ids={},
        package_location=PackageLocation.INFERENCE_NODE,
        package_state=PackageState.AVAILABLE,
    )


class _CoordinatorFixture:
    def __init__(self, coordinator, sessions, inference_node_id: uuid.UUID, error_report_id: str) -> None:
        self.coordinator = coordinator
        self.sessions = sessions
        self.inference_node_id = inference_node_id
        self.error_report_id = error_report_id

    async def open_one_transfer(self) -> str:
        """Mint the one transfer these tests fail, and commit the row it left RETRIEVING."""
        async with self.sessions() as session:
            await self.coordinator.request_error_report_package(
                session,
                inference_node_id=self.inference_node_id,
                error_report_id=self.error_report_id,
            )
            await session.commit()
        (file_transfer_id,) = self.coordinator.registry.open_file_transfer_ids()
        return file_transfer_id


@pytest.fixture
async def coordinator_fixture(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[_CoordinatorFixture]:
    # Staged transfer files live under `tempfile.gettempdir()` now, so this test's are
    # kept out of the host's own temporary directory the way the harness keeps them.
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    _engine, sessions = await create_sqlite_sessions(tmp_path / "control-plane.sqlite")
    inference_node_id = uuid.uuid4()
    error_report_id = new_error_report_id()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        await insert_error_report(session, _record(inference_node_id, error_report_id))
        await session.commit()
    coordinator = FileTransferCoordinator(sessions, package_store=MemoryPackageStore())
    try:
        yield _CoordinatorFixture(coordinator, sessions, inference_node_id, error_report_id)
    finally:
        await coordinator.aclose()


async def test_request_error_report_package_raises_for_a_missing_row(
    coordinator_fixture: _CoordinatorFixture,
) -> None:
    async with coordinator_fixture.sessions() as session:
        with pytest.raises(LookupError, match="There is no error report missing-report"):
            await coordinator_fixture.coordinator.request_error_report_package(
                session,
                inference_node_id=coordinator_fixture.inference_node_id,
                error_report_id="missing-report",
            )


async def test_fail_transfer_survives_a_staged_file_it_cannot_delete(
    coordinator_fixture: _CoordinatorFixture,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    file_transfer_id = await coordinator_fixture.open_one_transfer()

    def _raise_unlink(self: Path, missing_ok: bool = False) -> None:
        raise OSError("Permission denied")

    monkeypatch.setattr(Path, "unlink", _raise_unlink)

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        await coordinator_fixture.coordinator.fail_transfer(
            file_transfer_id, "The node's stream ended."
        )

    # No exception escaped -- the line above is the assertion -- the row still moved, the
    # registry entry is gone, and the failure to delete the staged file was logged with
    # its complete reason rather than swallowed.
    assert coordinator_fixture.coordinator.registry.open_file_transfer_ids() == []
    async with coordinator_fixture.sessions() as session:
        record = await get_error_report_record(session, coordinator_fixture.error_report_id)
    assert record.package_state is PackageState.AVAILABLE
    assert record.package_state_reason == "The node's stream ended."
    assert "could not be deleted" in caplog.text
    assert "Permission denied" in caplog.text


async def test_fail_transfer_survives_a_session_factory_that_raises(
    coordinator_fixture: _CoordinatorFixture,
    caplog: pytest.LogCaptureFixture,
) -> None:
    file_transfer_id = await coordinator_fixture.open_one_transfer()

    def _raise_sessions() -> None:
        raise RuntimeError("the database is gone")

    # A second coordinator sharing the same registry, standing in for "the row could not
    # be updated" without touching the coordinator's private attributes.
    broken_coordinator = FileTransferCoordinator(
        _raise_sessions,
        package_store=MemoryPackageStore(),
        registry=coordinator_fixture.coordinator.registry,
    )

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        await broken_coordinator.fail_transfer(file_transfer_id, "The node's stream ended.")

    # No exception escaped, the reason was logged, and the registry entry is gone even
    # though the row could not be updated to say so.
    assert coordinator_fixture.coordinator.registry.open_file_transfer_ids() == []
    assert "could not be updated" in caplog.text
    assert "the database is gone" in caplog.text
    async with coordinator_fixture.sessions() as session:
        record = await get_error_report_record(session, coordinator_fixture.error_report_id)
    # The row was never updated -- it is stuck exactly where minting left it, RETRIEVING --
    # because the only session that could have moved it back is the one that raised.
    assert record.package_state is PackageState.RETRIEVING


async def test_the_staging_root_is_fenced_on_the_first_and_on_every_later_creation(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """`mkdir` applies its mode only when it creates the directory, so the second call is
    the one that has to be checked: a directory opened up by anything would otherwise stay
    open for the life of the host."""
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))

    directory = await create_staging_root()

    assert directory == staging_root()
    assert directory.stat().st_mode & 0o777 == SCRATCH_DIRECTORY_MODE
    os.chmod(directory, 0o777)

    assert await create_staging_root() == directory
    assert directory.stat().st_mode & 0o777 == SCRATCH_DIRECTORY_MODE


async def test_a_symbolic_link_where_the_staging_root_belongs_is_refused(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The name never changes and the temporary directory is shared, so another account
    can be sitting on it; staging through their link would hand them the package."""
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    somewhere_else = tmp_path / "somewhere-else"
    somewhere_else.mkdir()
    staging_root().symlink_to(somewhere_else, target_is_directory=True)

    with pytest.raises(RuntimeError) as refused:
        await create_staging_root()

    assert str(staging_root()) in str(refused.value)
    assert "symbolic link" in str(refused.value)
    assert "PermissionError" in str(refused.value)
    assert list(somewhere_else.iterdir()) == []


async def test_a_staging_root_another_account_owns_is_refused(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """An unprivileged test cannot make a directory owned by somebody else, so the other
    half of the comparison is moved instead: this process claims to be a uid that does not
    own what is there, which is the same question `os.lstat` answers on a real host."""
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    staging_root().mkdir()
    monkeypatch.setattr(os, "getuid", lambda: os.stat(staging_root()).st_uid + 1)

    with pytest.raises(RuntimeError) as refused:
        await create_staging_root()

    assert str(staging_root()) in str(refused.value)
    assert str(os.stat(staging_root()).st_uid) in str(refused.value)
    assert "PermissionError" in str(refused.value)
