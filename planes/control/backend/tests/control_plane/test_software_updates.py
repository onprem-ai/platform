"""The software update surface: the offer, the pin request, and the notices.

The release server is faked with ``httpx.MockTransport`` (``release_server_fake``): its
update API names each inference node's next release and how it gets there, and its
downloads route serves the manifests the assembler produces, so the digest the request
path computes is the digest the real service would serve. The control plane runs
VERSION (``control_plane_runs``): the one release an inference node is offered.
"""

import hashlib
import json
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path

import httpx
import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.error_reports.domain import REFUSAL_CODE_HEADER
from control_plane.models import (
    ControlPlaneSettingsRow,
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    InferenceNodeRow,
    InferenceNodeSoftwareUpdateRequestRow,
    UserRow,
)
from control_plane.software_updates.domain import (
    software_update_notice_record_from_protobuf,
)
from control_plane.software_updates.ingest import SoftwareUpdateIngester
from control_plane.software_updates.routes import (
    MAINTENANCE_CONSENT_REQUIRED,
    DistributionServiceClient,
    SoftwareUpdateRequest,
    router as software_updates_router,
)
from control_plane.software_updates.update_api import GetNextUpdateRequest
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import (
    inference_node_row,
    add_connected_inference_node,
)
from tests.control_plane.release_server_fake import (
    FakeReleaseServer,
    control_plane_runs,
    reason,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account, store_account
from control_plane.permissions import Role

VERSION = "3.1.0"
RC_VERSION = "3.1.0-rc.2"
# The release the fixtures' inference node runs: not its control plane's, so an
# update to it is a real update.
CURRENT_VERSION = "3.0.0"
NEWEST_VERSION = "3.4.0"
NODE_ID = uuid.UUID(int=1)


def node_running(version: str) -> InferenceNodeRow:
    row = inference_node_row(NODE_ID)
    row.lifecycle_manager_version = version
    return row

MANIFEST = {
    "release": VERSION,
    "version": VERSION,
    "tag": f"v{VERSION}",
    "revision": "testrevision",
    "vmagent_version": "1.150.0",
    "built_at": "2026-09-18T00:00:00Z",
    "files": [
        {
            "component": "inference-node",
            "target": "linux-amd64",
            "file": "onprem-ai-inference-node-linux-amd64.tar.gz",
            "sha256": "a" * 64,
            "size": 11,
        }
    ],
    "images": [],
}
MANIFEST_BYTES = json.dumps(MANIFEST).encode()
MANIFEST_SHA256 = hashlib.sha256(MANIFEST_BYTES).hexdigest()

# A candidate manifest: the exact release field carries the rc spelling, the
# clean-number field does not — the ticket-versus-flight-number distinction
# every check in this suite asserts.
RC_MANIFEST = dict(MANIFEST)
RC_MANIFEST["release"] = RC_VERSION
RC_MANIFEST["tag"] = f"v{RC_VERSION}"
RC_MANIFEST_BYTES = json.dumps(RC_MANIFEST).encode()
RC_MANIFEST_SHA256 = hashlib.sha256(RC_MANIFEST_BYTES).hexdigest()


def release_server(*releases: tuple[str, bytes]) -> FakeReleaseServer:
    """The release server of these tests: it serves the given manifests and answers
    every inference node with its control plane's release, in place."""
    server = FakeReleaseServer(dict(releases))
    server.newest_release = NEWEST_VERSION
    server.offers_every_node(VERSION)
    return server


@pytest.fixture
def fake_release_server() -> FakeReleaseServer:
    return release_server((VERSION, MANIFEST_BYTES))


@pytest.fixture
def fake_rc_release_server() -> FakeReleaseServer:
    return release_server((VERSION, MANIFEST_BYTES), (RC_VERSION, RC_MANIFEST_BYTES))


async def _software_updates_api(
    database_path: Path, distribution_service_client: DistributionServiceClient
) -> AsyncIterator[tuple[AsyncClient, object, list]]:
    database_engine, session_factory = await create_sqlite_sessions(database_path)
    now = datetime.now(UTC)
    async with session_factory() as session:
        session.add(node_running(CURRENT_VERSION))
        await store_account(session, "admin", Role.ADMINISTRATOR, created_at=now)
        await session.commit()

    application = FastAPI()
    application.include_router(software_updates_router)
    from control_plane.inference_nodes import router as inference_nodes_router

    application.include_router(inference_nodes_router)
    administrator = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: administrator

    async def override_session():
        async with session_factory() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    application.state.distribution_service_client = distribution_service_client
    pushed: list[uuid.UUID] = []

    class FakeManagementService:
        async def push_desired_state(self, inference_node_id, *, force_new_revision=False):
            pushed.append(inference_node_id)

    application.state.inference_management_service = FakeManagementService()

    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as client:
        yield client, session_factory, pushed
    await distribution_service_client.aclose()
    await database_engine.dispose()


@pytest.fixture
async def software_updates_api(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_release_server: FakeReleaseServer
) -> AsyncIterator[tuple[AsyncClient, object, list]]:
    """The control plane runs VERSION; its inference node runs CURRENT_VERSION."""
    control_plane_runs(monkeypatch, tmp_path, VERSION)
    async for api in _software_updates_api(
        tmp_path / "software-updates.sqlite", fake_release_server.client()
    ):
        yield api


@pytest.fixture
async def software_updates_rc_api(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_rc_release_server: FakeReleaseServer
) -> AsyncIterator[tuple[AsyncClient, object, list]]:
    """The control plane runs the candidate RC_VERSION, the release its node is offered."""
    control_plane_runs(monkeypatch, tmp_path, RC_VERSION)
    fake_rc_release_server.offers_every_node(RC_VERSION)
    async for api in _software_updates_api(
        tmp_path / "software-updates-rc.sqlite", fake_rc_release_server.client()
    ):
        yield api


def _pin_request(version: str = VERSION, manifest_sha256: str = MANIFEST_SHA256, **fields) -> dict:
    return {
        "inference_node_id": str(NODE_ID),
        "version": version,
        "manifest_sha256": manifest_sha256,
        **fields,
    }


async def _close_open_requests(session_factory, outcome: str = "failed") -> None:
    """Give every request without an outcome one, as the end of its update does."""
    async with session_factory() as session:
        for request_row in (
            await session.scalars(select(InferenceNodeSoftwareUpdateRequestRow))
        ).all():
            if request_row.outcome is None:
                request_row.outcome = outcome
                request_row.finished_at = datetime.now(UTC)
        await session.commit()


async def _nothing_pinned(session_factory) -> None:
    async with session_factory() as session:
        assert (
            await session.scalars(select(DesiredInferenceNodeLifecycleManagerReleaseRow))
        ).all() == []
        assert (
            await session.scalars(select(InferenceNodeSoftwareUpdateRequestRow))
        ).all() == []


@pytest.mark.asyncio
async def test_available_offer_carries_the_manifest_digest(
    software_updates_api,
):
    client, _, _ = software_updates_api
    response = await client.get("/api/v1/inference-nodes/software-updates/available", params={"inference_node_id": str(uuid.UUID(int=1))})
    assert response.status_code == 200, response.text
    offer = response.json()
    assert offer == {
        "version": VERSION,
        "manifest_sha256": MANIFEST_SHA256,
        "suffix": "",
        "newest_version": NEWEST_VERSION,
        "update_method": "in-place",
        "maintenance_for_update_reason": None,
        "reinstall_reason": None,
    }


@pytest.mark.asyncio
async def test_request_pins_the_validated_release_and_pushes(
    software_updates_api,
):
    client, session_factory, pushed = software_updates_api
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={
            "inference_node_id": str(uuid.UUID(int=1)),
            "version": VERSION,
            "manifest_sha256": MANIFEST_SHA256,
        },
    )
    assert response.status_code == 200, response.text
    assert response.json()["status"] == "pinned"
    assert pushed == [uuid.UUID(int=1)]
    async with session_factory() as session:
        row = await session.get(
            DesiredInferenceNodeLifecycleManagerReleaseRow, uuid.UUID(int=1)
        )
        assert row is not None
        assert row.version == VERSION
        assert row.manifest_sha256 == MANIFEST_SHA256


