"""The control plane's own software update: offer, request, status, and the outcome record.

The release server is faked with ``httpx.MockTransport`` (``release_server_fake``): it
names the control plane's next release through its update API and serves the release
manifests. The update-sidecar is an in-memory fake; the database is SQLite. The
update-job itself, the sidecar and the proxy have their own tests; the whole chain runs
in the package's live end-to-end run.
"""

import asyncio
import hashlib
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import httpx
import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.models import (
    ControlPlaneAuditLogRow,
    ControlPlaneSoftwareUpdateRequestRow,
)
from control_plane.software_updates import control_plane_updates
from control_plane.software_updates.control_plane_updates import (
    NO_UPDATE_SIDECAR_REASON,
    UpdateSidecarUnavailable,
    record_finished_update,
    router as control_plane_updates_router,
)

from tests.control_plane.release_server_fake import (
    FakeReleaseServer,
    control_plane_runs,
    manifest_bytes,
    reason,
)
from tests.control_plane.sqlite_test_engine import connections_in_use, create_sqlite_sessions
from tests.control_plane.accounts import account, store_account
from control_plane.permissions import Role

INSTALLED = "3.3.0-rc.1"
TARGET = "3.3.0-rc.2"
COMPOSE_ENTRY = {
    "component": "control-plane",
    "target": "compose",
    "file": "compose.yaml",
    "sha256": "c" * 64,
    "size": 10,
}

TARGET_MANIFEST = manifest_bytes(TARGET, [COMPOSE_ENTRY])
TARGET_SHA256 = hashlib.sha256(TARGET_MANIFEST).hexdigest()
NODE_ONLY_RELEASE = "3.4.0"
NODE_ONLY_MANIFEST = manifest_bytes(NODE_ONLY_RELEASE, [])
NODE_ONLY_SHA256 = hashlib.sha256(NODE_ONLY_MANIFEST).hexdigest()
#: Why the release server names TARGET and not the newest release.
STEP_REASON = reason("minor-release-first", "___probe___ 3.3.0-rc.2 first: a control plane never skips a minor release.")


def release_server() -> FakeReleaseServer:
    """The release server of these tests: it names TARGET as the control plane's next
    release and serves the manifests of TARGET and of a release without a control plane."""
    server = FakeReleaseServer({TARGET: TARGET_MANIFEST, NODE_ONLY_RELEASE: NODE_ONLY_MANIFEST})
    server.control_plane = {"next_release": TARGET, "reason": STEP_REASON}
    server.newest_release = "3.4.0"
    return server


class FakeUpdateSidecar:
    def __init__(self) -> None:
        self.status: dict[str, Any] = {"installed": None, "update_status": None, "update_job": None}
        self.started: list[tuple[str, str, uuid.UUID]] = []
        self.start_error: str | None = None
        # True: the updater took the request and did not answer in time.
        self.start_still_working = False
        self.read_error: str | None = None
        # False: nothing answered at all (refused, timed out), as while it restarts.
        self.read_error_answered = True

    async def read_status(self) -> dict[str, Any]:
        if self.read_error is not None:
            raise UpdateSidecarUnavailable(self.read_error, answered=self.read_error_answered)
        return self.status

    async def start_update_job(self, target_release: str, manifest_sha256: str, update_request_id: uuid.UUID) -> dict[str, Any]:
        if self.start_error is not None:
            raise UpdateSidecarUnavailable(self.start_error, still_working=self.start_still_working)
        self.started.append((target_release, manifest_sha256, update_request_id))
        return {"update_job_container_id": "aaaaaaaaaaaa1111"}


@pytest.fixture(autouse=True)
def updater_answering(monkeypatch: pytest.MonkeyPatch) -> None:
    """Every test starts with an updater that has not been silent."""
    monkeypatch.setattr(control_plane_updates, "_updater_silent_since", None)


@pytest.fixture
def fake_release_server() -> FakeReleaseServer:
    return release_server()


