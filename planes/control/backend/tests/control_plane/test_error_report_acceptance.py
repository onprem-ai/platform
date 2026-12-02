"""One unexpected failure, end to end, with the real collector process (docs/architecture/error-reports.md, "Capture in two stages").

This is the test that proves the whole package: the operator's 500 carries an id, object
storage holds everything section 6 lists for the control plane, the row is AVAILABLE and
its index names exactly what was stored, the scratch directory is gone, and the operator
downloads the package as one zip built from the package files in object storage.
"""

import io
import json
import uuid
import zipfile

import pytest
from fastapi import Depends
from httpx import ASGITransport, AsyncClient

from control_plane.config import settings
from control_plane.error_reports.domain import PackageState
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import (
    configure_error_reports,
    drain_seed_tasks,
    spawn_collector,
)
from control_plane.error_reports.scratch import scratch_directory_for
from control_plane.error_reports.store import get_error_report
from control_plane.package_store import build_package_store

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.authenticated_override import authenticated_as
from tests.control_plane.accounts import account
from control_plane.permissions import Role

CONTROL_PLANE_PACKAGE_FILES = {
    "manifest.json",
    "stack_trace.txt",
    "log_tail.txt",
    "timeline.json",
    "state_snapshot.json",
    "metrics_history.prom",
    "request.json",
}


@pytest.mark.asyncio
async def test_a_five_hundred_leaves_a_complete_stored_package(
    tmp_path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    # The secret ``SessionMiddleware`` is built from at import time; this suite has no
    # ``/run/secrets`` and must not need one.
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.auth import require_user
    from control_plane.database import get_session
    from control_plane.main import fastapi_app
    from control_plane.schemas import User

    database_path = tmp_path / "acceptance.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    monkeypatch.setenv("DATABASE_URL", f"sqlite+aiosqlite:///{database_path}")

    # The ``object_storage`` fixture gave both processes one endpoint, one credential
    # pair and one temporary directory; this process's own store is the same one, built
    # the way the lifespan builds it.
    package_store = build_package_store()

    log_ring = LogRingHandler()
    configure_error_reports(
        database_sessions=sessions,
        log_ring=log_ring,
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=package_store,
        collector_spawner=lambda error_report_id: spawn_collector(
            error_report_id, database_sessions=sessions
        ),  # the real subprocess
    )

    # The failing route is added to the one application ``main.py`` builds, because the
    # middleware and the exception handlers under test are wired into that application and
    # nowhere else. The route list is restored in the teardown.
    routes_before = list(fastapi_app.router.routes)

    @fastapi_app.post("/api/v1/testing/acceptance-failure")
    async def _acceptance_failure(body: dict, _user: User = Depends(require_user)) -> dict:
        raise RuntimeError("the acceptance failure")

    async def _override_get_session():
        async with sessions() as session:
            yield session

    operator = account("operator", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = authenticated_as(operator)
    fastapi_app.dependency_overrides[get_session] = _override_get_session
    try:
        async with AsyncClient(
            transport=ASGITransport(app=fastapi_app, raise_app_exceptions=False),
            base_url="http://test",
        ) as client:
            failure = await client.post(
                "/api/v1/testing/acceptance-failure",
                json={"inference_service_replica_id": "r-1"},
            )
            assert failure.status_code == 500
            error_report_id = failure.json()["error_report_id"]
            assert uuid.UUID(error_report_id).version == 7
            # The seed, and the child it asked for: the drain waits for both.
            await drain_seed_tasks()

            async with sessions() as session:
                stored = await get_error_report(session, error_report_id)
            assert stored is not None
            assert stored.package_state == PackageState.AVAILABLE, stored.package_state_reason
            assert stored.package_size_bytes > 0
            assert {package_file.path for package_file in stored.package_files} == (
                CONTROL_PLANE_PACKAGE_FILES
            )
            assert all(package_file.description for package_file in stored.package_files)
            # The row's index and object storage say the same thing, and the scratch the
            # two stages wrote through is gone from this disk.
            assert set(
                await package_store.list_names(error_report_id)
            ) == CONTROL_PLANE_PACKAGE_FILES
            assert not scratch_directory_for(error_report_id).exists()

            manifest = json.loads(
                object_storage.storage.package_files[
                    f"error-reports/{error_report_id}/manifest.json"
                ].decode("utf-8")
            )
            assert manifest["errorReportId"] == error_report_id
            assert manifest["operation"] == "POST /api/v1/testing/acceptance-failure"
            assert manifest["involvedObjectIds"] == {"inference_service_replica_id": "r-1"}

            # The operator's download: one zip, built on the fly from the package files
            # in object storage and holding exactly what the row's index names.
            download = await client.get(
                "/api/v1/error-reports/download-package",
                params={"error_report_id": error_report_id},
            )
            assert download.status_code == 200
            assert download.headers["content-type"] == "application/zip"
            with zipfile.ZipFile(io.BytesIO(download.content)) as archive:
                assert set(archive.namelist()) == CONTROL_PLANE_PACKAGE_FILES
                assert json.loads(archive.read("manifest.json"))[
                    "errorReportId"
                ] == error_report_id
                assert b"RuntimeError" in archive.read("stack_trace.txt")
    finally:
        fastapi_app.router.routes[:] = routes_before
        fastapi_app.dependency_overrides.clear()
        configure_error_reports()
        await package_store.aclose()
        await engine.dispose()
