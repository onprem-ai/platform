"""Observed replica state: PostgreSQL keeps what survives a restart, Redis the rest.

A snapshot is the node's complete view of the replicas it tracks: it replaces their rows
and drops the rows of replicas no longer desired here, but keeps the row of a replica it
refused and therefore never mentions. An event upserts
one row, but only when something durable changed -- a status line whose elapsed seconds
tick every two seconds must not cost a write. A ResourceResult carries the internal
``ResourcePhase``, which is a different enum from the operator-facing replica phase and
lives in its own column.
"""

import uuid
from datetime import UTC, datetime, timedelta

import pytest
from sqlalchemy import delete, select

from control_plane.inference_nodes import InferenceNodeRegistry
from control_plane.models import (
    DesiredInferenceServiceReplicaGpuAssignmentRow,
    DesiredInferenceServiceReplicaModelImageRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaRow,
    ObservedInferenceGatewayRouteRow,
    ObservedInferenceServiceReplicaStatusRow,
)
from control_plane.notifications import INFERENCE_NODE_INFERENCE_SERVICE_REPLICA_PROGRESS
from control_plane.observed_progress import (
    InferenceNodeObservedProgressCache,
    ReplicaGpuMeasurement,
    TransferProgressSnapshot,
    transfer_progress_from_protobuf,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    add_desired_inference_service,
    inference_node_row,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.observed_progress_test_support import FakeRedis

REPLICA_ID = "5f0c2c7e-9c0a-4b1c-8d9e-2c3b4a5d6e7f"
SERVICE_ID = "0b1d2e3f-4a5b-4c6d-8e9f-0a1b2c3d4e5f"


def _status(
    phase,
    *,
    status_message: str = "Loading model",
    progress_percent: int = 60,
    vram_used_bytes: int = 12 << 30,
    vram_used_by_other_processes_bytes: int = 1 << 30,
    sm_utilization_percent: float = 47.5,
    container_state=pb.CONTAINER_STATE_RUNNING,
    error: pb.ErrorDetail | None = None,
    console_log_stream_id: str = "",
) -> pb.InferenceServiceReplicaStatus:
    status = pb.InferenceServiceReplicaStatus(
        inference_service_replica_id=REPLICA_ID,
        inference_service_id=SERVICE_ID,
        phase=phase,
        progress_percent=progress_percent,
        status_message=status_message,
        console_log_stream_id=console_log_stream_id,
        gpu_allocations=[
            pb.GpuAllocation(
                gpu_uuid="GPU-1729481e",
                vram_used_bytes=vram_used_bytes,
                vram_used_by_other_processes_bytes=(
                    vram_used_by_other_processes_bytes
                ),
                sm_utilization_percent=sm_utilization_percent,
                memory_bandwidth_utilization_percent=23.0,
                encoder_utilization_percent=5.0,
                decoder_utilization_percent=2.0,
            )
        ],
        port_allocations=[
            pb.PortAllocation(
                container_port=8080,
                host_port=41234,
                host_address="127.0.0.1",
                protocol=pb.TRANSPORT_PROTOCOL_TCP,
                container_name="kserve-container",
            )
        ],
        containers=[
            pb.ContainerStatus(
                name="kserve-container",
                state=container_state,
                health=pb.CONTAINER_HEALTH_STARTING,
                exit_code=0,
                restart_count=0,
                status_message="running",
                model_image_id="registry.example/vllm-openai:v1",
            )
        ],
    )
    if error is not None:
        status.error.CopyFrom(error)
    return status


async def _desire_the_replica(sessions, inference_node_id) -> None:
    """The control plane asked this node for REPLICA_ID; status events are only kept for
    replicas it still desires there."""
    await _desire_the_replica_with_id(sessions, inference_node_id, REPLICA_ID)


async def _desire_the_replica_with_id(sessions, inference_node_id, replica_id: str) -> None:
    """Like ``_desire_the_replica``, but for a caller-chosen replica id."""
    async with sessions() as session:
        await add_desired_inference_service(
            session, inference_node_id, inference_service_replica_id=replica_id
        )
        await session.commit()


async def _registry(tmp_path, name: str, *, desired: bool = True):
    engine, sessions = await create_sqlite_sessions(tmp_path / name)
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    if desired:
        await _desire_the_replica(sessions, inference_node_id)
    progress_cache = InferenceNodeObservedProgressCache(FakeRedis())
    from unittest.mock import AsyncMock

    bus = AsyncMock()
    registry = InferenceNodeRegistry(
        sessions, control_plane_notification_bus=bus, observed_progress_cache=progress_cache
    )
    return engine, sessions, inference_node_id, session_id, registry, progress_cache, bus


@pytest.mark.asyncio
async def test_a_snapshot_replaces_every_replica_row_and_all_progress(tmp_path) -> None:
    engine, sessions, node_id, session_id, registry, progress_cache, _bus = await _registry(
        tmp_path, "snapshot.sqlite"
    )
    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id="s1",
            inference_node_id=str(node_id),
            inference_service_replicas=[
                _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING)
            ],
        ),
        session_id,
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.phase == "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING"
    assert row.inference_service_id == SERVICE_ID
    assert row.inference_node_id == node_id
    assert row.gpu_allocations == [{"gpu_uuid": "GPU-1729481e"}]
    assert row.port_allocations == [
        {
            "container_port": 8080,
            "host_port": 41234,
            "host_address": "127.0.0.1",
            "protocol": "TRANSPORT_PROTOCOL_TCP",
            "exposure": "INGRESS_EXPOSURE_UNSPECIFIED",
            "container_name": "kserve-container",
        }
    ]
    assert row.containers[0]["state"] == "CONTAINER_STATE_RUNNING"
    assert row.containers[0]["model_image_id"] == "registry.example/vllm-openai:v1"
    assert row.resource_phase is None
    progress = (await progress_cache.read_replica_progress([node_id]))[node_id]
    assert progress[REPLICA_ID].progress_percent == 60
    # The per-GPU measurement carries the stacking attribution: this
    # replica's own used share, the other-processes residual, and the
    # attributed utilization samples.
    assert progress[REPLICA_ID].gpu_measurements_by_uuid == {
        "GPU-1729481e": ReplicaGpuMeasurement(
            vram_used_bytes=12 << 30,
            vram_used_by_other_processes_bytes=1 << 30,
            sm_utilization_percent=47.5,
            memory_bandwidth_utilization_percent=23.0,
            encoder_utilization_percent=5.0,
            decoder_utilization_percent=2.0,
        )
    }

    # The operator undeployed it, so the control plane no longer desires it there; the
    # next complete view of the node drops the row with it.
    async with sessions() as session:
        for replica_table in (
            DesiredInferenceServiceReplicaGpuAssignmentRow,
            DesiredInferenceServiceReplicaCachedFileSetMountRow,
            DesiredInferenceServiceReplicaModelImageRow,
            DesiredInferenceServiceReplicaRow,
        ):
            await session.execute(delete(replica_table))
        await session.commit()
    await registry.record_snapshot(
        pb.NodeSnapshot(snapshot_id="s2", inference_node_id=str(node_id)), session_id
    )
    async with sessions() as session:
        assert (
            await session.scalars(select(ObservedInferenceServiceReplicaStatusRow))
        ).all() == []
    assert (await progress_cache.read_replica_progress([node_id]))[node_id] == {}
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_blocked_dependencies_wait_lands_as_the_row_phase(tmp_path) -> None:
    """The ingest carries every contract phase name by its enum, so the newest one --
    DEPENDENCIES_BLOCKED, the wait where every unready dependency is FAILED -- lands on
    the row verbatim. Pinning it here guards against a half-done binding regeneration:
    a control plane whose vendored enum predates the phase would refuse the node's
    snapshot instead of showing the operator the blocked state."""
    engine, sessions, node_id, session_id, registry, _progress_cache, _bus = await _registry(
        tmp_path, "blocked-phase.sqlite"
    )
    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id="s1",
            inference_node_id=str(node_id),
            inference_service_replicas=[
                _status(
                    pb.INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED,
                    status_message="Waiting for model weights: 0 of 1 ready",
                )
            ],
        ),
        session_id,
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row is not None
    assert row.phase == "INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED"
    assert row.status_message == "Waiting for model weights: 0 of 1 ready"
    await engine.dispose()


