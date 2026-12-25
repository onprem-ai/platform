"""Deploying a catalog model to an inference node, and everything an operator does next.

Command-oriented HTTP per ``CLAUDE.md``: the path scopes the operation and the last
segment is the method, identifiers travel in a typed body, one strict Pydantic model in
and one out. A deploy renders the deploy profile onto the chosen GPUs as a deployment
plan, stores the plan in object storage, and writes the inference service, its replica,
and every model weight and model image that replica references in one transaction, then
announces one desired-state change, because an inference node refuses a replica whose
artifacts the revision it receives does not list. The env files the operator attaches
are pinned at their newest versions on the replica; the plan names them by filename,
and the desired state carries their bytes (``control_plane.desired_state``). The node fetches the plan's files once
the desired state names them (``control_plane.deployment_plan_transfers``).
"""

import asyncio
import difflib
import hashlib
import posixpath
import logging
import uuid
from typing import Any
from collections.abc import Awaitable, Callable
from datetime import UTC, datetime

from fastapi import APIRouter, Depends, HTTPException, Request, Response, status
from pydantic import BaseModel, ConfigDict, Field, model_validator
from sqlalchemy import delete, func, select
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import replaced_for_agents, shared_with_agents
from control_plane.atomicity import insert_if_absent
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import holds_permission, permission_refusal, require_permission
from control_plane.permissions import Permission
from control_plane.catalog import (
    DeployProfileError,
    DeployProfileNotFoundError,
    DeployProfileReference,
    LoadedAiDeployProfile,
    deploy_profile_file_language,
    deployed_service_profile_reference,
    load_ai_deploy_profile,
    load_snapshot_profile,
    loaded_profile_from_files,
)
from control_plane.deployed_profile_snapshots import (
    DeployedProfileSnapshotError,
    read_catalog_profile_directory,
    read_deployed_profile_snapshot,
    store_deployed_profile_snapshot,
)
from control_plane.deploy_profile_file_replacements import (
    DeployProfileFileReplacement,
    DeployProfileFileReplacementError,
    apply_deploy_profile_file_replacements,
    changes_only_gpu_memory_bookings,
    edit_gpu_memory_bookings,
)
from control_plane.console_logs.follows import (
    ConsoleLogFollow,
    get_console_log_follow,
    insert_console_log_follow,
    prune_console_log_follows,
    renew_console_log_follow,
    stop_console_log_follow,
)
from control_plane.database import get_session
from control_plane.deploy_profile_checks import (
    CheckReport,
    DeployContext,
    RuleScope,
    Severity,
    check_profile,
    files_of_loaded_profile,
)
from control_plane.deployment_plans import (
    BASE_DEPLOYMENT_PLAN_FORMAT_VERSION,
    DeploymentPlanError,
    PlanEnvFile,
    RenderedDeploymentPlan,
    render_deployment_plan,
    store_deployment_plan,
)
from control_plane.document_object_store import (
    DocumentObjectStore,
    DocumentObjectStoreError,
    document_object_store_of,
)
from control_plane.env_files import (
    NewestEnvFileVersion,
    container_path_problem,
    env_file_name_as_rendered,
    newest_env_file_versions,
    parsed_env_file_ids,
)
from control_plane.gpu_memory_allocation import (
    GpuVramLedgerEntry,
    read_gpu_vram_ledgers,
    engine_usable_vram_bytes_by_gpu_uuid,
    gib_words,
    vram_drafted_by_leaving_replicas,
)
from control_plane.catalog_checksums import CatalogChecksumsError, require_safe_catalog_path
from control_plane.sent_deploy_profile_files import sent_profile_files
from control_plane.tree_digest import tree_digest
from control_plane.hardware_catalog import HardwareCatalog, read_hardware_catalog
from control_plane.host_ram_allocation import (
    HostRamLedger,
    container_memory_limit_above_total_host_ram,
    free_host_ram_after_draft_bytes,
    host_ram_drafted_by_leaving_replicas,
    profile_host_ram_allocated_bytes,
    profile_largest_container_memory_limit_bytes,
    read_host_ram_ledgers,
)
from control_plane.replica_placement import (
    InferenceNodeGpu,
    compute_capability_by_gpu_uuid,
    gpu_ineligibility_reasons,
    inference_node_gpus,
    profile_gpu_count,
    profile_vram_allocated_bytes,
    replica_label,
    replica_warnings,
)
from control_plane.replica_reasons import (
    GPU_ALREADY_IN_LIST,
    GPU_NOT_REPORTED,
    ReplicaWarning,
    placement_warning,
    profile_check_warning,
)
from control_plane.inference_node_liveness import connection_status_of_inference_node
from control_plane.inference_nodes import InferenceNodeAdministrativeState
from control_plane.inference_node_administrative_state import (
    delete_desired_inference_service_replicas,
    delete_inference_services_without_replicas,
    request_desired_inference_service_replica_removal,
)
from control_plane.inference_service_inventory import (
    InferenceServiceReplicaView,
    current_deploy_profile_digests,
    deploy_profile_changed_since_deploy,
    deploy_profile_edited,
    replica_views_by_inference_node_id,
    redeploy_unavailable_reason,
)
from control_plane.replica_deploy_stages import ReplicaDeployStage
from control_plane.wait_for_change import (
    Progress,
    StateNow,
    WaitedState,
    WaitForChangeRequest,
    wait_for_change,
)
from control_plane.model_weights import (
    add_desired_model_images,
    add_desired_model_weights,
    announce_desired_state_change,
    observed_progress_cache_of,
    require_inference_node,
)
from control_plane.ai_deploy_profiles import weights_sources
from control_plane.models import (
    DEPLOY_PROFILE_PATH_MAX_LENGTH,
    ObservedInferenceNodeMaintenanceRow,
    DeploymentPlanFileRow,
    DeploymentPlanRow,
    DesiredInferenceServiceEnvFileAttachmentRow,
    DesiredInferenceServiceReplicaEnvFileAttachmentRow,
    DesiredInferenceServiceReplicaGpuAssignmentRow,
    DesiredInferenceServiceReplicaModelImageRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaPinnedEnvFileRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    InferenceNodeDeploymentPlanFormatVersionRow,
    InferenceNodeRow,
    UserRow,
)
from control_plane.notifications import INFERENCE_NODE_CONSOLE_LOG_FOLLOW_CHANGED
from control_plane.observed_progress import InferenceNodeObservedProgressCache
from control_plane.telemetry import InferenceNodeTelemetryCache, read_latest_telemetry
from control_plane.operator_actions import (
    ACTION_DEPLOY,
    ACTION_RESTART,
    ACTION_UNDEPLOY,
    record_operator_action,
)
from control_plane.post_commit import run_post_commit_steps
from control_plane.request_identity import mark_route_audited, source_address_of
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui
from control_plane.conditional_permission import conditional_permission

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/inference-services", tags=["inference services"])

CONTAINER_EXECUTION_CLASS = "EXECUTION_CLASS_CONTAINER"
GIB = 1 << 30
_STRICT = ConfigDict(extra="forbid", strict=True)


class ReplicaEnvFileMountRequest(BaseModel):
    """One mounted env file of one replica: which env file, and where it appears in the
    replica's containers."""

    model_config = _STRICT

    env_file_id: str = Field(
        description=(
            "The id of an env file whose env_file_usage is 'mounted', from "
            "GET /api/v1/env-files/list."
        )
    )
    container_path: str = Field(
        description=(
            "The absolute path inside every container of the replica where the file "
            "appears, read-only, such as /run/secrets/hf-token.txt. Plain segments, no "
            "'.' or '..', at most 512 characters; refused when the deploy profile's own "
            "volumes mount it, a directory above it, or a path below it."
        )
    )


class DeployInferenceServiceReplicaRequest(BaseModel):
    """One replica of the service being deployed: where it runs, on which GPUs, with
    which env files of its own."""

    model_config = _STRICT

    # A JSON body carries no native UUID type; strict=False on this field alone lets the
    # canonical string form coerce to a UUID without loosening any other field.
    inference_node_id: uuid.UUID = Field(strict=False)
    # GPUs are selected by UUID. The deploy profile advises how many (its
    # ``hardware.gpu.count``) and of which product; a selection that differs deploys
    # with a warning, never a refusal. A GPU runs at most one replica of a service.
    gpu_uuids: list[str]
    # This replica's own env files by id, in the operator's order; the replica reads
    # the service's env files first, then these, and a later file overrides an earlier
    # one for the same variable, as in Compose.
    inference_service_replica_env_file_ids: list[str] = Field(
        default_factory=list,
        description=(
            "Ids of this replica's own env files whose env_file_usage is 'variables', in "
            "order, from GET /api/v1/env-files/list. The replica reads the service's env "
            "files first, then these; a later file overrides an earlier one for the same "
            "variable. Empty for none."
        ),
    )
    inference_service_replica_env_file_mounts: list[ReplicaEnvFileMountRequest] = Field(
        default_factory=list,
        description=(
            "This replica's mounted env files: each an env file whose env_file_usage is "
            "'mounted' and the container path it appears at, read-only, in every "
            "container of the replica. Empty for none. Needs an inference node whose "
            "software runs deployment plan format 5."
        ),
    )


#: The one sentence every request that reads a deploy profile at a named revision says.
_MODEL_CATALOG_REVISION_ID_DESCRIPTION = (
    "The catalog commit to read the deploy profile at, one of GET "
    "/api/v1/model-catalog/deploy-profiles/revisions/list with applied true. Absent: the "
    "catalog's current revision. The catalog itself stays at its revision, and no "
    "other inference service changes. The full 40-character commit id; a short id is "
    "refused."
)


class DeployInferenceServiceRequest(BaseModel):
    model_config = _STRICT

    # Minted by the caller once per deploy and sent with every attempt of it: a repeated
    # request (a retry, a second click) is answered with the service the first one
    # created, and creates nothing.
    deploy_request_id: uuid.UUID = Field(
        strict=False,
        description=(
            "A UUID the caller generates once per deploy and sends unchanged with every "
            "attempt of it. A repeated request with the same id creates nothing and is "
            "answered with the inference service the first request created."
        ),
    )
    # The model catalog the deploy profile is read from: a deploy profile path is unique
    # only within its catalog.
    model_catalog_id: str | None = Field(
        default=None,
        max_length=64,
        description=(
            "The id of the model catalog the deploy profile is read from: each deploy "
            "profile in GET /api/v1/model-catalog/deploy-profiles/list names it. A deploy "
            "profile path is unique only within its catalog. Left out exactly when the whole "
            "profile is sent in files."
        ),
    )
    deploy_profile_path: str = Field(
        max_length=DEPLOY_PROFILE_PATH_MAX_LENGTH,
        description=(
            "The path of the deploy profile the inference service runs (its directory's path "
            "from the repository's root), as listed by "
            "GET /api/v1/model-catalog/deploy-profiles/list for the chosen model catalog. For a "
            "profile sent in files: the path you choose for it, such as "
            "'nvidia-rtx-pro-6000-blackwell/my-model', which the service is listed under."
        ),
    )
    files: dict[str, str] | None = Field(
        default=None,
        description=(
            "A whole deploy profile to run instead of a catalog's: its text files by their "
            "path inside the profile directory (ai-deploy.yaml, compose.yaml, "
            "container-files/...), each complete, the same argument "
            "POST /api/v1/model-catalog/deploy-profiles/check takes. At most 200 "
            "files and 8 MiB together with files_base64. Needs model-catalog:write too, a dry "
            "run included, because it decides what the inference nodes run. No secret belongs in a profile: secrets belong in env files."
        ),
    )
    files_base64: dict[str, str] | None = Field(
        default=None,
        description="The binary files of a profile sent in files, by the same paths, each base64-encoded.",
    )
    model_catalog_revision_id: str | None = Field(
        default=None,
        pattern=r"^[0-9a-f]{40}$",
        description=_MODEL_CATALOG_REVISION_ID_DESCRIPTION,
    )
    # One entry per replica, on any inference nodes, in the operator's order.
    replicas: list[DeployInferenceServiceReplicaRequest] = Field(
        min_length=1,
        description=(
            "At least one replica, in the operator's order: each names the inference node "
            "it runs on (ids from GET /api/v1/inference-nodes/list), the UUIDs of the GPUs "
            "it runs on (from POST /api/v1/inference-services/propose-replica-placement), "
            "and optionally env files of its own. A GPU may be named for only one replica."
        ),
    )
    # The env files attached to the inference service, which every replica reads first.
    inference_service_env_file_ids: list[str] = Field(
        default_factory=list,
        description=(
            "Ids of env files attached to the whole inference service, in order, from "
            "GET /api/v1/env-files/list. Every replica reads these first, then its own; a "
            "later file overrides an earlier one for the same variable. Empty for none."
        ),
    )
    dry_run: bool = Field(
        default=False,
        description=(
            "true to run every check this deploy runs and render each replica's "
            "deployment plan, and answer them without deploying: nothing is stored, booked, sent to "
            "an inference node or downloaded, no inference service is created, and no "
            "audit record is written, a refusal included. Answered 200 with `dry_run_result` (the rendered "
            "plans) and the warnings; a refusal is the same refusal the deploy would "
            "answer. deploy_request_id is never looked up or recorded: the real deploy may "
            "send the same one, and a dry run with an id an earlier deploy already used "
            "still previews (that real deploy would answer the earlier service instead). "
            "The real deploy reads the catalog and the GPUs' bookings again, so its plan "
            "and warnings can differ from the dry run's when either changed in between."
        ),
    )
    deploy_profile_file_replacements: list[DeployProfileFileReplacement] = Field(
        default_factory=list,
        description=(
            "Files of the deploy profile whose content this inference service runs instead "
            "of the catalog's, each a whole file by its path inside the profile directory, "
            "such as ai-deploy.yaml or compose.yaml. Empty to run the profile as the catalog "
            "holds it. The catalog is not written: the edited profile is kept as this "
            "service's own copy for as long as the service exists, replicas added to it "
            "later run it, and other services of the same profile are not affected. A path "
            "the profile does not hold is refused; a replacement never adds a file. The "
            "edited profile is checked like any profile, and dry_run shows the result. "
            "Changing only the GPU memory bookings (hardware.gpu.memory_bytes_per_device, "
            "runtime.engine_memory_booking_bytes_per_device; see "
            "POST /api/v1/inference-services/propose-gpu-memory-edit) needs this route's "
            "permission; any other change also needs model-catalog:write."
        ),
    )

    @model_validator(mode="after")
    def _one_profile(self) -> "DeployInferenceServiceRequest":
        sends_files = self.files is not None or self.files_base64 is not None
        if sends_files == (self.model_catalog_id is not None):
            raise ValueError(
                "name the profile one way: a catalog's (model_catalog_id and "
                "deploy_profile_path), or a whole profile sent in files (and files_base64) "
                "without a model_catalog_id"
            )
        if sends_files and (self.deploy_profile_file_replacements or self.model_catalog_revision_id):
            raise ValueError(
                "deploy_profile_file_replacements and model_catalog_revision_id belong to a "
                "catalog's profile; change the profile in files itself"
            )
        if sends_files:
            try:
                require_safe_catalog_path(self.deploy_profile_path, context="deploy_profile_path")
            except CatalogChecksumsError as error:
                raise ValueError(str(error)) from error
        return self


class DeploymentPlanFileView(BaseModel):
    """One file of a rendered deployment plan, exactly the bytes the node would run."""

    model_config = _STRICT

    relative_path: str
    size_bytes: int
    sha256: str
    content: str | None = Field(
        description=(
            "The file's text; null only for a file that is not UTF-8 text, which size_bytes "
            "and sha256 still identify. Env files are named in the compose file, never "
            "their values: a plan carries no env file content."
        )
    )


class DryRunReplicaPlanView(BaseModel):
    """What one replica of a dry-run deploy would run."""

    model_config = _STRICT

    inference_node_id: str
    gpu_uuids: list[str]
    deployment_plan_digest: str
    deployment_plan_format_version: int
    routing_model_id: str | None
    # The weights the plan mounts, ``<provider>/<model_weights_cache_key>``, and the images it
    # runs, ``<repository>:<tag>``: what the node must hold before the replica starts.
    model_weight_directories: list[str]
    model_image_ids: list[str]
    vram_allocated_on_deploy_bytes: int = Field(
        description=(
            "The VRAM the deploy would book on each of this replica's GPUs. A dry run "
            "books nothing."
        )
    )
    files: list[DeploymentPlanFileView]


class DeployDryRunView(BaseModel):
    """What a deploy would do, from a deploy with ``dry_run``: nothing was written."""

    model_config = _STRICT

    model_catalog_id: str | None
    #: The catalog revision the profile was read at; null for a service whose replicas
    #: are added from its deployed profile snapshot after its catalog went away.
    model_catalog_revision_id: str | None
    deploy_profile_path: str
    #: The tree digest of the profile directory the deploy uses (its snapshot).
    deployed_profile_snapshot_digest: str
    replicas: list[DryRunReplicaPlanView]


class InferenceServiceView(BaseModel):
    model_config = _STRICT

    inference_service_id: str
    # The model catalog this service's deploy profile was read from; a deploy profile
    # id is unique only within its catalog, so the origin is the pair.
    model_catalog_id: str | None
    deploy_profile_path: str
    # The name clients send as `model` to reach this service: the deploy profile's api
    # model name, or None when it declares none, which leaves the service addressable
    # only by its inference service id. Several services may share a name; a name
    # identifies nothing, so use ``inference_service_id``.
    routing_model_id: str | None
    requested_at: datetime
    # The catalog commit the service's profile was read at: a row of GET
    # /api/v1/model-catalog/deploy-profiles/revisions/list, or a commit between two of
    # its rows (its deployed_revisions says which row). None for a service deployed
    # before revisions were recorded.
    model_catalog_revision_id: str | None
    # The content digest of the profile the service runs: its deployed snapshot.
    deployed_profile_snapshot_digest: str
    # Whether the profile in its catalog now differs from the catalog profile the
    # service was deployed from: True after a change to the profile's files in the
    # catalog (redeploy applies it), False when it is the same, None when the catalog no
    # longer lists the profile.
    deploy_profile_changed_since_deploy: bool | None
    # Whether the service runs its profile with files the operator replaced at deploy
    # (deploy_profile_file_replacements).
    deploy_profile_edited: bool
    # Why POST /api/v1/inference-services/redeploy refuses the service, in operator
    # words; None when it does not.
    redeploy_unavailable_reason: str | None
    replicas: list[InferenceServiceReplicaView]


class DeployInferenceServiceResponse(BaseModel):
    """The deployed service (or, for a dry run, what the deploy would run), and what
    about the chosen GPUs deserves a second look."""

    model_config = _STRICT

    inference_service: InferenceServiceView | None = Field(
        description="The deployed service; null for a dry run, which deploys nothing."
    )
    dry_run_result: DeployDryRunView | None = Field(
        description=(
            "What the deploy would run, one rendered deployment plan per replica; null "
            "unless the request was a dry run."
        ),
    )
    # Operator sentences, each naming its replica and its next step: GPUs of another
    # count or product than the deploy profile is qualified on, GPUs without enough free
    # VRAM, an engine not held to its booking. The deploy went ahead regardless; an
    # empty list means nothing to check. Each has a code, a headline of a few words and
    # the complete message (replica_reasons).
    warnings: list[ReplicaWarning]


async def inference_service_views(
    database_session: AsyncSession,
    observed_progress_cache: InferenceNodeObservedProgressCache | None,
    inference_service_id: str | None = None,
    inference_node_ids: list[uuid.UUID] | None = None,
) -> list[InferenceServiceView]:
    """Every inference service with its replicas and their latest observed status.

    ``inference_node_ids`` scopes the replica lookup to those nodes; a caller that already
    knows which node a single requested service lives on passes it so the response does
    not read every node's replicas from the fleet. A caller that passes none is asking
    about the whole fleet, and a removed inference node is not part of it -- exactly as
    the ``inference_service_inventory`` channel already leaves removed nodes out -- so its
    replicas are left out too.
    """
    if inference_node_ids is None:
        inference_node_ids = list(
            (
                await database_session.scalars(
                    select(InferenceNodeRow.inference_node_id).where(
                        InferenceNodeRow.administrative_state
                        != InferenceNodeAdministrativeState.REMOVED
                    )
                )
            ).all()
        )
    service_query = select(DesiredInferenceServiceRow).order_by(
        DesiredInferenceServiceRow.requested_at, DesiredInferenceServiceRow.deploy_profile_path
    )
    if inference_service_id is not None:
        service_query = service_query.where(
            DesiredInferenceServiceRow.inference_service_id == inference_service_id
        )
    services = (await database_session.scalars(service_query)).all()
    if not services:
        return []
    views_by_inference_node_id = await replica_views_by_inference_node_id(
        database_session, observed_progress_cache, inference_node_ids
    )
    current_digests = await current_deploy_profile_digests(database_session, list(services))
    replicas_by_inference_service_id: dict[str, list[InferenceServiceReplicaView]] = {}
    for views in views_by_inference_node_id.values():
        for view in views.values():
            replicas_by_inference_service_id.setdefault(view.inference_service_id, []).append(
                view
            )
    return [
        InferenceServiceView(
            inference_service_id=service.inference_service_id,
            model_catalog_id=service.model_catalog_id,
            deploy_profile_path=service.deploy_profile_path,
            routing_model_id=service.routing_model_id,
            requested_at=service.requested_at,
            model_catalog_revision_id=service.model_catalog_revision_id,
            deployed_profile_snapshot_digest=service.deployed_profile_snapshot_digest,
            deploy_profile_changed_since_deploy=deploy_profile_changed_since_deploy(service, current_digests),
            deploy_profile_edited=deploy_profile_edited(service),
            redeploy_unavailable_reason=redeploy_unavailable_reason(service, current_digests),
            replicas=sorted(
                replicas_by_inference_service_id.get(service.inference_service_id, []),
                key=lambda view: view.requested_at,
            ),
        )
        for service in services
    ]


async def one_inference_service_view(
    database_session: AsyncSession,
    observed_progress_cache: InferenceNodeObservedProgressCache | None,
    inference_service_id: str,
    inference_node_ids: list[uuid.UUID] | None = None,
) -> InferenceServiceView:
    """The single view of one inference service, or the 404 that says it is not deployed.

    Every caller here has just written or looked the service up, so exactly one view is
    expected. An empty result means a racing request undeployed it in between; unpacking
    would raise and answer 500, while the operator's own answer is the 404 they would have
    had a moment earlier.
    """
    views = await inference_service_views(
        database_session, observed_progress_cache, inference_service_id, inference_node_ids
    )
    if not views:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Inference service {inference_service_id} is not deployed",
        )
    return views[0]



def telemetry_cache_of(request: Request) -> InferenceNodeTelemetryCache | None:
    """The Redis telemetry cache registered on this control-plane backend instance: each
    GPU's measured use, which planning subtracts from what is free."""
    return getattr(request.app.state, "inference_node_telemetry_cache", None)


def resolve_selected_gpus(
    inference_node: InferenceNodeRow,
    gpu_uuids: list[str],
    hardware_catalog: HardwareCatalog,
) -> list[InferenceNodeGpu]:
    """The operator's GPU UUIDs against the node's reported inventory.

    A UUID repeated in the selection is refused first, before the inventory is consulted:
    the operator needs to hear about their own duplicate rather than about a GPU the node
    does or does not have. An empty selection needs no inventory at all.
    """
    repeated_gpu_uuids = sorted(
        {gpu_uuid for gpu_uuid in gpu_uuids if gpu_uuids.count(gpu_uuid) > 1}
    )
    if repeated_gpu_uuids:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                "The same GPU is selected more than once: "
                + ", ".join(repeated_gpu_uuids)
                + ". Name each GPU of inference node "
                f"{inference_node.display_name} at most once."
            ),
        )
    if not gpu_uuids:
        return []
    if inference_node.hardware_inventory is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference node {inference_node.display_name} has not reported its "
                "hardware inventory yet, so its GPUs cannot be selected; wait for the node "
                "to connect and report, then deploy again"
            ),
        )
    gpus_by_uuid = {
        gpu.gpu_uuid: gpu for gpu in inference_node_gpus(inference_node, hardware_catalog)
    }
    selected: list[InferenceNodeGpu] = []
    for gpu_uuid in gpu_uuids:
        if gpu_uuid not in gpus_by_uuid:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"Inference node {inference_node.display_name} reports no GPU "
                    f"{gpu_uuid!r}; it reports "
                    + ", ".join(repr(known) for known in sorted(gpus_by_uuid))
                ),
            )
        selected.append(gpus_by_uuid[gpu_uuid])
    return selected


