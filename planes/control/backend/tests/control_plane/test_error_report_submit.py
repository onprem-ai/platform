"""``POST /api/v1/error-reports/submit``: the API gateway hands its reports to the control
plane, which stores them in its own list, once per id, bounded and redacted."""

import tempfile
import uuid
from datetime import UTC, datetime
from pathlib import Path

import pytest
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.scratch import scratch_directory_for
from control_plane.error_reports.seed import configure_error_reports
from control_plane.error_reports.submit import (
    MAXIMUM_SUBMITTED_FILES,
    MAXIMUM_SUBMITTED_PACKAGE_BYTES,
    router,
)
from control_plane.models import ErrorReportRow
from control_plane.package_store import MemoryPackageStore
from control_plane.permissions import Role
from tests.control_plane.accounts import account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

SUBMITTER = account("api-gateway", Role.ERROR_REPORT_SUBMITTER)
GATEWAY_KEY = "sk-___probe___-gateway-key-0123456789"


@pytest.fixture
async def submit(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    scratch_root = tmp_path / "scratch"
    scratch_root.mkdir()
    monkeypatch.setattr(tempfile, "tempdir", str(scratch_root))
    engine, sessions = await create_sqlite_sessions(tmp_path / "submit.sqlite")
    spawned: list[str] = []

    async def _spawn(error_report_id: str) -> None:
        spawned.append(error_report_id)

    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_spawn,
    )
    application = FastAPI()
    application.include_router(router)
    signed_in = {"user": SUBMITTER}
    application.dependency_overrides[require_user] = lambda: signed_in["user"]

    async def override_session():
        async with sessions() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield client, sessions, spawned, signed_in
    configure_error_reports()
    await engine.dispose()


def _report(**overrides) -> dict:
    report = {
        "error_report_id": "01a1a1a1-0000-7000-8000-000000000001",
        "plane": "ERROR_REPORT_PLANE_API_GATEWAY",
        "occurred_at": "2026-10-12T10:00:00Z",
        "last_occurred_at": "2026-10-12T10:00:05Z",
        "occurrence_count": 3,
        "domain": "inference-request",
        "operation": "POST /v1/chat/completions",
        "error_code": "unexpected-exception",
        "error_message": f"forwarding failed with Authorization: Bearer {GATEWAY_KEY}",
        "exception_class_name": "builtins.RuntimeError",
        "source_file": "api_gateway/main.py",
        "source_function": "route_request_by_model_name",
        "source_line": 1290,
        "involved_object_ids": {"routing_model_id": "___probe___-model"},
        "files": [
            {
                "name": "stack-trace.txt",
                "description": "The stack trace of the failure.",
                "text": f"Traceback ...\nheaders={{'authorization': 'Bearer {GATEWAY_KEY}'}}\n",
            }
        ],
    }
    report.update(overrides)
    return report


async def test_a_submitted_report_is_stored_in_the_list_with_its_package(submit) -> None:
    client, sessions, spawned, _signed_in = submit
    response = await client.post("/api/v1/error-reports/submit", json=_report())
    assert response.status_code == status.HTTP_200_OK, response.text
    # The answer names the id and nothing of the report: the submitter reads nothing.
    assert response.json() == {
        "error_report_id": "01a1a1a1-0000-7000-8000-000000000001",
        "stored_now": True,
    }

    async with sessions() as session:
        row = await session.get(ErrorReportRow, "01a1a1a1-0000-7000-8000-000000000001")
    assert row is not None
    assert row.plane == "ERROR_REPORT_PLANE_API_GATEWAY"
    assert row.occurrence_count == 3
    assert row.package_location == "CONTROL_PLANE"
    assert [package_file["path"] for package_file in row.package_files] == ["stack-trace.txt"]
    # The collector stores the package in object storage, as for this plane's own reports.
    assert spawned == ["01a1a1a1-0000-7000-8000-000000000001"]


async def test_the_key_never_reaches_the_row_or_the_package(submit) -> None:
    client, sessions, _spawned, _signed_in = submit
    await client.post("/api/v1/error-reports/submit", json=_report())
    async with sessions() as session:
        row = await session.get(ErrorReportRow, "01a1a1a1-0000-7000-8000-000000000001")
    assert row is not None and GATEWAY_KEY not in row.error_message
    directory = scratch_directory_for("01a1a1a1-0000-7000-8000-000000000001")
    for path in directory.iterdir():
        assert GATEWAY_KEY not in path.read_text(encoding="utf-8"), path.name


async def test_a_stored_id_moves_only_its_count_and_last_occurrence_forward(submit) -> None:
    client, sessions, spawned, _signed_in = submit
    first = await client.post("/api/v1/error-reports/submit", json=_report())
    repeated = await client.post(
        "/api/v1/error-reports/submit",
        json=_report(
            occurrence_count=9,
            last_occurred_at="2026-10-12T10:05:00Z",
            error_message="___probe___ other content",
            files=[],
        ),
    )
    retried_late = await client.post(
        "/api/v1/error-reports/submit",
        json=_report(occurrence_count=2, last_occurred_at="2026-10-12T10:00:01Z"),
    )
    assert first.json()["stored_now"] is True
    assert repeated.json()["stored_now"] is False
    assert retried_late.json()["stored_now"] is False
    async with sessions() as session:
        row = await session.get(ErrorReportRow, "01a1a1a1-0000-7000-8000-000000000001")
    assert row is not None
    assert row.occurrence_count == 9
    assert row.last_occurred_at.replace(tzinfo=UTC) == datetime(2026, 10, 12, 10, 5, tzinfo=UTC)
    assert "___probe___ other content" not in row.error_message
    # One package, collected once.
    assert spawned == ["01a1a1a1-0000-7000-8000-000000000001"]