@pytest.mark.asyncio
async def test_only_durable_changes_are_written_but_progress_always_is(tmp_path) -> None:
    engine, sessions, node_id, session_id, registry, progress_cache, bus = await _registry(
        tmp_path, "events.sqlite"
    )
    await registry.record_inference_service_replica_status(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        inference_service_replica_status=_status(
            pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING,
            status_message="Loading model (30s)",
        ),
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
        first_observed_at = row.observed_at
        assert row.status_message == "Loading model (30s)"

    # Same phase, same allocations, same containers: the ticking line is Redis-only.
    await registry.record_inference_service_replica_status(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        inference_service_replica_status=_status(
            pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING,
            status_message="Loading model (32s)",
            progress_percent=61,
            vram_used_bytes=20 << 30,
        ),
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.status_message == "Loading model (30s)"
    assert row.observed_at == first_observed_at
    progress = (await progress_cache.read_replica_progress([node_id]))[node_id]
    assert progress[REPLICA_ID].progress_percent == 61
    assert (
        progress[REPLICA_ID].gpu_measurements_by_uuid["GPU-1729481e"].vram_used_bytes
        == 20 << 30
    )

    # A phase change is durable.
    await registry.record_inference_service_replica_status(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        inference_service_replica_status=_status(
            pb.INFERENCE_SERVICE_REPLICA_PHASE_READY, status_message="Running"
        ),
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.phase == "INFERENCE_SERVICE_REPLICA_PHASE_READY"
    assert row.status_message == "Running"

    # A stale session id is ignored entirely.
    await registry.record_inference_service_replica_status(
        inference_node_id=node_id,
        inference_node_session_id=uuid.uuid4(),
        inference_service_replica_status=_status(
            pb.INFERENCE_SERVICE_REPLICA_PHASE_FAILED, status_message="Failed"
        ),
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.phase == "INFERENCE_SERVICE_REPLICA_PHASE_READY"
    assert (
        bus.publish_inference_node_state_changed.await_args.kwargs["event_type"]
        == INFERENCE_NODE_INFERENCE_SERVICE_REPLICA_PROGRESS
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_failed_replica_keeps_the_complete_sanitized_reason(tmp_path) -> None:
    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "failure.sqlite"
    )
    await registry.record_inference_service_replica_status(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        inference_service_replica_status=_status(
            pb.INFERENCE_SERVICE_REPLICA_PHASE_FAILED,
            status_message="Failed: container kserve-container exited with code 1",
            container_state=pb.CONTAINER_STATE_EXITED,
            error=pb.ErrorDetail(
                code="inference-service-replica-container-exited",
                message=(
                    "container kserve-container exited with code 1: "
                    "ValueError: no CUDA-capable device is detected"
                ),
                retryable=False,
                context={"container": "kserve-container"},
            ),
        ),
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.error["code"] == "inference-service-replica-container-exited"
    assert row.error["message"].endswith("no CUDA-capable device is detected")
    assert row.error["context"] == {"container": "kserve-container"}
    assert row.error["retryable"] is False
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_resource_result_updates_the_internal_phase_and_error(tmp_path) -> None:
    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "resource.sqlite"
    )
    await registry.record_desired_state_result(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        desired_state_result=pb.DesiredStateResult(
            desired_state_revision=7,
            state=pb.APPLY_STATE_RECONCILING,
            resources=[
                pb.ResourceResult(
                    resource_id=REPLICA_ID,
                    kind=pb.RESOURCE_KIND_INFERENCE_SERVICE_REPLICA,
                    phase=pb.RESOURCE_PHASE_FAILED,
                    error=pb.ErrorDetail(
                        code="inference-service-replica-model-weight-not-desired",
                        message=(
                            "references model weight directories "
                            "['onprem-ai/org--Model-A--model'] which desired state revision "
                            "7 does not list"
                        ),
                        retryable=False,
                    ),
                )
            ],
        ),
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    # The operator-facing phase is untouched: a ResourceResult carries a different enum.
    assert row.resource_phase == "RESOURCE_PHASE_FAILED"
    assert row.phase == "INFERENCE_SERVICE_REPLICA_PHASE_PENDING"
    assert "does not list" in row.error["message"]
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_status_for_a_replica_no_longer_desired_is_recorded_and_ignored(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """An undeploy racing the node's last status must not resurrect the replica row."""
    import logging

    engine, sessions, node_id, session_id, registry, progress_cache, bus = await _registry(
        tmp_path, "undesired.sqlite", desired=False
    )
    with caplog.at_level(logging.INFO, logger="uvicorn.error"):
        await registry.record_inference_service_replica_status(
            inference_node_id=node_id,
            inference_node_session_id=session_id,
            inference_service_replica_status=_status(
                pb.INFERENCE_SERVICE_REPLICA_PHASE_STOPPING, status_message="Stopping"
            ),
        )
    async with sessions() as session:
        assert (
            await session.scalars(select(ObservedInferenceServiceReplicaStatusRow))
        ).all() == []
    message = caplog.records[0].getMessage()
    assert REPLICA_ID in message
    assert str(node_id) in message
    # The gate is the only trace: an ignored status reaches neither Redis nor the bus.
    progress = (await progress_cache.read_replica_progress([node_id]))[node_id]
    assert progress == {}
    bus.publish_inference_node_state_changed.assert_not_called()
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_result_for_a_replica_the_node_was_never_asked_to_run_is_reported(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    import logging

    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "unknown.sqlite", desired=False
    )
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await registry.record_desired_state_result(
            inference_node_id=node_id,
            inference_node_session_id=session_id,
            desired_state_result=pb.DesiredStateResult(
                desired_state_revision=1,
                state=pb.APPLY_STATE_RECONCILING,
                resources=[
                    pb.ResourceResult(
                        resource_id="not-a-replica",
                        kind=pb.RESOURCE_KIND_INFERENCE_SERVICE_REPLICA,
                        phase=pb.RESOURCE_PHASE_FAILED,
                    )
                ],
            ),
        )
    async with sessions() as session:
        assert (
            await session.scalars(select(ObservedInferenceServiceReplicaStatusRow))
        ).all() == []
    assert "not-a-replica" in caplog.records[0].getMessage()
    assert "RESOURCE_PHASE_FAILED" in caplog.records[0].getMessage()
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_unrecognized_phase_is_stored_as_unspecified_with_a_warning(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """A node newer than this control plane build can report a phase we've never seen."""
    import logging

    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "unrecognized-phase.sqlite"
    )
    status = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING)
    status.phase = 99
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await registry.record_inference_service_replica_status(
            inference_node_id=node_id,
            inference_node_session_id=session_id,
            inference_service_replica_status=status,
        )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row is not None
    assert row.phase == "INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED"
    assert any("99" in record.getMessage() for record in caplog.records)
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_unrecognized_resource_phase_is_stored_as_unspecified_with_a_warning(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """A node newer than this control plane build can report a resource phase we've never
    seen; the result must still be stored rather than crashing the management stream."""
    import logging

    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "unrecognized-resource-phase.sqlite"
    )
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await registry.record_desired_state_result(
            inference_node_id=node_id,
            inference_node_session_id=session_id,
            desired_state_result=pb.DesiredStateResult(
                desired_state_revision=1,
                state=pb.APPLY_STATE_RECONCILING,
                resources=[
                    pb.ResourceResult(
                        resource_id=REPLICA_ID,
                        kind=pb.RESOURCE_KIND_INFERENCE_SERVICE_REPLICA,
                        phase=999,
                    )
                ],
            ),
        )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row is not None
    assert row.resource_phase == "RESOURCE_PHASE_UNSPECIFIED"
    assert any("999" in record.getMessage() for record in caplog.records)
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_unrecognized_container_state_is_stored_as_unspecified_with_a_warning(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """A node newer than this control plane build can report a container state we've never
    seen; the rest of the status must still be stored intact."""
    import logging

    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "unrecognized-container-state.sqlite"
    )
    status = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING)
    status.containers[0].state = 77
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await registry.record_inference_service_replica_status(
            inference_node_id=node_id,
            inference_node_session_id=session_id,
            inference_service_replica_status=status,
        )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row is not None
    assert row.containers[0]["state"] == "CONTAINER_STATE_UNSPECIFIED"
    assert row.containers[0]["health"] == "CONTAINER_HEALTH_STARTING"
    assert row.containers[0]["name"] == "kserve-container"
    assert any("77" in record.getMessage() for record in caplog.records)
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_replica_id_too_long_for_the_column_is_skipped_but_the_rest_of_the_snapshot_commits(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """Validating before the session is touched means the other rows still commit."""
    import logging

    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "long-id-snapshot.sqlite"
    )
    too_long_id = "c" * 100
    good_status = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING)
    bad_status = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING)
    bad_status.inference_service_replica_id = too_long_id
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await registry.record_snapshot(
            pb.NodeSnapshot(
                snapshot_id="s1",
                inference_node_id=str(node_id),
                inference_service_replicas=[good_status, bad_status],
            ),
            session_id,
        )
    async with sessions() as session:
        rows = (
            await session.scalars(select(ObservedInferenceServiceReplicaStatusRow))
        ).all()
    assert [row.inference_service_replica_id for row in rows] == [REPLICA_ID]
    assert any("100" in record.getMessage() for record in caplog.records)
    assert any("64" in record.getMessage() for record in caplog.records)
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_replica_id_too_long_in_an_event_is_skipped_without_raising(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """A single malformed status must not kill the management stream."""
    import logging

    engine, sessions, node_id, session_id, registry, progress_cache, bus = await _registry(
        tmp_path, "long-id-event.sqlite", desired=False
    )
    too_long_id = "b" * 100
    await _desire_the_replica_with_id(sessions, node_id, too_long_id)
    status = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING)
    status.inference_service_replica_id = too_long_id
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await registry.record_inference_service_replica_status(
            inference_node_id=node_id,
            inference_node_session_id=session_id,
            inference_service_replica_status=status,
        )
    async with sessions() as session:
        assert (
            await session.scalars(select(ObservedInferenceServiceReplicaStatusRow))
        ).all() == []
    assert any("100" in record.getMessage() for record in caplog.records)
    progress = (await progress_cache.read_replica_progress([node_id]))[node_id]
    assert progress == {}
    bus.publish_inference_node_state_changed.assert_not_called()
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_snapshot_reassigns_a_replica_row_owned_by_a_different_node(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """Inserting by replica id after deleting only this node's rows would violate the
    primary key when another node already owns that id; the row is reassigned instead."""
    import logging

    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "cross-node-snapshot.sqlite"
    )
    other_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(other_node_id, display_name="gpu-2"))
        await session.flush()
        session.add(
            ObservedInferenceServiceReplicaStatusRow(
                inference_service_replica_id=REPLICA_ID,
                inference_node_id=other_node_id,
                inference_service_id=SERVICE_ID,
                phase="INFERENCE_SERVICE_REPLICA_PHASE_READY",
                resource_phase=None,
                status_message="",
                gpu_allocations=[],
                port_allocations=[],
                containers=[],
                error=None,
                observed_at=datetime.now(UTC),
            )
        )
        await session.commit()
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await registry.record_snapshot(
            pb.NodeSnapshot(
                snapshot_id="s1",
                inference_node_id=str(node_id),
                inference_service_replicas=[
                    _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING)
                ],
            ),
            session_id,
        )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.inference_node_id == node_id
    assert row.phase == "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING"
    message = caplog.records[0].getMessage()
    assert str(other_node_id) in message
    assert str(node_id) in message
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_resource_result_reassigns_a_replica_row_owned_by_a_different_node(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """A row that already belongs to a different node is reassigned, mirroring the
    status event's ownership handling, rather than silently overwritten in place."""
    import logging

    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "cross-node-resource.sqlite", desired=False
    )
    other_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(other_node_id, display_name="gpu-2"))
        await session.flush()
        session.add(
            ObservedInferenceServiceReplicaStatusRow(
                inference_service_replica_id=REPLICA_ID,
                inference_node_id=other_node_id,
                inference_service_id=SERVICE_ID,
                phase="INFERENCE_SERVICE_REPLICA_PHASE_READY",
                resource_phase=None,
                status_message="",
                gpu_allocations=[],
                port_allocations=[],
                containers=[],
                error=None,
                observed_at=datetime.now(UTC),
            )
        )
        await session.commit()
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await registry.record_desired_state_result(
            inference_node_id=node_id,
            inference_node_session_id=session_id,
            desired_state_result=pb.DesiredStateResult(
                desired_state_revision=3,
                state=pb.APPLY_STATE_RECONCILING,
                resources=[
                    pb.ResourceResult(
                        resource_id=REPLICA_ID,
                        kind=pb.RESOURCE_KIND_INFERENCE_SERVICE_REPLICA,
                        phase=pb.RESOURCE_PHASE_READY,
                    )
                ],
            ),
        )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.inference_node_id == node_id
    assert row.resource_phase == "RESOURCE_PHASE_READY"
    message = caplog.records[0].getMessage()
    assert str(other_node_id) in message
    assert str(node_id) in message
    assert REPLICA_ID in message
    await engine.dispose()


