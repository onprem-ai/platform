"""Build the complete, revisioned ``DesiredState`` for one inference node.

The revision is per node and lives in ``inference_nodes.desired_state_revision``. It
advances only when the fingerprint of the desired configuration changes or an operator
forces a new revision (retry), so a reconnecting node that already applied the current
revision does not re-apply an identical state.

A revision is complete: the replicas it carries and every model weight directory and
model image they reference are built from the same transaction, because an inference
node refuses a replica whose artifacts the revision does not list. Each replica's spec
is assembled from typed records and points at its deployment plan; no stored document
is parsed on the way.
"""

import asyncio
import hashlib
import logging
import uuid
from collections.abc import Sequence
from datetime import UTC, datetime

from google.protobuf.duration_pb2 import Duration
from google.protobuf.timestamp_pb2 import Timestamp
from pydantic import BaseModel, ConfigDict, ValidationError
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")

from control_plane.control_plane_addresses import admin_url
from control_plane.env_files import decrypt_env_file_bytes
from control_plane.model_weight_provider_access_tokens import read_huggingface_access_token
from control_plane.model_weight_providers import (
    model_weight_source_from_columns,
    model_weight_source_to_protobuf,
)
from control_plane.audit import AuditTarget, AuditTrigger, SystemActor, record_audit
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.seed import record_error_report
from control_plane.smoke_test_failures import bounded_error_message
from control_plane.certificate_authority import trusted_roots
from control_plane.software_updates.compatibility import release_of_build
from control_plane.build_version import installed_build_version
from control_plane.control_plane_address import (
    address_in_effect_of,
    admin_address_in_effect_of,
    config_file_addresses_of,
    every_machine,
)
from control_plane.models import (
    ControlPlaneNodeRow,
    ControlPlaneSettingsRow,
    DeploymentPlanFileRow,
    DeploymentPlanRow,
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    DesiredInferenceNodeModelImageRow,
    DesiredInferenceNodeCachedFileSetRow,
    DesiredInferenceServiceReplicaGpuAssignmentRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaPinnedEnvFileRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    EnvFileRow,
    EnvFileVersionRow,
    InferenceNodeRow,
    CachedFileSetProviderSigningPolicyRow,
)


GIB = 1 << 30
# The transition policy every replica holding GPUs is sent: stop the old copy before
# starting the new one, and wait for its GPUs to drain. Control-plane constants: the
# contract carries them, no deploy profile states them, and no operator can usefully
# tune them.
GPU_DRAIN_MAXIMUM_USED_VRAM_BYTES = GIB
GPU_DRAIN_STABLE_FOR_SECONDS = 5
GPU_DRAIN_TIMEOUT_SECONDS = 120
GPU_DRAIN_POLL_INTERVAL_SECONDS = 1


def _pin_is_stale(pinned_version: str) -> bool:
    """Whether a software update pin no longer names this control plane's own release,
    the only target the release server gives an inference node: a pin left from before
    the control plane's own update is never sent, so it cannot take a node anywhere but
    to its control plane's release. No release is compared as older or newer."""
    own = release_of_build(installed_build_version())
    return own is None or own.exact != pinned_version


async def _pinned_env_files_by_replica_id(
    database_session: AsyncSession, replica_ids: list[str]
) -> dict[str, list[pb.PinnedEnvFile]]:
    """Each replica's pinned env files, in plan order, with the bytes decrypted.

    The one place an env file version's bytes leave their ciphertext for an inference
    node. A hard-deleted version is sent flagged, with its hash and no bytes, so the
    node fails the replica naming it rather than running without it. Decryption is
    offloaded: it is cryptographic work over operator-sized input.
    """
    pinned_env_files_by_replica_id: dict[str, list[pb.PinnedEnvFile]] = {}
    pins = (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaPinnedEnvFileRow,
                EnvFileVersionRow,
                EnvFileRow.env_file_name,
            )
            .join(
                EnvFileVersionRow,
                EnvFileVersionRow.env_file_version_id
                == DesiredInferenceServiceReplicaPinnedEnvFileRow.env_file_version_id,
            )
            .join(EnvFileRow, EnvFileRow.env_file_id == EnvFileVersionRow.env_file_id)
            .where(
                DesiredInferenceServiceReplicaPinnedEnvFileRow.inference_service_replica_id.in_(
                    replica_ids
                )
            )
            .order_by(
                DesiredInferenceServiceReplicaPinnedEnvFileRow.inference_service_replica_id,
                DesiredInferenceServiceReplicaPinnedEnvFileRow.position,
            )
        )
    ).tuples()
    for pin, pinned_version, env_file_name in pins:
        encrypted_env_file_bytes = pinned_version.encrypted_env_file_bytes
        secret_env_file_bytes = b""
        if encrypted_env_file_bytes is not None:
            try:
                secret_env_file_bytes = await asyncio.to_thread(
                    decrypt_env_file_bytes,
                    pinned_version.env_file_version_id,
                    encrypted_env_file_bytes,
                )
            except (ValueError, RuntimeError) as exc:
                raise RuntimeError(
                    f"Version {pinned_version.env_file_version_number} of env file "
                    f"{env_file_name!r} (sha256 {pinned_version.env_file_sha256}) cannot be "
                    f"decrypted for inference service replica "
                    f"{pin.inference_service_replica_id} ({type(exc).__name__}): {exc}"
                ) from exc
        pinned_env_files_by_replica_id.setdefault(pin.inference_service_replica_id, []).append(
            pb.PinnedEnvFile(
                env_file_id=str(pin.env_file_id),
                env_file_version_number=pinned_version.env_file_version_number,
                env_file_name_as_rendered=pin.env_file_name_as_rendered,
                env_file_bytes=secret_env_file_bytes,
                env_file_version_deleted=encrypted_env_file_bytes is None,
                env_file_sha256=pinned_version.env_file_sha256,
                container_path=pin.container_path or "",
            )
        )
    return pinned_env_files_by_replica_id