@pytest.mark.parametrize(
    ("files", "named"),
    [
        ([{"name": "../etc/passwd", "description": "x", "text": "x"}], "'../etc/passwd'"),
        ([{"name": "logs/gateway.log", "description": "x", "text": "x"}], "'logs/gateway.log'"),
        ([{"name": "manifest.json", "description": "x", "text": "{}"}], "'manifest.json'"),
        (
            [{"name": "a.txt", "description": "x", "text": "x"}] * 2,
            "appears twice",
        ),
        (
            [
                {"name": f"f{index}.txt", "description": "x", "text": "x"}
                for index in range(MAXIMUM_SUBMITTED_FILES + 1)
            ],
            f"at most {MAXIMUM_SUBMITTED_FILES}",
        ),
        (
            [{"name": "big.txt", "description": "x", "text": "x" * (MAXIMUM_SUBMITTED_PACKAGE_BYTES + 1)}],
            f"at most {MAXIMUM_SUBMITTED_PACKAGE_BYTES} are accepted",
        ),
    ],
)
async def test_files_outside_the_limits_are_refused_with_the_rule(submit, files, named) -> None:
    client, sessions, _spawned, _signed_in = submit
    response = await client.post("/api/v1/error-reports/submit", json=_report(files=files))
    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert named in response.json()["detail"]
    async with sessions() as session:
        assert await session.get(ErrorReportRow, "01a1a1a1-0000-7000-8000-000000000001") is None


async def test_a_plane_that_writes_its_own_reports_is_refused(submit) -> None:
    client, _sessions, _spawned, _signed_in = submit
    response = await client.post(
        "/api/v1/error-reports/submit", json=_report(plane="ERROR_REPORT_PLANE_INFERENCE_NODE")
    )
    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "'ERROR_REPORT_PLANE_INFERENCE_NODE'" in response.json()["detail"]


async def test_an_account_without_the_submit_permission_is_refused(submit) -> None:
    client, _sessions, _spawned, signed_in = submit
    # Every role holds error-reports:submit; a key scoped to something else does not.
    from control_plane.auth import user_from_roles
    from control_plane.models import ControlPlaneApiKeyRow, UserRow

    row = UserRow(user_id=uuid.uuid4(), username="___probe___-reader", email=None)
    key = ControlPlaneApiKeyRow(
        control_plane_api_key_id=uuid.uuid4(), scopes=["metrics:read"], created_at=datetime.now(UTC)
    )
    signed_in["user"] = user_from_roles(
        row, frozenset({Role.ADMINISTRATOR}), "control_plane_api_key", key
    )
    response = await client.post("/api/v1/error-reports/submit", json=_report())
    assert response.status_code == status.HTTP_403_FORBIDDEN
    assert "error-reports:submit" in response.json()["detail"]


async def test_the_submitter_role_reads_nothing(submit) -> None:
    from control_plane.permissions import ROLE_PERMISSIONS, Permission

    assert ROLE_PERMISSIONS[Role.ERROR_REPORT_SUBMITTER] == {Permission.ERROR_REPORTS_SUBMIT}


async def test_a_browsers_report_names_the_person_who_met_it(submit) -> None:
    client, sessions, _spawned, signed_in = submit
    signed_in["user"] = account("___probe___-operator", Role.OPERATOR)
    response = await client.post(
        "/api/v1/error-reports/submit",
        json=_report(
            plane="ERROR_REPORT_PLANE_FRONTEND",
            domain="frontend",
            operation="render /servers",
        ),
    )
    assert response.status_code == status.HTTP_200_OK, response.text
    async with sessions() as session:
        row = await session.get(ErrorReportRow, "01a1a1a1-0000-7000-8000-000000000001")
    assert row is not None
    assert row.plane == "ERROR_REPORT_PLANE_FRONTEND"
    assert row.username == "___probe___-operator"


async def test_the_command_lines_report_names_the_person_whose_key_it_used(submit) -> None:
    client, sessions, _spawned, signed_in = submit
    signed_in["user"] = account("___probe___-administrator", Role.ADMINISTRATOR)
    response = await client.post(
        "/api/v1/error-reports/submit",
        json=_report(
            plane="ERROR_REPORT_PLANE_CLI_CTL",
            domain="catalogs",
            operation="onprem-ai-ctl catalog",
        ),
    )
    assert response.status_code == status.HTTP_200_OK, response.text
    async with sessions() as session:
        row = await session.get(ErrorReportRow, "01a1a1a1-0000-7000-8000-000000000001")
    assert row is not None
    assert row.plane == "ERROR_REPORT_PLANE_CLI_CTL"
    assert row.username == "___probe___-administrator"
    assert GATEWAY_KEY not in row.error_message


async def test_the_gateways_report_names_nobody(submit) -> None:
    client, sessions, _spawned, _signed_in = submit
    await client.post("/api/v1/error-reports/submit", json=_report())
    async with sessions() as session:
        row = await session.get(ErrorReportRow, "01a1a1a1-0000-7000-8000-000000000001")
    assert row is not None and row.username is None and row.client_ip is None