def test_a_zero_started_at_timestamp_is_still_running() -> None:
    """A transfer that has not started yet reports no start time, not the epoch."""
    transfer = pb.TransferProgress(
        transfer_id="t-1",
        resource_id="org--model-a",
        resource_kind=pb.RESOURCE_KIND_MODEL_WEIGHT,
        phase=pb.TRANSFER_PHASE_DOWNLOADING,
        completed_bytes=0,
        total_bytes=1000,
        progress_percent=0,
        bytes_per_second=0,
        status_message="Queued",
    )
    snapshot = transfer_progress_from_protobuf(transfer, None)
    assert snapshot.started_at is None


def test_a_zero_next_retry_at_timestamp_is_not_waiting() -> None:
    """A transfer outside its retry backoff reports no next attempt, not the epoch."""
    transfer = pb.TransferProgress(
        transfer_id="t-1",
        resource_id="org--model-a",
        resource_kind=pb.RESOURCE_KIND_MODEL_WEIGHT,
        phase=pb.TRANSFER_PHASE_DOWNLOADING,
        completed_bytes=100,
        total_bytes=1000,
        progress_percent=10,
        bytes_per_second=2048,
        status_message="Downloading",
    )
    snapshot = transfer_progress_from_protobuf(transfer, None)
    assert snapshot.next_retry_at is None


