"""The lifespan installs error report capture, and takes it out again (docs/architecture/error-reports.md, "Capture in two stages").

The acceptance test drives the application through its middleware; nothing there runs the
lifespan, so this module is what proves that a real backend instance -- not a test that
configured the rings itself -- has a log ring on its loggers, a metrics sampler running,
and the writer pointed at its session factory. It also proves the reverse: a process that
shuts down leaves no handler behind and no sampler task running.
"""

import asyncio
import logging
import tempfile
from datetime import UTC, datetime, timedelta
from typing import AsyncIterator

import pytest

from control_plane.config import REQUIRED_SECRET_FILES, settings
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports import seed as seed_module
from control_plane.error_reports.domain import (
    CONTROL_PLANE_PLANE,
    ErrorReportRecord,
    PackageLocation,
    PackageState,
    new_error_report_id,
)
from control_plane.error_reports.rings import LogRingHandler, MetricsSampler
from control_plane.error_reports.seed import (
    configured_api_access_ring,
    connection_message_ring,
)
from control_plane.error_reports.store import (
    get_error_report,
    insert_error_report,
    mark_available,
)
from control_plane.models import ControlPlaneSettingsRow
from control_plane.package_store import MemoryPackageStore

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


class _NotificationBusStub:
    def __init__(self) -> None:
        self.closed = False

    async def verify_connection(self) -> None:
        return None

    async def subscribe_to_inference_node_state_changes(self) -> AsyncIterator[object]:
        while True:  # a subscription that never yields, cancelled on shutdown
            await asyncio.sleep(3600)
        yield  # pragma: no cover - unreachable, makes this an async generator

    async def close(self) -> None:
        self.closed = True


class _CacheStub:
    """Both Redis caches the lifespan builds, answering as an empty Redis does: the app
    state keeps them after the lifespan ends, so later tests in the process read them."""

    async def verify_connection(self) -> None:
        return None

    async def close(self) -> None:
        return None

    async def read_all_latest_telemetry(self) -> list[dict]:
        return []

    async def read_replica_progress(self, _inference_node_ids) -> dict:
        return {}

    async def read_transfer_progress(self, _inference_node_ids) -> dict:
        return {}


class _ConsoleLogBufferStub:
    """The replay window and its exchanges, as the lifespan needs them faked."""

    async def verify_connection(self) -> None:
        return None

    async def append(self, _record) -> None:
        return None

    async def read_from(self, _console_log_stream_id, *, after_sequence: int = 0) -> list:
        return []

    async def close(self) -> None:
        return None


class _ConsoleLogBusStub:
    """The console log chunk bus, as the lifespan needs it faked."""

    def __init__(self) -> None:
        self.closed = False

    async def verify_connection(self) -> None:
        return None

    async def publish(self, _record) -> None:
        return None

    async def subscribe(self) -> AsyncIterator[object]:
        while True:  # a subscription that never yields, cancelled on shutdown
            await asyncio.sleep(3600)
        yield  # pragma: no cover - unreachable, makes this an async generator

    async def close(self) -> None:
        self.closed = True


class _ControlPlaneInstanceRegistryStub:
    def __init__(self, _session_factory) -> None:
        pass

    async def register_cp_backend_instance(self) -> None:
        return None

    async def maintain_cp_backend_instance_lease(self) -> None:
        await asyncio.sleep(3600)

    async def follow_management_address(self, _on_management_address_moved) -> None:
        # Runs until the lifespan cancels it at shutdown, as the real one does.
        await asyncio.Event().wait()

    async def read_control_plane_topology(self):  # pragma: no cover - never called here
        raise AssertionError("the topology is not read in this test")

    async def stop(self) -> None:
        return None


class _ManagementServerStub:
    def __init__(self, service, *, byte_stream_servicer) -> None:
        self.service = service
        self.byte_stream_servicer = byte_stream_servicer

    async def start(self) -> None:
        return None

    async def stop(self) -> None:
        return None


class _AsyncCloseableStub:
    def __init__(self, *_args, **_kwargs) -> None:
        pass

    async def aclose(self) -> None:
        return None


