"""Shared sqlite fixtures for model artifact (weights and images) tests."""

import hashlib
import uuid
from datetime import UTC, datetime, timedelta

import httpx
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.deployment_plans import (
    BASE_DEPLOYMENT_PLAN_FORMAT_VERSION,
    DEPLOYMENT_PLAN_FORMAT_VERSION,
    ENV_FILES_DEPLOYMENT_PLAN_FORMAT_VERSION,
)
from control_plane.hardware_inventory import (
    ComputeDevice,
    ComputeDeviceKind,
    ComputeDeviceMemory,
    NodeHardwareInventory,
    OperatingSystemIdentity,
    SystemIdentity,
)
from control_plane.model_weight_providers import (
    OnpremAiModelWeightSource,
    model_weights_cache_key_for,
    model_weight_source_columns,
)
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    ControlPlaneNodeRow,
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
    InferenceNodeRow,
    InferenceNodeSessionRow,
    ModelCatalogRow,
    CachedFileSetProviderSigningPolicyRow,
)


async def add_model_catalog(
    session: AsyncSession,
    model_catalog_id: str = "onprem-ai",
) -> ModelCatalogRow:
    """Register one model catalog, unless it is registered: every desired model weight
    records the catalog it was requested from, so a test that adds weight rows adds the
    catalog they name."""
    existing = await session.get(ModelCatalogRow, model_catalog_id)
    if existing is not None:
        return existing
    row = ModelCatalogRow(
        source_location="https://192.0.2.10/___probe___/catalog.git",
        git_ref="main",
        model_catalog_id=model_catalog_id,
        retained_revisions=3,
        enabled=True,
        created_at=datetime.now(UTC),
    )
    session.add(row)
    await session.flush()
    return row


async def set_signing_policy(
    session: AsyncSession,
    *,
    verify_signatures: bool = True,
    sigstore_identity: str | None = None,
    sigstore_issuer: str | None = None,
    provider: str = "onprem-ai",
) -> CachedFileSetProviderSigningPolicyRow:
    """Set a model weight provider's signing policy, making its row when it has none."""
    row = await session.get(CachedFileSetProviderSigningPolicyRow, provider)
    if row is None:
        row = CachedFileSetProviderSigningPolicyRow(provider=provider, updated_at=datetime.now(UTC))
        session.add(row)
    row.verify_signatures = verify_signatures
    row.sigstore_identity = sigstore_identity
    row.sigstore_issuer = sigstore_issuer
    await session.flush()
    return row


def inference_node_row(
    inference_node_id: uuid.UUID,
    display_name: str = "gpu-1",
    administrative_state: str = "active",
    applied_desired_state_revision: int = 0,
) -> InferenceNodeRow:
    now = datetime.now(UTC)
    return InferenceNodeRow(
        inference_node_id=inference_node_id,
        hostname=display_name,
        latest_boot_id="boot",
        lifecycle_manager_version="test",
        execution_class="EXECUTION_CLASS_CONTAINER",
        container_runtime="docker",
        container_runtime_version="27",
        supports_dynamic_mig=False,
        administrative_state=administrative_state,
        administrative_state_changed_at=now,
        observed_state_revision=0,
        applied_desired_state_revision=applied_desired_state_revision,
        first_seen_at=now,
        latest_snapshot_at=None,
    )


async def add_connected_inference_node(
    sessions: async_sessionmaker[AsyncSession],
    inference_node_id: uuid.UUID,
    *,
    display_name: str = "gpu-1",
    administrative_state: str = "active",
    deployment_plan_format_versions: tuple[int, ...] = (
        BASE_DEPLOYMENT_PLAN_FORMAT_VERSION,
        ENV_FILES_DEPLOYMENT_PLAN_FORMAT_VERSION,
        DEPLOYMENT_PLAN_FORMAT_VERSION,
    ),
) -> uuid.UUID:
    """Insert one inference node with an active session; returns the session id.

    ``deployment_plan_format_versions`` are what the node's hello would have reported;
    the default is a node running current software.
    """
    now = datetime.now(UTC)
    control_plane_node_id = uuid.uuid4()
    cp_backend_instance_id = uuid.uuid4()
    inference_node_session_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        # The backend instance row points at the control-plane node row; without a
        # relationship the unit of work keeps the order rows were added, so the parent
        # is flushed first.
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=cp_backend_instance_id,
                control_plane_node_id=control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        session.add(
            inference_node_row(
                inference_node_id,
                display_name=display_name,
                administrative_state=administrative_state,
            )
        )
        await session.flush()
        session.add(
            InferenceNodeSessionRow(
                inference_node_session_id=inference_node_session_id,
                inference_node_id=inference_node_id,
                control_plane_node_id=control_plane_node_id,
                cp_backend_instance_id=cp_backend_instance_id,
                inference_node_boot_id="boot",
                connected_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                ended_at=None,
                end_reason=None,
            )
        )
        for deployment_plan_format_version in deployment_plan_format_versions:
            session.add(
                InferenceNodeDeploymentPlanFormatVersionRow(
                    inference_node_id=inference_node_id,
                    deployment_plan_format_version=deployment_plan_format_version,
                )
            )
        await session.commit()
    return inference_node_session_id