class UnknownInferenceNodeError(LookupError):
    def __init__(self, inference_node_id: uuid.UUID) -> None:
        super().__init__(
            f"Inference node {inference_node_id} is not registered with the control plane"
        )
        self.inference_node_id = inference_node_id


def desired_state_fingerprint(desired_state: pb.DesiredState) -> str:
    """SHA-256 over the deterministic serialization of the desired configuration.

    ``created_at`` is envelope metadata (the node clears it before comparing) and
    ``desired_state_revision`` is the value derived from this fingerprint; neither may
    feed the fingerprint or every bump would produce a new fingerprint.
    """
    comparable = pb.DesiredState()
    comparable.CopyFrom(desired_state)
    comparable.ClearField("created_at")
    comparable.ClearField("desired_state_revision")
    return hashlib.sha256(comparable.SerializeToString(deterministic=True)).hexdigest()


def _connection_spec(
    machine: ControlPlaneNodeRow | None,
    trust_bundle_pem: list[str],
) -> pb.ConnectionSpec:
    """The endpoints this control plane's services are reachable on, and the trust
    bundle the node verifies them with. The trust bundle travels here so a root
    rotation reaches every node the way every other change does.

    Every inference node connection reaches the control-plane machine its management
    stream is connected to, on the inference port, so the node needs no address here:
    the inference API tunnel and the metrics writes are switched on once a control-plane
    machine has an address for inference nodes in effect
    (``control_plane.control_plane_address``), and stay off without one. ``machine`` is
    the first such machine, by hostname (``_first_machine_with_an_address``), so every
    control-plane backend instance builds the same desired state.
    """
    if machine is None:
        return pb.ConnectionSpec(trust_bundle_pem=trust_bundle_pem)
    admin_address = admin_address_in_effect_of(machine) or address_in_effect_of(machine).address
    admin_https_port = config_file_addresses_of(machine).admin_https_port
    return pb.ConnectionSpec(
        inference_api_tunnel_enabled=True,
        metrics_forwarding_enabled=True,
        trust_bundle_pem=trust_bundle_pem,
        # That machine's web UI: the default address of `onprem-ai-ctl login`. The node
        # never dials it; it may not even be reachable from the node. Empty while the
        # machine has not reported its port.
        control_plane_api_url=(
            admin_url(admin_address, admin_https_port)
            if admin_address is not None and admin_https_port is not None
            else ""
        ),
    )


async def _first_machine_with_an_address(
    database_session: AsyncSession,
) -> ControlPlaneNodeRow | None:
    """The first control-plane machine, by hostname, that has an address for inference
    nodes in effect; None when no machine has one."""
    for machine in await every_machine(database_session):
        if address_in_effect_of(machine).address is not None:
            return machine
    return None


#: The provider whose signing policy every inference node verifies with: the one that
#: signs its model weights. Hugging Face publishes no signatures, so the node never
#: verifies its downloads.
SIGNING_PROVIDER = "onprem-ai"


