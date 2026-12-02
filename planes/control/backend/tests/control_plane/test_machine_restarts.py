"""A machine that restarts while it starts a model (#355): the streak report that grows
with each restart, the two series the alert rules read, and the Status page's event.

The control plane raises no alert itself: the liveness push writes the machine
restarts of each node's open streak and whether each replica was stopped, and the
rules ``InferenceNodeMachineRestarted`` and ``ModelStoppedAfterMachineRestarts`` read
them, like every other alert."""

import inspect
import json
import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient

from control_plane import inference_nodes, machine_restarts
from control_plane.alertmanager_delivery import AlertmanagerDelivery, configure_alertmanager_delivery
from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.error_reports.store import get_error_report
from control_plane.inference_nodes import InferenceNodeRegistry, read_inference_nodes
from control_plane.machine_restarts import (
    STOPPED_AFTER_MACHINE_RESTARTS_CODE,
    machine_restart_count,
    machine_restart_event_title,
    machine_restart_streak_of,
    open_machine_restart_counts,
)
from control_plane.node_liveness_series import (
    MACHINE_RESTART_STREAK_SERIES,
    REPLICA_RUNNING_SERIES,
    REPLICA_STOPPED_AFTER_MACHINE_RESTARTS_SERIES,
    liveness_payload,
    read_replica_states,
)
from control_plane.service_uptime_timeline import router as timeline_router
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.accounts import operator
from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    add_desired_inference_service,
    inference_node_row,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

STREAK_REPORT_ID = "0198c2f4-1c2d-7abc-8def-0123456789ab"
NEWER_STREAK_REPORT_ID = "0198c2f4-1c2d-7abc-8def-0123456789ac"
REPLICA_ID = "5f0c2c7e-9c0a-4b1c-8d9e-2c3b4a5d6e7f"
LOADING = "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING"


class RefusingDelivery:
    """A notification service that fails the test on any use: the control plane hands
    no alert to it directly."""

    def __getattr__(self, name: str):
        raise AssertionError(f"the control plane used the notification service: {name}")


@pytest.fixture
def refusing_delivery():
    configure_alertmanager_delivery(RefusingDelivery())  # type: ignore[arg-type]
    yield
    configure_alertmanager_delivery(None)


def _streak(*machine_restarted: bool) -> str:
    return json.dumps(
        [
            {
                "found_at": "2026-11-29T10:00:00Z",
                "machine_restarted": restarted,
                "cause": "out of memory: Kernel panic",
                "replicas_starting": [
                    {
                        "inference_service_replica_id": REPLICA_ID,
                        "routing_model_id": "qwen-flash",
                        "spec_fingerprint": "a" * 64,
                        "phase": LOADING,
                    }
                ],
                "a_field_of_a_newer_release": 1,
            }
            for restarted in machine_restarted
        ]
    )


def _streak_report(
    occurrence_count: int,
    message: str,
    *,
    code: str = "inference-node-restarted-out-of-memory",
    machine_restarted: tuple[bool, ...] = (True,),
    error_report_id: str = STREAK_REPORT_ID,
    last_restart_ago: timedelta = timedelta(minutes=1),
) -> pb.ErrorReport:
    error_report = pb.ErrorReport(
        error_report_id=error_report_id,
        plane=pb.ERROR_REPORT_PLANE_INFERENCE_NODE,
        domain="inference-nodes",
        operation="inference node process start",
        error=pb.ErrorDetail(
            code=code,
            message=message,
            retryable=False,
            context={"machine_restart_streak": _streak(*machine_restarted)},
        ),
        involved_object_ids={"inference_service_replica_id": REPLICA_ID},
        event_sequence=occurrence_count,
        occurrence_count=occurrence_count,
        package_state=pb.ERROR_REPORT_PACKAGE_STATE_AVAILABLE,
    )
    last = datetime.now(UTC) - last_restart_ago
    error_report.occurred_at.FromDatetime(last - timedelta(seconds=150 * (occurrence_count - 1)))
    error_report.last_occurred_at.FromDatetime(last)
    return error_report


async def _registry(tmp_path: Path):
    engine, sessions = await create_sqlite_sessions(tmp_path / "machine-restarts.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(
        sessions, inference_node_id, display_name="node-a"
    )
    return engine, sessions, InferenceNodeRegistry(sessions), inference_node_id, session_id


async def _counts(sessions) -> dict[str, int]:
    async with sessions() as session:
        return await open_machine_restart_counts(session, datetime.now(UTC))


def _value_of(text: str, series: str, label: str) -> str | None:
    """The sample value of the one line of ``series`` that carries ``label``."""
    lines = [line for line in text.splitlines() if line.startswith(series + "{") and label in line]
    if not lines:
        return None
    (line,) = lines
    return line.rsplit(" ", 2)[1]


