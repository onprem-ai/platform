"""Deploying a deploy profile as an inference service, and every way it is refused.

The command path is ``/api/v1/inference-services/<method-name>`` with one strict model
in and one out. A deploy is one transaction: the service, its replica, and every model
weight and image the replica references, so the revision the node receives is complete.

A deploy profile is a template, so these tests pin both halves of that: any number of
services may be deployed from one profile, while the same request twice must not create
a second service over the same GPUs. A deploy renders the profile into a deployment
plan, stores its files in object storage, and records the replica as the plan's digest
plus the GPUs it holds exclusively.
"""

from datetime import UTC, datetime
import hashlib
import uuid
from collections.abc import AsyncIterator
from pathlib import Path
from typing import Any
from unittest.mock import AsyncMock

import httpx
import pytest
from httpx import ASGITransport, AsyncClient
import yaml
from sqlalchemy import delete, select, update
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.document_object_store import DocumentObjectStoreError
from control_plane.deployment_plans import (
    BASE_DEPLOYMENT_PLAN_FORMAT_VERSION,
    deployment_plan_object_key,
)
from control_plane.gpu_memory_allocation import engine_memory_share
from control_plane.models import (
    ControlPlaneAuditLogRow,
    DeploymentPlanFileRow,
    DeploymentPlanRow,
    DesiredInferenceNodeModelImageRow,
    DesiredInferenceNodeCachedFileSetRow,
    DesiredInferenceServiceReplicaGpuAssignmentRow,
    DesiredInferenceServiceReplicaModelImageRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    InferenceNodeDeploymentPlanFormatVersionRow,
    InferenceNodeGpuRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
)
from control_plane.observed_progress import InferenceNodeObservedProgressCache