async def model_storage_spec(database_session: AsyncSession) -> pb.ModelStorageSpec:
    """The signing policy every inference node verifies its model weights with: the
    OnPrem AI provider's (``cached_file_set_provider_signing_policies``, Configuration →
    Providers).

    A missing row (a start before migration 0115 ran cannot happen; a deleted row is a
    broken invariant) gives the baseline the node itself applies: verification on with
    no identity, which the node reports on every desired weight rather than downloading
    unverified bytes. An empty issuer pins the identity alone.
    """
    provider_row = await database_session.get(CachedFileSetProviderSigningPolicyRow, SIGNING_PROVIDER)
    if provider_row is None:
        return pb.ModelStorageSpec(verify_signatures=True)
    return pb.ModelStorageSpec(
        verify_signatures=provider_row.verify_signatures,
        sigstore_identity=provider_row.sigstore_identity or "",
        sigstore_issuer=provider_row.sigstore_issuer or "",
    )


def _error_report_settings_spec(
    control_plane_settings: ControlPlaneSettingsRow | None,
) -> pb.ErrorReportSettings:
    """What the inference node keeps of its error report packages (contract 4.4).

    An empty directory or a zero cap means the node's own defaults, so an unset setting is
    delivered as empty rather than as this plane's own path. The control plane's own
    directory and cap (the other half of the same settings row) never appear here: a node
    that received them would write its packages to a path that does not exist on it. And
    because the fingerprint hashes the serialized message, changing either setting gives
    every inference node a new revision, exactly as changing a replica does.
    """
    if control_plane_settings is None:
        return pb.ErrorReportSettings()
    return pb.ErrorReportSettings(
        package_directory=(
            control_plane_settings.inference_node_error_report_package_directory or ""
        ),
        package_cap_bytes=(
            control_plane_settings.inference_node_error_report_package_cap_bytes or 0
        ),
    )


def _replica_removal_request_grace(
    control_plane_settings: ControlPlaneSettingsRow | None,
) -> Duration | None:
    """How long a removed replica's running requests may take to finish; None (the
    field absent) leaves the node's own default. A change gives every inference node a
    new revision, and restarts no replica: the field is node-wide, outside every
    replica's spec."""
    seconds = (
        control_plane_settings.replica_removal_request_grace_seconds
        if control_plane_settings is not None
        else None
    )
    return _duration(seconds) if seconds is not None else None


#: A desired cached file set's content kind, as the contract names it.
_CONTENT_KINDS = {
    "model-weights": pb.CONTENT_KIND_MODEL_WEIGHTS,
    "benchmarks": pb.CONTENT_KIND_BENCHMARKS,
}


def cached_file_set_spec_from_row(cached_file_set: DesiredInferenceNodeCachedFileSetRow) -> pb.CachedFileSetSpec:
    """One desired cached file set: its cache key, what it is used for, its source, and
    whether an operator paused its download."""
    model_weight = model_weight_spec_from_row(cached_file_set)
    return pb.CachedFileSetSpec(
        cache_key=cached_file_set.cache_key,
        content_kind=_CONTENT_KINDS[cached_file_set.content_kind],
        retention=model_weight.retention,
        source=model_weight.source,
        paused=cached_file_set.paused_at is not None,
    )