def test_a_waiting_transfer_carries_its_next_retry_deadline() -> None:
    """A transfer waiting out its retry backoff reports when its next attempt starts."""
    next_retry_at = datetime.now(UTC) + timedelta(seconds=45)
    transfer = pb.TransferProgress(
        transfer_id="t-1",
        resource_id="org--model-a",
        resource_kind=pb.RESOURCE_KIND_MODEL_WEIGHT,
        phase=pb.TRANSFER_PHASE_DOWNLOADING,
        completed_bytes=100,
        total_bytes=1000,
        progress_percent=10,
        bytes_per_second=0,
        status_message="Waiting to retry: temporary refusal",
        next_retry_at=next_retry_at,
    )
    snapshot = transfer_progress_from_protobuf(transfer, None)
    assert snapshot.next_retry_at == next_retry_at.isoformat()


def test_a_cache_entry_written_before_next_retry_existed_still_parses() -> None:
    """A Redis entry an earlier release wrote has no ``next_retry_at``; it reads as None."""
    legacy_entry = (
        '{"transfer_id":"t-1","resource_id":"org--model-a",'
        '"resource_kind":"RESOURCE_KIND_MODEL_WEIGHT",'
        '"phase":"TRANSFER_PHASE_DOWNLOADING","completed_bytes":100,'
        '"total_bytes":1000,"progress_percent":10,"bytes_per_second":2048,'
        '"status_message":"Downloading","error":null,'
        '"started_at":"2026-09-11T11:34:38.696972+00:00",'
        '"updated_at":"2026-09-11T11:48:04.982682+00:00"}'
    )
    snapshot = TransferProgressSnapshot.model_validate_json(legacy_entry)
    assert snapshot.transfer_id == "t-1"
    assert snapshot.next_retry_at is None