async def _deployment_plan_format_versions_of(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> list[int]:
    """The plan formats a node's software reported it runs, ascending."""
    return sorted(
        (
            await database_session.scalars(
                select(
                    InferenceNodeDeploymentPlanFormatVersionRow.deployment_plan_format_version
                ).where(
                    InferenceNodeDeploymentPlanFormatVersionRow.inference_node_id
                    == inference_node_id
                )
            )
        ).all()
    )


def _refuse_a_plan_format_the_node_does_not_run(
    inference_node_id: uuid.UUID,
    supported_versions: list[int],
    needed_version: int,
    why: str,
) -> None:
    """Refuse a node whose software cannot run a plan of ``needed_version``; ``why``
    says, in operator words, what needs that format."""
    if needed_version in supported_versions:
        return
    reported = (
        "reports none"
        if not supported_versions
        else "reports only " + ", ".join(str(version) for version in supported_versions)
    )
    raise HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail=(
            f"Inference node {inference_node_id} runs software that cannot run {why} "
            f"(deployment plan format {needed_version} is needed; the node {reported}). "
            "Update the node's software under Inference nodes, in the node's menu under "
            "Software update, then deploy again."
        ),
    )


async def _render(
    loaded: LoadedAiDeployProfile,
    gpu_uuids: tuple[str, ...],
    plan_env_files: tuple[PlanEnvFile, ...],
    where: str,
    total_vram_bytes: dict[str, int | None],
) -> RenderedDeploymentPlan:
    """Render the plan off the event loop: rendering hashes every byte of the profile.
    ``total_vram_bytes`` is each GPU's memory as the engine sees it (its capacity minus
    the driver's reserved part), the engine's memory share is written from."""
    try:
        return await asyncio.to_thread(
            render_deployment_plan, loaded, gpu_uuids, plan_env_files, where, total_vram_bytes
        )
    except DeploymentPlanError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)
        ) from error


class _AttachedEnvFile(BaseModel):
    """One env file a replica runs with: the version it pins, and the container path a
    mounted one appears at (None for a ``variables`` env file)."""

    model_config = _STRICT

    pinned: NewestEnvFileVersion
    container_path: str | None = None

    def plan_env_file(self) -> PlanEnvFile:
        return PlanEnvFile(
            env_file_name_as_rendered=env_file_name_as_rendered(self.pinned.env_file_name),
            container_path=self.container_path,
        )


class _AttachedEnvFiles(BaseModel):
    """One replica's env file attachments, resolved to the versions the replica pins."""

    model_config = _STRICT

    inference_service_env_files: list[NewestEnvFileVersion]
    inference_service_replica_env_files: list[_AttachedEnvFile]

    def in_plan_order(self) -> list[_AttachedEnvFile]:
        """The service's attachments, then the replica's: the plan's order."""
        return [
            *(_AttachedEnvFile(pinned=pinned) for pinned in self.inference_service_env_files),
            *self.inference_service_replica_env_files,
        ]

    def plan_env_files(self) -> tuple[PlanEnvFile, ...]:
        return tuple(attached.plan_env_file() for attached in self.in_plan_order())


def _refuse_a_usage_mismatch(
    attached: list[NewestEnvFileVersion], expected_usage: str, replica_label: str
) -> None:
    """Refuse an env file attached in the list of the other usage, naming the right one."""
    for pinned in attached:
        if pinned.env_file_usage == expected_usage:
            continue
        if pinned.env_file_usage == "mounted":
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"Env file {pinned.env_file_name!r} is a mounted env file, so it cannot "
                    f"be read as variables for {replica_label}. Attach it to the replica "
                    "as a mounted file, with the container path it should appear at."
                ),
            )
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"Env file {pinned.env_file_name!r} holds variables, so it cannot be "
                f"mounted for {replica_label}. Attach it as variables instead, or create "
                "a mounted env file under Configuration → Env files."
            ),
        )


async def _attached_env_files(
    database_session: AsyncSession,
    inference_service_env_file_ids: list[uuid.UUID],
    replica: DeployInferenceServiceReplicaRequest,
    replica_label: str,
) -> _AttachedEnvFiles:
    """Resolve one replica's attachments to the newest version of each env file.

    One env file attached twice -- in one list or across them -- is refused: the plan
    names each file once, and the second attachment would override nothing but itself.
    So are two env files with one filename: they would be written to one file. A
    ``variables`` env file is attached in the id lists, a ``mounted`` one in the mounts
    with a container path.
    """
    inference_service_replica_env_file_ids = parsed_env_file_ids(
        "inference_service_replica_env_file_ids", replica.inference_service_replica_env_file_ids
    )
    mount_env_file_ids = parsed_env_file_ids(
        "inference_service_replica_env_file_mounts env_file_id",
        [mount.env_file_id for mount in replica.inference_service_replica_env_file_mounts],
    )
    attached_ids = [
        *inference_service_env_file_ids,
        *inference_service_replica_env_file_ids,
        *mount_env_file_ids,
    ]
    if len(set(attached_ids)) != len(attached_ids):
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"An env file is attached more than once to {replica_label}. Attach each "
                "env file once, to the service or to the replica, in the order it should "
                "apply."
            ),
        )
    for mount in replica.inference_service_replica_env_file_mounts:
        problem = container_path_problem(mount.container_path)
        if problem is not None:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"The container path {mount.container_path!r} for {replica_label} "
                    f"{problem}. Enter an absolute path such as /run/secrets/token.txt."
                ),
            )
    service_env_files = await newest_env_file_versions(
        database_session, inference_service_env_file_ids
    )
    replica_variable_env_files = await newest_env_file_versions(
        database_session, inference_service_replica_env_file_ids
    )
    mounted_env_files = await newest_env_file_versions(database_session, mount_env_file_ids)
    _refuse_a_usage_mismatch(service_env_files, "variables", replica_label)
    _refuse_a_usage_mismatch(replica_variable_env_files, "variables", replica_label)
    _refuse_a_usage_mismatch(mounted_env_files, "mounted", replica_label)
    attached = _AttachedEnvFiles(
        inference_service_env_files=service_env_files,
        inference_service_replica_env_files=[
            *(_AttachedEnvFile(pinned=pinned) for pinned in replica_variable_env_files),
            *(
                _AttachedEnvFile(pinned=pinned, container_path=mount.container_path)
                for pinned, mount in zip(
                    mounted_env_files,
                    replica.inference_service_replica_env_file_mounts,
                    strict=True,
                )
            ),
        ],
    )
    filenames = [
        plan_env_file.env_file_name_as_rendered for plan_env_file in attached.plan_env_files()
    ]
    for filename in filenames:
        if filenames.count(filename) > 1:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"Two env files attached to {replica_label} have the filename "
                    f"{filename!r}, and a replica holds each filename once. Rename one "
                    "under Configuration → Env files, or attach only one of them."
                ),
            )
    return attached


def _add_service_env_file_attachments(
    database_session: AsyncSession,
    inference_service_id: str,
    inference_service_env_files: list[NewestEnvFileVersion],
) -> None:
    """The operator's service-level attachments, as rows."""
    for position, attached in enumerate(inference_service_env_files):
        database_session.add(
            DesiredInferenceServiceEnvFileAttachmentRow(
                inference_service_id=inference_service_id,
                position=position,
                env_file_id=attached.env_file_id,
            )
        )


def _add_replica_env_file_attachments(
    database_session: AsyncSession,
    inference_service_replica_id: str,
    attached_env_files: _AttachedEnvFiles,
) -> None:
    """One replica's own attachments, and the versions it pins, as rows."""
    for position, attached in enumerate(attached_env_files.inference_service_replica_env_files):
        database_session.add(
            DesiredInferenceServiceReplicaEnvFileAttachmentRow(
                inference_service_replica_id=inference_service_replica_id,
                position=position,
                env_file_id=attached.pinned.env_file_id,
                container_path=attached.container_path,
            )
        )
    for position, attached in enumerate(attached_env_files.in_plan_order()):
        database_session.add(
            DesiredInferenceServiceReplicaPinnedEnvFileRow(
                inference_service_replica_id=inference_service_replica_id,
                position=position,
                env_file_id=attached.pinned.env_file_id,
                env_file_version_id=attached.pinned.env_file_version_id,
                env_file_name_as_rendered=env_file_name_as_rendered(attached.pinned.env_file_name),
                container_path=attached.container_path,
            )
        )


def _pinned_env_files_for_audit(pinned: list[_AttachedEnvFile]) -> list[dict[str, object]]:
    """What an audit record or a log line says about pinned env files: never bytes."""
    return [
        {
            "env_file_id": str(attached.pinned.env_file_id),
            "env_file_name": attached.pinned.env_file_name,
            "env_file_version_number": attached.pinned.env_file_version_number,
            "env_file_sha256": attached.pinned.env_file_sha256,
            "container_path": attached.container_path,
        }
        for attached in pinned
    ]


def _deploy_write_refused(
    deploy_request: DeployInferenceServiceRequest,
    inference_service_id: str,
    error: IntegrityError,
) -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail=(
            f"Deploying deploy profile {deploy_request.deploy_profile_path!r} as "
            f"inference service {inference_service_id} could not be written to the "
            f"desired state ({type(error).__name__}: {error}); no inference service "
            "was created. Deploy again; if it fails the same way, send this message "
            "to support."
        ),
    )


async def _record_deployment_plan(
    database_session: AsyncSession, plan: RenderedDeploymentPlan, stored_at: datetime
) -> None:
    """Index a stored plan in PostgreSQL once; every later deploy of it shares the rows."""
    created = await insert_if_absent(
        database_session,
        DeploymentPlanRow,
        {
            "deployment_plan_digest": plan.deployment_plan_digest,
            "deployment_plan_format_version": plan.deployment_plan_format_version,
            "stored_at": stored_at,
        },
    )
    if not created:
        return
    for plan_file in plan.reference().files:
        database_session.add(
            DeploymentPlanFileRow(
                deployment_plan_digest=plan.deployment_plan_digest,
                relative_path=plan_file.relative_path,
                size_bytes=plan_file.size_bytes,
                sha256=plan_file.sha256,
            )
        )


def _add_replica_plan_index(
    database_session: AsyncSession,
    inference_service_id: str,
    inference_service_replica_id: str,
    inference_node_id: uuid.UUID,
    plan: RenderedDeploymentPlan,
    engine_usable_vram_bytes_by_gpu_uuid: dict[str, int | None],
) -> None:
    """The GPUs with their VRAM bookings, the weight directories and the images of the
    plan, as rows the queries join. The engine's limit is its share of each GPU's memory
    as the engine sees it (capacity minus the driver's reserved part): what it takes."""
    for position, gpu_uuid in enumerate(plan.gpu_uuids):
        total_vram_bytes = engine_usable_vram_bytes_by_gpu_uuid.get(gpu_uuid)
        database_session.add(
            DesiredInferenceServiceReplicaGpuAssignmentRow(
                inference_service_replica_id=inference_service_replica_id,
                inference_service_id=inference_service_id,
                inference_node_id=inference_node_id,
                gpu_uuid=gpu_uuid,
                position=position,
                vram_allocated_bytes=plan.vram_allocated_bytes,
                vram_engine_limit_bytes=(
                    int(plan.engine_gpu_memory_fraction * total_vram_bytes)
                    if plan.engine_gpu_memory_fraction is not None
                    and total_vram_bytes is not None
                    else None
                ),
            )
        )
    for position, directory in enumerate(dict.fromkeys(plan.model_weight_directories)):
        database_session.add(
            DesiredInferenceServiceReplicaCachedFileSetMountRow(
                inference_service_replica_id=inference_service_replica_id,
                cached_file_set_path=directory,
                position=position,
            )
        )
    for position, image in enumerate(plan.model_images):
        database_session.add(
            DesiredInferenceServiceReplicaModelImageRow(
                inference_service_replica_id=inference_service_replica_id,
                model_image_id=image.model_image_id,
                position=position,
            )
        )


#: The first sentence of the deploy refusal for a node in the update_required state.
UPDATE_REQUIRED_DEPLOY_REFUSAL_PREFIX = (
    "Inference node {name} needs a software update before it can run new models "
    "(update required): its software is too old for this control plane, which changes "
    "nothing on it until it is updated."
)


def _require_deployable_inference_node(inference_node: InferenceNodeRow) -> None:
    """Refuse an inference node that cannot take a container replica at all."""
    if inference_node.administrative_state == InferenceNodeAdministrativeState.REMOVED:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference node {inference_node.inference_node_id} has been removed; "
                "inference services cannot be deployed on it"
            ),
        )
    if inference_node.update_required:
        # The update_required state (an older major version): the control plane changes
        # nothing on the node but its software update pin, so a replica would never
        # reach it. An operator resolves it by updating the node.
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"{UPDATE_REQUIRED_DEPLOY_REFUSAL_PREFIX.format(name=inference_node.display_name)} "
                "Update it from Servers: open the node's menu and choose Software update, "
                "then deploy again."
            ),
        )
    if inference_node.execution_class != CONTAINER_EXECUTION_CLASS:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"Inference node {inference_node.inference_node_id} runs models as host "
                "processes, not containers; container deployments need a container "
                "inference node"
            ),
        )


def _refuse_a_gpu_named_for_two_replicas(
    replicas: list[DeployInferenceServiceReplicaRequest],
    inference_nodes_by_id: dict[uuid.UUID, InferenceNodeRow],
) -> None:
    """A GPU runs at most one replica of a service: two entries naming one GPU of one
    inference node are refused, naming the GPU and both entries.

    The rule lives here, not in the database: a removed replica keeps its GPU booking
    until its stop is confirmed, and a new replica of the same service may book that GPU
    in the meantime. ``_refuse_a_gpu_a_running_replica_holds`` applies it to the
    service's replicas already written."""
    first_position_by_gpu: dict[tuple[uuid.UUID, str], int] = {}
    for position, replica in enumerate(replicas):
        for gpu_uuid in dict.fromkeys(replica.gpu_uuids):
            key = (replica.inference_node_id, gpu_uuid)
            if key not in first_position_by_gpu:
                first_position_by_gpu[key] = position
                continue
            inference_node = inference_nodes_by_id[replica.inference_node_id]
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"GPU {gpu_uuid} of inference node {inference_node.display_name} is "
                    f"selected for replica {first_position_by_gpu[key] + 1} and for "
                    f"replica {position + 1}. A GPU runs at most one replica of an "
                    "inference service; pick other GPUs for one of them, then deploy again."
                ),
            )


async def _refuse_a_gpu_a_running_replica_holds(
    database_session: AsyncSession,
    inference_service_id: str,
    added_inference_service_replica_ids: list[str],
) -> None:
    """A GPU runs at most one running replica of a service: after the new replicas are
    written, no GPU may carry two replicas of the service that are not being removed.
    The request's own list is checked before (``_refuse_a_gpu_named_for_two_replicas``);
    this catches a replica another request wrote at the same time, and answers with the
    same message."""
    holders = (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaGpuAssignmentRow.inference_node_id,
                DesiredInferenceServiceReplicaGpuAssignmentRow.gpu_uuid,
                DesiredInferenceServiceReplicaGpuAssignmentRow.inference_service_replica_id,
            )
            .join(
                DesiredInferenceServiceReplicaRow,
                DesiredInferenceServiceReplicaRow.inference_service_replica_id
                == DesiredInferenceServiceReplicaGpuAssignmentRow.inference_service_replica_id,
            )
            .where(
                DesiredInferenceServiceReplicaGpuAssignmentRow.inference_service_id
                == inference_service_id,
                DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
            )
            .order_by(DesiredInferenceServiceReplicaGpuAssignmentRow.inference_service_replica_id)
        )
    ).tuples().all()
    holder_by_gpu: dict[tuple[uuid.UUID, str], str] = {}
    added = set(added_inference_service_replica_ids)
    for inference_node_id, gpu_uuid, replica_id in holders:
        key = (inference_node_id, gpu_uuid)
        other = holder_by_gpu.setdefault(key, replica_id)
        if other == replica_id or (replica_id not in added and other not in added):
            continue
        inference_node = await require_inference_node(database_session, inference_node_id)
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"GPU {gpu_uuid} of inference node {inference_node.display_name} already "
                f"runs replica {other} of this inference service. A GPU runs at most one "
                "replica of an inference service; pick other GPUs for the new replica, "
                "then deploy again."
            ),
        )


class ProposeReplicaPlacementDraftReplica(BaseModel):
    """One replica already in the operator's list: where it runs and on which GPUs."""

    model_config = _STRICT

    inference_node_id: uuid.UUID = Field(strict=False)
    gpu_uuids: list[str]


class ProposeReplicaPlacementRequest(BaseModel):
    model_config = _STRICT

    model_catalog_id: str = Field(
        min_length=1,
        max_length=64,
        description=(
            "The id of the model catalog the deploy profile is read from: each deploy "
            "profile in GET /api/v1/model-catalog/deploy-profiles/list names it. A deploy "
            "profile path is unique only within its catalog."
        ),
    )
    deploy_profile_path: str = Field(
        description=(
            "The path of the deploy profile to place replicas for (its directory's path from "
            "the repository's root), as listed by "
            "GET /api/v1/model-catalog/deploy-profiles/list for the chosen model catalog."
        ),
    )
    model_catalog_revision_id: str | None = Field(
        default=None,
        pattern=r"^[0-9a-f]{40}$",
        description=_MODEL_CATALOG_REVISION_ID_DESCRIPTION,
    )
    deploy_profile_file_replacements: list[DeployProfileFileReplacement] = Field(
        default_factory=list,
        description=(
            "The file replacements the deploy will send (see its field of the same name): "
            "the placement plans with the edited profile, its GPU memory booking included. "
            "Empty to plan with the profile as the catalog holds it."
        ),
    )
    # The list the operator has built so far, in its order.
    draft_replicas: list[ProposeReplicaPlacementDraftReplica] = Field(
        default_factory=list,
        description=(
            "The replicas already chosen, in order: each names an inference node id (from "
            "GET /api/v1/inference-nodes/list) and the UUIDs of its GPUs (from the gpus of "
            "that node in an earlier answer of this operation). Each entry is answered "
            "with its warnings, and its GPUs count as taken. Empty for none."
        ),
    )
    # How many replicas to place automatically on top of the list; 0 asks for the
    # figures alone.
    replica_count_to_add: int = Field(
        default=0,
        ge=0,
        description=(
            "How many more replicas the control plane should place automatically on "
            "eligible GPUs, on top of draft_replicas; fewer are proposed when fewer fit. "
            "0 (the default) proposes none and answers only the figures."
        ),
    )
    # The running inference service the list sets the replicas of; omitted for a new
    # service. The list is then that service's whole desired set: its running replicas
    # count only as the list names them, so their VRAM is handed back first.
    inference_service_id: str | None = Field(
        default=None,
        description=(
            "The id of a running inference service of this deploy profile whose replicas "
            "draft_replicas would replace (ids from GET /api/v1/inference-services/list, "
            "or existing_inference_services in an earlier answer). Its running replicas' "
            "VRAM then counts as free. Omit it when planning a new inference service."
        ),
    )
    # The GPUs the operator ticked to add as replicas, per inference node. The answer
    # cuts them into replicas of the profile's GPU count (``selected_replicas``), or
    # says why they cannot be (``selection_unusable_reason``).
    selected_gpus: list[ProposeReplicaPlacementDraftReplica] = Field(
        default_factory=list,
        description=(
            "GPUs picked by hand to add as replicas, grouped per inference node: each "
            "entry names an inference node id and GPU UUIDs from an earlier answer of "
            "this operation. The answer cuts them into replicas of the deploy profile's "
            "GPU count (selected_replicas) or says why it cannot (selection_unusable_reason). "
            "Empty for none."
        ),
    )


class PlacementGpuView(BaseModel):
    """One GPU of one inference node, as the deploy page shows it."""

    model_config = _STRICT

    gpu_uuid: str
    display_name: str | None
    vram: GpuVramLedgerEntry
    # Free VRAM once the list's own replicas are counted; None when the total is unknown.
    free_vram_after_draft_bytes: int | None
    # Every reason automatic placement will not use this GPU; empty when it is eligible.
    # A GPU with reasons can still be chosen by hand, with the matching warning.
    ineligibility_reasons: list[str]
    # The position (from 1) of the list entry already on this GPU; None when none is. A
    # GPU runs at most one replica of a service, so this GPU cannot be chosen again.
    drafted_replica_number: int | None
    # Whether a replica of this profile belongs here: its node can take replicas, it is
    # the product the profile is qualified on and meets its minimums, its free VRAM
    # (the tighter of allocated and measured use) holds the booking, and no replica of
    # this service in the list is on it. The deploy page's "show suitable
    # only" hides the rest.
    suitable: bool


class PlacementInferenceNodeView(BaseModel):
    """One inference node, with every reason it cannot take a replica at all."""

    model_config = _STRICT

    inference_node_id: str
    display_name: str
    connection_status: str
    # Whether the node holds a live connection to the control plane right now
    # (connection_status "connected"); the deploy page lists a node that does not
    # by its name alone, as disconnected, and hides it unless asked.
    connected: bool
    # Every reason no replica can be placed here; empty when replicas can.
    unusable_reasons: list[str]
    gpus: list[PlacementGpuView]
    # The node's host RAM ledger as it stands: its total, the replicas' bookings and
    # measured container memory, and what is free. The host RAM reserve and the memory
    # programs outside the replicas hold are not counted.
    host_ram: HostRamLedger
    # Free host RAM once the list's own replicas are counted at their bookings (and the
    # running replicas the list replaces give theirs back); None when the total is
    # unknown. Negative: the node is overbooked by that much. Advice only: it never
    # stops a deploy, and automatic placement does not read it.
    free_host_ram_after_draft_bytes: int | None
    # Whether the profile's largest container memory limit
    # (``profile_largest_container_memory_limit_bytes``) is larger than this node's RAM, so the
    # kernel, not the limit, stops a replica here when the RAM runs out. False when
    # either is unknown.
    profile_container_memory_limit_above_total_host_ram: bool
    # How many more replicas of this profile fit on this node's eligible GPUs.
    replicas_that_fit: int
    # Why a replica placed here does not start now: the node is entering or in
    # maintenance, and the replica starts when it ends. A note, never a refusal;
    # automatic placement leaves such a node out. None when the node takes work.
    maintenance_note: str | None = None


class ProposedReplicaView(BaseModel):
    """One replica the control plane placed automatically, or one the operator drafted,
    with what about it deserves a second look."""

    model_config = _STRICT

    inference_node_id: str
    gpu_uuids: list[str]
    warnings: list[ReplicaWarning]


class ExistingInferenceServiceReplicaView(BaseModel):
    """One replica a running inference service runs now, with its own env files as they
    were attached: the deploy page shows them on the replica's entry."""

    model_config = _STRICT

    inference_service_replica_id: str
    inference_node_id: str
    inference_node_display_name: str
    gpu_uuids: list[str]
    requested_at: datetime
    inference_service_replica_env_file_ids: list[str]
    inference_service_replica_env_file_mounts: list[ReplicaEnvFileMountRequest]


class ExistingInferenceServiceView(BaseModel):
    """One running inference service of the deploy profile, whose replicas the list can
    set instead of deploying a new service."""

    model_config = _STRICT

    inference_service_id: str
    routing_model_id: str | None
    requested_at: datetime
    # How many replicas it runs now, and on which inference nodes by name.
    replica_count: int
    inference_node_display_names: list[str]
    # Every replica it runs: the deploy page starts the service's list from them.
    replicas: list[ExistingInferenceServiceReplicaView]


class ProposeReplicaPlacementResponse(BaseModel):
    model_config = _STRICT

    deploy_profile_path: str
    # The name the profile's card shows (display.name), and the line under it
    # (display.subtitle) when the author wrote one, so the deploy page opened from a
    # link can title itself.
    deploy_profile_display_name: str | None
    deploy_profile_display_subtitle: str | None
    # Where the browser loads the logo the card shows beside the name (the profile's
    # display.logo file, through GET /api/v1/model-catalog/deploy-profiles/read-logo),
    # or None when the profile has no logo to show.
    deploy_profile_display_logo_url: str | None
    # How many GPUs one replica is qualified on, and what it books on each.
    gpu_count_per_replica: int
    vram_allocated_bytes_per_gpu: int
    # What one replica books of its inference node's RAM (the profile's
    # hardware.memory.host_bytes); None when the profile states none.
    host_ram_allocated_bytes_per_replica: int | None
    # The largest container memory limit the profile's compose file sets
    # (deploy.resources.limits.memory); None when no container sets one.
    profile_largest_container_memory_limit_bytes: int | None
    # Warnings about the profile itself, whatever GPUs it lands on: an engine not held
    # to its booking.
    # The deploy profile checker's errors and warnings as sentences, errors first. They
    # never block a deploy (#186).
    profile_warnings: list[ReplicaWarning]
    # The whole check report (errors, warnings, hints, rules passed, rules not
    # checked), for the deploy page's check results dialog.
    profile_check: CheckReport
    inference_nodes: list[PlacementInferenceNodeView]
    # The operator's list with each entry's warnings, in their order.
    draft_replicas: list[ProposedReplicaView]
    # The replicas added automatically; fewer than asked when fewer fit.
    proposed_replicas: list[ProposedReplicaView]
    # How many more replicas fit on eligible GPUs once the list and the proposed
    # replicas are counted: the most the operator can still add automatically.
    replicas_that_still_fit: int
    automatic_placement_shortfall_reason: str | None = Field(
        description=(
            "Why automatic placement finds no GPUs for one more replica, over all "
            "inference nodes: set when none fits, and when fewer than replica_count_to_add "
            "fit (proposed_replicas holds those that do). null otherwise."
        )
    )
    # Every running inference service of this deploy profile, oldest first: the ones
    # whose replicas the list can set instead of deploying a new service. Empty when
    # none runs.
    existing_inference_services: list[ExistingInferenceServiceView]
    # The ticked GPUs cut into replicas, in the order the nodes and their GPUs are
    # listed, each with its warnings; empty when they cannot be added.
    selected_replicas: list[ProposedReplicaView]
    # Why the ticked GPUs cannot be added as replicas, in operator words; None when
    # ``selected_replicas`` can be added.
    selection_unusable_reason: str | None