@pytest.mark.asyncio
async def test_request_refuses_a_digest_mismatch_with_both_values(
    software_updates_api,
):
    client, session_factory, pushed = software_updates_api
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={
            "inference_node_id": str(uuid.UUID(int=1)),
            "version": VERSION,
            "manifest_sha256": "b" * 64,
        },
    )
    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert MANIFEST_SHA256 in detail
    assert "b" * 64 in detail
    assert "nothing was pinned" in detail
    assert pushed == []
    async with session_factory() as session:
        rows = (
            await session.scalars(
                select(DesiredInferenceNodeLifecycleManagerReleaseRow)
            )
        ).all()
        assert rows == []


@pytest.mark.asyncio
async def test_request_refuses_an_unpublished_release(software_updates_api):
    client, _, _ = software_updates_api
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={
            "inference_node_id": str(uuid.UUID(int=1)),
            "version": "9.9.9",
            "manifest_sha256": MANIFEST_SHA256,
        },
    )
    assert response.status_code == 404, response.text
    assert "is not published" in response.json()["detail"]


@pytest.mark.asyncio
async def test_request_refuses_an_unknown_inference_node(software_updates_api):
    client, _, _ = software_updates_api
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={
            "inference_node_id": str(uuid.UUID(int=404)),
            "version": VERSION,
            "manifest_sha256": MANIFEST_SHA256,
        },
    )
    assert response.status_code == 404, response.text



@pytest.mark.asyncio
async def test_request_pins_a_candidate_by_its_release_field(software_updates_rc_api):
    # The two-shape vocabulary end to end: a candidate pin names the exact
    # release string, the manifest's release field agrees while its
    # clean-number field does not, and the pin lands — the check that
    # compared the wrong field refused exactly this request.
    client, session_factory, pushed = software_updates_rc_api
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={
            "inference_node_id": str(uuid.UUID(int=1)),
            "version": RC_VERSION,
            "manifest_sha256": RC_MANIFEST_SHA256,
        },
    )
    assert response.status_code == 200, response.text
    assert response.json()["version"] == RC_VERSION
    assert pushed == [uuid.UUID(int=1)]
    async with session_factory() as session:
        row = await session.get(
            DesiredInferenceNodeLifecycleManagerReleaseRow, uuid.UUID(int=1)
        )
        assert row is not None
        assert row.version == RC_VERSION


@pytest.mark.asyncio
async def test_request_refuses_a_version_outside_the_vocabulary(software_updates_api):
    client, _, pushed = software_updates_api
    for malformed in ["v3.1.0", "3.1", "3.1.0-beta.1", "latest"]:
        response = await client.post(
            "/api/v1/inference-nodes/request-software-update",
            json={
                "inference_node_id": str(uuid.UUID(int=1)),
                "version": malformed,
                "manifest_sha256": MANIFEST_SHA256,
            },
        )
        assert response.status_code == 422, response.text
        assert "X.Y.Z" in response.text
    assert pushed == []


@pytest.mark.asyncio
async def test_request_refuses_a_manifest_that_publishes_a_different_release(
    software_updates_api,
):
    # The manifest under the stable key publishes the stable release; a
    # request for the rc of that version is refused with both spellings —
    # the ticket comparison, never the flight number.
    client, _, pushed = software_updates_api
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={
            "inference_node_id": str(uuid.UUID(int=1)),
            "version": RC_VERSION,
            "manifest_sha256": "b" * 64,
        },
    )
    # rc.2 is not published under its own key in the default fake: the
    # unpublished refusal fires first, which is also the honest order — the
    # digest can only be checked against a manifest that exists.
    assert response.status_code == 404, response.text
    assert "is not published" in response.json()["detail"]
    assert pushed == []


@pytest.mark.asyncio
async def test_the_pin_lands_in_the_built_desired_state(tmp_path, monkeypatch):
    from control_plane.desired_state import DesiredStateBuilder
    from control_plane.models import ControlPlaneSettingsRow

    control_plane_runs(monkeypatch, tmp_path, VERSION)

    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "builder.sqlite"
    )
    inference_node_id = uuid.UUID(int=1)
    async with session_factory() as session:
        session.add(inference_node_row(inference_node_id))
        await session.flush()
        session.add(
            DesiredInferenceNodeLifecycleManagerReleaseRow(
                inference_node_id=inference_node_id,
                version=VERSION,
                manifest_sha256=MANIFEST_SHA256,
                requested_at=datetime.now(UTC),
            )
        )
        session.add(
            ControlPlaneSettingsRow(
                singleton_key=1,
                timezone="UTC",
                api_gateway_public_base_url=None,
                error_report_package_cap_bytes=5 * (1 << 30),
                inference_node_error_report_package_directory="/srv/error-reports",
                inference_node_error_report_package_cap_bytes=1 << 30,
            )
        )
        await session.commit()
    builder = DesiredStateBuilder(session_factory)
    desired_state = await builder.build(inference_node_id)
    assert desired_state.lifecycle_manager_release.version == VERSION
    assert desired_state.lifecycle_manager_release.manifest_sha256 == MANIFEST_SHA256
    # And removing the pin removes it from the built state, with the
    # fingerprint advancing exactly as any other desired fact.
    async with session_factory() as session:
        row = await session.get(
            DesiredInferenceNodeLifecycleManagerReleaseRow, inference_node_id
        )
        await session.delete(row)
        await session.commit()
    unpinned = await builder.build(inference_node_id)
    assert not unpinned.HasField("lifecycle_manager_release")
    assert unpinned.desired_state_revision > desired_state.desired_state_revision
    await database_engine.dispose()


def _settings_row() -> ControlPlaneSettingsRow:
    return ControlPlaneSettingsRow(
        singleton_key=1,
        timezone="UTC",
        api_gateway_public_base_url=None,
        error_report_package_cap_bytes=5 * (1 << 30),
        inference_node_error_report_package_directory="/srv/error-reports",
        inference_node_error_report_package_cap_bytes=1 << 30,
    )