def test_a_zero_updated_at_timestamp_falls_back_to_now() -> None:
    """A node that never sets ``updated_at`` still gets a real, current timestamp."""
    before = datetime.now(UTC)
    transfer = pb.TransferProgress(
        transfer_id="t-1",
        resource_id="org--model-a",
        resource_kind=pb.RESOURCE_KIND_MODEL_WEIGHT,
        phase=pb.TRANSFER_PHASE_DOWNLOADING,
        completed_bytes=100,
        total_bytes=1000,
        progress_percent=10,
        bytes_per_second=2048,
        status_message="Downloading",
    )
    snapshot = transfer_progress_from_protobuf(transfer, None)
    after = datetime.now(UTC)
    updated_at = datetime.fromisoformat(snapshot.updated_at)
    assert before <= updated_at <= after


def _refusal_result(replica_id: str = REPLICA_ID) -> pb.DesiredStateResult:
    """What a node sends about a replica it refused: a FAILED resource result and nothing
    else. It never tracks the replica, so it never reports a status for it."""
    return pb.DesiredStateResult(
        desired_state_revision=7,
        state=pb.APPLY_STATE_RECONCILING,
        resources=[
            pb.ResourceResult(
                resource_id=replica_id,
                kind=pb.RESOURCE_KIND_INFERENCE_SERVICE_REPLICA,
                phase=pb.RESOURCE_PHASE_FAILED,
                error=pb.ErrorDetail(
                    code="inference-service-replica-model-weight-not-desired",
                    message=(
                        "references model weight directories "
                        "['onprem-ai/org--Model-A--model'] which desired state revision 7 "
                        "does not list"
                    ),
                    retryable=False,
                ),
            )
        ],
    )