@pytest.fixture
async def api(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_release_server: FakeReleaseServer
) -> AsyncIterator[tuple[AsyncClient, Any, FakeUpdateSidecar, FastAPI]]:
    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "cp-updates.sqlite")
    administrator_id = uuid.uuid4()
    async with session_factory() as session:
        await store_account(session, "admin", Role.ADMINISTRATOR, user_id=administrator_id, created_at=datetime.now(UTC))
        await session.commit()
    control_plane_runs(monkeypatch, tmp_path, INSTALLED)
    application = FastAPI()
    application.include_router(control_plane_updates_router)
    administrator = account("admin", Role.ADMINISTRATOR, user_id=administrator_id)
    application.dependency_overrides[require_user] = lambda: administrator

    async def override_session():
        async with session_factory() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    application.state.distribution_service_client = fake_release_server.client()
    sidecar = FakeUpdateSidecar()
    application.state.update_sidecar_client = sidecar
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield client, session_factory, sidecar, application
    await application.state.distribution_service_client.aclose()
    await database_engine.dispose()


async def set_software_update_channel(session_factory: Any, suffix: str) -> None:
    from control_plane.models import ControlPlaneSettingsRow

    async with session_factory() as session:
        session.add(ControlPlaneSettingsRow(singleton_key=1, software_update_channel=suffix))
        await session.commit()


async def test_the_offer_is_the_release_servers_next_release(api, fake_release_server) -> None:
    client, session_factory, _, _ = api
    await set_software_update_channel(session_factory, "rc")
    response = await client.get("/api/v1/control-plane/software-updates/available")
    assert response.status_code == 200, response.text
    assert response.json() == {
        "version": TARGET,
        "manifest_sha256": TARGET_SHA256,
        "suffix": "rc",
        "installed_version": INSTALLED,
        "step_reason": STEP_REASON["message"],
    }
    # The control plane asked on the channel the operator chose.
    assert [request["channel"] for request in fake_release_server.requests] == ["rc"]


async def test_no_database_transaction_is_open_while_the_release_server_is_asked(
    api, fake_release_server
) -> None:
    """Issue 171: the page that shows the update held the settings table against the
    update's own database step."""
    client, session_factory, _, _ = api
    in_use: list[int] = []
    fake_release_server.on_request = lambda: in_use.append(
        connections_in_use(session_factory.kw["bind"])
    )

    offer = await client.get("/api/v1/control-plane/software-updates/available")
    started = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": TARGET_SHA256},
    )

    assert offer.status_code == 200, offer.text
    assert started.status_code < 300, started.text
    # The next release and its manifest, then both again and the manifest to install.
    assert in_use == [0, 0, 0, 0, 0]


async def test_the_status_says_whether_the_offered_update_can_start(api, fake_release_server) -> None:
    client, session_factory, _, _ = api
    await set_software_update_channel(session_factory, "rc")
    ready = (await client.get("/api/v1/control-plane/software-updates/status")).json()
    assert ready["offered"]["version"] == TARGET
    assert ready["update_unavailable_reason"] is None

    # The release server names no step, with its reason: nothing is offered, and its
    # reason is why the update cannot start.
    behind = reason("inference-nodes-behind", "___probe___ Update the inference nodes on 3.0.0 to 3.3.0-rc.1 first.")
    fake_release_server.control_plane = {"next_release": None, "reason": behind}
    waiting = (await client.get("/api/v1/control-plane/software-updates/status")).json()
    assert waiting["offered"] is None
    assert waiting["offer_unavailable_reason"] == behind["message"]
    assert waiting["update_unavailable_reason"] == behind["message"]

    # No step and no reason: up to date.
    fake_release_server.control_plane = {"next_release": None, "reason": None}
    current = (await client.get("/api/v1/control-plane/software-updates/status")).json()
    assert current["offered"] is None
    assert current["update_unavailable_reason"] == "Up to date"