#: How many inference nodes the one reason for a shortfall names; the rest are counted.
_SHORTFALL_NODES_NAMED = 5


def _inference_node_unusable_reasons(
    inference_node: InferenceNodeRow,
    connection_status: str,
    supports_plan_format: bool,
) -> list[str]:
    """Every reason no replica can be placed on this inference node, in operator words;
    the deploy refuses a request naming it for the same reasons."""
    reasons: list[str] = []
    if connection_status != "connected":
        reasons.append(
            f"{inference_node.display_name} is not connected to the control plane"
        )
    if inference_node.update_required:
        reasons.append(
            f"{inference_node.display_name} needs a software update before it can take "
            "replicas (update required); update it under Servers, in the node's menu "
            "under Software update"
        )
    if inference_node.execution_class != CONTAINER_EXECUTION_CLASS:
        reasons.append(
            f"{inference_node.display_name} runs models as host processes, not containers"
        )
    if not supports_plan_format:
        reasons.append(
            f"{inference_node.display_name} runs software too old for this control plane's "
            "deployments; update it under Servers"
        )
    if inference_node.hardware_inventory is None:
        reasons.append(f"{inference_node.display_name} has not reported its GPUs yet")
    return reasons


def _replicas_that_fit(eligible_gpu_count: int, gpu_count_per_replica: int) -> int:
    """How many replicas fit on this many eligible GPUs: a GPU runs at most one replica
    of a service, so each replica takes its own GPUs."""
    if gpu_count_per_replica <= 0:
        return 0
    return eligible_gpu_count // gpu_count_per_replica


@router.post("/propose-replica-placement", **admin_ui(shared_with_agents()))
async def propose_replica_placement(
    placement_request: ProposeReplicaPlacementRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ProposeReplicaPlacementResponse:
    """Every figure the deploy page shows for one deploy profile, and the replicas it
    would add automatically.

    Reads only: nothing is booked until the deploy. For every inference node: why it
    cannot take a replica, and for every GPU its total, allocated, used and free VRAM,
    with every reason automatic placement will not use it. For the operator's list: each
    entry's warnings, judged exactly as the deploy judges them. With
    ``replica_count_to_add``: that many replicas on eligible GPUs, spread across as many
    inference nodes as possible, GPUs with nothing allocated first -- or fewer, when
    fewer fit. A GPU runs at most one replica of a service, counting the list.
    """
    model_catalog_id = placement_request.model_catalog_id
    where = (
        f"Deploy profile {placement_request.deploy_profile_path!r} of model catalog "
        f"{model_catalog_id!r}"
    )
    try:
        loaded = await load_ai_deploy_profile(
            database_session,
            document_object_store_of(request),
            model_catalog_id,
            placement_request.deploy_profile_path,
            placement_request.model_catalog_revision_id,
        )
    except DeployProfileNotFoundError as error:
        raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail=str(error)) from error
    except DeployProfileError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)
        ) from error
    if placement_request.deploy_profile_file_replacements:
        loaded = await _edited_profile(
            loaded, placement_request.deploy_profile_file_replacements, where
        )
    gpu_count_per_replica = profile_gpu_count(loaded)
    booking = profile_vram_allocated_bytes(loaded)
    container_memory_limit = profile_largest_container_memory_limit_bytes(loaded.compose_profile)
    inference_node_rows = list(
        (
            await database_session.scalars(
                select(InferenceNodeRow)
                .where(
                    InferenceNodeRow.administrative_state
                    != InferenceNodeAdministrativeState.REMOVED
                )
                .order_by(InferenceNodeRow.display_name, InferenceNodeRow.inference_node_id)
            )
        ).all()
    )
    inference_nodes_by_id = {node.inference_node_id: node for node in inference_node_rows}
    for drafted in placement_request.draft_replicas:
        if drafted.inference_node_id not in inference_nodes_by_id:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail=(
                    f"Inference node {drafted.inference_node_id} in your list of replicas is "
                    "not registered with the control plane, or has been removed; remove "
                    "that replica from the list."
                ),
            )
    hardware_catalog = await read_hardware_catalog(database_session)
    latest_telemetry = await read_latest_telemetry(telemetry_cache_of(request))
    ledgers = await read_gpu_vram_ledgers(
        database_session,
        inference_node_rows,
        observed_progress_cache_of(request),
        latest_telemetry,
        hardware_catalog,
    )
    host_ram_ledgers = await read_host_ram_ledgers(
        database_session, inference_node_rows, latest_telemetry
    )
    host_ram_booking = profile_host_ram_allocated_bytes(loaded) or 0
    database_current_time = await database_session.scalar(select(func.now()))
    if database_current_time is None:
        raise RuntimeError(
            "the database did not answer its own clock (SELECT now()); the replica "
            "placement cannot judge which inference nodes are connected"
        )
    plan_format_nodes = set(
        (
            await database_session.scalars(
                select(InferenceNodeDeploymentPlanFormatVersionRow.inference_node_id).where(
                    InferenceNodeDeploymentPlanFormatVersionRow.deployment_plan_format_version
                    == BASE_DEPLOYMENT_PLAN_FORMAT_VERSION
                )
            )
        ).all()
    )

    existing_services = await _existing_inference_services(
        database_session, model_catalog_id, placement_request.deploy_profile_path
    )
    drafted_vram_by_node: dict[uuid.UUID, dict[str, int]] = {}
    # What the list books of each node's RAM, beside its GPUs': a replica of the list
    # counts at its booking, and a running replica the list replaces gives back what it
    # holds.
    drafted_host_ram_by_node: dict[uuid.UUID, int] = {}
    if placement_request.inference_service_id is not None:
        if placement_request.inference_service_id not in {
            service.inference_service_id for service in existing_services
        }:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail=(
                    f"Inference service {placement_request.inference_service_id} is not a "
                    f"running service of {where}; it may have been undeployed. Choose "
                    "another service or a new one."
                ),
            )
        # The list is the service's whole desired set: its running replicas hand back
        # what they hold, and the list's entries (a kept one among them) book again.
        leaving_inference_service_replica_ids = {
            booking.inference_service_replica_id
            for host_ram_ledger in host_ram_ledgers.values()
            for booking in host_ram_ledger.replica_bookings
            if booking.inference_service_id == placement_request.inference_service_id
        } | {
            booking.inference_service_replica_id
            for ledger in ledgers.values()
            for entry in ledger.values()
            for booking in entry.replica_bookings
            if booking.inference_service_id == placement_request.inference_service_id
        }
        drafted_vram_by_node = vram_drafted_by_leaving_replicas(
            ledgers, leaving_inference_service_replica_ids
        )
        drafted_host_ram_by_node = host_ram_drafted_by_leaving_replicas(
            host_ram_ledgers, leaving_inference_service_replica_ids
        )
    drafted_position_by_gpu: dict[tuple[uuid.UUID, str], int] = {}
    draft_views: list[ProposedReplicaView] = []
    compute_capabilities_by_node: dict[uuid.UUID, dict[str, str | None]] = {}
    for node in inference_node_rows:
        compute_capabilities_by_node[node.inference_node_id] = await compute_capability_by_gpu_uuid(
            database_session, node.inference_node_id
        )
    gpus_by_node = {
        node.inference_node_id: inference_node_gpus(node, hardware_catalog)
        for node in inference_node_rows
    }
    for position, drafted in enumerate(placement_request.draft_replicas):
        node = inference_nodes_by_id[drafted.inference_node_id]
        gpus_by_uuid = {gpu.gpu_uuid: gpu for gpu in gpus_by_node[node.inference_node_id]}
        drafted_vram = drafted_vram_by_node.setdefault(node.inference_node_id, {})
        entry_warnings: list[ReplicaWarning] = []
        known_gpus = [gpus_by_uuid[uuid_] for uuid_ in drafted.gpu_uuids if uuid_ in gpus_by_uuid]
        for gpu_uuid in drafted.gpu_uuids:
            if gpu_uuid not in gpus_by_uuid:
                entry_warnings.append(
                    placement_warning(
                        GPU_NOT_REPORTED,
                        f"GPU {gpu_uuid} on {node.display_name}: GPU missing.\n"
                        "Cause: the inference node no longer reports this GPU\n"
                        "Fix:   1. Select another GPU for this replica.",
                    )
                )
            earlier = drafted_position_by_gpu.get((node.inference_node_id, gpu_uuid))
            if earlier is not None:
                entry_warnings.append(
                    placement_warning(
                        GPU_ALREADY_IN_LIST,
                        f"GPU {gpu_uuid} on {node.display_name}: used twice.\n"
                        f"Cause: replica {earlier} of this list already uses it; a GPU runs "
                        "at most one replica of an inference service\n"
                        "Fix:   1. Select another GPU for this replica.",
                    )
                )
        entry_warnings.extend(
            replica_warnings(
                label=replica_label(position, node),
                inference_node=node,
                gpus=known_gpus,
                loaded=loaded,
                compute_capabilities=compute_capabilities_by_node[node.inference_node_id],
                ledger=ledgers.get(node.inference_node_id, {}),
                drafted_vram_bytes_by_gpu_uuid=drafted_vram,
                where=where,
                host_ram_ledger=host_ram_ledgers.get(node.inference_node_id),
                drafted_host_ram_bytes=drafted_host_ram_by_node.get(node.inference_node_id, 0),
            )
        )
        entry_warnings.extend(
            await _replica_check_warnings(
                loaded,
                hardware_catalog,
                list(drafted.gpu_uuids),
                ledgers.get(node.inference_node_id, {}),
            )
        )
        for gpu_uuid in drafted.gpu_uuids:
            drafted_vram[gpu_uuid] = drafted_vram.get(gpu_uuid, 0) + booking
            drafted_position_by_gpu.setdefault((node.inference_node_id, gpu_uuid), position + 1)
        drafted_host_ram_by_node[node.inference_node_id] = (
            drafted_host_ram_by_node.get(node.inference_node_id, 0) + host_ram_booking
        )
        draft_views.append(
            ProposedReplicaView(
                inference_node_id=str(node.inference_node_id),
                gpu_uuids=list(drafted.gpu_uuids),
                warnings=entry_warnings,
            )
        )

    def eligible_gpu_uuids(node: InferenceNodeRow, unusable: list[str]) -> list[str]:
        """The node's eligible GPUs, those with nothing allocated first."""
        if unusable:
            return []
        ledger = ledgers.get(node.inference_node_id, {})
        drafted_vram = drafted_vram_by_node.get(node.inference_node_id, {})
        eligible = [
            gpu
            for gpu in gpus_by_node[node.inference_node_id]
            if not gpu_ineligibility_reasons(
                gpu,
                loaded,
                node,
                compute_capabilities_by_node[node.inference_node_id],
                ledger.get(gpu.gpu_uuid),
                drafted_vram.get(gpu.gpu_uuid, 0),
                (node.inference_node_id, gpu.gpu_uuid) in drafted_position_by_gpu,
            )
        ]
        return [
            gpu.gpu_uuid
            for gpu in sorted(
                eligible,
                key=lambda gpu: (
                    ledger[gpu.gpu_uuid].vram_allocated_bytes > 0
                    if gpu.gpu_uuid in ledger
                    else False,
                ),
            )
        ]

    unusable_by_node: dict[uuid.UUID, list[str]] = {}
    nodes_in_maintenance = set(
        (
            await database_session.scalars(
                select(ObservedInferenceNodeMaintenanceRow.inference_node_id).where(
                    ObservedInferenceNodeMaintenanceRow.inference_node_id.in_(
                        [node.inference_node_id for node in inference_node_rows]
                    ),
                    ObservedInferenceNodeMaintenanceRow.phase.in_(
                        ("entering-maintenance", "in-maintenance")
                    ),
                )
            )
        ).all()
    )
    connection_status_by_node: dict[uuid.UUID, str] = {}
    for node in inference_node_rows:
        connection_status, _last_contact_at, _session = await connection_status_of_inference_node(
            database_session, node.inference_node_id, database_current_time
        )
        connection_status_by_node[node.inference_node_id] = connection_status
        unusable_by_node[node.inference_node_id] = _inference_node_unusable_reasons(
            node, connection_status, node.inference_node_id in plan_format_nodes
        )

    # The ticked GPUs' replicas count after the list's, each at its booking, without
    # booking anything in the answer's figures.
    selection_host_ram_by_node = dict(drafted_host_ram_by_node)

    async def judge_selected_replica(
        position: int,
        node: InferenceNodeRow,
        gpus: list[InferenceNodeGpu],
        drafted_vram: dict[str, int],
    ) -> list[ReplicaWarning]:
        ledger = ledgers.get(node.inference_node_id, {})
        drafted_host_ram = selection_host_ram_by_node.get(node.inference_node_id, 0)
        selection_host_ram_by_node[node.inference_node_id] = drafted_host_ram + host_ram_booking
        return [
            *replica_warnings(
                label=replica_label(position, node),
                inference_node=node,
                gpus=gpus,
                loaded=loaded,
                compute_capabilities=compute_capabilities_by_node[node.inference_node_id],
                ledger=ledger,
                drafted_vram_bytes_by_gpu_uuid=drafted_vram,
                where=where,
                host_ram_ledger=host_ram_ledgers.get(node.inference_node_id),
                drafted_host_ram_bytes=drafted_host_ram,
            ),
            *await _replica_check_warnings(
                loaded, hardware_catalog, [gpu.gpu_uuid for gpu in gpus], ledger
            ),
        ]

    selected_replicas, selection_unusable_reason = await _cut_selection_into_replicas(
        placement_request.selected_gpus,
        inference_node_rows=inference_node_rows,
        gpus_by_node=gpus_by_node,
        unusable_by_node=unusable_by_node,
        drafted_position_by_gpu=drafted_position_by_gpu,
        gpu_count_per_replica=gpu_count_per_replica,
        first_position=len(placement_request.draft_replicas),
        judge=judge_selected_replica,
        drafted_vram_by_node=drafted_vram_by_node,
        booking=booking,
    )

    proposed: list[ProposedReplicaView] = []
    if gpu_count_per_replica > 0:
        # Spread: each round places one replica on the node with the fewest replicas of
        # this service so far (drafted and proposed), among the nodes that still fit
        # one; ties go to the node with more eligible GPUs left, then by name.
        placed_by_node: dict[uuid.UUID, int] = {}
        for drafted in placement_request.draft_replicas:
            placed_by_node[drafted.inference_node_id] = (
                placed_by_node.get(drafted.inference_node_id, 0) + 1
            )
        # Bounded by the GPUs, not by the request: every round drafts the replica's GPUs,
        # a drafted GPU is no longer eligible, and the loop ends when no node fits one.
        while len(proposed) < placement_request.replica_count_to_add:  # NOSONAR pythonsecurity:S6680 - ends when the eligible GPUs run out
            # A node in maintenance takes a replica the operator places by hand, which
            # starts when maintenance ends; automatic placement chooses a node that
            # serves now.
            candidates = [
                (node, eligible_gpu_uuids(node, unusable_by_node[node.inference_node_id]))
                for node in inference_node_rows
                if node.inference_node_id not in nodes_in_maintenance
            ]
            candidates = [
                (node, eligible)
                for node, eligible in candidates
                if len(eligible) >= gpu_count_per_replica
            ]
            if not candidates:
                break
            node, eligible = min(
                candidates,
                key=lambda candidate: (
                    placed_by_node.get(candidate[0].inference_node_id, 0),
                    -len(candidate[1]),
                    candidate[0].display_name,
                ),
            )
            chosen = eligible[:gpu_count_per_replica]
            position = len(placement_request.draft_replicas) + len(proposed)
            drafted_vram = drafted_vram_by_node.setdefault(node.inference_node_id, {})
            gpus_by_uuid = {gpu.gpu_uuid: gpu for gpu in gpus_by_node[node.inference_node_id]}
            entry_warnings = [
                *replica_warnings(
                    label=replica_label(position, node),
                    inference_node=node,
                    gpus=[gpus_by_uuid[gpu_uuid] for gpu_uuid in chosen],
                    loaded=loaded,
                    compute_capabilities=compute_capabilities_by_node[node.inference_node_id],
                    ledger=ledgers.get(node.inference_node_id, {}),
                    drafted_vram_bytes_by_gpu_uuid=drafted_vram,
                    where=where,
                    host_ram_ledger=host_ram_ledgers.get(node.inference_node_id),
                    drafted_host_ram_bytes=drafted_host_ram_by_node.get(node.inference_node_id, 0),
                ),
                *await _replica_check_warnings(
                    loaded, hardware_catalog, chosen, ledgers.get(node.inference_node_id, {})
                ),
            ]
            for gpu_uuid in chosen:
                drafted_vram[gpu_uuid] = drafted_vram.get(gpu_uuid, 0) + booking
                drafted_position_by_gpu[(node.inference_node_id, gpu_uuid)] = position + 1
            drafted_host_ram_by_node[node.inference_node_id] = (
                drafted_host_ram_by_node.get(node.inference_node_id, 0) + host_ram_booking
            )
            placed_by_node[node.inference_node_id] = placed_by_node.get(node.inference_node_id, 0) + 1
            proposed.append(
                ProposedReplicaView(
                    inference_node_id=str(node.inference_node_id),
                    gpu_uuids=chosen,
                    warnings=entry_warnings,
                )
            )

    node_views: list[PlacementInferenceNodeView] = []
    replicas_that_still_fit = 0
    for node in inference_node_rows:
        unusable = unusable_by_node[node.inference_node_id]
        ledger = ledgers.get(node.inference_node_id, {})
        drafted_vram = drafted_vram_by_node.get(node.inference_node_id, {})
        gpu_views: list[PlacementGpuView] = []
        for gpu in gpus_by_node[node.inference_node_id]:
            entry = ledger.get(gpu.gpu_uuid)
            if entry is None:
                continue
            drafted_here = drafted_vram.get(gpu.gpu_uuid, 0)
            drafted_number = drafted_position_by_gpu.get((node.inference_node_id, gpu.gpu_uuid))
            reasons = (
                []
                if unusable
                else gpu_ineligibility_reasons(
                    gpu,
                    loaded,
                    node,
                    compute_capabilities_by_node[node.inference_node_id],
                    entry,
                    drafted_here,
                    drafted_number is not None,
                )
            )
            gpu_views.append(
                PlacementGpuView(
                    gpu_uuid=gpu.gpu_uuid,
                    display_name=gpu.display_name,
                    vram=entry,
                    free_vram_after_draft_bytes=(
                        entry.free_vram_bytes - drafted_here
                        if entry.free_vram_bytes is not None
                        else None
                    ),
                    ineligibility_reasons=reasons,
                    drafted_replica_number=drafted_number,
                    suitable=not unusable and not reasons,
                )
            )
        host_ram_ledger = host_ram_ledgers[node.inference_node_id]
        fit = _replicas_that_fit(len(eligible_gpu_uuids(node, unusable)), gpu_count_per_replica)
        # The automatic count: a node in maintenance takes only replicas placed by
        # hand, so it adds nothing here; its own fit stays on its row.
        if node.inference_node_id not in nodes_in_maintenance:
            replicas_that_still_fit += fit
        node_views.append(
            PlacementInferenceNodeView(
                inference_node_id=str(node.inference_node_id),
                display_name=node.display_name,
                connection_status=connection_status_by_node[node.inference_node_id],
                connected=connection_status_by_node[node.inference_node_id] == "connected",
                unusable_reasons=unusable,
                gpus=gpu_views,
                host_ram=host_ram_ledger,
                free_host_ram_after_draft_bytes=free_host_ram_after_draft_bytes(
                    host_ram_ledger, drafted_host_ram_by_node.get(node.inference_node_id, 0)
                ),
                profile_container_memory_limit_above_total_host_ram=(
                    container_memory_limit_above_total_host_ram(
                        container_memory_limit, host_ram_ledger.memory_total_bytes
                    )
                ),
                replicas_that_fit=fit,
                maintenance_note=(
                    f"{node.display_name} is in maintenance: a model placed here starts when "
                    "its maintenance ends. Automatic placement leaves it out."
                    if node.inference_node_id in nodes_in_maintenance
                    else None
                ),
            )
        )
    profile_report = await _profile_check(loaded, hardware_catalog)
    return ProposeReplicaPlacementResponse(
        deploy_profile_path=placement_request.deploy_profile_path,
        deploy_profile_display_name=loaded.reference.deploy_profile_display_name,
        deploy_profile_display_subtitle=(
            loaded.reference.deploy_profile_display_subtitle
        ),
        deploy_profile_display_logo_url=loaded.reference.deploy_profile_display_logo_url,
        gpu_count_per_replica=gpu_count_per_replica,
        vram_allocated_bytes_per_gpu=booking,
        host_ram_allocated_bytes_per_replica=profile_host_ram_allocated_bytes(loaded),
        profile_largest_container_memory_limit_bytes=container_memory_limit,
        profile_warnings=_profile_warnings(profile_report),
        profile_check=profile_report,
        inference_nodes=node_views,
        draft_replicas=draft_views,
        proposed_replicas=proposed,
        replicas_that_still_fit=replicas_that_still_fit,
        automatic_placement_shortfall_reason=(
            _automatic_placement_shortfall_reason(
                node_views,
                gpu_count_per_replica=gpu_count_per_replica,
                vram_allocated_bytes_per_gpu=booking,
            )
            if replicas_that_still_fit == 0
            and (not proposed or len(proposed) < placement_request.replica_count_to_add)
            else None
        ),
        existing_inference_services=existing_services,
        selected_replicas=selected_replicas,
        selection_unusable_reason=selection_unusable_reason,
    )


def _automatic_placement_shortfall_reason(
    node_views: list[PlacementInferenceNodeView],
    *,
    gpu_count_per_replica: int,
    vram_allocated_bytes_per_gpu: int,
) -> str:
    """Why automatic placement finds no room for one more replica, in operator words:
    what a replica needs, then each inference node's own reason."""
    if gpu_count_per_replica <= 0:
        return (
            "This model runs on no GPU, and automatic placement places models on GPUs only. "
            "Name the inference node in the deploy."
        )
    if not node_views:
        return "No inference node is registered. Add one under Servers."
    reasons: list[str] = []
    for node in node_views[:_SHORTFALL_NODES_NAMED]:
        if node.unusable_reasons:
            reasons.append("; ".join(node.unusable_reasons))
            continue
        if not node.gpus:
            reasons.append(f"{node.display_name} has no GPU")
            continue
        if node.maintenance_note is not None:
            reasons.append(f"{node.display_name} is in maintenance")
            continue
        if len(node.gpus) < gpu_count_per_replica:
            reasons.append(
                f"{node.display_name} has {len(node.gpus)} GPU(s), fewer than one replica needs"
            )
            continue
        usable = sum(1 for gpu in node.gpus if gpu.suitable)
        why = list(
            dict.fromkeys(reason for gpu in node.gpus for reason in gpu.ineligibility_reasons)
        )
        reasons.append(
            f"{node.display_name}: {usable} of {len(node.gpus)} GPUs are usable"
            + (f" ({'; '.join(why)})" if why else "")
        )
    more = len(node_views) - _SHORTFALL_NODES_NAMED
    if more > 0:
        reasons.append(f"{more} more inference nodes have no room either")
    return (
        f"No more replica fits: one needs {gpu_count_per_replica} GPU(s) of one inference "
        f"node, each with {gib_words(vram_allocated_bytes_per_gpu)} free. {'. '.join(reasons)}."
    )