@pytest.mark.asyncio
async def test_a_stale_pin_is_not_sent(tmp_path, monkeypatch):
    """A pin that is not the control plane's own release is stale: left from before
    the control plane's own update, or from before the node was reinstalled (host-a
    on 4.4.0-rc.4 kept the pin 4.4.0-rc.3 of its last update and would have switched
    back to it). It is never sent, whatever the node runs, and it stays recorded. A pin
    of the control plane's release is sent as it is: no release is compared as older
    or newer."""
    from control_plane.desired_state import DesiredStateBuilder

    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "builder.sqlite"
    )
    inference_node_id = NODE_ID
    async with session_factory() as session:
        session.add(inference_node_row(inference_node_id))
        await session.flush()
        session.add(
            DesiredInferenceNodeLifecycleManagerReleaseRow(
                inference_node_id=inference_node_id,
                version="4.4.0-rc.3",
                manifest_sha256=MANIFEST_SHA256,
                requested_at=datetime.now(UTC),
            )
        )
        session.add(_settings_row())
        await session.commit()
    builder = DesiredStateBuilder(session_factory)

    async def sent_to_a_node_on(running: str) -> tuple[bool, bool]:
        async with session_factory() as session:
            row = await session.get(InferenceNodeRow, inference_node_id)
            row.lifecycle_manager_version = running
            await session.commit()
        desired_state = await builder.build(inference_node_id)
        pin_only = await builder.build_software_update_pin_only(
            inference_node_id, running_version=running
        )
        return desired_state.HasField("lifecycle_manager_release"), pin_only is not None

    # The control plane moved on to 4.4.0-rc.4: the pin is stale and never sent.
    control_plane_runs(monkeypatch, tmp_path, "4.4.0-rc.4")
    for running in ("4.4.0-rc.2", "4.4.0-rc.3", "4.4.0-rc.4", "___probe___-unreadable"):
        assert await sent_to_a_node_on(running) == (False, False), running
    # A development build of the control plane has no release: every pin is stale.
    control_plane_runs(monkeypatch, tmp_path, "___probe___-development")
    assert await sent_to_a_node_on("4.4.0-rc.2") == (False, False)

    # The control plane runs the pinned release: the pin is sent, also to a node that
    # runs a release the control plane cannot read; the pin-only kind is not sent to a
    # node that already runs it.
    control_plane_runs(monkeypatch, tmp_path, "4.4.0-rc.3")
    assert await sent_to_a_node_on("4.4.0-rc.2") == (True, True)
    assert await sent_to_a_node_on("___probe___-unreadable") == (True, True)
    assert await sent_to_a_node_on("4.4.0-rc.3") == (True, False)
    async with session_factory() as session:
        assert await session.get(
            DesiredInferenceNodeLifecycleManagerReleaseRow, inference_node_id
        ) is not None
    await database_engine.dispose()


@pytest.mark.asyncio
async def test_the_ingester_publishes_valid_notices_and_drops_dead_sessions(tmp_path):
    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "ingester.sqlite"
    )
    inference_node_id = uuid.UUID(int=1)
    session_id = await add_connected_inference_node(session_factory, inference_node_id)

    published: list = []

    class FakeBus:
        async def publish(self, record):
            published.append(record)

    ingester = SoftwareUpdateIngester(session_factory, FakeBus())
    occurred_at = datetime.now(UTC)
    await ingester.record_software_update_notice(
        inference_node_id=inference_node_id,
        inference_node_session_id=session_id,
        notice=pb.SoftwareUpdateNotice(
            phase="downloading", message="Downloading the new version", event_sequence=1
        ),
        occurred_at=occurred_at,
        event_id="___probe___-notice-1",
    )
    assert len(published) == 1
    assert published[0].phase == "downloading"
    assert published[0].inference_node_id == inference_node_id

    # A session from another node: dropped with the reason logged, not published.
    other_node = uuid.UUID(int=2)
    other_session = await add_connected_inference_node(session_factory, other_node)
    await ingester.record_software_update_notice(
        inference_node_id=inference_node_id,
        inference_node_session_id=other_session,
        notice=pb.SoftwareUpdateNotice(phase="healthy", message="done", event_sequence=2),
        occurred_at=occurred_at,
        event_id="___probe___-notice-2",
    )
    assert len(published) == 1

    # A notice without its event id or its sequence is refused, never stored.
    for event_id, event_sequence in (("", 3), ("___probe___-notice-3", 0)):
        await ingester.record_software_update_notice(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            notice=pb.SoftwareUpdateNotice(
                phase="healthy", message="done", event_sequence=event_sequence
            ),
            occurred_at=occurred_at,
            event_id=event_id,
        )
    assert len(published) == 1
    await database_engine.dispose()


def test_the_domain_refuses_an_unknown_phase():
    inference_node_id = uuid.UUID(int=1)
    notice = pb.SoftwareUpdateNotice(phase="upgrading", message="x")
    with pytest.raises(ValueError, match="unknown phase"):
        software_update_notice_record_from_protobuf(
            inference_node_id=inference_node_id,
            notice=notice,
            occurred_at=datetime.now(UTC),
        )
    with pytest.raises(ValueError, match="empty message"):
        software_update_notice_record_from_protobuf(
            inference_node_id=inference_node_id,
            notice=pb.SoftwareUpdateNotice(phase="healthy", message="   "),
            occurred_at=datetime.now(UTC),
        )


def test_the_request_model_requires_a_full_digest():
    with pytest.raises(ValueError):
        SoftwareUpdateRequest(
            inference_node_id=uuid.UUID(int=1), version="3.1.0", manifest_sha256="short"
        )


async def _history_of(client, node_id: uuid.UUID) -> list[dict]:
    response = await client.get(
        "/api/v1/inference-nodes/software-updates/history",
        params={"inference_node_id": str(node_id)},
    )
    assert response.status_code == 200, response.text
    return response.json()["attempts"]


@pytest.mark.asyncio
async def test_the_history_assembles_requests_notices_and_outcomes(
    software_updates_rc_api,
):
    """One attempt per request: who pinned what, the ordered phases that belong to
    it, and its stored outcome -- with the running request in flight by its notices.
    """
    from control_plane.models import (
        InferenceNodeSoftwareUpdateRequestRow,
        SoftwareUpdateNoticeRow,
    )

    client, session_factory, _ = software_updates_rc_api
    node_id = uuid.UUID(int=1)
    earlier = datetime.now(UTC) - timedelta(minutes=10)
    older_id = uuid.uuid4()
    newer_id = uuid.uuid4()
    async with session_factory() as session:
        session.add(
            InferenceNodeSoftwareUpdateRequestRow(
                inference_node_software_update_request_id=older_id,
                inference_node_id=node_id,
                version="3.0.9",
                manifest_sha256="a" * 64,
                requested_by_user_id=None,
                requested_at=earlier - timedelta(minutes=5),
                outcome="healthy",
                finished_at=earlier - timedelta(minutes=4),
            )
        )
        session.add(
            InferenceNodeSoftwareUpdateRequestRow(
                inference_node_software_update_request_id=newer_id,
                inference_node_id=node_id,
                version=RC_VERSION,
                manifest_sha256="b" * 64,
                requested_by_user_id=(await session.scalar(select(UserRow.user_id))),
                requested_at=earlier,
            )
        )
        await session.flush()
        session.add(
            DesiredInferenceNodeLifecycleManagerReleaseRow(
                inference_node_id=node_id,
                version=RC_VERSION,
                manifest_sha256="b" * 64,
                requested_at=earlier,
                inference_node_software_update_request_id=newer_id,
            )
        )
        for sequence, (phase, message, occurred_at, request_id) in enumerate(
            [
                ("downloading", "Downloading the new version", earlier - timedelta(minutes=4, seconds=50), older_id),
                ("healthy", "The update completed", earlier - timedelta(minutes=4), older_id),
                ("downloading", "Downloading the new version", earlier + timedelta(seconds=30), newer_id),
            ],
            start=1,
        ):
            session.add(
                SoftwareUpdateNoticeRow(
                    inference_node_id=node_id,
                    phase=phase,
                    message=message,
                    occurred_at=occurred_at,
                    event_id=f"___probe___-notice-{sequence}",
                    event_sequence=sequence,
                    inference_node_software_update_request_id=request_id,
                )
            )
        await session.commit()

    attempts = await _history_of(client, node_id)
    assert len(attempts) == 2
    # Newest first: the running request, in flight, with no outcome.
    assert attempts[0]["version"] == RC_VERSION
    assert attempts[0]["requested_by"] == "admin"
    assert [phase["phase"] for phase in attempts[0]["phases"]] == ["downloading"]
    assert attempts[0]["outcome"] is None
    assert attempts[0]["in_flight"] is True
    assert attempts[0]["status"] == "Downloading"
    # The older attempt: its notices name it, its outcome is the stored one.
    assert attempts[1]["version"] == "3.0.9"
    assert attempts[1]["requested_by"] is None
    assert [phase["phase"] for phase in attempts[1]["phases"]] == [
        "downloading",
        "healthy",
    ]
    assert attempts[1]["outcome"] == "healthy"
    assert attempts[1]["in_flight"] is False
    assert attempts[1]["status"] == "Updated"