async def test_an_unreadable_offer_is_the_reason_the_update_cannot_start(api, fake_release_server) -> None:
    client, _, sidecar, _ = api
    fake_release_server.failure = httpx.Response(503, text="___probe___ the update API is down")
    answer = (await client.get("/api/v1/control-plane/software-updates/status")).json()
    assert answer["offered"] is None
    reason_text = answer["offer_unavailable_reason"]
    assert "HTTP 503" in reason_text
    assert "___probe___ the update API is down" in reason_text
    assert "https://" in reason_text and "Fix:" in reason_text
    assert answer["update_unavailable_reason"] == reason_text
    # The request is refused the same way, and nothing starts.
    refused = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": TARGET_SHA256},
    )
    assert refused.status_code == 502
    assert "___probe___ the update API is down" in refused.json()["detail"]
    assert sidecar.started == []


async def test_a_request_records_the_attempt_audits_it_and_starts_the_update_job(api) -> None:
    client, session_factory, sidecar, _ = api
    response = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": TARGET_SHA256},
    )
    assert response.status_code == 202, response.text
    attempt = response.json()
    assert (attempt["from_version"], attempt["target_version"], attempt["requested_by"]) == (INSTALLED, TARGET, "admin")
    request_id = uuid.UUID(attempt["control_plane_software_update_request_id"])
    assert sidecar.started == [(TARGET, TARGET_SHA256, request_id)]
    async with session_factory() as session:
        row = await session.get(ControlPlaneSoftwareUpdateRequestRow, request_id)
        assert row is not None and row.outcome is None and row.manifest_sha256 == TARGET_SHA256
        audit = (await session.scalars(select(ControlPlaneAuditLogRow))).one()
        assert audit.action == "control-plane.request-software-update"
        assert audit.parameters == {"from_version": INSTALLED, "target_version": TARGET}


async def test_without_an_update_sidecar_the_page_says_why_and_the_request_is_refused(api) -> None:
    client, _, _, application = api
    application.state.update_sidecar_client = None
    status_response = await client.get("/api/v1/control-plane/software-updates/status")
    assert status_response.status_code == 200
    assert status_response.json()["update_unavailable_reason"] == NO_UPDATE_SIDECAR_REASON
    refused = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": TARGET_SHA256},
    )
    assert refused.status_code == 409
    assert refused.json()["detail"] == NO_UPDATE_SIDECAR_REASON


async def test_a_digest_that_is_not_the_releases_starts_nothing(api) -> None:
    client, session_factory, sidecar, _ = api
    response = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": "f" * 64},
    )
    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "f" * 64 in detail and TARGET_SHA256 in detail
    assert "the control plane was not updated" in detail
    assert sidecar.started == []
    async with session_factory() as session:
        assert (await session.scalars(select(ControlPlaneSoftwareUpdateRequestRow))).all() == []


async def test_a_release_without_a_control_plane_is_refused(api, fake_release_server) -> None:
    client, _, sidecar, _ = api
    fake_release_server.control_plane = {"next_release": NODE_ONLY_RELEASE, "reason": None}
    response = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": NODE_ONLY_RELEASE, "manifest_sha256": NODE_ONLY_SHA256},
    )
    assert response.status_code == 409
    assert "does not include a control plane" in response.json()["detail"]
    assert sidecar.started == []


async def test_a_second_update_while_one_runs_is_refused(api) -> None:
    client, _, sidecar, _ = api
    sidecar.status["update_status"] = {"update_request_id": str(uuid.uuid4()), "phase": "downloading", "message": "x"}
    response = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": TARGET_SHA256},
    )
    assert response.status_code == 409
    assert "already running" in response.json()["detail"]
    assert sidecar.started == []


async def test_a_request_for_a_release_that_is_not_next_release_is_refused(
    api, fake_release_server
) -> None:
    """The release server names the step; a request for any other release (a newer one
    that skips a minor release, the one already installed) is refused with the release
    that is offered, and nothing is recorded or started."""
    client, session_factory, sidecar, _ = api
    for requested, digest in ((NODE_ONLY_RELEASE, NODE_ONLY_SHA256), (INSTALLED, "a" * 64)):
        response = await client.post(
            "/api/v1/control-plane/request-software-update",
            json={"version": requested, "manifest_sha256": digest},
        )
        assert response.status_code == 409, response.text
        detail = response.json()["detail"]
        assert f"offered {TARGET}, not {requested}" in detail
        assert "Nothing was changed" in detail and "Updates page" in detail
    # The release server names no step: the request is refused with its reason.
    behind = reason("inference-nodes-behind", "___probe___ Update the inference nodes first.")
    fake_release_server.control_plane = {"next_release": None, "reason": behind}
    response = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": TARGET_SHA256},
    )
    assert response.status_code == 404
    assert response.json()["detail"] == behind["message"]
    assert sidecar.started == []
    async with session_factory() as session:
        assert (await session.scalars(select(ControlPlaneSoftwareUpdateRequestRow))).all() == []