@pytest.mark.asyncio
async def test_a_snapshot_keeps_the_refusal_record_of_a_replica_it_does_not_mention(
    tmp_path,
) -> None:
    """A refused replica exists only as a FAILED resource result: the node never tracks
    it, and it does not resend the result while its failed resources are unchanged. A
    snapshot that drops the row would leave the operator with PENDING and no reason."""
    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "refusal-survives-snapshot.sqlite"
    )
    await registry.record_desired_state_result(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        desired_state_result=_refusal_result(),
    )
    await registry.record_snapshot(
        pb.NodeSnapshot(snapshot_id="s1", inference_node_id=str(node_id)), session_id
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row is not None
    assert row.resource_phase == "RESOURCE_PHASE_FAILED"
    assert "does not list" in row.error["message"]

    # The operator fixed it: the node now runs the replica and says so.
    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id="s2",
            inference_node_id=str(node_id),
            inference_service_replicas=[
                _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_READY, status_message="Running")
            ],
        ),
        session_id,
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.phase == "INFERENCE_SERVICE_REPLICA_PHASE_READY"
    assert row.error is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_failed_status_without_an_error_keeps_the_stored_reason(tmp_path) -> None:
    """The two writers of ``error`` follow one rule: only a payload that is neither FAILED
    nor UNSPECIFIED and carries no error clears it."""
    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "error-not-cleared.sqlite"
    )
    await registry.record_desired_state_result(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        desired_state_result=_refusal_result(),
    )
    await registry.record_inference_service_replica_status(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        inference_service_replica_status=_status(
            pb.INFERENCE_SERVICE_REPLICA_PHASE_FAILED, status_message="Failed"
        ),
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.phase == "INFERENCE_SERVICE_REPLICA_PHASE_FAILED"
    assert "does not list" in row.error["message"]

    # A phase that is neither FAILED nor UNSPECIFIED and carries no error clears it.
    await registry.record_inference_service_replica_status(
        inference_node_id=node_id,
        inference_node_session_id=session_id,
        inference_service_replica_status=_status(
            pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING, status_message="Loading"
        ),
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.error is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_unrecognized_transfer_kind_or_phase_is_cached_as_unspecified(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A node newer than this control plane build can report a resource kind or transfer
    phase we've never seen; the transfer is still worth caching."""
    import logging

    transfer = pb.TransferProgress(
        transfer_id="t-1",
        resource_id="org--model-a",
        resource_kind=77,
        phase=88,
        completed_bytes=100,
        total_bytes=1000,
        progress_percent=10,
        bytes_per_second=2048,
        status_message="Downloading",
    )
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        snapshot = transfer_progress_from_protobuf(transfer, None)
    assert snapshot.resource_kind == "RESOURCE_KIND_UNSPECIFIED"
    assert snapshot.phase == "TRANSFER_PHASE_UNSPECIFIED"
    logged = " ".join(record.getMessage() for record in caplog.records)
    assert "77" in logged
    assert "88" in logged
    assert "t-1" in logged


@pytest.mark.asyncio
async def test_a_service_id_too_long_for_the_column_skips_that_status_only(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """Every ``String(64)`` value the ingest writes is checked, not just the replica id."""
    import logging

    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "long-service-id.sqlite"
    )
    good_status = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING)
    bad_status = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING)
    bad_status.inference_service_replica_id = "another-replica"
    bad_status.inference_service_id = "s" * 100
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await registry.record_snapshot(
            pb.NodeSnapshot(
                snapshot_id="s1",
                inference_node_id=str(node_id),
                inference_service_replicas=[good_status, bad_status],
            ),
            session_id,
        )
    async with sessions() as session:
        rows = (
            await session.scalars(select(ObservedInferenceServiceReplicaStatusRow))
        ).all()
    assert [row.inference_service_replica_id for row in rows] == [REPLICA_ID]
    logged = " ".join(record.getMessage() for record in caplog.records)
    assert "inference_service_id" in logged
    assert "100" in logged
    assert "64" in logged
    await engine.dispose()


@pytest.mark.asyncio
async def test_gateway_route_status_is_persisted_separately_from_ready_runtime(tmp_path) -> None:
    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "gateway-route.sqlite"
    )
    replica_status = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_READY)
    replica_status.inference_gateway_route.CopyFrom(
        pb.InferenceGatewayRouteStatus(
            phase=pb.INFERENCE_GATEWAY_ROUTE_PHASE_FAILED,
            inference_gateway_session_id="gateway-session-1",
            error=pb.ErrorDetail(
                code="invalid-inference-gateway-route",
                message="The API gateway rejected this replica because its route conflicts",
                retryable=False,
            ),
        )
    )
    replica_status.inference_gateway_route.changed_at.GetCurrentTime()

    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id="gateway-route",
            inference_node_id=str(node_id),
            inference_service_replicas=[replica_status],
        ),
        session_id,
    )

    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.phase == "INFERENCE_SERVICE_REPLICA_PHASE_READY"
    assert row.inference_gateway_route_phase == "INFERENCE_GATEWAY_ROUTE_PHASE_FAILED"
    assert row.inference_gateway_session_id == "gateway-session-1"
    assert row.inference_gateway_route_changed_at is not None
    assert row.inference_gateway_route_error["message"].endswith("route conflicts")
    await engine.dispose()