@pytest.fixture
def application(tmp_path, monkeypatch: pytest.MonkeyPatch):
    """``control_plane.main`` with everything outside this process stubbed out."""
    # The real lifespan verifies every secret before it builds anything, so this
    # fixture provides all of them rather than only the session key the middleware needs.
    for environment_variable, attribute_name in REQUIRED_SECRET_FILES:
        secret_path = tmp_path / attribute_name
        secret_path.write_text(f"test-{environment_variable}", encoding="utf-8")
        monkeypatch.setattr(settings, attribute_name, str(secret_path))
    # Scratch under the test's own temporary directory, and a package store that needs no
    # object storage: what this module proves is the wiring, not the store.
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))

    from control_plane import main

    package_store = MemoryPackageStore()
    monkeypatch.setattr(main, "build_package_store", lambda: package_store)

    monkeypatch.setattr(main, "create_control_plane_notification_bus", _NotificationBusStub)
    monkeypatch.setattr(main, "create_inference_node_telemetry_cache", _CacheStub)
    monkeypatch.setattr(main, "create_inference_node_observed_progress_cache", _CacheStub)
    monkeypatch.setattr(main, "create_console_log_buffer", _ConsoleLogBufferStub)
    monkeypatch.setattr(main, "create_console_log_bus", _ConsoleLogBusStub)
    monkeypatch.setattr(main, "create_software_update_bus", _ConsoleLogBusStub)
    monkeypatch.setattr(
        main, "ControlPlaneInstanceRegistry", _ControlPlaneInstanceRegistryStub
    )
    monkeypatch.setattr(
        main,
        "ManagementServer",
        lambda service, *, byte_stream_servicer: _ManagementServerStub(
            service, byte_stream_servicer=byte_stream_servicer
        ),
    )

    async def _no_root(_session_factory) -> None:
        # The root certificate lives in the database this test has none of; the
        # certificate authority has its own tests (test_certificate_authority.py).
        return None

    monkeypatch.setattr(main, "require_active_root", _no_root)

    def _no_certificate_maintenance(_session_factory):
        # The pass reads the database this test has none of; it has its own tests.
        async def _idle() -> None:
            await asyncio.Event().wait()

        return asyncio.create_task(_idle())

    monkeypatch.setattr(
        main, "start_certificate_maintenance_runner", _no_certificate_maintenance
    )
    monkeypatch.setattr(main, "LicenseValidationClient", _AsyncCloseableStub)
    monkeypatch.setattr(main, "ModelStorageBroker", _AsyncCloseableStub)
    monkeypatch.setattr(main, "configure_socketio", lambda *_args, **_kwargs: None)

    async def _no_socketio_tasks() -> None:
        return None

    monkeypatch.setattr(main, "start_socketio_background_tasks", _no_socketio_tasks)
    monkeypatch.setattr(main, "stop_socketio_background_tasks", _no_socketio_tasks)

    async def _schema_matches(_engine) -> None:
        # The schema guard reads the live database; this test has none, and the guard
        # has its own tests (test_schema_verification.py).
        return None

    monkeypatch.setattr(main, "require_matching_database_schema", _schema_matches)

    # ``engine.dispose()`` on the shared engine is left real: it never opened a
    # connection in this test, and disposing an idle pool is a no-op.
    return main


def _log_ring_handlers() -> list[LogRingHandler]:
    named = ["", "uvicorn", "uvicorn.error", "uvicorn.access"]
    return [
        handler
        for logger_name in named
        for handler in logging.getLogger(logger_name).handlers
        if isinstance(handler, LogRingHandler)
    ]


def _metrics_sampler_tasks() -> list[asyncio.Task]:
    return [
        task
        for task in asyncio.all_tasks()
        if task.get_name() == "error-report-metrics-sampler"
    ]


def _file_transfer_deadline_tasks() -> list[asyncio.Task]:
    return [
        task for task in asyncio.all_tasks() if task.get_name() == "file-transfer-deadlines"
    ]