async def test_an_update_job_that_could_not_start_is_recorded_as_failed_with_the_reason(api) -> None:
    client, session_factory, sidecar, _ = api
    sidecar.start_error = "the control plane's updater answered HTTP 502: ___probe___ Docker refused"
    response = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": TARGET_SHA256},
    )
    assert response.status_code == 502
    assert "___probe___ Docker refused" in response.json()["detail"]
    async with session_factory() as session:
        row = (await session.scalars(select(ControlPlaneSoftwareUpdateRequestRow))).one()
        assert row.outcome == "failed"
        assert "___probe___ Docker refused" in (row.outcome_message or "")


async def test_a_slow_start_stays_open_and_refuses_a_second_update(api) -> None:
    """The machine downloads the program that runs the update for longer than the
    control plane waits: the update starts later, so it is not recorded as failed."""
    client, session_factory, sidecar, _ = api
    sidecar.start_error = "___probe___ no answer in time"
    sidecar.start_still_working = True
    body = {"version": TARGET, "manifest_sha256": TARGET_SHA256}
    response = await client.post("/api/v1/control-plane/request-software-update", json=body)
    assert response.status_code == 202, response.text
    assert response.json()["outcome"] is None

    status = (await client.get("/api/v1/control-plane/software-updates/status")).json()
    assert status["in_progress"]["phase"] == "queued"
    assert "is running" in status["update_unavailable_reason"]
    second = await client.post("/api/v1/control-plane/request-software-update", json=body)
    assert second.status_code == 409, second.text
    async with session_factory() as session:
        row = (await session.scalars(select(ControlPlaneSoftwareUpdateRequestRow))).one()
        assert row.outcome is None


async def test_an_unreadable_status_file_says_how_to_go_on(api) -> None:
    client, _session_factory, sidecar, _ = api
    sidecar.status = {
        "installed": None, "update_status": None, "update_job": None,
        "update_status_error": "update-status.json in the state directory is not readable: ___probe___",
    }
    response = await client.get("/api/v1/control-plane/software-updates/status")
    assert response.status_code == 200, response.text
    reason = response.json()["update_unavailable_reason"]
    assert "___probe___" in reason and "state/update-status.json" in reason and "Fix:" in reason
    refused = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": TARGET_SHA256},
    )
    assert refused.status_code == 409
    assert refused.json()["detail"] == reason


@pytest.mark.parametrize(("minutes", "warned"), [(5, False), (45, True)])
async def test_a_database_update_that_takes_too_long_is_a_warning_not_a_stop(api, minutes, warned) -> None:
    client, _session_factory, sidecar, _ = api
    request_id = uuid.uuid4()
    sidecar.status = {
        "installed": None,
        "update_status": {
            "update_request_id": str(request_id), "phase": "migrating", "message": "___probe___ updating",
            "updated_at": (datetime.now(UTC) - timedelta(minutes=minutes)).isoformat(),
        },
        "update_job": {"update_request_id": str(request_id), "running": True, "exit_code": None},
    }
    progress = (await client.get("/api/v1/control-plane/software-updates/status")).json()["in_progress"]
    assert progress["phase"] == "migrating"
    assert ("sudo onprem-ai-ctl doctor" in progress["message"]) is warned
    assert progress["message"].startswith("___probe___ updating")