from tests.control_plane.catalog_test_support import (
    remove_built_deploy_profiles,
    TEST_MODEL_CATALOG_ID,
    CatalogDirectoryForTests,
    catalog_directory_for_tests,
    profile_model_weights_cache_key,
    test_profile_compose,
    test_profile_marker,
    MemoryDocumentObjectStore,
    import_default_model_catalog,
)
from tests.control_plane.model_weight_test_support import (
    FakeRegistry,
    add_connected_inference_node,
    hardware_inventory_row,
    import_shipped_hardware_catalog,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.observed_progress_test_support import FakeRedis
from tests.control_plane.accounts import account
from control_plane.permissions import Role

VLLM_IMAGE = "vllm/vllm-openai:v0.19.1-cu130"
MODEL_A_WEIGHT_ID = profile_model_weights_cache_key("model-a")
CONVERTED_WEIGHT_ID = profile_model_weights_cache_key("converted-model")
VLLM_DIGEST = "sha256:" + "2c" * 32
GPU_UUID = "GPU-1729481e-2dcd-cffc-5447-0d8eb3055c29"
SECOND_GPU_UUID = "GPU-2840592f-3edd-d008-659f-21fc44166d3a"
GIB = 1 << 30
CAPACITY_BYTES = 96 * GIB



HARDWARE_INVENTORY = hardware_inventory_row(gpu_uuid=GPU_UUID, capacity_bytes=CAPACITY_BYTES)


async def _node_confirms_the_stops(api: "ServicesHarness") -> None:
    """The inference node's next snapshot no longer contains the replicas it stopped:
    an empty snapshot is the node saying every removed replica is gone."""
    from control_plane.inference_service_replica_ingest import (
        replace_inference_service_replica_statuses,
    )

    async with api.sessions() as session:
        await replace_inference_service_replica_statuses(
            session, api.inference_node_id, [], datetime.now(UTC)
        )
        await session.commit()


class ServicesHarness:
    def __init__(
        self,
        client,
        sessions,
        service,
        bus,
        inference_node_id,
        progress_cache,
        inference_node_session_id,
        object_store,
    ) -> None:
        self.client = client
        self.sessions = sessions
        self.service = service
        self.bus = bus
        self.inference_node_id = inference_node_id
        self.progress_cache = progress_cache
        self.inference_node_session_id = inference_node_session_id
        self.object_store = object_store

    async def deploy(self, **overrides):
        """One deploy request; a one-replica request unless ``replicas`` is given.

        ``inference_node_id``, ``gpu_uuids``, ``inference_service_replica_env_file_ids``
        and ``inference_service_replica_env_file_mounts`` shape the one replica; every other
        override is a field of the request itself. Each call is a new deploy, with its
        own ``deploy_request_id``, unless the caller passes one.
        """
        replica = {
            "inference_node_id": str(overrides.pop("inference_node_id", self.inference_node_id)),
            "gpu_uuids": overrides.pop("gpu_uuids", [GPU_UUID]),
        }
        for replica_field in (
            "inference_service_replica_env_file_ids",
            "inference_service_replica_env_file_mounts",
        ):
            if replica_field in overrides:
                replica[replica_field] = overrides.pop(replica_field)
        body = {
            "deploy_request_id": str(uuid.uuid4()),
            "model_catalog_id": TEST_MODEL_CATALOG_ID,
            "deploy_profile_path": "rtx6k/model-a",
            "replicas": [replica],
        }
        body.update(overrides)
        return await self.client.post("/api/v1/inference-services/deploy", json=body)

    async def deployed(self, **overrides) -> tuple[dict[str, Any], list[str]]:
        """A deploy that must succeed: the service view and the GPU warnings."""
        response = await self.deploy(**overrides)
        assert response.status_code == 202, response.text
        body = response.json()
        return body["inference_service"], body["warnings"]


@pytest.fixture
async def api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[ServicesHarness]:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    catalog_dir = tmp_path / "catalog"
    for name, routing_model_id in (("model-a", "model-a"), ("converted", "converted-model")):
        entry = catalog_dir / "rtx6k" / name
        entry.mkdir(parents=True)
        (entry / "ai-deploy.yaml").write_text(
            test_profile_marker(routing_model_id), encoding="utf-8"
        )
        (entry / "compose.yaml").write_text(
            test_profile_compose(), encoding="utf-8"
        )
    # A profile that also asks for the GPU attributes a deploy checks on top of the
    # product.
    attributes_entry = catalog_dir / "rtx6k" / "attributes"
    attributes_entry.mkdir(parents=True)
    (attributes_entry / "ai-deploy.yaml").write_text(
        test_profile_marker("attributes-model").replace(
            "    memory_bytes_per_device: 8589934592\n",
            "    memory_bytes_per_device: 8589934592\n"
            '    min_driver_version: "580.65.06"\n'
            '    min_cuda_version: "13.0"\n',
        ),
        encoding="utf-8",
    )
    (attributes_entry / "compose.yaml").write_text(test_profile_compose(), encoding="utf-8")
    monkeypatch.setattr(CatalogDirectoryForTests, "path", catalog_dir)

    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "services.sqlite")
    object_store = MemoryDocumentObjectStore()
    await import_default_model_catalog(sessions, object_store)
    await import_shipped_hardware_catalog(sessions, object_store)
    inference_node_id = uuid.uuid4()
    inference_node_session_id = await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        inference_node = await session.get(InferenceNodeRow, inference_node_id)
        inference_node.hardware_inventory = HARDWARE_INVENTORY
        await session.commit()

    async def override_get_session():
        async with sessions() as session:
            yield session

    operator = account("operator", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = lambda: operator
    fastapi_app.dependency_overrides[get_session] = override_get_session
    service = AsyncMock()
    service.push_desired_state.return_value = True
    bus = AsyncMock()
    progress_cache = InferenceNodeObservedProgressCache(FakeRedis())
    fastapi_app.state.inference_management_service = service
    fastapi_app.state.control_plane_notification_bus = bus
    fastapi_app.state.inference_node_observed_progress_cache = progress_cache
    fastapi_app.state.document_object_store = object_store
    async with AsyncClient(
        transport=ASGITransport(app=fastapi_app), base_url="http://test"
    ) as client:
        yield ServicesHarness(
            client,
            sessions,
            service,
            bus,
            inference_node_id,
            progress_cache,
            inference_node_session_id,
            object_store,
        )
    fastapi_app.dependency_overrides.clear()
    for attribute in (
        "inference_management_service",
        "control_plane_notification_bus",
        "inference_node_observed_progress_cache",
        "document_object_store",
    ):
        delattr(fastapi_app.state, attribute)
    await engine.dispose()


@pytest.mark.asyncio
async def test_deploy_creates_the_service_its_replica_and_its_artifacts(
    api: ServicesHarness,
) -> None:
    view, warnings = await api.deployed()
    assert warnings == []
    assert view["deploy_profile_path"] == "rtx6k/model-a"
    (replica,) = view["replicas"]
    assert replica["phase"] == "INFERENCE_SERVICE_REPLICA_PHASE_PENDING"
    assert replica["model_weight_directories"] == [f"onprem-ai/{MODEL_A_WEIGHT_ID}"]
    assert replica["model_image_ids"] == [VLLM_IMAGE]
    assert uuid.UUID(replica["inference_service_replica_id"])

    async with api.sessions() as session:
        stored = await session.get(
            DesiredInferenceServiceReplicaRow, replica["inference_service_replica_id"]
        )
        weights = (await session.scalars(select(DesiredInferenceNodeCachedFileSetRow))).all()
        images = (await session.scalars(select(DesiredInferenceNodeModelImageRow))).all()
        gpu_assignments = (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all()
        weight_directories = (
            await session.scalars(select(DesiredInferenceServiceReplicaCachedFileSetMountRow))
        ).all()
        replica_images = (
            await session.scalars(select(DesiredInferenceServiceReplicaModelImageRow))
        ).all()
    assert stored.inference_node_id == api.inference_node_id
    assert stored.deployment_plan_digest.startswith("tree-")
    assert stored.restarted_at is None
    assert [
        (assignment.inference_node_id, assignment.gpu_uuid, assignment.position)
        for assignment in gpu_assignments
    ] == [(api.inference_node_id, GPU_UUID, 0)]
    assert [row.cached_file_set_path for row in weight_directories] == [
        f"onprem-ai/{MODEL_A_WEIGHT_ID}"
    ]
    assert [row.model_image_id for row in replica_images] == [VLLM_IMAGE]
    assert [weight.cache_key for weight in weights] == [MODEL_A_WEIGHT_ID]
    assert [weight.content_kind for weight in weights] == ["model-weights"]
    assert [image.model_image_id for image in images] == [VLLM_IMAGE]
    assert [image.expected_digest for image in images] == [VLLM_DIGEST]
    # One desired-state change for the whole deploy.
    api.service.push_desired_state.assert_awaited_once()
    api.bus.publish_inference_node_state_changed.assert_awaited_once()


@pytest.mark.asyncio
async def test_repeating_a_deploy_request_returns_the_same_service(
    api: ServicesHarness,
) -> None:
    """A retried deploy (a second click, a network retry) names the same deploy request
    id, so it answers with the service the first created and creates nothing."""
    deploy_request_id = str(uuid.uuid4())
    first, _ = await api.deployed(deploy_request_id=deploy_request_id)
    again, warnings = await api.deployed(deploy_request_id=deploy_request_id)
    assert warnings == []
    assert again["inference_service_id"] == first["inference_service_id"]
    assert (
        again["replicas"][0]["inference_service_replica_id"]
        == first["replicas"][0]["inference_service_replica_id"]
    )
    async with api.sessions() as session:
        assert len((await session.scalars(select(DesiredInferenceServiceRow))).all()) == 1
    # Nothing changed, so the node is not asked to reconcile twice.
    assert api.service.push_desired_state.await_count == 1


@pytest.mark.asyncio
async def test_a_new_deploy_request_of_the_same_replicas_is_refused_on_the_shared_gpu(
    api: ServicesHarness,
) -> None:
    """A new request id is a new service. A GPU may carry replicas of several services,
    but never two of one; the second service on the same GPU is a service of its own,
    and warns only when the GPU runs short of VRAM."""
    first, _ = await api.deployed()
    second, warnings = await api.deployed()
    assert second["inference_service_id"] != first["inference_service_id"]
    # 8 GiB and 8 GiB booked fit a 96 GiB GPU: nothing to warn about.
    assert warnings == []


@pytest.mark.asyncio
async def test_a_deploy_request_id_reused_for_another_profile_is_refused(
    api: ServicesHarness,
) -> None:
    deploy_request_id = str(uuid.uuid4())
    first, _ = await api.deployed(deploy_request_id=deploy_request_id)
    response = await api.deploy(
        deploy_request_id=deploy_request_id, deploy_profile_path="rtx6k/converted"
    )
    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert first["inference_service_id"] in detail
    assert "a new deploy needs a new request id" in detail


def _add_profile(
    name: str,
    model_name: str,
    *,
    memory_bytes_per_device: int = 8 * GIB,
    compose: str | None = None,
) -> None:
    """Another deploy profile in the built-in catalog, imported on the next import."""
    entry = catalog_directory_for_tests() / "rtx6k" / name
    entry.mkdir(parents=True)
    (entry / "ai-deploy.yaml").write_text(
        test_profile_marker(model_name).replace(
            "memory_bytes_per_device: 8589934592",
            f"memory_bytes_per_device: {memory_bytes_per_device}",
        ),
        encoding="utf-8",
    )
    (entry / "compose.yaml").write_text(compose or test_profile_compose(), encoding="utf-8")


@pytest.mark.asyncio
async def test_a_gpu_short_of_free_vram_is_shared_with_a_warning(
    api: ServicesHarness,
) -> None:
    """Several services may share a GPU: the deploy goes ahead whatever the VRAM says,
    and when the GPU has less free than the new replica books, the warning names the
    GPU, what is free, what holds the rest, and the way out."""
    _add_profile(
        "model-b",
        "model-b",
        memory_bytes_per_device=90 * GIB,
        # SGLang's share: the deploy runs it as written, so the checker judges it.
        compose=test_profile_compose().replace(
            '"--gpu-memory-utilization", "0.08"', '"--mem-fraction-static", "0.08"'
        ),
    )
    await import_default_model_catalog(api.sessions, api.object_store)
    first, _ = await api.deployed()

    second, warnings = await api.deployed(deploy_profile_path="rtx6k/model-b")

    assert second["inference_service_id"] != first["inference_service_id"]
    # model-b's engine takes 0.08 of the GPU but books 90 GiB: the checker's
    # replica.engine-gpu-memory says so beside the free memory warning.
    (vram_warning, engine_warning) = warnings
    assert engine_warning["code"] == "replica.engine-gpu-memory"
    assert engine_warning["headline"] == "Engine VRAM mismatch"
    assert "set to take 7.7 GiB of GPU" in engine_warning["message"]
    assert "memory booked for it stays unused" in engine_warning["message"]
    # A headline an operator scans, and the numbers one click away.
    assert vram_warning["code"] == "gpu-vram-insufficient"
    assert vram_warning["headline"] == "Not enough VRAM"
    warning = vram_warning["message"]
    assert GPU_UUID in warning
    assert "Cause: 88 GiB free of 96 GiB, needs 90 GiB" in warning
    assert "8 GiB allocated to other replicas" in warning
    assert "Fix:   1. Select another GPU for this replica." in warning
    assert "2. Or undeploy a replica on this GPU (Servers)." in warning
    async with api.sessions() as session:
        assert len((await session.scalars(select(DesiredInferenceServiceRow))).all()) == 2
        gpu_assignments = (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all()
    assert sorted(
        (assignment.gpu_uuid, assignment.vram_allocated_bytes) for assignment in gpu_assignments
    ) == [(GPU_UUID, 8 * GIB), (GPU_UUID, 90 * GIB)]


@pytest.mark.asyncio
async def _second_node(api: ServicesHarness) -> uuid.UUID:
    """A second connected inference node with the same GPU, for multi-node deploys."""
    other_node_id = uuid.uuid4()
    await add_connected_inference_node(api.sessions, other_node_id)
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, other_node_id)
        inference_node.hardware_inventory = HARDWARE_INVENTORY
        await session.commit()
    return other_node_id


async def test_the_same_deploy_profile_on_another_node_is_a_second_service(
    api: ServicesHarness, tmp_path: Path
) -> None:
    """A deploy profile is a template: another inference node gets its own service."""
    first, _ = await api.deployed()
    other_node_id = await _second_node(api)
    second, warnings = await api.deployed(inference_node_id=str(other_node_id))
    # The same GPU UUID on another node is another GPU.
    assert warnings == []
    assert second["inference_service_id"] != first["inference_service_id"]
    assert second["deploy_profile_path"] == first["deploy_profile_path"] == "rtx6k/model-a"
    assert second["replicas"][0]["inference_node_id"] == str(other_node_id)
    async with api.sessions() as session:
        services = (await session.scalars(select(DesiredInferenceServiceRow))).all()
        replicas = (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
    assert len(services) == 2
    assert {replica.inference_node_id for replica in replicas} == {
        api.inference_node_id,
        other_node_id,
    }


@pytest.mark.asyncio
async def test_the_same_deploy_profile_on_other_gpus_is_a_second_service(
    api: ServicesHarness,
) -> None:
    """Two GPUs of one node can each run their own service of one profile."""
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.hardware_inventory = _two_gpu_hardware_inventory()
        await session.commit()
    first, _ = await api.deployed(gpu_uuids=[GPU_UUID])
    second, warnings = await api.deployed(gpu_uuids=[SECOND_GPU_UUID])
    assert warnings == []
    assert second["inference_service_id"] != first["inference_service_id"]
    assert second["replicas"][0]["inference_node_id"] == first["replicas"][0][
        "inference_node_id"
    ]
    async with api.sessions() as session:
        assert len((await session.scalars(select(DesiredInferenceServiceRow))).all()) == 2


def _two_gpu_hardware_inventory() -> dict[str, Any]:
    """The fixture node's inventory with a second GPU of the same capacity added."""
    inventory = hardware_inventory_row(gpu_uuid=GPU_UUID, capacity_bytes=CAPACITY_BYTES)
    second_gpu = dict(inventory["compute_devices"][0])
    second_gpu["compute_device_id"] = "gpu-1"
    second_gpu["provider_device_id"] = SECOND_GPU_UUID
    inventory["compute_devices"].append(second_gpu)
    return inventory


@pytest.mark.asyncio
async def test_an_unknown_node_config_or_gpu_each_say_what_is_wrong(
    api: ServicesHarness,
) -> None:
    unknown_node = await api.deploy(inference_node_id=str(uuid.uuid4()))
    assert unknown_node.status_code == 404
    assert "is not registered with the control plane" in unknown_node.json()["detail"]

    unknown_config = await api.deploy(deploy_profile_path="rtx6k/nope")
    assert unknown_config.status_code == 404
    assert "rtx6k/nope" in unknown_config.json()["detail"]

    unknown_gpu = await api.deploy(gpu_uuids=["GPU-does-not-exist"])
    assert unknown_gpu.status_code == 422
    detail = unknown_gpu.json()["detail"]
    assert "GPU-does-not-exist" in detail
    assert GPU_UUID in detail  # the operator is told which GPUs the node has


@pytest.mark.asyncio
async def test_the_deployment_plan_is_stored_rendered_for_the_chosen_gpus(
    api: ServicesHarness,
) -> None:
    """The renderer's end-to-end proof: the profile deploys through the HTTP route, its
    plan lands in object storage under its digest with the file index the node checks,
    and the stored compose file names the chosen GPU, the weights directory and the
    engine's memory share -- the bytes the node runs."""
    view, _ = await api.deployed(deploy_profile_path="rtx6k/converted")
    assert view["model_catalog_id"] == TEST_MODEL_CATALOG_ID
    assert view["deploy_profile_path"] == "rtx6k/converted"
    # The routing model id is the profile's declared API model name.
    assert view["routing_model_id"] == "converted-model"
    (replica,) = view["replicas"]
    assert replica["routing_model_id"] == "converted-model"
    assert replica["model_image_ids"] == [VLLM_IMAGE]
    assert replica["model_weight_directories"] == [f"onprem-ai/{CONVERTED_WEIGHT_ID}"]

    async with api.sessions() as session:
        replica_row = await session.get(
            DesiredInferenceServiceReplicaRow, replica["inference_service_replica_id"]
        )
        digest = replica_row.deployment_plan_digest
        plan_row = await session.get(DeploymentPlanRow, digest)
        file_rows = (
            await session.scalars(
                select(DeploymentPlanFileRow).where(
                    DeploymentPlanFileRow.deployment_plan_digest == digest
                )
            )
        ).all()
    assert plan_row.deployment_plan_format_version == BASE_DEPLOYMENT_PLAN_FORMAT_VERSION
    assert {row.relative_path for row in file_rows} == {"ai-deploy.yaml", "compose.yaml"}
    for row in file_rows:
        stored = await api.object_store.read_object(
            deployment_plan_object_key(digest, row.relative_path)
        )
        assert len(stored) == row.size_bytes
        assert hashlib.sha256(stored).hexdigest() == row.sha256

    compose = yaml.safe_load(
        await api.object_store.read_object(deployment_plan_object_key(digest, "compose.yaml"))
    )
    inference = compose["services"]["inference"]
    # The engine's share written from the 8 GiB booking and the GPU's 96 GiB, in place of
    # the compose file's 0.08.
    assert inference["command"] == [
        "vllm", "serve", "/models/model", "--port", "8080", "--gpu-memory-utilization", "0.0833"
    ]
    (device_request,) = inference["deploy"]["resources"]["reservations"]["devices"]
    assert device_request["device_ids"] == [GPU_UUID]
    assert "count" not in device_request
    assert compose["volumes"]["model"]["x-ai-deploy"]["model_weight_directory"] == (
        f"onprem-ai/{CONVERTED_WEIGHT_ID}"
    )


async def _import_hardware_catalog_with_h100(api: ServicesHarness) -> None:
    """The shipped catalog plus an H100 product, so a GPU can be another known product."""
    from control_plane.hardware_catalog import import_hardware_catalog

    root = Path(__file__).resolve().parents[2] / "hardware-catalog"
    files = {
        path.relative_to(root).as_posix(): path.read_bytes()
        for path in root.rglob("*")
        if path.is_file()
    }
    files["___probe___-h100.yaml"] = (
        b"hardware_products:\n"
        b"  - hardware_product_id: nvidia-h100-pcie-80gb\n"
        b"    kind: gpu\n"
        b"    vendor: nvidia\n"
        b"    display_name: NVIDIA H100 PCIe\n"
        b"    driver_names: [NVIDIA H100 PCIe]\n"
        b"    memory_bytes: 85520809984\n"
        b"    nvidia:\n"
        b'      cuda_compute_capabilities: ["9.0"]\n'
    )
    async with api.sessions() as session:
        await import_hardware_catalog(session, api.object_store, files)
        await session.commit()


@pytest.mark.asyncio
async def test_a_gpu_of_another_product_than_the_profile_is_qualified_on_deploys_with_a_warning(
    api: ServicesHarness,
) -> None:
    await _import_hardware_catalog_with_h100(api)
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.hardware_inventory = hardware_inventory_row(
            gpu_uuid=GPU_UUID,
            capacity_bytes=CAPACITY_BYTES,
            gpu_display_name="NVIDIA H100 PCIe",
        )
        await session.commit()

    view, warnings = await api.deployed()

    (product_warning,) = warnings
    assert product_warning["code"] == "gpu-product-mismatch"
    assert product_warning["headline"] == "Other GPU model"
    warning = product_warning["message"]
    assert GPU_UUID in warning
    assert "is a nvidia-h100-pcie-80gb, not a nvidia-rtx-pro-6000-blackwell" in warning
    assert "qualified on nvidia-rtx-pro-6000-blackwell GPUs" in warning
    assert "Fix:   1. Select nvidia-rtx-pro-6000-blackwell GPUs." in warning
    assert view["replicas"][0]["inference_node_id"] == str(api.inference_node_id)


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("gpu_display_name", "expected"),
    [
        # A name the catalog does not list: the node reported it, and it is kept whole.
        ("NVIDIA GeForce RTX 5090", "reported as 'NVIDIA GeForce RTX 5090', not in the hardware catalog"),
        # A node that reported no name at all.
        (None, "reported without a name"),
    ],
)
async def test_a_gpu_of_an_unknown_product_deploys_with_a_warning(
    api: ServicesHarness, gpu_display_name: str | None, expected: str
) -> None:
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.hardware_inventory = hardware_inventory_row(
            gpu_uuid=GPU_UUID, capacity_bytes=CAPACITY_BYTES, gpu_display_name=gpu_display_name
        )
        await session.commit()

    _view, warnings = await api.deployed()

    (product_warning,) = warnings
    assert product_warning["code"] == "gpu-product-unknown"
    assert product_warning["headline"] == "Unknown GPU model"
    warning = product_warning["message"]
    assert GPU_UUID in warning
    assert expected in warning
    assert "Fix:   1. Select nvidia-rtx-pro-6000-blackwell GPUs." in warning


@pytest.mark.asyncio
async def test_a_server_edition_gpu_is_the_same_product_as_a_workstation_edition(
    api: ServicesHarness,
) -> None:
    """Both editions' driver names resolve to one catalog product: no warning."""
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.hardware_inventory = hardware_inventory_row(
            gpu_uuid=GPU_UUID,
            capacity_bytes=CAPACITY_BYTES,
            gpu_display_name="NVIDIA RTX PRO 6000 Blackwell Server Edition",
        )
        await session.commit()

    _view, warnings = await api.deployed()

    assert warnings == []


@pytest.mark.asyncio
async def test_an_unknown_hardware_product_is_not_eligible_for_automatic_placement(
    api: ServicesHarness,
) -> None:
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.hardware_inventory = hardware_inventory_row(
            gpu_uuid=GPU_UUID,
            capacity_bytes=CAPACITY_BYTES,
            gpu_display_name="NVIDIA GeForce RTX 5090",
        )
        await session.commit()

    proposal = await _propose(api, replica_count_to_add=1)

    (gpu,) = _node_view(proposal, api.inference_node_id)["gpus"]
    assert gpu["ineligibility_reasons"] == [
        "An unknown hardware product: the hardware catalog does not list 'NVIDIA GeForce RTX 5090'"
    ]
    assert proposal["proposed_replicas"] == []
    assert proposal["replicas_that_still_fit"] == 0
    reason = proposal["automatic_placement_shortfall_reason"]
    assert reason.startswith("No more replica fits: one needs 1 GPU(s) of one inference node, each with ")
    assert "gpu-1: 0 of 1 GPUs are usable (An unknown hardware product" in reason


async def test_an_inference_node_without_a_gpu_is_the_reason_nothing_fits(
    api: ServicesHarness,
) -> None:
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inventory = hardware_inventory_row(gpu_uuid=GPU_UUID, capacity_bytes=CAPACITY_BYTES)
        inference_node.hardware_inventory = {**inventory, "compute_devices": []}
        await session.commit()

    proposal = await _propose(api, replica_count_to_add=1)

    assert proposal["proposed_replicas"] == []
    assert "gpu-1 has no GPU" in proposal["automatic_placement_shortfall_reason"]


ATTRIBUTES_PROFILE_ID = "rtx6k/attributes"


async def _report_gpu_attributes(
    api: ServicesHarness,
    *,
    compute_capability: str | None,
    nvidia_driver_version: str | None,
    nvidia_cuda_version: str | None,
    gpu_reported: bool = True,
) -> None:
    """Write what the node's latest hello and inventory would have: its NVIDIA driver
    and CUDA versions, and the selected GPU with its compute capability."""
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.nvidia_driver_version = nvidia_driver_version
        inference_node.nvidia_cuda_version = nvidia_cuda_version
        if gpu_reported:
            session.add(
                InferenceNodeGpuRow(
                    inference_node_id=api.inference_node_id,
                    gpu_uuid=GPU_UUID,
                    compute_capability=compute_capability,
                )
            )
        await session.commit()


@pytest.mark.asyncio
async def test_a_gpu_and_node_meeting_every_attribute_deploy_without_a_warning(
    api: ServicesHarness,
) -> None:
    # Numeric, not text, comparison: "595.71.05" is above "580.65.06", and "13.2" above
    # "13.0".
    await _report_gpu_attributes(
        api,
        compute_capability="12.0",
        nvidia_driver_version="595.71.05",
        nvidia_cuda_version="13.2",
    )

    _view, warnings = await api.deployed(deploy_profile_path=ATTRIBUTES_PROFILE_ID)

    assert warnings == []


@pytest.mark.asyncio
async def test_a_node_below_the_profiles_driver_version_deploys_with_a_warning(
    api: ServicesHarness,
) -> None:
    # "580.1" is below "580.65.06" number by number, although it is shorter.
    await _report_gpu_attributes(
        api,
        compute_capability="12.0",
        nvidia_driver_version="580.1",
        nvidia_cuda_version="13.0",
    )

    _view, warnings = await api.deployed(deploy_profile_path=ATTRIBUTES_PROFILE_ID)

    (driver_warning,) = warnings
    assert driver_warning["code"] == "nvidia-driver-too-old"
    assert driver_warning["headline"] == "NVIDIA driver too old"
    warning = driver_warning["message"]
    # The node by the name the operator knows it by, never its id.
    assert warning.startswith("NVIDIA driver on gpu-1 is too old.")
    assert "Cause: 580.1 reported" in warning
    assert "needs 580.65.06 or later" in warning
    assert "Update the NVIDIA driver on gpu-1 to 580.65.06 or later." in warning


@pytest.mark.asyncio
async def test_a_node_below_the_profiles_cuda_version_deploys_with_a_warning(
    api: ServicesHarness,
) -> None:
    await _report_gpu_attributes(
        api,
        compute_capability="12.1",
        nvidia_driver_version="580.65.06",
        nvidia_cuda_version="12.9",
    )

    _view, warnings = await api.deployed(deploy_profile_path=ATTRIBUTES_PROFILE_ID)

    (cuda_warning,) = warnings
    assert cuda_warning["code"] == "cuda-version-too-old"
    assert cuda_warning["headline"] == "CUDA too old"
    warning = cuda_warning["message"]
    assert "Cause: 12.9 reported" in warning
    assert "needs 13.0 or later" in warning
    assert "Update the NVIDIA driver on gpu-1 to one that supports CUDA 13.0." in warning


@pytest.mark.asyncio
async def test_attributes_the_node_did_not_report_deploy_with_a_warning_each(
    api: ServicesHarness,
) -> None:
    """A node that has not reported a value since it was added, or could not read it,
    is not assumed to meet the minimum nor to miss it: the deploy says so."""
    await _report_gpu_attributes(
        api,
        compute_capability=None,
        nvidia_driver_version=None,
        nvidia_cuda_version=None,
        gpu_reported=False,
    )

    _view, warnings = await api.deployed(deploy_profile_path=ATTRIBUTES_PROFILE_ID)

    # The GPU's compute capability is its product's, not the profile's: no warning here.
    driver, cuda = warnings
    assert driver["code"] == "nvidia-driver-unreported"
    assert driver["headline"] == "NVIDIA driver unknown"
    assert "Cause: not reported" in driver["message"]
    assert "needs 580.65.06 or later" in driver["message"]
    assert cuda["code"] == "cuda-version-unreported"
    assert cuda["headline"] == "CUDA version unknown"
    assert "Cause: not reported" in cuda["message"]
    assert "needs 13.0 or later" in cuda["message"]
    for warning in warnings:
        assert "2. Or deploy on another inference node." in warning["message"]
        for internal_name in ("lifecycle manager", "management stream", "compute device"):
            assert internal_name not in warning["message"]


@pytest.mark.asyncio
async def test_a_profile_without_attributes_is_not_checked_against_them(
    api: ServicesHarness,
) -> None:
    await _report_gpu_attributes(
        api, compute_capability="7.5", nvidia_driver_version="470.1", nvidia_cuda_version="11.4"
    )

    _view, warnings = await api.deployed()

    assert warnings == []


@pytest.mark.asyncio
async def test_a_node_whose_software_cannot_run_plans_is_told_where_to_update_it(
    api: ServicesHarness,
) -> None:
    async with api.sessions() as session:
        await session.execute(
            delete(InferenceNodeDeploymentPlanFormatVersionRow).where(
                InferenceNodeDeploymentPlanFormatVersionRow.inference_node_id
                == api.inference_node_id
            )
        )
        await session.commit()

    response = await api.deploy()

    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert f"deployment plan format {BASE_DEPLOYMENT_PLAN_FORMAT_VERSION} is needed" in detail
    assert "the node reports none" in detail
    assert "under Inference nodes" in detail
    assert "Software update" in detail
    # The plan is stored only for a deploy that goes ahead.
    assert await api.object_store.list_keys_with_sizes("deployment-plans/") == {}


@pytest.mark.asyncio
async def test_a_plan_that_cannot_be_stored_says_why_and_creates_nothing(
    api: ServicesHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The catalog still reads, but the plan's write fails: the operator gets the
    store's own reason and where to look, and no service points at a missing plan."""

    async def refusing_write(key: str, data: bytes) -> None:
        raise DocumentObjectStoreError(f"___probe___ bucket refused {key} ({len(data)} bytes)")

    monkeypatch.setattr(api.object_store, "write_object", refusing_write)

    response = await api.deploy()

    assert response.status_code == 503, response.text
    detail = response.json()["detail"]
    assert "could not be saved to the control plane's object storage" in detail
    assert "___probe___ bucket refused deployment-plans/tree-" in detail
    assert "then deploy again" in detail
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []


@pytest.mark.asyncio
async def test_a_removed_node_and_a_direct_process_node_are_refused(
    api: ServicesHarness,
) -> None:
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.execution_class = "EXECUTION_CLASS_DIRECT_PROCESS"
        await session.commit()
    mismatch = await api.deploy()
    assert mismatch.status_code == 422
    assert "EXECUTION_CLASS_DIRECT_PROCESS" not in mismatch.json()["detail"]
    assert (
        "runs models as host processes, not containers; container deployments need a "
        "container inference node"
    ) in mismatch.json()["detail"]

    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.execution_class = "EXECUTION_CLASS_CONTAINER"
        inference_node.administrative_state = "removed"
        await session.commit()
    removed = await api.deploy()
    assert removed.status_code == 409
    assert "has been removed" in removed.json()["detail"]


@pytest.mark.asyncio
async def test_a_node_without_a_hardware_inventory_cannot_take_a_gpu_replica(
    api: ServicesHarness,
) -> None:
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.hardware_inventory = None
        await session.commit()
    response = await api.deploy()
    assert response.status_code == 409
    assert "has not reported its hardware inventory" in response.json()["detail"]


@pytest.mark.asyncio
async def test_a_gpu_count_other_than_the_qualified_one_deploys_with_a_warning(
    api: ServicesHarness,
) -> None:
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.hardware_inventory = _two_gpu_hardware_inventory()
        await session.commit()

    view, warnings = await api.deployed(gpu_uuids=[GPU_UUID, SECOND_GPU_UUID])

    (count_warning,) = warnings
    assert count_warning["code"] == "replica.gpu-count"
    assert count_warning["headline"] == "Wrong GPU count"
    warning = count_warning["message"]
    assert "qualified on 1 " in warning
    assert "but 2 were selected" in warning
    assert "deploy it again on exactly 1 GPU(s)" in warning
    async with api.sessions() as session:
        gpu_assignments = (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all()
    assert sorted(assignment.gpu_uuid for assignment in gpu_assignments) == sorted(
        [GPU_UUID, SECOND_GPU_UUID]
    )
    assert view["replicas"][0]["inference_node_id"] == str(api.inference_node_id)


@pytest.mark.asyncio
async def test_a_deploy_whose_write_fails_reports_the_database_reason_and_creates_nothing(
    api: ServicesHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A failed write is not swallowed: the operator gets the database's own reason.

    The unique constraint that used to make this the common failure is gone (a deploy
    profile may back several services), so the guarantee is tested by failing the commit
    itself -- the detail must still carry the exception type and reach the operator.
    """

    async def failing_commit(self: AsyncSession) -> None:
        raise IntegrityError("INSERT INTO desired_inference_services", None, ValueError("disk full"))

    monkeypatch.setattr(AsyncSession, "commit", failing_commit)
    response = await api.deploy()
    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert "rtx6k/model-a" in detail
    assert "IntegrityError" in detail
    assert "disk full" in detail
    assert "no inference service was created" in detail
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []


@pytest.mark.asyncio
async def test_list_and_get_show_the_service_with_its_replicas(api: ServicesHarness) -> None:
    deployed, _ = await api.deployed()

    listed = await api.client.get("/api/v1/inference-services/list")
    assert listed.status_code == 200, listed.text
    (service,) = listed.json()["inference_services"]
    assert service["inference_service_id"] == deployed["inference_service_id"]
    assert service["deploy_profile_path"] == "rtx6k/model-a"
    assert len(service["replicas"]) == 1

    fetched = await api.client.post(
        "/api/v1/inference-services/get",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    assert fetched.status_code == 200, fetched.text
    assert fetched.json() == service

    missing = await api.client.post(
        "/api/v1/inference-services/get",
        json={"inference_service_id": str(uuid.uuid4())},
    )
    assert missing.status_code == 404
    assert "is not deployed" in missing.json()["detail"]


@pytest.mark.asyncio
async def test_undeploy_removes_the_service_and_its_replicas_and_keeps_the_weights(
    api: ServicesHarness,
) -> None:
    deployed, _ = await api.deployed()
    api.service.push_desired_state.reset_mock()

    response = await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    assert response.status_code == 204, response.text
    # The replica is marked removed, not deleted: it stays listed as Stopping, with its
    # GPU booking, until the node confirms the stop.
    async with api.sessions() as session:
        (replica,) = (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
        assert replica.removal_requested_at is not None
        assert len((await session.scalars(select(DesiredInferenceServiceRow))).all()) == 1
        assert (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all() != []
        weights = (await session.scalars(select(DesiredInferenceNodeCachedFileSetRow))).all()
    assert [weight.cache_key for weight in weights] == [MODEL_A_WEIGHT_ID]
    api.service.push_desired_state.assert_awaited_once()
    listed = (await api.client.get("/api/v1/inference-services/list")).json()
    (service,) = listed["inference_services"]
    (stopping,) = service["replicas"]
    assert stopping["deploy_stage"] == "STOPPING"
    assert stopping["deploy_stage_reason"].endswith("; the inference node is stopping it")
    assert stopping["deploy_stage_reason"].startswith("Undeployed at ")

    # The node's snapshot no longer contains the replica: the stop is confirmed, and the
    # replica and its service go.
    await _node_confirms_the_stops(api)
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []
        assert (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all() == []
        assert (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all() == []

    missing = await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    assert missing.status_code == 404


@pytest.mark.asyncio
async def test_restart_stamps_the_replica_and_retry_forces_a_new_revision(
    api: ServicesHarness,
) -> None:
    deployed, _ = await api.deployed()
    replica_id = deployed["replicas"][0]["inference_service_replica_id"]
    async with api.sessions() as session:
        before = await session.get(DesiredInferenceServiceReplicaRow, replica_id)
        assert before.restarted_at is None
        deployment_plan_digest = before.deployment_plan_digest
    api.service.push_desired_state.reset_mock()

    restarted = await api.client.post(
        "/api/v1/inference-services/replicas/restart",
        json={"inference_service_replica_ids": [replica_id]},
    )
    assert restarted.status_code == 202, restarted.text
    async with api.sessions() as session:
        after = await session.get(DesiredInferenceServiceReplicaRow, replica_id)
    first_stamp = after.restarted_at
    assert first_stamp is not None
    # A restart runs the same plan again; nothing is rendered anew.
    assert after.deployment_plan_digest == deployment_plan_digest
    api.service.push_desired_state.assert_awaited_once()
    assert api.service.push_desired_state.await_args.kwargs.get("force_new_revision") in (
        None,
        False,
    )

    # Every call restarts: a new stamp changes the fingerprint again.
    again = await api.client.post(
        "/api/v1/inference-services/replicas/restart",
        json={"inference_service_replica_ids": [replica_id]},
    )
    assert again.status_code == 202
    async with api.sessions() as session:
        after_again = await session.get(DesiredInferenceServiceReplicaRow, replica_id)
    assert after_again.restarted_at != first_stamp

    api.service.push_desired_state.reset_mock()
    retried = await api.client.post(
        "/api/v1/inference-services/replicas/retry",
        json={"inference_service_replica_ids": [replica_id]},
    )
    assert retried.status_code == 202, retried.text
    assert api.service.push_desired_state.await_args.kwargs["force_new_revision"] is True

    unknown = await api.client.post(
        "/api/v1/inference-services/replicas/retry",
        json={"inference_service_replica_ids": [str(uuid.uuid4())]},
    )
    assert unknown.status_code == 404
    assert "is not deployed" in unknown.json()["detail"]


@pytest.mark.asyncio
async def test_an_artifact_a_replica_still_needs_cannot_be_removed(
    api: ServicesHarness,
) -> None:
    deployed, _ = await api.deployed()
    replica_id = deployed["replicas"][0]["inference_service_replica_id"]

    weight = await api.client.post(
        "/api/v1/inference-nodes/cached-file-sets/remove",
        json={
            "inference_node_id": str(api.inference_node_id),
            "provider": "onprem-ai",
            "cache_key": MODEL_A_WEIGHT_ID,
        },
    )
    assert weight.status_code == 409, weight.text
    assert replica_id in weight.json()["detail"]
    # The operator undeploys an inference service, not a replica, so the 409 names the
    # owning service; ids read as a list, never as a Python list repr.
    assert deployed["inference_service_id"] in weight.json()["detail"]
    assert "[" not in weight.json()["detail"]

    image = await api.client.post(
        "/api/v1/inference-nodes/model-artifacts/model-images/remove",
        json={
            "inference_node_id": str(api.inference_node_id),
            "model_image_id": VLLM_IMAGE,
        },
    )
    assert image.status_code == 409, image.text
    assert replica_id in image.json()["detail"]
    assert deployed["inference_service_id"] in image.json()["detail"]
    assert "[" not in image.json()["detail"]

    # While the undeployed replica stops, its engine still reads the artifact: the
    # refusal says to wait for the stop.
    await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    stopping = await api.client.post(
        "/api/v1/inference-nodes/cached-file-sets/remove",
        json={
            "inference_node_id": str(api.inference_node_id),
            "provider": "onprem-ai",
            "cache_key": MODEL_A_WEIGHT_ID,
        },
    )
    assert stopping.status_code == 409, stopping.text
    assert "the inference node is stopping them" in stopping.json()["detail"]
    assert "undeploy inference services" not in stopping.json()["detail"]

    # Once the stop is confirmed the artifacts are the operator's to remove again.
    await _node_confirms_the_stops(api)
    weight_again = await api.client.post(
        "/api/v1/inference-nodes/cached-file-sets/remove",
        json={
            "inference_node_id": str(api.inference_node_id),
            "provider": "onprem-ai",
            "cache_key": MODEL_A_WEIGHT_ID,
        },
    )
    assert weight_again.status_code == 200, weight_again.text


@pytest.mark.asyncio
async def test_a_refused_replica_keeps_its_reason_across_the_next_node_snapshot(
    api: ServicesHarness,
) -> None:
    """The node refuses a replica, then reports a complete view that does not mention it
    -- it never tracks a replica it refused. The refusal is the only durable record of
    why nothing is happening, so ``/get`` and the inventory must still carry it."""
    from control_plane.inference_nodes import InferenceNodeRegistry
    from control_plane.inference_service_inventory import build_inference_service_inventory
    from onprem_ai.platform.v1 import inference_management_pb2 as pb

    view, _ = await api.deployed()
    replica_id = view["replicas"][0]["inference_service_replica_id"]

    registry = InferenceNodeRegistry(
        api.sessions,
        control_plane_notification_bus=api.bus,
        observed_progress_cache=api.progress_cache,
    )
    await registry.record_desired_state_result(
        inference_node_id=api.inference_node_id,
        inference_node_session_id=api.inference_node_session_id,
        desired_state_result=pb.DesiredStateResult(
            desired_state_revision=1,
            state=pb.APPLY_STATE_RECONCILING,
            resources=[
                pb.ResourceResult(
                    resource_id=replica_id,
                    kind=pb.RESOURCE_KIND_INFERENCE_SERVICE_REPLICA,
                    phase=pb.RESOURCE_PHASE_FAILED,
                    error=pb.ErrorDetail(
                        code="inference-service-replica-spec-invalid",
                        message="gpu.device_ids names GPU-missing, which this node has no",
                        retryable=False,
                    ),
                )
            ],
        ),
    )
    await registry.record_snapshot(
        pb.NodeSnapshot(snapshot_id="s1", inference_node_id=str(api.inference_node_id)),
        api.inference_node_session_id,
    )

    got = await api.client.post(
        "/api/v1/inference-services/get",
        json={"inference_service_id": view["inference_service_id"]},
    )
    assert got.status_code == 200, got.text
    (replica,) = got.json()["replicas"]
    assert replica["phase"] == "INFERENCE_SERVICE_REPLICA_PHASE_FAILED"
    assert "GPU-missing" in replica["error"]["message"]

    async with api.sessions() as session:
        inventory = await build_inference_service_inventory(session, api.progress_cache)
    inventoried = inventory.inference_nodes_by_id[str(api.inference_node_id)]
    inventoried_replica = inventoried.inference_service_replicas_by_id[replica_id]
    assert inventoried_replica.phase == "INFERENCE_SERVICE_REPLICA_PHASE_FAILED"
    assert "GPU-missing" in inventoried_replica.error.message


@pytest.mark.asyncio
async def test_deploy_locks_the_inference_node_row_so_gpu_checks_serialize(
    api: ServicesHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Two deploys of different entries onto the same GPU must not both pass the holder
    check and both commit. Reading the node row ``FOR UPDATE`` at the start of the deploy
    transaction is what serializes them, exactly as the desired-state builder does.

    SQLite, which these tests run on, has no row locks and ignores the clause, so no test
    here can prove the serialization itself; what is asserted is that the statement the
    deploy issues carries ``FOR UPDATE`` when it reaches PostgreSQL.
    """
    from sqlalchemy.dialects import postgresql
    from sqlalchemy.sql import Select

    executed: list = []
    original_scalar = AsyncSession.scalar

    async def recording_scalar(self, statement, *args, **kwargs):
        executed.append(statement)
        return await original_scalar(self, statement, *args, **kwargs)

    monkeypatch.setattr(AsyncSession, "scalar", recording_scalar)
    response = await api.deploy()
    assert response.status_code == 202, response.text

    compiled = [
        str(statement.compile(dialect=postgresql.dialect()))
        for statement in executed
        if isinstance(statement, Select)
    ]
    node_reads = [sql for sql in compiled if "FROM inference_nodes" in sql]
    assert node_reads, compiled
    assert any("FOR UPDATE" in sql for sql in node_reads), node_reads


@pytest.mark.asyncio
async def test_the_deploy_response_says_which_node_runs_the_replica_and_what_it_allocated(
    api: ServicesHarness,
) -> None:
    """Before the node reports anything, the only answer to "where does this run and on
    which GPUs?" is the desired replica; the view carries it."""
    view, _ = await api.deployed()
    (replica,) = view["replicas"]
    assert replica["inference_node_id"] == str(api.inference_node_id)
    assert replica["desired_gpu_allocations"] == [
        {
            "gpu_uuid": GPU_UUID,
            "vram_allocated_bytes": 8 * GIB,
            # The share the deploy wrote from the 8 GiB booking, of the 96 GiB GPU.
            "vram_engine_limit_bytes": int(engine_memory_share(8 * GIB, CAPACITY_BYTES) * CAPACITY_BYTES),
            # Nothing is measured until the node reports.
            "vram_used_bytes": None,
            "vram_used_above_allocated": False,
        }
    ]
    # Nothing is measured until the node reports.
    assert replica["gpu_allocations"] == []


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("removed_field", "value"),
    [
        ("vram_allocation_bytes", 8 * (1 << 30)),
        ("phase_time_limits", {"model_loading_seconds": 3600}),
        ("memory_profile", 1),
    ],
)
async def test_a_removed_deploy_override_is_refused_by_name(
    api: ServicesHarness, removed_field: str, value: object
) -> None:
    """The deploy request carries no per-GPU memory share, phase time limits, or memory
    profile: the node's engine sizes itself to the GPUs it holds and the node owns its
    phase time limits per engine. A caller still sending one learns which field it is
    rather than having it silently ignored, and nothing is deployed."""
    response = await api.deploy(**{removed_field: value})
    assert response.status_code == 422, response.text
    assert removed_field in response.text
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all() == []


@pytest.mark.asyncio
async def test_the_same_gpu_named_twice_is_refused_by_name(api: ServicesHarness) -> None:
    """A repeated UUID would hold the same GPU twice under one replica and
    read as two GPUs everywhere after; it is refused before the node's inventory is even
    consulted, so the reason is the operator's typo rather than a missing GPU."""
    response = await api.deploy(gpu_uuids=[GPU_UUID, GPU_UUID])
    assert response.status_code == 422, response.text
    assert GPU_UUID in response.json()["detail"]


@pytest.mark.asyncio
async def test_list_and_get_leave_out_the_replicas_of_a_removed_inference_node(
    api: ServicesHarness,
) -> None:
    """A removed inference node is out of the fleet an operator reads, exactly as the
    ``inference_service_inventory`` channel already treats it; its replicas go with it."""
    deployed, _ = await api.deployed()
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.administrative_state = "removed"
        await session.commit()

    listed = await api.client.get("/api/v1/inference-services/list")
    assert listed.status_code == 200, listed.text
    (service,) = listed.json()["inference_services"]
    assert service["replicas"] == []

    got = await api.client.post(
        "/api/v1/inference-services/get",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    assert got.status_code == 200, got.text
    assert got.json()["replicas"] == []


@pytest.mark.asyncio
async def test_a_service_undeployed_by_a_racing_request_answers_404_not_500(
    api: ServicesHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The view list is empty only when the service went away between the two reads; the
    operator gets the same 404 they would have had a moment earlier, never a 500."""
    from control_plane import inference_services

    deployed, _ = await api.deployed()

    async def no_views(*_args, **_kwargs):
        return []

    monkeypatch.setattr(inference_services, "inference_service_views", no_views)
    got = await api.client.post(
        "/api/v1/inference-services/get",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    assert got.status_code == 404, got.text
    assert deployed["inference_service_id"] in got.json()["detail"]


def _eight_gpu_hardware_inventory() -> dict[str, Any]:
    """An inference node with eight GPUs of 96 GiB each, GPU-0 to GPU-7."""
    inventory = hardware_inventory_row(gpu_uuid="GPU-0", capacity_bytes=CAPACITY_BYTES)
    template = inventory["compute_devices"][0]
    inventory["compute_devices"] = [
        {**template, "compute_device_id": f"gpu-{index}", "provider_device_id": f"GPU-{index}"}
        for index in range(8)
    ]
    return inventory


async def _give_eight_gpus(api: ServicesHarness, inference_node_id: uuid.UUID) -> None:
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, inference_node_id)
        inference_node.hardware_inventory = _eight_gpu_hardware_inventory()
        await session.commit()


@pytest.mark.asyncio
async def test_one_service_runs_replicas_on_several_nodes_and_several_per_node(
    api: ServicesHarness,
) -> None:
    """The topology the list exists for: two replicas on one node and one on another,
    all one inference service, each on its own GPUs with its own plan, and every
    affected inference node told once."""
    other_node_id = await _second_node(api)
    await _give_eight_gpus(api, api.inference_node_id)
    await _give_eight_gpus(api, other_node_id)

    view, warnings = await api.deployed(
        replicas=[
            {"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-0"]},
            {"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-1"]},
            {"inference_node_id": str(other_node_id), "gpu_uuids": ["GPU-0"]},
        ]
    )

    assert warnings == []
    assert sorted(
        (replica["inference_node_id"], replica["desired_gpu_allocations"][0]["gpu_uuid"])
        for replica in view["replicas"]
    ) == sorted(
        [
            (str(api.inference_node_id), "GPU-0"),
            (str(api.inference_node_id), "GPU-1"),
            (str(other_node_id), "GPU-0"),
        ]
    )
    async with api.sessions() as session:
        services = (await session.scalars(select(DesiredInferenceServiceRow))).all()
        replicas = (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
        weights = (await session.scalars(select(DesiredInferenceNodeCachedFileSetRow))).all()
    assert len(services) == 1
    assert len(replicas) == 3
    # Each GPU set renders its own plan: the plan names its GPUs.
    assert len({replica.deployment_plan_digest for replica in replicas}) == 2
    # Both nodes need the weights; each is desired once per node.
    assert sorted(str(weight.inference_node_id) for weight in weights) == sorted(
        [str(api.inference_node_id), str(other_node_id)]
    )
    assert api.service.push_desired_state.await_count == 2


@pytest.mark.asyncio
async def test_a_gpu_named_for_two_replicas_of_one_service_is_refused(
    api: ServicesHarness,
) -> None:
    """A GPU runs at most one replica of a service: the one GPU rule that refuses."""
    await _give_eight_gpus(api, api.inference_node_id)
    response = await api.deploy(
        replicas=[
            {"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-0", "GPU-1"]},
            {"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-1", "GPU-2"]},
        ]
    )
    assert response.status_code == 422, response.text
    detail = response.json()["detail"]
    assert "GPU GPU-1" in detail
    assert "replica 1 and for replica 2" in detail
    assert "A GPU runs at most one replica of an inference service" in detail
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []


@pytest.mark.asyncio
async def test_every_gpu_of_a_replica_records_the_vram_it_booked(
    api: ServicesHarness,
) -> None:
    """The booking is the profile's memory_bytes_per_device on each GPU, and the engine's
    own limit the share the deploy wrote from it (whatever the compose file's 0.42 said),
    recorded beside it."""
    await _give_eight_gpus(api, api.inference_node_id)
    _add_profile("two-gpus", "two-gpus", memory_bytes_per_device=40 * GIB, compose=test_profile_compose().replace(
        '"--gpu-memory-utilization", "0.08"', '"--gpu-memory-utilization", "0.42"'
    ).replace("count: 1", "count: 2"))
    marker = catalog_directory_for_tests() / "rtx6k" / "two-gpus" / "ai-deploy.yaml"
    marker.write_text(marker.read_text().replace("count: 1", "count: 2"))
    await import_default_model_catalog(api.sessions, api.object_store)

    _view, warnings = await api.deployed(
        deploy_profile_path="rtx6k/two-gpus", gpu_uuids=["GPU-3", "GPU-4"]
    )

    assert warnings == []
    async with api.sessions() as session:
        assignments = (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all()
    assert sorted(
        (row.gpu_uuid, row.vram_allocated_bytes, row.vram_engine_limit_bytes)
        for row in assignments
    ) == [
        ("GPU-3", 40 * GIB, int(engine_memory_share(40 * GIB, CAPACITY_BYTES) * CAPACITY_BYTES)),
        ("GPU-4", 40 * GIB, int(engine_memory_share(40 * GIB, CAPACITY_BYTES) * CAPACITY_BYTES)),
    ]


@pytest.mark.asyncio
async def test_an_engine_without_a_memory_flag_deploys_with_a_warning(
    api: ServicesHarness,
) -> None:
    _add_profile(
        "unlimited",
        "unlimited",
        compose=test_profile_compose().replace(', "--gpu-memory-utilization", "0.08"', ""),
    )
    await import_default_model_catalog(api.sessions, api.object_store)

    _view, warnings = await api.deployed(deploy_profile_path="rtx6k/unlimited")

    (unlimited_warning,) = warnings
    assert unlimited_warning["code"] == "engine.gpu-memory-limit"
    assert unlimited_warning["headline"] == "No VRAM limit"
    warning = unlimited_warning["message"]
    assert "sets no GPU memory limit of its own" in warning
    assert "8 GiB allocated on each GPU" in warning
    assert "Deploy it on GPUs nothing else runs on" in warning
    async with api.sessions() as session:
        (assignment,) = (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all()
    assert assignment.vram_allocated_bytes == 8 * GIB
    assert assignment.vram_engine_limit_bytes is None


@pytest.mark.asyncio
async def test_an_engine_taking_more_than_it_books_deploys_with_a_warning(
    api: ServicesHarness,
) -> None:
    _add_profile(
        "greedy",
        "greedy",
        # SGLang's share: the deploy runs it as written, so the checker judges it.
        compose=test_profile_compose().replace(
            '"--gpu-memory-utilization", "0.08"', '"--mem-fraction-static", "0.90"'
        ),
    )
    await import_default_model_catalog(api.sessions, api.object_store)

    _view, warnings = await api.deployed(deploy_profile_path="rtx6k/greedy")

    # The deploy profile checker's replica rule, on the chosen GPU's own memory.
    (engine_warning,) = warnings
    assert engine_warning["code"] == "replica.engine-gpu-memory"
    warning = engine_warning["message"]
    assert "is set to take 86.4 GiB of GPU" in warning
    assert "(0.9 of its 96 GiB)" in warning
    assert "books 8 GiB for the engine on each GPU" in warning
    assert "crowd out other replicas" in warning


@pytest.mark.asyncio
async def test_a_warning_names_the_replica_it_is_about(
    api: ServicesHarness,
) -> None:
    """In a request of several replicas, each warning starts with the replica it is
    about -- its place in the operator's list and its node -- so the operator knows
    which entry to change: here GPU-1 already carries 60 GiB of another service, and
    only the second replica, placed there, is warned about."""
    await _give_eight_gpus(api, api.inference_node_id)
    _add_profile("big", "big", memory_bytes_per_device=60 * GIB, compose=test_profile_compose().replace('"0.08"', '"0.62"'))
    await import_default_model_catalog(api.sessions, api.object_store)
    await api.deployed(deploy_profile_path="rtx6k/big", gpu_uuids=["GPU-1"])

    _view, warnings = await api.deployed(
        deploy_profile_path="rtx6k/big",
        replicas=[
            {"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-0"]},
            {"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-1"]},
        ],
    )

    (vram_warning,) = warnings
    assert vram_warning["code"] == "gpu-vram-insufficient"
    assert vram_warning["headline"].startswith("Replica 2 on ")
    assert vram_warning["headline"].endswith(": Not enough VRAM")
    warning = vram_warning["message"]
    assert warning.startswith("Replica 2 on ")
    assert "GPU GPU-1" in warning
    assert "Cause: 36 GiB free of 96 GiB, needs 60 GiB" in warning
    assert "60 GiB allocated to other replicas" in warning


async def _propose(api: ServicesHarness, **body: Any) -> dict[str, Any]:
    response = await api.client.post(
        "/api/v1/inference-services/propose-replica-placement",
        json={"model_catalog_id": TEST_MODEL_CATALOG_ID, "deploy_profile_path": "rtx6k/model-a", **body},
    )
    assert response.status_code == 200, response.text
    return response.json()


def _node_view(proposal: dict[str, Any], inference_node_id: uuid.UUID) -> dict[str, Any]:
    (view,) = [
        node for node in proposal["inference_nodes"]
        if node["inference_node_id"] == str(inference_node_id)
    ]
    return view


async def _add_named_node(api: ServicesHarness, display_name: str) -> uuid.UUID:
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(api.sessions, inference_node_id, display_name=display_name)
    await _give_eight_gpus(api, inference_node_id)
    return inference_node_id


@pytest.mark.asyncio
async def test_the_proposal_counts_how_many_replicas_fit_on_every_node(
    api: ServicesHarness,
) -> None:
    """A two-GPU profile on two eight-GPU nodes: four replicas fit on each, eight in
    all, and every GPU says what it has."""
    _add_profile("two-gpus", "two-gpus", memory_bytes_per_device=40 * GIB, compose=test_profile_compose().replace(
        '"0.08"', '"0.42"'
    ).replace("count: 1", "count: 2"))
    marker = catalog_directory_for_tests() / "rtx6k" / "two-gpus" / "ai-deploy.yaml"
    marker.write_text(
        marker.read_text()
        .replace("count: 1", "count: 2")
        .replace("  short_description:", "  logo: assets/logo.svg\n  short_description:", 1)
    )
    assert "logo: assets/logo.svg" in marker.read_text()
    (marker.parent / "assets").mkdir()
    (marker.parent / "assets" / "logo.svg").write_text(
        '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"/>\n'
    )
    await import_default_model_catalog(api.sessions, api.object_store)
    await _give_eight_gpus(api, api.inference_node_id)
    other = await _add_named_node(api, "gpu-2")

    proposal = await _propose(api, deploy_profile_path="rtx6k/two-gpus")

    assert proposal["gpu_count_per_replica"] == 2
    # The deploy page titles itself from the answer: opened from a link, it has no
    # card to read the name from.
    assert proposal["deploy_profile_display_name"] == "Test Model"
    assert proposal["deploy_profile_display_subtitle"] == "Test subtitle"
    # The logo is the profile's own file, served at the revision the catalog lists.
    assert proposal["deploy_profile_display_logo_url"].startswith(
        "/api/v1/model-catalog/deploy-profiles/read-logo?model_catalog_id="
    )
    assert "deploy_profile_path=rtx6k%2Ftwo-gpus" in proposal["deploy_profile_display_logo_url"]
    assert "model_catalog_revision_id=" in proposal["deploy_profile_display_logo_url"]
    assert proposal["vram_allocated_bytes_per_gpu"] == 40 * GIB
    assert proposal["profile_warnings"] == []
    assert proposal["replicas_that_still_fit"] == 8
    for inference_node_id in (api.inference_node_id, other):
        node = _node_view(proposal, inference_node_id)
        assert node["unusable_reasons"] == []
        assert node["replicas_that_fit"] == 4
        assert len(node["gpus"]) == 8
        gpu = node["gpus"][0]
        assert gpu["vram"]["total_vram_bytes"] == CAPACITY_BYTES
        assert gpu["free_vram_after_draft_bytes"] == CAPACITY_BYTES
        assert gpu["ineligibility_reasons"] == []
        assert gpu["drafted_replica_number"] is None


@pytest.mark.asyncio
async def test_automatic_placement_spreads_across_nodes_then_fills_free_gpus_first(
    api: ServicesHarness,
) -> None:
    """Three replicas on two nodes land 2 + 1, never 3 + 0; on each node the GPUs with
    nothing allocated are taken before a GPU another service already books."""
    await _give_eight_gpus(api, api.inference_node_id)
    other = await _add_named_node(api, "gpu-2")
    # Another service already books GPU-0 of the first node.
    _add_profile("other", "other")
    await import_default_model_catalog(api.sessions, api.object_store)
    await api.deployed(deploy_profile_path="rtx6k/other", gpu_uuids=["GPU-0"])

    proposal = await _propose(api, replica_count_to_add=3)

    placed = [
        (replica["inference_node_id"], replica["gpu_uuids"]) for replica in proposal["proposed_replicas"]
    ]
    assert len(placed) == 3
    per_node = {str(api.inference_node_id): 0, str(other): 0}
    for inference_node_id, _gpus in placed:
        per_node[inference_node_id] += 1
    assert sorted(per_node.values()) == [1, 2]
    first_node_gpus = [gpus for node_id, gpus in placed if node_id == str(api.inference_node_id)]
    assert ["GPU-0"] not in first_node_gpus
    assert all(replica["warnings"] == [] for replica in proposal["proposed_replicas"])
    # 8 + 8 GPUs, minus the three placed: GPU-0 still fits one (8 of 96 GiB booked).
    assert proposal["replicas_that_still_fit"] == 13


@pytest.mark.asyncio
async def test_automatic_placement_leaves_out_a_node_in_maintenance_and_the_page_says_why(
    api: ServicesHarness,
) -> None:
    """A node in maintenance takes a replica the operator places there, which starts
    when maintenance ends; automatic placement chooses a node that serves now."""
    from control_plane.models import ObservedInferenceNodeMaintenanceRow

    await _give_eight_gpus(api, api.inference_node_id)
    other = await _add_named_node(api, "gpu-2")
    await _give_eight_gpus(api, other)
    now = datetime.now(UTC)
    async with api.sessions() as session:
        session.add(
            ObservedInferenceNodeMaintenanceRow(
                inference_node_id=api.inference_node_id, phase="in-maintenance", reason="operator-requested",
                requester_kind="node-command-user", changed_at=now, observed_at=now,
            )
        )
        await session.commit()

    proposal = await _propose(api, replica_count_to_add=2)

    assert {replica["inference_node_id"] for replica in proposal["proposed_replicas"]} == {str(other)}
    notes = {node["inference_node_id"]: node["maintenance_note"] for node in proposal["inference_nodes"]}
    assert notes[str(other)] is None
    note = notes[str(api.inference_node_id)]
    assert note is not None and "starts when its maintenance ends" in note
    held_node = next(node for node in proposal["inference_nodes"] if node["inference_node_id"] == str(api.inference_node_id))
    assert held_node["unusable_reasons"] == []
    # The automatic count leaves it out; its own row still says what fits by hand.
    other_node = next(node for node in proposal["inference_nodes"] if node["inference_node_id"] == str(other))
    assert proposal["replicas_that_still_fit"] == other_node["replicas_that_fit"]
    assert held_node["replicas_that_fit"] > 0


@pytest.mark.asyncio
async def test_a_drafted_gpu_is_not_offered_again_and_says_which_entry_holds_it(
    api: ServicesHarness,
) -> None:
    await _give_eight_gpus(api, api.inference_node_id)
    proposal = await _propose(
        api,
        draft_replicas=[{"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-2"]}],
        replica_count_to_add=7,
    )
    node = _node_view(proposal, api.inference_node_id)
    (gpu_2,) = [gpu for gpu in node["gpus"] if gpu["gpu_uuid"] == "GPU-2"]
    assert gpu_2["drafted_replica_number"] == 1
    assert "Already used by a replica in the Replicas list" in gpu_2["ineligibility_reasons"]
    proposed_gpus = sorted(
        gpu for replica in proposal["proposed_replicas"] for gpu in replica["gpu_uuids"]
    )
    assert "GPU-2" not in proposed_gpus
    assert len(proposed_gpus) == 7
    assert proposal["replicas_that_still_fit"] == 0
    # Every replica asked for was placed: a full machine is no failure.
    assert proposal["automatic_placement_shortfall_reason"] is None


@pytest.mark.asyncio
async def test_a_gpu_short_of_free_vram_is_not_eligible_and_says_why(
    api: ServicesHarness,
) -> None:
    await _give_eight_gpus(api, api.inference_node_id)
    _add_profile("big", "big", memory_bytes_per_device=90 * GIB, compose=test_profile_compose().replace('"0.08"', '"0.94"'))
    await import_default_model_catalog(api.sessions, api.object_store)
    await api.deployed(gpu_uuids=["GPU-5"])  # 8 GiB booked on GPU-5

    proposal = await _propose(api, deploy_profile_path="rtx6k/big")

    node = _node_view(proposal, api.inference_node_id)
    (gpu_5,) = [gpu for gpu in node["gpus"] if gpu["gpu_uuid"] == "GPU-5"]
    assert gpu_5["ineligibility_reasons"] == ["88 GiB free, this model allocates 90 GiB"]
    assert node["replicas_that_fit"] == 7


@pytest.mark.asyncio
async def test_a_drafted_entry_carries_the_warnings_the_deploy_would_give(
    api: ServicesHarness,
) -> None:
    """The dialog shows each entry's warnings before the deploy, judged exactly as the
    deploy judges them: here a GPU count other than the profile's."""
    await _give_eight_gpus(api, api.inference_node_id)
    proposal = await _propose(
        api,
        draft_replicas=[
            {"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-0", "GPU-1"]}
        ],
    )
    (draft,) = proposal["draft_replicas"]
    (draft_warning,) = draft["warnings"]
    assert draft_warning["code"] == "replica.gpu-count"
    assert "qualified on 1 " in draft_warning["message"]
    assert "but 2 were selected" in draft_warning["message"]


@pytest.mark.asyncio
async def test_each_node_says_whether_it_is_connected(api: ServicesHarness) -> None:
    """The deploy page lists a node without a live connection by its name alone, as
    disconnected: the control plane says which ones those are."""
    await _give_eight_gpus(api, api.inference_node_id)
    other = await _add_named_node(api, "gpu-2")
    async with api.sessions() as session:
        await session.execute(
            update(InferenceNodeSessionRow)
            .where(InferenceNodeSessionRow.inference_node_id == other)
            .values(ended_at=datetime.now(UTC))
        )
        await session.commit()

    proposal = await _propose(api)

    assert _node_view(proposal, api.inference_node_id)["connected"] is True
    disconnected = _node_view(proposal, other)
    assert disconnected["connected"] is False
    assert disconnected["connection_status"] != "connected"
    assert "gpu-2 is not connected to the control plane" in disconnected["unusable_reasons"]


@pytest.mark.asyncio
async def test_an_unusable_node_says_every_reason_and_fits_nothing(
    api: ServicesHarness,
) -> None:
    await _give_eight_gpus(api, api.inference_node_id)
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.execution_class = "EXECUTION_CLASS_DIRECT_PROCESS"
        await session.execute(
            delete(InferenceNodeDeploymentPlanFormatVersionRow).where(
                InferenceNodeDeploymentPlanFormatVersionRow.inference_node_id
                == api.inference_node_id
            )
        )
        await session.commit()

    proposal = await _propose(api, replica_count_to_add=2)

    node = _node_view(proposal, api.inference_node_id)
    assert node["unusable_reasons"] == [
        "gpu-1 runs models as host processes, not containers",
        "gpu-1 runs software too old for this control plane's deployments; update it under Servers",
    ]
    assert node["replicas_that_fit"] == 0
    assert proposal["proposed_replicas"] == []
    assert proposal["replicas_that_still_fit"] == 0


@pytest.mark.asyncio
async def test_an_engine_without_a_memory_flag_is_a_profile_warning(
    api: ServicesHarness,
) -> None:
    _add_profile(
        "unlimited",
        "unlimited",
        compose=test_profile_compose().replace(', "--gpu-memory-utilization", "0.08"', ""),
    )
    await import_default_model_catalog(api.sessions, api.object_store)

    proposal = await _propose(api, deploy_profile_path="rtx6k/unlimited", replica_count_to_add=1)

    (warning,) = proposal["profile_warnings"]
    assert warning["code"] == "engine.gpu-memory-limit"
    assert "sets no GPU memory limit of its own" in warning["message"]
    # Said once for the profile, not once per replica.
    (replica,) = proposal["proposed_replicas"]
    assert replica["warnings"] == []


@pytest.mark.asyncio
async def test_the_proposal_books_nothing(api: ServicesHarness) -> None:
    await _propose(api, replica_count_to_add=1)
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []
    api.service.push_desired_state.assert_not_awaited()


@pytest.mark.asyncio
async def test_begin_deploy_mints_a_fresh_request_id_that_deploys_once(
    api: ServicesHarness,
) -> None:
    # The control plane mints the id, so no browser needs a random-UUID source of its
    # own (a plain-http LAN address has none).
    first = await api.client.post("/api/v1/inference-services/begin-deploy")
    second = await api.client.post("/api/v1/inference-services/begin-deploy")
    assert first.status_code == 200, first.text
    first_id = first.json()["deploy_request_id"]
    assert uuid.UUID(first_id).version == 4
    assert second.json()["deploy_request_id"] != first_id
    # Minting writes nothing.
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []

    deployed, _ = await api.deployed(deploy_request_id=first_id)
    again, _ = await api.deployed(deploy_request_id=first_id)
    assert again["inference_service_id"] == deployed["inference_service_id"]


#: The fields of a listed profile that carry what the deploy profile checker found.
#: The listing carries counts only; the sentences live in the check report.
LISTED_CHECK_FIELDS = {"check_errors", "check_warnings"}


@pytest.mark.asyncio
async def test_one_profile_finding_comes_from_the_checker_on_every_surface(
    api: ServicesHarness,
) -> None:
    """One profile whose engine takes other memory than it allocates, followed through
    every surface that shows a finding about it: the check report, the model listing,
    the deploy page's proposal and the deploy. Each must carry the checker's finding
    (rule ``replica.engine-gpu-memory``) and no finding of its own making, so a second
    copy of a profile rule anywhere outside the checker fails here."""
    _add_profile(
        "greedy-listed",
        "greedy-listed",
        # SGLang's share: the deploy runs it as written, so the checker judges it.
        compose=test_profile_compose().replace(
            '"--gpu-memory-utilization", "0.08"', '"--mem-fraction-static", "0.90"'
        ),
    )
    await import_default_model_catalog(api.sessions, api.object_store)

    # The check report: the one place the sentence is written.
    checked = await api.client.post(
        "/api/v1/model-catalog/deploy-profiles/check",
        json={"model_catalog_id": TEST_MODEL_CATALOG_ID, "deploy_profile_path": "rtx6k/greedy-listed"},
    )
    assert checked.status_code == 200, checked.text
    (finding,) = [
        problem
        for problem in checked.json()["problems"]
        if problem["rule_id"] == "replica.engine-gpu-memory"
    ]
    assert "take 86 GiB of each NVIDIA RTX PRO 6000 Blackwell" in finding["message"]
    assert "books 8 GiB for the engine" in finding["message"]
    baseline = await api.client.post(
        "/api/v1/model-catalog/deploy-profiles/check",
        json={"model_catalog_id": TEST_MODEL_CATALOG_ID, "deploy_profile_path": "rtx6k/model-a"},
    )
    assert baseline.status_code == 200, baseline.text
    # The fixture profile's engine takes what it allocates (0.08 of 95.6 GiB is 7.6 GiB).
    assert "replica.engine-gpu-memory" not in {
        problem["rule_id"] for problem in baseline.json()["problems"]
    }

    # The listing: the checker's counts and nothing else about findings, so a card can
    # only point at the report, never print a finding of its own.
    listed = await api.client.get("/api/v1/model-catalog/deploy-profiles/list")
    assert listed.status_code == 200, listed.text
    by_id = {profile["deploy_profile_path"]: profile for profile in listed.json()["deploy_profiles"]}
    greedy = by_id["rtx6k/greedy-listed"]
    finding_fields = {
        key
        for key in greedy
        if key.startswith("check_") or "warning" in key or "problem" in key or "finding" in key
    }
    assert finding_fields == LISTED_CHECK_FIELDS, finding_fields
    assert greedy["check_warnings"] == by_id["rtx6k/model-a"]["check_warnings"] + 1
    assert finding["message"] not in listed.text

    # The deploy page's proposal: once per replica, the checker's sentence, word for word.
    proposal = await _propose(
        api, deploy_profile_path="rtx6k/greedy-listed", replica_count_to_add=1
    )
    (proposed,) = proposal["proposed_replicas"]
    (on_the_replica,) = [
        warning for warning in proposed["warnings"] if "is set to take" in warning["message"]
    ]
    assert "is set to take 86.4 GiB of GPU" in on_the_replica["message"]
    assert "books 8 GiB for the engine on each GPU" in on_the_replica["message"]
    # Said for the replica, not a second time for the profile.
    assert not any(
        "take 86" in warning["message"] for warning in proposal["profile_warnings"]
    )

    # The deploy: the same finding, and the profile stays deployable.
    _view, warnings = await api.deployed(deploy_profile_path="rtx6k/greedy-listed")
    (deploy_warning,) = [warning for warning in warnings if "is set to take" in warning["message"]]
    assert deploy_warning == on_the_replica


@pytest.mark.asyncio
async def test_a_restart_is_audited_with_the_replica_the_model_and_who_asked(
    api: ServicesHarness,
) -> None:
    deployed, _ = await api.deployed()
    replica_id = deployed["replicas"][0]["inference_service_replica_id"]
    restarted = await api.client.post(
        "/api/v1/inference-services/replicas/restart",
        json={"inference_service_replica_ids": [replica_id]},
    )
    assert restarted.status_code == 202, restarted.text
    async with api.sessions() as session:
        records = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-service-replica.restart"
                )
            )
        ).all()
    [record] = records
    assert record.outcome == "succeeded"
    assert record.actor_kind == "user"
    assert record.actor_username == "operator"
    assert record.inference_node_id == api.inference_node_id
    assert {"kind": "inference-service-replica", "id": replica_id} in record.targets
    assert {
        "kind": "inference-service",
        "id": deployed["inference_service_id"],
    } in record.targets
    assert record.parameters["routing_model_id"] == deployed["routing_model_id"]
    # The typed column the Status page's timeline places the restart by.
    assert record.routing_model_id == deployed["routing_model_id"]
    assert record.trigger["route"] == "/api/v1/inference-services/replicas/restart"


@pytest.mark.asyncio
async def test_a_deploy_is_audited_with_its_routing_model(api: ServicesHarness) -> None:
    deployed, _ = await api.deployed()
    async with api.sessions() as session:
        [record] = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-service.deploy"
                )
            )
        ).all()
    assert record.routing_model_id == deployed["routing_model_id"]