def test_no_direct_alertmanager_post_remains() -> None:
    """The control plane hands Alertmanager only the operator's test notification;
    every alert comes from a rule."""
    assert not hasattr(AlertmanagerDelivery, "post_alert")
    for module in (machine_restarts, inference_nodes):
        source = inspect.getsource(module)
        assert "alertmanager_delivery" not in source, module.__name__
        assert "post_test_alert" not in source, module.__name__


@pytest.mark.asyncio
async def test_the_streak_grows_on_one_report_and_counts_its_machine_restarts(
    tmp_path, refusing_delivery
) -> None:
    engine, sessions, registry, inference_node_id, session_id = await _registry(tmp_path)
    try:
        await registry.record_error_report_from_inference_node(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            error_report=_streak_report(1, "The machine restarted after it ran out of memory."),
        )
        assert await _counts(sessions) == {str(inference_node_id): 1}

        # The second restart of the streak: the node counts it on the same report and
        # rewrites its message and context.
        await registry.record_error_report_from_inference_node(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            error_report=_streak_report(
                2,
                "The machine restarted 2 times in a row (first ..., last ...).",
                machine_restarted=(True, True),
            ),
        )
        async with sessions() as session:
            report = await get_error_report(session, STREAK_REPORT_ID)
        assert report.occurrence_count == 2
        assert report.error.message.startswith("The machine restarted 2 times in a row")
        assert len(machine_restart_streak_of(dict(report.error.context))) == 2
        assert await _counts(sessions) == {str(inference_node_id): 2}
    finally:
        await engine.dispose()


@pytest.mark.asyncio
async def test_a_stop_of_the_process_alone_counts_no_machine_restart(
    tmp_path, refusing_delivery
) -> None:
    engine, sessions, registry, inference_node_id, session_id = await _registry(tmp_path)
    try:
        await registry.record_error_report_from_inference_node(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            error_report=_streak_report(
                1,
                "The inference node stopped without shutting down cleanly.",
                code="unclean-shutdown",
                machine_restarted=(False,),
            ),
        )
        assert await _counts(sessions) == {str(inference_node_id): 0}
    finally:
        await engine.dispose()


@pytest.mark.asyncio
async def test_a_streak_ends_an_hour_after_its_last_restart(tmp_path) -> None:
    engine, sessions, registry, inference_node_id, session_id = await _registry(tmp_path)
    try:
        await registry.record_error_report_from_inference_node(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            error_report=_streak_report(
                3,
                "The machine restarted 3 times in a row.",
                machine_restarted=(True, True, True),
                last_restart_ago=timedelta(minutes=61),
            ),
        )
        assert await _counts(sessions) == {}
    finally:
        await engine.dispose()


@pytest.mark.asyncio
async def test_a_newer_streak_replaces_the_one_before(tmp_path) -> None:
    engine, sessions, registry, inference_node_id, session_id = await _registry(tmp_path)
    try:
        await registry.record_error_report_from_inference_node(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            error_report=_streak_report(
                3,
                "The machine restarted 3 times in a row.",
                machine_restarted=(True, True, True),
                last_restart_ago=timedelta(minutes=20),
            ),
        )
        await registry.record_error_report_from_inference_node(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            error_report=_streak_report(
                1,
                "The machine restarted after it ran out of memory.",
                error_report_id=NEWER_STREAK_REPORT_ID,
                last_restart_ago=timedelta(minutes=2),
            ),
        )
        assert await _counts(sessions) == {str(inference_node_id): 1}
    finally:
        await engine.dispose()


def test_the_count_claims_no_restart_the_report_does_not_state() -> None:
    restarts = machine_restart_streak_of({"machine_restart_streak": _streak(True, False, True)})
    assert machine_restart_count("unclean-shutdown", 3, restarts) == 2
    # A context this release cannot read: an out-of-memory restart is one restart,
    # an unclean stop none.
    assert machine_restart_count("inference-node-restarted-out-of-memory", 4, []) == 1
    assert machine_restart_count("unclean-shutdown", 4, []) == 0


