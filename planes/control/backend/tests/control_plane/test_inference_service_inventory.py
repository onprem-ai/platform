"""The inventory payload: what the operator asked for, merged with what the node reports.

PostgreSQL supplies the desired replica, its artifacts, and the phase; Redis supplies the
progress percent, the ticking status line, and the measured VRAM. During a Redis outage
the phases stay and the progress goes blank, which is what this test pins down.
"""

import uuid
from datetime import UTC, datetime, timedelta

import pytest
from redis.exceptions import ConnectionError as RedisConnectionError
from sqlalchemy import select as sa_select

from control_plane.inference_service_inventory import (
    InferenceServiceInventorySnapshot,
    build_inference_service_inventory,
)
from control_plane.models import (
    DesiredInferenceServiceReplicaRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
    ObservedInferenceServiceReplicaEventRow,
    ObservedInferenceServiceReplicaStatusRow,
)
from control_plane.victoria_metrics import (
    configure_process_victoria_metrics_queries,
    process_victoria_metrics_queries,
)
from tests.control_plane.smoke_test_series_fake import (
    FakeCheck,
    FakeClientTraffic,
    FakeSmokeTestMetricsStore,
)
from control_plane.observed_progress import (
    InferenceNodeObservedProgressCache,
    InferenceServiceReplicaProgressSnapshot,
    ReplicaGpuMeasurement,
    TransferProgressSnapshot,
)

from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    add_desired_inference_service,
    inference_node_row,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.observed_progress_test_support import FakeRedis


async def _deployed(tmp_path, name: str):
    engine, sessions = await create_sqlite_sessions(tmp_path / name)
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        service, replica = await add_desired_inference_service(
            session, inference_node_id, requested_at=datetime(2026, 9, 6, 9, tzinfo=UTC)
        )
        await session.commit()
    return engine, sessions, inference_node_id, service, replica