def test_the_restart_route_declares_its_audit_action() -> None:
    """The declaration is what makes a refused or failed restart audited too; the
    mechanism itself is pinned in test_audit_refusals.py."""
    from control_plane.audit_refusals import AUDIT_ACTION_KEY
    from control_plane.inference_services import router

    [route] = [
        route
        for route in router.routes
        if getattr(route, "path", "").endswith("/replicas/restart")
    ]
    assert (route.openapi_extra or {}).get(AUDIT_ACTION_KEY) == "inference-service-replica.restart"


@pytest.mark.asyncio
async def test_the_proposal_lists_the_profiles_running_services(
    api: ServicesHarness,
) -> None:
    """The deploy page offers each running service of the profile to add to, oldest
    first, with its replica count and nodes; another profile's service is not one."""
    await _give_eight_gpus(api, api.inference_node_id)
    first, _ = await api.deployed(gpu_uuids=["GPU-0"])
    second, _ = await api.deployed(
        replicas=[
            {"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-1"]},
            {"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-2"]},
        ]
    )
    await api.deployed(deploy_profile_path="rtx6k/converted", gpu_uuids=["GPU-3"])

    proposal = await _propose(api)

    services = proposal["existing_inference_services"]
    assert [service["inference_service_id"] for service in services] == [
        first["inference_service_id"],
        second["inference_service_id"],
    ]
    assert [service["replica_count"] for service in services] == [1, 2]
    assert services[0]["inference_node_display_names"] == [
        _node_view(proposal, api.inference_node_id)["display_name"]
    ]


