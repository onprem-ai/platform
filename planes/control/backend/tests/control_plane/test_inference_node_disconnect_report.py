"""An inference node that disconnects while replicas were running on it leaves a report.

From the support email: a customer sees a node disconnected and its replicas
unreachable. The disconnect writes one error report (expected class: the node connects
again on its own), naming the node, the replicas that were running, the node's own last
report about its connection, and how long it had been silent. The session row carries
the report, so the node's card names it. A node that drops again soon after counts onto
the same report; a node with nothing running, a node replaced by its own newer stream,
and this control-plane backend instance's own shutdown write none.
"""

import asyncio
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime
from pathlib import Path
from unittest.mock import patch

import pytest

from control_plane import management as management_module
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.error_reports.store import list_error_reports
from control_plane.inference_node_liveness import (
    INFERENCE_NODE_CONNECTION_LOST_CODE,
    inference_node_connection_lost_message,
    inference_node_disconnect_cause,
)
from control_plane.inference_nodes import InferenceNodeRegistry, read_inference_nodes
from control_plane.management import InferenceManagementService
from control_plane.models import InferenceNodeSessionRow, ObservedInferenceServiceReplicaStatusRow
from control_plane.package_store import MemoryPackageStore
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from sqlalchemy import select
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_inference_node_gpu_attributes import _control_plane_backend_instance

#: Engineering vocabulary that must never reach an operator (CLAUDE.md).
INTERNAL_VOCABULARY = (
    "management stream",
    "lifecycle manager",
    "grpc",
    "heartbeat",
    "session",
    "reconciler",
)


class _Builder:
    async def build(self, inference_node_id: uuid.UUID, *, force_new_revision: bool = False):
        return pb.DesiredState(inference_node_id=str(inference_node_id), desired_state_revision=1)


class _Context:
    def invocation_metadata(self) -> list[tuple[str, str]]:
        return [("x-forwarded-for", "192.0.2.10")]

    async def abort(self, code, details: str = "") -> None:
        raise AssertionError(f"the stream was aborted ({code}): {details}")


class _Node:
    """One stream of the node: it sends its hello, then closes when the test says so."""

    def __init__(self, inference_node_id: uuid.UUID) -> None:
        self.inference_node_id = inference_node_id
        self.close = asyncio.Event()

    async def messages(self) -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(self.inference_node_id), boot_id="boot-1")
        )
        await self.close.wait()


@pytest.fixture
async def stack(tmp_path: Path):
    engine, sessions = await create_sqlite_sessions(tmp_path / "disconnect.sqlite")

    async def _no_collection(error_report_id: str) -> None:
        del error_report_id

    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_no_collection,
    )
    control_plane_node_id, cp_backend_instance_id = await _control_plane_backend_instance(
        sessions
    )
    with (
        patch.object(management_module.settings, "control_plane_node_id", control_plane_node_id),
        patch.object(management_module.settings, "cp_backend_instance_id", cp_backend_instance_id),
    ):
        yield sessions
    configure_error_reports()
    await engine.dispose()


def _service(sessions) -> InferenceManagementService:
    return InferenceManagementService(
        inference_node_registry=InferenceNodeRegistry(sessions), desired_state_builder=_Builder()
    )


async def _connect_and_close(
    service: InferenceManagementService,
    node: _Node,
    *,
    while_connected=None,
) -> None:
    """One stream: connect, run ``while_connected`` once the hello is answered, close."""
    stream = service.Connect(node.messages(), _Context())
    first = await anext(stream)
    assert first.WhichOneof("payload") == "hello"
    if while_connected is not None:
        await while_connected()
    node.close.set()
    async for _message in stream:
        pass
    node.close.clear()
    await drain_seed_tasks()


async def _add_running_replica(sessions, inference_node_id: uuid.UUID, replica_id: str) -> None:
    async with sessions() as session:
        session.add(
            ObservedInferenceServiceReplicaStatusRow(
                inference_service_replica_id=replica_id,
                inference_node_id=inference_node_id,
                inference_service_id="___probe___-service",
                phase="INFERENCE_SERVICE_REPLICA_PHASE_READY",
                resource_phase="RESOURCE_PHASE_READY",
                status_message="Running",
                gpu_allocations=[],
                port_allocations=[],
                containers=[],
                observed_at=datetime.now(UTC),
            )
        )
        await session.commit()