async def test_the_status_shows_progress_and_records_the_outcome_once(api, monkeypatch: pytest.MonkeyPatch) -> None:
    client, session_factory, sidecar, _ = api
    started = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": TARGET_SHA256},
    )
    request_id = started.json()["control_plane_software_update_request_id"]
    sidecar.status["update_status"] = {
        "update_request_id": request_id, "phase": "migrating", "cause": "",
        "message": "Updating the database.", "updated_at": "2026-09-29T00:00:00Z",
    }
    progress = (await client.get("/api/v1/control-plane/software-updates/status")).json()
    assert progress["in_progress"]["phase"] == "migrating"
    assert progress["attempts"][0]["outcome"] is None
    assert progress["update_unavailable_reason"] == (
        "An update of the control plane is running; its progress is shown here."
    )

    sidecar.status["update_status"] = {
        "update_request_id": request_id, "phase": "healthy", "cause": "",
        "message": f"The control plane runs {TARGET}.", "updated_at": "2026-09-29T00:01:00Z",
    }
    reports: list[Any] = []

    async def no_report(**kwargs: Any) -> str:
        reports.append(kwargs)
        return "___probe___"

    monkeypatch.setattr(control_plane_updates, "record_error_report", no_report)
    for _ in range(2):
        finished = (await client.get("/api/v1/control-plane/software-updates/status")).json()
    assert finished["in_progress"] is None
    assert finished["attempts"][0]["outcome"] == "healthy"
    assert finished["attempts"][0]["error_report_id"] is None
    assert reports == []


async def test_an_unexpected_failure_writes_one_error_report_and_names_it(session_factory_only) -> None:
    session_factory = session_factory_only
    request_id = uuid.uuid4()
    async with session_factory() as session:
        session.add(
            ControlPlaneSoftwareUpdateRequestRow(
                control_plane_software_update_request_id=request_id, from_version=INSTALLED,
                target_version=TARGET, manifest_sha256="a" * 64, requested_at=datetime.now(UTC),
            )
        )
        await session.commit()
    calls: list[dict[str, Any]] = []

    async def fake_report(**kwargs: Any) -> str:
        calls.append(kwargs)
        return "01aaaaaa-0000-7000-8000-000000000001"

    original = control_plane_updates.record_error_report
    control_plane_updates.record_error_report = fake_report
    try:
        status_file = {
            "update_request_id": str(request_id), "phase": "rolled-back", "cause": "unexpected",
            "message": f"{TARGET} did not become healthy; went back to {INSTALLED}.",
        }
        for _ in range(3):
            async with session_factory() as session:
                await record_finished_update(session, status_file)
    finally:
        control_plane_updates.record_error_report = original
    assert len(calls) == 1
    assert calls[0]["involved_object_ids"] == {"control_plane_software_update_request_id": str(request_id)}
    async with session_factory() as session:
        row = await session.get(ControlPlaneSoftwareUpdateRequestRow, request_id)
        assert row is not None
        assert (row.outcome, row.error_report_id) == ("rolled-back", "01aaaaaa-0000-7000-8000-000000000001")


async def test_an_expected_failure_writes_no_error_report(session_factory_only) -> None:
    session_factory = session_factory_only
    request_id = uuid.uuid4()
    async with session_factory() as session:
        session.add(
            ControlPlaneSoftwareUpdateRequestRow(
                control_plane_software_update_request_id=request_id, from_version=INSTALLED,
                target_version=TARGET, manifest_sha256="a" * 64, requested_at=datetime.now(UTC),
            )
        )
        await session.commit()
    calls: list[Any] = []

    async def fake_report(**kwargs: Any) -> str:
        calls.append(kwargs)
        return "x"

    original = control_plane_updates.record_error_report
    control_plane_updates.record_error_report = fake_report
    try:
        async with session_factory() as session:
            await record_finished_update(
                session,
                {"update_request_id": str(request_id), "phase": "failed", "cause": "expected",
                 "message": "Could not download the images; start the update again."},
            )
    finally:
        control_plane_updates.record_error_report = original
    assert calls == []
    async with session_factory() as session:
        row = await session.get(ControlPlaneSoftwareUpdateRequestRow, request_id)
        assert row is not None and row.outcome == "failed" and row.error_report_id is None