@pytest.mark.asyncio
async def test_a_proposal_for_a_service_of_another_profile_is_refused(
    api: ServicesHarness,
) -> None:
    other, _ = await api.deployed(deploy_profile_path="rtx6k/converted")
    response = await api.client.post(
        "/api/v1/inference-services/propose-replica-placement",
        json={
            "model_catalog_id": TEST_MODEL_CATALOG_ID, "deploy_profile_path": "rtx6k/model-a",
            "inference_service_id": other["inference_service_id"],
        },
    )
    assert response.status_code == 404, response.text
    assert "Choose another service or a new one" in response.json()["detail"]


@pytest.mark.asyncio
async def test_ticked_gpus_are_cut_into_replicas_node_by_node(api: ServicesHarness) -> None:
    """Four ticked GPUs of a two-GPU profile are two replicas on that node, in the
    order the node lists its GPUs; ticking books nothing."""
    await _give_eight_gpus(api, api.inference_node_id)
    _add_profile("two", "two", compose=test_profile_compose().replace("count: 1", "count: 2"))
    marker = catalog_directory_for_tests() / "rtx6k" / "two" / "ai-deploy.yaml"
    marker.write_text(marker.read_text().replace("count: 1", "count: 2"))
    await import_default_model_catalog(api.sessions, api.object_store)

    proposal = await _propose(
        api,
        deploy_profile_path="rtx6k/two",
        selected_gpus=[{
            "inference_node_id": str(api.inference_node_id),
            "gpu_uuids": ["GPU-5", "GPU-0", "GPU-3", "GPU-1"],
        }],
    )

    assert proposal["selection_unusable_reason"] is None
    assert [replica["gpu_uuids"] for replica in proposal["selected_replicas"]] == [
        ["GPU-0", "GPU-1"],
        ["GPU-3", "GPU-5"],
    ]
    assert all(replica["warnings"] == [] for replica in proposal["selected_replicas"])
    assert _node_view(proposal, api.inference_node_id)["replicas_that_fit"] == 4