_API_GATEWAY_A = "00000000-0000-4000-8000-00000000a001"
_API_GATEWAY_B = "00000000-0000-4000-8000-00000000b002"


def _route_of(api_gateway: str, phase: int) -> pb.InferenceGatewayRouteStatus:
    route = pb.InferenceGatewayRouteStatus(
        phase=phase,
        inference_gateway_session_id=f"session-{api_gateway[-4:]}",
        api_gateway_control_plane_node_id=api_gateway,
    )
    route.changed_at.GetCurrentTime()
    return route


@pytest.mark.asyncio
async def test_each_api_gateways_acknowledgement_is_one_row_replaced_with_the_status(
    tmp_path,
) -> None:
    """The node reports one acknowledgement per API gateway; the control plane keeps one
    row per replica and API gateway, replaced by every later status, and an entry that
    names no machine is skipped, never stored under an invented one."""
    engine, sessions, node_id, session_id, registry, _cache, _bus = await _registry(
        tmp_path, "gateway-routes.sqlite"
    )
    status = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_READY)
    status.inference_gateway_route.CopyFrom(
        _route_of("", pb.INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE)
    )
    status.inference_gateway_routes.extend(
        [
            _route_of(_API_GATEWAY_B, pb.INFERENCE_GATEWAY_ROUTE_PHASE_FAILED),
            _route_of(_API_GATEWAY_A, pb.INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE),
            _route_of("not-a-machine", pb.INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE),
        ]
    )
    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id="gateway-routes",
            inference_node_id=str(node_id),
            inference_service_replicas=[status],
        ),
        session_id,
    )
    async with sessions() as session:
        rows = (
            await session.scalars(
                select(ObservedInferenceGatewayRouteRow).order_by(
                    ObservedInferenceGatewayRouteRow.api_gateway_control_plane_node_id
                )
            )
        ).all()
    assert [(str(row.api_gateway_control_plane_node_id), row.phase) for row in rows] == [
        (_API_GATEWAY_A, "INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE"),
        (_API_GATEWAY_B, "INFERENCE_GATEWAY_ROUTE_PHASE_FAILED"),
    ]

    # The next status names one API gateway only: the other's row goes.
    later = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_READY)
    later.inference_gateway_routes.append(
        _route_of(_API_GATEWAY_A, pb.INFERENCE_GATEWAY_ROUTE_PHASE_NOT_ROUTABLE)
    )
    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id="gateway-routes-later",
            inference_node_id=str(node_id),
            inference_service_replicas=[later],
        ),
        session_id,
    )
    async with sessions() as session:
        rows = (await session.scalars(select(ObservedInferenceGatewayRouteRow))).all()
    assert [(str(row.api_gateway_control_plane_node_id), row.phase) for row in rows] == [
        (_API_GATEWAY_A, "INFERENCE_GATEWAY_ROUTE_PHASE_NOT_ROUTABLE"),
    ]
    await engine.dispose()


