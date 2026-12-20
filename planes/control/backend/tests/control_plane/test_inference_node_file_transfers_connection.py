"""A connected inference node whose new connections to the control plane fail.

The node's held connection can stay up while every new connection it opens fails, for
example when the control plane's certificate no longer names the address the node dials:
its raw connection status reads "connected", and file transfers fail. The node reports its
latest file transfer connection in every snapshot (``CONNECTION_KIND_FILE_TRANSFERS``); the
control plane stores it as ``file_transfers_connection``, and the node's operator connection
status reads ``degraded`` with the node's sentence while it is connected and that report
failed.
"""

import uuid

import pytest
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.inference_nodes import (
    InferenceNodeRegistry,
    read_inference_nodes,
)
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

_REASON = (
    "This inference node could not open a new connection to the control plane at "
    "192.168.0.245:443 for a file transfer, although the connection it already holds "
    "works: The certificate presented by 192.168.0.245:443 does not name 192.168.0.245"
)


def _file_transfers_status(phase: int) -> pb.ConnectionStatus:
    status = pb.ConnectionStatus(
        kind=pb.CONNECTION_KIND_FILE_TRANSFERS,
        phase=phase,
        endpoint="grpcs://192.168.0.245:443",
    )
    if phase == pb.CONNECTION_PHASE_FAILED:
        status.error.CopyFrom(
            pb.ErrorDetail(
                code="file-transfer-connection-failed", message=_REASON, retryable=True
            )
        )
    status.changed_at.GetCurrentTime()
    return status


async def _listed_after_snapshot(sessions, phase: int):
    inference_node_id = uuid.uuid4()
    registry = InferenceNodeRegistry(sessions)
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    snapshot = pb.NodeSnapshot(
        snapshot_id="s1",
        inference_node_id=str(inference_node_id),
        connections=[_file_transfers_status(phase)],
    )
    await registry.record_snapshot(snapshot, session_id)
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    return listed


@pytest.mark.asyncio
async def test_the_snapshot_stores_the_failed_report_and_the_list_answers_the_reason(
    tmp_path,
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "failed.sqlite")
    listed = await _listed_after_snapshot(sessions, pb.CONNECTION_PHASE_FAILED)

    assert listed.connection_status == "connected"
    assert listed.file_transfers_connection is not None
    assert listed.file_transfers_connection["kind"] == "CONNECTION_KIND_FILE_TRANSFERS"
    assert listed.file_transfers_connection["phase"] == "CONNECTION_PHASE_FAILED"
    assert listed.file_transfers_connection["endpoint"] == "grpcs://192.168.0.245:443"
    assert listed.file_transfers_connection["error"]["code"] == "file-transfer-connection-failed"
    assert listed.operator_connection_status.status == "degraded"
    assert _REASON in listed.operator_connection_status.message
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_connected_report_answers_no_reason(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "connected.sqlite")
    listed = await _listed_after_snapshot(sessions, pb.CONNECTION_PHASE_CONNECTED)

    assert listed.file_transfers_connection is not None
    assert listed.file_transfers_connection["phase"] == "CONNECTION_PHASE_CONNECTED"
    assert listed.operator_connection_status.status == "connected"
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_node_that_never_reported_answers_no_report_and_no_reason(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "none.sqlite")
    await add_connected_inference_node(sessions, uuid.uuid4())
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)

    assert listed.file_transfers_connection is None
    assert listed.operator_connection_status.status == "connected"
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_status_event_of_the_kind_is_stored(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "event.sqlite")
    inference_node_id = uuid.uuid4()
    registry = InferenceNodeRegistry(sessions)
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    await registry.record_connection_status(
        inference_node_id, session_id, _file_transfers_status(pb.CONNECTION_PHASE_FAILED)
    )
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)

    assert listed.file_transfers_connection is not None
    assert listed.file_transfers_connection["phase"] == "CONNECTION_PHASE_FAILED"
    assert listed.operator_connection_status.status == "degraded"
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_report_before_the_first_transfer_stores_no_invented_endpoint_or_time(
    tmp_path,
) -> None:
    """Before its first transfer the node reports the connection with no endpoint and no
    time, which protobuf answers as "" and 1970-01-01: a fresh agent read that date as a
    fault. Both are stored as null, never as a value the node did not send."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "idle.sqlite")
    inference_node_id = uuid.uuid4()
    registry = InferenceNodeRegistry(sessions)
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    snapshot = pb.NodeSnapshot(
        snapshot_id="s1",
        inference_node_id=str(inference_node_id),
        connections=[
            pb.ConnectionStatus(
                kind=pb.CONNECTION_KIND_FILE_TRANSFERS, phase=pb.CONNECTION_PHASE_DISCONNECTED
            )
        ],
    )
    await registry.record_snapshot(snapshot, session_id)
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)

    assert listed.file_transfers_connection is not None
    assert listed.file_transfers_connection["phase"] == "CONNECTION_PHASE_DISCONNECTED"
    assert listed.file_transfers_connection["endpoint"] is None
    assert listed.file_transfers_connection["changed_at"] is None
    assert listed.connection_status == "connected"
    await engine.dispose()