class UnreadableDesiredEntry(BaseModel):
    """One stored desired entry of a node the control plane cannot turn into its spec:
    left out of the desired state, so the rest of the node's desired state is built and
    sent, and reported with the reason."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True, arbitrary_types_allowed=True)

    #: What the entry is, in operator words: "cached file set onprem-ai/<cache key>".
    entry: str
    #: The ids that name it in the error report.
    involved_object_ids: dict[str, str]
    error: Exception


def cached_file_set_lists(
    cached_file_sets: list[DesiredInferenceNodeCachedFileSetRow],
) -> tuple[list[pb.ModelWeightSpec], pb.CachedFileSets, list[UnreadableDesiredEntry]]:
    """Both lists a desired state carries, built from the same rows so they never
    disagree: ``model_weights`` with the sets of content kind model weights, for an
    inference node of an earlier release of this major version, and
    ``cached_file_sets`` with every set, which a node of this release acts on alone.

    A row whose stored source no longer reads (a name an earlier release stored that a
    rule now refuses, a row changed by hand) is left out of both lists and answered in
    the third: a cached file set is a cache, and one entry the control plane cannot
    read never keeps the node from its desired state. The node removes a set it no
    longer receives unless a replica mounts it, and downloads it again once it is
    requested again."""
    model_weights: list[pb.ModelWeightSpec] = []
    specs: list[pb.CachedFileSetSpec] = []
    unreadable: list[UnreadableDesiredEntry] = []
    for row in cached_file_sets:
        try:
            spec = cached_file_set_spec_from_row(row)
            model_weight = model_weight_spec_from_row(row) if row.content_kind == "model-weights" else None
        except Exception as error:  # noqa: BLE001 - one unreadable row is reported and left out, never fatal to the node
            unreadable.append(
                UnreadableDesiredEntry(
                    entry=f"cached file set {row.provider}/{row.cache_key}",
                    involved_object_ids={
                        "inference_node_id": str(row.inference_node_id),
                        "provider": row.provider,
                        "cache_key": row.cache_key,
                    },
                    error=error,
                )
            )
            continue
        specs.append(spec)
        if model_weight is not None:
            model_weights.append(model_weight)
    return model_weights, pb.CachedFileSets(specs=specs), unreadable


def model_image_specs(
    model_images: list[DesiredInferenceNodeModelImageRow],
) -> tuple[list[pb.ModelImageSpec], list[UnreadableDesiredEntry]]:
    """The desired model images; a row that does not read is left out and answered in
    the second list, as for cached file sets."""
    specs: list[pb.ModelImageSpec] = []
    unreadable: list[UnreadableDesiredEntry] = []
    for row in model_images:
        try:
            specs.append(model_image_spec_from_row(row))
        except Exception as error:  # noqa: BLE001 - one unreadable row is reported and left out, never fatal to the node
            unreadable.append(
                UnreadableDesiredEntry(
                    entry=f"model image {row.model_image_id}",
                    involved_object_ids={
                        "inference_node_id": str(row.inference_node_id),
                        "model_image_id": row.model_image_id,
                    },
                    error=error,
                )
            )
    return specs, unreadable


#: The error code of a desired entry the control plane cannot read.
UNREADABLE_DESIRED_ENTRY_CODE = "desired-entry-unreadable"


def unreadable_reason(error: Exception) -> str:
    """Why a stored entry does not read, in its own words: a validation error's field
    and message (without pydantic's framing, which would push the reason past the
    crop), any other error's text."""
    if isinstance(error, ValidationError):
        return "; ".join(
            f"{'.'.join(str(part) for part in issue['loc'])}: {issue['msg']}" for issue in error.errors()
        )
    return f"{type(error).__name__}: {error}"


def unreadable_desired_entry_error(
    inference_node_display_name: str, entry: UnreadableDesiredEntry
) -> ErrorDetailView:
    """The operator message of an entry the control plane cannot read: expected, the
    operator removes it and requests it again."""
    detail = bounded_error_message(unreadable_reason(entry.error), 400)
    return ErrorDetailView(
        code=UNREADABLE_DESIRED_ENTRY_CODE,
        message=(
            f"Inference node {inference_node_display_name} does not receive its {entry.entry}.\n"
            f"Cause:   the control plane cannot read what it stored for it: {detail}\n"
            f"Fix:     1. Remove it under Servers, {inference_node_display_name}, Downloads.\n"
            "         2. Request it again (deploy the model, or start the benchmark)."
        ),
        retryable=False,
        context={"entry": entry.entry},
    )


async def report_unreadable_desired_entry(
    inference_node_display_name: str, entry: UnreadableDesiredEntry
) -> tuple[ErrorDetailView, str]:
    """Log and report one entry the control plane cannot read; answers its message and
    the error report id. Reports coalesce (record_error_report), so a node that connects
    again and again, or a page read again and again, keeps one report per entry."""
    error = unreadable_desired_entry_error(inference_node_display_name, entry)
    logger.warning(
        "The %s of inference node %s cannot be read by the control plane; it is left out "
        "of the node's desired state (%s: %s)",
        entry.entry,
        inference_node_display_name,
        type(entry.error).__name__,
        bounded_error_message(str(entry.error), 400),
    )
    error_report_id = await record_error_report(
        domain="inference-nodes",
        operation="desired state: build",
        error=error,
        exception=entry.error,
        involved_object_ids=entry.involved_object_ids,
        request_capture=None,
        authenticated_user_id=None,
        client_ip=None,
    )
    return error, error_report_id


async def report_unreadable_desired_entries(
    inference_node_display_name: str, unreadable: list[UnreadableDesiredEntry]
) -> None:
    """Report each entry left out of a node's desired state."""
    for entry in unreadable:
        await report_unreadable_desired_entry(inference_node_display_name, entry)


def model_weight_spec_from_row(
    model_weight: DesiredInferenceNodeCachedFileSetRow,
) -> pb.ModelWeightSpec:
    """One desired cached file set as an inference node of an earlier release reads it:
    its cache key (also the node's directory name) and its source."""
    return pb.ModelWeightSpec(
        model_weights_cache_key=model_weight.cache_key,
        retention=pb.RetentionPolicy.Value(model_weight.retention_policy),
        source=model_weight_source_to_protobuf(
            model_weight_source_from_columns(
                model_weight.provider,
                model_weight.repository,
                model_weight.revision,
                model_weight.files,
            )
        ),
    )