async def _cut_selection_into_replicas(
    selected_gpus: list[ProposeReplicaPlacementDraftReplica],
    *,
    inference_node_rows: list[InferenceNodeRow],
    gpus_by_node: dict[uuid.UUID, list[InferenceNodeGpu]],
    unusable_by_node: dict[uuid.UUID, list[str]],
    drafted_position_by_gpu: dict[tuple[uuid.UUID, str], int],
    gpu_count_per_replica: int,
    first_position: int,
    judge: Callable[
        [int, InferenceNodeRow, list[InferenceNodeGpu], dict[str, int]], Awaitable[list[ReplicaWarning]]
    ],
    drafted_vram_by_node: dict[uuid.UUID, dict[str, int]],
    booking: int,
) -> tuple[list[ProposedReplicaView], str | None]:
    """The ticked GPUs as replicas of ``gpu_count_per_replica`` GPUs each, node by node
    in the order the page lists them, or the one reason they cannot be.

    Each node's ticked GPUs must be a multiple of the profile's count: a replica runs on
    one node. A GPU the list or the service already runs on cannot be ticked at all.
    The warnings count the list's bookings and the earlier selected replicas', without
    booking anything in the answer's figures.
    """
    ticked_by_node: dict[uuid.UUID, set[str]] = {}
    for group in selected_gpus:
        ticked_by_node.setdefault(group.inference_node_id, set()).update(group.gpu_uuids)
    ticked_by_node = {node_id: gpus for node_id, gpus in ticked_by_node.items() if gpus}
    if not ticked_by_node:
        return [], (
            f"Tick GPUs in the list of inference nodes, {gpu_count_per_replica} per replica"
            if gpu_count_per_replica > 0
            else "This model runs on no GPU, so it cannot be placed by ticking GPUs"
        )
    if gpu_count_per_replica <= 0:
        return [], "This model runs on no GPU, so it cannot be placed by ticking GPUs"
    nodes_by_id = {node.inference_node_id: node for node in inference_node_rows}
    for inference_node_id in ticked_by_node:
        if inference_node_id not in nodes_by_id:
            return [], (
                f"Inference node {inference_node_id} is not registered with the control "
                "plane, or has been removed; untick its GPUs."
            )
    replicas: list[ProposedReplicaView] = []
    selection_vram_by_node = {
        node_id: dict(vram) for node_id, vram in drafted_vram_by_node.items()
    }
    for node in inference_node_rows:
        ticked = ticked_by_node.get(node.inference_node_id)
        if ticked is None:
            continue
        unusable = unusable_by_node[node.inference_node_id]
        if unusable:
            return [], f"{node.display_name} cannot take replicas: {'; '.join(unusable)}."
        listed = [gpu for gpu in gpus_by_node[node.inference_node_id] if gpu.gpu_uuid in ticked]
        missing = sorted(ticked - {gpu.gpu_uuid for gpu in listed})
        if missing:
            return [], (
                f"{node.display_name} no longer reports GPU {missing[0]}; untick it."
            )
        for gpu in listed:
            key = (node.inference_node_id, gpu.gpu_uuid)
            if key in drafted_position_by_gpu:
                return [], (
                    f"GPU {gpu.gpu_uuid} of {node.display_name} is already used by replica "
                    f"{drafted_position_by_gpu[key]} of the Replicas list; a GPU runs at most "
                    "one replica of an inference service, so untick it."
                )
        if len(listed) % gpu_count_per_replica != 0:
            return [], (
                f"{len(listed)} GPU{'' if len(listed) == 1 else 's'} ticked on "
                f"{node.display_name}; tick a multiple of {gpu_count_per_replica}, "
                f"{gpu_count_per_replica} per replica on one inference node."
            )
        vram = selection_vram_by_node.setdefault(node.inference_node_id, {})
        for start in range(0, len(listed), gpu_count_per_replica):
            chunk = listed[start : start + gpu_count_per_replica]
            position = first_position + len(replicas)
            warnings = await judge(position, node, chunk, vram)
            for gpu in chunk:
                vram[gpu.gpu_uuid] = vram.get(gpu.gpu_uuid, 0) + booking
            replicas.append(
                ProposedReplicaView(
                    inference_node_id=str(node.inference_node_id),
                    gpu_uuids=[gpu.gpu_uuid for gpu in chunk],
                    warnings=warnings,
                )
            )
    return replicas, None


async def _service_ids_being_undeployed(
    database_session: AsyncSession, inference_service_ids: list[str]
) -> set[str]:
    """The services whose every replica row is being removed: undeployed, waiting only
    for their inference nodes to confirm the stops."""
    if not inference_service_ids:
        return set()
    rows = (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaRow.inference_service_id,
                DesiredInferenceServiceReplicaRow.removal_requested_at,
            ).where(DesiredInferenceServiceReplicaRow.inference_service_id.in_(inference_service_ids))
        )
    ).tuples().all()
    removed_by_service: dict[str, bool] = {}
    for inference_service_id, removal_requested_at in rows:
        removed_by_service[inference_service_id] = removed_by_service.get(
            inference_service_id, True
        ) and removal_requested_at is not None
    return {service_id for service_id, removed in removed_by_service.items() if removed}


async def _existing_inference_services(
    database_session: AsyncSession, model_catalog_id: str, deploy_profile_path: str
) -> list[ExistingInferenceServiceView]:
    """Every running inference service of one deploy profile of one catalog, oldest
    first, with its replica count and the inference nodes it runs on. Replicas on a
    removed inference node are not counted: they run nowhere the operator can see.
    Replicas being removed are not counted either, and a service all of whose replicas
    are being removed is not listed: it is being undeployed, not changed."""
    services = (
        await database_session.scalars(
            select(DesiredInferenceServiceRow)
            .where(
                DesiredInferenceServiceRow.model_catalog_id == model_catalog_id,
                DesiredInferenceServiceRow.deploy_profile_path == deploy_profile_path,
            )
            .order_by(
                DesiredInferenceServiceRow.requested_at,
                DesiredInferenceServiceRow.inference_service_id,
            )
        )
    ).all()
    if not services:
        return []
    replica_rows = (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaRow.inference_service_id,
                InferenceNodeRow.display_name,
                DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                DesiredInferenceServiceReplicaRow.inference_node_id,
                DesiredInferenceServiceReplicaRow.requested_at,
            )
            .join(
                InferenceNodeRow,
                InferenceNodeRow.inference_node_id
                == DesiredInferenceServiceReplicaRow.inference_node_id,
            )
            .where(
                DesiredInferenceServiceReplicaRow.inference_service_id.in_(
                    [service.inference_service_id for service in services]
                ),
                InferenceNodeRow.administrative_state
                != InferenceNodeAdministrativeState.REMOVED,
                DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
            )
        )
    ).tuples().all()
    replica_ids = [replica_id for _, _, replica_id, _, _ in replica_rows]
    undeploying = await _service_ids_being_undeployed(
        database_session, [service.inference_service_id for service in services]
    )
    services = [service for service in services if service.inference_service_id not in undeploying]
    gpus_by_replica: dict[str, list[str]] = {}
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
    ).tuples().all():
        gpus_by_replica.setdefault(replica_id, []).append(gpu_uuid)
    attachments_by_replica: dict[str, list[DesiredInferenceServiceReplicaEnvFileAttachmentRow]] = {}
    for attachment in (
        await database_session.scalars(
            select(DesiredInferenceServiceReplicaEnvFileAttachmentRow)
            .where(
                DesiredInferenceServiceReplicaEnvFileAttachmentRow.inference_service_replica_id.in_(
                    replica_ids
                )
            )
            .order_by(DesiredInferenceServiceReplicaEnvFileAttachmentRow.position)
        )
    ).all():
        attachments_by_replica.setdefault(attachment.inference_service_replica_id, []).append(
            attachment
        )
    node_names_by_service: dict[str, list[str]] = {}
    replicas_by_service: dict[str, list[ExistingInferenceServiceReplicaView]] = {}
    for inference_service_id, display_name, replica_id, inference_node_id, requested_at in sorted(
        replica_rows, key=lambda row: (row[4], row[2])  # (requested_at, replica id)
    ):
        node_names_by_service.setdefault(inference_service_id, []).append(display_name)
        replicas_by_service.setdefault(inference_service_id, []).append(
            ExistingInferenceServiceReplicaView(
                inference_service_replica_id=replica_id,
                inference_node_id=str(inference_node_id),
                inference_node_display_name=display_name,
                gpu_uuids=gpus_by_replica.get(replica_id, []),
                requested_at=requested_at,
                inference_service_replica_env_file_ids=[
                    str(attachment.env_file_id)
                    for attachment in attachments_by_replica.get(replica_id, [])
                    if attachment.container_path is None
                ],
                inference_service_replica_env_file_mounts=[
                    ReplicaEnvFileMountRequest(
                        env_file_id=str(attachment.env_file_id),
                        container_path=attachment.container_path,
                    )
                    for attachment in attachments_by_replica.get(replica_id, [])
                    if attachment.container_path is not None
                ],
            )
        )
    return [
        ExistingInferenceServiceView(
            inference_service_id=service.inference_service_id,
            routing_model_id=service.routing_model_id,
            requested_at=service.requested_at,
            replica_count=len(node_names_by_service.get(service.inference_service_id, [])),
            inference_node_display_names=sorted(
                set(node_names_by_service.get(service.inference_service_id, []))
            ),
            replicas=replicas_by_service.get(service.inference_service_id, []),
        )
        for service in services
    ]


async def _profile_check(
    loaded: LoadedAiDeployProfile, hardware_catalog: HardwareCatalog
) -> CheckReport:
    """What the deploy profile checker finds about the profile, wherever its replicas
    land: its profile rules, once. Information for the deploy page and the deploy's
    answer; nothing in it blocks a deploy (#186)."""
    return await check_profile(
        files_of_loaded_profile(loaded),
        whole_profile=False,
        deploy_profile_path=loaded.reference.deploy_profile_path,
        hardware_catalog=hardware_catalog,
        scopes=frozenset({RuleScope.PROFILE}),
    )


async def _replica_check_warnings(
    loaded: LoadedAiDeployProfile,
    hardware_catalog: HardwareCatalog,
    gpu_uuids: list[str],
    ledger: dict[str, GpuVramLedgerEntry],
) -> list[ReplicaWarning]:
    """What the deploy profile checker's replica rules find about the profile on the
    GPUs one replica runs on (their count, the memory the engine takes on each), as
    operator sentences."""
    report = await check_profile(
        files_of_loaded_profile(loaded),
        whole_profile=False,
        deploy_profile_path=loaded.reference.deploy_profile_path,
        context=DeployContext(
            gpu_uuids=tuple(sorted(gpu_uuids)),
            placeholder=False,
            gpu_total_memory_bytes_by_uuid={
                gpu_uuid: (ledger[gpu_uuid].total_vram_bytes if gpu_uuid in ledger else None)
                for gpu_uuid in gpu_uuids
            },
            hardware_catalog=hardware_catalog,
        ),
        scopes=frozenset({RuleScope.REPLICA}),
    )
    return _profile_warnings(report)


def _profile_warnings(report: CheckReport) -> list[ReplicaWarning]:
    """The report's errors and warnings, errors first: what the deploy page shows above
    the replicas and the deploy answers beside its result. The rule id is the code."""
    return [
        profile_check_warning(
            problem.rule_id,
            ("" if problem.severity is Severity.WARNING else "Error: ")
            + _sentence(problem.message)
            + (f"\nFix:   {_sentence(problem.next_step)}" if problem.next_step else ""),
        )
        for problem in [*report.errors, *report.warnings]
    ]


def _sentence(text: str) -> str:
    """A checker's lower-case fragment as a line an operator scans: capitalized, ending
    in a full stop."""
    text = text.strip()
    if not text:
        return text
    text = text[0].upper() + text[1:]
    return text if text.endswith((".", "!", "?")) else f"{text}."


class ProposeGpuMemoryEditRequest(BaseModel):
    model_config = _STRICT

    model_catalog_id: str = Field(
        min_length=1,
        max_length=64,
        description=(
            "The id of the model catalog the deploy profile is read from, as in "
            "POST /api/v1/inference-services/deploy."
        ),
    )
    deploy_profile_path: str = Field(
        description="The path of the deploy profile, as in POST /api/v1/inference-services/deploy."
    )
    model_catalog_revision_id: str | None = Field(
        default=None,
        pattern=r"^[0-9a-f]{40}$",
        description=_MODEL_CATALOG_REVISION_ID_DESCRIPTION,
    )
    memory_bytes_per_device: int = Field(
        gt=0,
        description=(
            "The GPU memory one replica books on each of its GPUs, in bytes: the new "
            "hardware.gpu.memory_bytes_per_device. Not a fraction."
        ),
    )
    deploy_profile_file_replacements: list[DeployProfileFileReplacement] = Field(
        default_factory=list,
        description=(
            "Replacements already made (an earlier answer of this operation, or files "
            "edited by hand): the edit is made on top of them. Empty to start from the "
            "profile as the catalog holds it."
        ),
    )


class ProposeGpuMemoryEditResponse(BaseModel):
    """The replacements that set the chosen amount, to send as they are with the deploy."""

    model_config = _STRICT

    deploy_profile_file_replacements: list[DeployProfileFileReplacement]
    # The hardware booking and the engine booking the edited marker states, in bytes;
    # the engine booking is None when the profile states none (the engine is then held
    # to the hardware booking).
    memory_bytes_per_device: int
    engine_memory_booking_bytes_per_device: int | None
    # The catalog profile's own hardware booking, for comparison.
    deploy_profile_memory_bytes_per_device: int
    # The memory of the GPU product the profile is qualified on, from the hardware
    # catalog: the most one GPU of that product can book. None when the profile names no
    # GPU product, or the hardware catalog does not list it.
    gpu_product_memory_bytes: int | None
    # Operator sentences: what the deploy profile checker finds about the edited profile,
    # and an amount below the profile's own or above the GPU product's memory; never a
    # refusal.
    warnings: list[str]


@router.post("/propose-gpu-memory-edit", **admin_ui(shared_with_agents()))
async def propose_gpu_memory_edit(
    edit_request: ProposeGpuMemoryEditRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ProposeGpuMemoryEditResponse:
    """The file replacements that make a deploy profile book another amount of GPU memory.

    Stores nothing and changes no service and no catalog: it answers the replacements to
    send as deploy_profile_file_replacements with POST /api/v1/inference-services/deploy
    (and with propose-replica-placement, so placement plans with the amount). Only the
    marker's two GPU memory bookings change: hardware.gpu.memory_bytes_per_device becomes
    the chosen amount, and runtime.engine_memory_booking_bytes_per_device, when the
    profile states one, moves by the same difference, so the margin for the engine's own
    buffers stays. The deploy writes the engine's memory flag from the bookings, so the
    compose file needs no edit. Comments and layout of the marker stay as they are.
    """
    model_catalog_id = edit_request.model_catalog_id
    where = (
        f"Deploy profile {edit_request.deploy_profile_path!r} of model catalog "
        f"{model_catalog_id!r}"
    )
    try:
        template = await load_ai_deploy_profile(
            database_session,
            document_object_store_of(request),
            model_catalog_id,
            edit_request.deploy_profile_path,
            edit_request.model_catalog_revision_id,
        )
    except DeployProfileNotFoundError as error:
        raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail=str(error)) from error
    except DeployProfileError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)
        ) from error
    start = (
        await _edited_profile(template, edit_request.deploy_profile_file_replacements, where)
        if edit_request.deploy_profile_file_replacements
        else template
    )
    try:
        edit = edit_gpu_memory_bookings(
            start.profile_files[start.marker_file_name],
            edit_request.memory_bytes_per_device,
            where=where,
        )
    except DeployProfileFileReplacementError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)
        ) from error
    marker_replacement = DeployProfileFileReplacement(
        relative_path=start.marker_file_name, content=edit.marker_bytes.decode("utf-8")
    )
    # A replacement equal to the catalog's file is no edit: it is left out, so the answer
    # at the amount the profile states is no replacement at all.
    replacements = [
        replacement
        for replacement in [
            *(
                replacement
                for replacement in edit_request.deploy_profile_file_replacements
                if replacement.relative_path != start.marker_file_name
            ),
            marker_replacement,
        ]
        if template.profile_files.get(replacement.relative_path) != replacement.content.encode("utf-8")
    ]
    edited = await _edited_profile(template, replacements, where) if replacements else template
    template_booking = profile_vram_allocated_bytes(template)
    warnings: list[str] = []
    if edit.memory_bytes_per_device < template_booking:
        warnings.append(
            f"{edit.memory_bytes_per_device / GIB:.1f} GiB per GPU is less than the "
            f"{template_booking / GIB:.1f} GiB the deploy profile states. The model may "
            "not load, or may serve fewer requests at once or less context than its "
            "profile was tested with. Next step: deploy, then check the replica's stage "
            "and its console output."
        )
    hardware_catalog = await read_hardware_catalog(database_session)
    gpu = template.document.hardware.gpu
    product = hardware_catalog.product(gpu.product) if gpu is not None else None
    gpu_product_memory_bytes = product.memory_bytes if product is not None else None
    if gpu_product_memory_bytes is not None and edit.memory_bytes_per_device > gpu_product_memory_bytes:
        warnings.append(
            f"{edit.memory_bytes_per_device / GIB:.1f} GiB per GPU is more than the "
            f"{gpu_product_memory_bytes / GIB:.1f} GiB one {product.display_name if product else 'GPU'} "
            "holds. No GPU of that product can take the replica. Next step: choose at most "
            f"{gpu_product_memory_bytes / GIB:.1f} GiB."
        )
    warnings.extend(
        warning.message
        for warning in _profile_warnings(await _profile_check(edited, hardware_catalog))
    )
    return ProposeGpuMemoryEditResponse(
        deploy_profile_file_replacements=replacements,
        memory_bytes_per_device=edit.memory_bytes_per_device,
        engine_memory_booking_bytes_per_device=edit.engine_memory_booking_bytes_per_device,
        deploy_profile_memory_bytes_per_device=template_booking,
        gpu_product_memory_bytes=gpu_product_memory_bytes,
        warnings=warnings,
    )


class BeginDeployResponse(BaseModel):
    """A fresh deploy request id, for one deploy the caller is about to prepare."""

    model_config = _STRICT

    # Sent with every attempt of that one deploy: a repeated request (a retry, a second
    # click) is answered with the service the first one created, and creates nothing.
    deploy_request_id: uuid.UUID


@router.post("/begin-deploy", **admin_ui(shared_with_agents()))
async def begin_deploy(
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE)),
) -> BeginDeployResponse:
    """Mint the deploy request id for one deploy an operator is about to prepare.

    The control plane mints the idempotency key rather than the caller's runtime, so a
    browser needs no random-UUID source of its own: the one it would use exists only in
    a secure context (https, or localhost), and an operator reaching this control plane
    by a LAN address over plain http has none. Minting writes nothing; an id never sent
    with a deploy is simply never used.
    """
    return BeginDeployResponse(deploy_request_id=uuid.uuid4())


class _PreparedReplicas(BaseModel):
    """The replicas of one deploy or set-replicas request, judged, rendered and stored,
    ready to be written: everything decided before the transaction writes a row."""

    model_config = ConfigDict(extra="forbid", strict=True, arbitrary_types_allowed=True)

    model_catalog_id: str | None
    loaded: LoadedAiDeployProfile
    inference_nodes_by_id: dict[uuid.UUID, InferenceNodeRow]
    rendered: list[
        tuple[DeployInferenceServiceReplicaRequest, RenderedDeploymentPlan, _AttachedEnvFiles]
    ]
    warnings: list[ReplicaWarning]


class ReplicaPreparationServices:
    """What judging and rendering replicas reads beyond the database: the document
    object store the profile and its plans live in, and the caches of observed progress
    and GPU telemetry planning subtracts from what is free. A request carries them on
    its application; the upgrade's redeploy (``control_plane.model_weight_upgrade``)
    hands over the same objects the lifespan built. Live service objects, not data:
    a plain holder, not a Pydantic model."""

    def __init__(
        self,
        *,
        document_object_store: DocumentObjectStore,
        observed_progress_cache: InferenceNodeObservedProgressCache | None,
        telemetry_cache: InferenceNodeTelemetryCache | None,
    ) -> None:
        self.document_object_store = document_object_store
        self.observed_progress_cache = observed_progress_cache
        self.telemetry_cache = telemetry_cache

    @classmethod
    def of(cls, request: Request) -> "ReplicaPreparationServices":
        return cls(
            document_object_store=document_object_store_of(request),
            observed_progress_cache=observed_progress_cache_of(request),
            telemetry_cache=telemetry_cache_of(request),
        )


async def _edited_profile(
    loaded: LoadedAiDeployProfile,
    replacements: list[DeployProfileFileReplacement],
    where: str,
) -> LoadedAiDeployProfile:
    """The catalog profile with the operator's file replacements applied, loaded the one
    way every profile is; refused with 422 and the reason when a replacement does not
    apply or the edited profile cannot be read."""
    try:
        edited_files = apply_deploy_profile_file_replacements(
            loaded.profile_files, replacements, where=where
        )
    except DeployProfileFileReplacementError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)
        ) from error
    try:
        return await asyncio.to_thread(
            loaded_profile_from_files,
            edited_files,
            where=f"{where}, as edited for this deploy",
            reference=loaded.reference,
            model_catalog_revision_id=loaded.model_catalog_revision_id,
            profile_directory=loaded.profile_directory,
        )
    except DeployProfileError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)
        ) from error


def _require_profile_edit_permission(
    template: LoadedAiDeployProfile, edited: LoadedAiDeployProfile, authenticated_user: User
) -> None:
    """A change beyond the GPU memory bookings authors what runs, which is what editing
    a catalog allows: it needs model-catalog:write as well as the deploy's permission."""
    if holds_permission(authenticated_user, Permission.MODEL_CATALOG_WRITE):
        return
    if not changes_only_gpu_memory_bookings(
        template.profile_files, edited.profile_files, template.marker_file_name
    ):
        raise permission_refusal(authenticated_user, Permission.MODEL_CATALOG_WRITE)


def _require_permission_to_author(authenticated_user: User) -> None:
    """A whole profile sent with the deploy authors what runs, as an edit beyond the GPU
    memory bookings does."""
    if not holds_permission(authenticated_user, Permission.MODEL_CATALOG_WRITE):
        raise permission_refusal(authenticated_user, Permission.MODEL_CATALOG_WRITE)


async def _loaded_sent_profile(
    sent_files: dict[str, bytes], deploy_profile_path: str
) -> LoadedAiDeployProfile:
    """The profile a deploy sent, loaded the one way every profile is; it is in no
    catalog, so its reference names none and its digest is the sent files'."""
    return await asyncio.to_thread(
        loaded_profile_from_files,
        sent_files,
        where=f"The deploy profile {deploy_profile_path!r} sent with this deploy",
        reference=DeployProfileReference(
            model_catalog_id=None,
            deploy_profile_path=deploy_profile_path,
            model_catalog_revision_id=None,
            deploy_profile_digest=await asyncio.to_thread(tree_digest, sent_files),
            deploy_profile_display_name=None,
            deploy_profile_display_subtitle=None,
            deploy_profile_display_logo_url=None,
        ),
        model_catalog_revision_id=None,
        profile_directory="",
    )


