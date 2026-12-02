"""The 2 GiB cap, now that the bytes are in object storage (docs/architecture/error-reports.md, "Storage on the control plane").

The cap is computed from ``package_size_bytes`` in PostgreSQL exactly as before -- the
bucket is never listed to decide what to delete. What changed is the deletion: the package
files go first, and the row is marked only once they are gone, so a row never says a
package was deleted while its bytes are still charged for.

The sweep has one home: ``test_error_report_collector.py`` covers the collector that calls
it, and every behaviour of ``evict_packages_over_cap`` itself is asserted here.
"""

from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.collector import evict_packages_over_cap
from control_plane.error_reports.domain import (
    CONTROL_PLANE_PLANE,
    ErrorReportRecord,
    PackageLocation,
    PackageState,
    new_error_report_id,
)
from control_plane.error_reports.store import (
    get_error_report,
    held_package_bytes,
    insert_error_report,
    mark_available,
)
from control_plane.package_store import MemoryPackageStore, PackageStoreError

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


class RefusingPackageStore(MemoryPackageStore):
    """A store whose deletions fail, with the complete reason an operator would see.

    ``refused_error_report_ids`` of ``None`` refuses every deletion; a set refuses those
    packages only, which is how a sweep that must carry on past one is tested.
    """

    def __init__(self, refused_error_report_ids: set[str] | None = None) -> None:
        super().__init__()
        self.refused_error_report_ids = refused_error_report_ids

    async def delete_package(self, error_report_id: str) -> int:
        if (
            self.refused_error_report_ids is not None
            and error_report_id not in self.refused_error_report_ids
        ):
            return await super().delete_package(error_report_id)
        raise PackageStoreError(
            "Object storage at http://object-storage:9000 could not delete the package files of "
            f"error-reports/{error_report_id}/ in bucket onprem-ai-control-plane (HTTP 403, "
            "AccessDenied): the key has no write grant on this bucket"
        )


def _record(error_report_id: str, occurred_at: datetime, **overrides) -> ErrorReportRecord:
    return ErrorReportRecord(
        error_report_id=error_report_id,
        occurred_at=occurred_at,
        last_occurred_at=occurred_at,
        plane=CONTROL_PLANE_PLANE,
        domain="inference-services",
        operation="POST /api/v1/inference-services/deploy",
        error=ErrorDetailView(
            code="unexpected-exception", message="boom", retryable=False, context={}
        ),
        exception_class_name="builtins.RuntimeError",
        source_file="control_plane/inference_services.py",
        source_function="deploy_inference_service",
        source_line=433,
        involved_object_ids={},
        package_location=PackageLocation.CONTROL_PLANE,
        **overrides,
    )


async def _held_package(
    sessions: async_sessionmaker[AsyncSession],
    store: MemoryPackageStore,
    *,
    hours_ago: int,
    byte_size: int,
) -> str:
    error_report_id = new_error_report_id()
    await store.put_bytes(error_report_id, "stack_trace.txt", b"x" * byte_size)
    async with sessions() as session:
        await insert_error_report(
            session,
            _record(error_report_id, datetime.now(UTC) - timedelta(hours=hours_ago)),
        )
        await mark_available(
            session,
            error_report_id,
            package_size_bytes=byte_size,
            package_files=[
                {"path": "stack_trace.txt", "byte_size": byte_size, "description": "frames"}
            ],
        )
        await session.commit()
    return error_report_id


@pytest.mark.asyncio
async def test_the_oldest_packages_files_are_deleted_until_the_plane_is_under_its_cap(
    tmp_path: Path,
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "eviction.sqlite")
    store = MemoryPackageStore()
    oldest = await _held_package(sessions, store, hours_ago=3, byte_size=600)
    newest = await _held_package(sessions, store, hours_ago=1, byte_size=600)

    async with sessions() as session:
        # What the Configuration page shows, and what the cap is compared against.
        assert await held_package_bytes(session) == 1200

    async with sessions() as session:
        await evict_packages_over_cap(
            session, store, cap_bytes=1000
        )
        await session.commit()

    async with sessions() as session:
        # The evicted package's bytes stop counting the moment its files are gone.
        assert await held_package_bytes(session) == 600

    assert await store.list_names(oldest) == []
    assert await store.list_names(newest) == ["stack_trace.txt"]
    async with sessions() as session:
        evicted = await get_error_report(session, oldest)
        kept = await get_error_report(session, newest)
    assert evicted.package_state == PackageState.EVICTED
    assert "under the configured cap" in evicted.package_state_reason
    assert evicted.package_size_bytes == 0
    assert kept.package_state == PackageState.AVAILABLE
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_package_whose_files_cannot_be_deleted_keeps_its_row_and_is_tried_again(
    tmp_path: Path, caplog: pytest.LogCaptureFixture
) -> None:
    """The row is marked only after the bytes are gone (error-reports.md, "Storage on the control plane"), and the complete
    reason is logged so an engineer can see why a plane stays over its cap."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "refused.sqlite")
    store = RefusingPackageStore()
    held = await _held_package(sessions, store, hours_ago=3, byte_size=2000)

    with caplog.at_level("ERROR", logger="uvicorn.error"):
        async with sessions() as session:
            await evict_packages_over_cap(
                session, store, cap_bytes=1000
            )
            await session.commit()

    async with sessions() as session:
        untouched = await get_error_report(session, held)
    assert untouched.package_state == PackageState.AVAILABLE
    assert untouched.package_size_bytes == 2000
    assert "AccessDenied" in caplog.text
    assert "no write grant" in caplog.text
    assert "next sweep tries again" in caplog.text
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_package_that_is_already_gone_from_object_storage_is_still_marked(
    tmp_path: Path,
) -> None:
    """A collector that died after storing nothing leaves a row with no files; the sweep
    must mark it rather than stop on it."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "gone.sqlite")
    store = MemoryPackageStore()
    held = await _held_package(sessions, store, hours_ago=3, byte_size=2000)
    store.package_files.clear()

    async with sessions() as session:
        await evict_packages_over_cap(
            session, store, cap_bytes=1000
        )
        await session.commit()

    async with sessions() as session:
        assert (await get_error_report(session, held)).package_state == PackageState.EVICTED
    await engine.dispose()


@pytest.mark.asyncio
async def test_one_package_that_cannot_be_deleted_does_not_end_the_sweep(
    tmp_path: Path,
) -> None:
    """The next-oldest is evicted instead, so one refused package cannot keep a plane
    over its cap for ever (ruling 6)."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "carries-on.sqlite")
    store = RefusingPackageStore()
    oldest = await _held_package(sessions, store, hours_ago=3, byte_size=600)
    store.refused_error_report_ids = {oldest}
    middle = await _held_package(sessions, store, hours_ago=2, byte_size=600)
    newest = await _held_package(sessions, store, hours_ago=1, byte_size=600)

    async with sessions() as session:
        await evict_packages_over_cap(
            session, store, cap_bytes=1300
        )
        await session.commit()

    # The refused package keeps its files and its row: nothing was subtracted, and the
    # next sweep tries it again.
    assert await store.list_names(oldest) == ["stack_trace.txt"]
    assert await store.list_names(middle) == []
    assert await store.list_names(newest) == ["stack_trace.txt"]
    async with sessions() as session:
        assert (await get_error_report(session, oldest)).package_state == (
            PackageState.AVAILABLE
        )
        assert (await get_error_report(session, middle)).package_state == (
            PackageState.EVICTED
        )
        assert (await get_error_report(session, newest)).package_state == (
            PackageState.AVAILABLE
        )
    await engine.dispose()