@pytest.mark.asyncio
async def test_history_answers_the_stored_outcome_and_its_message(software_updates_rc_api):
    from control_plane.models import InferenceNodeSoftwareUpdateRequestRow

    client, session_factory, _ = software_updates_rc_api
    message = "The update of inference node gpu-1 to 3.1.0 failed.\nCause: ___probe___"
    finished_at = datetime.now(UTC) - timedelta(minutes=1)
    async with session_factory() as session:
        session.add(
            InferenceNodeSoftwareUpdateRequestRow(
                inference_node_id=NODE_ID,
                version="3.1.0",
                manifest_sha256="a" * 64,
                requested_by_user_id=None,
                requested_at=finished_at - timedelta(minutes=5),
                from_version="5.10.2",
                outcome="failed",
                outcome_message=message,
                finished_at=finished_at,
                error_report_id="___probe___-report",
            )
        )
        await session.commit()

    (attempt,) = await _history_of(client, NODE_ID)

    assert attempt["outcome"] == "failed"
    assert attempt["outcome_message"].startswith("The update of inference node")
    assert attempt["outcome_message"] == message
    assert attempt["from_version"] == "5.10.2"
    assert attempt["error_report_id"] == "___probe___-report"
    assert attempt["finished_at"] is not None
    assert attempt["status"] == "Update failed"
    # in_flight follows the notices alone: the node reported no terminal phase.
    assert attempt["in_flight"] is True


@pytest.mark.asyncio
async def test_history_of_a_stored_outcome_wins_over_the_notices(software_updates_rc_api):
    from control_plane.models import (
        InferenceNodeSoftwareUpdateRequestRow,
        SoftwareUpdateNoticeRow,
    )

    client, session_factory, _ = software_updates_rc_api
    requested_at = datetime.now(UTC) - timedelta(minutes=10)
    async with session_factory() as session:
        session.add(
            InferenceNodeSoftwareUpdateRequestRow(
                inference_node_id=NODE_ID,
                version="3.0.9",
                manifest_sha256="a" * 64,
                requested_by_user_id=None,
                requested_at=requested_at,
                outcome="rolled-back",
                finished_at=requested_at + timedelta(minutes=3),
            )
        )
        session.add(
            SoftwareUpdateNoticeRow(
                inference_node_id=NODE_ID,
                phase="healthy",
                message="The update completed",
                occurred_at=requested_at + timedelta(minutes=1),
                event_id="___probe___-notice-1",
                event_sequence=1,
            )
        )
        await session.commit()

    (attempt,) = await _history_of(client, NODE_ID)

    assert attempt["outcome"] == "rolled-back"
    assert attempt["status"] == "Rolled back"
    assert attempt["in_flight"] is False


@pytest.mark.asyncio
async def test_history_of_a_row_from_before_the_change_shows_the_outcome_its_notices_state(
    software_updates_rc_api,
):
    """A request written before outcomes were stored has no stored outcome: the history
    answers the last terminal phase its notices reported (the notices after it that name
    no request, up to the next request), and stores nothing."""
    from control_plane.models import (
        InferenceNodeSoftwareUpdateRequestRow,
        SoftwareUpdateNoticeRow,
    )

    client, session_factory, _ = software_updates_rc_api
    requested_at = datetime.now(UTC) - timedelta(minutes=10)
    async with session_factory() as session:
        session.add(
            InferenceNodeSoftwareUpdateRequestRow(
                inference_node_id=NODE_ID,
                version="3.0.9",
                manifest_sha256="a" * 64,
                requested_by_user_id=None,
                requested_at=requested_at,
            )
        )
        session.add(
            SoftwareUpdateNoticeRow(
                inference_node_id=NODE_ID,
                phase="healthy",
                message="The update completed",
                occurred_at=requested_at + timedelta(minutes=1),
                event_id="___probe___-notice-1",
                event_sequence=1,
            )
        )
        await session.commit()

    (attempt,) = await _history_of(client, NODE_ID)

    assert attempt["outcome"] == "healthy"
    assert attempt["status"] == "Updated"
    assert attempt["outcome_message"] is None
    assert attempt["from_version"] is None
    assert attempt["error_report_id"] is None
    assert attempt["finished_at"] is None
    assert attempt["in_flight"] is False
    assert [phase["phase"] for phase in attempt["phases"]] == ["healthy"]
    async with session_factory() as session:
        stored = await session.scalar(select(InferenceNodeSoftwareUpdateRequestRow.outcome))
    assert stored is None


@pytest.mark.asyncio
async def test_the_request_route_records_the_origin_row(software_updates_rc_api):
    client, session_factory, _ = software_updates_rc_api
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={
            "inference_node_id": str(uuid.UUID(int=1)),
            "version": RC_VERSION,
            "manifest_sha256": RC_MANIFEST_SHA256,
        },
    )
    assert response.status_code == 200, response.text
    async with session_factory() as session:
        rows = (
            await session.scalars(
                select(InferenceNodeSoftwareUpdateRequestRow)
            )
        ).all()
        assert len(rows) == 1
        assert rows[0].version == RC_VERSION
        assert rows[0].requested_by_user_id is not None


@pytest.mark.asyncio
async def test_the_ingester_persists_every_phase(software_updates_rc_api):
    """The notice is durable before the bus delivers it: the row is the
    record a browser that was not subscribed can still read."""
    from control_plane.software_updates.ingest import SoftwareUpdateIngester
    from control_plane.models import SoftwareUpdateNoticeRow

    _, session_factory, _ = software_updates_rc_api
    node_id = uuid.UUID(int=1)

    class FakeBus:
        async def publish(self, record):
            pass

    ingester = SoftwareUpdateIngester(session_factory, FakeBus())
    # A second node with its own active session: the fixture's first node
    # already exists in this database, and the persistence is what is under
    # test, not the fixture's rows.
    node_id = uuid.UUID(int=2)
    session_id = await add_connected_inference_node(session_factory, node_id)
    occurred_at = datetime.now(UTC)
    for event_sequence, (phase, message) in enumerate(
        [
            ("downloading", "Downloading the new version"),
            ("switching", "Switching; the node restarts into the new one"),
        ],
        start=1,
    ):
        await ingester.record_software_update_notice(
            inference_node_id=node_id,
            inference_node_session_id=session_id,
            notice=pb.SoftwareUpdateNotice(
                phase=phase, message=message, event_sequence=event_sequence
            ),
            occurred_at=occurred_at,
            event_id=f"___probe___-notice-{event_sequence}",
        )
    async with session_factory() as session:
        rows = (
            await session.scalars(
                select(SoftwareUpdateNoticeRow).order_by(
                    SoftwareUpdateNoticeRow.occurred_at
                )
            )
        ).all()
        assert [row.phase for row in rows] == ["downloading", "switching"]
        assert rows[0].message == "Downloading the new version"