@pytest.mark.asyncio
async def test_a_selection_that_is_not_a_multiple_says_how_many_to_tick(
    api: ServicesHarness,
) -> None:
    await _give_eight_gpus(api, api.inference_node_id)
    _add_profile("two", "two", compose=test_profile_compose().replace("count: 1", "count: 2"))
    marker = catalog_directory_for_tests() / "rtx6k" / "two" / "ai-deploy.yaml"
    marker.write_text(marker.read_text().replace("count: 1", "count: 2"))
    await import_default_model_catalog(api.sessions, api.object_store)

    proposal = await _propose(
        api,
        deploy_profile_path="rtx6k/two",
        selected_gpus=[{"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-0", "GPU-1", "GPU-2"]}],
    )

    assert proposal["selected_replicas"] == []
    reason = proposal["selection_unusable_reason"]
    assert "3 GPUs ticked on" in reason
    assert "tick a multiple of 2" in reason


@pytest.mark.asyncio
async def test_a_selection_on_a_gpu_already_in_the_list_is_refused_by_name(
    api: ServicesHarness,
) -> None:
    await _give_eight_gpus(api, api.inference_node_id)
    proposal = await _propose(
        api,
        draft_replicas=[{"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-2"]}],
        selected_gpus=[{"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-2"]}],
    )
    assert proposal["selected_replicas"] == []
    assert "GPU GPU-2" in proposal["selection_unusable_reason"]
    assert "untick it" in proposal["selection_unusable_reason"]


@pytest.mark.asyncio
async def test_nothing_ticked_says_how_many_to_tick(api: ServicesHarness) -> None:
    proposal = await _propose(api)
    assert proposal["selected_replicas"] == []
    assert proposal["selection_unusable_reason"] == (
        "Tick GPUs in the list of inference nodes, 1 per replica"
    )


@pytest.mark.asyncio
async def test_a_gpu_is_suitable_only_with_room_the_product_and_no_replica_of_the_service(
    api: ServicesHarness,
) -> None:
    """The flag behind "show suitable only": a GPU in the list, or short of free VRAM,
    is not suitable; a free one of the product is."""
    await _give_eight_gpus(api, api.inference_node_id)
    _add_profile("big", "big", memory_bytes_per_device=60 * GIB, compose=test_profile_compose().replace('"0.08"', '"0.62"'))
    await import_default_model_catalog(api.sessions, api.object_store)
    await api.deployed(deploy_profile_path="rtx6k/big", gpu_uuids=["GPU-1"])

    proposal = await _propose(
        api,
        deploy_profile_path="rtx6k/big",
        draft_replicas=[{"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-0"]}],
    )

    suitable = {
        gpu["gpu_uuid"]: gpu["suitable"]
        for gpu in _node_view(proposal, api.inference_node_id)["gpus"]
    }
    assert suitable["GPU-0"] is False  # in the list
    assert suitable["GPU-1"] is False  # 36 GiB free, 60 GiB booked
    assert suitable["GPU-2"] is True


@pytest.mark.asyncio
async def test_no_gpu_of_a_node_that_cannot_take_replicas_is_suitable(
    api: ServicesHarness,
) -> None:
    await _give_eight_gpus(api, api.inference_node_id)
    async with api.sessions() as session:
        node = await session.get(InferenceNodeRow, api.inference_node_id)
        node.execution_class = "EXECUTION_CLASS_DIRECT_PROCESS"
        await session.commit()
    proposal = await _propose(api)
    node_view = _node_view(proposal, api.inference_node_id)
    assert node_view["unusable_reasons"]
    assert all(gpu["suitable"] is False for gpu in node_view["gpus"])


@pytest.mark.asyncio
async def test_the_proposal_lists_each_running_replica_with_its_gpus(api: ServicesHarness) -> None:
    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(
        replicas=[
            {"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-0"]},
            {"inference_node_id": str(api.inference_node_id), "gpu_uuids": ["GPU-1"]},
        ]
    )
    proposal = await _propose(api)
    (service,) = proposal["existing_inference_services"]
    assert sorted(replica["gpu_uuids"] for replica in service["replicas"]) == [["GPU-0"], ["GPU-1"]]
    assert {replica["inference_service_replica_id"] for replica in service["replicas"]} == {
        replica["inference_service_replica_id"] for replica in deployed["replicas"]
    }
    assert all(
        replica["inference_node_id"] == str(api.inference_node_id) for replica in service["replicas"]
    )


async def _set_replicas(api: ServicesHarness, inference_service_id: str, replicas):
    return await api.client.post(
        "/api/v1/inference-services/set-replicas",
        json={"inference_service_id": inference_service_id, "replicas": replicas},
    )


def _on(api: ServicesHarness, *gpu_uuids: str) -> dict[str, Any]:
    return {"inference_node_id": str(api.inference_node_id), "gpu_uuids": list(gpu_uuids)}


@pytest.mark.asyncio
async def test_set_replicas_keeps_a_listed_replica_and_adds_the_new_one(
    api: ServicesHarness,
) -> None:
    """A replica on the same node and GPUs is kept untouched; the other entry is new."""
    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(gpu_uuids=["GPU-0"])
    (running,) = deployed["replicas"]
    pushes = api.service.push_desired_state.await_count

    response = await _set_replicas(
        api, deployed["inference_service_id"], [_on(api, "GPU-0"), _on(api, "GPU-1")]
    )

    assert response.status_code == 202, response.text
    body = response.json()
    assert body["kept_inference_service_replica_ids"] == [running["inference_service_replica_id"]]
    assert body["removed_inference_service_replica_ids"] == []
    (added_id,) = body["added_inference_service_replica_ids"]
    (added,) = [
        replica for replica in body["inference_service"]["replicas"]
        if replica["inference_service_replica_id"] == added_id
    ]
    assert added["deploy_profile_path"] == "rtx6k/model-a"
    assert [allocation["gpu_uuid"] for allocation in added["desired_gpu_allocations"]] == ["GPU-1"]
    async with api.sessions() as session:
        kept_row = await session.get(
            DesiredInferenceServiceReplicaRow, running["inference_service_replica_id"]
        )
        assert len((await session.scalars(select(DesiredInferenceServiceRow))).all()) == 1
    # Kept untouched: never restarted.
    assert kept_row.restarted_at is None
    assert api.service.push_desired_state.await_count == pushes + 1


@pytest.mark.asyncio
async def test_a_running_service_grows_from_its_snapshot_after_its_catalog_is_gone(
    api: ServicesHarness,
) -> None:
    """The deploy keeps a copy of the profile's directory; a replica added later runs
    from that copy, so removing the catalog changes nothing for the running service."""
    from control_plane.deployed_profile_snapshots import deployed_profile_snapshot_prefix
    from control_plane.models import ModelCatalogRevisionRow, ModelCatalogRow

    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(gpu_uuids=["GPU-0"])
    async with api.sessions() as session:
        service = await session.get(DesiredInferenceServiceRow, deployed["inference_service_id"])
        assert service is not None
        digest = service.deployed_profile_snapshot_digest
        assert digest.startswith("tree-")
        # The catalog goes: its rows and its stored content.
        remove_built_deploy_profiles(TEST_MODEL_CATALOG_ID)
        await session.execute(delete(ModelCatalogRevisionRow))
        await session.execute(delete(ModelCatalogRow))
        await session.commit()
    stored = [key for key in api.object_store._objects if key.startswith(deployed_profile_snapshot_prefix(digest))]
    assert any(key.endswith("/ai-deploy.yaml") for key in stored)
    for key in [key for key in api.object_store._objects if key.startswith("model-catalogs/")]:
        del api.object_store._objects[key]

    response = await _set_replicas(
        api, deployed["inference_service_id"], [_on(api, "GPU-0"), _on(api, "GPU-1")]
    )

    assert response.status_code == 202, response.text
    assert len(response.json()["added_inference_service_replica_ids"]) == 1


@pytest.mark.asyncio
async def test_redeploy_runs_the_changed_profile_on_the_same_gpus(api: ServicesHarness) -> None:
    """After the profile's files change in its catalog, the service says so, and
    redeploy replaces each replica on the same node and GPUs with the new content."""
    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(gpu_uuids=["GPU-0"])
    (old_replica,) = deployed["replicas"]
    assert deployed["deploy_profile_changed_since_deploy"] is False
    old_snapshot = deployed["deployed_profile_snapshot_digest"]

    # The profile gains a journal entry in its catalog: new content, same profile.
    journal = catalog_directory_for_tests() / "rtx6k" / "model-a" / "journal" / "___probe___.md"
    journal.parent.mkdir(parents=True, exist_ok=True)
    journal.write_text("# ___probe___ tuned the batch size\n")
    await import_default_model_catalog(api.sessions, api.object_store)
    listed = (await api.client.post("/api/v1/inference-services/get", json={"inference_service_id": deployed["inference_service_id"]})).json()
    assert listed["deploy_profile_changed_since_deploy"] is True

    response = await api.client.post(
        "/api/v1/inference-services/redeploy", json={"inference_service_id": deployed["inference_service_id"]}
    )

    assert response.status_code == 202, response.text
    body = response.json()
    assert body["removed_inference_service_replica_ids"] == [old_replica["inference_service_replica_id"]]
    (added_id,) = body["added_inference_service_replica_ids"]
    service = body["inference_service"]
    assert service["deployed_profile_snapshot_digest"] != old_snapshot
    assert service["deploy_profile_changed_since_deploy"] is False
    (added,) = [replica for replica in service["replicas"] if replica["inference_service_replica_id"] == added_id]
    assert [allocation["gpu_uuid"] for allocation in added["desired_gpu_allocations"]] == ["GPU-0"]
    async with api.sessions() as session:
        record = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == "inference-service.redeploy")
            )
        ).one()
    assert record.parameters["previous_deployed_profile_snapshot_digest"] == old_snapshot


@pytest.mark.asyncio
async def test_redeploy_onto_gpus_the_new_profile_does_not_name_warns(api: ServicesHarness) -> None:
    """The profile now asks for two GPUs per replica; the running replica has one. As a
    deploy does, the redeploy goes ahead and says which replica deserves a look."""
    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(gpu_uuids=["GPU-0"])
    root = catalog_directory_for_tests() / "rtx6k" / "model-a"
    for name in ("ai-deploy.yaml", "compose.yaml"):
        path = root / name
        path.write_text(path.read_text().replace("count: 1", "count: 2"))
    await import_default_model_catalog(api.sessions, api.object_store)

    response = await api.client.post(
        "/api/v1/inference-services/redeploy", json={"inference_service_id": deployed["inference_service_id"]}
    )

    assert response.status_code == 202, response.text
    assert response.json()["warnings"], "a replica on fewer GPUs than the profile names is flagged"