async def _prepare_replicas(
    database_session: AsyncSession,
    services: ReplicaPreparationServices,
    *,
    model_catalog_id: str | None,
    deploy_profile_path: str,
    model_catalog_revision_id: str | None = None,
    sent_files: dict[str, bytes] | None = None,
    replicas: list[DeployInferenceServiceReplicaRequest],
    inference_service_env_file_ids: list[uuid.UUID],
    leaving_inference_service_replica_ids: frozenset[str] = frozenset(),
    deployed_inference_service: DesiredInferenceServiceRow | None = None,
    deploy_profile_file_replacements: list[DeployProfileFileReplacement] | None = None,
    authenticated_user: User | None = None,
    store_plans: bool = True,
) -> _PreparedReplicas:
    """Judge, render and store the plans of the listed replicas of one deploy profile.

    Shared by a deploy (a new service) and set-replicas (an existing one), so both judge
    a replica by the same rules and render it the same way. Locks every named inference
    node, refuses a GPU named twice, and collects every warning. The replicas leaving in
    the same change (``leaving_inference_service_replica_ids``) give their VRAM back.
    A deploy reads the profile at the catalog's current revision, or as the named
    applied commit of the catalog holds it (``model_catalog_revision_id``), and stores
    it as a deployed profile snapshot; set-replicas names the running service
    (``deployed_inference_service``) and reads the profile from its own snapshot, so a replica
    added to a running service runs exactly what the others run, whatever the catalog
    did since, removed included. A deploy that sent the whole profile (``sent_files``)
    reads it from nowhere else, and names no catalog.
    A dry run (``store_plans=False``) judges and renders the same way and stores nothing.
    """
    # The profile is read before any row is locked: at a named revision it comes from
    # the catalog git server, and a slow read must not hold the inference nodes' rows
    # against every other deploy.
    document_object_store = services.document_object_store
    try:
        if sent_files is not None:
            loaded = await _loaded_sent_profile(sent_files, deploy_profile_path)
        elif deployed_inference_service is not None:
            loaded = await load_snapshot_profile(
                document_object_store,
                deployed_inference_service.deployed_profile_snapshot_digest,
                deployed_service_profile_reference(deployed_inference_service),
            )
        else:
            if model_catalog_id is None:
                raise ValueError(
                    "A profile in no catalog is read from the request's files or from the "
                    "service that runs it"
                )
            loaded = await load_ai_deploy_profile(
                database_session,
                document_object_store,
                model_catalog_id,
                deploy_profile_path,
                model_catalog_revision_id,
            )
    except DeployProfileNotFoundError as error:
        raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail=str(error)) from error
    except DeployProfileError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)
        ) from error
    # Every named inference node, locked in one fixed order for the rest of this
    # transaction: the VRAM ledger reads every booking already on their GPUs, two
    # concurrent deploys onto one GPU would otherwise neither see the other, and a fixed
    # order means two multi-node deploys never wait on each other in a cycle.
    inference_nodes_by_id: dict[uuid.UUID, InferenceNodeRow] = {}
    for inference_node_id in sorted({replica.inference_node_id for replica in replicas}, key=str):
        inference_nodes_by_id[inference_node_id] = await require_inference_node(
            database_session, inference_node_id, for_update=True
        )
    _refuse_a_gpu_named_for_two_replicas(replicas, inference_nodes_by_id)
    for inference_node in inference_nodes_by_id.values():
        _require_deployable_inference_node(inference_node)
    observed_progress_cache = services.observed_progress_cache

    where = (
        f"Deploy profile {deploy_profile_path!r} of model catalog {model_catalog_id!r}"
        if model_catalog_id is not None
        else f"Deploy profile {deploy_profile_path!r}, which is in no catalog,"
    )
    plan_format_versions_by_node: dict[uuid.UUID, list[int]] = {}
    for inference_node_id in inference_nodes_by_id:
        _refuse_a_plan_format_the_node_does_not_run(
            inference_node_id,
            plan_format_versions_by_node.setdefault(
                inference_node_id,
                await _deployment_plan_format_versions_of(database_session, inference_node_id),
            ),
            BASE_DEPLOYMENT_PLAN_FORMAT_VERSION,
            "this control plane's deployments",
        )
    hardware_catalog = await read_hardware_catalog(database_session)
    selected_gpus_by_position = [
        resolve_selected_gpus(
            inference_nodes_by_id[replica.inference_node_id],
            replica.gpu_uuids,
            hardware_catalog,
        )
        for replica in replicas
    ]
    catalog_profile_files: dict[str, bytes] | None = None
    if deploy_profile_file_replacements:
        if authenticated_user is None:
            raise ValueError("A deploy with file replacements needs the account that sent it")
        edited = await _edited_profile(loaded, deploy_profile_file_replacements, where)
        _require_profile_edit_permission(loaded, edited, authenticated_user)
        catalog_profile_files = loaded.profile_files
        loaded = edited
    latest_telemetry = await read_latest_telemetry(services.telemetry_cache)
    ledgers = await read_gpu_vram_ledgers(
        database_session,
        list(inference_nodes_by_id.values()),
        observed_progress_cache,
        latest_telemetry,
        hardware_catalog,
    )
    host_ram_ledgers = await read_host_ram_ledgers(
        database_session, list(inference_nodes_by_id.values()), latest_telemetry
    )
    host_ram_booking = profile_host_ram_allocated_bytes(loaded) or 0

    # What the checker finds about the profile is said once, first, and never stops
    # the deploy (#186): the operator decided, and a finding that was right shows on
    # the replica the inference node could not start.
    warnings: list[ReplicaWarning] = _profile_warnings(
        await _profile_check(loaded, hardware_catalog)
    )
    rendered: list[
        tuple[DeployInferenceServiceReplicaRequest, RenderedDeploymentPlan, _AttachedEnvFiles]
    ] = []
    # A replica undeployed in the same request gives back what it holds on each GPU and
    # of its node's RAM; the request's own replicas count at their bookings, one after
    # the other.
    drafted_vram_bytes_by_node_and_gpu = vram_drafted_by_leaving_replicas(
        ledgers, leaving_inference_service_replica_ids
    )
    drafted_host_ram_bytes_by_node = host_ram_drafted_by_leaving_replicas(
        host_ram_ledgers, leaving_inference_service_replica_ids
    )
    compute_capabilities_by_node = {
        inference_node_id: await compute_capability_by_gpu_uuid(
            database_session, inference_node_id
        )
        for inference_node_id in inference_nodes_by_id
    }
    for position, replica in enumerate(replicas):
        inference_node = inference_nodes_by_id[replica.inference_node_id]
        label = replica_label(position, inference_node)
        selected_gpus = selected_gpus_by_position[position]
        drafted = drafted_vram_bytes_by_node_and_gpu.setdefault(replica.inference_node_id, {})
        replica_warnings_now = [
            *replica_warnings(
                label=label,
                inference_node=inference_node,
                gpus=selected_gpus,
                loaded=loaded,
                compute_capabilities=compute_capabilities_by_node[replica.inference_node_id],
                ledger=ledgers.get(replica.inference_node_id, {}),
                drafted_vram_bytes_by_gpu_uuid=drafted,
                where=where,
                host_ram_ledger=host_ram_ledgers.get(replica.inference_node_id),
                drafted_host_ram_bytes=drafted_host_ram_bytes_by_node.get(
                    replica.inference_node_id, 0
                ),
            ),
            *await _replica_check_warnings(
                loaded,
                hardware_catalog,
                [selected_gpu.gpu_uuid for selected_gpu in selected_gpus],
                ledgers.get(replica.inference_node_id, {}),
            ),
        ]
        attached_env_files = await _attached_env_files(
            database_session, inference_service_env_file_ids, replica, label
        )
        plan = await _render(
            loaded,
            tuple(selected_gpu.gpu_uuid for selected_gpu in selected_gpus),
            attached_env_files.plan_env_files(),
            where,
            engine_usable_vram_bytes_by_gpu_uuid(inference_node),
        )
        _refuse_a_plan_format_the_node_does_not_run(
            replica.inference_node_id,
            plan_format_versions_by_node[replica.inference_node_id],
            plan.deployment_plan_format_version,
            f"the env files attached to {label} (a mounted env file, or a filename that "
            "is not <name>.env)",
        )
        for gpu_uuid in plan.gpu_uuids:
            drafted[gpu_uuid] = drafted.get(gpu_uuid, 0) + plan.vram_allocated_bytes
        drafted_host_ram_bytes_by_node[replica.inference_node_id] = (
            drafted_host_ram_bytes_by_node.get(replica.inference_node_id, 0) + host_ram_booking
        )
        # One replica's warnings name it; a request of one replica keeps the words it
        # always had, since there is no list to point into.
        warnings.extend(
            replica_warnings_now
            if len(replicas) == 1
            else [
                warning.model_copy(
                    update={
                        "headline": f"{label.capitalize()}: {warning.headline}",
                        "message": f"{label.capitalize()}: {warning.message}",
                    }
                )
                for warning in replica_warnings_now
            ]
        )
        rendered.append((replica, plan, attached_env_files))

    if not store_plans:
        return _PreparedReplicas(
            model_catalog_id=model_catalog_id,
            loaded=loaded,
            inference_nodes_by_id=inference_nodes_by_id,
            rendered=rendered,
            warnings=warnings,
        )
    for plan in {plan.deployment_plan_digest: plan for _, plan, _ in rendered}.values():
        try:
            await store_deployment_plan(document_object_store, plan)
        except DocumentObjectStoreError as error:
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail=(
                    f"{where} could not be deployed because its deployment plan could not "
                    f"be saved to the control plane's object storage: {error}. Check that "
                    "the object storage is reachable, then deploy again."
                ),
            ) from error
    # The profile's directory as deployed, so the service never needs its catalog again;
    # a profile read from its snapshot is stored already.
    if deployed_inference_service is None:
        try:
            await store_deployed_profile_snapshot(document_object_store, loaded.profile_files)
            # What the operator edited stays readable when the catalog is gone: the
            # catalog's version is kept beside the edited one, under its own digest.
            if catalog_profile_files is not None:
                await store_deployed_profile_snapshot(document_object_store, catalog_profile_files)
        except DocumentObjectStoreError as error:
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail=(
                    f"{where} could not be deployed because the copy of its deploy profile "
                    f"could not be saved to the control plane's object storage: {error}. "
                    "Check that the object storage is reachable, then deploy again."
                ),
            ) from error
    return _PreparedReplicas(
        model_catalog_id=model_catalog_id,
        loaded=loaded,
        inference_nodes_by_id=inference_nodes_by_id,
        rendered=rendered,
        warnings=warnings,
    )


async def _write_replicas(
    database_session: AsyncSession,
    prepared: _PreparedReplicas,
    *,
    inference_service_id: str,
    requested_at: datetime,
    requested_by_user_id: uuid.UUID | None,
) -> tuple[list[str], dict[uuid.UUID, tuple[list[str], list[str], list[str], list[str]]]]:
    """Write the prepared replicas into the service, with their plan index, their env
    file attachments, and every model weight and image their nodes must hold. Returns
    the new replica ids and, per node, the artifacts added and already requested."""
    replica_ids: list[str] = []
    for replica, plan, attached_env_files in prepared.rendered:
        inference_service_replica_id = str(uuid.uuid4())
        replica_ids.append(inference_service_replica_id)
        database_session.add(
            DesiredInferenceServiceReplicaRow(
                inference_service_replica_id=inference_service_replica_id,
                inference_service_id=inference_service_id,
                inference_node_id=replica.inference_node_id,
                deployment_plan_digest=plan.deployment_plan_digest,
                restarted_at=None,
                requested_at=requested_at,
                # The host RAM booking, from the same profile the plan was rendered
                # from, written under the node-row lock the deploy holds, so a
                # concurrent deploy onto the node sees it.
                host_ram_allocated_bytes=profile_host_ram_allocated_bytes(prepared.loaded),
            )
        )
        await database_session.flush()
        _add_replica_plan_index(
            database_session,
            inference_service_id,
            inference_service_replica_id,
            replica.inference_node_id,
            plan,
            engine_usable_vram_bytes_by_gpu_uuid(prepared.inference_nodes_by_id[replica.inference_node_id]),
        )
        _add_replica_env_file_attachments(
            database_session, inference_service_replica_id, attached_env_files
        )
    artifacts_by_node: dict[uuid.UUID, tuple[list[str], list[str], list[str], list[str]]] = {}
    for inference_node_id in prepared.inference_nodes_by_id:
        plans = [
            plan
            for replica, plan, _ in prepared.rendered
            if replica.inference_node_id == inference_node_id
        ]
        added_weight_keys, existing_weight_keys = await add_desired_model_weights(
            database_session,
            inference_node_id,
            prepared.loaded.reference,
            list({source.model_dump_json(): source for plan in plans for source in plan.model_weight_sources}.values()),
            requested_at,
            requested_by_user_id,
        )
        added_image_ids, existing_image_ids = await add_desired_model_images(
            database_session,
            inference_node_id,
            prepared.loaded.reference,
            list({image.model_image_id: image for plan in plans for image in plan.model_images}.values()),
            requested_at,
            requested_by_user_id,
        )
        artifacts_by_node[inference_node_id] = (
            added_weight_keys, existing_weight_keys, added_image_ids, existing_image_ids
        )
    return replica_ids, artifacts_by_node


def _replica_parameters_for_audit(
    replica_ids: list[str], prepared: _PreparedReplicas
) -> list[dict[str, object]]:
    return [
        {
            "inference_service_replica_id": replica_id,
            "inference_node_id": str(replica.inference_node_id),
            "gpu_uuids": list(plan.gpu_uuids),
            "vram_allocated_bytes": plan.vram_allocated_bytes,
            "host_ram_allocated_bytes": profile_host_ram_allocated_bytes(prepared.loaded),
            "deployment_plan_digest": plan.deployment_plan_digest,
            "pinned_env_files": _pinned_env_files_for_audit(attached_env_files.in_plan_order()),
        }
        for replica_id, (replica, plan, attached_env_files) in zip(
            replica_ids, prepared.rendered, strict=True
        )
    ]


def _artifacts_for_log(
    artifacts_by_node: dict[uuid.UUID, tuple[list[str], list[str], list[str], list[str]]],
) -> dict[str, dict[str, list[str]]]:
    return {
        str(inference_node_id): {
            "model_weights_added": added[0],
            "model_weights_already_requested": added[1],
            "model_images_added": added[2],
            "model_images_already_requested": added[3],
        }
        for inference_node_id, added in artifacts_by_node.items()
    }


async def _announce_replicas_placed(
    request: Request,
    inference_node_ids: list[uuid.UUID],
    routing_model_id: str | None,
) -> None:
    """Every post-commit step runs, whichever of them fails: each node's desired-state
    change and the deploy's operator-action record are independent side effects of the
    committed replicas. The desired-state push is also what sends each node its plans'
    files, once its next snapshot says it lacks them."""
    await run_post_commit_steps([
        *[
            (
                f"announce the new desired state for {inference_node_id}",
                lambda node_id=inference_node_id: announce_desired_state_change(request, node_id),
            )
            for inference_node_id in inference_node_ids
        ],
        # The deploy moment: the Status page opens a planned maintenance window at
        # it and judges the model's first checks as deploying. The model test
        # request rule needs no window for a deploy: a service with no replica
        # ready is recorded as deploying and left out.
        (
            "record the deploy operator action",
            lambda: record_operator_action(request, ACTION_DEPLOY, routing_model_id),
        ),
    ])


@router.post(
    "/deploy",
    status_code=status.HTTP_202_ACCEPTED,
    responses={
        status.HTTP_200_OK: {
            "model": DeployInferenceServiceResponse,
            "description": "A dry run: the rendered plans and warnings; nothing was written.",
        }
    },
    **admin_ui(
        audited("inference-service.deploy"),
        conditional_permission(
            Permission.MODEL_CATALOG_WRITE,
            "a whole profile sent in files, and changed profile files "
            "(deploy_profile_file_replacements that change more than the GPU memory bookings)",
        ),
    ),
)
async def deploy_inference_service(
    deploy_request: DeployInferenceServiceRequest,
    request: Request,
    response: Response,
    authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployInferenceServiceResponse:
    """Deploy one inference service of one deploy profile, with every replica listed.

    The profile is one of a catalog (``model_catalog_id`` and ``deploy_profile_path``), or a
    whole profile sent in ``files`` and ``files_base64``: one still being written, or one
    from another control plane. A sent profile is stored in no catalog; the service runs
    its own copy, kept as long as the service exists, and answers ``model_catalog_id``
    null. set-replicas works on it; redeploy, which runs the catalog's current content,
    does not until POST /api/v1/model-catalog/catalogs/files/save-running-deploy-profile
    saved the profile into a catalog.

    A deploy profile is a template, so any number of services may be deployed from it,
    and one service may run any number of replicas on any inference nodes, each on its
    own GPUs. Every replica books VRAM on each of its GPUs. The operator's GPU choices are
    advised, never refused: another count or product than the profile is qualified on, a
    GPU without enough free VRAM, or an engine not held to its booking deploys with a
    warning naming the replica. The one refusal is a GPU named for two replicas of the
    service. A request repeating an earlier one's ``deploy_request_id`` is answered with
    the service that request created.

    The model weights and images every replica references are created on its inference
    node in the same transaction, so the revision each node receives is complete; the
    weights need not be downloaded yet, the node waits for them. Changing the replicas
    of a service that already runs is ``set-replicas``.

    With ``dry_run`` the deploy runs every check and renders every replica's
    deployment plan, then answers 200 with the plans and the warnings and writes nothing: no
    service, no booking, no stored plan, no audit record, nothing sent to a node. The
    deploy request id is never looked up or recorded, so the real deploy may send the
    same one.
    """
    observed_progress_cache = observed_progress_cache_of(request)
    sent_files = None
    if deploy_request.model_catalog_id is None:
        _require_permission_to_author(authenticated_user)
        sent_files = sent_profile_files(deploy_request.files, deploy_request.files_base64)
    if deploy_request.dry_run:
        # Nothing was accepted for later: the answer is complete now.
        response.status_code = status.HTTP_200_OK
        return await _dry_run_deploy(
            database_session, request, deploy_request, sent_files, authenticated_user
        )
    existing = await database_session.scalar(
        select(DesiredInferenceServiceRow).where(
            DesiredInferenceServiceRow.deploy_request_id == deploy_request.deploy_request_id
        )
    )
    if existing is not None:
        return await _repeated_deploy_response(
            database_session, observed_progress_cache, deploy_request, existing
        )
    # Which catalog the profile is read from; None for a profile sent with the request.
    model_catalog_id = deploy_request.model_catalog_id
    prepared = await _prepare_replicas(
        database_session,
        ReplicaPreparationServices.of(request),
        model_catalog_id=model_catalog_id,
        deploy_profile_path=deploy_request.deploy_profile_path,
        model_catalog_revision_id=deploy_request.model_catalog_revision_id,
        replicas=deploy_request.replicas,
        inference_service_env_file_ids=parsed_env_file_ids(
            "inference_service_env_file_ids", deploy_request.inference_service_env_file_ids
        ),
        deploy_profile_file_replacements=deploy_request.deploy_profile_file_replacements,
        sent_files=sent_files,
        authenticated_user=authenticated_user,
    )
    rendered = prepared.rendered
    inference_nodes_by_id = prepared.inference_nodes_by_id
    warnings = prepared.warnings

    inference_service_id = str(uuid.uuid4())
    requested_by_user_id = await database_session.scalar(
        select(UserRow.user_id).where(UserRow.username == authenticated_user.username)
    )
    requested_at = datetime.now(UTC)
    routing_columns = await service_routing_columns(database_session, rendered[0][1])
    routing_model_id = routing_columns["routing_model_id"]
    for _, plan, _ in rendered:
        await _record_deployment_plan(database_session, plan, requested_at)
    database_session.add(
        DesiredInferenceServiceRow(
            inference_service_id=inference_service_id,
            model_catalog_id=model_catalog_id,
            model_catalog_revision_id=prepared.loaded.model_catalog_revision_id,
            deploy_profile_path=deploy_request.deploy_profile_path,
            deployed_profile_snapshot_digest=prepared.loaded.deployed_profile_snapshot_digest,
            deploy_profile_digest=prepared.loaded.reference.deploy_profile_digest,
            **routing_columns,
            requested_at=requested_at,
            requested_by_user_id=requested_by_user_id,
            deploy_request_id=deploy_request.deploy_request_id,
        )
    )
    # The replica rows' inference_service_id is a foreign key onto the row just added.
    # These mappers have no relationship, so the unit of work inserts them in the order
    # they were added: without these flushes a child reaches the database before its
    # parent and PostgreSQL rejects the deploy (issue #3).
    try:
        await database_session.flush()
    except IntegrityError as error:
        await database_session.rollback()
        return await _deploy_raced_or_refused(
            database_session, observed_progress_cache, deploy_request, inference_service_id, error
        )
    _add_service_env_file_attachments(
        database_session,
        inference_service_id,
        rendered[0][2].inference_service_env_files,
    )
    replica_ids, artifacts_by_node = await _write_replicas(
        database_session,
        prepared,
        inference_service_id=inference_service_id,
        requested_at=requested_at,
        requested_by_user_id=requested_by_user_id,
    )
    # Flushed here, not by whichever query next autoflushes, so a refused row is
    # reported as this deploy's failure.
    try:
        await database_session.flush()
    except IntegrityError as error:
        await database_session.rollback()
        raise _deploy_write_refused(deploy_request, inference_service_id, error) from error
    replica_parameters = _replica_parameters_for_audit(replica_ids, prepared)
    # The audit record joins this transaction: the deploy and its record
    # commit together or not at all.
    await record_audit(
        database_session,
        action="inference-service.deploy",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-services/deploy",
                "request_id": str(deploy_request.deploy_request_id),
            },
        ),
        actor=UserActor.of(authenticated_user),
        client_ip=source_address_of(request),
        inference_node_id=(
            next(iter(inference_nodes_by_id)) if len(inference_nodes_by_id) == 1 else None
        ),
        routing_model_id=routing_model_id,
        targets=[
            AuditTarget(kind="inference-service", id=str(inference_service_id)),
            *[
                AuditTarget(kind="inference-service-replica", id=replica_id)
                for replica_id in replica_ids
            ],
            *[
                AuditTarget(kind="inference-node", id=str(inference_node_id))
                for inference_node_id in inference_nodes_by_id
            ],
        ],
        parameters={
            "deploy_profile_path": deploy_request.deploy_profile_path,
            "model_catalog_id": model_catalog_id,
            "model_catalog_revision_id": prepared.loaded.model_catalog_revision_id,
            "deploy_request_id": str(deploy_request.deploy_request_id),
            "deploy_profile_digest": prepared.loaded.reference.deploy_profile_digest,
            "deployed_profile_snapshot_digest": prepared.loaded.deployed_profile_snapshot_digest,
            "replaced_deploy_profile_files": [
                replacement.relative_path
                for replacement in deploy_request.deploy_profile_file_replacements
            ],
            "replicas": replica_parameters,
            "warnings": [warning.model_dump() for warning in warnings],
        },
        outcome="succeeded",
    )
    try:
        await database_session.commit()
    except IntegrityError as error:
        await database_session.rollback()
        return await _deploy_raced_or_refused(
            database_session, observed_progress_cache, deploy_request, inference_service_id, error
        )
    logger.info(
        "Inference service deployed: inference_service_id=%s model_catalog_id=%s "
        "deploy_profile_path=%s deploy_request_id=%s replicas=%s warnings=%s "
        "model_artifacts_by_inference_node=%s",
        inference_service_id,
        model_catalog_id,
        deploy_request.deploy_profile_path,
        deploy_request.deploy_request_id,
        replica_parameters,
        warnings,
        _artifacts_for_log(artifacts_by_node),
    )
    await _announce_replicas_placed(request, list(inference_nodes_by_id), routing_model_id)
    return DeployInferenceServiceResponse(
        dry_run_result=None,
        inference_service=await one_inference_service_view(
            database_session,
            observed_progress_cache,
            inference_service_id,
            inference_node_ids=list(inference_nodes_by_id),
        ),
        warnings=warnings,
    )


def _plan_file_view(relative_path: str, content: bytes) -> DeploymentPlanFileView:
    try:
        text: str | None = content.decode("utf-8")
    except UnicodeDecodeError:
        text = None
    return DeploymentPlanFileView(
        relative_path=relative_path,
        size_bytes=len(content),
        sha256=hashlib.sha256(content).hexdigest(),
        content=text,
    )


async def _dry_run_deploy(
    database_session: AsyncSession,
    request: Request,
    deploy_request: DeployInferenceServiceRequest,
    sent_files: dict[str, bytes] | None,
    authenticated_user: User,
) -> DeployInferenceServiceResponse:
    """A deploy's checks and rendering, answered instead of written.

    The same ``_prepare_replicas`` the deploy runs, so a dry run refuses exactly what
    the deploy refuses and warns exactly as it warns. The transaction is rolled back:
    the node locks it took end. A refusal is answered and gets its error report like
    the deploy's own, but no audit record: nothing was attempted on the system.
    """
    # A dry run changes nothing, so its refusal is no refused deploy in the audit log;
    # the error trace policy still writes its error report, which the answer names.
    mark_route_audited(request.scope)
    model_catalog_id = deploy_request.model_catalog_id
    try:
        prepared = await _prepare_replicas(
            database_session,
            ReplicaPreparationServices.of(request),
            model_catalog_id=model_catalog_id,
            deploy_profile_path=deploy_request.deploy_profile_path,
            model_catalog_revision_id=deploy_request.model_catalog_revision_id,
            replicas=deploy_request.replicas,
            inference_service_env_file_ids=parsed_env_file_ids(
                "inference_service_env_file_ids", deploy_request.inference_service_env_file_ids
            ),
            deploy_profile_file_replacements=deploy_request.deploy_profile_file_replacements,
            sent_files=sent_files,
            authenticated_user=authenticated_user,
            store_plans=False,
        )
        # The one deploy refusal the preparation does not make: a path another
        # model name already answers on. It only reads, so the dry run makes it too.
        await service_routing_columns(database_session, prepared.rendered[0][1])
    finally:
        await database_session.rollback()
    logger.info(
        "Inference service deploy dry run: model_catalog_id=%s deploy_profile_path=%s "
        "replicas=%s warnings=%s",
        model_catalog_id,
        deploy_request.deploy_profile_path,
        [
            {
                "inference_node_id": str(replica.inference_node_id),
                "gpu_uuids": list(plan.gpu_uuids),
                "deployment_plan_digest": plan.deployment_plan_digest,
            }
            for replica, plan, _ in prepared.rendered
        ],
        prepared.warnings,
    )
    return DeployInferenceServiceResponse(
        inference_service=None,
        dry_run_result=DeployDryRunView(
            model_catalog_id=model_catalog_id,
            model_catalog_revision_id=prepared.loaded.model_catalog_revision_id,
            deploy_profile_path=deploy_request.deploy_profile_path,
            deployed_profile_snapshot_digest=prepared.loaded.deployed_profile_snapshot_digest,
            replicas=[
                DryRunReplicaPlanView(
                    inference_node_id=str(replica.inference_node_id),
                    gpu_uuids=list(plan.gpu_uuids),
                    deployment_plan_digest=plan.deployment_plan_digest,
                    deployment_plan_format_version=plan.deployment_plan_format_version,
                    routing_model_id=plan.routing_model_id,
                    model_weight_directories=list(plan.model_weight_directories),
                    model_image_ids=[image.model_image_id for image in plan.model_images],
                    vram_allocated_on_deploy_bytes=plan.vram_allocated_bytes,
                    files=[
                        _plan_file_view(relative_path, content)
                        for relative_path, content in sorted(plan.files.items())
                    ],
                )
                for replica, plan, _ in prepared.rendered
            ],
        ),
        warnings=prepared.warnings,
    )


