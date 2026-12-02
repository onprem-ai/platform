"""The adoption operator surface: a confirmed proposal is delivered and then
recorded, a decline is recorded and sends nothing, and neither is a free
action -- only an unresolved single-candidate proposal answers them."""

import uuid
from datetime import UTC, datetime
from pathlib import Path
from typing import AsyncIterator

import pytest
from sqlalchemy import select
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.hardware_fingerprint import MATCH_STATUS_SINGLE_CANDIDATE
from control_plane.models import (
    ControlPlaneAuditLogRow,
    InferenceNodeHardwareIdentityRow,
    InferenceNodeRow,
)

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role


class RecordingSender:
    """The management service's send seam on ``app.state``."""

    def __init__(self, accepts: bool = True) -> None:
        self.accepts = accepts
        self.sent: list[tuple[uuid.UUID, pb.AdoptIdentity]] = []

    def send_adopt_identity(
        self, inference_node_id: uuid.UUID, adopt_identity: pb.AdoptIdentity
    ) -> bool:
        if not self.accepts:
            return False
        self.sent.append((inference_node_id, adopt_identity))
        return True


async def _node_and_proposal(
    sessions,
    *,
    resolution: str | None = None,
    match_status: str = MATCH_STATUS_SINGLE_CANDIDATE,
    previous_administrative_state: str = "active",
) -> tuple[uuid.UUID, uuid.UUID]:
    """A registration row with its stored first answer, and its candidate."""
    reinstalled_id = uuid.uuid4()
    previous_id = uuid.uuid4()
    async with sessions() as database_session:
        database_session.add(
            InferenceNodeRow(
                inference_node_id=reinstalled_id,
                hostname="gpu-new",
                latest_boot_id="boot-1",
                lifecycle_manager_version="1.0.0",
                execution_class="EXECUTION_CLASS_CONTAINER",
                container_runtime="docker",
                container_runtime_version="27",
                administrative_state="active",
                administrative_state_changed_at=datetime.now(UTC),
                first_seen_at=datetime.now(UTC),
                observed_state_revision=0,
                applied_desired_state_revision=0,
            )
        )
        database_session.add(
            InferenceNodeRow(
                inference_node_id=previous_id,
                hostname="gpu-old",
                latest_boot_id="boot-0",
                lifecycle_manager_version="1.0.0",
                execution_class="EXECUTION_CLASS_CONTAINER",
                container_runtime="docker",
                container_runtime_version="27",
                administrative_state=previous_administrative_state,
                administrative_state_changed_at=datetime.now(UTC),
                first_seen_at=datetime.now(UTC) - __import__("datetime").timedelta(days=2),
                observed_state_revision=0,
                applied_desired_state_revision=0,
            )
        )
        await database_session.flush()
        database_session.add(
            InferenceNodeHardwareIdentityRow(
                inference_node_id=reinstalled_id,
                signals={
                    "tpm_ek_public_key": None,
                    "product_uuid": None,
                    "system_serial": "S1234567890",
                    "board_serial": None,
                    "chassis_serial": None,
                    "machine_id": None,
                    "gpu_uuids": [],
                    "disk_serials": [],
                    "mac_addresses": [],
                },
                system_serial="s1234567890",
                answered_at=datetime.now(UTC),
                match_status=match_status,
                matched_tier="system-serial",
                candidate_inference_node_ids=[str(previous_id)],
                matched_at=datetime.now(UTC),
                resolution=resolution,
                resolved_at=None,
            )
        )
        await database_session.commit()
    return reinstalled_id, previous_id


@pytest.fixture
async def harness(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[tuple[AsyncClient, object, object]]:
    """The full app over a per-test database, with the send seam replaceable."""
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "identity-adoption.sqlite")

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    administrator = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = lambda: administrator
    fastapi_app.dependency_overrides[get_session] = override_get_session
    fastapi_app.state.inference_management_service = None

    async with AsyncClient(
        transport=ASGITransport(app=fastapi_app), base_url="http://test"
    ) as http_client:
        yield http_client, sessions, fastapi_app

    fastapi_app.dependency_overrides.clear()
    del fastapi_app.state.inference_management_service
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_confirmed_proposal_is_delivered_then_recorded(harness) -> None:
    http_client, sessions, fastapi_app = harness
    reinstalled_id, previous_id = await _node_and_proposal(sessions)
    sender = RecordingSender()
    fastapi_app.state.inference_management_service = sender

    response = await http_client.post(
        "/api/v1/inference-nodes/hardware-fingerprint/confirm-adoption",
        json={"inference_node_id": str(reinstalled_id)},
    )

    assert response.status_code == 200, response.text
    assert response.json()["resolution"] == "confirmed"
    (sent_to, adopt_identity) = sender.sent[0]
    assert sent_to == reinstalled_id
    assert adopt_identity.inference_node_id == str(previous_id)
    async with sessions() as database_session:
        row = await database_session.get(
            InferenceNodeHardwareIdentityRow, reinstalled_id
        )
    assert row.resolution == "confirmed"
    assert row.resolved_by_username == "admin"