@pytest.mark.asyncio
async def test_redeploy_of_a_profile_its_catalog_no_longer_lists_is_refused(api: ServicesHarness) -> None:
    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(gpu_uuids=["GPU-0"])
    remove_built_deploy_profiles(TEST_MODEL_CATALOG_ID)

    response = await api.client.post(
        "/api/v1/inference-services/redeploy", json={"inference_service_id": deployed["inference_service_id"]}
    )

    assert response.status_code == 404
    assert "rtx6k/model-a" in response.json()["detail"]
    # The running replica is untouched.
    async with api.sessions() as session:
        replicas = (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
    assert [replica.removal_requested_at for replica in replicas] == [None]


@pytest.mark.asyncio
async def test_set_replicas_moves_a_replica_by_undeploying_and_deploying(
    api: ServicesHarness,
) -> None:
    """A running replica left out of the list is undeployed; an entry on its GPU is a
    new replica in the same change, and the node is told once."""
    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(
        replicas=[_on(api, "GPU-0"), _on(api, "GPU-1")]
    )
    (on_gpu_0,) = [
        replica for replica in deployed["replicas"]
        if replica["desired_gpu_allocations"][0]["gpu_uuid"] == "GPU-0"
    ]
    (on_gpu_1,) = [
        replica for replica in deployed["replicas"]
        if replica["desired_gpu_allocations"][0]["gpu_uuid"] == "GPU-1"
    ]
    pushes = api.service.push_desired_state.await_count

    # GPU-1 stays; the replica on GPU-0 goes; a new one runs on GPU-2.
    response = await _set_replicas(
        api, deployed["inference_service_id"], [_on(api, "GPU-1"), _on(api, "GPU-2")]
    )

    assert response.status_code == 202, response.text
    body = response.json()
    assert body["kept_inference_service_replica_ids"] == [on_gpu_1["inference_service_replica_id"]]
    assert body["removed_inference_service_replica_ids"] == [on_gpu_0["inference_service_replica_id"]]
    assert len(body["added_inference_service_replica_ids"]) == 1
    async with api.sessions() as session:
        leaving = await session.get(
            DesiredInferenceServiceReplicaRow, on_gpu_0["inference_service_replica_id"]
        )
        assert leaving is not None and leaving.removal_requested_at is not None
        assignments = (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all()
    # The leaving replica keeps its booking until the node confirms its stop.
    assert sorted(row.gpu_uuid for row in assignments) == ["GPU-0", "GPU-1", "GPU-2"]
    assert api.service.push_desired_state.await_count == pushes + 1

    await _node_confirms_the_stops(api)
    async with api.sessions() as session:
        assert await session.get(
            DesiredInferenceServiceReplicaRow, on_gpu_0["inference_service_replica_id"]
        ) is None
        assignments = (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all()
    assert sorted(row.gpu_uuid for row in assignments) == ["GPU-1", "GPU-2"]


@pytest.mark.asyncio
async def test_a_new_replica_may_take_the_gpu_of_one_leaving(api: ServicesHarness) -> None:
    """Another GPU set that shares a GPU with a running replica: the running one leaves
    and the new one takes the GPU, in one transaction; the node stops the first before
    starting the second."""
    await _give_eight_gpus(api, api.inference_node_id)
    _add_profile("two", "two", compose=test_profile_compose().replace("count: 1", "count: 2"))
    marker = catalog_directory_for_tests() / "rtx6k" / "two" / "ai-deploy.yaml"
    marker.write_text(marker.read_text().replace("count: 1", "count: 2"))
    await import_default_model_catalog(api.sessions, api.object_store)
    deployed, _ = await api.deployed(deploy_profile_path="rtx6k/two", gpu_uuids=["GPU-0", "GPU-1"])

    response = await _set_replicas(api, deployed["inference_service_id"], [_on(api, "GPU-1", "GPU-2")])

    assert response.status_code == 202, response.text
    body = response.json()
    assert body["kept_inference_service_replica_ids"] == []
    assert len(body["removed_inference_service_replica_ids"]) == 1
    assert len(body["added_inference_service_replica_ids"]) == 1
    assert body["warnings"] == []
    async with api.sessions() as session:
        assignments = (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all()
    # GPU-1 is booked twice for one service while the leaving replica stops: the rule
    # "a GPU runs at most one replica of a service" counts only replicas not being
    # removed, and the node starts the new one only once GPU-1 is free.
    assert sorted(row.gpu_uuid for row in assignments) == ["GPU-0", "GPU-1", "GPU-1", "GPU-2"]
    await _node_confirms_the_stops(api)
    async with api.sessions() as session:
        assignments = (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all()
    assert sorted(row.gpu_uuid for row in assignments) == ["GPU-1", "GPU-2"]


@pytest.mark.asyncio
async def test_the_same_list_again_changes_nothing(api: ServicesHarness) -> None:
    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(gpu_uuids=["GPU-0"])
    pushes = api.service.push_desired_state.await_count

    response = await _set_replicas(api, deployed["inference_service_id"], [_on(api, "GPU-0")])

    assert response.status_code == 202, response.text
    body = response.json()
    assert body["added_inference_service_replica_ids"] == []
    assert body["removed_inference_service_replica_ids"] == []
    assert api.service.push_desired_state.await_count == pushes
    async with api.sessions() as session:
        assert (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-service.set-replicas"
                )
            )
        ).all() == []


@pytest.mark.asyncio
async def test_an_empty_list_undeploys_the_service(api: ServicesHarness) -> None:
    deployed, _ = await api.deployed()

    response = await _set_replicas(api, deployed["inference_service_id"], [])

    assert response.status_code == 202, response.text
    assert response.json()["inference_service"] is None
    await _node_confirms_the_stops(api)
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []
        assert (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all() == []
        [record] = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-service.undeploy"
                )
            )
        ).all()
    assert record.trigger["route"] == "/api/v1/inference-services/set-replicas"
    assert record.routing_model_id == deployed["routing_model_id"]


@pytest.mark.asyncio
async def test_a_gpu_named_for_two_replicas_of_the_list_is_refused(api: ServicesHarness) -> None:
    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(gpu_uuids=["GPU-0"])
    response = await _set_replicas(
        api, deployed["inference_service_id"], [_on(api, "GPU-0"), _on(api, "GPU-0")]
    )
    assert response.status_code == 422, response.text
    assert "A GPU runs at most one replica of an inference service" in response.json()["detail"]
    async with api.sessions() as session:
        assert len((await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()) == 1


@pytest.mark.asyncio
async def test_setting_the_replicas_of_a_service_that_is_not_deployed_says_so(
    api: ServicesHarness,
) -> None:
    response = await _set_replicas(api, "___probe___-service", [_on(api, GPU_UUID)])
    assert response.status_code == 404, response.text
    assert "is not deployed" in response.json()["detail"]


@pytest.mark.asyncio
async def test_set_replicas_is_audited_with_what_it_added_removed_and_kept(
    api: ServicesHarness,
) -> None:
    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(replicas=[_on(api, "GPU-0"), _on(api, "GPU-1")])
    response = await _set_replicas(
        api, deployed["inference_service_id"], [_on(api, "GPU-1"), _on(api, "GPU-2")]
    )
    assert response.status_code == 202, response.text
    body = response.json()
    async with api.sessions() as session:
        [record] = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-service.set-replicas"
                )
            )
        ).all()
    assert record.outcome == "succeeded"
    assert record.parameters["kept_inference_service_replica_ids"] == body["kept_inference_service_replica_ids"]
    assert record.parameters["removed_inference_service_replica_ids"] == body["removed_inference_service_replica_ids"]
    for replica_id in [*body["added_inference_service_replica_ids"], *body["removed_inference_service_replica_ids"]]:
        assert {"kind": "inference-service-replica", "id": replica_id} in record.targets


def test_the_set_replicas_route_declares_its_audit_action() -> None:
    from control_plane.audit_refusals import AUDIT_ACTION_KEY
    from control_plane.inference_services import router

    [route] = [
        route for route in router.routes if getattr(route, "path", "").endswith("/set-replicas")
    ]
    assert (route.openapi_extra or {}).get(AUDIT_ACTION_KEY) == "inference-service.set-replicas"


@pytest.mark.asyncio
async def test_a_proposal_for_a_running_service_frees_what_its_replicas_hold(
    api: ServicesHarness,
) -> None:
    """The list is the service's whole set: its running replica's GPU is not taken until
    the list names it, and its VRAM counts as free."""
    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(gpu_uuids=["GPU-0"])

    def gpu_0(proposal: dict[str, Any]) -> dict[str, Any]:
        (gpu,) = [
            gpu for gpu in _node_view(proposal, api.inference_node_id)["gpus"]
            if gpu["gpu_uuid"] == "GPU-0"
        ]
        return gpu

    listed = await _propose(
        api,
        inference_service_id=deployed["inference_service_id"],
        draft_replicas=[_on(api, "GPU-0")],
    )
    left_out = await _propose(api, inference_service_id=deployed["inference_service_id"])

    assert gpu_0(listed)["drafted_replica_number"] == 1
    assert gpu_0(listed)["suitable"] is False
    assert gpu_0(listed)["free_vram_after_draft_bytes"] == CAPACITY_BYTES - 8 * GIB
    (draft,) = listed["draft_replicas"]
    assert draft["warnings"] == []
    assert gpu_0(left_out)["suitable"] is True
    assert gpu_0(left_out)["free_vram_after_draft_bytes"] == CAPACITY_BYTES


@pytest.mark.asyncio
async def test_a_refused_restart_or_undeploy_is_audited_with_its_routing_model(
    api: ServicesHarness,
) -> None:
    """The refusal recorder looks the model up from the service or replica the command
    named, so a refused attempt lands on the model's timeline lane; a deploy names no
    service yet and gets none, never a guess."""
    from control_plane.audit_refusals import _routing_model_of

    deployed, _ = await api.deployed()
    replica_id = deployed["replicas"][0]["inference_service_replica_id"]
    async with api.sessions() as session:
        assert (
            await _routing_model_of(session, {"inference_service_replica_id": [replica_id]})
            == deployed["routing_model_id"]
        )
        assert (
            await _routing_model_of(
                session, {"inference_service_id": [deployed["inference_service_id"]]}
            )
            == deployed["routing_model_id"]
        )
        assert await _routing_model_of(session, {"inference_service_id": ["svc-gone"]}) is None
        assert await _routing_model_of(session, {}) is None


@pytest.mark.asyncio
async def test_a_dry_run_deploy_answers_the_rendered_plan_and_writes_nothing(
    api: ServicesHarness,
) -> None:
    """The deploy's own checks and rendering, answered: a developer trying a profile
    reads the compose file the node would run, on the GPUs named, before deploying."""
    deploy_request_id = str(uuid.uuid4())
    response = await api.deploy(
        deploy_profile_path="rtx6k/converted", deploy_request_id=deploy_request_id, dry_run=True
    )

    assert response.status_code == 200, response.text
    body = response.json()
    assert body["inference_service"] is None
    assert body["warnings"] == []
    dry_run = body["dry_run_result"]
    assert dry_run["model_catalog_id"] == TEST_MODEL_CATALOG_ID
    assert dry_run["deploy_profile_path"] == "rtx6k/converted"
    assert dry_run["model_catalog_revision_id"]
    (replica,) = dry_run["replicas"]
    assert replica["inference_node_id"] == str(api.inference_node_id)
    assert replica["gpu_uuids"] == [GPU_UUID]
    assert replica["deployment_plan_digest"].startswith("tree-")
    assert replica["deployment_plan_format_version"] == BASE_DEPLOYMENT_PLAN_FORMAT_VERSION
    assert replica["routing_model_id"] == "converted-model"
    assert replica["model_weight_directories"] == [f"onprem-ai/{CONVERTED_WEIGHT_ID}"]
    assert replica["model_image_ids"] == [VLLM_IMAGE]
    files = {each["relative_path"]: each for each in replica["files"]}
    assert set(files) == {"ai-deploy.yaml", "compose.yaml"}
    compose_file = files["compose.yaml"]
    assert compose_file["size_bytes"] == len(compose_file["content"].encode("utf-8"))
    assert compose_file["sha256"] == hashlib.sha256(
        compose_file["content"].encode("utf-8")
    ).hexdigest()
    compose = yaml.safe_load(compose_file["content"])
    (device_request,) = compose["services"]["inference"]["deploy"]["resources"]["reservations"][
        "devices"
    ]
    assert device_request["device_ids"] == [GPU_UUID]

    # Nothing written, stored, booked or sent.
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []
        assert (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all() == []
        assert (await session.scalars(select(DesiredInferenceNodeCachedFileSetRow))).all() == []
        assert (await session.scalars(select(DesiredInferenceNodeModelImageRow))).all() == []
        assert (await session.scalars(select(DeploymentPlanRow))).all() == []
    assert await api.object_store.list_keys_with_sizes(
        deployment_plan_object_key(replica["deployment_plan_digest"], "")
    ) == {}
    api.service.push_desired_state.assert_not_awaited()
    api.bus.publish_inference_node_state_changed.assert_not_awaited()

    # The request id was not used: the real deploy may send the same one, and its plan
    # is the one the dry run answered.
    view, _ = await api.deployed(
        deploy_profile_path="rtx6k/converted", deploy_request_id=deploy_request_id
    )
    async with api.sessions() as session:
        stored = await session.get(
            DesiredInferenceServiceReplicaRow, view["replicas"][0]["inference_service_replica_id"]
        )
    assert stored.deployment_plan_digest == replica["deployment_plan_digest"]


@pytest.mark.asyncio
async def test_a_dry_run_deploy_refuses_and_warns_as_the_deploy_does(
    api: ServicesHarness,
) -> None:
    marked: list[dict] = []
    import control_plane.inference_services as inference_services_module

    original_mark = inference_services_module.mark_route_audited

    def recording_mark(scope) -> None:
        marked.append(scope)
        original_mark(scope)

    inference_services_module.mark_route_audited = recording_mark
    try:
        unknown_profile = await api.deploy(deploy_profile_path="rtx6k/___probe___", dry_run=True)
    finally:
        inference_services_module.mark_route_audited = original_mark
    # A refused dry run is no refused deploy in the audit log: nothing was attempted.
    assert len(marked) == 1
    assert unknown_profile.status_code == 404, unknown_profile.text
    assert "rtx6k/___probe___" in unknown_profile.json()["detail"]

    # The same refusal the deploy answers, word for word.
    unknown_gpu = await api.deploy(gpu_uuids=["GPU-___probe___"], dry_run=True)
    deployed_unknown_gpu = await api.deploy(gpu_uuids=["GPU-___probe___"])
    assert unknown_gpu.status_code == deployed_unknown_gpu.status_code
    assert unknown_gpu.status_code >= 400, unknown_gpu.text
    assert unknown_gpu.json()["detail"] == deployed_unknown_gpu.json()["detail"]

    # The same warnings: two GPUs where the profile is qualified on one.
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.hardware_inventory = _two_gpu_hardware_inventory()
        await session.commit()
    warned = await api.deploy(gpu_uuids=[GPU_UUID, SECOND_GPU_UUID], dry_run=True)
    assert warned.status_code == 200, warned.text
    _view, deploy_warnings = await api.deployed(gpu_uuids=[GPU_UUID, SECOND_GPU_UUID])
    assert warned.json()["warnings"] == deploy_warnings
    assert "but 2 were selected" in deploy_warnings[0]["message"]



def _passthrough_marker(routing_model_id: str, path_prefix: str) -> str:
    """A test marker whose one API is a passthrough API under ``path_prefix``."""
    marker = test_profile_marker(routing_model_id).replace(
        "  openai:\n    container: inference\n    port: 8080\n",
        "  passthrough:\n"
        f"  - path_prefix: {path_prefix}\n"
        "    container: inference\n    port: 8080\n",
    )
    assert "passthrough:" in marker
    return marker


def _add_passthrough_profile(name: str, routing_model_id: str, path_prefix: str) -> None:
    entry = catalog_directory_for_tests() / "rtx6k" / name
    entry.mkdir(parents=True)
    (entry / "ai-deploy.yaml").write_text(
        _passthrough_marker(routing_model_id, path_prefix), encoding="utf-8"
    )
    (entry / "compose.yaml").write_text(test_profile_compose(), encoding="utf-8")


@pytest.mark.asyncio
async def test_a_passthrough_deploy_records_its_path_prefixes_with_the_routing_model_id_filled_in(
    api: ServicesHarness,
) -> None:
    _add_passthrough_profile("ocr-a", "ocr-a", "/{routing_model_id}/ocr")
    await import_default_model_catalog(api.sessions, api.object_store)

    view, _warnings = await api.deployed(deploy_profile_path="rtx6k/ocr-a")

    async with api.sessions() as session:
        row = await session.get(DesiredInferenceServiceRow, view["inference_service_id"])
    assert row is not None
    assert row.gateway_path_prefixes == ["/ocr-a/ocr"]
    assert row.gateway_upstream_path_prefixes == ["/"]
    # The container and port that answer the path, and none for the families
    # this profile does not serve.
    assert row.gateway_path_upstream_containers == ["inference"]
    assert row.gateway_path_upstream_ports == [8080]
    assert row.openai_upstream_container is None and row.openai_upstream_port is None
    assert row.byte_stream_upstream_containers is None


@pytest.mark.asyncio
async def test_a_deploy_records_the_port_of_each_api_family(api: ServicesHarness) -> None:
    """The default test profile serves OpenAI on inference:8080."""
    view, _warnings = await api.deployed()

    async with api.sessions() as session:
        row = await session.get(DesiredInferenceServiceRow, view["inference_service_id"])
    assert row is not None
    assert (row.openai_upstream_container, row.openai_upstream_port) == ("inference", 8080)
    assert row.anthropic_upstream_container is None and row.anthropic_upstream_port is None
    assert row.gateway_path_upstream_containers is None


@pytest.mark.asyncio
async def test_a_path_another_model_name_answers_on_refuses_the_deploy(
    api: ServicesHarness,
) -> None:
    """Equal or nested: the API gateway could not tell the two models' requests apart."""
    _add_passthrough_profile("ocr-a", "ocr-a", "/shared-ocr")
    _add_passthrough_profile("ocr-b", "ocr-b", "/shared-ocr/v2")
    await import_default_model_catalog(api.sessions, api.object_store)
    first, _ = await api.deployed(deploy_profile_path="rtx6k/ocr-a")

    response = await api.deploy(deploy_profile_path="rtx6k/ocr-b")

    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert "'/shared-ocr/v2' overlaps '/shared-ocr'" in detail
    assert "'ocr-a'" in detail and first["inference_service_id"] in detail
    assert "under another model name, or undeploy that model first" in detail


@pytest.mark.asyncio
async def test_a_second_deployment_of_the_same_model_name_shares_its_path(
    api: ServicesHarness,
) -> None:
    _add_passthrough_profile("ocr-a", "ocr-a", "/shared-ocr")
    await import_default_model_catalog(api.sessions, api.object_store)
    await api.deployed(deploy_profile_path="rtx6k/ocr-a")

    second = await api.deploy(deploy_profile_path="rtx6k/ocr-a")

    assert second.status_code == 202, second.text


@pytest.mark.asyncio
async def test_the_replica_spec_names_every_port_the_gateway_reaches(
    api: ServicesHarness,
) -> None:
    """The desired-state builder sends what the deploy recorded: the container and
    port of each passthrough path_prefix and of each API family; the node reaches no
    other port."""
    from control_plane.desired_state import inference_service_replica_specs
    from control_plane.models import DesiredInferenceServiceReplicaRow
    from onprem_ai.platform.v1 import inference_management_pb2 as pb

    _add_passthrough_profile("ocr-a", "ocr-a", "/{routing_model_id}")
    await import_default_model_catalog(api.sessions, api.object_store)
    passthrough, _ = await api.deployed(deploy_profile_path="rtx6k/ocr-a")

    async with api.sessions() as session:
        replicas = (
            await session.scalars(
                select(DesiredInferenceServiceReplicaRow).where(
                    DesiredInferenceServiceReplicaRow.inference_service_id
                    == passthrough["inference_service_id"]
                )
            )
        ).all()
        (spec,) = await inference_service_replica_specs(session, replicas)

    (prefix,) = spec.gateway_path_prefixes
    assert (prefix.path_prefix, prefix.upstream_path_prefix) == ("/ocr-a", "/")
    assert (prefix.gateway_upstream.container, prefix.gateway_upstream.port) == ("inference", 8080)
    assert list(spec.api_family_upstreams) == []
    assert list(spec.byte_stream_upstreams) == []
    assert pb.API_PROTOCOL_OPENAI not in [family.api_protocol for family in spec.api_family_upstreams]


# --- Undeploy shows Stopping until the inference node has stopped the replica ---


@pytest.mark.asyncio
async def test_the_desired_state_leaves_a_removed_replica_out(api: ServicesHarness) -> None:
    """The node is told at once: the removed replica is not in its desired state, so
    it stops it, while the control plane keeps the row until the stop is confirmed."""
    from control_plane.desired_state import DesiredStateBuilder

    deployed, _ = await api.deployed()
    replica_id = deployed["replicas"][0]["inference_service_replica_id"]
    before = await DesiredStateBuilder(api.sessions).build(api.inference_node_id)
    assert [spec.inference_service_replica_id for spec in before.inference_service_replicas] == [
        replica_id
    ]

    await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    after = await DesiredStateBuilder(api.sessions).build(api.inference_node_id)
    assert list(after.inference_service_replicas) == []
    async with api.sessions() as session:
        assert await session.get(DesiredInferenceServiceReplicaRow, replica_id) is not None


@pytest.mark.asyncio
async def test_the_undeploy_is_audited_with_the_replicas_it_removed(api: ServicesHarness) -> None:
    deployed, _ = await api.deployed()
    replica_id = deployed["replicas"][0]["inference_service_replica_id"]
    await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    async with api.sessions() as session:
        [record] = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-service.undeploy"
                )
            )
        ).all()
    assert record.parameters["removed_inference_service_replica_ids"] == [replica_id]


@pytest.mark.asyncio
async def test_the_last_snapshot_without_the_replicas_deletes_the_service(
    api: ServicesHarness,
) -> None:
    """Two replicas undeployed: the service stays while one of them still stops, and
    goes with the last."""
    from control_plane.inference_service_replica_ingest import (
        replace_inference_service_replica_statuses,
    )
    from onprem_ai.platform.v1 import inference_management_pb2 as pb

    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(replicas=[_on(api, "GPU-0"), _on(api, "GPU-1")])
    first, second = (replica["inference_service_replica_id"] for replica in deployed["replicas"])
    await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    still_stopping = pb.InferenceServiceReplicaStatus(
        inference_service_replica_id=second,
        inference_service_id=deployed["inference_service_id"],
        phase=pb.INFERENCE_SERVICE_REPLICA_PHASE_STOPPING,
    )
    async with api.sessions() as session:
        await replace_inference_service_replica_statuses(
            session, api.inference_node_id, [still_stopping], datetime.now(UTC)
        )
        await session.commit()
    async with api.sessions() as session:
        assert await session.get(DesiredInferenceServiceReplicaRow, first) is None
        assert await session.get(DesiredInferenceServiceReplicaRow, second) is not None
        assert len((await session.scalars(select(DesiredInferenceServiceRow))).all()) == 1

    await _node_confirms_the_stops(api)
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []


