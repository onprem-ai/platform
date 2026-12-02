"""The inference service overview (CLAUDE.md, overview methods).

GET /api/v1/inference-services/overview answers every service in one short row, with
one short row per replica, under the full record's own field names; POST
/api/v1/inference-services/get answers one service in full. The overview's size per
service is a budget a test holds, so a new field on the full record never makes the
agent's first answer grow.
"""

import json
import uuid
from datetime import UTC, datetime

from control_plane.error_detail import ErrorDetailView
from control_plane.inference_service_inventory import (
    ContainerStatusView,
    DesiredGpuAllocationView,
    GpuAllocationView,
    InferenceGatewayRouteView,
    InferenceServiceReplicaView,
    PinnedEnvFileView,
    PortAllocationView,
)
from control_plane.inference_services import (
    InferenceServiceOverview,
    InferenceServiceReplicaOverview,
    InferenceServiceView,
    inference_service_overview_of,
    inference_service_views,
)
from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    add_desired_inference_service,
    add_model_catalog,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_mcp_endpoint import (  # noqa: F401 -- the fixture by name
    _create_control_plane_api_key,
    _mcp_client,
    _text_of,
    harness,
)

#: The most characters one service's overview row may take, as the MCP endpoint
#: answers it (compact JSON), for a service of 3 replicas, each on 4 GPUs with
#: an error. Measured at 3,327; the full record of the same service (34,625) is ten times
#: longer.
OVERVIEW_CHARACTERS_PER_SERVICE_BUDGET = 3_600

_REPLICA_COUNT = 3
_GPU_COUNT_PER_REPLICA = 4
_MOMENT = datetime(2026, 11, 1, 10, tzinfo=UTC)


def _port(index: int, container_name: str | None) -> PortAllocationView:
    return PortAllocationView(
        container_port=8000 + index,
        host_port=31000 + index,
        host_address="0.0.0.0",
        protocol="tcp",
        exposure="INGRESS_EXPOSURE_GATEWAY",
        container_name=container_name,
    )


def _heavy_replica(plain: InferenceServiceReplicaView, index: int) -> InferenceServiceReplicaView:
    """A replica as a busy node reports it: several containers with their ports, a
    route per API gateway, pinned env files, and an error with a long context."""
    gpu_uuids = [f"GPU-{uuid.UUID(int=index * 16 + gpu)}" for gpu in range(_GPU_COUNT_PER_REPLICA)]
    container_names = ["engine", "router"]
    containers = [
        ContainerStatusView(
            name=name,
            state="CONTAINER_STATE_RUNNING",
            health="CONTAINER_HEALTH_UNHEALTHY",
            exit_code=0,
            restart_count=3,
            started_at=_MOMENT,
            status_message="s" * 120,
            model_image_id="vllm/vllm-openai:v0.19.1-cu130",
            port_allocations=[_port(position, name) for position in range(2)],
            runtime_container_name=f"___probe___-{name}-{index}",
            runtime_container_id="c" * 64,
            runtime_image_id="sha256:" + "i" * 64,
        )
        for name in container_names
    ]
    route = InferenceGatewayRouteView(
        phase="INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE",
        inference_gateway_session_id=str(uuid.uuid4()),
        changed_at=_MOMENT,
        error=None,
        api_gateway_control_plane_node_id=None,
    )
    return plain.model_copy(
        update={
            "inference_service_replica_id": str(uuid.uuid4()),
            "status_message": "m" * 600,
            "status_summary": "Failed: the engine exited",
            "phase": "INFERENCE_SERVICE_REPLICA_PHASE_FAILED",
            "error_headline": "Not enough VRAM",
            "error": ErrorDetailView(
                code="INSUFFICIENT_VRAM",
                message="e" * 400,
                retryable=False,
                context={f"key_{key}": "v" * 160 for key in range(6)},
            ),
            "deploy_stage_reason": "r" * 200,
            "observed_at": _MOMENT,
            "desired_gpu_allocations": [
                DesiredGpuAllocationView(
                    gpu_uuid=gpu_uuid,
                    vram_allocated_bytes=80 * (1 << 30),
                    vram_engine_limit_bytes=80 * (1 << 30),
                    vram_used_bytes=70 * (1 << 30),
                )
                for gpu_uuid in gpu_uuids
            ],
            "gpu_allocations": [
                GpuAllocationView(
                    gpu_uuid=gpu_uuid,
                    vram_used_bytes=70 * (1 << 30),
                    vram_used_by_other_processes_bytes=1 << 30,
                    sm_utilization_percent=91.5,
                    memory_bandwidth_utilization_percent=60.25,
                    encoder_utilization_percent=0.0,
                    decoder_utilization_percent=0.0,
                )
                for gpu_uuid in gpu_uuids
            ],
            "port_allocations": [_port(position, name) for name in container_names for position in range(2)],
            "port_allocations_without_container": [_port(9, None)],
            "containers": containers,
            "inference_gateway_route": route,
            "inference_gateway_routes": [
                route.model_copy(update={"api_gateway_control_plane_node_id": str(uuid.uuid4())})
                for _ in range(2)
            ],
            "pinned_env_files": [
                PinnedEnvFileView(
                    position=position,
                    env_file_id=str(uuid.uuid4()),
                    env_file_name=f"___probe___-env-{position}",
                    env_file_name_as_rendered=f"___probe___-env-{position}.env",
                    container_path=None,
                    env_file_version_id=str(uuid.uuid4()),
                    env_file_version_number=7,
                    env_file_sha256="f" * 64,
                    env_file_version_deleted=False,
                    newest_env_file_version_number=8,
                    behind_newest_env_file_version=True,
                )
                for position in range(2)
            ],
        }
    )