def desired_model_weight_row(
    inference_node_id: uuid.UUID,
    repository: str,
    model_catalog_id: str = "onprem-ai",
) -> DesiredInferenceNodeCachedFileSetRow:
    """One desired OnPrem AI model weight of a whole repository; the id equals it.

    The row records the model catalog it was requested from, the catalog the desired
    state's signing policy resolves from.
    """
    source = OnpremAiModelWeightSource(repository=repository)
    return DesiredInferenceNodeCachedFileSetRow(
        inference_node_id=inference_node_id,
        **model_weight_source_columns(source),
        content_kind="model-weights",
        cache_key=model_weights_cache_key_for(source),
        model_catalog_id=model_catalog_id,
        retention_policy="RETENTION_POLICY_RETAIN",
        requested_at=datetime.now(UTC),
        requested_by_user_id=None,
    )


#: The plan every test replica runs unless a test names another: a digest of a probe
#: string, so it can never be mistaken for a plan a real profile rendered.
TEST_DEPLOYMENT_PLAN_DIGEST = "tree-" + hashlib.sha256(b"___probe___ deployment plan").hexdigest()
TEST_DEPLOYMENT_PLAN_COMPOSE_SHA256 = hashlib.sha256(b"___probe___ compose.yaml").hexdigest()


async def add_desired_inference_service(
    session: AsyncSession,
    inference_node_id: uuid.UUID,
    *,
    model_catalog_id: str = "onprem-ai",
    deploy_profile_path: str = "rtx6k/model-a",
    routing_model_id: str | None = "model-a",
    model_weight_directory: str = "onprem-ai/org--Model-A--model",
    model_image_id: str = "vllm/vllm-openai:v0.19.1-cu130",
    gpu_uuid: str | None = "GPU-1729481e",
    inference_service_replica_id: str | None = None,
    deployment_plan_digest: str = TEST_DEPLOYMENT_PLAN_DIGEST,
    requested_at: datetime | None = None,
    vram_allocated_bytes: int = 8 * (1 << 30),
) -> tuple[DesiredInferenceServiceRow, DesiredInferenceServiceReplicaRow]:
    """One deployed deploy profile and its single replica on one inference node.

    Writes exactly what a deploy writes, in foreign-key order: the plan's index (once
    per digest), the service, the replica, and the replica's GPU, weight directory and
    image rows. The caller commits.
    """
    if await session.get(DeploymentPlanRow, deployment_plan_digest) is None:
        session.add(
            DeploymentPlanRow(
                deployment_plan_digest=deployment_plan_digest,
                deployment_plan_format_version=BASE_DEPLOYMENT_PLAN_FORMAT_VERSION,
                stored_at=datetime.now(UTC),
            )
        )
        await session.flush()
        session.add(
            DeploymentPlanFileRow(
                deployment_plan_digest=deployment_plan_digest,
                relative_path="compose.yaml",
                size_bytes=128,
                sha256=TEST_DEPLOYMENT_PLAN_COMPOSE_SHA256,
            )
        )
    inference_service_id = str(uuid.uuid4())
    inference_service_replica_id = inference_service_replica_id or str(uuid.uuid4())
    moment = requested_at or datetime.now(UTC)
    service = DesiredInferenceServiceRow(
        deployed_profile_snapshot_digest="tree-" + "0" * 64,
        deploy_profile_digest="tree-" + "0" * 64,
        inference_service_id=inference_service_id,
        model_catalog_id=model_catalog_id,
        deploy_profile_path=deploy_profile_path,
        routing_model_id=routing_model_id,
        requested_at=moment,
        requested_by_user_id=None,
        deploy_request_id=uuid.uuid4(),
    )
    session.add(service)
    await session.flush()
    replica = DesiredInferenceServiceReplicaRow(
        inference_service_replica_id=inference_service_replica_id,
        inference_service_id=inference_service_id,
        inference_node_id=inference_node_id,
        deployment_plan_digest=deployment_plan_digest,
        restarted_at=None,
        requested_at=moment,
    )
    session.add(replica)
    await session.flush()
    if gpu_uuid is not None:
        session.add(
            DesiredInferenceServiceReplicaGpuAssignmentRow(
                inference_service_replica_id=inference_service_replica_id,
                inference_service_id=inference_service_id,
                inference_node_id=inference_node_id,
                gpu_uuid=gpu_uuid,
                position=0,
                vram_allocated_bytes=vram_allocated_bytes,
            )
        )
    session.add(
        DesiredInferenceServiceReplicaCachedFileSetMountRow(
            inference_service_replica_id=inference_service_replica_id,
            cached_file_set_path=model_weight_directory,
            position=0,
        )
    )
    session.add(
        DesiredInferenceServiceReplicaModelImageRow(
            inference_service_replica_id=inference_service_replica_id,
            model_image_id=model_image_id,
            position=0,
        )
    )
    await session.flush()
    return service, replica