@pytest.mark.asyncio
async def test_a_snapshot_without_a_wanted_replica_leaves_its_row(api: ServicesHarness) -> None:
    """Only a removed replica is deleted by its absence: a wanted replica the node does
    not report (a refusal, a node that has not started it yet) keeps its row."""
    deployed, _ = await api.deployed()
    replica_id = deployed["replicas"][0]["inference_service_replica_id"]
    await _node_confirms_the_stops(api)
    async with api.sessions() as session:
        assert await session.get(DesiredInferenceServiceReplicaRow, replica_id) is not None


@pytest.mark.asyncio
async def test_a_replica_on_a_lost_node_goes_at_once(api: ServicesHarness) -> None:
    """A lost inference node can never confirm the stop: the replica and its service go
    with the undeploy."""
    deployed, _ = await api.deployed()
    async with api.sessions() as session:
        await session.execute(
            update(InferenceNodeSessionRow)
            .where(InferenceNodeSessionRow.inference_node_id == api.inference_node_id)
            .values(
                ended_at=datetime(2026, 1, 1, tzinfo=UTC),
                lease_renewed_at=datetime(2026, 1, 1, tzinfo=UTC),
                lease_expires_at=datetime(2026, 1, 1, tzinfo=UTC),
            )
        )
        await session.commit()
    response = await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    assert response.status_code == 204, response.text
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all() == []
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []


@pytest.mark.asyncio
async def test_removing_the_node_deletes_a_service_that_was_undeploying(
    api: ServicesHarness,
) -> None:
    from control_plane.audit import AuditTrigger, SystemActor
    from control_plane.inference_node_administrative_state import (
        InferenceNodeAdministrativeState,
        transition_inference_node_administrative_state,
    )

    deployed, _ = await api.deployed()
    await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    async with api.sessions() as session:
        node = await session.get(InferenceNodeRow, api.inference_node_id)
        await transition_inference_node_administrative_state(
            session,
            node,
            InferenceNodeAdministrativeState.REMOVED,
            trigger=AuditTrigger(kind="internal", context={}),
            actor=SystemActor(),
        )
        await session.commit()
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all() == []
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []


@pytest.mark.asyncio
async def test_a_removed_replica_cannot_be_restarted_or_retried(api: ServicesHarness) -> None:
    deployed, _ = await api.deployed()
    replica_id = deployed["replicas"][0]["inference_service_replica_id"]
    await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    for route in ("restart", "retry"):
        response = await api.client.post(
            f"/api/v1/inference-services/replicas/{route}",
            json={"inference_service_replica_ids": [replica_id]},
        )
        assert response.status_code == 409, response.text
        assert "its inference node is stopping it" in response.json()["detail"]


@pytest.mark.asyncio
async def test_a_service_being_undeployed_is_not_offered_or_changed(api: ServicesHarness) -> None:
    deployed, _ = await api.deployed()
    await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    response = await _set_replicas(api, deployed["inference_service_id"], [_on(api, GPU_UUID)])
    assert response.status_code == 409, response.text
    assert "is being undeployed" in response.json()["detail"]


@pytest.mark.asyncio
async def test_a_gpu_a_running_replica_of_the_service_holds_is_refused(
    api: ServicesHarness,
) -> None:
    """The rule moved from the database to the deploy code: a second running replica of
    one service on one GPU is still refused, with the existing words."""
    from control_plane.inference_services import _refuse_a_gpu_a_running_replica_holds

    await _give_eight_gpus(api, api.inference_node_id)
    deployed, _ = await api.deployed(gpu_uuids=["GPU-0"])
    (running,) = deployed["replicas"]
    async with api.sessions() as session:
        twin_id = "___probe___-twin"
        original = await session.get(
            DesiredInferenceServiceReplicaRow, running["inference_service_replica_id"]
        )
        session.add(
            DesiredInferenceServiceReplicaRow(
                inference_service_replica_id=twin_id,
                inference_service_id=deployed["inference_service_id"],
                inference_node_id=api.inference_node_id,
                deployment_plan_digest=original.deployment_plan_digest,
                requested_at=datetime.now(UTC),
            )
        )
        await session.flush()
        session.add(
            DesiredInferenceServiceReplicaGpuAssignmentRow(
                inference_service_replica_id=twin_id,
                inference_service_id=deployed["inference_service_id"],
                inference_node_id=api.inference_node_id,
                gpu_uuid="GPU-0",
                position=0,
                vram_allocated_bytes=GIB,
                vram_engine_limit_bytes=None,
            )
        )
        await session.flush()
        with pytest.raises(Exception) as refused:
            await _refuse_a_gpu_a_running_replica_holds(
                session, deployed["inference_service_id"], [twin_id]
            )
        assert "A GPU runs at most one replica of an inference service" in str(
            getattr(refused.value, "detail", refused.value)
        )
        # The original being removed, the twin may hold the GPU.
        original.removal_requested_at = datetime.now(UTC)
        await session.flush()
        await _refuse_a_gpu_a_running_replica_holds(
            session, deployed["inference_service_id"], [twin_id]
        )


# --------------------------------------------------------------------------------------
# The release 5.0 redeploy of replicas whose model weights were renamed
# --------------------------------------------------------------------------------------


async def _rename_the_replicas_weights_to_an_earlier_name(api: ServicesHarness) -> str:
    """What a replica deployed before 5.0 looks like after migration 0107: its plan
    still names the directory under the earlier name, which no desired model weight
    names. Returns the earlier directory."""
    earlier_directory = "onprem-ai/___probe___org--Model-A--dig-0000000"
    async with api.sessions() as session:
        await session.execute(
            update(DesiredInferenceServiceReplicaCachedFileSetMountRow).values(
                cached_file_set_path=earlier_directory
            )
        )
        await session.commit()
    return earlier_directory


def _upgrade_services(api: ServicesHarness):
    from control_plane.inference_services import ReplicaPreparationServices

    return ReplicaPreparationServices(
        document_object_store=api.object_store,
        observed_progress_cache=api.progress_cache,
        telemetry_cache=None,
        image_registry_client=None,
    )


@pytest.mark.asyncio
async def test_a_replica_mounting_a_renamed_weight_is_replaced_on_the_same_gpus(
    api: ServicesHarness,
) -> None:
    from control_plane.model_weight_upgrade import redeploy_replicas_with_renamed_model_weights

    view, _ = await api.deployed()
    (replica,) = view["replicas"]
    await _rename_the_replicas_weights_to_an_earlier_name(api)
    async with api.sessions() as session:
        # The files it ran before the upgrade, in the earlier profile format.
        await session.execute(
            update(DesiredInferenceServiceRow).values(
                deployed_profile_snapshot_digest="tree-earlier", deploy_profile_digest="tree-earlier"
            )
        )
        await session.commit()
    announced: list[uuid.UUID] = []

    async def announce(inference_node_id: uuid.UUID) -> None:
        announced.append(inference_node_id)

    await redeploy_replicas_with_renamed_model_weights(api.sessions, _upgrade_services(api), announce)

    async with api.sessions() as session:
        inference_service = (await session.scalars(select(DesiredInferenceServiceRow))).one()
        replicas = (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
        directories = (
            await session.scalars(select(DesiredInferenceServiceReplicaCachedFileSetMountRow))
        ).all()
        gpu_assignments = (
            await session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all()
        audit = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action
                    == "inference-service.redeploy-renamed-model-weights"
                )
            )
        ).all()
    replaced = next(r for r in replicas if r.inference_service_replica_id == replica["inference_service_replica_id"])
    (added,) = [r for r in replicas if r.inference_service_replica_id != replica["inference_service_replica_id"]]
    assert replaced.removal_requested_at is not None
    assert added.removal_requested_at is None
    assert added.inference_node_id == api.inference_node_id
    assert {
        row.cached_file_set_path
        for row in directories
        if row.inference_service_replica_id == added.inference_service_replica_id
    } == {f"onprem-ai/{MODEL_A_WEIGHT_ID}"}
    assert [
        a.gpu_uuid for a in gpu_assignments if a.inference_service_replica_id == added.inference_service_replica_id
    ] == [GPU_UUID]
    assert len(audit) == 1
    # A replica added later runs the files the upgrade rendered, not the earlier ones.
    digest = view["deployed_profile_snapshot_digest"]
    assert inference_service.deployed_profile_snapshot_digest == digest
    assert inference_service.deploy_profile_digest == digest
    assert audit[0].parameters["deployed_profile_snapshot_digest"] == digest
    assert announced == [api.inference_node_id]


