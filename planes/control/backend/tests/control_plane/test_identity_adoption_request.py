"""The re-adopt send path: an adoption message is only ever the delivery of an
operator-confirmed proposal, and a stream held elsewhere is said so plainly."""

import uuid
from datetime import UTC, datetime

import pytest

from control_plane.hardware_fingerprint import (
    MATCH_STATUS_SINGLE_CANDIDATE,
    IdentityAdoptionProposalNotFound,
    InferenceNodeStreamNotHeldHere,
    request_identity_adoption,
)
from control_plane.models import InferenceNodeHardwareIdentityRow

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import inference_node_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


class RecordingSender:
    """The management service's send seam, recording what it was asked to send."""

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


async def _add_node(sessions, inference_node_id: uuid.UUID) -> None:
    from control_plane.models import InferenceNodeRow

    async with sessions() as session:
        if await session.get(InferenceNodeRow, inference_node_id) is None:
            session.add(inference_node_row(inference_node_id))
            await session.commit()


async def _proposal_row(
    sessions,
    inference_node_id: uuid.UUID,
    candidate_inference_node_id: uuid.UUID,
    *,
    resolution: str | None = None,
    match_status: str = MATCH_STATUS_SINGLE_CANDIDATE,
) -> None:
    await _add_node(sessions, inference_node_id)
    async with sessions() as session:
        session.add(
            InferenceNodeHardwareIdentityRow(
                inference_node_id=inference_node_id,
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
                tpm_ek_public_key=None,
                product_uuid=None,
                system_serial="s1234567890",
                board_serial=None,
                chassis_serial=None,
                machine_id=None,
                answered_at=datetime(2026, 9, 20, 12, tzinfo=UTC),
                match_status=match_status,
                matched_tier="system-serial",
                candidate_inference_node_ids=[str(candidate_inference_node_id)],
                matched_at=datetime(2026, 9, 20, 12, tzinfo=UTC),
                resolution=resolution,
                resolved_at=None,
            )
        )
        await session.commit()


@pytest.mark.asyncio
async def test_a_confirmed_proposal_is_delivered_to_the_nodes_stream(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "delivered.sqlite")
    reinstalled_id = uuid.uuid4()
    previous_id = uuid.uuid4()
    await _proposal_row(sessions, reinstalled_id, previous_id)
    sender = RecordingSender()

    async with sessions() as session:
        await request_identity_adoption(session, sender, reinstalled_id, previous_id)

    (sent_to, adopt_identity) = sender.sent[0]
    assert sent_to == reinstalled_id
    assert adopt_identity.inference_node_id == str(previous_id)
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_stream_held_by_another_instance_is_said_so_plainly(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "elsewhere.sqlite")
    reinstalled_id = uuid.uuid4()
    previous_id = uuid.uuid4()
    await _proposal_row(sessions, reinstalled_id, previous_id)
    sender = RecordingSender(accepts=False)

    async with sessions() as session:
        with pytest.raises(InferenceNodeStreamNotHeldHere, match="another control-plane"):
            await request_identity_adoption(session, sender, reinstalled_id, previous_id)
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_adoption_without_a_matching_unresolved_proposal_is_refused(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "no-proposal.sqlite")
    reinstalled_id = uuid.uuid4()
    previous_id = uuid.uuid4()
    sender = RecordingSender()

    # No row at all.
    async with sessions() as session:
        with pytest.raises(IdentityAdoptionProposalNotFound):
            await request_identity_adoption(session, sender, reinstalled_id, previous_id)

    # A proposal naming a different previous registration.
    other_previous_id = uuid.uuid4()
    await _proposal_row(sessions, reinstalled_id, other_previous_id)
    async with sessions() as session:
        with pytest.raises(IdentityAdoptionProposalNotFound):
            await request_identity_adoption(session, sender, reinstalled_id, previous_id)

    # An already-resolved proposal.
    resolved_id = uuid.uuid4()
    await _proposal_row(sessions, resolved_id, previous_id, resolution="confirmed")
    async with sessions() as session:
        with pytest.raises(IdentityAdoptionProposalNotFound):
            await request_identity_adoption(session, sender, resolved_id, previous_id)

    assert sender.sent == [], "nothing was sent for any refused adoption"
    await engine.dispose()