async def _repeated_deploy_response(
    database_session: AsyncSession,
    observed_progress_cache: InferenceNodeObservedProgressCache | None,
    deploy_request: DeployInferenceServiceRequest,
    existing: DesiredInferenceServiceRow,
) -> DeployInferenceServiceResponse:
    """The answer to a request repeating an earlier deploy's id: the service it created.

    A request that reuses an id for another deploy profile is not a repeat but a caller
    defect, refused so it never silently answers with an unrelated service.
    """
    if existing.deploy_profile_path != deploy_request.deploy_profile_path:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Deploy request {deploy_request.deploy_request_id} already deployed "
                f"inference service {existing.inference_service_id} of deploy profile "
                f"{existing.deploy_profile_path!r}; a new deploy needs a new request id. "
                "Open the deploy page again and deploy from there."
            ),
        )
    logger.info(
        "Inference service deploy request already deployed: deploy_request_id=%s "
        "inference_service_id=%s",
        deploy_request.deploy_request_id,
        existing.inference_service_id,
    )
    return DeployInferenceServiceResponse(
        dry_run_result=None,
        inference_service=await one_inference_service_view(
            database_session, observed_progress_cache, existing.inference_service_id
        ),
        warnings=[],
    )


def _gateway_upstream_columns(plan: RenderedDeploymentPlan) -> dict[str, Any]:
    """The service row's gateway upstream columns: the container and port of each passthrough
    path, of each API family routed by ``model``, and of each engine event stream."""
    prefixes = plan.gateway_path_prefixes
    openai = plan.api_family_upstreams.get("openai")
    anthropic = plan.api_family_upstreams.get("anthropic")
    events = plan.byte_stream_upstreams
    return {
        "gateway_path_upstream_containers": [
            prefix.gateway_upstream.container for prefix in prefixes
        ]
        or None,
        "gateway_path_upstream_ports": [prefix.gateway_upstream.port for prefix in prefixes]
        or None,
        "openai_upstream_container": openai.container if openai else None,
        "openai_upstream_port": openai.port if openai else None,
        "anthropic_upstream_container": anthropic.container if anthropic else None,
        "anthropic_upstream_port": anthropic.port if anthropic else None,
        "byte_stream_upstream_containers": [event.container for event in events] or None,
        "byte_stream_upstream_ports": [event.port for event in events] or None,
    }


def _path_segments(path: str) -> list[str]:
    return [segment for segment in path.split("/") if segment]


def _paths_overlap(first: str, second: str) -> bool:
    """Two gateway path prefixes overlap when one is the other or contains it, by whole
    path segments: ``/ocr`` and ``/ocr/v2`` do, ``/ocr`` and ``/ocrx`` do not."""
    shorter, longer = sorted((_path_segments(first), _path_segments(second)), key=len)
    return longer[: len(shorter)] == shorter


async def service_routing_columns(
    database_session: AsyncSession,
    plan: RenderedDeploymentPlan,
    *,
    inference_service_id: str | None = None,
) -> dict[str, Any]:
    """A service's routing and API gateway columns from its rendered plan: the model
    name the gateway routes, its passthrough path prefixes and the containers and
    ports that answer each API family. A path another model name's service already
    holds is refused first (``_refuse_gateway_paths_held_elsewhere``), whether the
    service is deployed, previewed by a dry run, or redeployed on a newer plan; the
    service's own row (``inference_service_id``) holds no path against itself."""
    gateway_path_prefixes = [prefix.path_prefix for prefix in plan.gateway_path_prefixes]
    await _refuse_gateway_paths_held_elsewhere(
        database_session,
        gateway_path_prefixes,
        plan.routing_model_id,
        excluding_inference_service_id=inference_service_id,
    )
    return {
        "routing_model_id": plan.routing_model_id,
        "gateway_path_prefixes": gateway_path_prefixes or None,
        "gateway_upstream_path_prefixes": [
            prefix.upstream_path_prefix for prefix in plan.gateway_path_prefixes
        ]
        or None,
        **_gateway_upstream_columns(plan),
    }


async def _refuse_gateway_paths_held_elsewhere(
    database_session: AsyncSession,
    gateway_path_prefixes: list[str],
    routing_model_id: str | None,
    *,
    excluding_inference_service_id: str | None = None,
) -> None:
    """Refuse a deploy whose passthrough path prefix another model name's service already holds.

    Services of the same model name share their paths on purpose (the API gateway
    balances across them). A path held by a service of another name, equal or nested,
    would send some requests to the wrong model, so this is the one deploy refusal that
    is not the checker's: it is a conflict between deployments, named with its fix.
    """
    if not gateway_path_prefixes:
        return
    held = (
        await database_session.execute(
            select(
                DesiredInferenceServiceRow.inference_service_id,
                DesiredInferenceServiceRow.routing_model_id,
                DesiredInferenceServiceRow.gateway_path_prefixes,
            ).where(DesiredInferenceServiceRow.gateway_path_prefixes.is_not(None))
        )
    ).tuples().all()
    for inference_service_id, held_routing_model_id, held_prefixes in held:
        if inference_service_id == excluding_inference_service_id:
            continue
        if routing_model_id is not None and held_routing_model_id == routing_model_id:
            continue
        for wanted in gateway_path_prefixes:
            for taken in held_prefixes or []:
                if _paths_overlap(wanted, taken):
                    raise HTTPException(
                        status_code=status.HTTP_409_CONFLICT,
                        detail=(
                            f"This model's API path {wanted!r} overlaps {taken!r}, which "
                            f"the deployed model {held_routing_model_id!r} (inference "
                            f"service {inference_service_id}) already answers on, so the "
                            "API gateway could not tell their requests apart. Deploy it "
                            "under another model name, or undeploy that model first."
                        ),
                    )


async def _deploy_raced_or_refused(
    database_session: AsyncSession,
    observed_progress_cache: InferenceNodeObservedProgressCache | None,
    deploy_request: DeployInferenceServiceRequest,
    inference_service_id: str,
    error: IntegrityError,
) -> DeployInferenceServiceResponse:
    """A write refused because a concurrent attempt of the same request committed first
    is that attempt's answer; any other refusal is this deploy's failure."""
    existing = await database_session.scalar(
        select(DesiredInferenceServiceRow).where(
            DesiredInferenceServiceRow.deploy_request_id == deploy_request.deploy_request_id
        )
    )
    if existing is None:
        raise _deploy_write_refused(deploy_request, inference_service_id, error) from error
    return await _repeated_deploy_response(
        database_session, observed_progress_cache, deploy_request, existing
    )


class SetInferenceServiceReplicaRequest(BaseModel):
    """One replica the service should run: where, on which GPUs, and, for a new one,
    with which env files of its own."""

    model_config = _STRICT

    inference_node_id: uuid.UUID = Field(strict=False)
    gpu_uuids: list[str] = Field(min_length=1)
    inference_service_replica_env_file_ids: list[str] = Field(
        default_factory=list,
        description=(
            "For a new replica: ids of its own env files whose env_file_usage is "
            "'variables', in order, from GET /api/v1/env-files/list; it reads the "
            "service's env files first, then these. Ignored for a replica kept as it runs."
        ),
    )
    inference_service_replica_env_file_mounts: list[ReplicaEnvFileMountRequest] = Field(
        default_factory=list,
        description=(
            "For a new replica: its mounted env files, each an env file whose "
            "env_file_usage is 'mounted' and the container path it appears at, read-only. "
            "Ignored for a replica kept as it runs."
        ),
    )


class SetInferenceServiceReplicasRequest(BaseModel):
    model_config = _STRICT

    # The running inference service whose replicas are set; they run its deploy profile.
    inference_service_id: str = Field(
        description=(
            "The id of the running inference service whose replicas are set, from "
            "GET /api/v1/inference-services/list."
        ),
    )
    # Every replica the service should run after this change, in the operator's order.
    # A replica already running on the same inference node and the same GPUs is kept
    # as it runs; every other running replica is undeployed and every other entry
    # deployed. An empty list undeploys the service.
    replicas: list[SetInferenceServiceReplicaRequest] = Field(
        description=(
            "Every replica the inference service should run after the change, each an "
            "inference node id (from GET /api/v1/inference-nodes/list) and at least one "
            "GPU UUID (from POST /api/v1/inference-services/propose-replica-placement). "
            "A replica already running on the same node and GPUs is kept as it runs, its "
            "env files included; other running replicas are undeployed and other entries "
            "deployed with the env files they name. An empty list undeploys the "
            "inference service."
        ),
    )


class SetInferenceServiceReplicasResponse(BaseModel):
    """The service as it runs now, what the change did, and what about the new replicas'
    GPUs deserves a second look."""

    model_config = _STRICT

    # None when the empty list undeployed the service.
    inference_service: InferenceServiceView | None
    added_inference_service_replica_ids: list[str]
    removed_inference_service_replica_ids: list[str]
    kept_inference_service_replica_ids: list[str]
    # Each naming its replica and its next step, as a deploy's.
    warnings: list[ReplicaWarning]
    previous_model_catalog_revision_id: str | None = Field(
        default=None,
        description=(
            "From redeploy: the catalog commit the service ran at before. null from "
            "set-replicas, which never changes the revision, and for a service deployed "
            "before revisions were recorded."
        ),
    )
    model_catalog_revision_id: str | None = Field(
        default=None,
        description=(
            "From redeploy: the catalog commit the service runs at now. null from "
            "set-replicas, which never changes the revision."
        ),
    )


class RedeployInferenceServiceRequest(BaseModel):
    model_config = _STRICT

    inference_service_id: str = Field(
        description=(
            "The id of the running inference service to redeploy, from "
            "GET /api/v1/inference-services/list."
        ),
    )
    model_catalog_revision_id: str | None = Field(
        default=None,
        pattern=r"^[0-9a-f]{40}$",
        description=_MODEL_CATALOG_REVISION_ID_DESCRIPTION,
    )


async def service_env_file_ids(
    database_session: AsyncSession, inference_service_id: str
) -> list[uuid.UUID]:
    """The env files attached to one inference service, in the operator's order."""
    return list(
        (
            await database_session.scalars(
                select(DesiredInferenceServiceEnvFileAttachmentRow.env_file_id)
                .where(
                    DesiredInferenceServiceEnvFileAttachmentRow.inference_service_id
                    == inference_service_id
                )
                .order_by(DesiredInferenceServiceEnvFileAttachmentRow.position)
            )
        ).all()
    )


def _replica_key(inference_node_id: uuid.UUID, gpu_uuids: list[str]) -> tuple[uuid.UUID, tuple[str, ...]]:
    """What makes two replicas of one service the same one: its node and its GPUs."""
    return inference_node_id, tuple(sorted(gpu_uuids))


@router.post(
    "/set-replicas",
    status_code=status.HTTP_202_ACCEPTED,
    **admin_ui(audited("inference-service.set-replicas")),
)
async def set_inference_service_replicas(
    set_request: SetInferenceServiceReplicasRequest,
    request: Request,
    authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> SetInferenceServiceReplicasResponse:
    """Make a running inference service run exactly the listed replicas.

    The list is the whole desired set, so the control plane decides what changes: a
    replica already running on the same inference node and GPUs is kept untouched; every
    other running replica is undeployed and every other entry deployed, in one
    transaction. Each affected inference node receives one desired state with both, and
    stops what leaves before it starts what comes, so a new replica may take the GPUs of
    one leaving (that GPU serves nothing in between). New replicas run the service's own
    deploy profile after its own env files and are judged as a deploy judges its
    replicas; the one refusal is a GPU named for two replicas of the list. Sending the
    same list again changes nothing. An empty list undeploys the service. To only remove
    replicas, name them in POST /api/v1/inference-services/replicas/undeploy instead.
    """
    observed_progress_cache = observed_progress_cache_of(request)
    inference_service = await _require_inference_service(
        database_session, set_request.inference_service_id
    )
    if set_request.replicas and await _service_ids_being_undeployed(
        database_session, [inference_service.inference_service_id]
    ):
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference service {inference_service.inference_service_id} is being "
                "undeployed: its inference nodes are stopping its replicas. Deploy the "
                "model as a new service instead; this one disappears from the list once "
                "its replicas have stopped."
            ),
        )
    if not set_request.replicas:
        await _undeploy(
            database_session,
            request,
            authenticated_user,
            inference_service,
            route="/api/v1/inference-services/set-replicas",
        )
        return SetInferenceServiceReplicasResponse(
            inference_service=None,
            added_inference_service_replica_ids=[],
            removed_inference_service_replica_ids=[],
            kept_inference_service_replica_ids=[],
            warnings=[],
        )
    wanted = [
        DeployInferenceServiceReplicaRequest(
            inference_node_id=entry.inference_node_id,
            gpu_uuids=list(entry.gpu_uuids),
            inference_service_replica_env_file_ids=list(
                entry.inference_service_replica_env_file_ids
            ),
            inference_service_replica_env_file_mounts=list(
                entry.inference_service_replica_env_file_mounts
            ),
        )
        for entry in set_request.replicas
    ]
    running = list(
        (
            await database_session.scalars(
                select(DesiredInferenceServiceReplicaRow)
                .where(
                    DesiredInferenceServiceReplicaRow.inference_service_id
                    == inference_service.inference_service_id,
                    # A replica already being removed is not running: it is neither kept
                    # nor removed again.
                    DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
                )
                .order_by(
                    DesiredInferenceServiceReplicaRow.requested_at,
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                )
            )
        ).all()
    )
    gpus_by_replica: dict[str, list[str]] = {}
    for replica_id, gpu_uuid in (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaGpuAssignmentRow.inference_service_replica_id,
                DesiredInferenceServiceReplicaGpuAssignmentRow.gpu_uuid,
            ).where(
                DesiredInferenceServiceReplicaGpuAssignmentRow.inference_service_id
                == inference_service.inference_service_id
            )
        )
    ).tuples().all():
        gpus_by_replica.setdefault(replica_id, []).append(gpu_uuid)
    running_by_key: dict[tuple[uuid.UUID, tuple[str, ...]], list[DesiredInferenceServiceReplicaRow]] = {}
    for replica in running:
        running_by_key.setdefault(
            _replica_key(replica.inference_node_id, gpus_by_replica.get(replica.inference_service_replica_id, [])),
            [],
        ).append(replica)
    kept: list[DesiredInferenceServiceReplicaRow] = []
    new_entries: list[DeployInferenceServiceReplicaRequest] = []
    for entry in wanted:
        matches = running_by_key.get(_replica_key(entry.inference_node_id, entry.gpu_uuids), [])
        if matches:
            kept.append(matches.pop(0))
        else:
            new_entries.append(entry)
    kept_ids = [replica.inference_service_replica_id for replica in kept]
    leaving = [replica for replica in running if replica.inference_service_replica_id not in set(kept_ids)]
    leaving_ids = [replica.inference_service_replica_id for replica in leaving]
    if not new_entries and not leaving:
        return SetInferenceServiceReplicasResponse(
            inference_service=await one_inference_service_view(
                database_session, observed_progress_cache, inference_service.inference_service_id
            ),
            added_inference_service_replica_ids=[],
            removed_inference_service_replica_ids=[],
            kept_inference_service_replica_ids=kept_ids,
            warnings=[],
        )
    # The whole list, kept and new, names each GPU once: a GPU runs at most one replica
    # of a service.
    all_nodes = {entry.inference_node_id for entry in wanted}
    nodes_for_messages = {
        inference_node_id: await require_inference_node(database_session, inference_node_id)
        for inference_node_id in sorted(all_nodes, key=str)
    }
    _refuse_a_gpu_named_for_two_replicas(wanted, nodes_for_messages)
    attached_service_env_file_ids = await service_env_file_ids(
        database_session, inference_service.inference_service_id
    )
    prepared = (
        await _prepare_replicas(
            database_session,
            ReplicaPreparationServices.of(request),
            model_catalog_id=inference_service.model_catalog_id,
            deploy_profile_path=inference_service.deploy_profile_path,
            replicas=new_entries,
            inference_service_env_file_ids=attached_service_env_file_ids,
            leaving_inference_service_replica_ids=frozenset(leaving_ids),
            deployed_inference_service=inference_service,
        )
        if new_entries
        else None
    )
    requested_by_user_id = await database_session.scalar(
        select(UserRow.user_id).where(UserRow.username == authenticated_user.username)
    )
    requested_at = datetime.now(UTC)
    # The leaving replicas are marked removed: their nodes stop them, and each keeps
    # its GPU booking until its stop is confirmed. A new replica may book one of their
    # GPUs: the node starts it only once the leaving one has freed it.
    await _remove_replicas(database_session, leaving, requested_at=requested_at)
    added_ids: list[str] = []
    artifacts_by_node: dict[uuid.UUID, tuple[list[str], list[str], list[str], list[str]]] = {}
    replica_parameters: list[dict[str, object]] = []
    if prepared is not None:
        for _, plan, _ in prepared.rendered:
            await _record_deployment_plan(database_session, plan, requested_at)
        added_ids, artifacts_by_node = await _write_replicas(
            database_session,
            prepared,
            inference_service_id=inference_service.inference_service_id,
            requested_at=requested_at,
            requested_by_user_id=requested_by_user_id,
        )
        replica_parameters = _replica_parameters_for_audit(added_ids, prepared)
        await _refuse_a_gpu_a_running_replica_holds(
            database_session, inference_service.inference_service_id, added_ids
        )
    affected: set[uuid.UUID] = {replica.inference_node_id for replica in leaving}
    if prepared is not None:
        affected.update(prepared.inference_nodes_by_id)
    affected_inference_node_ids: list[uuid.UUID] = sorted(affected, key=str)
    warnings = prepared.warnings if prepared is not None else []
    await record_audit(
        database_session,
        action="inference-service.set-replicas",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-services/set-replicas",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(authenticated_user),
        client_ip=source_address_of(request),
        inference_node_id=(
            affected_inference_node_ids[0] if len(affected_inference_node_ids) == 1 else None
        ),
        routing_model_id=inference_service.routing_model_id,
        targets=[
            AuditTarget(kind="inference-service", id=inference_service.inference_service_id),
            *[
                AuditTarget(kind="inference-service-replica", id=replica_id)
                for replica_id in [*added_ids, *leaving_ids]
            ],
            *[
                AuditTarget(kind="inference-node", id=str(inference_node_id))
                for inference_node_id in affected_inference_node_ids
            ],
        ],
        parameters={
            "deploy_profile_path": inference_service.deploy_profile_path,
            "model_catalog_id": inference_service.model_catalog_id,
            "deployed_profile_snapshot_digest": inference_service.deployed_profile_snapshot_digest,
            "added_replicas": replica_parameters,
            "removed_inference_service_replica_ids": leaving_ids,
            "kept_inference_service_replica_ids": kept_ids,
            "warnings": [warning.model_dump() for warning in warnings],
        },
        outcome="succeeded",
    )
    try:
        await database_session.commit()
    except IntegrityError as error:
        await database_session.rollback()
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Changing the replicas of inference service "
                f"{inference_service.inference_service_id} could not be written to the desired "
                f"state ({type(error).__name__}: {error}); nothing was changed. Reload the "
                "deploy page and try again; if it fails the same way, send this message to "
                "support."
            ),
        ) from error
    logger.info(
        "Inference service replicas set: inference_service_id=%s added=%s removed=%s "
        "kept=%s warnings=%s model_artifacts_by_inference_node=%s",
        inference_service.inference_service_id,
        replica_parameters,
        leaving_ids,
        kept_ids,
        warnings,
        _artifacts_for_log(artifacts_by_node),
    )
    await _announce_replicas_placed(
        request, affected_inference_node_ids, inference_service.routing_model_id
    )
    return SetInferenceServiceReplicasResponse(
        inference_service=await one_inference_service_view(
            database_session, observed_progress_cache, inference_service.inference_service_id
        ),
        added_inference_service_replica_ids=added_ids,
        removed_inference_service_replica_ids=leaving_ids,
        kept_inference_service_replica_ids=kept_ids,
        warnings=warnings,
    )


class UndeployInferenceServiceRequest(BaseModel):
    model_config = _STRICT

    inference_service_id: str = Field(
        description=(
            "The id of the inference service to undeploy, from "
            "GET /api/v1/inference-services/list."
        ),
    )


class GetInferenceServiceRequest(BaseModel):
    model_config = _STRICT

    inference_service_id: str = Field(
        description=(
            "The id of the inference service to read, from "
            "GET /api/v1/inference-services/overview or /list."
        ),
    )


class InferenceServiceReplicasActionRequest(BaseModel):
    """Names the replicas a command acts on: these and no others."""

    model_config = _STRICT

    inference_service_replica_ids: list[str] = Field(
        min_length=1,
        description=(
            "The replicas to act on, one or more, of one or several inference services: "
            "each an inference_service_replica_id from "
            "GET /api/v1/inference-services/overview. Every other replica is left as it is."
        ),
    )


class InferenceServiceListResponse(BaseModel):
    model_config = _STRICT

    inference_services: list[InferenceServiceView]


class InferenceServiceReplicaOverview(BaseModel):
    """One replica of an inference service as the overview answers it: where it runs,
    where it is on its way to serving, and why not, under the names the full replica
    (``InferenceServiceReplicaView``) gives them. Its containers, ports, routes, env
    files, observed GPU use and the error's context are left to
    POST /api/v1/inference-services/get."""

    model_config = _STRICT

    inference_service_replica_id: str
    inference_node_id: str
    requested_at: datetime
    removal_requested_at: datetime | None
    phase: str
    progress_percent: int | None
    status_summary: str
    deploy_stage: ReplicaDeployStage
    deploy_stage_reason: str | None
    serving: bool
    # The error's code in a few words; null exactly when the replica has no error.
    error_headline: str | None
    # desired_gpu_allocations[].gpu_uuid: the GPUs the replica holds, in its plan's
    # order; empty for a replica placed without a GPU.
    desired_gpu_allocation_gpu_uuids: list[str]
    observed_at: datetime | None


class InferenceServiceOverview(BaseModel):
    """One inference service as the overview answers it: the facts an operator scans,
    under the names the full record (``InferenceServiceView``) gives them, with one
    short row per replica."""

    model_config = _STRICT

    inference_service_id: str
    routing_model_id: str | None
    model_catalog_id: str | None
    deploy_profile_path: str
    model_catalog_revision_id: str | None
    requested_at: datetime
    deploy_profile_changed_since_deploy: bool | None
    deploy_profile_edited: bool
    redeploy_unavailable_reason: str | None
    replicas: list[InferenceServiceReplicaOverview]


class InferenceServiceOverviewResponse(BaseModel):
    model_config = _STRICT

    inference_services: list[InferenceServiceOverview]
    # How many services the overview answers: all of them, it has no paging.
    total: int


class InferenceServiceReplicasActionResponse(BaseModel):
    """The inference services of the named replicas as they stand now, each in one short
    row with all its replicas."""

    model_config = _STRICT

    inference_services: list[InferenceServiceOverview]


class UndeployInferenceServiceReplicasResponse(InferenceServiceReplicasActionResponse):
    removed_inference_service_replica_ids: list[str] = Field(
        description=(
            "The named replicas whose removal this call requested; one already being "
            "removed is not among them."
        ),
    )
    undeployed_inference_service_ids: list[str] = Field(
        description="The inference services whose last replica this call removed.",
    )


def inference_service_overview_of(service: InferenceServiceView) -> InferenceServiceOverview:
    """The overview row of one inference service, projected from its full record so the
    two can never disagree."""
    return InferenceServiceOverview(
        inference_service_id=service.inference_service_id,
        routing_model_id=service.routing_model_id,
        model_catalog_id=service.model_catalog_id,
        deploy_profile_path=service.deploy_profile_path,
        model_catalog_revision_id=service.model_catalog_revision_id,
        requested_at=service.requested_at,
        deploy_profile_changed_since_deploy=service.deploy_profile_changed_since_deploy,
        deploy_profile_edited=service.deploy_profile_edited,
        redeploy_unavailable_reason=service.redeploy_unavailable_reason,
        replicas=[
            InferenceServiceReplicaOverview(
                inference_service_replica_id=replica.inference_service_replica_id,
                inference_node_id=replica.inference_node_id,
                requested_at=replica.requested_at,
                removal_requested_at=replica.removal_requested_at,
                phase=replica.phase,
                progress_percent=replica.progress_percent,
                status_summary=replica.status_summary,
                deploy_stage=replica.deploy_stage,
                deploy_stage_reason=replica.deploy_stage_reason,
                serving=replica.serving,
                error_headline=replica.error_headline,
                desired_gpu_allocation_gpu_uuids=[
                    allocation.gpu_uuid for allocation in replica.desired_gpu_allocations
                ],
                observed_at=replica.observed_at,
            )
            for replica in service.replicas
        ],
    )