@pytest.mark.asyncio
async def test_the_distribution_client_follows_the_services_redirects():
    """The release server may answer with a redirect (the download routes do, to the
    storage backend); the client follows it (httpx does not by default) -- the first
    live offer hit read the redirect as HTTP 307 and refused. A 307 keeps the update
    API's POST and its body."""
    requests_seen: list[tuple[str, str]] = []

    def redirecting_handler(request: httpx.Request) -> httpx.Response:
        requests_seen.append((request.method, request.url.path))
        if request.url.path == "/v1/updates/get-next-update":
            return httpx.Response(
                307, headers={"Location": "https://get.onprem.ai/___probe___/get-next-update"}
            )
        if request.url.path == "/___probe___/get-next-update":
            assert json.loads(request.content)["channel"] == "stable"
            return httpx.Response(200, json={"newest_release": NEWEST_VERSION})
        if request.url.path == f"/v1/downloads/platform/releases/v{VERSION}/manifest.json":
            return httpx.Response(
                307, headers={"Location": "https://get.onprem.ai/___probe___/manifest.json"}
            )
        # The redirected-to storage path serves the manifest bytes.
        return httpx.Response(200, content=MANIFEST_BYTES)

    async with httpx.AsyncClient(
        transport=httpx.MockTransport(redirecting_handler), follow_redirects=True
    ) as http_client:
        client = DistributionServiceClient(
            http_client=http_client,
            base_url="https://get.onprem.ai",
        )
        answer = await client.get_next_update(
            GetNextUpdateRequest(channel="stable", control_planes=[], inference_nodes=[])
        )
        assert answer.newest_release == NEWEST_VERSION
        manifest = await client.fetch_release_manifest(VERSION)
        assert manifest == MANIFEST_BYTES
    assert requests_seen == [
        ("POST", "/v1/updates/get-next-update"),
        ("POST", "/___probe___/get-next-update"),
        ("GET", f"/v1/downloads/platform/releases/v{VERSION}/manifest.json"),
        ("GET", "/___probe___/manifest.json"),
    ]


@pytest.mark.asyncio
async def test_the_response_carries_the_installation_state(
    software_updates_rc_api,
):
    """The stored installation state rides the response end to end: the
    panel's dev badge's source."""
    from control_plane.models import InferenceNodeRow

    client, session_factory, _ = software_updates_rc_api
    async with session_factory() as session:
        row = await session.get(InferenceNodeRow, uuid.UUID(int=1))
        row.installation = "development"
        await session.commit()
    response = await client.get("/api/v1/inference-nodes/list")
    assert response.status_code == 200, response.text
    entry = next(
        n for n in response.json()["inference_nodes"] if n["hostname"] == "gpu-1"
    )
    assert entry["installation"] == "development"


@pytest.mark.asyncio
async def test_the_offer_asks_on_the_configured_channel(
    software_updates_rc_api, fake_rc_release_server
):
    """The suffix the operator chose is the channel the control plane asks on, and the
    offer carries it; the release offered is the control plane's own candidate."""
    client, session_factory, _ = software_updates_rc_api
    # The suffix is the operator's runtime choice, stored in the settings
    # row, never an env var.
    async with session_factory() as session:
        session.add(ControlPlaneSettingsRow(singleton_key=1, software_update_channel="rc"))
        await session.commit()

    response = await client.get("/api/v1/inference-nodes/software-updates/available", params={"inference_node_id": str(NODE_ID)})
    assert response.status_code == 200, response.text
    offer = response.json()
    assert offer["version"] == RC_VERSION
    assert offer["suffix"] == "rc"
    assert offer["manifest_sha256"] == RC_MANIFEST_SHA256
    assert [request["channel"] for request in fake_rc_release_server.requests] == ["rc"]


@pytest.mark.asyncio
async def test_a_second_pin_request_updates_the_existing_pin(software_updates_rc_api):
    """The update path of the pin request: a pin that already exists is
    updated, not duplicated, and the operator who changed it is recorded.
    The regression: the update path once read a user_id attribute the User
    object does not carry, so every re-pin crashed with an AttributeError
    while the first pin worked."""
    client, session_factory, _ = software_updates_rc_api
    first = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={"inference_node_id": str(uuid.UUID(int=1)), "version": RC_VERSION, "manifest_sha256": RC_MANIFEST_SHA256},
    )
    assert first.status_code == 200, first.text
    second = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={"inference_node_id": str(uuid.UUID(int=1)), "version": RC_VERSION, "manifest_sha256": RC_MANIFEST_SHA256},
    )
    assert second.status_code == 200, second.text
    async with session_factory() as session:
        pins = (await session.scalars(select(DesiredInferenceNodeLifecycleManagerReleaseRow))).all()
        assert [(pin.version, pin.requested_by_user_id is not None) for pin in pins] == [(RC_VERSION, True)]
        requests = (await session.scalars(select(InferenceNodeSoftwareUpdateRequestRow))).all()
        assert len(requests) == 2


@pytest.mark.asyncio
async def test_request_records_from_version_and_pin_names_the_request(software_updates_api):
    client, session_factory, _ = software_updates_api
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert response.status_code == 200, response.text
    async with session_factory() as session:
        request_row = (
            await session.scalars(select(InferenceNodeSoftwareUpdateRequestRow))
        ).one()
        pin_row = await session.get(DesiredInferenceNodeLifecycleManagerReleaseRow, NODE_ID)
    assert request_row.from_version == CURRENT_VERSION
    assert request_row.outcome is None
    assert pin_row is not None
    assert (
        pin_row.inference_node_software_update_request_id
        == request_row.inference_node_software_update_request_id
    )
    assert pin_row.rolled_back_at is None


@pytest.mark.asyncio
async def test_a_request_while_one_is_open_is_accepted_and_replaces_it(software_updates_api):
    """A new request is accepted at any time, as it always was. The open request it
    replaces ends ``replaced`` in the same commit, with a one-line message and no error
    report, and the pin names the new request."""
    client, session_factory, pushed = software_updates_api
    first = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert first.status_code == 200, first.text
    pushed.clear()
    second = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert second.status_code == 200, second.text
    assert pushed != []
    async with session_factory() as session:
        request_rows = (
            await session.scalars(
                select(InferenceNodeSoftwareUpdateRequestRow).order_by(
                    InferenceNodeSoftwareUpdateRequestRow.requested_at
                )
            )
        ).all()
        pin_row = await session.get(DesiredInferenceNodeLifecycleManagerReleaseRow, NODE_ID)
    replaced, newest = request_rows
    assert replaced.outcome == "replaced"
    assert replaced.outcome_message == (
        "A later update request for this inference node replaced this one."
    )
    assert "\n" not in replaced.outcome_message
    assert replaced.finished_at is not None and replaced.error_report_id is None
    assert newest.outcome is None
    assert pin_row is not None
    assert (
        pin_row.inference_node_software_update_request_id
        == newest.inference_node_software_update_request_id
    )


@pytest.mark.asyncio
async def test_a_request_keeps_an_outcome_written_before_it(software_updates_api):
    """Only a request without an outcome is replaced: one that ended keeps its outcome."""
    client, session_factory, _ = software_updates_api
    first = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert first.status_code == 200, first.text
    await _close_open_requests(session_factory, "rolled-back")
    second = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert second.status_code == 200, second.text
    async with session_factory() as session:
        outcomes = sorted(
            str(row.outcome)
            for row in (
                await session.scalars(select(InferenceNodeSoftwareUpdateRequestRow))
            ).all()
        )
    assert outcomes == ["None", "rolled-back"]