def model_image_spec_from_row(model_image: DesiredInferenceNodeModelImageRow) -> pb.ModelImageSpec:
    """One desired model image: its id (the tagged reference) and the digest to pull, or
    an empty digest for an image named by its tag only (the node resolves it), and
    whether an operator paused its download."""
    return pb.ModelImageSpec(
        model_image_id=model_image.model_image_id,
        image_reference=model_image.image_reference,
        expected_digest=model_image.expected_digest or "",
        retention=pb.RetentionPolicy.Value(model_image.retention_policy),
        paused=model_image.paused_at is not None,
    )


def _duration(seconds: int) -> Duration:
    duration = Duration()
    duration.FromSeconds(seconds)
    return duration


def _timestamp(value: datetime) -> Timestamp:
    timestamp = Timestamp()
    timestamp.FromDatetime(value)
    return timestamp


def replica_transition_policy(gpu_uuids: list[str]) -> pb.ReplicaTransitionPolicy:
    """How the node replaces a replica: exclusively on its GPUs, old copy first."""
    return pb.ReplicaTransitionPolicy(
        exclusive_resource_group="gpu:" + ",".join(sorted(gpu_uuids)) if gpu_uuids else "",
        replacement_strategy=pb.REPLACEMENT_STRATEGY_STOP_BEFORE_START,
        gpu_drain=pb.GpuDrainPolicy(
            maximum_used_vram_bytes=GPU_DRAIN_MAXIMUM_USED_VRAM_BYTES,
            stable_for=_duration(GPU_DRAIN_STABLE_FOR_SECONDS),
            timeout=_duration(GPU_DRAIN_TIMEOUT_SECONDS),
            poll_interval=_duration(GPU_DRAIN_POLL_INTERVAL_SECONDS),
        ),
    )