async def replica_requests_of(
    database_session: AsyncSession, replicas: list[DesiredInferenceServiceReplicaRow]
) -> list[DeployInferenceServiceReplicaRequest]:
    """Each replica as the deploy request that places it again: its node, its GPUs and
    its own env files, in their order."""
    requests = []
    for replica in replicas:
        gpu_uuids = list(
            (
                await database_session.scalars(
                    select(DesiredInferenceServiceReplicaGpuAssignmentRow.gpu_uuid)
                    .where(
                        DesiredInferenceServiceReplicaGpuAssignmentRow.inference_service_replica_id
                        == replica.inference_service_replica_id
                    )
                    .order_by(DesiredInferenceServiceReplicaGpuAssignmentRow.position)
                )
            ).all()
        )
        attachments = (
            await database_session.scalars(
                select(DesiredInferenceServiceReplicaEnvFileAttachmentRow)
                .where(
                    DesiredInferenceServiceReplicaEnvFileAttachmentRow.inference_service_replica_id
                    == replica.inference_service_replica_id
                )
                .order_by(DesiredInferenceServiceReplicaEnvFileAttachmentRow.position)
            )
        ).all()
        requests.append(
            DeployInferenceServiceReplicaRequest(
                inference_node_id=replica.inference_node_id,
                gpu_uuids=gpu_uuids,
                inference_service_replica_env_file_ids=[
                    str(attachment.env_file_id)
                    for attachment in attachments
                    if attachment.container_path is None
                ],
                inference_service_replica_env_file_mounts=[
                    ReplicaEnvFileMountRequest(
                        env_file_id=str(attachment.env_file_id),
                        container_path=attachment.container_path,
                    )
                    for attachment in attachments
                    if attachment.container_path is not None
                ],
            )
        )
    return requests


@router.post(
    "/redeploy",
    status_code=status.HTTP_202_ACCEPTED,
    **admin_ui(audited("inference-service.redeploy")),
)
async def redeploy_inference_service(
    redeploy_request: RedeployInferenceServiceRequest,
    request: Request,
    authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> SetInferenceServiceReplicasResponse:
    """Run a running inference service on its deploy profile's current content, or on
    the profile as a named revision of its catalog holds it (model_catalog_revision_id:
    an older revision moves the service back).

    Every running replica is replaced by a new one on the same inference node, GPUs and
    env files, rendered from the profile as its catalog holds it now, or at the named
    revision. Not a rolling
    update: each inference node stops the old replica before it starts the new one on
    the GPUs it freed, so each replica serves nothing while its new one loads. The
    change is written to the desired state at once, all replicas together; the answer
    comes before the new replicas run, and each replica's deploy_stage then says how
    far it is. The service keeps its id; its model name is what the new profile
    declares, so a profile that renamed its model changes what clients send. The
    service runs from a new snapshot of the profile (deployed_profile_snapshot_digest).
    kept_inference_service_replica_ids is always empty. A new profile that asks for
    other GPUs than a replica has (another count or product, more VRAM) is redeployed
    anyway, as a deploy is, with a warning naming the replica. The answer names the
    revision the service ran at and the one it runs at now. A service already at the
    revision is replaced all the same. Refused when the catalog
    no longer lists the profile (404), the named revision is one the catalog has not
    been updated to (422), or the service is being undeployed (409).
    """
    observed_progress_cache = observed_progress_cache_of(request)
    inference_service = await _require_inference_service(
        database_session, redeploy_request.inference_service_id
    )
    if await _service_ids_being_undeployed(database_session, [inference_service.inference_service_id]):
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference service {inference_service.inference_service_id} is being "
                "undeployed: its inference nodes are stopping its replicas. Deploy the "
                "model as a new service instead."
            ),
        )
    running = list(
        (
            await database_session.scalars(
                select(DesiredInferenceServiceReplicaRow)
                .where(
                    DesiredInferenceServiceReplicaRow.inference_service_id
                    == inference_service.inference_service_id,
                    DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
                )
                .order_by(
                    DesiredInferenceServiceReplicaRow.requested_at,
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                )
            )
        ).all()
    )
    if not running:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference service {inference_service.inference_service_id} runs no "
                "replica, so there is nothing to redeploy. Give it replicas with "
                "set-replicas, which runs the service's own copy of its profile."
            ),
        )
    if inference_service.model_catalog_id is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference service {inference_service.inference_service_id} cannot be redeployed.\n"
                "Cause: it runs a deploy profile that is in no catalog, so there is no newer "
                "content to run.\n"
                "Fix: 1. Save its profile into a catalog (API: POST "
                "/api/v1/model-catalog/catalogs/files/save-running-deploy-profile). "
                "2. Change it there. 3. Redeploy."
            ),
        )
    if deploy_profile_edited(inference_service):
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference service {inference_service.inference_service_id} cannot be redeployed.\n"
                "Cause: it runs a deploy profile edited at deploy; a redeploy would replace "
                "the edit with the catalog's version.\n"
                "Fix: 1. Deploy the catalog's version as a new model (Models page, Deploy). "
                "2. Undeploy this model (Deployments page)."
            ),
        )
    leaving_ids = [replica.inference_service_replica_id for replica in running]
    prepared = await _prepare_replicas(
        database_session,
        ReplicaPreparationServices.of(request),
        model_catalog_id=inference_service.model_catalog_id,
        deploy_profile_path=inference_service.deploy_profile_path,
        model_catalog_revision_id=redeploy_request.model_catalog_revision_id,
        replicas=await replica_requests_of(database_session, running),
        inference_service_env_file_ids=await service_env_file_ids(
            database_session, inference_service.inference_service_id
        ),
        leaving_inference_service_replica_ids=frozenset(leaving_ids),
    )
    # The service answers on what the new profile declares, as a deploy sets it.
    routing_columns = await service_routing_columns(
        database_session,
        prepared.rendered[0][1],
        inference_service_id=inference_service.inference_service_id,
    )
    for column, value in routing_columns.items():
        setattr(inference_service, column, value)
    previous_snapshot_digest = inference_service.deployed_profile_snapshot_digest
    previous_model_catalog_revision_id = inference_service.model_catalog_revision_id
    inference_service.model_catalog_revision_id = prepared.loaded.model_catalog_revision_id
    inference_service.deployed_profile_snapshot_digest = prepared.loaded.deployed_profile_snapshot_digest
    inference_service.deploy_profile_digest = prepared.loaded.reference.deploy_profile_digest
    requested_by_user_id = await database_session.scalar(
        select(UserRow.user_id).where(UserRow.username == authenticated_user.username)
    )
    requested_at = datetime.now(UTC)
    await _remove_replicas(database_session, running, requested_at=requested_at)
    for _, plan, _ in prepared.rendered:
        await _record_deployment_plan(database_session, plan, requested_at)
    added_ids, artifacts_by_node = await _write_replicas(
        database_session,
        prepared,
        inference_service_id=inference_service.inference_service_id,
        requested_at=requested_at,
        requested_by_user_id=requested_by_user_id,
    )
    replica_parameters = _replica_parameters_for_audit(added_ids, prepared)
    affected_inference_node_ids: list[uuid.UUID] = sorted(
        {replica.inference_node_id for replica in running} | set(prepared.inference_nodes_by_id),
        key=str,
    )
    await record_audit(
        database_session,
        action="inference-service.redeploy",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-services/redeploy",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(authenticated_user),
        client_ip=source_address_of(request),
        inference_node_id=(
            affected_inference_node_ids[0] if len(affected_inference_node_ids) == 1 else None
        ),
        routing_model_id=inference_service.routing_model_id,
        targets=[
            AuditTarget(kind="inference-service", id=inference_service.inference_service_id),
            *[
                AuditTarget(kind="inference-service-replica", id=replica_id)
                for replica_id in [*added_ids, *leaving_ids]
            ],
            *[
                AuditTarget(kind="inference-node", id=str(inference_node_id))
                for inference_node_id in affected_inference_node_ids
            ],
        ],
        parameters={
            "deploy_profile_path": inference_service.deploy_profile_path,
            "model_catalog_id": inference_service.model_catalog_id,
            "previous_model_catalog_revision_id": previous_model_catalog_revision_id,
            "model_catalog_revision_id": inference_service.model_catalog_revision_id,
            "previous_deployed_profile_snapshot_digest": previous_snapshot_digest,
            "deployed_profile_snapshot_digest": inference_service.deployed_profile_snapshot_digest,
            "added_replicas": replica_parameters,
            "removed_inference_service_replica_ids": leaving_ids,
            "warnings": [warning.model_dump() for warning in prepared.warnings],
        },
        outcome="succeeded",
    )
    try:
        await database_session.commit()
    except IntegrityError as error:
        await database_session.rollback()
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Redeploying inference service {inference_service.inference_service_id} "
                f"could not be written to the desired state ({type(error).__name__}: "
                f"{error}); nothing was changed. Reload the deployments page and try again."
            ),
        ) from error
    logger.info(
        "Inference service redeployed: inference_service_id=%s snapshot %s -> %s "
        "added=%s removed=%s warnings=%s model_artifacts_by_inference_node=%s",
        inference_service.inference_service_id,
        previous_snapshot_digest,
        inference_service.deployed_profile_snapshot_digest,
        replica_parameters,
        leaving_ids,
        prepared.warnings,
        _artifacts_for_log(artifacts_by_node),
    )
    await _announce_replicas_placed(
        request, affected_inference_node_ids, inference_service.routing_model_id
    )
    return SetInferenceServiceReplicasResponse(
        inference_service=await one_inference_service_view(
            database_session, observed_progress_cache, inference_service.inference_service_id
        ),
        added_inference_service_replica_ids=added_ids,
        removed_inference_service_replica_ids=leaving_ids,
        kept_inference_service_replica_ids=[],
        warnings=prepared.warnings,
        previous_model_catalog_revision_id=previous_model_catalog_revision_id,
        model_catalog_revision_id=inference_service.model_catalog_revision_id,
    )


async def _require_inference_service(
    database_session: AsyncSession, inference_service_id: str
) -> DesiredInferenceServiceRow:
    inference_service = await database_session.get(
        DesiredInferenceServiceRow, inference_service_id
    )
    if inference_service is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"Inference service {inference_service_id} is not deployed. If it was removed, the "
                "files it ran (deployed-profiles/get) and its events (replica-events/search) "
                "stay readable."
            ),
        )
    return inference_service


async def _require_inference_service_replicas(
    database_session: AsyncSession, inference_service_replica_ids: list[str]
) -> list[DesiredInferenceServiceReplicaRow]:
    """The named replicas, each once, in the caller's order. One that is not deployed
    refuses the whole command (404), naming every such id, so a command acts on all of
    its replicas or on none."""
    named_ids = list(dict.fromkeys(inference_service_replica_ids))
    replicas_by_id = {
        replica.inference_service_replica_id: replica
        for replica in (
            await database_session.scalars(
                select(DesiredInferenceServiceReplicaRow).where(
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id.in_(named_ids)
                )
            )
        ).all()
    }
    missing = [replica_id for replica_id in named_ids if replica_id not in replicas_by_id]
    if missing:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                "\n".join(
                    f"Inference service replica {replica_id} is not deployed on any inference node."
                    for replica_id in missing
                )
                + "\nNothing was changed."
            ),
        )
    return [replicas_by_id[replica_id] for replica_id in named_ids]


async def _require_wanted_inference_service_replicas(
    database_session: AsyncSession, inference_service_replica_ids: list[str]
) -> list[DesiredInferenceServiceReplicaRow]:
    """The named replicas, all deployed and wanted: one being removed refuses the whole
    command (409), since restarting or retrying it would start what the operator just
    stopped."""
    replicas = await _require_inference_service_replicas(
        database_session, inference_service_replica_ids
    )
    being_removed = [
        f"Inference service replica {replica.inference_service_replica_id} was undeployed "
        f"at {replica.removal_requested_at.strftime('%Y-%m-%d %H:%M UTC')}, and its "
        "inference node is stopping it, so it cannot be restarted or retried."
        for replica in replicas
        if replica.removal_requested_at is not None
    ]
    if being_removed:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "\n".join(being_removed)
                + "\nNothing was changed. Deploy the model again to run a new replica."
            ),
        )
    return replicas


async def _overviews_of_services(
    database_session: AsyncSession, request: Request, inference_service_ids: list[str]
) -> list[InferenceServiceOverview]:
    """The short rows of the named inference services; one that is gone is left out."""
    observed_progress_cache = observed_progress_cache_of(request)
    return [
        inference_service_overview_of(service)
        for inference_service_id in inference_service_ids
        for service in await inference_service_views(
            database_session, observed_progress_cache, inference_service_id
        )
    ]


@router.get("/list", **shared_with_agents())
async def list_inference_services(
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceServiceListResponse:
    """Every inference service with its replicas and their latest observed status, each
    in full.

    Agents: start with GET /api/v1/inference-services/overview, one short row per
    service and replica, and read one service in full with
    POST /api/v1/inference-services/get; a full replica is thousands of characters.
    """
    return InferenceServiceListResponse(
        inference_services=await inference_service_views(
            database_session, observed_progress_cache_of(request)
        )
    )


@router.get("/overview", **shared_with_agents())
async def overview_inference_services(
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceServiceOverviewResponse:
    """Every inference service in one short row, with one short row per replica. A
    replica's error_headline is null exactly when it has no error.

    Read-only. Each service row carries its id, model name, model catalog and deploy
    profile, when it was deployed, and whether its profile changed in the catalog since
    or was edited at deploy (and why redeploy is unavailable). Each replica row carries
    its id, its inference node, the GPUs it holds, its phase, deploy stage and the
    stage's reason, whether it serves, its progress, its summary line, its error's
    headline, and when its node last reported it. The same services and order as
    GET /api/v1/inference-services/list, under the same field names; the containers,
    ports, gateway routes, env files, measured GPU use and error context that make a
    full entry long are left to POST /api/v1/inference-services/get for one service.
    """
    services = await inference_service_views(database_session, observed_progress_cache_of(request))
    return InferenceServiceOverviewResponse(
        inference_services=[inference_service_overview_of(service) for service in services],
        total=len(services),
    )


@router.post("/get", **shared_with_agents())
async def get_inference_service(
    get_request: GetInferenceServiceRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceServiceView:
    """Read one inference service with its replicas and their latest observed status.

    Reads only; changes nothing. Refused (404) when no inference service with that id is
    deployed. The inference service ids come from GET /api/v1/inference-services/overview.
    """
    await _require_inference_service(database_session, get_request.inference_service_id)
    return await one_inference_service_view(
        database_session,
        observed_progress_cache_of(request),
        get_request.inference_service_id,
    )


class WaitForReplicaChangeRequest(WaitForChangeRequest):
    inference_service_replica_id: str = Field(
        description=(
            "The replica to wait for: an inference_service_replica_id from the answer of "
            "deploy, or from GET /api/v1/inference-services/overview."
        ),
    )


#: What each stage means for a caller who waits until the replica serves. HELD and
#: BLOCKED do not move on their own, and UNAVAILABLE says what is broken.
_PROGRESS_OF_STAGE: dict[ReplicaDeployStage, Progress] = {
    ReplicaDeployStage.PREPARING: "running",
    ReplicaDeployStage.STARTING: "running",
    ReplicaDeployStage.STOPPING: "running",
    ReplicaDeployStage.SERVING: "finished",
    ReplicaDeployStage.SATURATED: "finished",
    ReplicaDeployStage.BLOCKED: "failed",
    ReplicaDeployStage.UNAVAILABLE: "failed",
    ReplicaDeployStage.FAILED: "failed",
    ReplicaDeployStage.HELD: "failed",
}
#: The state of a replica that finished stopping: it is on no list any more.
_REPLICA_REMOVED = "REMOVED"
_REPLICA_WAIT_POLL_SECONDS = 1.0


@router.post("/replicas/wait-for-change", **shared_with_agents())
async def wait_for_inference_service_replica_change(
    wait_request: WaitForReplicaChangeRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> WaitedState:
    """Wait until one replica reaches another deploy stage, and answer it in short.

    Follow a deploy with this instead of reading the service again and again: it answers
    as soon as the replica's stage is another than ``known_state``, or after
    ``wait_seconds`` with the stage as it still is. ``state`` is the replica's
    ``deploy_stage`` (PREPARING, STARTING, SERVING, FAILED and the others), or REMOVED
    once an undeployed replica stopped; ``detail`` is the stage's reason with the
    progress. ``progress`` is finished when clients reach the replica. Reads only.
    Refused (404) for a replica that is not deployed; the full record is
    POST /api/v1/inference-services/get.
    """
    replica_id = wait_request.inference_service_replica_id
    seen = wait_request.known_state == ReplicaDeployStage.STOPPING.value

    async def read() -> StateNow:
        nonlocal seen
        replica = await database_session.get(DesiredInferenceServiceReplicaRow, replica_id)
        views = (
            await inference_service_views(
                database_session, observed_progress_cache_of(request), replica.inference_service_id
            )
            if replica is not None
            else []
        )
        # Ends the transaction: the wait holds no connection, and the next read sees
        # what was written since.
        await database_session.rollback()
        view = next(
            (
                each
                for service in views
                for each in service.replicas
                if each.inference_service_replica_id == replica_id
            ),
            None,
        )
        if view is None:
            if seen:
                return StateNow(
                    progress="finished", state=_REPLICA_REMOVED, detail="The replica stopped and is no longer deployed."
                )
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail=(
                    f"Inference service replica {replica_id} is not deployed. Take the id of a "
                    "replica from GET /api/v1/inference-services/overview."
                ),
            )
        seen = True
        details = [text for text in (view.deploy_stage_reason, view.status_summary) if text]
        return StateNow(
            progress=_PROGRESS_OF_STAGE[view.deploy_stage],
            state=view.deploy_stage.value,
            detail=" | ".join(dict.fromkeys(details)) or None,
        )

    return await wait_for_change(
        read, wait_request.known_state, wait_request.wait_seconds, poll_seconds=_REPLICA_WAIT_POLL_SECONDS
    )


class RunningDeployProfileFileView(BaseModel):
    """One file of the deploy profile an inference service runs."""

    model_config = _STRICT

    relative_path: str
    size_bytes: int
    sha256: str
    # The file's text; None for a file content_paths does not name, and for one that is
    # not UTF-8 text, which size_bytes and sha256 still identify.
    content: str | None
    # The editor language the file is shown in (as the catalog's file views name it, such
    # as yaml or markdown); None for a file the editor shows as plain text.
    language: str | None
    # Whether the file differs from the same file of the catalog profile the service was
    # deployed from (an operator replaced it at deploy); None when that catalog revision's
    # content is no longer stored, so there is nothing to compare with.
    differs_from_catalog_profile: bool | None
    # What the operator changed, as a unified diff from the catalog profile's file, at
    # most RUNNING_PROFILE_DIFF_MAXIMUM_CHARACTERS; None when the file does not differ or
    # one of the two is not text.
    diff_from_catalog_profile: str | None


class GetRunningDeployProfileRequest(BaseModel):
    model_config = _STRICT

    inference_service_id: str = Field(
        min_length=1,
        max_length=64,
        description="The inference service, by its id from inference-services/list.",
    )
    content_paths: list[str] = Field(
        default_factory=list,
        max_length=200,
        description=(
            "Answer the content of these files, by relative_path; ['*'] = every file "
            "(long: logo, licence, benchmarks). Omitted: no content; the diffs of edited "
            "files are answered either way."
        ),
    )


#: The most characters of one file's diff; a longer one is cut and says so.
RUNNING_PROFILE_DIFF_MAXIMUM_CHARACTERS = 5000


def _unified_diff(path: str, catalog: bytes | None, running: bytes) -> str | None:
    """What the running file changes in the catalog's, like ``diff -u``."""
    try:
        before = (catalog or b"").decode("utf-8").splitlines()
        after = running.decode("utf-8").splitlines()
    except UnicodeDecodeError:
        return None
    text = "\n".join(
        difflib.unified_diff(before, after, f"catalog/{path}", f"running/{path}", lineterm="", n=1)
    )
    if len(text) <= RUNNING_PROFILE_DIFF_MAXIMUM_CHARACTERS:
        return text
    return text[:RUNNING_PROFILE_DIFF_MAXIMUM_CHARACTERS] + "\n[diff shortened]"


class RunningDeployProfileView(BaseModel):
    """The deploy profile an inference service runs: its own copy, kept since its deploy."""

    model_config = _STRICT

    inference_service_id: str
    model_catalog_id: str | None
    model_catalog_revision_id: str | None
    deploy_profile_path: str
    # Whether an operator replaced files of the catalog profile at deploy.
    deploy_profile_edited: bool
    files: list[RunningDeployProfileFileView]


@router.post(
    "/get-running-deploy-profile",
    **admin_ui(replaced_for_agents("inference_services.deployed_profiles_get")),
)
async def get_running_deploy_profile(
    get_request: GetRunningDeployProfileRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> RunningDeployProfileView:
    """The deploy profile one inference service runs: every file's path and size, and for
    each file edited at deploy a diff from the catalog revision it was deployed from.
    content_paths adds contents.

    Reads only; changes nothing, and never contacts an inference node: the files are the
    control plane's stored copy of the profile as it was deployed, the operator's file
    replacements included (deploy_profile_file_replacements), which every replica's
    deployment plan is rendered from and every replica added later runs. A stopped
    service answers too. Each file says whether it differs from the catalog profile the
    service was deployed from. Profile files hold no secrets: env files are not part of
    a profile. Refused (404) when no inference service with that id is deployed.
    """
    service = await _require_inference_service(database_session, get_request.inference_service_id)
    object_store = document_object_store_of(request)
    try:
        files = await read_deployed_profile_snapshot(
            object_store, service.deployed_profile_snapshot_digest
        )
    except DeployedProfileSnapshotError as error:
        # A snapshot the service names and object storage lacks is a defect: the 500
        # writes the error report the message names.
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                f"The deploy profile inference service {service.inference_service_id} runs "
                f"cannot be read. {error}"
            ),
        ) from error
    edited = deploy_profile_edited(service)
    catalog_files: dict[str, bytes] | None = None
    # The profile's directory relative to the catalog's root, from the catalog's listing:
    # a profile path is written from the repository's root, which differs from it when
    # the catalog reads a subdirectory. A profile the catalog no longer lists, or a
    # revision whose content is no longer stored, leaves nothing to compare with; so
    # does a catalog whose state could not be built (its failure is reported, and the
    # model list says so).
    marker_path: str | None = None
    if edited and service.model_catalog_id is not None and service.model_catalog_revision_id is not None:
        from control_plane.model_catalog_built_state import model_catalog_built_states

        listed = (
            await model_catalog_built_states.deploy_profiles_of(
                database_session, {service.model_catalog_id}, object_store, skip_failed=True, wait_for_current=False
            )
        ).get((service.model_catalog_id, service.deploy_profile_path))
        marker_path = listed.marker_path if listed is not None else None
    if (
        marker_path is not None
        and service.model_catalog_id is not None
        and service.model_catalog_revision_id is not None
    ):
        catalog_files = (
            await read_catalog_profile_directory(
                object_store,
                service.model_catalog_id,
                service.model_catalog_revision_id,
                posixpath.dirname(marker_path),
            )
            or None
        )

    def differs(path: str, content: bytes) -> bool | None:
        if not edited:
            return False
        if catalog_files is None:
            return None
        return catalog_files.get(path) != content

    wanted = set(get_request.content_paths)
    unknown = sorted(wanted - set(files) - {"*"})
    if unknown:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The running deploy profile holds no file {', '.join(unknown)}. Its files: "
                f"{', '.join(sorted(files))}."
            ),
        )

    def text_of(path: str, content: bytes) -> str | None:
        if "*" not in wanted and path not in wanted:
            return None
        try:
            return content.decode("utf-8")
        except UnicodeDecodeError:
            return None

    return RunningDeployProfileView(
        inference_service_id=service.inference_service_id,
        model_catalog_id=service.model_catalog_id,
        model_catalog_revision_id=service.model_catalog_revision_id,
        deploy_profile_path=service.deploy_profile_path,
        deploy_profile_edited=edited,
        files=[
            RunningDeployProfileFileView(
                relative_path=path,
                size_bytes=len(content),
                sha256=hashlib.sha256(content).hexdigest(),
                content=text_of(path, content),
                language=deploy_profile_file_language(path),
                differs_from_catalog_profile=differs(path, content),
                diff_from_catalog_profile=(
                    _unified_diff(path, catalog_files.get(path), content)
                    if catalog_files is not None and differs(path, content)
                    else None
                ),
            )
            for path, content in sorted(files.items())
        ],
    )


async def _remove_replicas(
    database_session: AsyncSession,
    replicas: list[DesiredInferenceServiceReplicaRow],
    *,
    requested_at: datetime,
) -> None:
    """Mark the replicas removed. One on an inference node that is lost can never
    confirm its stop, so its rows are deleted at once."""
    await request_desired_inference_service_replica_removal(
        database_session,
        [replica.inference_service_replica_id for replica in replicas],
        requested_at,
    )
    database_current_time = await database_session.scalar(select(func.now()))
    if database_current_time is None:
        raise RuntimeError(
            "the database did not answer its own clock (SELECT now()); the undeploy "
            "cannot tell which inference nodes are lost"
        )
    lost_replica_ids: list[str] = []
    status_by_node: dict[uuid.UUID, str] = {}
    for replica in replicas:
        if replica.inference_node_id not in status_by_node:
            connection_status, _last_contact_at, _session = (
                await connection_status_of_inference_node(
                    database_session, replica.inference_node_id, database_current_time
                )
            )
            status_by_node[replica.inference_node_id] = connection_status
        if status_by_node[replica.inference_node_id] == "lost":
            lost_replica_ids.append(replica.inference_service_replica_id)
    await delete_desired_inference_service_replicas(database_session, lost_replica_ids)