@pytest.mark.asyncio
async def test_the_streak_series_is_written_for_every_node_whatever_its_connection(
    tmp_path,
) -> None:
    """A restarting machine is not connected; the streak stays written, and a node
    without an open streak writes 0."""
    engine, sessions, registry, inference_node_id, session_id = await _registry(tmp_path)
    quiet_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(quiet_node_id))  # no session: lost
        await session.commit()
    try:
        await registry.record_error_report_from_inference_node(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            error_report=_streak_report(
                2, "The machine restarted 2 times.", machine_restarted=(True, True)
            ),
        )
        async with sessions() as session:
            nodes = await read_inference_nodes(session)
        lost = [
            node.model_copy(update={"connection_status": "lost"})
            if node.inference_node_id == inference_node_id
            else node
            for node in nodes
        ]
        text = liveness_payload(
            lost, datetime.now(UTC), [], machine_restart_counts=await _counts(sessions)
        ).decode()
    finally:
        await engine.dispose()
    assert _value_of(text, MACHINE_RESTART_STREAK_SERIES, str(inference_node_id)) == "2"
    assert _value_of(text, MACHINE_RESTART_STREAK_SERIES, 'display_name="node-a"') == "2"
    assert _value_of(text, MACHINE_RESTART_STREAK_SERIES, str(quiet_node_id)) == "0"


def _replica_status(phase: int, error_code: str | None = None) -> pb.InferenceServiceReplicaStatus:
    status = pb.InferenceServiceReplicaStatus(
        inference_service_replica_id=REPLICA_ID,
        phase=phase,
        status_message="",
    )
    if error_code is not None:
        status.error.CopyFrom(
            pb.ErrorDetail(
                code=error_code, message="Stopped after repeated machine restarts.\nCause: ..."
            )
        )
    return status


async def _stopped_series(sessions, registry, inference_node_id, session_id, status):
    """Report ``status`` for the replica in a snapshot, then the payload's stopped and
    running values for it."""
    await registry.record_snapshot(
        pb.NodeSnapshot(
            snapshot_id=str(uuid.uuid4()),
            inference_node_id=str(inference_node_id),
            inference_service_replicas=[status],
        ),
        session_id,
    )
    async with sessions() as session:
        nodes = await read_inference_nodes(session)
        read_at = datetime.now(UTC)
        replicas = await read_replica_states(session, read_at)
    text = liveness_payload(nodes, read_at, replicas).decode()
    label = f'inference_service_replica_id="{REPLICA_ID}"'
    return (
        _value_of(text, REPLICA_STOPPED_AFTER_MACHINE_RESTARTS_SERIES, label),
        text,
    )


@pytest.mark.asyncio
async def test_the_stopped_series_follows_the_replica_from_stop_to_restart(tmp_path) -> None:
    engine, sessions, registry, inference_node_id, session_id = await _registry(tmp_path)
    async with sessions() as session:
        service, _replica = await add_desired_inference_service(
            session,
            inference_node_id,
            routing_model_id="qwen-flash",
            inference_service_replica_id=REPLICA_ID,
        )
        inference_service_id = service.inference_service_id
        await session.commit()
    try:
        # Loading: not stopped.
        stopped, _text = await _stopped_series(
            sessions,
            registry,
            inference_node_id,
            session_id,
            _replica_status(pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING),
        )
        assert stopped == "0"

        # The node stopped it after three machine restarts.
        stopped, text = await _stopped_series(
            sessions,
            registry,
            inference_node_id,
            session_id,
            _replica_status(
                pb.INFERENCE_SERVICE_REPLICA_PHASE_FAILED, STOPPED_AFTER_MACHINE_RESTARTS_CODE
            ),
        )
        assert stopped == "1"
        (line,) = [
            line
            for line in text.splitlines()
            if line.startswith(REPLICA_STOPPED_AFTER_MACHINE_RESTARTS_SERIES + "{")
        ]
        # The labels of the replica liveness series, exactly.
        (running,) = [
            line for line in text.splitlines() if line.startswith(REPLICA_RUNNING_SERIES + "{")
        ]
        assert line.split("{", 1)[1].split("}", 1)[0] == running.split("{", 1)[1].split("}", 1)[0]
        assert f'inference_service_id="{inference_service_id}"' in line
        assert 'routing_model_id="qwen-flash"' in line
        assert 'display_name="node-a"' in line

        # Another failure of the same replica is not this stop.
        stopped, _text = await _stopped_series(
            sessions,
            registry,
            inference_node_id,
            session_id,
            _replica_status(pb.INFERENCE_SERVICE_REPLICA_PHASE_FAILED, "container-exited"),
        )
        assert stopped == "0"

        # The operator restarted it: the node starts it again.
        stopped, _text = await _stopped_series(
            sessions,
            registry,
            inference_node_id,
            session_id,
            _replica_status(pb.INFERENCE_SERVICE_REPLICA_PHASE_PENDING),
        )
        assert stopped == "0"
    finally:
        await engine.dispose()