async def test_an_unreadable_sidecar_says_so_and_the_control_plane_keeps_serving(api) -> None:
    client, _, sidecar, _ = api
    # The operator reads this; it names what they know, never the sidecar.
    sidecar.read_error = "the control plane's updater did not answer (ConnectError): refused"
    response = await client.get("/api/v1/control-plane/software-updates/status")
    assert response.status_code == 502
    detail = response.json()["detail"]
    assert "did not answer (ConnectError): refused" in detail
    assert "sidecar" not in detail and "proxy" not in detail


async def test_an_updater_restarting_with_a_running_update_shows_the_update_not_a_failure(api) -> None:
    """The update-job recreates every service, the updater among them: while it does not
    answer, the update shows as running, with no 502 and so no error report."""
    client, session_factory, sidecar, _ = api
    request_id = await _request_row(session_factory, minutes_ago=4)
    sidecar.read_error = "the control plane's updater did not answer (ConnectError): refused"
    sidecar.read_error_answered = False
    response = await client.get("/api/v1/control-plane/software-updates/status")
    assert response.status_code == 200
    answer = response.json()
    assert answer["in_progress"]["control_plane_software_update_request_id"] == str(request_id)
    assert answer["in_progress"]["phase"] == "switching"
    assert answer["in_progress"]["message"] == control_plane_updates.UPDATER_RESTARTING_MESSAGE
    assert answer["update_unavailable_reason"] is not None
    assert answer["offered"] is None
    assert [attempt["outcome"] for attempt in answer["attempts"]] == [None]


async def test_an_updater_silent_past_the_restart_deadline_is_a_failure_that_says_so(
    api, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A restart that does not end is never shown as running for ever: past the deadline
    the silence is a failure, which names the update and how long it has been."""
    client, session_factory, sidecar, _ = api
    await _request_row(session_factory, minutes_ago=40)
    sidecar.read_error = "the control plane's updater did not answer (ConnectError): refused"
    sidecar.read_error_answered = False
    assert (await client.get("/api/v1/control-plane/software-updates/status")).status_code == 200
    monkeypatch.setattr(
        control_plane_updates, "_updater_silent_since", datetime.now(UTC) - timedelta(minutes=31)
    )
    response = await client.get("/api/v1/control-plane/software-updates/status")
    assert response.status_code == 502
    detail = response.json()["detail"]
    assert f"The update to {TARGET}" in detail
    assert "has not come back for 31 minutes, longer than the 30 minutes" in detail
    # The updater answering again starts the clock over.
    sidecar.read_error = None
    assert (await client.get("/api/v1/control-plane/software-updates/status")).status_code == 200
    assert control_plane_updates._updater_silent_since is None


async def test_a_silent_updater_without_an_update_is_a_failure(api) -> None:
    client, _, sidecar, _ = api
    sidecar.read_error = "the control plane's updater did not answer (ConnectError): refused"
    sidecar.read_error_answered = False
    response = await client.get("/api/v1/control-plane/software-updates/status")
    assert response.status_code == 502
    assert "reload this page in a moment" in response.json()["detail"]


async def test_an_updater_that_answers_with_a_failure_during_an_update_is_still_a_failure(api) -> None:
    client, session_factory, sidecar, _ = api
    await _request_row(session_factory, minutes_ago=4)
    sidecar.read_error = "the control plane's updater answered HTTP 500: ___probe___ unreadable"
    response = await client.get("/api/v1/control-plane/software-updates/status")
    assert response.status_code == 502
    assert "___probe___ unreadable" in response.json()["detail"]


@pytest.fixture
async def session_factory_only(tmp_path: Path) -> AsyncIterator[Any]:
    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "cp-updates-only.sqlite")
    yield session_factory
    await database_engine.dispose()


async def _request_row(session_factory: Any, minutes_ago: float) -> uuid.UUID:
    request_id = uuid.uuid4()
    async with session_factory() as session:
        session.add(
            ControlPlaneSoftwareUpdateRequestRow(
                control_plane_software_update_request_id=request_id, from_version=INSTALLED,
                target_version=TARGET, manifest_sha256="a" * 64,
                requested_at=datetime.now(UTC) - timedelta(minutes=minutes_ago),
            )
        )
        await session.commit()
    return request_id


async def test_an_update_whose_job_exited_without_an_outcome_is_closed_as_failed_once(
    session_factory_only, monkeypatch: pytest.MonkeyPatch
) -> None:
    """#302: a job that exited without its last phase (here, refused by the machine's
    security policy) left the request "Updating" forever. It is closed as failed, with
    the job's exit, the next step, and one error report the row names."""
    session_factory = session_factory_only
    request_id = await _request_row(session_factory, minutes_ago=10)
    calls: list[dict[str, Any]] = []

    async def fake_report(**kwargs: Any) -> str:
        calls.append(kwargs)
        return "01aaaaaa-0000-7000-8000-000000000002"

    monkeypatch.setattr(control_plane_updates, "record_error_report", fake_report)
    sidecar_status = {
        "installed": {"release": INSTALLED},
        "update_status": {"update_request_id": str(request_id), "phase": "downloading", "message": "x"},
        "update_job": {"update_request_id": str(request_id), "running": False, "exit_code": 1},
        "update_log_tail": "line 4 | line 5 | ___probe___ the registry did not answer",
    }
    for _ in range(2):
        async with session_factory() as session:
            await control_plane_updates.close_updates_without_a_job(session, sidecar_status)
    assert len(calls) == 1
    async with session_factory() as session:
        row = await session.get(ControlPlaneSoftwareUpdateRequestRow, request_id)
        assert row is not None and row.outcome == "failed"
        assert row.error_report_id == "01aaaaaa-0000-7000-8000-000000000002"
        message = row.outcome_message or ""
        assert "exit code 1" in message and "while it was downloading the release" in message
        assert "phase" not in message and "update job" not in message
        assert f"state/updates/{request_id}.log" in message and "start the update again" in message
        assert "Its last lines: line 4 | line 5 | ___probe___ the registry did not answer" in message
        assert len(message) < 1000 and "update job" not in message