async def _plain_service(tmp_path) -> InferenceServiceView:
    """One service as a deploy writes it, read back the way the list reads it."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "overview.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        await add_model_catalog(session)
        await add_desired_inference_service(session, inference_node_id)
        await session.commit()
    async with sessions() as session:
        [plain] = await inference_service_views(session, None)
    await engine.dispose()
    return plain


def _answered_size(model) -> int:
    """The characters the MCP endpoint answers for one model: compact JSON."""
    return len(json.dumps(model.model_dump(mode="json"), separators=(",", ":"), ensure_ascii=False))


async def test_an_overview_row_stays_within_its_budget_while_the_full_record_is_long(
    tmp_path,
) -> None:
    plain = await _plain_service(tmp_path)
    full = plain.model_copy(
        update={
            "replicas": [
                _heavy_replica(plain.replicas[0], index) for index in range(_REPLICA_COUNT)
            ]
        }
    )

    overview = inference_service_overview_of(full)

    assert overview.inference_service_id == full.inference_service_id
    assert len(overview.replicas) == _REPLICA_COUNT
    assert [replica.inference_service_replica_id for replica in overview.replicas] == [
        replica.inference_service_replica_id for replica in full.replicas
    ]
    assert overview.replicas[0].desired_gpu_allocation_gpu_uuids == [
        allocation.gpu_uuid for allocation in full.replicas[0].desired_gpu_allocations
    ]
    assert overview.replicas[0].error_headline == "Not enough VRAM"
    assert _answered_size(overview) <= OVERVIEW_CHARACTERS_PER_SERVICE_BUDGET, _answered_size(
        overview
    )
    assert _answered_size(full) > 8 * _answered_size(overview), (
        _answered_size(full),
        _answered_size(overview),
    )


def test_every_overview_field_is_the_full_records_field_or_names_its_source() -> None:
    """The overview renames nothing: a field is the full record's own, or it is derived
    from a list of the full replica and its comment names the path it comes from."""
    for name in InferenceServiceOverview.model_fields:
        assert name in InferenceServiceView.model_fields, name
    derived = {"desired_gpu_allocation_gpu_uuids"}
    for name in InferenceServiceReplicaOverview.model_fields:
        assert name in InferenceServiceReplicaView.model_fields or name in derived, name


async def test_overview_and_list_answer_the_same_services_over_mcp(harness) -> None:  # noqa: F811
    main, browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    import control_plane.database as database_module

    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(database_module.session_factory, inference_node_id)
    async with database_module.session_factory() as session:
        await add_model_catalog(session)
        await add_desired_inference_service(session, inference_node_id)
        await add_desired_inference_service(
            session, inference_node_id, deploy_profile_path="rtx6k/model-b", gpu_uuid="GPU-2"
        )
        await session.commit()

    async with _mcp_client(main, control_plane_api_key) as client:
        overview = await client.call_tool("inference_services_read", {"operation": "overview"})
    listed = await browser.get("/api/v1/inference-services/list")

    assert not overview.is_error, _text_of(overview)
    rows = json.loads(_text_of(overview))
    services = listed.json()["inference_services"]
    assert rows["total"] == len(services) == 2
    assert [row["inference_service_id"] for row in rows["inference_services"]] == [
        service["inference_service_id"] for service in services
    ]
    assert [
        [replica["inference_service_replica_id"] for replica in row["replicas"]]
        for row in rows["inference_services"]
    ] == [
        [replica["inference_service_replica_id"] for replica in service["replicas"]]
        for service in services
    ]
    assert rows["inference_services"][1]["replicas"][0]["desired_gpu_allocation_gpu_uuids"] == [
        "GPU-2"
    ]