async def inference_service_replica_specs(
    database_session: AsyncSession, replicas: Sequence[DesiredInferenceServiceReplicaRow]
) -> list[pb.InferenceServiceReplicaSpec]:
    """Each replica's spec, assembled from typed records only.

    The spec points at the replica's deployment plan and carries the index the node
    needs before it opens the plan: the plan's files with their digests, the GPUs, and
    the model weight directories. Nothing here parses a stored document; the plan's
    content reaches the node as the files themselves. The replica's pinned env files
    travel inline, bytes included: they are secrets and never part of a plan.
    """
    if not replicas:
        return []
    replica_ids = [replica.inference_service_replica_id for replica in replicas]
    service_ids = {replica.inference_service_id for replica in replicas}
    plan_digests = {replica.deployment_plan_digest for replica in replicas}
    routing_model_id_by_service_id: dict[str, str | None] = {}
    gateway_paths_by_service_id: dict[str, list[pb.GatewayPathPrefix]] = {}
    family_upstreams_by_service_id: dict[str, list[pb.ApiFamilyUpstream]] = {}
    byte_stream_upstreams_by_service_id: dict[str, list[pb.GatewayUpstream]] = {}
    for service in (
        await database_session.scalars(
            select(DesiredInferenceServiceRow).where(
                DesiredInferenceServiceRow.inference_service_id.in_(service_ids)
            )
        )
    ).all():
        service_id = service.inference_service_id
        routing_model_id_by_service_id[service_id] = service.routing_model_id
        gateway_paths_by_service_id[service_id] = [
            pb.GatewayPathPrefix(
                path_prefix=path,
                upstream_path_prefix=upstream_prefix,
                gateway_upstream=pb.GatewayUpstream(container=container, port=port),
            )
            for path, upstream_prefix, container, port in zip(
                service.gateway_path_prefixes or [],
                service.gateway_upstream_path_prefixes or [],
                service.gateway_path_upstream_containers or [],
                service.gateway_path_upstream_ports or [],
                strict=True,
            )
        ]
        family_upstreams_by_service_id[service_id] = [
            pb.ApiFamilyUpstream(
                api_protocol=protocol,
                gateway_upstream=pb.GatewayUpstream(container=container, port=port),
            )
            for protocol, container, port in (
                (
                    pb.API_PROTOCOL_OPENAI,
                    service.openai_upstream_container,
                    service.openai_upstream_port,
                ),
                (
                    pb.API_PROTOCOL_ANTHROPIC,
                    service.anthropic_upstream_container,
                    service.anthropic_upstream_port,
                ),
            )
            if container is not None and port is not None
        ]
        byte_stream_upstreams_by_service_id[service_id] = [
            pb.GatewayUpstream(container=container, port=port)
            for container, port in zip(
                service.byte_stream_upstream_containers or [],
                service.byte_stream_upstream_ports or [],
                strict=True,
            )
        ]
    gpu_uuids_by_replica_id: dict[str, list[str]] = {}
    for replica_id, gpu_uuid in (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaGpuAssignmentRow.inference_service_replica_id,
                DesiredInferenceServiceReplicaGpuAssignmentRow.gpu_uuid,
            )
            .where(
                DesiredInferenceServiceReplicaGpuAssignmentRow.inference_service_replica_id.in_(
                    replica_ids
                )
            )
            .order_by(DesiredInferenceServiceReplicaGpuAssignmentRow.position)
        )
    ).tuples():
        gpu_uuids_by_replica_id.setdefault(replica_id, []).append(gpu_uuid)
    directories_by_replica_id: dict[str, list[str]] = {}
    for replica_id, directory in (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaCachedFileSetMountRow.inference_service_replica_id,
                DesiredInferenceServiceReplicaCachedFileSetMountRow.cached_file_set_path,
            )
            .where(
                DesiredInferenceServiceReplicaCachedFileSetMountRow.inference_service_replica_id.in_(
                    replica_ids
                )
            )
            .order_by(DesiredInferenceServiceReplicaCachedFileSetMountRow.position)
        )
    ).tuples():
        directories_by_replica_id.setdefault(replica_id, []).append(directory)
    format_version_by_digest = dict(
        (
            await database_session.execute(
                select(
                    DeploymentPlanRow.deployment_plan_digest,
                    DeploymentPlanRow.deployment_plan_format_version,
                ).where(DeploymentPlanRow.deployment_plan_digest.in_(plan_digests))
            )
        )
        .tuples()
        .all()
    )
    files_by_digest: dict[str, list[pb.DeploymentPlanFile]] = {}
    for plan_file in (
        await database_session.scalars(
            select(DeploymentPlanFileRow)
            .where(DeploymentPlanFileRow.deployment_plan_digest.in_(plan_digests))
            .order_by(DeploymentPlanFileRow.relative_path)
        )
    ).all():
        files_by_digest.setdefault(plan_file.deployment_plan_digest, []).append(
            pb.DeploymentPlanFile(
                relative_path=plan_file.relative_path,
                size_bytes=plan_file.size_bytes,
                sha256=plan_file.sha256,
            )
        )
    pinned_env_files_by_replica_id = await _pinned_env_files_by_replica_id(
        database_session, replica_ids
    )
    specs: list[pb.InferenceServiceReplicaSpec] = []
    for replica in replicas:
        gpu_uuids = gpu_uuids_by_replica_id.get(replica.inference_service_replica_id, [])
        spec = pb.InferenceServiceReplicaSpec(
            inference_service_id=replica.inference_service_id,
            inference_service_replica_id=replica.inference_service_replica_id,
            routing_model_id=routing_model_id_by_service_id.get(replica.inference_service_id)
            or "",
            gateway_path_prefixes=gateway_paths_by_service_id.get(
                replica.inference_service_id, []
            ),
            api_family_upstreams=family_upstreams_by_service_id.get(
                replica.inference_service_id, []
            ),
            byte_stream_upstreams=byte_stream_upstreams_by_service_id.get(
                replica.inference_service_id, []
            ),
            # The same names twice: an inference node of an earlier release reads
            # model_weight_directories, one of this release cached_file_set_mounts.
            model_weight_directories=directories_by_replica_id.get(
                replica.inference_service_replica_id, []
            ),
            cached_file_set_mounts=directories_by_replica_id.get(
                replica.inference_service_replica_id, []
            ),
            gpu=pb.GpuRequest(
                count=len(gpu_uuids),
                # The mode is deliberately unset: one replica holds its GPUs exclusively.
                device_ids=gpu_uuids,
            ),
            transition=replica_transition_policy(gpu_uuids),
            deployment_plan=pb.DeploymentPlanReference(
                deployment_plan_digest=replica.deployment_plan_digest,
                deployment_plan_format_version=format_version_by_digest[
                    replica.deployment_plan_digest
                ],
                files=files_by_digest.get(replica.deployment_plan_digest, []),
                pinned_env_files=pinned_env_files_by_replica_id.get(
                    replica.inference_service_replica_id, []
                ),
            ),
        )
        if replica.restarted_at is not None:
            spec.restarted_at.CopyFrom(_timestamp(replica.restarted_at))
        specs.append(spec)
    return specs