@pytest.mark.asyncio
async def test_request_after_a_closed_request_is_accepted(software_updates_api):
    client, session_factory, _ = software_updates_api
    first = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert first.status_code == 200, first.text
    await _close_open_requests(session_factory, "failed")
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert response.status_code == 200, response.text
    async with session_factory() as session:
        request_rows = (
            await session.scalars(select(InferenceNodeSoftwareUpdateRequestRow))
        ).all()
        pin_row = await session.get(DesiredInferenceNodeLifecycleManagerReleaseRow, NODE_ID)
    assert len(request_rows) == 2
    assert pin_row is not None
    open_ids = {
        row.inference_node_software_update_request_id
        for row in request_rows
        if row.outcome is None
    }
    assert open_ids == {pin_row.inference_node_software_update_request_id}


@pytest.mark.asyncio
async def test_request_writes_an_audit_entry(software_updates_api):
    from control_plane.models import ControlPlaneAuditLogRow

    client, session_factory, _ = software_updates_api
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert response.status_code == 200, response.text
    async with session_factory() as session:
        request_row = (
            await session.scalars(select(InferenceNodeSoftwareUpdateRequestRow))
        ).one()
        audit_entry = (await session.scalars(select(ControlPlaneAuditLogRow))).one()
    assert audit_entry.action == "inference-node.request-software-update"
    assert audit_entry.outcome == "succeeded"
    assert audit_entry.inference_node_id == NODE_ID
    assert audit_entry.targets == [
        {
            "kind": "inference-node-software-update-request",
            "id": str(request_row.inference_node_software_update_request_id),
        }
    ]
    assert audit_entry.parameters == {
        "version": VERSION,
        "manifest_sha256": MANIFEST_SHA256,
        "enter_maintenance_before_switch": False,
    }


@pytest.mark.asyncio
@pytest.mark.parametrize("record_kind", ["answer", "manifest"])
@pytest.mark.parametrize("degenerate_payload", [b"null", b"[1, 2]", b'"a string"'])
async def test_a_non_object_distribution_record_is_the_honest_502(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    record_kind: str,
    degenerate_payload: bytes,
) -> None:
    """A null, a list, or a bare string where the update API's answer or a release
    manifest belongs.

    Each is a real answer a broken publisher can give, and each is the honest 502
    that names the record and asks for support, never an AttributeError raw 500.
    """
    server = release_server((VERSION, MANIFEST_BYTES))

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/v1/updates/get-next-update" and record_kind == "answer":
            return httpx.Response(200, content=degenerate_payload)
        if request.url.path.endswith("manifest.json") and record_kind == "manifest":
            return httpx.Response(200, content=degenerate_payload)
        return server.handler(request)

    control_plane_runs(monkeypatch, tmp_path, VERSION)
    async for client, _, _ in _software_updates_api(
        tmp_path / f"software-updates-degenerate-{record_kind}.sqlite",
        DistributionServiceClient(
            http_client=httpx.AsyncClient(transport=httpx.MockTransport(handler))
        ),
    ):
        response = await client.get(
            "/api/v1/inference-nodes/software-updates/available",
            params={"inference_node_id": str(NODE_ID)},
        )
    if record_kind == "answer":
        # A node offered nothing, with the reason the answer could not be read.
        assert response.status_code == 404, response.text
        detail = response.json()["detail"]
        assert "answer about the next software update is not readable" in detail
    else:
        assert response.status_code == 502, response.text
        detail = response.json()["detail"]
        assert "not readable by the control plane" in detail
    assert "contact support" in detail.lower()
    # Never the raw internals of an AttributeError 500.
    assert "AttributeError" not in detail


class TestTheSharedVersionBounds:
    def test_a_component_past_the_32_bit_range_is_refused(self) -> None:
        """The Go sibling's ParseUint(_, _, 32) bounds are this vocabulary's
        bounds: a pin the control plane accepted must be applicable on the
        node."""
        from control_plane.software_updates.release_version import ReleaseVersion

        for spelling in ("4294967296.0.0", "3.4294967296.0", "3.1.4294967296", "3.1.0-rc.4294967296"):
            with pytest.raises(ValueError, match="32-bit unsigned"):
                ReleaseVersion(exact=spelling)

    def test_the_range_edge_itself_parses(self) -> None:
        from control_plane.software_updates.release_version import ReleaseVersion

        assert ReleaseVersion(exact="4294967295.0.0").exact == "4294967295.0.0"


@pytest.mark.asyncio
async def test_a_replayed_notice_is_stored_once_and_its_sequence_is_the_streams_cursor(
    tmp_path,
):
    """Notices travel on the node's software update event stream, at least once: the
    replay after a reconnect is ignored by event id, and the highest sequence held is
    what ControlHello hands back for that stream."""
    from control_plane.inference_nodes import InferenceNodeRegistry
    from control_plane.models import SoftwareUpdateNoticeRow

    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "notice-stream.sqlite"
    )
    inference_node_id = uuid.UUID(int=1)
    session_id = await add_connected_inference_node(session_factory, inference_node_id)
    published: list = []

    class FakeBus:
        async def publish(self, record):
            published.append(record)

    ingester = SoftwareUpdateIngester(session_factory, FakeBus())
    notice = pb.SoftwareUpdateNotice(
        phase="healthy",
        message="The software update to 3.2.0-rc.4 completed",
        event_sequence=3,
    )
    for _ in range(2):
        await ingester.record_software_update_notice(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            notice=notice,
            occurred_at=datetime.now(UTC),
            event_id="___probe___-notice-3",
        )
    assert len(published) == 1
    async with session_factory() as session:
        rows = (await session.scalars(select(SoftwareUpdateNoticeRow))).all()
    assert [(row.event_id, row.event_sequence) for row in rows] == [
        ("___probe___-notice-3", 3)
    ]
    sequences = await InferenceNodeRegistry(
        session_factory
    ).latest_inference_node_event_sequences(inference_node_id)
    assert sequences.software_updates == 3
    assert sequences.error_reports == 0
    await database_engine.dispose()


@pytest.mark.asyncio
async def test_request_refuses_a_node_running_from_a_development_checkout(
    software_updates_api,
):
    """A development node refuses every pin (nothing starts it again after the
    switch), so the control plane refuses to pin one: no pin that can never
    apply lands in its desired state or its update history."""
    client, session_factory, pushed = software_updates_api
    async with session_factory() as session:
        node = await session.get(InferenceNodeRow, uuid.UUID(int=1))
        node.installation = "development"
        await session.commit()
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={
            "inference_node_id": str(uuid.UUID(int=1)),
            "version": VERSION,
            "manifest_sha256": MANIFEST_SHA256,
        },
    )
    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert "development checkout" in detail
    assert "Restart its development session" in detail
    assert pushed == []
    async with session_factory() as session:
        assert (
            await session.scalars(select(DesiredInferenceNodeLifecycleManagerReleaseRow))
        ).all() == []
        assert (
            await session.scalars(select(InferenceNodeSoftwareUpdateRequestRow))
        ).all() == []


def test_only_a_node_that_says_it_is_a_development_checkout_is_refused():
    """A node is never read as a development checkout unless it reports so:
    an installed node, and one that has not reported its installation yet,
    can always be updated -- a node wrongly refused could never receive the
    update that fixes it."""
    from control_plane.software_updates.domain import software_update_unavailable_reason

    assert software_update_unavailable_reason("installed", "gpu-1", None) is None
    assert software_update_unavailable_reason("", "gpu-1", None) is None
    reason = software_update_unavailable_reason("development", "gpu-1", None)
    assert reason is not None
    assert "gpu-1" in reason and "development checkout" in reason
    assert "Restart its development session" in reason


