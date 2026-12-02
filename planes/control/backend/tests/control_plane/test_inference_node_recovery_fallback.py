"""An inference node connected through a recovery-list address, from its snapshot to the list.

The node reports in its snapshot whether its connection runs through an address it used
before (the recovery list) and why: the announced addresses it could not reach and since
when. The control plane stores nothing new: the facts ride the node's management connection
report (``management_connection.recovery_fallback``), and the list answers the operator's
sentence with the next step in ``control_plane_address_fallback`` -- null while the node runs
through an announced address and while it is not connected. No internal component name
reaches the sentence.
"""

import uuid
from datetime import UTC, datetime

import pytest
from google.protobuf.timestamp_pb2 import Timestamp
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.inference_nodes import (
    InferenceNodeRegistry,
    control_plane_address_fallback_of,
    read_inference_nodes,
)
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

_SINCE = datetime(2026, 10, 8, 9, 30, tzinfo=UTC)


def _snapshot(inference_node_id: uuid.UUID, *, through_recovery: bool) -> pb.NodeSnapshot:
    management = pb.ConnectionStatus(
        kind=pb.CONNECTION_KIND_MANAGEMENT,
        phase=pb.CONNECTION_PHASE_CONNECTED,
        endpoint="grpcs://192.168.0.10:443",
    )
    management.changed_at.FromDatetime(_SINCE)
    snapshot = pb.NodeSnapshot(
        snapshot_id="s1", inference_node_id=str(inference_node_id), connections=[management]
    )
    snapshot.management_stream_through_recovery_endpoint = through_recovery
    if through_recovery:
        snapshot.unreachable_announced_control_plane_endpoints.append("203.0.113.7:443")
        since = Timestamp()
        since.FromDatetime(_SINCE)
        snapshot.announced_control_plane_endpoints_unreachable_since.CopyFrom(since)
    return snapshot


async def _listed(sessions, inference_node_id, *, through_recovery):
    registry = InferenceNodeRegistry(sessions)
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    await registry.record_snapshot(
        _snapshot(inference_node_id, through_recovery=through_recovery), session_id
    )
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    return listed


@pytest.mark.asyncio
async def test_a_node_on_a_recovery_address_is_answered_with_the_sentence(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "recovery.sqlite")
    listed = await _listed(sessions, uuid.uuid4(), through_recovery=True)

    assert listed.management_connection is not None
    assert listed.management_connection["recovery_fallback"] == {
        "through_recovery_endpoint": True,
        # The node reported no check of an announced address here.
        "announced_endpoint_checks": [],
        "unreachable_announced_endpoints": ["203.0.113.7:443"],
        "unreachable_since": "2026-10-08T09:30:00+00:00",
    }
    assert listed.control_plane_address_fallback == (
        "Connected through 192.168.0.10:443, an address it used before, because the announced "
        "control-plane address 203.0.113.7:443 has not been reachable since 2026-10-08 09:30 UTC. "
        "Check the control-plane address for inference nodes under Configuration."
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_node_on_an_announced_address_has_no_sentence(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "announced.sqlite")
    listed = await _listed(sessions, uuid.uuid4(), through_recovery=False)

    assert listed.management_connection is not None
    assert listed.management_connection["recovery_fallback"] == {
        "through_recovery_endpoint": False,
        "announced_endpoint_checks": [],
        "unreachable_announced_endpoints": [],
        "unreachable_since": None,
    }
    assert listed.control_plane_address_fallback is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_status_event_keeps_the_snapshots_fallback(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "event.sqlite")
    inference_node_id = uuid.uuid4()
    registry = InferenceNodeRegistry(sessions)
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    await registry.record_snapshot(_snapshot(inference_node_id, through_recovery=True), session_id)
    event = pb.ConnectionStatus(
        kind=pb.CONNECTION_KIND_MANAGEMENT,
        phase=pb.CONNECTION_PHASE_CONNECTED,
        endpoint="grpcs://192.168.0.10:443",
    )
    event.changed_at.GetCurrentTime()
    await registry.record_connection_status(inference_node_id, session_id, event)

    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    assert listed.control_plane_address_fallback is not None
    await engine.dispose()


def test_a_disconnected_node_has_no_sentence() -> None:
    report = {
        "endpoint": "grpcs://192.168.0.10:443",
        "recovery_fallback": {
            "through_recovery_endpoint": True,
            "unreachable_announced_endpoints": ["203.0.113.7:443"],
            "unreachable_since": None,
        },
    }
    assert control_plane_address_fallback_of(report, "disconnected") is None
    sentence = control_plane_address_fallback_of(report, "connected")
    assert sentence == (
        "Connected through 192.168.0.10:443, an address it used before, because the announced "
        "control-plane address 203.0.113.7:443 has not been reachable. Check the control-plane "
        "address for inference nodes under Configuration."
    )
    for internal_name in ("management stream", "lifecycle manager", "recovery list", "topology"):
        assert internal_name not in sentence