@pytest.mark.asyncio
async def test_a_replica_the_node_has_not_reported_yet_is_pending_with_no_progress(
    tmp_path,
) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "pending.sqlite"
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    assert isinstance(snapshot, InferenceServiceInventorySnapshot)
    node = snapshot.inference_nodes_by_id[str(inference_node_id)]
    assert node.display_name == "gpu-1"
    assert node.connection_status == "connected"
    assert node.execution_class == "EXECUTION_CLASS_CONTAINER"
    view = node.inference_service_replicas_by_id[replica.inference_service_replica_id]
    assert view.inference_service_id == service.inference_service_id
    # The deploy profile by its pair: the catalog it was read from and its id there.
    assert view.model_catalog_id == "onprem-ai"
    assert view.deploy_profile_path == "rtx6k/model-a"
    assert view.phase == "INFERENCE_SERVICE_REPLICA_PHASE_PENDING"
    assert view.progress_percent is None
    assert view.status_message == ""
    assert view.model_weight_directories == ["onprem-ai/org--Model-A--model"]
    assert view.model_image_ids == ["vllm/vllm-openai:v0.19.1-cu130"]
    # Nothing measured yet, but the operator still sees where it runs and on which GPU:
    # a replica whose node has not reported cannot be a blank row.
    assert view.inference_node_id == str(inference_node_id)
    assert [allocation.gpu_uuid for allocation in view.desired_gpu_allocations] == [
        "GPU-1729481e"
    ]
    assert view.gpu_allocations == []
    assert view.observed_at is None
    assert view.error is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_replica_names_the_catalog_its_profile_came_from_whatever_its_source(
    tmp_path,
) -> None:
    """A deploy profile path is unique only within its catalog: a service deployed from a
    catalog other than the default one -- one pushed to this control plane, or one read
    from git -- carries that catalog's id, so the page can link the profile it ran."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "pushed.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        _, replica = await add_desired_inference_service(
            session,
            inference_node_id,
            model_catalog_id="___probe___-pushed-catalog",
            requested_at=datetime(2026, 9, 6, 9, tzinfo=UTC),
        )
        await session.commit()
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = snapshot.inference_nodes_by_id[str(inference_node_id)].inference_service_replicas_by_id[
        replica.inference_service_replica_id
    ]
    assert view.model_catalog_id == "___probe___-pushed-catalog"
    assert view.deploy_profile_path == "rtx6k/model-a"
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_observed_row_and_the_cached_progress_are_merged(tmp_path) -> None:
    engine, sessions, inference_node_id, _service, replica = await _deployed(
        tmp_path, "merged.sqlite"
    )
    observed_at = datetime(2026, 9, 6, 10, tzinfo=UTC)
    async with sessions() as session:
        session.add(
            ObservedInferenceServiceReplicaStatusRow(
                inference_service_replica_id=replica.inference_service_replica_id,
                inference_node_id=inference_node_id,
                inference_service_id=replica.inference_service_id,
                phase="INFERENCE_SERVICE_REPLICA_PHASE_READY",
                resource_phase="RESOURCE_PHASE_READY",
                status_message="Running",
                gpu_allocations=[{"gpu_uuid": "GPU-1729481e"}],
                port_allocations=[
                    {
                        "container_port": 8080,
                        "host_port": 41234,
                        "host_address": "127.0.0.1",
                        "protocol": "TRANSPORT_PROTOCOL_TCP",
                        "exposure": "INGRESS_EXPOSURE_GATEWAY",
                        "container_name": "kserve-container",
                    }
                ],
                inference_gateway_route_phase="INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE",
                inference_gateway_session_id="gateway-session-1",
                inference_gateway_route_changed_at=datetime(2026, 9, 6, 10, 1, tzinfo=UTC),
                containers=[
                    {
                        "name": "kserve-container",
                        "state": "CONTAINER_STATE_RUNNING",
                        "health": "CONTAINER_HEALTH_HEALTHY",
                        "exit_code": 0,
                        "restart_count": 0,
                        "started_at": "2026-09-06T09:59:00+00:00",
                        "status_message": "running",
                        "model_image_id": "registry.example/vllm-openai:v1",
                    },
                    {
                        "name": "sidecar",
                        "state": "CONTAINER_STATE_RUNNING",
                        "health": "CONTAINER_HEALTH_UNSPECIFIED",
                        "exit_code": 0,
                        "restart_count": 0,
                        "started_at": None,
                        "status_message": "running",
                        "model_image_id": None,
                    },
                ],
                error=None,
                observed_at=observed_at,
            )
        )
        await session.commit()
    progress_cache = InferenceNodeObservedProgressCache(FakeRedis())
    await progress_cache.store_replica_progress(
        inference_node_id,
        InferenceServiceReplicaProgressSnapshot(
            inference_service_replica_id=replica.inference_service_replica_id,
            # A ready replica: the node reports 0, "no progress to show".
            progress_percent=0,
            status_message="Running (12m)",
            gpu_measurements_by_uuid={
                "GPU-1729481e": ReplicaGpuMeasurement(
                    vram_used_bytes=71 << 30,
                    vram_used_by_other_processes_bytes=2 << 30,
                    sm_utilization_percent=47.5,
                    memory_bandwidth_utilization_percent=23.0,
                    encoder_utilization_percent=5.0,
                    decoder_utilization_percent=2.0,
                )
            },
            observed_at="2026-09-06T10:12:00+00:00",
        ),
    )

    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session, progress_cache)
    view = snapshot.inference_nodes_by_id[str(inference_node_id)].inference_service_replicas_by_id[
        replica.inference_service_replica_id
    ]
    assert view.phase == "INFERENCE_SERVICE_REPLICA_PHASE_READY"
    # Never a 0% bar for a model that serves: no progress to show is None.
    assert view.progress_percent is None
    assert view.status_message == "Running (12m)"
    assert view.observed_at == observed_at
    (gpu_allocation,) = view.gpu_allocations
    assert gpu_allocation.gpu_uuid == "GPU-1729481e"
    # The panel line is per replica: this replica's own attributed share,
    # the per-GPU other-processes residual, and its utilization samples.
    assert gpu_allocation.vram_used_bytes == 71 << 30
    assert gpu_allocation.vram_used_by_other_processes_bytes == 2 << 30
    assert gpu_allocation.sm_utilization_percent == 47.5
    assert gpu_allocation.memory_bandwidth_utilization_percent == 23.0
    assert gpu_allocation.encoder_utilization_percent == 5.0
    assert gpu_allocation.decoder_utilization_percent == 2.0
    (port_allocation,) = view.port_allocations
    assert port_allocation.host_port == 41234
    assert view.inference_gateway_route is not None
    assert view.inference_gateway_route.phase == "INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE"
    container, sidecar = view.containers
    assert container.state == "CONTAINER_STATE_RUNNING"
    assert container.health == "CONTAINER_HEALTH_HEALTHY"
    # Each container carries its own facts, joined by name on the control plane: its
    # image, and exactly the ports it publishes -- the sidecar publishes none.
    assert container.model_image_id == "registry.example/vllm-openai:v1"
    assert [port.host_port for port in container.port_allocations] == [41234]
    assert sidecar.model_image_id is None
    assert sidecar.port_allocations == []
    # Every port is on its container, so none is left over.
    assert view.port_allocations_without_container == []
    # Enum names travel; the frontend owns the one function that labels them.
    payload = snapshot.model_dump(mode="json")
    assert payload["inference_nodes_by_id"][str(inference_node_id)][
        "inference_service_replicas_by_id"
    ][replica.inference_service_replica_id]["phase"] == "INFERENCE_SERVICE_REPLICA_PHASE_READY"
    await engine.dispose()


@pytest.mark.asyncio
async def test_during_a_redis_outage_phases_stay_and_progress_goes_blank(tmp_path) -> None:
    engine, sessions, inference_node_id, _service, replica = await _deployed(
        tmp_path, "outage.sqlite"
    )
    async with sessions() as session:
        session.add(
            ObservedInferenceServiceReplicaStatusRow(
                inference_service_replica_id=replica.inference_service_replica_id,
                inference_node_id=inference_node_id,
                inference_service_id=replica.inference_service_id,
                phase="INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING",
                resource_phase=None,
                status_message="Loading model",
                gpu_allocations=[{"gpu_uuid": "GPU-1729481e"}],
                port_allocations=[],
                containers=[],
                error=None,
                observed_at=datetime(2026, 9, 6, 10, tzinfo=UTC),
            )
        )
        await session.commit()
    unavailable = InferenceNodeObservedProgressCache(
        FakeRedis(fail_with=RedisConnectionError("Connection refused connecting to redis:6379"))
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session, unavailable)
    view = snapshot.inference_nodes_by_id[str(inference_node_id)].inference_service_replicas_by_id[
        replica.inference_service_replica_id
    ]
    assert view.phase == "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING"
    assert view.status_message == "Loading model"
    assert view.progress_percent is None
    assert view.gpu_allocations[0].vram_used_bytes == 0

    # With the cache back, the node's figure on the way to READY is the answer.
    cache = InferenceNodeObservedProgressCache(FakeRedis())
    await cache.store_replica_progress(
        inference_node_id,
        InferenceServiceReplicaProgressSnapshot(
            inference_service_replica_id=replica.inference_service_replica_id,
            progress_percent=60,
            status_message="Loading model (2 m)",
            gpu_measurements_by_uuid={},
            observed_at="2026-09-06T10:01:00+00:00",
        ),
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session, cache)
    view = snapshot.inference_nodes_by_id[str(inference_node_id)].inference_service_replicas_by_id[
        replica.inference_service_replica_id
    ]
    assert view.progress_percent == 60
    await engine.dispose()


async def _ready_with_route(
    sessions,
    inference_node_id: uuid.UUID,
    replica,
    *,
    gateway_connection_phase: str = "CONNECTION_PHASE_CONNECTED",
    observed_at: datetime | None = None,
) -> None:
    """Every stored fact green: a READY replica, a ROUTABLE route, and a node whose
    stored connection to the API gateway says connected -- the state a node that
    stopped reporting keeps forever, so the verdict tests read it deliberately."""
    async with sessions() as session:
        session.add(
            ObservedInferenceServiceReplicaStatusRow(
                inference_service_replica_id=replica.inference_service_replica_id,
                inference_node_id=inference_node_id,
                inference_service_id=replica.inference_service_id,
                phase="INFERENCE_SERVICE_REPLICA_PHASE_READY",
                resource_phase="RESOURCE_PHASE_READY",
                status_message="Running",
                gpu_allocations=[],
                port_allocations=[],
                inference_gateway_route_phase="INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE",
                inference_gateway_session_id="gateway-session-1",
                inference_gateway_route_changed_at=datetime(2026, 9, 6, 10, 1, tzinfo=UTC),
                containers=[],
                error=None,
                observed_at=observed_at or datetime.now(UTC),
            )
        )
        node_row = await session.get(InferenceNodeRow, inference_node_id)
        assert node_row is not None
        node_row.inference_gateway_connection = {
            "phase": gateway_connection_phase,
            "endpoint": "grpcs://127.0.0.1:8451",
            "error": None,
        }
        await session.commit()


@pytest.fixture(autouse=True)
def smoke_test_store():
    """The process's metrics store the replica stage reads the test requests from."""
    store = FakeSmokeTestMetricsStore()
    configure_process_victoria_metrics_queries(store)  # type: ignore[arg-type]
    try:
        yield store
    finally:
        configure_process_victoria_metrics_queries(None)