async def _sessions_of(sessions, inference_node_id: uuid.UUID) -> list[InferenceNodeSessionRow]:
    async with sessions() as session:
        return list(
            (
                await session.scalars(
                    select(InferenceNodeSessionRow)
                    .where(InferenceNodeSessionRow.inference_node_id == inference_node_id)
                    .order_by(InferenceNodeSessionRow.connected_at)
                )
            ).all()
        )


def _assert_operator_language(text: str) -> None:
    lowered = text.lower()
    for term in INTERNAL_VOCABULARY:
        assert term not in lowered, f"{term!r} reached the operator: {text}"


async def test_a_disconnect_with_running_replicas_writes_one_report_per_streak(stack) -> None:
    sessions = stack
    service = _service(sessions)
    node = _Node(uuid.uuid4())

    async def a_replica_runs() -> None:
        await _add_running_replica(sessions, node.inference_node_id, "___probe___-replica-1")

    await _connect_and_close(service, node, while_connected=a_replica_runs)

    async with sessions() as session:
        (report,) = await list_error_reports(session)
        [listed] = await read_inference_nodes(session)
    assert report.error.code == INFERENCE_NODE_CONNECTION_LOST_CODE
    assert report.error.retryable is True
    assert report.involved_object_ids == {"inference_node_id": str(node.inference_node_id)}
    first_line, cause_line = report.error.message.split("\n")
    assert first_line == (
        f"Inference node {listed.display_name} lost its connection to the control plane."
    )
    assert cause_line == "Cause: the node closed the connection"
    _assert_operator_language(report.error.message)
    assert "check the logs" not in report.error.message.lower()
    assert "contact support" not in report.error.message.lower()
    context = report.error.context
    assert "___probe___-replica-1 (inference service ___probe___-service)" in (
        context["running_replicas"]
    )
    assert context["session_end_reason"] == "stream_closed"
    assert float(context["seconds_since_last_message"]) >= 0

    # The session row carries the report, and the node's card names it.
    (ended,) = await _sessions_of(sessions, node.inference_node_id)
    assert ended.end_error_code == INFERENCE_NODE_CONNECTION_LOST_CODE
    assert ended.end_error_report_id == report.error_report_id
    assert listed.last_connection_failure is not None
    assert listed.last_connection_failure.error_report_id == report.error_report_id
    assert listed.last_connection_failure.message.startswith(
        f"Inference node {listed.display_name} lost its connection to the control plane.\nCause:"
    )
    _assert_operator_language(listed.last_connection_failure.message)

    # It drops again right after it came back: the same streak, the same report.
    await _connect_and_close(service, node)
    async with sessions() as session:
        (repeated,) = await list_error_reports(session)
    assert repeated.error_report_id == report.error_report_id
    assert repeated.occurrence_count == 2
    second = (await _sessions_of(sessions, node.inference_node_id))[-1]
    assert second.end_error_report_id == report.error_report_id


async def test_a_disconnect_with_nothing_running_writes_no_report(stack) -> None:
    sessions = stack
    service = _service(sessions)
    node = _Node(uuid.uuid4())

    await _connect_and_close(service, node)

    async with sessions() as session:
        assert await list_error_reports(session) == []
    (ended,) = await _sessions_of(sessions, node.inference_node_id)
    assert ended.end_reason == "stream_closed"
    assert ended.end_error_code is None and ended.end_error_report_id is None


async def test_this_instances_own_shutdown_writes_no_disconnect_report(stack) -> None:
    sessions = stack
    service = _service(sessions)
    node = _Node(uuid.uuid4())

    async def a_replica_runs_and_the_instance_stops() -> None:
        await _add_running_replica(sessions, node.inference_node_id, "___probe___-replica-1")
        service.mark_stopping()

    await _connect_and_close(service, node, while_connected=a_replica_runs_and_the_instance_stops)

    async with sessions() as session:
        assert await list_error_reports(session) == []


def test_the_cause_names_why_the_connection_ended_in_operator_words() -> None:
    silent = inference_node_disconnect_cause("connection_lost", silent_for_seconds=9.4)
    assert silent == (
        "the control plane received nothing from the node for 9 seconds and ended the connection"
    )
    assert inference_node_disconnect_cause("stream_closed", closed_by_inference_node=False) == (
        "the connection was cut before the node closed it (the node stopped or the network "
        "dropped)"
    )
    message = inference_node_connection_lost_message("gpu-07", silent)
    assert message.startswith("Inference node gpu-07 lost its connection to the control plane.\n")
    assert len(message) <= 1000
    for cause in (
        silent,
        inference_node_disconnect_cause("stream_closed", closed_by_inference_node=True),
        inference_node_disconnect_cause("stream_closed"),
    ):
        _assert_operator_language(cause)