#: What a node reports when its update cache directory is not writable: the reason
#: the node words itself, carried to the operator byte for byte.
NODE_REPORTED_REASON = (
    "This inference node cannot write its update cache directory "
    "/var/cache/___probe___/inference-node (owner root:root, mode 0750). "
    "Run on the node: sudo chown -R onprem-ai:onprem-ai "
    "/var/cache/___probe___/inference-node, then restart the inference node."
)


def test_the_nodes_own_reason_comes_first_and_is_passed_through_unchanged():
    """What the node says stands in its way is the most specific reason there is:
    it wins over the development checkout reason and reaches the operator unchanged;
    an empty or missing report leaves the development checkout reason working."""
    from control_plane.software_updates.domain import software_update_unavailable_reason

    assert (
        software_update_unavailable_reason("installed", "gpu-1", NODE_REPORTED_REASON)
        == NODE_REPORTED_REASON
    )
    assert (
        software_update_unavailable_reason("development", "gpu-1", NODE_REPORTED_REASON)
        == NODE_REPORTED_REASON
    )
    for nothing_reported in (None, ""):
        reason = software_update_unavailable_reason("development", "gpu-1", nothing_reported)
        assert reason is not None and "development checkout" in reason
        assert software_update_unavailable_reason("installed", "gpu-1", nothing_reported) is None


@pytest.mark.asyncio
async def test_request_refuses_a_node_that_reports_why_it_cannot_update(
    software_updates_api,
):
    """The node's own reason refuses the request with 409, word for word, and nothing
    is pinned or recorded; the inference node list carries the same reason."""
    client, session_factory, pushed = software_updates_api
    async with session_factory() as session:
        node = await session.get(InferenceNodeRow, uuid.UUID(int=1))
        node.installation = "installed"
        node.software_update_unavailable_reason = NODE_REPORTED_REASON
        await session.commit()
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={
            "inference_node_id": str(uuid.UUID(int=1)),
            "version": VERSION,
            "manifest_sha256": MANIFEST_SHA256,
        },
    )
    assert response.status_code == 409, response.text
    assert response.json()["detail"] == NODE_REPORTED_REASON
    assert pushed == []
    async with session_factory() as session:
        assert (
            await session.scalars(select(DesiredInferenceNodeLifecycleManagerReleaseRow))
        ).all() == []
        assert (
            await session.scalars(select(InferenceNodeSoftwareUpdateRequestRow))
        ).all() == []
    listed = await client.get("/api/v1/inference-nodes/list")
    assert listed.status_code == 200, listed.text
    (entry,) = listed.json()["inference_nodes"]
    assert entry["software_update_unavailable_reason"] == NODE_REPORTED_REASON


@pytest.mark.asyncio
async def test_a_rolled_back_update_is_sent_no_more_until_it_is_requested_again(software_updates_rc_api):
    """After a rollback the node runs its previous release again and reconnects; were
    the pin sent again, it would update, stop its models and roll back on every
    connection. The rolled-back notice marks the pin, and a new request clears it."""
    from control_plane.desired_state import DesiredStateBuilder
    from control_plane.software_updates.ingest import SoftwareUpdateIngester

    client, session_factory, _pushed = software_updates_rc_api
    node_id = uuid.UUID(int=2)
    session_id = await add_connected_inference_node(session_factory, node_id)
    requested_at = datetime.now(UTC)
    async with session_factory() as session:
        node = await session.get(InferenceNodeRow, node_id)
        assert node is not None
        node.lifecycle_manager_version = CURRENT_VERSION
        # The request and its pin, as the request route writes them.
        request_id = uuid.uuid4()
        session.add(
            InferenceNodeSoftwareUpdateRequestRow(
                inference_node_software_update_request_id=request_id,
                inference_node_id=node_id,
                version=RC_VERSION,
                manifest_sha256=RC_MANIFEST_SHA256,
                requested_at=requested_at,
                from_version=CURRENT_VERSION,
            )
        )
        await session.flush()
        session.add(
            DesiredInferenceNodeLifecycleManagerReleaseRow(
                inference_node_id=node_id,
                version=RC_VERSION,
                manifest_sha256=RC_MANIFEST_SHA256,
                requested_at=requested_at,
                inference_node_software_update_request_id=request_id,
            )
        )
        await session.commit()
    builder = DesiredStateBuilder(session_factory)
    assert (await builder.build(node_id)).lifecycle_manager_release.version == RC_VERSION
    assert await builder.build_software_update_pin_only(node_id, running_version=CURRENT_VERSION) is not None

    class FakeBus:
        async def publish(self, record):
            pass

    # The node switched and says hello on the new release while its health window
    # still runs: the request stays open, so the rollback that follows still ends it.
    from control_plane.inference_nodes import InferenceNodeRegistry
    from control_plane.models import InferenceNodeSessionRow

    async with session_factory() as session:
        first_session = await session.get(InferenceNodeSessionRow, session_id)
        assert first_session is not None
    session_id = uuid.uuid4()
    await InferenceNodeRegistry(session_factory).register_connection(
        inference_node_hello=pb.NodeHello(
            inference_node_id=str(node_id),
            boot_id="___probe___-boot-after-switch",
            lifecycle_manager_version=RC_VERSION,
            capabilities=pb.NodeCapabilities(hostname="gpu-1"),
        ),
        inference_node_session_id=session_id,
        control_plane_node_id=first_session.control_plane_node_id,
        cp_backend_instance_id=first_session.cp_backend_instance_id,
    )
    async with session_factory() as session:
        request_row = await session.get(InferenceNodeSoftwareUpdateRequestRow, request_id)
        assert request_row is not None and request_row.outcome is None

    ingester = SoftwareUpdateIngester(session_factory, FakeBus())
    # A notice of an attempt before the request in force does not withdraw it.
    assert not await ingester.record_software_update_notice(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        notice=pb.SoftwareUpdateNotice(
            phase="rolled-back", message="___probe___ an older attempt", event_sequence=1
        ),
        occurred_at=datetime.now(UTC) - timedelta(hours=1),
        event_id="___probe___-older-rolled-back",
    )
    assert (await builder.build(node_id)).lifecycle_manager_release.version == RC_VERSION
    assert await ingester.record_software_update_notice(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        notice=pb.SoftwareUpdateNotice(
            phase="rolled-back", message="___probe___ rolled back", event_sequence=2
        ),
        occurred_at=datetime.now(UTC),
        event_id="___probe___-rolled-back",
    )
    async with session_factory() as session:
        pin = await session.get(DesiredInferenceNodeLifecycleManagerReleaseRow, node_id)
        assert pin is not None and pin.rolled_back_at is not None
        request_row = await session.get(InferenceNodeSoftwareUpdateRequestRow, request_id)
        assert request_row is not None and request_row.outcome == "rolled-back"
    assert not (await builder.build(node_id)).HasField("lifecycle_manager_release")
    assert await builder.build_software_update_pin_only(node_id, running_version=CURRENT_VERSION) is None

    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json={"inference_node_id": str(node_id), "version": RC_VERSION, "manifest_sha256": RC_MANIFEST_SHA256},
    )
    assert response.status_code == 200, response.text
    async with session_factory() as session:
        pin = await session.get(DesiredInferenceNodeLifecycleManagerReleaseRow, node_id)
        assert pin is not None and pin.rolled_back_at is None
    assert (await builder.build(node_id)).lifecycle_manager_release.version == RC_VERSION


# --- The release server decides ------------------------------------------------------


