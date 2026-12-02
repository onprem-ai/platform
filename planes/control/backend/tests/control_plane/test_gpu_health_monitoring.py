"""The node's GPU health monitoring state, from its snapshot into PostgreSQL.

The node reports running, not applicable, or failed with the complete reason and the
error report the failure wrote; the control plane stores it so the Servers page shows a
broken monitor as broken, never as a node without one (#105). The state feeds the
liveness series the GpuHealthMonitoringDown alert reads
(control_plane/node_liveness_series.py).
"""

import uuid

import pytest
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.inference_nodes import InferenceNodeRegistry, read_inference_nodes
from control_plane.models import InferenceNodeRow
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

FAILURE_REASON = (
    "the DCGM exporter container started but never answered on its metrics port: "
    "no answer on http://127.0.0.1:9400/metrics within 30s; hardware health monitoring "
    "stays off on this node and inference is unaffected; the exporter's own log ended "
    "with: unknown ExporterCounter field 'DCGM_FI_DEV___probe___UNKNOWN'"
)
ERROR_REPORT_ID = "01f105d3-2f5f-7cc1-8fa2-8b1d0e42d0d4"


def _snapshot(
    inference_node_id: uuid.UUID, state: pb.GpuHealthMonitoringStatus.State | None, **overrides
) -> pb.NodeSnapshot:
    fields: dict = {}
    if state is not None:
        fields["gpu_health_monitoring"] = pb.GpuHealthMonitoringStatus(
            state=state, **overrides
        )
    return pb.NodeSnapshot(
        snapshot_id="s1",
        inference_node_id=str(inference_node_id),
        **fields,
    )


async def _stored_row(sessions, inference_node_id: uuid.UUID) -> InferenceNodeRow:
    async with sessions() as session:
        return await session.get(InferenceNodeRow, inference_node_id)


@pytest.mark.asyncio
async def test_a_failed_monitor_stores_its_reason_and_error_report(tmp_path) -> None:
    """The exporter should run but does not: the state says so, with the complete
    reason including the exporter's own error and the report to open."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "failed.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)

    await InferenceNodeRegistry(sessions).record_snapshot(
        _snapshot(
            inference_node_id,
            pb.GpuHealthMonitoringStatus.FAILED,
            failure_reason=FAILURE_REASON,
            error_report_id=ERROR_REPORT_ID,
        ),
        session_id,
    )

    stored = await _stored_row(sessions, inference_node_id)
    assert stored.gpu_health_monitoring_state == "failed"
    assert stored.gpu_health_monitoring_failure_reason == FAILURE_REASON
    assert stored.gpu_health_monitoring_error_report_id == ERROR_REPORT_ID
    await engine.dispose()


@pytest.mark.asyncio
async def test_running_and_not_applicable_are_stored_as_their_own_states(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "states.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    await registry.record_snapshot(
        _snapshot(inference_node_id, pb.GpuHealthMonitoringStatus.RUNNING), session_id
    )
    assert (await _stored_row(sessions, inference_node_id)).gpu_health_monitoring_state == (
        "running"
    )

    await registry.record_snapshot(
        _snapshot(inference_node_id, pb.GpuHealthMonitoringStatus.NOT_APPLICABLE),
        session_id,
    )
    assert (await _stored_row(sessions, inference_node_id)).gpu_health_monitoring_state == (
        "not_applicable"
    )
    # The failure facts of an earlier state do not linger behind a healthy one.
    stored = await _stored_row(sessions, inference_node_id)
    assert stored.gpu_health_monitoring_failure_reason is None
    assert stored.gpu_health_monitoring_error_report_id is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_node_that_never_reported_a_state_reads_as_none(tmp_path) -> None:
    """None is never read as either state: a broken monitor cannot look like a node
    without one, and a node without a GPU cannot look like a broken monitor."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "none.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)

    await InferenceNodeRegistry(sessions).record_snapshot(
        _snapshot(inference_node_id, None), session_id
    )

    stored = await _stored_row(sessions, inference_node_id)
    assert stored.gpu_health_monitoring_state is None
    assert stored.gpu_health_monitoring_failure_reason is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_unspecified_or_missing_state_keeps_what_was_reported_before(tmp_path) -> None:
    """A sender that set the message without a state, or a sender newer than this
    build, does not erase what the last snapshot reported."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "keep.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    await registry.record_snapshot(
        _snapshot(
            inference_node_id,
            pb.GpuHealthMonitoringStatus.FAILED,
            failure_reason=FAILURE_REASON,
        ),
        session_id,
    )
    await registry.record_snapshot(
        _snapshot(inference_node_id, pb.GpuHealthMonitoringStatus.STATE_UNSPECIFIED),
        session_id,
    )
    stored = await _stored_row(sessions, inference_node_id)
    assert stored.gpu_health_monitoring_state == "failed"
    assert stored.gpu_health_monitoring_failure_reason == FAILURE_REASON

    await registry.record_snapshot(
        pb.NodeSnapshot(snapshot_id="s3", inference_node_id=str(inference_node_id)),
        session_id,
    )
    assert (await _stored_row(sessions, inference_node_id)).gpu_health_monitoring_state == (
        "failed"
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_node_list_carries_the_state_reason_and_report(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "list.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)

    await InferenceNodeRegistry(sessions).record_snapshot(
        _snapshot(
            inference_node_id,
            pb.GpuHealthMonitoringStatus.FAILED,
            failure_reason=FAILURE_REASON,
            error_report_id=ERROR_REPORT_ID,
        ),
        session_id,
    )

    async with sessions() as database_session:
        nodes = await read_inference_nodes(database_session)

    (node,) = nodes
    assert node.gpu_health_monitoring_state == "failed"
    assert node.gpu_health_monitoring_failure_reason == FAILURE_REASON
    assert node.gpu_health_monitoring_error_report_id == ERROR_REPORT_ID
    await engine.dispose()