@pytest.mark.asyncio
async def test_a_confirmation_that_cannot_be_delivered_leaves_the_proposal_retryable(
    harness,
) -> None:
    http_client, sessions, fastapi_app = harness
    reinstalled_id, _previous_id = await _node_and_proposal(sessions)
    fastapi_app.state.inference_management_service = RecordingSender(accepts=False)

    response = await http_client.post(
        "/api/v1/inference-nodes/hardware-fingerprint/confirm-adoption",
        json={"inference_node_id": str(reinstalled_id)},
    )

    assert response.status_code == 409, response.text
    assert "was not sent" in response.json()["detail"]
    async with sessions() as database_session:
        row = await database_session.get(
            InferenceNodeHardwareIdentityRow, reinstalled_id
        )
    assert row.resolution is None, "an undeliverable confirmation is never recorded"


@pytest.mark.asyncio
async def test_a_decline_is_recorded_and_sends_nothing(harness) -> None:
    http_client, sessions, fastapi_app = harness
    reinstalled_id, _previous_id = await _node_and_proposal(sessions)
    sender = RecordingSender()
    fastapi_app.state.inference_management_service = sender

    response = await http_client.post(
        "/api/v1/inference-nodes/hardware-fingerprint/decline-adoption",
        json={"inference_node_id": str(reinstalled_id)},
    )

    assert response.status_code == 200, response.text
    assert response.json()["resolution"] == "declined"
    assert sender.sent == []
    async with sessions() as database_session:
        row = await database_session.get(
            InferenceNodeHardwareIdentityRow, reinstalled_id
        )
    assert row.resolution == "declined"
    assert row.resolved_by_username == "admin"


@pytest.mark.asyncio
async def test_resolved_or_missing_proposals_answer_neither_action(harness) -> None:
    http_client, sessions, fastapi_app = harness
    fastapi_app.state.inference_management_service = RecordingSender()

    # No proposal row at all.
    unknown_id = uuid.uuid4()
    for path in ("confirm-adoption", "decline-adoption"):
        response = await http_client.post(
            f"/api/v1/inference-nodes/hardware-fingerprint/{path}",
            json={"inference_node_id": str(unknown_id)},
        )
        assert response.status_code == 409, response.text

    # An already-resolved proposal.
    resolved_id, _previous_id = await _node_and_proposal(sessions, resolution="declined")
    for path in ("confirm-adoption", "decline-adoption"):
        response = await http_client.post(
            f"/api/v1/inference-nodes/hardware-fingerprint/{path}",
            json={"inference_node_id": str(resolved_id)},
        )
        assert response.status_code == 409, response.text


@pytest.mark.asyncio
async def test_the_node_list_carries_the_proposal_with_its_candidate(harness) -> None:
    http_client, sessions, _fastapi_app = harness
    reinstalled_id, previous_id = await _node_and_proposal(sessions)

    response = await http_client.get("/api/v1/inference-nodes/list")

    assert response.status_code == 200, response.text
    nodes = {
        node["inference_node_id"]: node for node in response.json()["inference_nodes"]
    }
    proposal = nodes[str(reinstalled_id)]["hardware_fingerprint_proposal"]
    assert proposal["match_status"] == "single_candidate"
    assert proposal["matched_tier"] == "system-serial"
    (candidate,) = proposal["candidates"]
    assert candidate["inference_node_id"] == str(previous_id)
    assert candidate["display_name"] == "gpu-old"
    # The node without signals answers None, never an invented proposal.
    assert nodes[str(previous_id)]["hardware_fingerprint_proposal"] is None


@pytest.mark.asyncio
async def test_adopting_a_removed_record_sets_it_back_to_active(harness) -> None:
    """A machine removed and then fully uninstalled comes back as a new registration;
    the hardware fingerprint recognizes it, and adopting the removed record restores it,
    through the one administrative-state transition, audited."""
    http_client, sessions, fastapi_app = harness
    reinstalled_id, previous_id = await _node_and_proposal(
        sessions, previous_administrative_state="removed"
    )
    fastapi_app.state.inference_management_service = RecordingSender()

    response = await http_client.post(
        "/api/v1/inference-nodes/hardware-fingerprint/confirm-adoption",
        json={"inference_node_id": str(reinstalled_id)},
    )

    assert response.status_code == 200, response.text
    async with sessions() as database_session:
        previous = await database_session.get(InferenceNodeRow, previous_id)
        audit = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-node.set-administrative-state"
                )
            )
        ).all()
    assert previous is not None and previous.administrative_state == "active"
    assert [record.inference_node_id for record in audit] == [previous_id]
    assert audit[0].parameters is not None
    assert audit[0].parameters["previous_administrative_state"] == "removed"