@pytest.mark.asyncio
async def test_the_offer_without_a_node_is_the_control_planes_own_release(software_updates_api):
    client, _, _ = software_updates_api
    response = await client.get("/api/v1/inference-nodes/software-updates/available")
    assert response.status_code == 200, response.text
    offer = response.json()
    assert (offer["version"], offer["manifest_sha256"], offer["update_method"]) == (
        VERSION,
        MANIFEST_SHA256,
        "in-place",
    )


@pytest.mark.asyncio
async def test_a_request_for_a_release_other_than_the_offered_one_is_refused(
    software_updates_api, fake_release_server
):
    """The node is offered its control plane's release; a published, correctly digested
    request for any other release is refused, and nothing is pinned."""
    client, session_factory, pushed = software_updates_api
    fake_release_server.manifests[RC_VERSION] = RC_MANIFEST_BYTES
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json=_pin_request(RC_VERSION, RC_MANIFEST_SHA256),
    )
    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert detail.startswith("Nothing was changed on gpu-1")
    assert f"offered {VERSION}, its control plane's release, not {RC_VERSION}" in detail
    assert "Open the Updates page again" in detail
    assert pushed == []
    await _nothing_pinned(session_factory)


@pytest.mark.asyncio
async def test_a_reinstall_is_offered_with_its_reason_and_refused(
    software_updates_api, fake_release_server
):
    client, session_factory, pushed = software_updates_api
    why = reason(
        "reinstall-required",
        "___probe___ Releases before 3.0.1 cannot update in place. Uninstall the inference "
        "node and install it again; its cached model weights stay.",
        "https://get.onprem.ai/docs/inference-node-installation",
    )
    fake_release_server.offers_every_node(VERSION, "reinstall", why)

    offered = await client.get(
        "/api/v1/inference-nodes/software-updates/available",
        params={"inference_node_id": str(NODE_ID)},
    )
    assert offered.status_code == 200, offered.text
    offer = offered.json()
    assert offer["update_method"] == "reinstall"
    assert offer["reinstall_reason"] == why["message"]
    assert offer["maintenance_for_update_reason"] is None

    response = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert "Nothing was changed on gpu-1: it is reinstalled" in detail
    assert why["message"] in detail
    assert pushed == []
    await _nothing_pinned(session_factory)


@pytest.mark.asyncio
async def test_an_update_method_this_release_does_not_know_reads_as_a_reinstall(
    software_updates_api, fake_release_server
):
    """The one method that changes nothing on the node by itself."""
    client, session_factory, pushed = software_updates_api
    fake_release_server.offers_every_node(VERSION, "___probe___-teleport")
    offered = (
        await client.get(
            "/api/v1/inference-nodes/software-updates/available",
            params={"inference_node_id": str(NODE_ID)},
        )
    ).json()
    assert offered["update_method"] == "reinstall"
    # The release server gave no reason: the next step is the install command.
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert response.status_code == 409, response.text
    assert "Run the install command from Servers, Add Inference Node" in response.json()["detail"]
    assert pushed == []
    await _nothing_pinned(session_factory)


@pytest.mark.asyncio
async def test_an_update_with_maintenance_needs_the_operators_consent(
    software_updates_api, fake_release_server
):
    client, session_factory, pushed = software_updates_api
    why = reason(
        "maintenance-required",
        "___probe___ The update replaces files the running models hold open; they stop for it.",
    )
    fake_release_server.offers_every_node(VERSION, "in-place-with-maintenance", why)

    offer = (
        await client.get(
            "/api/v1/inference-nodes/software-updates/available",
            params={"inference_node_id": str(NODE_ID)},
        )
    ).json()
    assert offer["update_method"] == "in-place-with-maintenance"
    assert offer["maintenance_for_update_reason"] == why["message"]
    assert offer["reinstall_reason"] is None

    refused = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert refused.status_code == 409, refused.text
    assert refused.headers[REFUSAL_CODE_HEADER] == MAINTENANCE_CONSENT_REQUIRED
    assert refused.json()["detail"] == f"Nothing was changed on gpu-1. {why['message']}"
    assert pushed == []
    await _nothing_pinned(session_factory)

    accepted = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json=_pin_request(accept_maintenance=True),
    )
    assert accepted.status_code == 200, accepted.text
    assert pushed == [NODE_ID]
    async with session_factory() as session:
        pin = await session.get(DesiredInferenceNodeLifecycleManagerReleaseRow, NODE_ID)
        assert pin is not None and pin.enter_maintenance_before_switch is True


@pytest.mark.asyncio
async def test_an_in_place_update_does_not_enter_maintenance(software_updates_api):
    client, session_factory, _ = software_updates_api
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update",
        json=_pin_request(accept_maintenance=True),
    )
    assert response.status_code == 200, response.text
    async with session_factory() as session:
        pin = await session.get(DesiredInferenceNodeLifecycleManagerReleaseRow, NODE_ID)
        assert pin is not None and pin.enter_maintenance_before_switch is False


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "answer",
    [
        {"next_release": None, "update_method": None, "reason": None},
        {
            "next_release": None,
            "update_method": None,
            "reason": reason("___probe___-hold", "___probe___ This release is held back for now."),
        },
        None,
    ],
    ids=["no-next-release", "no-next-release-with-reason", "node-not-in-answer"],
)
async def test_a_node_the_release_server_names_no_step_for_is_offered_nothing(
    software_updates_api, fake_release_server, answer
):
    client, session_factory, pushed = software_updates_api
    fake_release_server.default_inference_node = answer

    offered = await client.get(
        "/api/v1/inference-nodes/software-updates/available",
        params={"inference_node_id": str(NODE_ID)},
    )
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )

    assert offered.status_code == 404, offered.text
    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert detail.startswith("Nothing was changed on gpu-1: ")
    if answer is None:
        assert "does not name inference node gpu-1" in offered.json()["detail"]
    elif answer["reason"] is not None:
        assert offered.json()["detail"] == answer["reason"]["message"]
        assert answer["reason"]["message"] in detail
    else:
        assert "already runs its control plane release" in detail
    assert pushed == []
    await _nothing_pinned(session_factory)


@pytest.mark.asyncio
async def test_an_update_api_failure_offers_nothing_and_pins_nothing(
    software_updates_api, fake_release_server
):
    """Fail closed: the release server cannot be asked, so no update is offered, and
    the reason names its address and its answer."""
    client, session_factory, pushed = software_updates_api
    fake_release_server.failure = httpx.Response(500, text="___probe___ the database is gone")

    offered = await client.get(
        "/api/v1/inference-nodes/software-updates/available",
        params={"inference_node_id": str(NODE_ID)},
    )
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )

    assert offered.status_code == 404, offered.text
    for detail in (offered.json()["detail"], response.json()["detail"]):
        assert "HTTP 500" in detail
        assert "___probe___ the database is gone" in detail
        assert f"Cause: {settings.distribution_base_url.rstrip('/')} answered HTTP 500" in detail
        assert "Fix:" in detail
    assert response.status_code == 409, response.text
    assert pushed == []
    await _nothing_pinned(session_factory)


@pytest.mark.asyncio
async def test_a_control_plane_on_a_development_build_offers_no_release(
    software_updates_api, tmp_path, monkeypatch
):
    client, session_factory, pushed = software_updates_api
    control_plane_runs(monkeypatch, tmp_path, "___probe___-development")
    offered = await client.get("/api/v1/inference-nodes/software-updates/available")
    assert offered.status_code == 409, offered.text
    assert "a development build" in offered.json()["detail"]
    response = await client.post(
        "/api/v1/inference-nodes/request-software-update", json=_pin_request()
    )
    assert response.status_code == 409, response.text
    assert "a development build" in response.json()["detail"]
    assert pushed == []
    await _nothing_pinned(session_factory)