async def test_the_deployment_console_log_stream_id_reaches_the_row(tmp_path) -> None:
    """The status's console_log_stream_id is stored as the node minted it.

    The deployment console log stream is the node's own concept; the row is only
    the carrier that brings it to the inventory, where the panel binds it. A
    status with no stream stores the empty id, never a placeholder.
    """
    from unittest.mock import AsyncMock

    engine, sessions = await create_sqlite_sessions(tmp_path / "ingest.sqlite")
    node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, node_id)
    registry = InferenceNodeRegistry(
        sessions,
        control_plane_notification_bus=AsyncMock(),
        observed_progress_cache=InferenceNodeObservedProgressCache(FakeRedis()),
    )
    stream_id = str(uuid.uuid4())

    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id="console-log",
            inference_node_id=str(node_id),
            inference_service_replicas=[
                _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING,
                        console_log_stream_id=stream_id)
            ],
        ),
        session_id,
    )
    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id="console-log-empty",
            inference_node_id=str(node_id),
            inference_service_replicas=[
                _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_READY)
            ],
        ),
        session_id,
    )

    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    # The empty id on the later snapshot replaced the named one: the deployment
    # that stream named is over, and the row says so exactly as the node does.
    assert row.console_log_stream_id == ""
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_port_or_container_the_node_names_nothing_for_stores_null(tmp_path) -> None:
    """The wire's empty string is "no value": stored as null, never as an invented "".

    A direct-process engine's port belongs to no container, and a container the node
    holds no plan entry for runs no named image.
    """
    engine, sessions, node_id, session_id, registry, _progress, _bus = await _registry(
        tmp_path, "unnamed.sqlite"
    )
    status = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_READY)
    status.port_allocations[0].container_name = ""
    status.containers[0].model_image_id = ""
    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id="s1",
            inference_node_id=str(node_id),
            inference_service_replicas=[status],
        ),
        session_id,
    )
    async with sessions() as session:
        row = await session.get(ObservedInferenceServiceReplicaStatusRow, REPLICA_ID)
    assert row.port_allocations[0]["container_name"] is None
    assert row.containers[0]["model_image_id"] is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_what_the_runtime_calls_a_container_reaches_the_inventory(tmp_path) -> None:
    """The facts an operator reads on the node -- the runtime's name and id for the
    container, its image id, when it stopped, and whether it ran out of memory -- are
    stored and served as the node sent them, and an older node that sends none of them
    reads as not reported, never as invented."""
    from control_plane.inference_service_inventory import replica_views_by_inference_node_id

    engine, sessions, node_id, session_id, registry, _progress, _bus = await _registry(
        tmp_path, "runtime-facts.sqlite"
    )
    status = _status(pb.INFERENCE_SERVICE_REPLICA_PHASE_READY)
    container = status.containers[0]
    container.runtime_container_name = "onprem-ai-replica-r1-kserve-container"
    container.runtime_container_id = "4f3c" * 16
    container.runtime_image_id = "sha256:" + "ab" * 32
    container.finished_at.FromDatetime(datetime(2026, 9, 28, 7, 0, tzinfo=UTC))
    container.oom_killed = True
    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id="s1", inference_node_id=str(node_id), inference_service_replicas=[status]
        ),
        session_id,
    )
    async with sessions() as session:
        views = await replica_views_by_inference_node_id(session, None, [node_id])
    (view,) = views[node_id].values()
    (served,) = view.containers
    assert served.runtime_container_name == "onprem-ai-replica-r1-kserve-container"
    assert served.runtime_container_id == "4f3c" * 16
    assert served.runtime_image_id == "sha256:" + "ab" * 32
    assert served.finished_at == datetime(2026, 9, 28, 7, 0, tzinfo=UTC)
    assert served.oom_killed is True

    # An older node reports none of them.
    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id="s2",
            inference_node_id=str(node_id),
            inference_service_replicas=[_status(pb.INFERENCE_SERVICE_REPLICA_PHASE_READY)],
        ),
        session_id,
    )
    async with sessions() as session:
        views = await replica_views_by_inference_node_id(session, None, [node_id])
    (view,) = views[node_id].values()
    (served,) = view.containers
    assert served.runtime_container_name is None
    assert served.runtime_container_id is None
    assert served.finished_at is None
    assert served.oom_killed is False
    await engine.dispose()