async def test_an_update_whose_job_still_runs_or_just_started_is_left_alone(
    session_factory_only, monkeypatch: pytest.MonkeyPatch
) -> None:
    session_factory = session_factory_only
    running = await _request_row(session_factory, minutes_ago=10)
    fresh = await _request_row(session_factory, minutes_ago=0)

    async def no_report(**kwargs: Any) -> str:
        raise AssertionError("no report for an update that may still run")

    monkeypatch.setattr(control_plane_updates, "record_error_report", no_report)
    async with session_factory() as session:
        await control_plane_updates.close_updates_without_a_job(session, {
            "update_status": {"update_request_id": str(running), "phase": "verifying"},
            "update_job": {"update_request_id": str(running), "running": True, "exit_code": None},
        })
    async with session_factory() as session:
        for request_id in (running, fresh):
            row = await session.get(ControlPlaneSoftwareUpdateRequestRow, request_id)
            assert row is not None and row.outcome is None


async def test_a_request_no_job_ever_ran_for_is_closed_with_its_reason(
    session_factory_only, monkeypatch: pytest.MonkeyPatch
) -> None:
    session_factory = session_factory_only
    request_id = await _request_row(session_factory, minutes_ago=13)

    async def fake_report(**kwargs: Any) -> str:
        return "01aaaaaa-0000-7000-8000-000000000003"

    monkeypatch.setattr(control_plane_updates, "record_error_report", fake_report)
    async with session_factory() as session:
        await control_plane_updates.close_updates_without_a_job(
            session, {"installed": None, "update_status": None, "update_job": None}
        )
    async with session_factory() as session:
        row = await session.get(ControlPlaneSoftwareUpdateRequestRow, request_id)
        assert row is not None and row.outcome == "failed"
        assert "did not start on the control plane's machine" in (row.outcome_message or "")