@pytest.mark.asyncio
async def test_a_replica_mounting_a_desired_weight_is_left_alone(api: ServicesHarness) -> None:
    from control_plane.model_weight_upgrade import redeploy_replicas_with_renamed_model_weights

    await api.deployed()
    announced: list[uuid.UUID] = []

    async def announce(inference_node_id: uuid.UUID) -> None:
        announced.append(inference_node_id)

    await redeploy_replicas_with_renamed_model_weights(api.sessions, _upgrade_services(api), announce)
    async with api.sessions() as session:
        replicas = (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
    assert len(replicas) == 1 and replicas[0].removal_requested_at is None
    assert announced == []


@pytest.mark.asyncio
async def test_a_service_whose_profile_cannot_be_rendered_keeps_its_replicas_and_is_reported(
    api: ServicesHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    import control_plane.model_weight_upgrade as upgrade

    view, _ = await api.deployed()
    await _rename_the_replicas_weights_to_an_earlier_name(api)
    async with api.sessions() as session:
        await session.execute(
            update(DesiredInferenceServiceRow).values(deploy_profile_path="rtx6k/___probe___gone")
        )
        await session.commit()
    reports: list[dict[str, Any]] = []

    async def record_error_report(**report: Any) -> str:
        reports.append(report)
        return "___probe___report"

    monkeypatch.setattr(upgrade, "record_error_report", record_error_report)
    announced: list[uuid.UUID] = []

    async def announce(inference_node_id: uuid.UUID) -> None:
        announced.append(inference_node_id)

    await upgrade.redeploy_replicas_with_renamed_model_weights(
        api.sessions, _upgrade_services(api), announce
    )
    async with api.sessions() as session:
        replicas = (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
    assert len(replicas) == 1 and replicas[0].removal_requested_at is None
    assert announced == []
    (report,) = reports
    message = report["error"].message
    assert view["inference_service_id"] in message
    assert "rtx6k/___probe___gone" in message
    assert "deploy the model again" in message


@pytest.mark.asyncio
async def test_a_dry_run_refuses_a_path_another_model_name_answers_on(api: ServicesHarness) -> None:
    """A dry run makes every refusal the deploy would make, the path conflict included."""
    _add_passthrough_profile("ocr-a", "ocr-a", "/shared-ocr")
    _add_passthrough_profile("ocr-b", "ocr-b", "/shared-ocr/v2")
    await import_default_model_catalog(api.sessions, api.object_store)
    await api.deployed(deploy_profile_path="rtx6k/ocr-a")

    response = await api.deploy(deploy_profile_path="rtx6k/ocr-b", dry_run=True)

    assert response.status_code == 409, response.text
    assert "'/shared-ocr/v2' overlaps '/shared-ocr'" in response.json()["detail"]


@pytest.mark.asyncio
async def test_a_redeployed_service_answers_on_what_its_new_plan_declares(
    api: ServicesHarness,
) -> None:
    """The upgrade redeploy renders the catalog's current revision; the service's model
    name, paths and upstreams follow that plan, as a deploy sets them, not the ones the
    earlier deploy recorded."""
    from control_plane.model_weight_upgrade import redeploy_replicas_with_renamed_model_weights

    view, _ = await api.deployed()
    await _rename_the_replicas_weights_to_an_earlier_name(api)
    async with api.sessions() as session:
        await session.execute(
            update(DesiredInferenceServiceRow).values(
                routing_model_id="___probe___-earlier-name",
                openai_upstream_container="___probe___-earlier-container",
                openai_upstream_port=1,
            )
        )
        await session.commit()

    async def announce(_inference_node_id: uuid.UUID) -> None:
        return None

    await redeploy_replicas_with_renamed_model_weights(api.sessions, _upgrade_services(api), announce)

    async with api.sessions() as session:
        row = await session.get(DesiredInferenceServiceRow, view["inference_service_id"])
    assert row is not None
    assert row.routing_model_id == "model-a"
    assert (row.openai_upstream_container, row.openai_upstream_port) == ("inference", 8080)


@pytest.mark.asyncio
async def test_a_second_redeploy_run_finds_nothing_left_to_replace(api: ServicesHarness) -> None:
    """Instances that start together replace each service once: the second run reads
    the service's replicas again under its lock and finds them current."""
    from control_plane.model_weight_upgrade import redeploy_replicas_with_renamed_model_weights

    await api.deployed()
    await _rename_the_replicas_weights_to_an_earlier_name(api)
    announced: list[uuid.UUID] = []

    async def announce(inference_node_id: uuid.UUID) -> None:
        announced.append(inference_node_id)

    await redeploy_replicas_with_renamed_model_weights(api.sessions, _upgrade_services(api), announce)
    await redeploy_replicas_with_renamed_model_weights(api.sessions, _upgrade_services(api), announce)

    async with api.sessions() as session:
        replicas = (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
    assert len([replica for replica in replicas if replica.removal_requested_at is None]) == 1
    assert announced == [api.inference_node_id]


@pytest.mark.asyncio
async def test_the_engine_share_is_taken_of_the_memory_the_engine_sees(
    api: ServicesHarness,
) -> None:
    """The driver reserves part of a GPU's memory; CUDA reports the rest to the engine,
    and the engine takes its share of that. So the deploy writes the share against the
    capacity minus the reserved part, and records what the engine then takes."""
    reserved = 666_107_904
    async with api.sessions() as session:
        node = await session.get(InferenceNodeRow, api.inference_node_id)
        node.hardware_inventory = hardware_inventory_row(
            gpu_uuid=GPU_UUID, capacity_bytes=CAPACITY_BYTES, driver_reserved_bytes=reserved
        )
        await session.commit()

    view, _warnings = await api.deployed()

    usable = CAPACITY_BYTES - reserved
    share = engine_memory_share(8 * GIB, usable)
    (replica,) = view["replicas"]
    (allocation,) = replica["desired_gpu_allocations"]
    assert allocation["vram_allocated_bytes"] == 8 * GIB
    assert allocation["vram_engine_limit_bytes"] == int(share * usable)
    # Taken of the whole capacity, the same share would have told the engine less.
    assert share > engine_memory_share(8 * GIB, CAPACITY_BYTES)


def _as_account(role: Role) -> None:
    """The rest of the test runs as an account with this one role."""
    from control_plane.main import fastapi_app

    signed_in = account(f"___probe___-{role.value}", role, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = lambda: signed_in


def _gpu_memory_replacement(gib: int) -> dict[str, str]:
    """The test profile's marker with its GPU memory booking set to ``gib``, as the
    slider's edit makes it."""
    from control_plane.deploy_profile_file_replacements import edit_gpu_memory_bookings

    marker = test_profile_marker("model-a").encode()
    edit = edit_gpu_memory_bookings(marker, gib * GIB, where="test")
    return {"relative_path": "ai-deploy.yaml", "content": edit.marker_bytes.decode()}


def _bookings(view: dict[str, Any]) -> list[int]:
    return [
        allocation["vram_allocated_bytes"]
        for replica in view["replicas"]
        for allocation in replica["desired_gpu_allocations"]
    ]


async def _get(api: ServicesHarness, inference_service_id: str) -> dict[str, Any]:
    response = await api.client.post(
        "/api/v1/inference-services/get", json={"inference_service_id": inference_service_id}
    )
    assert response.status_code == 200, response.text
    return response.json()


@pytest.mark.asyncio
async def test_an_operator_deploys_with_another_gpu_memory_booking(api: ServicesHarness) -> None:
    """A change of the GPU memory booking alone is the operator's choice: the service
    runs its own edited copy, books the chosen amount, is not shown as behind its
    catalog, and a replica added later runs the same copy."""
    from control_plane.deployed_profile_snapshots import read_deployed_profile_snapshot

    await _give_eight_gpus(api, api.inference_node_id)
    _as_account(Role.OPERATOR)
    replacement = _gpu_memory_replacement(12)
    deployed, _ = await api.deployed(
        gpu_uuids=["GPU-0"], deploy_profile_file_replacements=[replacement]
    )

    assert deployed["deploy_profile_changed_since_deploy"] is False
    assert _bookings(deployed) == [12 * GIB]
    async with api.sessions() as session:
        service = await session.get(DesiredInferenceServiceRow, deployed["inference_service_id"])
        assert service is not None
        assert service.deploy_profile_digest != service.deployed_profile_snapshot_digest
        snapshot_digest = service.deployed_profile_snapshot_digest
    snapshot = await read_deployed_profile_snapshot(api.object_store, snapshot_digest)
    assert snapshot["ai-deploy.yaml"].decode() == replacement["content"]

    response = await _set_replicas(
        api, deployed["inference_service_id"], [_on(api, "GPU-0"), _on(api, "GPU-1")]
    )
    assert response.status_code == 202, response.text
    assert _bookings(await _get(api, deployed["inference_service_id"])) == [12 * GIB, 12 * GIB]


@pytest.mark.asyncio
async def test_any_other_profile_change_needs_the_catalog_permission(api: ServicesHarness) -> None:
    """Changing what runs (here the engine's command) is authoring a profile: an
    Operator is refused with the permission to ask for, an Administrator deploys it."""
    compose = test_profile_compose().replace('"0.08"]', '"0.08", "--max-num-seqs", "8"]')
    assert compose != test_profile_compose()
    replacement = {"relative_path": "compose.yaml", "content": compose}

    _as_account(Role.OPERATOR)
    refused = await api.deploy(deploy_profile_file_replacements=[replacement])
    assert refused.status_code == 403, refused.text
    assert "model-catalog:write" in refused.text

    _as_account(Role.ADMINISTRATOR)
    deployed, _ = await api.deployed(deploy_profile_file_replacements=[replacement])
    async with api.sessions() as session:
        service = await session.get(DesiredInferenceServiceRow, deployed["inference_service_id"])
        assert service is not None
        assert service.deploy_profile_digest != service.deployed_profile_snapshot_digest


@pytest.mark.asyncio
async def test_a_replacement_of_a_file_the_profile_does_not_hold_is_refused(
    api: ServicesHarness,
) -> None:
    response = await api.deploy(
        deploy_profile_file_replacements=[
            {"relative_path": "container-files/___probe___.sh", "content": "echo"}
        ]
    )
    assert response.status_code == 422, response.text
    detail = response.json()["detail"]
    assert "container-files/___probe___.sh" in detail
    assert "never adds a file" in detail


@pytest.mark.asyncio
async def test_a_dry_run_shows_the_edited_profile_and_writes_nothing(api: ServicesHarness) -> None:
    response = await api.deploy(
        dry_run=True, deploy_profile_file_replacements=[_gpu_memory_replacement(12)]
    )
    assert response.status_code == 200, response.text
    (replica,) = response.json()["dry_run_result"]["replicas"]
    files = {each["relative_path"]: each["content"] for each in replica["files"]}
    assert str(12 * GIB) in files["ai-deploy.yaml"]
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []


@pytest.mark.asyncio
async def test_redeploy_refuses_an_edited_service_and_says_why_beforehand(api: ServicesHarness) -> None:
    """A redeploy renders from the catalog, which would drop the operator's edit: the
    service's view says redeploy is unavailable and why, the route refuses with the
    next step, and a later change in the catalog still shows as one."""
    from control_plane.inference_service_inventory import REDEPLOY_UNAVAILABLE_EDITED_REASON

    deployed, _ = await api.deployed(deploy_profile_file_replacements=[_gpu_memory_replacement(12)])
    assert deployed["deploy_profile_edited"] is True
    assert deployed["redeploy_unavailable_reason"] == REDEPLOY_UNAVAILABLE_EDITED_REASON
    (replica,) = deployed["replicas"]
    assert replica["redeploy_unavailable_reason"] == REDEPLOY_UNAVAILABLE_EDITED_REASON

    response = await api.client.post(
        "/api/v1/inference-services/redeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    assert response.status_code == 409, response.text
    lines = response.json()["detail"].splitlines()
    assert lines[0].endswith("cannot be redeployed.")
    assert lines[1].startswith("Cause: it runs a deploy profile edited at deploy")
    assert lines[2].startswith("Fix: 1. Deploy the catalog's version as a new model")

    journal = catalog_directory_for_tests() / "rtx6k" / "model-a" / "journal" / "___probe___.md"
    journal.parent.mkdir(parents=True, exist_ok=True)
    journal.write_text("# ___probe___ tuned the batch size\n")
    await import_default_model_catalog(api.sessions, api.object_store)
    assert (await _get(api, deployed["inference_service_id"]))["deploy_profile_changed_since_deploy"] is True


async def _propose_gpu_memory_edit(api: ServicesHarness, gib: int, **overrides: Any):
    body = {
        "model_catalog_id": TEST_MODEL_CATALOG_ID,
        "deploy_profile_path": "rtx6k/model-a",
        "memory_bytes_per_device": gib * GIB,
    }
    body.update(overrides)
    return await api.client.post("/api/v1/inference-services/propose-gpu-memory-edit", json=body)


@pytest.mark.asyncio
async def test_the_gpu_memory_edit_answers_the_marker_to_send_and_stores_nothing(
    api: ServicesHarness,
) -> None:
    """The slider's operation: the marker with only its booking changed, the profile's
    own amount beside it, a warning below that amount, and nothing written."""
    _as_account(Role.VIEWER)  # it only reads
    response = await _propose_gpu_memory_edit(api, 4)

    assert response.status_code == 200, response.text
    body = response.json()
    (replacement,) = body["deploy_profile_file_replacements"]
    assert replacement["relative_path"] == "ai-deploy.yaml"
    assert replacement["content"] == test_profile_marker("model-a").replace(
        str(8 * GIB), str(4 * GIB)
    )
    assert body["memory_bytes_per_device"] == 4 * GIB
    assert body["engine_memory_booking_bytes_per_device"] is None
    assert body["deploy_profile_memory_bytes_per_device"] == 8 * GIB
    assert any("less than the 8.0 GiB the deploy profile states" in warning for warning in body["warnings"])
    product_memory = body["gpu_product_memory_bytes"]
    assert product_memory > 8 * GIB  # the RTX PRO 6000 Blackwell of the hardware catalog
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []

    above = (await _propose_gpu_memory_edit(api, product_memory // GIB + 1)).json()
    assert any("No GPU of that product can take the replica" in warning for warning in above["warnings"])


@pytest.mark.asyncio
async def test_the_gpu_memory_edit_at_the_profiles_own_amount_replaces_nothing(
    api: ServicesHarness,
) -> None:
    """Opening the slider on the profile's amount is no edit: the answer holds no
    replacement, and one made earlier is taken back."""
    response = await _propose_gpu_memory_edit(api, 8)
    assert response.status_code == 200, response.text
    assert response.json()["deploy_profile_file_replacements"] == []

    back = await _propose_gpu_memory_edit(
        api, 8, deploy_profile_file_replacements=[_gpu_memory_replacement(12)]
    )
    assert back.json()["deploy_profile_file_replacements"] == []


@pytest.mark.asyncio
async def test_the_gpu_memory_edit_keeps_the_files_already_edited(api: ServicesHarness) -> None:
    """Edits stack: a compose file edited by hand stays in the answer beside the marker,
    and a second amount replaces the first one's marker, never adds a second."""
    compose = test_profile_compose().replace('"0.08"]', '"0.08", "--max-num-seqs", "8"]')
    first = (await _propose_gpu_memory_edit(
        api, 12, deploy_profile_file_replacements=[{"relative_path": "compose.yaml", "content": compose}]
    )).json()
    second = await _propose_gpu_memory_edit(
        api, 16, deploy_profile_file_replacements=first["deploy_profile_file_replacements"]
    )

    assert second.status_code == 200, second.text
    by_path = {each["relative_path"]: each["content"] for each in second.json()["deploy_profile_file_replacements"]}
    assert set(by_path) == {"compose.yaml", "ai-deploy.yaml"}
    assert by_path["compose.yaml"] == compose
    assert str(16 * GIB) in by_path["ai-deploy.yaml"]
    assert second.json()["warnings"] == []


@pytest.mark.asyncio
async def test_placement_plans_with_the_edited_gpu_memory_booking(api: ServicesHarness) -> None:
    replacement = _gpu_memory_replacement(12)
    response = await api.client.post(
        "/api/v1/inference-services/propose-replica-placement",
        json={
            "model_catalog_id": TEST_MODEL_CATALOG_ID,
            "deploy_profile_path": "rtx6k/model-a",
            "deploy_profile_file_replacements": [replacement],
            "replica_count_to_add": 1,
        },
    )
    assert response.status_code == 200, response.text
    assert response.json()["vram_allocated_bytes_per_gpu"] == 12 * GIB


@pytest.mark.asyncio
async def test_an_unedited_service_may_be_redeployed(api: ServicesHarness) -> None:
    deployed, _ = await api.deployed()
    assert deployed["deploy_profile_edited"] is False
    assert deployed["redeploy_unavailable_reason"] is None


@pytest.mark.asyncio
async def test_an_unedited_deploy_records_its_catalog_profile_as_its_snapshot(
    api: ServicesHarness,
) -> None:
    deployed, _ = await api.deployed()
    async with api.sessions() as session:
        service = await session.get(DesiredInferenceServiceRow, deployed["inference_service_id"])
        assert service is not None
        assert service.deploy_profile_digest == service.deployed_profile_snapshot_digest


def _add_host_ram_profile(name: str, *, host_bytes: int, limit: str | None) -> None:
    """A profile that books ``host_bytes`` of its node's RAM and, with ``limit``, limits
    its container's memory."""
    _add_profile(
        name,
        name,
        compose=(
            test_profile_compose().replace(
                "        reservations:\n",
                f"        limits:\n          memory: {limit}\n        reservations:\n",
            )
            if limit is not None
            else None
        ),
    )
    marker = catalog_directory_for_tests() / "rtx6k" / name / "ai-deploy.yaml"
    marker.write_text(
        marker.read_text().replace(
            "    memory_bytes_per_device: 8589934592\n",
            f"    memory_bytes_per_device: 8589934592\n  memory:\n    host_bytes: {host_bytes}\n",
        )
    )


async def _give_host_ram(api: ServicesHarness, memory_total_bytes: int) -> None:
    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        assert inference_node is not None
        inference_node.hardware_inventory = hardware_inventory_row(
            gpu_uuid=GPU_UUID, capacity_bytes=CAPACITY_BYTES, memory_total_bytes=memory_total_bytes
        )
        await session.commit()


@pytest.mark.asyncio
async def test_a_node_short_of_host_ram_is_overbooked_with_a_warning(
    api: ServicesHarness,
) -> None:
    """Host RAM is booked like VRAM and never refuses: the second 24 GiB replica on a
    31 GiB node deploys, with a warning naming the numbers; the replica rows keep the
    booking; the placement shows the node overbooked, and a container limit above the
    node's RAM is named beside it."""
    _add_host_ram_profile("ram-model", host_bytes=24 * GIB, limit="48G")
    await import_default_model_catalog(api.sessions, api.object_store)
    await _give_host_ram(api, 31 * GIB)

    first, first_warnings = await api.deployed(deploy_profile_path="rtx6k/ram-model")
    (limit_warning,) = first_warnings
    assert limit_warning["code"] == "container-memory-limit-above-host-ram"
    assert limit_warning["headline"] == "Limit above host RAM"
    assert "may use up to 48 GiB; the node has 31 GiB of RAM" in limit_warning["message"]

    second, warnings = await api.deployed(deploy_profile_path="rtx6k/ram-model")
    assert second["inference_service_id"] != first["inference_service_id"]
    ram_warning = next(warning for warning in warnings if warning["code"] == "host-ram-insufficient")
    assert ram_warning["headline"] == "Not enough host RAM"
    message = ram_warning["message"]
    assert "not enough host RAM for" in message
    assert "Cause: 7 GiB free of 31 GiB host RAM;" in message
    assert "allocates 24 GiB" in message
    assert "24 GiB allocated to other replicas; with this one the node is overbooked by 17 GiB" in message
    assert "Fix:   1. Place this replica on another inference node." in message
    async with api.sessions() as session:
        bookings = sorted(
            (
                await session.scalars(
                    select(DesiredInferenceServiceReplicaRow.host_ram_allocated_bytes)
                )
            ).all()
        )
    assert bookings == [24 * GIB, 24 * GIB]

    proposal = await _propose(
        api,
        deploy_profile_path="rtx6k/ram-model",
        draft_replicas=[{"inference_node_id": str(api.inference_node_id), "gpu_uuids": [GPU_UUID]}],
    )
    assert proposal["host_ram_allocated_bytes_per_replica"] == 24 * GIB
    assert proposal["profile_largest_container_memory_limit_bytes"] == 48 * GIB
    view = _node_view(proposal, api.inference_node_id)
    assert view["host_ram"]["memory_total_bytes"] == 31 * GIB
    assert view["host_ram"]["host_ram_allocated_bytes"] == 48 * GIB
    assert view["host_ram"]["free_host_ram_bytes"] == -17 * GIB
    assert len(view["host_ram"]["replica_bookings"]) == 2
    # The drafted entry counts at its booking.
    assert view["free_host_ram_after_draft_bytes"] == -41 * GIB
    assert view["profile_container_memory_limit_above_total_host_ram"] is True
    (draft,) = proposal["draft_replicas"]
    assert "host-ram-insufficient" in {warning["code"] for warning in draft["warnings"]}


@pytest.mark.asyncio
async def test_a_profile_without_a_host_ram_booking_books_nothing(
    api: ServicesHarness,
) -> None:
    """No hardware.memory.host_bytes: the replica row holds NULL, never an invented
    amount, and nothing warns about host RAM."""
    await _give_host_ram(api, 31 * GIB)
    _, warnings = await api.deployed()
    assert warnings == []
    async with api.sessions() as session:
        (booking,) = (
            await session.scalars(
                select(DesiredInferenceServiceReplicaRow.host_ram_allocated_bytes)
            )
        ).all()
    assert booking is None
    proposal = await _propose(api)
    assert proposal["host_ram_allocated_bytes_per_replica"] is None
    assert proposal["profile_largest_container_memory_limit_bytes"] is None
    view = _node_view(proposal, api.inference_node_id)
    assert view["host_ram"]["host_ram_allocated_bytes"] == 0
    assert view["host_ram"]["free_host_ram_bytes"] == 31 * GIB
    assert view["profile_container_memory_limit_above_total_host_ram"] is False


@pytest.mark.asyncio
async def test_the_start_fills_the_booking_of_replicas_deployed_before_the_column(
    api: ServicesHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Migration 0133 leaves every existing replica NULL; the control plane's start
    writes each one's booking from the deployed profile snapshot its service runs, NULL
    where the snapshot states none, and a snapshot it cannot read gets an error report
    naming its service while its replicas stay NULL."""
    from control_plane import host_ram_allocation

    _add_host_ram_profile("ram-model", host_bytes=24 * GIB, limit=None)
    await import_default_model_catalog(api.sessions, api.object_store)
    booked, _ = await api.deployed(deploy_profile_path="rtx6k/ram-model")
    unbooked, _ = await api.deployed()
    lost, _ = await api.deployed(deploy_profile_path="rtx6k/ram-model")
    async with api.sessions() as session:
        await session.execute(
            update(DesiredInferenceServiceReplicaRow).values(host_ram_allocated_bytes=None)
        )
        # One service whose snapshot is gone from object storage.
        await session.execute(
            update(DesiredInferenceServiceRow)
            .where(DesiredInferenceServiceRow.inference_service_id == lost["inference_service_id"])
            .values(deployed_profile_snapshot_digest="sha256:" + "0" * 64)
        )
        await session.commit()
    reported = AsyncMock()
    monkeypatch.setattr(host_ram_allocation, "record_error_report", reported)

    written = await host_ram_allocation.fill_host_ram_allocated_from_snapshots(
        api.sessions, api.object_store
    )

    assert written == 1
    async with api.sessions() as session:
        by_service = {
            row.inference_service_id: row.host_ram_allocated_bytes
            for row in (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
        }
    assert by_service == {
        booked["inference_service_id"]: 24 * GIB,
        unbooked["inference_service_id"]: None,
        lost["inference_service_id"]: None,
    }
    (call,) = reported.await_args_list
    error = call.kwargs["error"]
    assert error.code == "host-ram-booking-fill-failed"
    assert lost["inference_service_id"] in error.message
    assert "Fix:" in error.message
    # A second start writes nothing again.
    assert (
        await host_ram_allocation.fill_host_ram_allocated_from_snapshots(
            api.sessions, api.object_store
        )
        == 0
    )


# The disk: a deploy downloads the profile's weights and images onto the node, so it
# warns, as a download request refuses, when the node reported too little free space.

_SIZED_MARKER = {
    "relative_path": "ai-deploy.yaml",
    # 40 GiB of weights.
    "content": test_profile_marker("model-a").replace(
        "model:\n  format:", "model:\n  weights_disk_size_bytes: 42949672960\n  format:"
    ),
}


def _storage(*, weights_free_gib: int | None = None, images_free_gib: int | None = None) -> list:
    storage = []
    if weights_free_gib is not None:
        storage.append(
            {
                "kind": "STORAGE_KIND_MODEL_WEIGHTS",
                "storage_id": "model-weights",
                "capacity_bytes": 100 * GIB,
                "used_bytes": (100 - weights_free_gib) * GIB,
                "available_bytes": weights_free_gib * GIB,
                "writable": True,
                "error": None,
            }
        )
    if images_free_gib is not None:
        storage.append(
            {
                "kind": "STORAGE_KIND_MODEL_REGISTRY",
                "storage_id": "container-images",
                "capacity_bytes": 200 * GIB,
                "used_bytes": (200 - images_free_gib) * GIB,
                "available_bytes": images_free_gib * GIB,
                "writable": True,
                "error": None,
            }
        )
    return storage


async def _report_storage(api: ServicesHarness, storage: list) -> None:
    async with api.sessions() as session:
        node = await session.get(InferenceNodeRow, api.inference_node_id)
        node.storage_inventory = storage
        await session.commit()


def _disk_warnings(warnings: list[dict]) -> list[dict]:
    return [warning for warning in warnings if warning["code"] == "disk-space-insufficient"]


@pytest.mark.asyncio
async def test_weights_that_do_not_fit_the_disk_warn_with_the_numbers_and_still_deploy(
    api: ServicesHarness,
) -> None:
    await _report_storage(api, _storage(weights_free_gib=1))

    dry_run = await api.deploy(deploy_profile_file_replacements=[_SIZED_MARKER], dry_run=True)
    assert dry_run.status_code == 200, dry_run.text
    (warning,) = _disk_warnings(dry_run.json()["warnings"])
    assert warning["headline"] == "Not enough disk space"
    assert warning["message"].startswith("gpu-1: not enough disk space")
    assert "need 40 GiB" in warning["message"]
    assert "has 1 GiB free of 100 GiB" in warning["message"]
    assert "(Downloads)" in warning["message"]

    _, warnings = await api.deployed(deploy_profile_file_replacements=[_SIZED_MARKER])
    assert _disk_warnings(warnings) == [warning]


@pytest.mark.asyncio
async def test_weights_that_fit_are_desired_or_are_not_reported_do_not_warn(
    api: ServicesHarness,
) -> None:
    # Not reported: nothing to judge.
    _, warnings = await api.deployed(deploy_profile_file_replacements=[_SIZED_MARKER])
    assert _disk_warnings(warnings) == []
    # Already desired on the node by the deploy above: nothing more to download.
    await _report_storage(api, _storage(weights_free_gib=1))
    _, warnings = await api.deployed(deploy_profile_file_replacements=[_SIZED_MARKER])
    assert _disk_warnings(warnings) == []


@pytest.mark.asyncio
async def test_a_profile_without_a_weights_size_is_not_judged(api: ServicesHarness) -> None:
    await _report_storage(api, _storage(weights_free_gib=0))
    _, warnings = await api.deployed()
    assert _disk_warnings(warnings) == []


@pytest.mark.asyncio
async def test_images_that_do_not_fit_warn_by_their_registry_size(
    api: ServicesHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane.main import fastapi_app

    registry = FakeRegistry()
    registry.layer_sizes_by_digest[VLLM_DIGEST] = [8 * GIB, 4 * GIB]
    monkeypatch.setattr(
        fastapi_app.state,
        "image_registry_client",
        httpx.AsyncClient(transport=httpx.MockTransport(registry.handle)),
        raising=False,
    )
    await _report_storage(api, _storage(images_free_gib=5))

    dry_run = await api.deploy(dry_run=True)
    assert dry_run.status_code == 200, dry_run.text
    (warning,) = _disk_warnings(dry_run.json()["warnings"])
    assert VLLM_IMAGE in warning["message"]
    assert "download 12 GiB and take more once unpacked" in warning["message"]
    assert "has 5 GiB free of 200 GiB" in warning["message"]
    assert registry.calls == 1

    # Once the image is desired on the node, the next deploy downloads nothing.
    await api.deployed()
    _, warnings = await api.deployed()
    assert _disk_warnings(warnings) == []
    assert registry.calls == 2
