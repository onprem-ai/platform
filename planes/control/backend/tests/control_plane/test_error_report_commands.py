"""The operator's three commands over error reports (docs/architecture/error-reports.md, "Commands").

Everything here is administrator-only: a package holds a stack trace with the values of
every local and the body of the request that failed.
"""

import io
import json
import logging
import tempfile
import uuid
import zipfile
from collections.abc import AsyncIterator
from datetime import UTC, datetime
from pathlib import Path

import pytest
from httpx import ASGITransport, AsyncClient
from pydantic import BaseModel, ConfigDict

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
from control_plane.error_reports.store import (
    insert_error_report,
    mark_available,
    mark_evicted,
    mark_partial,
    record_package_files,
)
from control_plane.package_store import MemoryPackageStore, PackageStoreError

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Permission, Role, permissions_of_roles


class CommandsHarness(BaseModel):
    model_config = ConfigDict(arbitrary_types_allowed=True)

    client: AsyncClient
    #: The package the control plane collected: its files are in object storage.
    error_report_id: str
    node_error_report_id: str
    evicted_error_report_id: str
    package_store: MemoryPackageStore
    #: Where a download builds its temporary zip, so a test can see nothing was left.
    temporary_directory: Path


def _record(error_report_id: str, **overrides) -> ErrorReportRecord:
    occurred_at = overrides.pop("occurred_at", datetime(2026, 9, 6, 10, 0, tzinfo=UTC))
    fields = dict(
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
    fields.update(overrides)
    return ErrorReportRecord(**fields)


@pytest.fixture
async def commands(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[CommandsHarness]:
    from control_plane.config import settings

    # The same secret every fixture in this suite writes (see test_error_report_http.py):
    # ``control_plane.main`` reads it once, at import time, to build ``SessionMiddleware``.
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    # The zip a download is built into is a temporary file. Pointing the temporary
    # directory here is what lets a test assert that no failure leaves one behind.
    temporary_directory = tmp_path / "temporary"
    temporary_directory.mkdir()
    monkeypatch.setattr(tempfile, "tempdir", str(temporary_directory))

    engine, sessions = await create_sqlite_sessions(tmp_path / "commands.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)

    # The package this control plane collected: its files are in object storage, which
    # is the only place a control-plane package ever is (error-reports.md, "Storage on the control plane").
    package_store = MemoryPackageStore()
    configure_error_reports(package_store=package_store)
    error_report_id = new_error_report_id()
    await package_store.put_bytes(
        error_report_id,
        "stack_trace.txt",
        b"RuntimeError: boom\n  deploy_inference_service\n",
    )
    await package_store.put_bytes(
        error_report_id,
        "manifest.json",
        json.dumps({"errorReportId": error_report_id}).encode("utf-8"),
    )

    node_error_report_id = new_error_report_id()
    evicted_error_report_id = new_error_report_id()
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await mark_available(
            session,
            error_report_id,
            package_size_bytes=512,
            package_files=[
                {"path": "manifest.json", "byte_size": 64, "description": "The report"},
                {"path": "stack_trace.txt", "byte_size": 48, "description": "The trace"},
            ],
        )
        await insert_error_report(
            session,
            _record(
                node_error_report_id,
                plane=INFERENCE_NODE_PLANE,
                inference_node_id=inference_node_id,
                domain="model-weights",
                package_location=PackageLocation.INFERENCE_NODE,
                package_state=PackageState.AVAILABLE,
                occurred_at=datetime(2026, 9, 6, 12, 0, tzinfo=UTC),
            ),
        )
        await insert_error_report(
            session,
            _record(evicted_error_report_id, occurred_at=datetime(2026, 9, 6, 9, 0, tzinfo=UTC)),
        )
        await mark_evicted(
            session,
            evicted_error_report_id,
            reason="The files were deleted to keep error report packages under the cap",
        )
        await session.commit()

    async def _override_get_session():
        async with sessions() as session:
            yield session

    administrator = account("operator", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = lambda: administrator
    fastapi_app.dependency_overrides[get_session] = _override_get_session
    async with AsyncClient(
        transport=ASGITransport(app=fastapi_app), base_url="http://test"
    ) as client:
        yield CommandsHarness(
            client=client,
            error_report_id=error_report_id,
            node_error_report_id=node_error_report_id,
            evicted_error_report_id=evicted_error_report_id,
            package_store=package_store,
            temporary_directory=temporary_directory,
        )
    fastapi_app.dependency_overrides.clear()
    configure_error_reports()
    await engine.dispose()


@pytest.mark.asyncio
async def test_list_filters_and_pages(commands: CommandsHarness) -> None:
    response = await commands.client.post(
        "/api/v1/error-reports/list",
        json={"plane": "ERROR_REPORT_PLANE_CONTROL_PLANE", "page_size": 10},
    )
    assert response.status_code == 200
    reports = response.json()["error_reports"]
    # Newest first, control-plane rows only, and no server path in the payload.
    assert [report["error_report_id"] for report in reports] == [
        commands.error_report_id,
        commands.evicted_error_report_id,
    ]
    assert "path" not in reports[0]

    by_domain = await commands.client.post(
        "/api/v1/error-reports/list", json={"domain": "model-weights"}
    )
    assert [report["error_report_id"] for report in by_domain.json()["error_reports"]] == [
        commands.node_error_report_id
    ]

    # The frontend sends the page cursor as an ISO-8601 string, which is what JSON has.
    older = await commands.client.post(
        "/api/v1/error-reports/list",
        json={"occurred_before": "2026-09-06T10:00:00Z", "page_size": 10},
    )
    assert older.status_code == 200
    assert [report["error_report_id"] for report in older.json()["error_reports"]] == [
        commands.evicted_error_report_id,
    ]

    # occurred_after is strict: the report at exactly 10:00 is not after 10:00.
    newer = await commands.client.post(
        "/api/v1/error-reports/list",
        json={"occurred_after": "2026-09-06T10:00:00Z", "page_size": 10},
    )
    assert newer.status_code == 200
    assert [report["error_report_id"] for report in newer.json()["error_reports"]] == [
        commands.node_error_report_id,
    ]
    window = await commands.client.post(
        "/api/v1/error-reports/list",
        json={
            "occurred_after": "2026-09-06T08:59:59Z",
            "occurred_before": "2026-09-06T12:00:00Z",
            "page_size": 10,
        },
    )
    assert [report["error_report_id"] for report in window.json()["error_reports"]] == [
        commands.error_report_id,
        commands.evicted_error_report_id,
    ]
    malformed = await commands.client.post(
        "/api/v1/error-reports/list", json={"occurred_after": "___probe___-not-a-time"}
    )
    assert malformed.status_code == 422
    assert "occurred_after" in json.dumps(malformed.json()["detail"])

    refused = await commands.client.post(
        "/api/v1/error-reports/list", json={"page_size": 500}
    )
    assert refused.status_code == 422
    assert "200" in json.dumps(refused.json()["detail"])


@pytest.mark.asyncio
async def test_get_says_where_the_frames_are_when_they_are_not_on_this_plane(
    commands: CommandsHarness,
) -> None:
    on_node = await commands.client.post(
        "/api/v1/error-reports/get", json={"error_report_id": commands.node_error_report_id}
    )
    assert on_node.status_code == 200
    assert on_node.json()["stack_trace"] is None
    # Absent for a reason, and the reason is shown rather than an empty box.
    assert "inference node" in on_node.json()["stack_trace_absent_reason"]

    missing = await commands.client.post(
        "/api/v1/error-reports/get", json={"error_report_id": new_error_report_id()}
    )
    assert missing.status_code == 404
    assert "no error report" in missing.json()["detail"]


@pytest.mark.asyncio
async def test_a_package_on_an_inference_node_or_evicted_says_so_in_a_sentence(
    commands: CommandsHarness,
) -> None:
    on_node = await commands.client.get(
        "/api/v1/error-reports/download-package",
        params={"error_report_id": commands.node_error_report_id},
    )
    assert on_node.status_code == 409
    # The sentence points at the action that exists: retrieve it, then download it. It
    # names no internal work package, which an operator has no way to read.
    assert on_node.json()["detail"] == (
        "The files for this error report are still on the inference node that wrote them. "
        "Retrieve them from the node first, then download them here."
    )

    evicted = await commands.client.get(
        "/api/v1/error-reports/download-package",
        params={"error_report_id": commands.evicted_error_report_id},
    )
    assert evicted.status_code == 409
    assert "were deleted" in evicted.json()["detail"]
    # The reason the row carries is shown, not replaced.
    assert "under the cap" in evicted.json()["detail"]


def _permissions_asked(dependant) -> set[Permission]:
    """The permissions a route's dependency tree asks for, read off the dependencies."""
    asked: set[Permission] = set()
    for dependency in dependant.dependencies:
        required = getattr(dependency.call, "required_permission", None)
        if required is not None:
            asked.add(required)
        asked |= _permissions_asked(dependency)
    return asked


def test_the_commands_ask_for_reading_error_reports() -> None:
    """Every route asks for error-reports:read, checked on the dependency, not on a repr:
    a permission the Operator does not hold, as the commands were never open to it."""
    from control_plane.error_reports import agent_reads
    from control_plane.error_reports import commands as commands_module

    for route in [*commands_module.router.routes, *agent_reads.router.routes]:
        assert _permissions_asked(route.dependant) == {Permission.ERROR_REPORTS_READ}, route.path
    assert Permission.ERROR_REPORTS_READ not in permissions_of_roles({Role.OPERATOR})


def test_the_expected_error_report_commands_are_registered() -> None:
    """``retrieve-package`` joined the other three commands."""
    from control_plane.error_reports import commands as commands_module

    routes = {route.path for route in commands_module.router.routes}
    assert routes == {
        "/api/v1/error-reports/list",
        "/api/v1/error-reports/get",
        "/api/v1/error-reports/download-package",
        "/api/v1/error-reports/retrieve-package",
    }


@pytest.mark.asyncio
async def test_the_404_sentences_end_in_a_full_stop(commands: CommandsHarness) -> None:
    missing = await commands.client.post(
        "/api/v1/error-reports/get", json={"error_report_id": new_error_report_id()}
    )
    assert missing.status_code == 404
    assert missing.json()["detail"].endswith(".")


@pytest.mark.asyncio
async def test_the_detail_view_reads_the_stack_trace_out_of_object_storage(
    commands: CommandsHarness,
) -> None:
    response = await commands.client.post(
        "/api/v1/error-reports/get", json={"error_report_id": commands.error_report_id}
    )

    assert response.status_code == 200
    assert "RuntimeError: boom" in response.json()["stack_trace"]
    assert response.json()["stack_trace_absent_reason"] is None


@pytest.mark.asyncio
async def test_a_package_without_a_stack_trace_says_so_rather_than_showing_an_empty_box(
    commands: CommandsHarness,
) -> None:
    """CLAUDE.md: an operator is never shown an empty box without a reason."""
    del commands.package_store.package_files[f"error-reports/{commands.error_report_id}/stack_trace.txt"]

    response = await commands.client.post(
        "/api/v1/error-reports/get", json={"error_report_id": commands.error_report_id}
    )

    assert response.json()["stack_trace"] is None
    assert "holds no stack trace" in response.json()["stack_trace_absent_reason"]


@pytest.mark.asyncio
async def test_a_stack_trace_object_storage_cannot_serve_says_the_object_storage_reason(
    commands: CommandsHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    async def _refuse(*_arguments, **_keyword_arguments) -> str:
        raise PackageStoreError(
            "Object storage at http://object-storage:9000 could not read "
            "r/stack_trace.txt in bucket onprem-ai-control-plane (HTTP 403, "
            "AccessDenied): the key has no read grant on this bucket"
        )

    monkeypatch.setattr(commands.package_store, "read_text", _refuse)

    response = await commands.client.post(
        "/api/v1/error-reports/get", json={"error_report_id": commands.error_report_id}
    )

    absent_reason = response.json()["stack_trace_absent_reason"]
    assert "AccessDenied" in absent_reason
    assert "no read grant" in absent_reason


@pytest.mark.asyncio
async def test_the_download_is_built_from_the_package_files_in_object_storage(
    commands: CommandsHarness,
) -> None:
    response = await commands.client.get(
        "/api/v1/error-reports/download-package",
        params={"error_report_id": commands.error_report_id},
    )

    assert response.status_code == 200
    assert response.headers["content-type"] == "application/zip"
    with zipfile.ZipFile(io.BytesIO(response.content)) as archive:
        assert sorted(archive.namelist()) == ["manifest.json", "stack_trace.txt"]
        assert b"RuntimeError: boom" in archive.read("stack_trace.txt")
    # The temporary zip is deleted once the response has gone out.
    assert list(commands.temporary_directory.iterdir()) == []


@pytest.mark.asyncio
async def test_a_download_whose_files_are_all_gone_is_refused_with_the_reason(
    commands: CommandsHarness,
) -> None:
    """A row that points at nothing is not a zero-byte zip: the operator is told."""
    commands.package_store.package_files.clear()

    response = await commands.client.get(
        "/api/v1/error-reports/download-package",
        params={"error_report_id": commands.error_report_id},
    )

    assert response.status_code == 409
    assert (
        "None of the files recorded for this error report are in object storage"
        in response.json()["detail"]
    )


@pytest.mark.asyncio
async def test_a_download_missing_one_file_holds_the_rest(commands: CommandsHarness) -> None:
    """What an operator can still read is worth more than a refusal (error-reports.md, "Commands")."""
    del commands.package_store.package_files[f"error-reports/{commands.error_report_id}/manifest.json"]

    response = await commands.client.get(
        "/api/v1/error-reports/download-package",
        params={"error_report_id": commands.error_report_id},
    )

    assert response.status_code == 200
    with zipfile.ZipFile(io.BytesIO(response.content)) as archive:
        assert archive.namelist() == ["stack_trace.txt"]


@pytest.mark.asyncio
async def test_a_download_object_storage_refuses_says_the_object_storage_reason(
    commands: CommandsHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """CLAUDE.md: the whole reason reaches the operator, and no credential does."""

    def _refuse(*_arguments, **_keyword_arguments):
        raise PackageStoreError(
            "Object storage at http://object-storage:9000 could not read the package files of "
            "r/ in bucket onprem-ai-control-plane (HTTP 507, InsufficientStorage): the "
            "cluster is out of space"
        )

    monkeypatch.setattr(commands.package_store, "open_file", _refuse)

    response = await commands.client.get(
        "/api/v1/error-reports/download-package",
        params={"error_report_id": commands.error_report_id},
    )

    # A 409, not a 5xx: a 5xx answer is replaced by an error report id, and the reason
    # the operator needs is the object storage one.
    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "InsufficientStorage" in detail
    assert "the cluster is out of space" in detail
    assert "onprem-ai-control-plane" in detail
    # The half-built zip goes with the refusal; nothing is left in the temporary
    # directory for an operator to wonder about.
    assert list(commands.temporary_directory.iterdir()) == []


@pytest.mark.asyncio
async def test_a_backend_instance_without_a_package_store_says_so(
    commands: CommandsHarness,
) -> None:
    """Nothing is guessed at: a store that is not there yet is a sentence, not a 500."""
    configure_error_reports()

    response = await commands.client.get(
        "/api/v1/error-reports/download-package",
        params={"error_report_id": commands.error_report_id},
    )

    assert response.status_code == 409
    assert "not connected to object storage yet" in response.json()["detail"]


@pytest.mark.asyncio
async def test_a_download_of_a_package_with_no_recorded_files_is_refused(
    commands: CommandsHarness,
) -> None:
    """A collection that stored nothing is a sentence, never a zip holding no files."""
    from control_plane.database import get_session
    from control_plane.main import fastapi_app

    async for session in fastapi_app.dependency_overrides[get_session]():
        await mark_available(
            session, commands.error_report_id, package_size_bytes=0, package_files=[]
        )
        await session.commit()
        break

    response = await commands.client.get(
        "/api/v1/error-reports/download-package",
        params={"error_report_id": commands.error_report_id},
    )

    assert response.status_code == 409
    assert "No package files are recorded for this error report" in response.json()["detail"]


@pytest.mark.asyncio
async def test_a_zip_that_cannot_be_written_is_refused_and_leaves_no_temporary_file(
    commands: CommandsHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A full disk is a complete reason and a clean temporary directory, not a leak."""

    def _refuse_to_write(*_arguments, **_keyword_arguments):
        raise OSError(28, "No space left on device")

    monkeypatch.setattr(zipfile.ZipFile, "open", _refuse_to_write)

    response = await commands.client.get(
        "/api/v1/error-reports/download-package",
        params={"error_report_id": commands.error_report_id},
    )

    assert response.status_code == 409
    assert "No space left on device" in response.json()["detail"]
    assert list(commands.temporary_directory.iterdir()) == []


@pytest.mark.asyncio
async def test_a_cleanup_that_fails_does_not_replace_the_reason_for_the_refusal(
    commands: CommandsHarness, monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    """The operator keeps the object storage reason even when the temporary file stays."""

    def _refuse(*_arguments, **_keyword_arguments):
        raise PackageStoreError(
            "Object storage at http://object-storage:9000 could not read the package files of "
            "r/ in bucket onprem-ai-control-plane (HTTP 507, InsufficientStorage): the "
            "cluster is out of space"
        )

    def _refuse_to_remove(*_arguments, **_keyword_arguments) -> None:
        raise OSError(13, "Permission denied")

    monkeypatch.setattr(commands.package_store, "open_file", _refuse)
    monkeypatch.setattr(Path, "unlink", _refuse_to_remove)

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        response = await commands.client.get(
            "/api/v1/error-reports/download-package",
            params={"error_report_id": commands.error_report_id},
        )

    assert response.status_code == 409
    assert "InsufficientStorage" in response.json()["detail"]
    # The cleanup failure is not silent either: it is logged with its whole reason.
    assert "Permission denied" in caplog.text


@pytest.mark.asyncio
async def test_the_detail_view_without_a_package_store_still_shows_the_row(
    commands: CommandsHarness,
) -> None:
    """A store this instance has not got yet costs the frames, never the whole report."""
    configure_error_reports()

    response = await commands.client.post(
        "/api/v1/error-reports/get", json={"error_report_id": commands.error_report_id}
    )

    assert response.status_code == 200
    body = response.json()
    assert body["error_report"]["error_report_id"] == commands.error_report_id
    assert body["error_report"]["package_state"] == "AVAILABLE"
    assert body["stack_trace"] is None
    assert "not connected to object storage yet" in body["stack_trace_absent_reason"]


@pytest.mark.asyncio
async def test_a_partial_package_says_why_its_stack_trace_is_not_in_object_storage(
    commands: CommandsHarness, caplog: pytest.LogCaptureFixture
) -> None:
    """A collection that failed before the frames were stored has a reason; it is shown."""
    from control_plane.database import get_session
    from control_plane.main import fastapi_app

    async for session in fastapi_app.dependency_overrides[get_session]():
        await mark_partial(
            session,
            commands.error_report_id,
            reason=(
                "Object storage at http://object-storage:9000 could not store "
                "r/stack_trace.txt (HTTP 507, InsufficientStorage): out of space."
            ),
        )
        await session.commit()
        break
    del commands.package_store.package_files[f"error-reports/{commands.error_report_id}/stack_trace.txt"]

    with caplog.at_level(logging.INFO, logger="uvicorn.error"):
        response = await commands.client.post(
            "/api/v1/error-reports/get",
            json={"error_report_id": commands.error_report_id},
        )

    absent_reason = response.json()["stack_trace_absent_reason"]
    assert "No stack trace is in object storage" in absent_reason
    assert "InsufficientStorage" in absent_reason
    # One full stop at the end of the sentence, not the row's and then ours.
    assert absent_reason.endswith("out of space.")
    # A package file that is not there is not a failure of this control plane.
    absent_record = next(
        record for record in caplog.records if "No stack trace" in record.getMessage()
    )
    assert absent_record.levelno == logging.INFO


@pytest.mark.asyncio
async def test_a_recorded_path_that_is_not_a_package_file_name_is_left_out(
    commands: CommandsHarness, caplog: pytest.LogCaptureFixture
) -> None:
    """An index entry that escapes the package is refused before it is used as a key.

    ``package_files`` is written by this plane, so this cannot happen today; it is checked
    because the download uses those strings both as store keys and as zip entry names, and
    a row is not a place to keep an unchecked path.
    """
    from control_plane.database import get_session
    from control_plane.main import fastapi_app

    # The store refuses these names outright now (validated at the one key
    # construction point), which is the stronger half of this guarantee: the
    # bytes cannot exist under them. The recorded index can still carry them
    # -- a defective or old row -- and the download must leave them out.
    from control_plane.package_store import PackageStoreError

    for hostile_name in ("../escape.txt", "/etc/passwd"):
        with pytest.raises(PackageStoreError, match="package"):
            await commands.package_store.put_bytes(
                commands.error_report_id, hostile_name, b"not part of any error report"
            )
    async for session in fastapi_app.dependency_overrides[get_session]():
        await record_package_files(
            session,
            commands.error_report_id,
            package_size_bytes=512,
            package_files=[
                {"path": "stack_trace.txt", "byte_size": 48, "description": "The trace"},
                {"path": "../escape.txt", "byte_size": 4, "description": "Not ours"},
                {"path": "/etc/passwd", "byte_size": 4, "description": "Not ours"},
            ],
        )
        await session.commit()
        break

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        response = await commands.client.get(
            "/api/v1/error-reports/download-package",
            params={"error_report_id": commands.error_report_id},
        )

    assert response.status_code == 200
    with zipfile.ZipFile(io.BytesIO(response.content)) as archive:
        assert archive.namelist() == ["stack_trace.txt"]
    assert "../escape.txt" in caplog.text
    assert "/etc/passwd" in caplog.text
    assert "not package file names" in caplog.text