async def test_two_backend_instances_close_one_request_with_one_error_report(
    session_factory_only, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The row is claimed before the report is written: the instance that loses the
    claim writes nothing, so one request never gets two reports."""
    session_factory = session_factory_only
    request_id = await _request_row(session_factory, minutes_ago=10)
    calls: list[dict[str, Any]] = []

    async def fake_report(**kwargs: Any) -> str:
        calls.append(kwargs)
        return "01aaaaaa-0000-7000-8000-000000000004"

    monkeypatch.setattr(control_plane_updates, "record_error_report", fake_report)
    sidecar_status = {
        "update_status": {"update_request_id": str(request_id), "phase": "verifying"},
        "update_job": {"update_request_id": str(request_id), "running": False, "exit_code": 137},
    }
    # Both instances read the open row before either closes it: the reads are
    # gated so that neither goes on until both have read.
    both_read = asyncio.Barrier(2)
    original_scalars = AsyncSession.scalars

    async def gated_scalars(self: AsyncSession, *args: Any, **kwargs: Any) -> Any:
        result = await original_scalars(self, *args, **kwargs)
        await both_read.wait()
        return result

    monkeypatch.setattr(AsyncSession, "scalars", gated_scalars)
    async with session_factory() as first, session_factory() as second:
        await asyncio.gather(
            control_plane_updates.close_updates_without_a_job(first, sidecar_status),
            control_plane_updates.close_updates_without_a_job(second, sidecar_status),
        )
    monkeypatch.setattr(AsyncSession, "scalars", original_scalars)
    assert len(calls) == 1
    async with session_factory() as session:
        row = await session.get(ControlPlaneSoftwareUpdateRequestRow, request_id)
        assert row is not None and row.outcome == "failed"
        assert row.error_report_id == "01aaaaaa-0000-7000-8000-000000000004"


async def test_a_queued_update_whose_job_runs_is_not_closed(
    session_factory_only, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The update names its request as queued before it waits on the machine; while
    its job runs, the request stays open however long it waits."""
    session_factory = session_factory_only
    request_id = await _request_row(session_factory, minutes_ago=30)

    async def no_report(**kwargs: Any) -> str:
        raise AssertionError("no report for an update that waits")

    monkeypatch.setattr(control_plane_updates, "record_error_report", no_report)
    async with session_factory() as session:
        await control_plane_updates.close_updates_without_a_job(session, {
            "update_status": {"update_request_id": str(request_id), "phase": "queued"},
            "update_job": {"update_request_id": str(request_id), "running": True, "exit_code": None},
        })
    async with session_factory() as session:
        row = await session.get(ControlPlaneSoftwareUpdateRequestRow, request_id)
        assert row is not None and row.outcome is None


async def test_a_queued_update_refuses_a_second_one(api) -> None:
    client, _, sidecar, _ = api
    request_id = str(uuid.uuid4())
    sidecar.status["update_status"] = {"update_request_id": request_id, "phase": "queued", "message": "Waits."}
    sidecar.status["update_job"] = {"update_request_id": request_id, "running": True, "exit_code": None}
    response = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": TARGET_SHA256},
    )
    assert response.status_code == 409
    assert sidecar.started == []


async def test_an_update_whose_job_is_gone_does_not_block_the_next_one(
    api, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A status left in flight by a job that ended without its outcome: the old row is
    closed as failed, with its report, and the new update starts."""
    client, session_factory, sidecar, _ = api
    old_request = await _request_row(session_factory, minutes_ago=10)
    reports: list[dict[str, Any]] = []

    async def fake_report(**kwargs: Any) -> str:
        reports.append(kwargs)
        return "01aaaaaa-0000-7000-8000-000000000005"

    monkeypatch.setattr(control_plane_updates, "record_error_report", fake_report)
    sidecar.status["update_status"] = {"update_request_id": str(old_request), "phase": "switching", "message": "x"}
    sidecar.status["update_job"] = {"update_request_id": str(old_request), "running": False, "exit_code": 137}

    response = await client.post(
        "/api/v1/control-plane/request-software-update",
        json={"version": TARGET, "manifest_sha256": TARGET_SHA256},
    )

    assert response.status_code == 202, response.text
    assert len(sidecar.started) == 1 and len(reports) == 1
    async with session_factory() as session:
        row = await session.get(ControlPlaneSoftwareUpdateRequestRow, old_request)
        assert row is not None and row.outcome == "failed"
        assert row.error_report_id == "01aaaaaa-0000-7000-8000-000000000005"