@pytest.mark.asyncio
async def test_the_lifespan_installs_error_report_capture(application, monkeypatch) -> None:
    samplers: list[MetricsSampler] = []
    constructor_arguments: list[dict] = []

    class _RecordingMetricsSampler(MetricsSampler):
        def __init__(self, ring, **keyword_arguments) -> None:
            super().__init__(ring, **keyword_arguments)
            self.ring = ring
            samplers.append(self)
            constructor_arguments.append(keyword_arguments)

    monkeypatch.setattr(application, "MetricsSampler", _RecordingMetricsSampler)

    assert not _log_ring_handlers(), "a previous test left a log ring installed"

    async with application.lifespan(application.fastapi_app):
        # The writer has this process's collaborators, and the one ring the HTTP path
        # records into is the one a package is rendered from.
        assert configured_api_access_ring() is application.api_access_ring
        assert connection_message_ring() is not None
        assert seed_module._database_sessions is application.session_factory
        assert seed_module._collector_spawner is not None
        # The one store this process writes packages to; the collector, being another
        # process, builds its own.
        assert seed_module._package_store is application.fastapi_app.state.package_store

        installed = _log_ring_handlers()
        assert installed, "the lifespan installed no log ring"
        assert seed_module._log_ring is installed[0]
        # Every logger this package writes through reaches exactly one ring: a line the
        # operator sees once must not appear twice in log_tail.txt.
        logging.getLogger("uvicorn.error").error("a line for the error report ring")
        recorded = [
            line
            for line in seed_module._log_ring.snapshot()
            if "a line for the error report ring" in line.text
        ]
        assert len(recorded) == 1
        assert " ERROR " in recorded[0].text  # the formatter the lifespan set

        assert len(samplers) == 1
        assert samplers[0].ring is seed_module._metrics_ring
        assert len(_metrics_sampler_tasks()) == 1
        counts = constructor_arguments[0]
        assert await counts["connected_inference_node_count"]() == 0
        assert await counts["socketio_client_count"]() == 0

        # Nothing else ever ends an inference node file transfer, so the sweep must be
        # running in a real backend instance -- and gone again when it stops.
        assert len(_file_transfer_deadline_tasks()) == 1

    # And out again: no handler on any logger, no sampler task, no sweep, no configuration.
    assert not _log_ring_handlers()
    assert not _metrics_sampler_tasks()
    assert not _file_transfer_deadline_tasks()
    assert configured_api_access_ring() is None
    assert connection_message_ring() is None
    assert seed_module._database_sessions is None
    assert seed_module._package_store is None
    assert not hasattr(application.fastapi_app.state, "package_store")


@pytest.mark.asyncio
async def test_startup_sweeps_the_scratch_a_stopped_backend_instance_left(
    application, monkeypatch, tmp_path
) -> None:
    """A collector is a child of one backend instance, and its scratch outlives both.

    Nothing else removes it: a container's temporary directory has no sweeper, and package
    2 does not add one. Without this, a plane whose instances are replaced often fills its
    disk with packages that are already in object storage or already lost.
    """
    import os
    import time

    from control_plane.error_reports.scratch import create_scratch_directory

    orphaned = await create_scratch_directory("left-by-an-instance-that-stopped")
    (orphaned / "stack_trace.txt").write_text("RuntimeError: boom\n", encoding="utf-8")
    long_ago = time.time() - 3600
    os.utime(orphaned, (long_ago, long_ago))
    being_collected = await create_scratch_directory("collected-right-now")

    async with application.lifespan(application.fastapi_app):
        assert not orphaned.exists()
        # A collection a live backend instance may still be finishing is not touched: the
        # age is the collector's own time limit.
        assert being_collected.is_dir()


@pytest.mark.asyncio
async def test_object_storage_that_cannot_be_reached_fails_startup_with_the_reason(
    application, monkeypatch
) -> None:
    """A control plane that cannot reach its object storage cannot collect one error
    report package, and an operator learns that now rather than at the first failure
    The reason is the store's own, complete and without a credential.
    """
    from control_plane.package_store import PackageStoreError

    refusal = (
        "Object storage at http://objects.example.com refused HeadBucket on bucket "
        "onprem-ai-control-plane (NoSuchBucket, HTTP 404): The specified bucket does not "
        "exist."
    )

    class _UnreachablePackageStore(MemoryPackageStore):
        async def check_reachable(self) -> None:
            raise PackageStoreError(refusal)

    monkeypatch.setattr(application, "build_package_store", _UnreachablePackageStore)

    with pytest.raises(PackageStoreError) as failure:
        async with application.lifespan(application.fastapi_app):
            raise AssertionError("the lifespan must not have started")

    assert str(failure.value) == refusal
    # And it left nothing configured behind it.
    assert seed_module._package_store is None
    assert not _log_ring_handlers()


@pytest.mark.asyncio
async def test_shutdown_waits_a_bounded_time_for_seeds_and_then_says_so(
    application, monkeypatch, caplog
) -> None:
    monkeypatch.setattr(application, "SEED_DRAIN_TIMEOUT_SECONDS", 0.05)

    async def _never_finishes() -> None:
        await asyncio.sleep(3600)

    monkeypatch.setattr(application, "drain_seed_tasks", _never_finishes)

    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        async with application.lifespan(application.fastapi_app):
            pass

    assert any(
        "error report seeds still being written" in record.getMessage()
        and "stays PENDING until a collector finishes it" in record.getMessage()
        for record in caplog.records
    )
    # A drain that ran out of time must not skip the steps after it.
    assert not _log_ring_handlers()
    assert not _metrics_sampler_tasks()
    assert configured_api_access_ring() is None