@pytest.mark.asyncio
async def test_a_stopped_replica_stays_written_while_its_node_is_lost(tmp_path) -> None:
    engine, sessions, registry, inference_node_id, session_id = await _registry(tmp_path)
    async with sessions() as session:
        await add_desired_inference_service(
            session, inference_node_id, inference_service_replica_id=REPLICA_ID
        )
        await session.commit()
    try:
        await registry.record_snapshot(
            pb.NodeSnapshot(
                snapshot_id="s1",
                inference_node_id=str(inference_node_id),
                inference_service_replicas=[
                    _replica_status(
                        pb.INFERENCE_SERVICE_REPLICA_PHASE_FAILED,
                        STOPPED_AFTER_MACHINE_RESTARTS_CODE,
                    )
                ],
            ),
            session_id,
        )
        async with sessions() as session:
            nodes = [
                node.model_copy(update={"connection_status": "lost"})
                for node in await read_inference_nodes(session)
            ]
            read_at = datetime.now(UTC)
            replicas = await read_replica_states(session, read_at)
    finally:
        await engine.dispose()
    text = liveness_payload(nodes, read_at, replicas).decode()
    label = f'inference_service_replica_id="{REPLICA_ID}"'
    assert _value_of(text, REPLICA_STOPPED_AFTER_MACHINE_RESTARTS_SERIES, label) == "1"
    # The run state is a statement about now, written only for a node the control
    # plane hears from.
    assert _value_of(text, REPLICA_RUNNING_SERIES, label) is None


@pytest.mark.asyncio
async def test_a_redeployed_replica_writes_no_stop(tmp_path) -> None:
    """A deploy again is a new replica id: the stopped replica's row is gone, and the
    new one is not stopped."""
    engine, sessions, registry, inference_node_id, session_id = await _registry(tmp_path)
    new_replica_id = str(uuid.uuid4())
    async with sessions() as session:
        await add_desired_inference_service(
            session, inference_node_id, inference_service_replica_id=new_replica_id
        )
        await session.commit()
    try:
        status = _replica_status(pb.INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING)
        status.inference_service_replica_id = new_replica_id
        await registry.record_snapshot(
            pb.NodeSnapshot(
                snapshot_id="s1",
                inference_node_id=str(inference_node_id),
                inference_service_replicas=[status],
            ),
            session_id,
        )
        async with sessions() as session:
            nodes = await read_inference_nodes(session)
            read_at = datetime.now(UTC)
            replicas = await read_replica_states(session, read_at)
    finally:
        await engine.dispose()
    text = liveness_payload(nodes, read_at, replicas).decode()
    assert (
        _value_of(
            text,
            REPLICA_STOPPED_AFTER_MACHINE_RESTARTS_SERIES,
            f'inference_service_replica_id="{new_replica_id}"',
        )
        == "0"
    )
    assert _value_of(
        text,
        REPLICA_STOPPED_AFTER_MACHINE_RESTARTS_SERIES,
        f'inference_service_replica_id="{REPLICA_ID}"',
    ) is None


def test_the_title_counts_the_restarts_and_names_the_model() -> None:
    deaths = machine_restart_streak_of({"machine_restart_streak": _streak(True, True, True)})
    assert (
        machine_restart_event_title("unclean-shutdown", 3, deaths)
        == "Machine restarted ×3 while loading qwen-flash"
    )
    assert machine_restart_event_title("unclean-shutdown", 1, []) == (
        "Inference node stopped uncleanly"
    )
    # A context this release cannot read claims no machine restart.
    assert machine_restart_streak_of({"machine_restart_streak": "not json"}) == []


@pytest.mark.asyncio
async def test_the_streak_is_on_the_inference_nodes_lane_with_its_count_and_report(
    tmp_path,
) -> None:
    from tests.control_plane.test_service_uptime_timeline import FakeVictoriaMetrics

    engine, sessions, registry, inference_node_id, session_id = await _registry(tmp_path)
    for count in (1, 2, 3):
        await registry.record_error_report_from_inference_node(
            inference_node_id=inference_node_id,
            inference_node_session_id=session_id,
            error_report=_streak_report(
                count, f"The machine restarted {count} times", machine_restarted=(True,) * count
            ),
        )
    application = FastAPI()
    application.include_router(timeline_router)
    application.dependency_overrides[require_user] = lambda: operator()
    application.state.victoria_metrics_queries = FakeVictoriaMetrics()

    async def override_session():
        async with sessions() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    try:
        async with AsyncClient(
            transport=ASGITransport(app=application), base_url="http://test"
        ) as client:
            payload = (
                await client.get("/api/v1/service-uptime/timeline", params={"days": 1})
            ).json()
    finally:
        await engine.dispose()
    [event] = [event for event in payload["events"] if event["lane_ids"] == ["inference-nodes"]]
    assert event["title"] == "Machine restarted ×3 while loading qwen-flash"
    assert event["severity"] == "critical"
    assert event["error_report_id"] == STREAK_REPORT_ID
    assert event["inference_node_display_name"] == "node-a"
    assert event["message"] == "The machine restarted 3 times"