async def _smoke_check(
    _sessions,
    *,
    routing_model_id: str,
    inference_service_id,
    ok: bool,
    checked_at: datetime,
) -> None:
    store = process_victoria_metrics_queries()
    assert isinstance(store, FakeSmokeTestMetricsStore)
    store.add(
        FakeCheck(
            checked_at=checked_at,
            ok=ok,
            routing_model_id=routing_model_id,
            inference_service_id=str(inference_service_id),
        )
    )


def _view_of(snapshot: InferenceServiceInventorySnapshot, inference_node_id, replica):
    return snapshot.inference_nodes_by_id[str(inference_node_id)].inference_service_replicas_by_id[
        replica.inference_service_replica_id
    ]


@pytest.mark.asyncio
async def test_a_ready_replica_whose_service_passed_its_test_request_is_serving(tmp_path) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-serving.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    await _smoke_check(
        sessions,
        routing_model_id="model-a",
        inference_service_id=service.inference_service_id,
        ok=True,
        checked_at=datetime.now(UTC),
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "SERVING"
    assert view.serving is True
    assert view.deploy_stage_reason is None
    model = snapshot.routing_models_by_id["model-a"]
    assert model.availability == "SERVING"
    assert model.availability_reason is None
    assert (model.serving_replica_count, model.counted_replica_count, model.replica_count) == (
        1,
        1,
        1,
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_node_not_heard_from_makes_a_ready_replica_unavailable(tmp_path) -> None:
    # The phantom scenario: every stored fact green, the node's row alive in the
    # database, and no session at all -- nothing will ever update those facts again.
    engine, sessions = await create_sqlite_sessions(tmp_path / "stage-lost.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id))
        await session.flush()
        service, replica = await add_desired_inference_service(
            session, inference_node_id, requested_at=datetime(2026, 9, 6, 9, tzinfo=UTC)
        )
        await session.commit()
    await _ready_with_route(sessions, inference_node_id, replica)
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.phase == "INFERENCE_SERVICE_REPLICA_PHASE_READY"
    assert view.deploy_stage == "UNAVAILABLE"
    assert view.serving is False
    assert view.deploy_stage_reason == "The inference node has never been heard from"
    model = snapshot.routing_models_by_id["model-a"]
    assert model.availability == "NOT_SERVING"
    # A node never heard from is lost: the undeploy removes the record.
    assert model.inference_node_lost is True
    await engine.dispose()


@pytest.mark.asyncio
async def test_one_failed_test_request_keeps_the_replica_serving_and_the_model_degraded(
    tmp_path,
) -> None:
    """One failed check is not an outage: the replica keeps serving with the failure in
    its reason, and the model shows Degraded until it is sure either way."""
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-test-failed-once.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    await _smoke_check(
        sessions,
        routing_model_id="model-a",
        inference_service_id=service.inference_service_id,
        ok=False,
        checked_at=datetime.now(UTC),
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "SERVING"
    assert view.serving is True
    assert view.deploy_stage_reason is not None
    assert view.deploy_stage_reason.startswith(
        "Serving, but the newest test request through the API gateway failed (HTTP 503) "
        "(1 of 3 in a row before it counts as unavailable)"
    )
    model = snapshot.routing_models_by_id["model-a"]
    assert model.availability == "DEGRADED"
    assert model.availability_reason is not None
    assert "newest test request through the API gateway failed" in model.availability_reason
    await engine.dispose()


@pytest.mark.asyncio
async def test_three_failed_test_requests_with_no_client_answer_make_it_unavailable(
    tmp_path, smoke_test_store
) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-test-failed-thrice.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    now = datetime.now(UTC)
    for minute in (3, 2, 1):
        await _smoke_check(
            sessions,
            routing_model_id="model-a",
            inference_service_id=service.inference_service_id,
            ok=False,
            checked_at=now - timedelta(minutes=minute) + timedelta(seconds=30),
        )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "UNAVAILABLE"
    assert view.serving is False
    assert view.deploy_stage_reason is not None
    assert view.deploy_stage_reason.startswith(
        "The last 3 test requests through the API gateway failed (HTTP 503), and no "
        "client got an answer from this replica in that time"
    )
    assert snapshot.routing_models_by_id["model-a"].availability == "NOT_SERVING"
    await engine.dispose()


@pytest.mark.asyncio
async def test_failed_test_requests_with_client_answers_stay_serving(
    tmp_path, smoke_test_store
) -> None:
    """Two failures, then clients get answers from the replica: client 2xx answers are
    evidence that it serves, so three failures in a row do not make it unavailable."""
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-test-failed-clients-served.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    now = datetime.now(UTC)
    for minute in (3, 2, 1):
        await _smoke_check(
            sessions,
            routing_model_id="model-a",
            inference_service_id=service.inference_service_id,
            ok=False,
            checked_at=now - timedelta(minutes=minute) + timedelta(seconds=30),
        )
    smoke_test_store.traffic.append(
        FakeClientTraffic(
            routing_model_id="model-a",
            inference_service_replica_id=replica.inference_service_replica_id,
            successful_responses=40,
        )
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "SERVING"
    assert view.deploy_stage_reason is not None
    assert "clients still get answers from this replica" in view.deploy_stage_reason
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_test_request_turned_away_for_load_while_clients_are_served_is_saturated(
    tmp_path, smoke_test_store
) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-saturated.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    smoke_test_store.add(
        FakeCheck(
            checked_at=datetime.now(UTC),
            ok=False,
            routing_model_id="model-a",
            inference_service_id=str(service.inference_service_id),
            reason="concurrency_budget",
        )
    )
    smoke_test_store.traffic.append(
        FakeClientTraffic(
            routing_model_id="model-a",
            inference_service_replica_id=replica.inference_service_replica_id,
            successful_responses=120,
        )
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "SATURATED"
    # A saturated replica serves.
    assert view.serving is True
    assert view.deploy_stage_reason is not None
    assert view.deploy_stage_reason.startswith("Serving clients at its capacity")
    model = snapshot.routing_models_by_id["model-a"]
    assert model.availability == "SATURATED"
    assert model.serving_replica_count == 1
    await engine.dispose()


@pytest.mark.asyncio
async def test_clients_turned_away_for_load_while_others_are_served_saturate_the_model(
    tmp_path, smoke_test_store
) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "model-saturated.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    await _smoke_check(
        sessions,
        routing_model_id="model-a",
        inference_service_id=service.inference_service_id,
        ok=True,
        checked_at=datetime.now(UTC),
    )
    smoke_test_store.traffic.append(
        FakeClientTraffic(
            routing_model_id="model-a",
            inference_service_replica_id=replica.inference_service_replica_id,
            successful_responses=95,
            load_rejections=5,
        )
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    assert _view_of(snapshot, inference_node_id, replica).deploy_stage == "SERVING"
    model = snapshot.routing_models_by_id["model-a"]
    assert model.availability == "SATURATED"
    assert model.availability_reason == (
        "Serving clients at its capacity: 5 client requests (5%) were turned away for "
        "load in the last 5 minutes, while 95 got answers. Add replicas, or send fewer "
        "requests at once"
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_unreadable_client_traffic_is_unknown_never_a_gate(
    tmp_path, smoke_test_store
) -> None:
    """The traffic read fails: no saturation is claimed, and the failure streak alone
    decides, as before the traffic was read at all."""
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "traffic-unreadable.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    smoke_test_store.add(
        FakeCheck(
            checked_at=datetime.now(UTC),
            ok=False,
            routing_model_id="model-a",
            inference_service_id=str(service.inference_service_id),
            reason="concurrency_budget",
        )
    )
    smoke_test_store.traffic_error = RuntimeError("VictoriaMetrics answered HTTP 503: overloaded")
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "SERVING"
    assert snapshot.routing_models_by_id["model-a"].availability == "DEGRADED"
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_test_request_past_the_freshness_bound_is_unknown_not_failed(tmp_path) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-stale-test.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    await _smoke_check(
        sessions,
        routing_model_id="model-a",
        inference_service_id=service.inference_service_id,
        ok=False,
        checked_at=datetime.now(UTC) - timedelta(minutes=10),
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    # Unknown is not failed: a runner gap must not mark every model at once, and the
    # node's own liveness is the lease's job to say.
    assert view.deploy_stage == "SERVING"
    assert view.deploy_stage_reason is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_recently_disconnected_node_makes_a_ready_replica_unavailable(tmp_path) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-disconnected.sqlite"
    )
    async with sessions() as session:
        session_row = (
            await session.scalars(
                sa_select(InferenceNodeSessionRow).where(
                    InferenceNodeSessionRow.inference_node_id == inference_node_id
                )
            )
        ).first()
        assert session_row is not None
        now = datetime.now(UTC)
        session_row.ended_at = now
        session_row.end_reason = "stream_closed"
        session_row.lease_renewed_at = now
        await session.commit()
    await _ready_with_route(sessions, inference_node_id, replica)
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "UNAVAILABLE"
    assert view.deploy_stage_reason is not None
    assert view.deploy_stage_reason.startswith(
        "The inference node's connection to the control plane is down"
    )
    # Disconnected is not lost: the undeploy still waits for the node.
    assert snapshot.routing_models_by_id["model-a"].inference_node_lost is False
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_connected_node_that_stopped_reporting_makes_a_ready_replica_unavailable(
    tmp_path,
) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-stale-report.sqlite"
    )
    # The report is old: the node's session lease is live and its test request
    # passes, but its reporting loop went silent.
    await _ready_with_route(
        sessions, inference_node_id, replica, observed_at=datetime.now(UTC) - timedelta(minutes=10)
    )
    await _smoke_check(
        sessions,
        routing_model_id="model-a",
        inference_service_id=service.inference_service_id,
        ok=True,
        checked_at=datetime.now(UTC),
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "UNAVAILABLE"
    assert view.deploy_stage_reason is not None
    assert view.deploy_stage_reason.startswith(
        "The inference node is connected but has not reported this replica since "
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_report_inside_the_freshness_bound_stays_serving(tmp_path) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-fresh-report.sqlite"
    )
    # One snapshot interval old: inside the bound (three intervals), the
    # cadence's own jitter, never an unavailable replica.
    await _ready_with_route(
        sessions, inference_node_id, replica,
        observed_at=datetime.now(UTC) - timedelta(seconds=30),
    )
    await _smoke_check(
        sessions,
        routing_model_id="model-a",
        inference_service_id=service.inference_service_id,
        ok=True,
        checked_at=datetime.now(UTC),
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "SERVING"
    await engine.dispose()


async def _observed(
    sessions,
    inference_node_id: uuid.UUID,
    replica,
    *,
    phase: str,
    status_message: str = "",
) -> None:
    async with sessions() as session:
        session.add(
            ObservedInferenceServiceReplicaStatusRow(
                inference_service_replica_id=replica.inference_service_replica_id,
                inference_node_id=inference_node_id,
                inference_service_id=replica.inference_service_id,
                phase=phase,
                resource_phase=None,
                status_message=status_message,
                gpu_allocations=[],
                port_allocations=[],
                containers=[],
                error=None,
                observed_at=datetime.now(UTC),
            )
        )
        await session.commit()


async def _became_ready_at(sessions, inference_node_id, replica, moment: datetime) -> None:
    async with sessions() as session:
        session.add(
            ObservedInferenceServiceReplicaEventRow(
                event_id=str(uuid.uuid4()),
                inference_node_id=inference_node_id,
                inference_service_replica_id=replica.inference_service_replica_id,
                event_sequence=1,
                desired_state_revision=1,
                spec_fingerprint="___probe___fingerprint",
                transition_id="___probe___transition",
                occurred_at=moment,
                phase_from="INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING",
                phase_to="INFERENCE_SERVICE_REPLICA_PHASE_READY",
                kind="phase-changed",
                error=None,
                context={},
                received_at=moment,
            )
        )
        await session.commit()


@pytest.mark.asyncio
async def test_a_first_deploy_that_downloads_is_preparing_and_the_model_deploying(
    tmp_path,
) -> None:
    """The scenario that motivated the stages: a fresh node downloads the weights for
    hours, while the API gateway answers the model's test requests with 503. Nothing is
    wrong, and nothing says so."""
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-preparing.sqlite"
    )
    await _observed(
        sessions,
        inference_node_id,
        replica,
        phase="INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING",
        status_message="Downloading model weights org--Model-A--model",
    )
    cache = InferenceNodeObservedProgressCache(FakeRedis())
    await cache.store_transfer_progress(
        inference_node_id,
        TransferProgressSnapshot(
            transfer_id="transfer-1",
            resource_id="org--Model-A--model",
            resource_kind="RESOURCE_KIND_MODEL_WEIGHT",
            phase="TRANSFER_PHASE_DOWNLOADING",
            completed_bytes=21 << 30,
            total_bytes=50 << 30,
            progress_percent=42,
            bytes_per_second=1 << 27,
            status_message="Downloading",
            error=None,
            started_at=None,
            updated_at=datetime.now(UTC).isoformat(),
        ),
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session, cache)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "PREPARING"
    assert view.serving is False
    assert view.deploy_stage_reason == (
        "Downloading model weights org--Model-A--model (21.0 GiB of 50.0 GiB downloaded)"
    )
    model = snapshot.routing_models_by_id["model-a"]
    assert model.availability == "DEPLOYING"
    assert model.availability_reason is not None
    assert model.availability_reason.startswith("On gpu-1: Downloading model weights")
    assert model.counted_replica_count == 0
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_failed_test_request_of_a_deploying_service_does_not_mark_its_sibling(
    tmp_path,
) -> None:
    """Test requests are judged per service: a service still downloading, whose name
    the API gateway answers with 503, leaves a serving sibling of the same name alone."""
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-siblings.sqlite"
    )
    async with sessions() as session:
        sibling_service, sibling = await add_desired_inference_service(
            session, inference_node_id, gpu_uuid="GPU-2"
        )
        await session.commit()
    await _ready_with_route(sessions, inference_node_id, replica)
    await _observed(
        sessions,
        inference_node_id,
        sibling,
        phase="INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING",
    )
    now = datetime.now(UTC)
    await _smoke_check(
        sessions,
        routing_model_id="model-a",
        inference_service_id=service.inference_service_id,
        ok=True,
        checked_at=now,
    )
    await _smoke_check(
        sessions,
        routing_model_id="model-a",
        inference_service_id=sibling_service.inference_service_id,
        ok=False,
        checked_at=now,
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    assert _view_of(snapshot, inference_node_id, replica).deploy_stage == "SERVING"
    assert _view_of(snapshot, inference_node_id, sibling).deploy_stage == "PREPARING"
    # One serving and one deploying: deploying replicas are not counted.
    model = snapshot.routing_models_by_id["model-a"]
    assert model.availability == "SERVING"
    assert (model.serving_replica_count, model.counted_replica_count, model.replica_count) == (
        1,
        1,
        2,
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_ready_replica_waits_for_its_first_test_request_then_times_out(
    tmp_path,
) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-first-test.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    now = datetime.now(UTC)
    await _became_ready_at(sessions, inference_node_id, replica, now - timedelta(minutes=2))
    # The checks before READY failed (the engine was loading); none since has passed.
    await _smoke_check(
        sessions,
        routing_model_id="model-a",
        inference_service_id=service.inference_service_id,
        ok=False,
        checked_at=now - timedelta(minutes=1),
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "STARTING"
    assert view.deploy_stage_reason == (
        "Waiting for the first test request through the API gateway to pass"
    )
    assert snapshot.routing_models_by_id["model-a"].availability == "DEPLOYING"
    await engine.dispose()

    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-first-test-late.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    await _became_ready_at(sessions, inference_node_id, replica, now - timedelta(minutes=12))
    await _smoke_check(
        sessions,
        routing_model_id="model-a",
        inference_service_id=service.inference_service_id,
        ok=False,
        checked_at=now - timedelta(minutes=1),
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "UNAVAILABLE"
    assert view.deploy_stage_reason is not None
    assert view.deploy_stage_reason.startswith(
        "No test request through the API gateway has passed since this replica became ready at "
    )
    assert "UTC (HTTP 503)" in view.deploy_stage_reason
    assert "Status page" in view.deploy_stage_reason
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_ready_replica_whose_route_registers_is_starting_until_the_limit(
    tmp_path,
) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-route.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    async with sessions() as session:
        observed = await session.get(
            ObservedInferenceServiceReplicaStatusRow, replica.inference_service_replica_id
        )
        assert observed is not None
        observed.inference_gateway_route_phase = "INFERENCE_GATEWAY_ROUTE_PHASE_REGISTERING"
        observed.inference_gateway_session_id = "gateway-session-1"
        observed.inference_gateway_route_changed_at = None
        observed.inference_gateway_route_error = None
        await session.commit()
    now = datetime.now(UTC)
    await _became_ready_at(sessions, inference_node_id, replica, now - timedelta(minutes=1))
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "STARTING"
    assert view.deploy_stage_reason == "Registering with the API gateway"

    await _became_ready_at(sessions, inference_node_id, replica, now - timedelta(minutes=6))
    async with sessions() as session:
        # The newest READY moment counts; move the only one back past the limit.
        events = (
            await session.scalars(sa_select(ObservedInferenceServiceReplicaEventRow))
        ).all()
        for event in events:
            event.occurred_at = now - timedelta(minutes=6)
        await session.commit()
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "UNAVAILABLE"
    assert view.deploy_stage_reason is not None
    assert view.deploy_stage_reason.startswith(
        "The API gateway has not accepted this replica's route since it became ready at "
    )
    assert "UTC (registering)" in view.deploy_stage_reason
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_refused_route_makes_a_ready_replica_unavailable(tmp_path) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-route-refused.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    async with sessions() as session:
        observed = await session.get(
            ObservedInferenceServiceReplicaStatusRow, replica.inference_service_replica_id
        )
        assert observed is not None
        observed.inference_gateway_route_phase = "INFERENCE_GATEWAY_ROUTE_PHASE_NOT_ROUTABLE"
        observed.inference_gateway_session_id = "gateway-session-1"
        observed.inference_gateway_route_changed_at = None
        observed.inference_gateway_route_error = None
        await session.commit()
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "UNAVAILABLE"
    assert view.deploy_stage_reason == (
        "The API gateway has not accepted this replica's route (not routable)"
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_down_gateway_connection_makes_a_ready_replica_unavailable(tmp_path) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-gateway-down.sqlite"
    )
    await _ready_with_route(
        sessions, inference_node_id, replica, gateway_connection_phase="CONNECTION_PHASE_FAILED"
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "UNAVAILABLE"
    assert view.deploy_stage_reason == (
        "The inference node's connection to the API gateway is failed"
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_one_serving_replica_and_one_unavailable_make_the_model_degraded(
    tmp_path,
) -> None:
    engine, sessions, inference_node_id, service, replica = await _deployed(
        tmp_path, "stage-degraded.sqlite"
    )
    second_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, second_node_id, display_name="gpu-2")
    async with sessions() as session:
        _second_service, second = await add_desired_inference_service(session, second_node_id)
        await session.commit()
    await _ready_with_route(sessions, inference_node_id, replica)
    await _ready_with_route(
        sessions, second_node_id, second, gateway_connection_phase="CONNECTION_PHASE_CONNECTING"
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    model = snapshot.routing_models_by_id["model-a"]
    assert model.availability == "DEGRADED"
    assert model.availability_reason == (
        "1 of 2 replicas serving; on gpu-2: The inference node's connection to the API "
        "gateway is connecting"
    )
    await engine.dispose()


@pytest.mark.parametrize(
    ("phase", "stage"),
    [
        ("INFERENCE_SERVICE_REPLICA_PHASE_PENDING", "PREPARING"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING", "PREPARING"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_IMAGE_PULLING", "PREPARING"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED", "BLOCKED"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_WAITING_FOR_GPUS", "STARTING"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_STOPPING_PREDECESSOR", "STARTING"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_DRAINING_VRAM", "STARTING"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING", "STARTING"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING", "STARTING"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING", "STARTING"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_STOPPING", "STOPPING"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_STOPPED", "STOPPING"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_FAILED", "FAILED"),
    ],
)
@pytest.mark.asyncio
async def test_every_phase_maps_to_its_stage(tmp_path, phase: str, stage: str) -> None:
    engine, sessions, inference_node_id, _service, replica = await _deployed(
        tmp_path, f"stage-{phase}.sqlite"
    )
    await _observed(sessions, inference_node_id, replica, phase=phase)
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == stage
    assert view.serving is False
    # Every stage but SERVING says why, in operator words.
    assert view.deploy_stage_reason
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_port_no_reported_container_publishes_stays_on_the_replica(tmp_path) -> None:
    """A direct-process engine's port names no container; it must not vanish from view."""
    engine, sessions, inference_node_id, _service, replica = await _deployed(
        tmp_path, "unattached-port.sqlite"
    )
    async with sessions() as session:
        session.add(
            ObservedInferenceServiceReplicaStatusRow(
                inference_service_replica_id=replica.inference_service_replica_id,
                inference_node_id=inference_node_id,
                inference_service_id=replica.inference_service_id,
                phase="INFERENCE_SERVICE_REPLICA_PHASE_READY",
                resource_phase="RESOURCE_PHASE_READY",
                status_message="Running",
                gpu_allocations=[],
                port_allocations=[
                    {
                        "container_port": 0,
                        "host_port": 52011,
                        "host_address": "127.0.0.1",
                        "protocol": "TRANSPORT_PROTOCOL_TCP",
                        "exposure": "INGRESS_EXPOSURE_GATEWAY",
                        "container_name": None,
                    }
                ],
                containers=[],
                error=None,
                observed_at=datetime(2026, 9, 6, 10, tzinfo=UTC),
            )
        )
        await session.commit()
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = snapshot.inference_nodes_by_id[str(inference_node_id)].inference_service_replicas_by_id[
        replica.inference_service_replica_id
    ]
    assert [port.host_port for port in view.port_allocations_without_container] == [52011]
    await engine.dispose()


@pytest.mark.asyncio
async def test_every_gpu_carries_its_total_allocated_used_and_free_vram(tmp_path) -> None:
    """The channel's per-GPU VRAM: the total from the hardware inventory, the replica's
    booking from its GPU assignment, its measured use from the progress cache, and what
    is free -- the larger of booking and use subtracted, per replica."""
    from tests.control_plane.model_weight_test_support import hardware_inventory_row

    gib = 1 << 30
    engine, sessions, inference_node_id, _service, replica = await _deployed(
        tmp_path, "ledger.sqlite"
    )
    async with sessions() as session:
        inference_node = await session.get(InferenceNodeRow, inference_node_id)
        inference_node.hardware_inventory = hardware_inventory_row(
            gpu_uuid="GPU-1729481e", capacity_bytes=96 * gib
        )
        await session.commit()
    cache = InferenceNodeObservedProgressCache(FakeRedis())
    await cache.store_replica_progress(
        inference_node_id,
        InferenceServiceReplicaProgressSnapshot(
            inference_service_replica_id=replica.inference_service_replica_id,
            progress_percent=100,
            status_message="Running",
            gpu_measurements_by_uuid={
                "GPU-1729481e": ReplicaGpuMeasurement(
                    vram_used_bytes=11 * gib,
                    vram_used_by_other_processes_bytes=2 * gib,
                    sm_utilization_percent=0.0,
                    memory_bandwidth_utilization_percent=0.0,
                    encoder_utilization_percent=0.0,
                    decoder_utilization_percent=0.0,
                )
            },
            observed_at="2026-09-06T10:00:00+00:00",
        ),
    )

    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session, cache)

    node = snapshot.inference_nodes_by_id[str(inference_node_id)]
    (ledger,) = node.gpu_vram_by_uuid.values()
    assert ledger.total_vram_bytes == 96 * gib
    # The helper books 8 GiB; the replica uses 11, so 11 is what it holds.
    assert ledger.vram_allocated_bytes == 8 * gib
    assert ledger.vram_used_by_replicas_bytes == 11 * gib
    assert ledger.vram_used_by_other_programs_bytes == 2 * gib
    assert ledger.free_vram_bytes == (96 - 11 - 2) * gib
    (booking,) = ledger.replica_bookings
    assert booking.inference_service_replica_id == replica.inference_service_replica_id
    view = node.inference_service_replicas_by_id[replica.inference_service_replica_id]
    (allocation,) = view.desired_gpu_allocations
    assert allocation.vram_allocated_bytes == 8 * gib
    # 11 GiB used of 8 GiB booked: the replica takes memory its neighbours were promised.
    assert allocation.vram_used_bytes == 11 * gib
    assert allocation.vram_used_above_allocated is True
    await engine.dispose()


@pytest.mark.asyncio
async def test_every_gpu_names_its_catalog_product_and_a_memory_that_disagrees(tmp_path) -> None:
    """The channel resolves each GPU to its hardware catalog product by its driver's
    name, and flags a GPU whose reported memory is not its product's."""
    from control_plane.document_object_store import MemoryDocumentObjectStore
    from tests.control_plane.model_weight_test_support import (
        hardware_inventory_row,
        import_shipped_hardware_catalog,
    )

    engine, sessions, inference_node_id, _service, _replica = await _deployed(
        tmp_path, "products.sqlite"
    )
    await import_shipped_hardware_catalog(sessions, MemoryDocumentObjectStore())
    async with sessions() as session:
        inference_node = await session.get(InferenceNodeRow, inference_node_id)
        inference_node.hardware_inventory = hardware_inventory_row(
            gpu_uuid="GPU-1729481e",
            capacity_bytes=48 * (1 << 30),
            gpu_display_name="NVIDIA RTX PRO 6000 Blackwell Server Edition",
        )
        await session.commit()

    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)

    (ledger,) = snapshot.inference_nodes_by_id[str(inference_node_id)].gpu_vram_by_uuid.values()
    assert ledger.hardware_product_id == "nvidia-rtx-pro-6000-blackwell"
    assert ledger.hardware_product_memory_mismatch is not None
    assert "reports 48 GiB of memory" in ledger.hardware_product_memory_mismatch
    await engine.dispose()


@pytest.mark.asyncio
async def test_unreadable_checks_leave_the_verdict_to_its_other_gates(
    tmp_path, smoke_test_store
) -> None:
    """A metrics store that cannot be read is "unknown", like a stale check: the
    verdict answers from the node and replica facts, never gated by the absence."""
    engine, sessions, inference_node_id, _service, replica = await _deployed(
        tmp_path, "verdict-unreadable-checks.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    smoke_test_store.checks_error = RuntimeError("VictoriaMetrics answered HTTP 503: overloaded")
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "SERVING"
    assert view.deploy_stage_reason is None
    await engine.dispose()


# --- a removed replica stays listed until its node confirms the stop (#240) ---------


async def _removed(sessions, replica, *, at: datetime) -> None:
    async with sessions() as session:
        row = await session.get(DesiredInferenceServiceReplicaRow, replica.inference_service_replica_id)
        assert row is not None
        row.removal_requested_at = at
        await session.commit()


@pytest.mark.asyncio
async def test_a_removed_replica_is_stopping_and_keeps_its_vram_booking(tmp_path) -> None:
    """The VRAM ledger keeps the booking until the row is deleted, so free memory rises
    when the node gives it back, not at the click."""
    engine, sessions, inference_node_id, _service, replica = await _deployed(
        tmp_path, "removed-stopping.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    await _removed(sessions, replica, at=datetime.now(UTC) - timedelta(seconds=20))
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "STOPPING"
    assert view.serving is False
    assert view.removal_requested_at is not None
    assert view.deploy_stage_reason is not None
    assert view.deploy_stage_reason.endswith("; the inference node is stopping it")
    model = snapshot.routing_models_by_id["model-a"]
    assert model.availability == "NOT_SERVING"
    assert model.availability_reason == "Undeploying"
    (ledger,) = snapshot.inference_nodes_by_id[str(inference_node_id)].gpu_vram_by_uuid.values()
    assert ledger.vram_allocated_bytes == 8 * (1 << 30)
    assert [booking.inference_service_replica_id for booking in ledger.replica_bookings] == [
        replica.inference_service_replica_id
    ]
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_removed_replica_shows_failed_only_when_its_stop_failed(tmp_path) -> None:
    """A replica that had failed before it was removed is Stopping: its old failure is no
    failed stop. The node enters STOPPING before every stop, so a failed one is the change
    from STOPPING to FAILED."""
    engine, sessions, inference_node_id, _service, replica = await _deployed(
        tmp_path, "removed-failed.sqlite"
    )
    await _observed(
        sessions, inference_node_id, replica, phase="INFERENCE_SERVICE_REPLICA_PHASE_FAILED"
    )
    async with sessions() as session:
        observed = await session.get(
            ObservedInferenceServiceReplicaStatusRow, replica.inference_service_replica_id
        )
        assert observed is not None
        observed.error = {
            "code": "inference-service-replica-stop-failed",
            "message": "The container runtime refused to stop the container: permission denied",
            "retryable": True,
            "context": {"error_report_id": "___probe___-report"},
        }
        await session.commit()
    removed_at = datetime.now(UTC)
    await _removed(sessions, replica, at=removed_at)
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
        view = _view_of(snapshot, inference_node_id, replica)
        assert view.deploy_stage == "STOPPING"
        assert view.deploy_stage_reason is not None
        assert "could not stop it" not in view.deploy_stage_reason
        session.add(
            ObservedInferenceServiceReplicaEventRow(
                event_id=str(uuid.uuid4()),
                inference_node_id=inference_node_id,
                inference_service_replica_id=replica.inference_service_replica_id,
                event_sequence=1,
                desired_state_revision=1,
                spec_fingerprint="___probe___fingerprint",
                transition_id="___probe___transition",
                occurred_at=removed_at,
                phase_from="INFERENCE_SERVICE_REPLICA_PHASE_STOPPING",
                phase_to="INFERENCE_SERVICE_REPLICA_PHASE_FAILED",
                kind="phase-changed",
                error=None,
                context={},
                received_at=removed_at,
            )
        )
        await session.commit()
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "FAILED"
    assert view.deploy_stage_reason is not None
    assert "the inference node could not stop it" in view.deploy_stage_reason
    assert "permission denied" in view.deploy_stage_reason
    # The card opens the report from the replica's error context, as for every failure.
    assert view.error is not None
    assert view.error.context["error_report_id"] == "___probe___-report"
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_failed_replica_carries_the_headline_of_its_error_code(tmp_path) -> None:
    """Operators scan the bold line, not the message: a replica that ran out of GPU
    memory reads "Not enough VRAM", the words the deploy page warned with."""
    engine, sessions, inference_node_id, _service, replica = await _deployed(
        tmp_path, "failed-headline.sqlite"
    )
    await _observed(
        sessions, inference_node_id, replica, phase="INFERENCE_SERVICE_REPLICA_PHASE_FAILED"
    )
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    assert _view_of(snapshot, inference_node_id, replica).error_headline is None
    async with sessions() as session:
        observed = await session.get(
            ObservedInferenceServiceReplicaStatusRow, replica.inference_service_replica_id
        )
        assert observed is not None
        observed.error = {
            "code": "inference-service-replica-gpu-out-of-memory",
            "message": "The container exited with code 1 while the model was being deployed",
            "retryable": True,
            "context": {},
        }
        await session.commit()
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.error is not None
    assert view.error.code == "inference-service-replica-gpu-out-of-memory"
    assert view.error_headline == "Not enough VRAM"
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_removed_replica_unconfirmed_for_ten_minutes_is_unavailable(tmp_path) -> None:
    engine, sessions, inference_node_id, _service, replica = await _deployed(
        tmp_path, "removed-late.sqlite"
    )
    await _ready_with_route(sessions, inference_node_id, replica)
    await _removed(sessions, replica, at=datetime.now(UTC) - timedelta(minutes=12))
    async with sessions() as session:
        snapshot = await build_inference_service_inventory(session)
    view = _view_of(snapshot, inference_node_id, replica)
    assert view.deploy_stage == "UNAVAILABLE"
    assert view.deploy_stage_reason is not None
    assert "has not confirmed the stop since then" in view.deploy_stage_reason
    await engine.dispose()