def desired_model_image_row(
    inference_node_id: uuid.UUID,
    image_reference: str,
    expected_digest: str,
) -> DesiredInferenceNodeModelImageRow:
    """One desired model image; the id is the tagged reference without its digest."""
    return DesiredInferenceNodeModelImageRow(
        inference_node_id=inference_node_id,
        model_image_id=image_reference,
        image_reference=image_reference,
        expected_digest=expected_digest,
        retention_policy="RETENTION_POLICY_RETAIN",
        requested_at=datetime.now(UTC),
        requested_by_user_id=None,
    )


def hardware_inventory_row(
    *,
    gpu_uuid: str,
    capacity_bytes: int,
    compute_device_id: str = "gpu-0",
    gpu_model: str | None = "nvidia-rtx-pro-6000-blackwell",
    gpu_display_name: str | None = "NVIDIA RTX PRO 6000 Blackwell Workstation Edition",
    compute_capability: str | None = None,
    observed_at: datetime | None = None,
    driver_reserved_bytes: int | None = None,
    memory_total_bytes: int | None = None,
) -> dict:
    """One node hardware inventory with a single GPU, as the node row stores it.

    Built through ``NodeHardwareInventory`` rather than as a literal so it stays valid
    when the inventory models change; ``node_hardware_inventory_from_storage`` reads back
    exactly this shape.
    """
    return NodeHardwareInventory(
        schema_version=1,
        observed_at=observed_at or datetime.now(UTC),
        operating_system=OperatingSystemIdentity(
            id="linux",
            name="Linux",
            version=None,
            build_id=None,
            architecture="x86-64",
            description=None,
        ),
        system=SystemIdentity(
            vendor=None,
            model=None,
            model_identifier=None,
            display_name=None,
            sku=None,
            environment_type=None,
            identity_source=None,
        ),
        processors=(),
        memory_total_bytes=memory_total_bytes,
        compute_devices=(
            ComputeDevice(
                compute_device_id=compute_device_id,
                kind=ComputeDeviceKind.GPU,
                vendor="nvidia",
                model=gpu_model,
                display_name=gpu_display_name,
                provider="nvidia",
                provider_device_id=gpu_uuid,
                pci=None,
                parent_compute_device_id=None,
                partition_profile=None,
                memory=ComputeDeviceMemory(
                    model=None, capacity_bytes=capacity_bytes, driver_reserved_bytes=driver_reserved_bytes
                ),
                access_backends=(),
                capabilities=(),
                identity_source=None,
                compute_capability=compute_capability,
            ),
        ),
    ).model_dump(mode="json")


async def import_shipped_hardware_catalog(sessions, object_store) -> None:
    """Import the hardware catalog that ships with the control plane, as startup does,
    so the node's GPUs resolve to their product."""
    from pathlib import Path

    from control_plane.hardware_catalog import import_hardware_catalog

    root = Path(__file__).resolve().parents[2] / "hardware-catalog"
    files = {
        path.relative_to(root).as_posix(): path.read_bytes()
        for path in root.rglob("*")
        if path.is_file()
    }
    async with sessions() as session:
        await import_hardware_catalog(session, object_store, files)
        await session.commit()


class FakeRegistry:
    """An image registry answering one manifest per image digest, and counting calls;
    an image it does not know answers 404, as a registry does."""

    def __init__(self) -> None:
        self.layer_sizes_by_digest: dict[str, list[int]] = {}
        self.calls = 0

    def handle(self, request: httpx.Request) -> httpx.Response:
        self.calls += 1
        digest = request.url.path.rsplit("/", 1)[-1]
        sizes = self.layer_sizes_by_digest.get(digest)
        if sizes is None:
            return httpx.Response(404, json={"errors": [{"code": "MANIFEST_UNKNOWN"}]})
        return httpx.Response(
            200,
            json={
                "mediaType": "application/vnd.oci.image.manifest.v1+json",
                "layers": [{"digest": digest, "size": size} for size in sizes],
            },
        )