class DesiredStateBuilder:
    """Builds one node's desired state, incrementing the revision on change.

    The audit attribution (who caused this revision) is set by the caller
    through ``set_audit_attribution`` -- the builder itself has no actor,
    because it serves both operator commands and system paths.
    """
    def __init__(self, database_sessions: async_sessionmaker[AsyncSession]) -> None:
        self._database_sessions = database_sessions


    async def current_revision(self, inference_node_id: uuid.UUID) -> int:
        async with self._database_sessions() as database_session:
            revision = await database_session.scalar(
                select(InferenceNodeRow.desired_state_revision).where(
                    InferenceNodeRow.inference_node_id == inference_node_id
                )
            )
        if revision is None:
            raise UnknownInferenceNodeError(inference_node_id)
        return revision

    async def build_software_update_pin_only(
        self, inference_node_id: uuid.UUID, *, running_version: str
    ) -> pb.DesiredState | None:
        """The pin-only desired state for a node in the update_required state, or None
        when there is nothing to send.

        It carries the node's id, its current desired-state revision, the software
        update pin and ``lifecycle_manager_release_only``: the node hands the pin to its
        updater and keeps everything else it runs as it is (contracts/management.md,
        "Desired state"). Nothing is persisted, and the revision does not advance: the
        node does not store it as its desired state. Sent only for a pin that names this
        control plane's own release and that the node does not run yet; a pin left from
        before the control plane's own update is stale and never sent.
        """
        async with self._database_sessions() as database_session:
            inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
            if inference_node is None:
                raise UnknownInferenceNodeError(inference_node_id)
            desired_release = await database_session.get(
                DesiredInferenceNodeLifecycleManagerReleaseRow, inference_node_id
            )
            desired_state_revision = inference_node.desired_state_revision
        if desired_release is None or desired_release.rolled_back_at is not None:
            return None
        if _pin_is_stale(desired_release.version):
            return None
        # The pin is the release server's answer, checked when it was requested: it is
        # sent as it is, until the node runs it. No release is compared as older or newer.
        running = release_of_build(running_version)
        if running is not None and running.exact == desired_release.version:
            return None
        desired_state = pb.DesiredState(
            inference_node_id=str(inference_node_id),
            desired_state_revision=desired_state_revision,
            lifecycle_manager_release=pb.LifecycleManagerReleaseSpec(
                version=desired_release.version,
                manifest_sha256=desired_release.manifest_sha256,
                enter_maintenance_before_switch=desired_release.enter_maintenance_before_switch,
            ),
            lifecycle_manager_release_only=True,
        )
        desired_state.created_at.CopyFrom(_timestamp(datetime.now(UTC)))
        return desired_state

    async def build(
        self,
        inference_node_id: uuid.UUID,
        *,
        force_new_revision: bool = False,
        audit_trigger_kind: str = "internal",
        audit_trigger_context: dict[str, str] | None = None,
    ) -> pb.DesiredState:
        """Assemble the node's complete desired state and persist its revision.

        Runs in one transaction with the node row locked so concurrent builders
        (REST mutation, reconnect, Redis-forwarded push) agree on one revision.
        """
        async with self._database_sessions() as database_session:
            inference_node = await database_session.scalar(
                select(InferenceNodeRow)
                .where(InferenceNodeRow.inference_node_id == inference_node_id)
                .with_for_update()
            )
            if inference_node is None:
                raise UnknownInferenceNodeError(inference_node_id)
            cached_file_sets = (
                await database_session.scalars(
                    select(DesiredInferenceNodeCachedFileSetRow)
                    .where(
                        DesiredInferenceNodeCachedFileSetRow.inference_node_id == inference_node_id
                    )
                    .order_by(
                        DesiredInferenceNodeCachedFileSetRow.requested_at,
                        DesiredInferenceNodeCachedFileSetRow.provider,
                        DesiredInferenceNodeCachedFileSetRow.cache_key,
                    )
                )
            ).all()
            model_images = (
                await database_session.scalars(
                    select(DesiredInferenceNodeModelImageRow)
                    .where(DesiredInferenceNodeModelImageRow.inference_node_id == inference_node_id)
                    .order_by(
                        DesiredInferenceNodeModelImageRow.requested_at,
                        DesiredInferenceNodeModelImageRow.model_image_id,
                    )
                )
            ).all()
            inference_service_replicas = (
                await database_session.scalars(
                    select(DesiredInferenceServiceReplicaRow)
                    .where(
                        DesiredInferenceServiceReplicaRow.inference_node_id == inference_node_id,
                        # A removed replica is left out, so the node stops it; its row
                        # stays until the node confirms the stop.
                        DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
                    )
                    .order_by(
                        DesiredInferenceServiceReplicaRow.requested_at,
                        DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                    )
                )
            ).all()
            replica_specs = await inference_service_replica_specs(
                database_session, inference_service_replicas
            )
            control_plane_settings = await database_session.get(ControlPlaneSettingsRow, 1)
            model_storage = await model_storage_spec(database_session)
            # SECRET, sent as it is (like a pinned env file's bytes): the node downloads
            # gated and private Hugging Face repositories with it. None leaves the field
            # absent. The fingerprint covers it, so a set, replaced or cleared token is
            # a new revision.
            secret_huggingface_access_token = await read_huggingface_access_token(database_session)
            # The software update pin, when an operator has requested one: an
            # exact release in every built revision, so the fingerprint (and
            # with it the revision) advances when the pin changes exactly as
            # it does when any other desired fact changes. A pin that no longer
            # names this control plane's release is not sent: it is an earlier
            # update, never a request to go back, and the node would otherwise
            # install it. No release is compared as older or newer.
            desired_release = await database_session.get(
                DesiredInferenceNodeLifecycleManagerReleaseRow, inference_node_id
            )
            if desired_release is not None and desired_release.rolled_back_at is not None:
                logger.info(
                    "The software update pin %s of inference node %s rolled back on the "
                    "node; it is not sent until an operator requests an update again",
                    desired_release.version,
                    inference_node_id,
                )
                desired_release = None
            if desired_release is not None and _pin_is_stale(desired_release.version):
                logger.info(
                    "The software update pin %s of inference node %s is not this control "
                    "plane's release (%s); it is not sent",
                    desired_release.version,
                    inference_node_id,
                    installed_build_version(),
                )
                desired_release = None
            # One stored entry the control plane cannot read is left out and reported;
            # the rest of the node's desired state is built and sent.
            model_weight_specs, cached_file_set_specs, unreadable_sets = cached_file_set_lists(
                list(cached_file_sets)
            )
            image_specs, unreadable_images = model_image_specs(list(model_images))
            await report_unreadable_desired_entries(
                inference_node.display_name, [*unreadable_sets, *unreadable_images]
            )
            desired_state = pb.DesiredState(
                inference_node_id=str(inference_node_id),
                model_weights=model_weight_specs,
                cached_file_sets=cached_file_set_specs,
                model_images=image_specs,
                inference_service_replicas=replica_specs,
                connections=_connection_spec(
                    await _first_machine_with_an_address(database_session),
                    [root.certificate_pem for root in await trusted_roots(database_session)],
                ),
                model_storage=model_storage,
                huggingface_access_token=secret_huggingface_access_token,
                error_reports=_error_report_settings_spec(control_plane_settings),
                replica_removal_request_grace=_replica_removal_request_grace(
                    control_plane_settings
                ),
                lifecycle_manager_release=(
                    pb.LifecycleManagerReleaseSpec(
                        version=desired_release.version,
                        manifest_sha256=desired_release.manifest_sha256,
                        enter_maintenance_before_switch=desired_release.enter_maintenance_before_switch,
                    )
                    if desired_release is not None
                    else None
                ),
            )
            fingerprint = desired_state_fingerprint(desired_state)
            revision_incremented = (
                force_new_revision
                or fingerprint != inference_node.desired_state_fingerprint
            )
            if revision_incremented:
                inference_node.desired_state_revision += 1
                inference_node.desired_state_fingerprint = fingerprint
            desired_state.desired_state_revision = inference_node.desired_state_revision
            # The revision attribution: every new revision carries the actor
            # and origin that caused it, so the node-side event timeline
            # joins at (inference_node_id, revision). This is the join key
            # of the two-ledger architecture.
            if revision_incremented:
                await record_audit(
                    database_session,
                    action="desired-state.revision-built",
                    trigger=AuditTrigger(
                        kind=audit_trigger_kind,
                        context=audit_trigger_context or {},
                    ),
                    actor=SystemActor(),  # the revision builder carries no user yet
                    inference_node_id=inference_node_id,
                    targets=[
                        AuditTarget(
                            kind="desired-state-revision",
                            id=f"{inference_node_id}/{inference_node.desired_state_revision}",
                        ),
                    ],
                    outcome="succeeded",
                )
            await database_session.commit()
        desired_state.created_at.CopyFrom(_timestamp(datetime.now(UTC)))
        return desired_state