def test_the_log_ring_reaches_uvicorn_loggers_that_do_not_propagate(monkeypatch) -> None:
    """Uvicorn's own logging configuration is what runs in production (docs/architecture/error-reports.md, "Capture in two stages").

    It sets ``propagate = False`` on ``uvicorn`` and on ``uvicorn.access``, so records
    written through ``uvicorn.error`` -- which is every line this package writes -- never
    reach the root logger. A ring installed only there would be empty in production and
    full in the tests, which is the worst of both.
    """
    uvicorn_logger = logging.getLogger("uvicorn")
    access_logger = logging.getLogger("uvicorn.access")
    monkeypatch.setattr(uvicorn_logger, "propagate", False)
    monkeypatch.setattr(access_logger, "propagate", False)

    from control_plane.main import install_log_ring

    log_ring_handler = LogRingHandler()
    installed_on = install_log_ring(log_ring_handler)
    try:
        assert [logger.name for logger in installed_on] == ["root", "uvicorn", "uvicorn.access"]
        logging.getLogger("uvicorn.error").error("one line, through uvicorn.error")
        recorded = [
            line
            for line in log_ring_handler.snapshot()
            if "one line, through uvicorn.error" in line.text
        ]
        assert len(recorded) == 1
    finally:
        for logger in installed_on:
            logger.removeHandler(log_ring_handler)


def test_the_log_ring_is_installed_once_where_everything_propagates() -> None:
    """And where propagation does reach the root logger, one handler is the whole story."""
    from control_plane.main import install_log_ring

    log_ring_handler = LogRingHandler()
    installed_on = install_log_ring(log_ring_handler)
    try:
        assert [logger.name for logger in installed_on] == ["root"]
        logging.getLogger("uvicorn.error").error("one line, propagating to root")
        recorded = [
            line
            for line in log_ring_handler.snapshot()
            if "one line, propagating to root" in line.text
        ]
        assert len(recorded) == 1
    finally:
        for logger in installed_on:
            logger.removeHandler(log_ring_handler)


def _interrupted_record(error_report_id: str, occurred_at: datetime) -> ErrorReportRecord:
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
    )


@pytest.mark.asyncio
async def test_startup_finishes_what_a_stopped_backend_instance_left_pending(
    application, monkeypatch, tmp_path
) -> None:
    """A collector is a child of one backend instance; the instance may go first.

    Its row would then stay PENDING for ever -- never downloadable, and never counted
    against the cap either, so the plane would quietly grow past it.
    """
    engine, sessions = await create_sqlite_sessions(tmp_path / "reconcile.sqlite")
    monkeypatch.setattr(application, "session_factory", sessions)
    # The packages are in object storage, which is where the sweep deletes them from.
    package_store = MemoryPackageStore()
    monkeypatch.setattr(application, "build_package_store", lambda: package_store)
    interrupted_error_report_id = new_error_report_id()
    oversized_error_report_id = new_error_report_id()
    for held_error_report_id in (interrupted_error_report_id, oversized_error_report_id):
        await package_store.put_bytes(
            held_error_report_id, "stack_trace.txt", b"RuntimeError: boom\n"
        )
    async with sessions() as session:
        session.add(
            ControlPlaneSettingsRow(singleton_key=1, error_report_package_cap_bytes=1000)
        )
        await insert_error_report(
            session,
            _interrupted_record(
                oversized_error_report_id, datetime.now(UTC) - timedelta(hours=2)
            ),
        )
        await mark_available(
            session, oversized_error_report_id, package_size_bytes=4000, package_files=[]
        )
        await insert_error_report(
            session,
            _interrupted_record(
                interrupted_error_report_id, datetime.now(UTC) - timedelta(hours=1)
            ),
        )
        await session.commit()

    async with application.lifespan(application.fastapi_app):
        pass

    async with sessions() as session:
        interrupted = await get_error_report(session, interrupted_error_report_id)
        oversized = await get_error_report(session, oversized_error_report_id)
    assert interrupted.package_state == PackageState.PARTIAL
    assert "restarted before the collector finished" in interrupted.package_state_reason
    # What stage 1 stored is still downloadable.
    assert await package_store.list_names(interrupted_error_report_id) == [
        "stack_trace.txt"
    ]
    # And the sweep ran once over sizes that are finally honest.
    assert oversized.package_state == PackageState.EVICTED
    assert await package_store.list_names(oversized_error_report_id) == []
    await engine.dispose()