async def _undeploy(
    database_session: AsyncSession,
    request: Request,
    authenticated_user: User,
    inference_service: DesiredInferenceServiceRow,
    *,
    route: str,
) -> None:
    """Remove one inference service and its replicas, audited, committed and announced
    to every affected inference node: ``undeploy``, and ``set-replicas`` with an empty
    list."""
    # Read before the service row may go in this transaction.
    inference_service_id = inference_service.inference_service_id
    deploy_profile_path = inference_service.deploy_profile_path
    routing_model_id = inference_service.routing_model_id
    affected_inference_node_ids = await _remove_inference_service(
        database_session, request, authenticated_user, inference_service, route=route
    )
    await database_session.commit()
    logger.info(
        "Inference service undeployed: inference_service_id=%s deploy_profile_path=%s "
        "inference_node_ids=%s; each replica is listed as stopping until its inference "
        "node confirms the stop",
        inference_service_id,
        deploy_profile_path,
        [str(inference_node_id) for inference_node_id in affected_inference_node_ids],
    )
    await _announce_replicas_removed(
        request,
        affected_inference_node_ids,
        undeployed_routing_model_ids=[routing_model_id],
    )


async def _announce_replicas_removed(
    request: Request,
    inference_node_ids: list[uuid.UUID],
    *,
    undeployed_routing_model_ids: list[str | None],
) -> None:
    """Every post-commit step runs, whichever of them fails: one node's announce refusing
    must not cost the other nodes' announces or the undeploy window's suppression record.

    ``undeployed_routing_model_ids`` names the models of the services that lost their last
    replica, and only those: a model that keeps a replica keeps answering, so its outage
    in the next minutes is a real one and must page."""
    await run_post_commit_steps([
        *[
            (
                f"announce the desired state change for {inference_node_id}",
                lambda node_id=inference_node_id: announce_desired_state_change(
                    request, node_id
                ),
            )
            for inference_node_id in inference_node_ids
        ],
        # The undeploy window: the model is gone on purpose, and the smoke
        # outage rule suppresses it for the undeploy lookback instead of
        # paging.
        *[
            (
                "record the undeploy operator action",
                lambda model_id=routing_model_id: record_operator_action(
                    request, ACTION_UNDEPLOY, model_id
                ),
            )
            for routing_model_id in undeployed_routing_model_ids
        ],
    ])


async def _remove_inference_service(
    database_session: AsyncSession,
    request: Request,
    authenticated_user: User,
    inference_service: DesiredInferenceServiceRow,
    *,
    route: str,
) -> list[uuid.UUID]:
    """Remove one inference service and its replicas with the audit record, joining the
    caller's transaction; answer the inference nodes to announce it to. The model weights
    and images stay on the nodes.

    The replicas are marked removed, not deleted: the desired state leaves them out, so
    each inference node stops them at once, and each stays listed as Stopping, with its
    GPU booking, until its node's snapshot no longer contains it. The service row goes
    with its last replica row. A replica whose inference node is lost can never confirm
    its stop, so it goes at once; so does the service when nothing else holds it."""
    replicas = (
        await database_session.scalars(
            select(DesiredInferenceServiceReplicaRow).where(
                DesiredInferenceServiceReplicaRow.inference_service_id
                == inference_service.inference_service_id
            )
        )
    ).all()
    affected_inference_node_ids = sorted(
        {replica.inference_node_id for replica in replicas}, key=str
    )
    # Read before the service row may go in this transaction.
    inference_service_id = inference_service.inference_service_id
    routing_model_id = inference_service.routing_model_id
    replica_ids = sorted(replica.inference_service_replica_id for replica in replicas)
    await _remove_replicas(
        database_session, list(replicas), requested_at=datetime.now(UTC)
    )
    await delete_inference_services_without_replicas(database_session, [inference_service_id])
    # The audit record joins this transaction: the undeploy and its record
    # commit together or not at all.
    undeploy_user_id = await database_session.scalar(
        select(UserRow.user_id).where(UserRow.username == authenticated_user.username)
    )
    await record_audit(
        database_session,
        action="inference-service.undeploy",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": route,
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(authenticated_user),
        client_ip=source_address_of(request),
        routing_model_id=routing_model_id,
        targets=[
            AuditTarget(kind="inference-service", id=str(inference_service_id)),
            *[
                AuditTarget(kind="inference-service-replica", id=replica_id)
                for replica_id in replica_ids
            ],
        ],
        parameters={
            "routing_model_id": routing_model_id,
            "removed_inference_service_replica_ids": replica_ids,
        },
        outcome="succeeded",
    )
    return affected_inference_node_ids


@router.post("/undeploy", status_code=status.HTTP_204_NO_CONTENT, **admin_ui(audited("inference-service.undeploy")))
async def undeploy_inference_service(
    undeploy_request: UndeployInferenceServiceRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> Response:
    """Remove one inference service and every replica it has.

    To remove only some of its replicas, use
    POST /api/v1/inference-services/replicas/undeploy. The model weights and images stay on the node under their retention policy: an
    operator who undeploys a model to try another one should not pay for the download
    twice, and removing them is its own explicit action.
    """
    inference_service = await _require_inference_service(
        database_session, undeploy_request.inference_service_id
    )
    await _undeploy(
        database_session,
        request,
        _authenticated_user,
        inference_service,
        route="/api/v1/inference-services/undeploy",
    )
    return Response(status_code=status.HTTP_204_NO_CONTENT)


async def _repin_newest_env_file_versions(
    database_session: AsyncSession, replica: DesiredInferenceServiceReplicaRow
) -> list[_AttachedEnvFile]:
    """Pin each of the replica's env files at its newest version, in place. The
    filename and the container path stay as the plan was rendered."""
    pins = (
        await database_session.scalars(
            select(DesiredInferenceServiceReplicaPinnedEnvFileRow)
            .where(
                DesiredInferenceServiceReplicaPinnedEnvFileRow.inference_service_replica_id
                == replica.inference_service_replica_id
            )
            .order_by(DesiredInferenceServiceReplicaPinnedEnvFileRow.position)
        )
    ).all()
    newest_versions = await newest_env_file_versions(
        database_session, [pin.env_file_id for pin in pins]
    )
    for pin, newest in zip(pins, newest_versions, strict=True):
        pin.env_file_version_id = newest.env_file_version_id
    return [
        _AttachedEnvFile(pinned=newest, container_path=pin.container_path)
        for pin, newest in zip(pins, newest_versions, strict=True)
    ]


@router.post(
    "/replicas/undeploy",
    status_code=status.HTTP_202_ACCEPTED,
    **admin_ui(audited("inference-service-replica.undeploy")),
)
async def undeploy_inference_service_replicas(
    undeploy_request: InferenceServiceReplicasActionRequest,
    request: Request,
    authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> UndeployInferenceServiceReplicasResponse:
    """Stop and remove the named replicas; every other replica keeps running.

    Answers before they have stopped: each stays listed as STOPPING and holds its GPUs
    until its inference node confirms the stop; follow it with
    POST /api/v1/inference-services/replicas/wait-for-change. A service whose last replica
    is named is undeployed with it (undeployed_inference_service_ids). All or nothing: an
    id that is not deployed refuses the call. A replica already being removed is left as
    it is. The model weights and images stay on the inference nodes.
    """
    route = "/api/v1/inference-services/replicas/undeploy"
    named = await _require_inference_service_replicas(
        database_session, undeploy_request.inference_service_replica_ids
    )
    named_ids = {replica.inference_service_replica_id for replica in named}
    inference_service_ids = list(dict.fromkeys(replica.inference_service_id for replica in named))
    # Locked, in one order for every caller: two calls that each remove one of a
    # service's last two replicas run one after the other, so the second one sees that it
    # removes the last.
    inference_services = (
        await database_session.scalars(
            select(DesiredInferenceServiceRow)
            .where(DesiredInferenceServiceRow.inference_service_id.in_(inference_service_ids))
            .order_by(DesiredInferenceServiceRow.inference_service_id)
            .with_for_update()
        )
    ).all()
    requested_at = datetime.now(UTC)
    removed_ids: list[str] = []
    undeployed_inference_service_ids: list[str] = []
    undeployed_routing_model_ids: list[str | None] = []
    affected: set[uuid.UUID] = set()
    for inference_service in inference_services:
        inference_service_id = inference_service.inference_service_id
        routing_model_id = inference_service.routing_model_id
        wanted = (
            await database_session.scalars(
                select(DesiredInferenceServiceReplicaRow)
                .where(
                    DesiredInferenceServiceReplicaRow.inference_service_id == inference_service_id,
                    DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
                )
                .order_by(
                    DesiredInferenceServiceReplicaRow.requested_at,
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                )
                .execution_options(populate_existing=True)
            )
        ).all()
        leaving = [
            replica for replica in wanted if replica.inference_service_replica_id in named_ids
        ]
        if not leaving:
            continue
        removed_ids.extend(replica.inference_service_replica_id for replica in leaving)
        if len(leaving) == len(wanted):
            affected.update(
                await _remove_inference_service(
                    database_session, request, authenticated_user, inference_service, route=route
                )
            )
            undeployed_inference_service_ids.append(inference_service_id)
            undeployed_routing_model_ids.append(routing_model_id)
            continue
        affected.update(replica.inference_node_id for replica in leaving)
        for replica in leaving:
            await _record_replica_action(
                database_session,
                request,
                authenticated_user,
                replica,
                action="inference-service-replica.undeploy",
                route=route,
                routing_model_id=routing_model_id,
                parameters={},
            )
        await _remove_replicas(database_session, leaving, requested_at=requested_at)
    await database_session.commit()
    logger.info(
        "Inference service replicas undeployed: inference_service_replica_ids=%s "
        "undeployed_inference_service_ids=%s; each replica is listed as stopping until "
        "its inference node confirms the stop",
        removed_ids,
        undeployed_inference_service_ids,
    )
    await _announce_replicas_removed(
        request,
        sorted(affected, key=str),
        undeployed_routing_model_ids=undeployed_routing_model_ids,
    )
    return UndeployInferenceServiceReplicasResponse(
        inference_services=await _overviews_of_services(
            database_session, request, inference_service_ids
        ),
        removed_inference_service_replica_ids=removed_ids,
        undeployed_inference_service_ids=undeployed_inference_service_ids,
    )


async def _record_replica_action(
    database_session: AsyncSession,
    request: Request,
    authenticated_user: User,
    replica: DesiredInferenceServiceReplicaRow,
    *,
    action: str,
    route: str,
    routing_model_id: str | None,
    parameters: dict[str, object],
) -> None:
    """The audit record of a command on one replica. A command on several writes one
    record each, so every replica's record names its own inference node."""
    await record_audit(
        database_session,
        action=action,
        trigger=AuditTrigger(
            kind="api",
            context={"method": "POST", "route": route, "request_id": str(uuid.uuid4())},
        ),
        actor=UserActor.of(authenticated_user),
        client_ip=source_address_of(request),
        inference_node_id=replica.inference_node_id,
        routing_model_id=routing_model_id,
        targets=[
            AuditTarget(kind="inference-service", id=replica.inference_service_id),
            AuditTarget(
                kind="inference-service-replica", id=replica.inference_service_replica_id
            ),
            AuditTarget(kind="inference-node", id=str(replica.inference_node_id)),
        ],
        parameters={"routing_model_id": routing_model_id, **parameters},
        outcome="succeeded",
    )


@router.post(
    "/replicas/restart",
    status_code=status.HTTP_202_ACCEPTED,
    **admin_ui(audited("inference-service-replica.restart")),
)
async def restart_inference_service_replicas(
    restart_request: InferenceServiceReplicasActionRequest,
    request: Request,
    authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceServiceReplicasActionResponse:
    """Stop the named replicas and start them again under the same ids, all at the same
    time; every other replica keeps running.

    A model whose every replica is named answers nothing until one has loaded again. All
    or nothing: an id that is not deployed, or is being removed, refuses the call. Every
    call restarts. A restart also takes the newest version of each attached env file,
    which is how a replica behind on an env file catches up.
    """
    replicas = await _require_wanted_inference_service_replicas(
        database_session, restart_request.inference_service_replica_ids
    )
    restarted_at = datetime.now(UTC)
    routing_model_id_by_service: dict[str, str | None] = {}
    for replica in replicas:
        repinned_env_files = await _repin_newest_env_file_versions(database_session, replica)
        # A new stamp changes the replica's spec, which is what makes the replica a
        # replacement of itself on its node.
        replica.restarted_at = restarted_at
        if replica.inference_service_id not in routing_model_id_by_service:
            inference_service = await _require_inference_service(
                database_session, replica.inference_service_id
            )
            routing_model_id_by_service[replica.inference_service_id] = (
                inference_service.routing_model_id
            )
        # The audit records join this transaction: the restarts and their records
        # commit together or not at all.
        pinned_env_files = _pinned_env_files_for_audit(repinned_env_files)
        await _record_replica_action(
            database_session,
            request,
            authenticated_user,
            replica,
            action="inference-service-replica.restart",
            route="/api/v1/inference-services/replicas/restart",
            routing_model_id=routing_model_id_by_service[replica.inference_service_id],
            parameters={
                "restarted_at": restarted_at.isoformat(),
                "pinned_env_files": pinned_env_files,
            },
        )
        logger.info(
            "Inference service replica restart requested: inference_service_replica_id=%s "
            "inference_node_id=%s restarted_at=%s pinned_env_files=%s",
            replica.inference_service_replica_id,
            replica.inference_node_id,
            restarted_at.isoformat(),
            pinned_env_files,
        )
    inference_node_ids = sorted({replica.inference_node_id for replica in replicas}, key=str)
    await database_session.commit()
    await run_post_commit_steps([
        *[
            (
                f"announce the desired state change for {inference_node_id}",
                lambda node_id=inference_node_id: announce_desired_state_change(
                    request, node_id
                ),
            )
            for inference_node_id in inference_node_ids
        ],
        # The restart window: the replica stops, drains, and starts under the
        # same id, minutes of loading weights; the model test request rule suppresses
        # the model for the restart lookback.
        *[
            (
                "record the restart operator action",
                lambda model_id=routing_model_id: record_operator_action(
                    request, ACTION_RESTART, model_id
                ),
            )
            for routing_model_id in dict.fromkeys(routing_model_id_by_service.values())
        ],
    ])
    return InferenceServiceReplicasActionResponse(
        inference_services=await _overviews_of_services(
            database_session, request, list(routing_model_id_by_service)
        )
    )


@router.post(
    "/replicas/retry", status_code=status.HTTP_202_ACCEPTED, **admin_ui())
async def retry_inference_service_replicas(
    retry_request: InferenceServiceReplicasActionRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceServiceReplicasActionResponse:
    """Have the inference nodes of the named FAILED replicas attempt them again.

    A running replica may be named and keeps running. An inference node checks all its
    replicas, so another failed one on the same node is attempted too. All or nothing: an
    id that is not deployed, or is being removed, refuses the call.
    """
    replicas = await _require_wanted_inference_service_replicas(
        database_session, retry_request.inference_service_replica_ids
    )
    inference_service_ids = list(
        dict.fromkeys(replica.inference_service_id for replica in replicas)
    )
    inference_node_ids = sorted({replica.inference_node_id for replica in replicas}, key=str)
    logger.info(
        "Inference service replica retry requested: inference_service_replica_ids=%s "
        "inference_node_ids=%s",
        [replica.inference_service_replica_id for replica in replicas],
        [str(inference_node_id) for inference_node_id in inference_node_ids],
    )
    # Not post-commit steps: nothing is committed here, so a retry that cannot be
    # announced did not happen, and the operator is told.
    for inference_node_id in inference_node_ids:
        await announce_desired_state_change(request, inference_node_id, force_new_revision=True)
    return InferenceServiceReplicasActionResponse(
        inference_services=await _overviews_of_services(
            database_session, request, inference_service_ids
        )
    )


# ======================================================================
# Live logs: console log follows (docs/proposals/console-log-follow.md)
# ======================================================================


class FollowInferenceServiceReplicaOutputRequest(BaseModel):
    model_config = _STRICT

    inference_service_replica_id: str = Field(
        description=(
            "The id of the inference service replica whose live logs to open: the "
            "inference_service_replica_id of an entry in the replicas of an inference "
            "service from GET /api/v1/inference-services/list."
        ),
    )


class ConsoleLogFollowRequest(BaseModel):
    """Names one console log follow for a renew or a stop."""

    model_config = _STRICT

    console_log_stream_id: uuid.UUID = Field(
        strict=False,
        description=(
            "The id of the open live logs, as answered by "
            "POST /api/v1/inference-services/replicas/follow-output."
        ),
    )


class ConsoleLogFollowLease(BaseModel):
    model_config = _STRICT

    console_log_stream_id: uuid.UUID
    follow_until: datetime


class ConsoleLogFollowStopped(BaseModel):
    model_config = _STRICT

    console_log_stream_id: uuid.UUID
    stopped_at: datetime


_FOLLOW_NOT_CONNECTED = (
    "The inference node is not connected to the control plane; live logs are available "
    "once it reconnects. Check under Servers that the node shows as connected, then open "
    "the live logs again."
)


_FOLLOW_ENDED = (
    "These live logs have ended. Open Live logs again to keep following the model."
)
def _follow_not_found(console_log_stream_id: uuid.UUID) -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_404_NOT_FOUND,
        detail=(
            f"There are no live logs {console_log_stream_id} to continue: they ended more "
            "than an hour ago or were never opened. Open the live logs from the "
            "inference service's replica again."
        ),
    )


def _require_follow_owner(follow: ConsoleLogFollow, user: User) -> None:
    if follow.requested_by_user_id != user.user_id and not holds_permission(
        user, Permission.INFERENCE_NODE_LOGS_WRITE
    ):
        raise HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail=(
                "These live logs were opened by another user, and only that user or an "
                f"account with the permission {Permission.INFERENCE_NODE_LOGS_WRITE.value} "
                "(the Administrator role) can keep them open or close them. Open your own "
                "live logs from the inference service's replica."
            ),
        )


async def _announce_console_log_follow_change(
    request: Request, follow: ConsoleLogFollow
) -> None:
    """Send the node what the row says, if this instance holds its stream, and tell the
    other instances: the one holding the stream re-reads the row and sends it."""
    inference_management_service = getattr(
        request.app.state, "inference_management_service", None
    )

    async def send_locally() -> None:
        if inference_management_service is not None and (
            inference_management_service.has_connected_stream(follow.inference_node_id)
        ):
            inference_management_service.send_console_log_follow(
                follow, now=datetime.now(UTC)
            )

    async def publish_the_hint() -> None:
        await request.app.state.control_plane_notification_bus.publish_inference_node_state_changed(
            event_type=INFERENCE_NODE_CONSOLE_LOG_FOLLOW_CHANGED,
            inference_node_id=follow.inference_node_id,
            console_log_stream_id=follow.console_log_stream_id,
        )

    await run_post_commit_steps([
        ("send the console log follow to the inference node locally", send_locally),
        ("publish the console log follow change on the notification bus", publish_the_hint),
    ])


@router.post("/replicas/follow-output", **admin_ui())
async def follow_inference_service_replica_output(
    follow_request: FollowInferenceServiceReplicaOutputRequest,
    request: Request,
    authenticated_user: User = Depends(require_permission(Permission.INFERENCE_NODE_LOGS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ConsoleLogFollowLease:
    """Open a replica's live logs: mint the followed console log stream's id, record the
    follow, and have the inference node start streaming it.

    The browser subscribes to the ``console_log_stream`` channel for the answered id and
    renews the lease every 30 seconds while the logs are open. To read what the replica
    printed once, without following it, use POST /api/v1/logs/read with `log`
    {inference_service_replica_id}.
    """
    replica = await database_session.get(
        DesiredInferenceServiceReplicaRow, follow_request.inference_service_replica_id
    )
    if replica is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"Inference service replica {follow_request.inference_service_replica_id} "
                "is not deployed, so it has no live logs. Refresh the Inference services "
                "page to see the replicas that are deployed now."
            ),
        )
    # The database's own clock, as every other connection verdict reads it: session
    # leases are written in it, so no instance's clock skew can misjudge them.
    database_current_time = await database_session.scalar(select(func.now()))
    if database_current_time is None:
        raise RuntimeError(
            "the database did not answer its own clock (SELECT now()); the inference "
            "node's connection cannot be judged"
        )
    connection_status, _last_contact_at, _active_session = (
        await connection_status_of_inference_node(
            database_session, replica.inference_node_id, database_current_time
        )
    )
    if connection_status != "connected":
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=_FOLLOW_NOT_CONNECTED)
    now = datetime.now(UTC)
    # Bounded housekeeping on the one path that grows the table: rows an hour past
    # their end go before a new one arrives, so no periodic task is needed.
    await prune_console_log_follows(database_session, now=now)
    follow = await insert_console_log_follow(
        database_session,
        console_log_stream_id=uuid.uuid4(),
        inference_node_id=replica.inference_node_id,
        inference_service_replica_id=replica.inference_service_replica_id,
        requested_by_user_id=authenticated_user.user_id,
        now=now,
    )
    await database_session.commit()
    logger.info(
        "Live logs opened: console_log_stream_id=%s inference_service_replica_id=%s "
        "inference_node_id=%s requested_by=%s follow_until=%s",
        follow.console_log_stream_id,
        follow.inference_service_replica_id,
        follow.inference_node_id,
        authenticated_user.username,
        follow.follow_until.isoformat(),
    )
    await _announce_console_log_follow_change(request, follow)
    return ConsoleLogFollowLease(
        console_log_stream_id=follow.console_log_stream_id,
        follow_until=follow.follow_until,
    )


@router.post("/replicas/renew-output-follow", **admin_ui())
async def renew_inference_service_replica_output_follow(
    renew_request: ConsoleLogFollowRequest,
    request: Request,
    authenticated_user: User = Depends(require_permission(Permission.INFERENCE_NODE_LOGS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ConsoleLogFollowLease:
    """Keep open live logs open for another 90 seconds.

    Extends the lease of live logs opened by
    POST /api/v1/inference-services/replicas/follow-output, which answers the
    console log stream id; call it about every 30 seconds while the logs are watched.
    Refused (404) when the live logs are unknown or ended over an hour ago, (403) when
    another user opened them and the caller is not an administrator, and (409) when they
    have already ended. Every renewal sends the request to the inference node again, so
    a request the node did not receive is delivered by the next renewal.
    """
    follow = await get_console_log_follow(
        database_session, renew_request.console_log_stream_id
    )
    if follow is None:
        raise _follow_not_found(renew_request.console_log_stream_id)
    _require_follow_owner(follow, authenticated_user)
    now = datetime.now(UTC)
    if not follow.is_live(now):
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=_FOLLOW_ENDED)
    if not await renew_console_log_follow(
        database_session, renew_request.console_log_stream_id, now=now
    ):
        # Stopped or expired between the read and the update, on another request.
        await database_session.rollback()
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=_FOLLOW_ENDED)
    await database_session.commit()
    renewed = await get_console_log_follow(
        database_session, renew_request.console_log_stream_id
    )
    if renewed is None:
        raise _follow_not_found(renew_request.console_log_stream_id)
    await _announce_console_log_follow_change(request, renewed)
    return ConsoleLogFollowLease(
        console_log_stream_id=renewed.console_log_stream_id,
        follow_until=renewed.follow_until,
    )


@router.post("/replicas/stop-output-follow", **admin_ui())
async def stop_inference_service_replica_output_follow(
    stop_request: ConsoleLogFollowRequest,
    request: Request,
    authenticated_user: User = Depends(require_permission(Permission.INFERENCE_NODE_LOGS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ConsoleLogFollowStopped:
    """Close live logs. Idempotent: closing closed live logs answers when they closed."""
    follow = await get_console_log_follow(
        database_session, stop_request.console_log_stream_id
    )
    if follow is None:
        raise _follow_not_found(stop_request.console_log_stream_id)
    _require_follow_owner(follow, authenticated_user)
    stopped_now = await stop_console_log_follow(
        database_session, stop_request.console_log_stream_id, now=datetime.now(UTC)
    )
    await database_session.commit()
    stopped = await get_console_log_follow(
        database_session, stop_request.console_log_stream_id
    )
    if stopped is None or stopped.stopped_at is None:
        raise _follow_not_found(stop_request.console_log_stream_id)
    if stopped_now:
        logger.info(
            "Live logs closed: console_log_stream_id=%s inference_node_id=%s by=%s",
            stopped.console_log_stream_id,
            stopped.inference_node_id,
            authenticated_user.username,
        )
        await _announce_console_log_follow_change(request, stopped)
    return ConsoleLogFollowStopped(
        console_log_stream_id=stopped.console_log_stream_id,
        stopped_at=stopped.stopped_at,
    )
