"""Model artifacts per inference node: REST routes and the Socket.IO payload shape.

A deploy profile's model artifacts are its model weights and its model images. One set
of strict Pydantic models serves both the REST routes and the
``model_artifact_inventory`` Socket.IO channel so the browser sees one shape.
"""

import asyncio
import logging
import uuid
from collections import Counter
from typing import Annotated, Any
from datetime import UTC, datetime

from fastapi import APIRouter, Depends, HTTPException, Query, Request, Response, status
from pydantic import BaseModel, ConfigDict, Field, model_validator
from sqlalchemy import delete, or_, select
from sqlalchemy.ext.asyncio import AsyncSession

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.agent_reads import replaced_for_agents, shared_with_agents
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.catalog import (
    DeployProfileArtifacts,
    DeployProfileError,
    DeployProfileNotFoundError,
    DeployProfileReference,
    CatalogModelImage,
    load_deploy_profile_artifacts,
)
from control_plane.database import end_transaction_before_waiting, get_session
from control_plane.desired_state import (
    UnknownInferenceNodeError,
    UnreadableDesiredEntry,
    report_unreadable_desired_entry,
)
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import ExpectedWaitRefusal
from control_plane.inference_node_requests import InferenceNodeDidNotAccept, InferenceNodeDidNotAnswer
from control_plane.document_object_store import (
    DocumentObjectStore,
    document_object_store_of,
)
from control_plane.inference_nodes import (
    InferenceNodeAdministrativeState,
    InferenceNodeResponse,
    read_inference_nodes,
)
from control_plane.inference_service_artifact_references import (
    ReferencingInferenceServiceReplica,
    replicas_referencing_model_image,
    replicas_referencing_model_weight_directory,
)
from control_plane.model_artifact_groups import (
    ArtifactUsage,
    DeployProfileArtifactGroup,
    read_expected_deploy_profile_artifacts,
    read_model_artifact_groupings,
)
from control_plane.model_artifact_states import (
    RESOURCE_PHASE_READY,
    ArtifactTransferFacts,
    DeployProfileDownloadStatus,
    ModelArtifactDisplayState,
    ProfileArtifactsOnNode,
    deploy_profile_download_statuses,
    describe_model_artifact,
    transfer_eta_seconds,
)
from control_plane.model_weight_providers import (
    ModelWeightDisplay,
    ModelWeightSourceModel,
    model_weight_display,
    model_weights_cache_key_for,
    model_weight_source_columns,
    model_weight_source_from_columns,
    provider_names,
)
from control_plane.post_commit import run_post_commit_steps
from control_plane.gpu_memory_allocation import gib_words
from control_plane.software_updates.compatibility import release_of_build
from control_plane.software_updates.release_version import ReleaseVersion
from control_plane.image_registry_sizes import (
    ImageRegistryOffer,
    image_download_bytes,
    image_registry_client_of,
    image_registry_offer,
)
from control_plane.outbound_http import AsyncHttpClient
from control_plane.models import (
    DesiredInferenceNodeModelImageRequestRow,
    DesiredInferenceNodeModelImageRow,
    DesiredInferenceNodeCachedFileSetProfileRequestRow,
    DesiredInferenceNodeCachedFileSetRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    InferenceNodeRow,
    ObservedInferenceNodeModelImageRow,
    ObservedInferenceNodeCachedFileSetRow,
    UserRow,
)
from control_plane.notifications import INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED
from control_plane.observed_progress import (
    InferenceNodeObservedProgressCache,
    TransferProgressSnapshot,
)
from control_plane.schemas import User
from control_plane.wait_for_change import (
    Progress,
    StateNow,
    WaitedState,
    WaitForChangeRequest,
    wait_for_change,
)
from control_plane.admin_ui import admin_ui

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/inference-nodes", tags=["model artifacts"])

DEFAULT_RETENTION_POLICY = pb.RetentionPolicy.Name(pb.RETENTION_POLICY_RETAIN)
#: The content kind of a cached file set an inference engine loads (desired_inference_node_cached_file_sets.content_kind).
MODEL_WEIGHTS_CONTENT_KIND = "model-weights"
#: The content kind of a cached file set a benchmark load generator reads.
BENCHMARKS_CONTENT_KIND = "benchmarks"


class StorageInventoryEntry(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    kind: str
    storage_id: str
    capacity_bytes: int
    used_bytes: int
    available_bytes: int
    writable: bool
    error: ErrorDetailView | None
    #: The filesystem's device, as the node's filesystems name it; None when the node did
    #: not trace it (a release before it, or a failed trace).
    device: str | None = None


class ModelWeightStatus(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    # Identity and directory name on the node, derived by its provider.
    model_weights_cache_key: str
    # A provider directory name (control_plane.model_weight_providers).
    provider: str
    retention_policy: str
    requested_at: datetime
    # Observed directory phase (ResourcePhase enum name); None until the node reports.
    phase: str | None
    size_bytes: int | None
    # The part of size_bytes no other cached file set on the node shares: what removing
    # it alone frees, as the node last measured it. Removing several sets that share
    # files with each other frees at least the sum of theirs. None when the node did not
    # report it.
    unshared_size_bytes: int | None
    error: ErrorDetailView | None
    observed_at: datetime | None
    # When a replica that mounted it was last released on the node, as the node
    # reports it. None: none has been since the node records it, or the node is of an
    # earlier release. A replica using it now is in ``usage``.
    last_used_at: datetime | None
    # How people see the weight: the organization that publishes it, a short title for
    # lists, and the facts its model weights cache key encodes (repository, commit, file
    # selection, the key itself) for a details view.
    display: ModelWeightDisplay
    # The deploy profiles and inference services this weight belongs to, and whether it
    # can be removed now.
    usage: ArtifactUsage
    # The ids of its transfers in ``transfers_by_id``, oldest update first; the last is
    # the one its state follows.
    transfer_ids: list[str]
    # When an operator paused its download; None while it is not paused. Resume it to
    # continue from what the node kept.
    paused_at: datetime | None = None
    # What the page shows for its download, decided here.
    display_state: ModelArtifactDisplayState


class ModelImageStatus(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    # Identity: the tagged image reference without its digest, "<repository>:<tag>".
    model_image_id: str
    image_reference: str
    # "sha256:<64 hex>" the node pulls and verifies against; None for an image named by
    # its tag only, which the node resolves (its resolved digest is `digest` below).
    expected_digest: str | None
    retention_policy: str
    requested_at: datetime
    # Observed image phase (ResourcePhase enum name); None until the node reports.
    phase: str | None
    # Digest the node observed after pulling; None until it reports one.
    digest: str | None
    size_bytes: int | None
    error: ErrorDetailView | None
    observed_at: datetime | None
    # When a replica that ran it was last released on the node, as the node reports
    # it. None: none has been since the node records it, or the node is of an earlier
    # release. A replica using it now is in ``usage``.
    last_used_at: datetime | None
    # The deploy profiles and inference services this image belongs to, and whether it
    # can be removed now.
    usage: ArtifactUsage
    # The ids of its transfers in ``transfers_by_id``, oldest update first; the last is
    # the one its state follows.
    transfer_ids: list[str]
    # When an operator paused its download; None while it is not paused. Resume it to
    # continue from what the node kept.
    paused_at: datetime | None = None
    # What the page shows for its download, decided here.
    display_state: ModelArtifactDisplayState


class TransferStatus(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    transfer_id: str
    resource_id: str
    resource_kind: str
    phase: str
    completed_bytes: int
    total_bytes: int
    progress_percent: int
    bytes_per_second: int
    status_message: str
    error: ErrorDetailView | None
    started_at: datetime | None
    updated_at: datetime
    # When the inference node starts the next attempt of a download waiting
    # out its retry backoff; None in every other phase.
    next_retry_at: datetime | None = None
    # Seconds until the transfer finishes at its current throughput; None when the
    # throughput or the total is unknown.
    eta_seconds: int | None = None


class ReadyToDeployDeployProfile(BaseModel):
    """One deploy profile whose downloads are all on an inference node, not deployed
    there: what the node offers for a deploy that needs no download."""

    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    deploy_profile_path: str
    # The name and the line under it, as the profile's card shows them (the marker's
    # display.name and display.subtitle); None when the catalog carries none, and the
    # page shows the id.
    deploy_profile_display_name: str | None
    deploy_profile_display_subtitle: str | None


class BenchmarkFileSetStatus(BaseModel):
    """One cached file set of content kind benchmarks on an inference node: files a
    benchmark load generator reads, such as rendered page images. Downloaded and kept
    like model weights, listed apart from them."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # Identity and directory name on the node, derived by its provider.
    cache_key: str
    # A provider directory name (control_plane.model_weight_providers).
    provider: str
    retention_policy: str
    requested_at: datetime
    # Observed phase (ResourcePhase enum name); None until the node reports.
    phase: str | None
    # The bytes on the node's disk now: while it downloads, what has arrived.
    size_bytes: int | None
    error: ErrorDetailView | None
    observed_at: datetime | None
    # The ids of its transfers in ``transfers_by_id``, oldest update first; the last is
    # the one its state follows.
    transfer_ids: list[str]
    # When an operator paused its download; None while it is not paused. Resume it to
    # continue from what the node kept.
    paused_at: datetime | None = None
    # What the page shows for its download, decided here.
    display_state: ModelArtifactDisplayState
    # No deploy profile or inference service uses benchmark files: a set is removed or
    # retried like any cached file set, and a benchmark that needs it requests it again.
    usage: ArtifactUsage


class InferenceNodeModelArtifactInventory(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    inference_node_id: str
    display_name: str
    connection_status: str
    # The newest desired state revision the node reports it applied: a retry's
    # desired_state_revision reaching it means the node acted on the retry.
    applied_desired_state_revision: int
    storage: list[StorageInventoryEntry]
    # The cached file sets of content kind model weights, keyed by
    # "<provider>/<model_weights_cache_key>".
    model_weights_by_id: dict[str, ModelWeightStatus]
    # The cached file sets of content kind benchmarks, keyed by "<provider>/<cache_key>",
    # in the order the page lists them in benchmark_file_set_keys.
    benchmark_file_sets_by_id: dict[str, BenchmarkFileSetStatus]
    benchmark_file_set_keys: list[str]
    # Keyed by model_image_id.
    model_images_by_id: dict[str, ModelImageStatus]
    transfers_by_id: dict[str, TransferStatus]
    # Every artifact of the node once, in the order a flat list shows them: weights by
    # id then provider, images by reference. The page lists the node's artifacts this
    # way, by kind; the groups below are the same artifacts by deploy profile.
    model_weight_keys: list[str]
    model_image_ids: list[str]
    # The node's artifacts by the deploy profile they belong to, in the order the page
    # lists them. An artifact belonging to several profiles is in each of their groups.
    deploy_profile_groups: list[DeployProfileArtifactGroup]
    # The artifacts no deploy profile is recorded for, in the order the page lists them.
    unlinked_model_weight_keys: list[str]
    unlinked_model_image_ids: list[str]
    # The deploy profiles ready to deploy here without downloading anything: every
    # weight and image the catalog lists for the profile is downloaded on this node,
    # and no inference service deployed from it runs a replica here. In the groups'
    # order. A profile its catalog no longer lists is never one: nothing says what it
    # would need, and it cannot be deployed.
    ready_to_deploy_deploy_profiles: list[ReadyToDeployDeployProfile]


class _RemovalFields(BaseModel):
    """What every removal answers: the space the deletion is expected to free, and the
    revision that carries it. The node deletes the files when it applies that revision,
    not before this answer."""

    model_config = ConfigDict(extra="forbid", strict=True)

    expected_freed_bytes: int | None = Field(
        description=(
            "What the node's disk is expected to regain once it deletes it, as the node "
            "last reported: for a cached file set, its bytes no other set shares (files it "
            "shares with another set stay on disk), or its whole size from a node that does "
            "not report the shared part. Null when the node never reported a size (it "
            "never finished the download, or never received it)."
        )
    )
    desired_state_revision: int = Field(
        description=(
            "The desired state revision without it. The node has deleted it once its "
            "applied_desired_state_revision (GET /api/v1/inference-nodes/list) reaches this "
            "number; a disconnected node applies it when it reconnects."
        )
    )


class CachedFileSetRemovalResponse(_RemovalFields):
    """What was removed, named as the request named it: a cached file set that left the
    node's desired state (the node deletes its files at desired_state_revision), or a
    directory the node did not track, which the node deleted before this answer."""

    provider: str | None
    cache_key: str | None
    untracked_directory_name: str | None = Field(
        description=(
            "Set when the removal was a directory the node did not track: the node deleted "
            "it during this call, for good; nothing downloads it again."
        )
    )
    desired_state_revision: int | None = Field(  # type: ignore[assignment]
        description=(
            "The desired state revision without the cached file set. The node has deleted it "
            "once its applied_desired_state_revision (GET /api/v1/inference-nodes/list) "
            "reaches this number; a disconnected node applies it when it reconnects. Null "
            "for an untracked directory: it was never in the desired state."
        )
    )


class ModelImageRemovalResponse(_RemovalFields):
    """The model image that left the node's desired state; the node deletes it at
    desired_state_revision. With dry_run: what would leave."""

    model_image_id: str
    dry_run: bool
    desired_state_revision: int | None = Field(  # type: ignore[assignment]
        description=(
            "The desired state revision without the image. The node has deleted it once its "
            "applied_desired_state_revision reaches this number. null with dry_run: nothing "
            "was removed."
        )
    )
    source_check: ImageRegistryOffer | None = Field(
        description=(
            "dry_run only: the registry, asked now for what a node would pull. not-found: "
            "gone there, removing it may be final; not-checked: detail says why. null: not asked."
        )
    )


class ModelArtifactRetryResponse(BaseModel):
    """What a retry did: the revision that carries it, and the node's artifacts with
    the retried one marked requested again until the node reports on that revision."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # The desired state revision built for the retry. The node acted on it once
    # inference_node_model_artifacts.applied_desired_state_revision (the node's own
    # report, read again with GET /api/v1/inference-nodes/model-artifacts/list) reaches
    # this number; until then the retried artifact shows "Retry requested".
    desired_state_revision: int
    inference_node_model_artifacts: InferenceNodeModelArtifactInventory


class ModelArtifactPauseResponse(BaseModel):
    """What a pause or a resume did: the revision that carries it (or the one already
    live, when the download was paused or running as asked), and the node's artifacts."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # The desired state revision that carries the pause or the resume. The node acted on
    # it once inference_node_model_artifacts.applied_desired_state_revision (read again
    # with GET /api/v1/inference-nodes/model-artifacts/list) reaches this number; until
    # then a paused download shows "Pausing".
    desired_state_revision: int
    # Whether this call changed anything: False when the download was already paused
    # (a pause) or not paused (a resume), and nothing was sent.
    changed: bool
    inference_node_model_artifacts: InferenceNodeModelArtifactInventory


class ModelArtifactInventorySnapshot(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    generated_at: datetime
    inference_nodes_by_id: dict[str, InferenceNodeModelArtifactInventory]
    # Where each deploy profile's downloads stand across every inference node; a
    # profile with nothing on any node is absent.
    deploy_profile_download_statuses: list[DeployProfileDownloadStatus]


class InferenceNodeRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    # JSON has no UUID scalar, so permit canonical UUID strings for this field only.
    inference_node_id: uuid.UUID = Field(
        strict=False,
        description=(
            "The inference node to act on, as a UUID string; the inference node ids come "
            "from GET /api/v1/inference-nodes/list."
        ),
    )


class ModelArtifactDownloadRequest(InferenceNodeRequest):
    """Request every model artifact (weights and images) of one deploy profile."""

    # A deploy profile path is unique only within its catalog, so the pair names it.
    model_catalog_id: str = Field(
        min_length=1,
        max_length=64,
        description=(
            "The model catalog the deploy profile belongs to: each deploy profile in "
            "GET /api/v1/model-catalog/deploy-profiles/list names it."
        ),
    )
    deploy_profile_path: str = Field(
        description=(
            "The deploy profile whose model weights and model images are downloaded to the "
            "inference node, by its directory's path from the repository's root; it is unique "
            "only within its model catalog. The deploy profile paths come from GET "
            "/api/v1/model-catalog/deploy-profiles/list."
        )
    )


class DeployProfileArtifactsRemoveRequest(InferenceNodeRequest):
    """Remove one deploy profile's downloads from one inference node."""

    # A deploy profile path is unique only within its catalog, so the pair names it.
    model_catalog_id: str = Field(
        description=(
            "The model catalog the deploy profile belongs to. The deploy profile groups of "
            "GET /api/v1/inference-nodes/model-artifacts/list name the model catalog id of "
            "each deploy profile with downloads on the inference node."
        )
    )
    deploy_profile_path: str = Field(
        description=(
            "The deploy profile whose downloads are removed from the inference node; it is "
            "unique only within its model catalog. The deploy profile groups of "
            "GET /api/v1/inference-nodes/model-artifacts/list name it."
        )
    )


class DeployProfileArtifactsRemoveResponse(BaseModel):
    """What removing a deploy profile's downloads did on the node."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # Removed from the node: no other deploy profile needed them.
    removed_model_weight_keys: list[str]
    removed_model_image_ids: list[str]
    # Kept, because another deploy profile on the node needs them too; they are no
    # longer this profile's.
    kept_model_weight_keys: list[str]
    kept_model_image_ids: list[str]


class CachedFileSetActionRequest(InferenceNodeRequest):
    """One cached file set on one inference node, of any content kind: model weights or
    benchmark files."""

    provider: str = Field(
        # The vocabulary in the schema, so a caller reads the values it takes; the route
        # still answers an unknown provider with its own sentence.
        json_schema_extra={"enum": list(provider_names())},
        description=(
            "Where the cached file set is downloaded from: \"onprem-ai\" for OnPrem AI "
            "model storage, \"huggingface\" for Hugging Face. It is the provider field of "
            "the set in GET /api/v1/inference-nodes/model-artifacts/list (a model weight or "
            "a benchmark file set)."
        )
    )
    cache_key: str = Field(
        description=(
            "The set's cache key: the name the control plane computes from its source, the "
            "same on every inference node, and the directory name of its files, such as "
            "\"Qwen--Qwen3-8B--commit-9c2e5a1\". It is the model_weights_cache_key of a "
            "model weight, or the cache_key of a benchmark file set, in "
            "GET /api/v1/inference-nodes/model-artifacts/list."
        )
    )


class CachedFileSetRemoveRequest(InferenceNodeRequest):
    """One cached file set on one inference node to remove, or one directory in its
    cached fileset directory that the node does not track."""

    provider: str | None = Field(
        default=None,
        json_schema_extra={"enum": [*provider_names(), None]},
        description=(
            "The provider directory: \"onprem-ai\" or \"huggingface\", as the set or the "
            "untracked directory names it. Null only for an untracked directory outside every "
            "provider directory."
        ),
    )
    cache_key: str | None = Field(
        default=None,
        min_length=1,
        max_length=255,
        description=(
            "A cached file set: its cache key, as GET /api/v1/inference-nodes/model-artifacts/list "
            "names it. It leaves the node's desired state; a deploy or benchmark that needs it "
            "downloads it again."
        ),
    )
    untracked_directory_name: str | None = Field(
        default=None,
        min_length=1,
        max_length=255,
        description=(
            "A directory the node does not track (copied in by hand, kept from an earlier "
            "installation), as kept_untracked_cached_fileset_directories of "
            "POST /api/v1/disk-usage/prune names it. The node deletes it during the call, for "
            "good: nothing downloads it again, so name only one the operator agreed to."
        ),
    )

    @model_validator(mode="after")
    def _names_one_thing(self) -> "CachedFileSetRemoveRequest":
        if (self.cache_key is None) == (self.untracked_directory_name is None):
            raise ValueError("name exactly one of cache_key and untracked_directory_name")
        if self.cache_key is not None and self.provider is None:
            raise ValueError("a cached file set needs its provider")
        return self


class ModelImageActionRequest(InferenceNodeRequest):
    model_image_id: str = Field(
        description=(
            "The model image on the inference node: its tagged image reference without the "
            "digest, \"<repository>:<tag>\". It is a key of model_images_by_id in "
            "GET /api/v1/inference-nodes/model-artifacts/list."
        )
    )


class ModelImageRemoveRequest(ModelImageActionRequest):
    dry_run: bool = Field(
        default=False,
        description="true: remove nothing, answer what a real call would and source_check.",
    )


def _error_status(error: dict | None) -> ErrorDetailView | None:
    return ErrorDetailView.model_validate(error) if error is not None else None


def model_weight_inventory_key(provider: str, model_weights_cache_key: str) -> str:
    return f"{provider}/{model_weights_cache_key}"


def _transfers_of(
    transfers_by_id: dict[str, TransferStatus], resource_kind: str, resource_id: str
) -> list[TransferStatus]:
    """One artifact's transfers, oldest update first; the node names a transfer's
    artifact by kind and id (a weight by its model_weights_cache_key alone)."""
    return sorted(
        (
            transfer
            for transfer in transfers_by_id.values()
            if transfer.resource_kind == resource_kind and transfer.resource_id == resource_id
        ),
        key=lambda transfer: (transfer.updated_at, transfer.transfer_id),
    )


def _error_report_id_of(error: ErrorDetailView | None) -> str | None:
    """The error report the inference node wrote for this error, from its context."""
    if error is None:
        return None
    error_report_id = error.context.get("error_report_id")
    return error_report_id or None


def _display_state(
    phase: str | None,
    size_bytes: int | None,
    error: ErrorDetailView | None,
    transfers: list[TransferStatus],
    paused_at: datetime | None = None,
) -> ModelArtifactDisplayState:
    """The artifact's display state, from its phase, its latest transfer, and whether an
    operator paused its download."""
    latest = transfers[-1] if transfers else None
    return describe_model_artifact(
        phase,
        size_bytes,
        error.message if error is not None else None,
        ArtifactTransferFacts(
            transfer_id=latest.transfer_id,
            phase=latest.phase,
            status_message=latest.status_message,
            total_bytes=latest.total_bytes,
            error_message=latest.error.message if latest.error is not None else None,
            error_report_id=_error_report_id_of(latest.error),
            completed_bytes=latest.completed_bytes,
            bytes_per_second=latest.bytes_per_second,
        )
        if latest is not None
        else None,
        _error_report_id_of(error),
        paused=paused_at is not None,
    )


async def _load_inventories(
    database_session: AsyncSession,
    inference_nodes: list[InferenceNodeResponse],
    transfer_progress_by_inference_node_id: dict[uuid.UUID, dict[str, TransferProgressSnapshot]],
) -> tuple[dict[str, InferenceNodeModelArtifactInventory], list[DeployProfileDownloadStatus]]:
    """Every named node's artifacts, grouped and judged, and where each deploy profile's
    downloads stand across them."""
    inference_node_ids = [node.inference_node_id for node in inference_nodes]
    if not inference_node_ids:
        return {}, []
    storage_by_inference_node_id = {
        inference_node_id: storage_inventory
        for inference_node_id, storage_inventory in (
            await database_session.execute(
                select(InferenceNodeRow.inference_node_id, InferenceNodeRow.storage_inventory)
                .where(InferenceNodeRow.inference_node_id.in_(inference_node_ids))
            )
        ).tuples().all()
    }
    desired_by_inference_node_id: dict[uuid.UUID, list[DesiredInferenceNodeCachedFileSetRow]] = {}
    for desired in (
        await database_session.scalars(
            select(DesiredInferenceNodeCachedFileSetRow)
            .where(DesiredInferenceNodeCachedFileSetRow.inference_node_id.in_(inference_node_ids))
            .order_by(
                DesiredInferenceNodeCachedFileSetRow.requested_at,
                DesiredInferenceNodeCachedFileSetRow.provider,
                DesiredInferenceNodeCachedFileSetRow.cache_key,
            )
        )
    ).all():
        desired_by_inference_node_id.setdefault(desired.inference_node_id, []).append(desired)
    directories_by_inference_node_id: dict[
        uuid.UUID, list[ObservedInferenceNodeCachedFileSetRow]
    ] = {}
    for directory in (
        await database_session.scalars(
            select(ObservedInferenceNodeCachedFileSetRow).where(
                ObservedInferenceNodeCachedFileSetRow.inference_node_id.in_(inference_node_ids)
            )
        )
    ).all():
        directories_by_inference_node_id.setdefault(directory.inference_node_id, []).append(
            directory
        )
    desired_images_by_inference_node_id: dict[uuid.UUID, list[DesiredInferenceNodeModelImageRow]] = {}
    for desired_image in (
        await database_session.scalars(
            select(DesiredInferenceNodeModelImageRow)
            .where(DesiredInferenceNodeModelImageRow.inference_node_id.in_(inference_node_ids))
            .order_by(
                DesiredInferenceNodeModelImageRow.requested_at, DesiredInferenceNodeModelImageRow.model_image_id
            )
        )
    ).all():
        desired_images_by_inference_node_id.setdefault(
            desired_image.inference_node_id, []
        ).append(desired_image)
    observed_images_by_inference_node_id: dict[
        uuid.UUID, list[ObservedInferenceNodeModelImageRow]
    ] = {}
    for observed_image in (
        await database_session.scalars(
            select(ObservedInferenceNodeModelImageRow).where(
                ObservedInferenceNodeModelImageRow.inference_node_id.in_(inference_node_ids)
            )
        )
    ).all():
        observed_images_by_inference_node_id.setdefault(
            observed_image.inference_node_id, []
        ).append(observed_image)
    # The order every list of the page follows: weights by id, then provider; images
    # by reference.
    weight_keys_by_inference_node_id = {
        inference_node_id: [
            model_weight_inventory_key(desired.provider, desired.cache_key)
            for desired in sorted(
                desired_rows, key=lambda row: (row.cache_key, row.provider)
            )
            if desired.content_kind == MODEL_WEIGHTS_CONTENT_KIND
        ]
        for inference_node_id, desired_rows in desired_by_inference_node_id.items()
    }
    benchmark_keys_by_inference_node_id = {
        inference_node_id: [
            model_weight_inventory_key(desired.provider, desired.cache_key)
            for desired in sorted(
                desired_rows, key=lambda row: (row.cache_key, row.provider)
            )
            if desired.content_kind == BENCHMARKS_CONTENT_KIND
        ]
        for inference_node_id, desired_rows in desired_by_inference_node_id.items()
    }
    image_ids_by_inference_node_id = {
        inference_node_id: sorted(desired.model_image_id for desired in desired_rows)
        for inference_node_id, desired_rows in desired_images_by_inference_node_id.items()
    }
    groupings = await read_model_artifact_groupings(
        database_session,
        {
            inference_node_id: weight_keys_by_inference_node_id.get(inference_node_id, [])
            for inference_node_id in inference_node_ids
        },
        {
            inference_node_id: image_ids_by_inference_node_id.get(inference_node_id, [])
            for inference_node_id in inference_node_ids
        },
    )
    inventories: dict[str, InferenceNodeModelArtifactInventory] = {}
    for inference_node in inference_nodes:
        grouping = groupings[inference_node.inference_node_id]
        directories = directories_by_inference_node_id.get(inference_node.inference_node_id, [])
        directories_by_model_weight = {
            (directory.provider, directory.cache_key): directory
            for directory in directories
            if directory.cache_key is not None
        }
        directories_by_name = {
            (directory.provider, directory.directory_name): directory for directory in directories
        }
        transfers_by_id = {
            transfer_id: TransferStatus(
                transfer_id=transfer.transfer_id,
                resource_id=transfer.resource_id,
                resource_kind=transfer.resource_kind,
                phase=transfer.phase,
                completed_bytes=transfer.completed_bytes,
                total_bytes=transfer.total_bytes,
                progress_percent=transfer.progress_percent,
                bytes_per_second=transfer.bytes_per_second,
                status_message=transfer.status_message,
                error=_error_status(transfer.error),
                started_at=(
                    datetime.fromisoformat(transfer.started_at)
                    if transfer.started_at is not None
                    else None
                ),
                updated_at=datetime.fromisoformat(transfer.updated_at),
                next_retry_at=(
                    datetime.fromisoformat(transfer.next_retry_at)
                    if transfer.next_retry_at is not None
                    else None
                ),
                eta_seconds=transfer_eta_seconds(
                    transfer.completed_bytes, transfer.total_bytes, transfer.bytes_per_second
                ),
            )
            for transfer_id, transfer in sorted(
                transfer_progress_by_inference_node_id.get(
                    inference_node.inference_node_id, {}
                ).items()
            )
        }
        model_weights_by_id: dict[str, ModelWeightStatus] = {}
        benchmark_file_sets_by_id: dict[str, BenchmarkFileSetStatus] = {}
        for desired in desired_by_inference_node_id.get(inference_node.inference_node_id, []):
            desired_key = (desired.provider, desired.cache_key)
            directory = directories_by_model_weight.get(desired_key) or directories_by_name.get(
                desired_key
            )
            weight_phase = directory.phase if directory is not None else None
            weight_size = directory.size_bytes if directory is not None else None
            weight_error = _error_status(directory.error) if directory is not None else None
            weight_transfers = _transfers_of(
                transfers_by_id, "RESOURCE_KIND_MODEL_WEIGHT", desired.cache_key
            )
            if desired.content_kind == BENCHMARKS_CONTENT_KIND:
                benchmark_file_sets_by_id[model_weight_inventory_key(*desired_key)] = BenchmarkFileSetStatus(
                    cache_key=desired.cache_key,
                    provider=desired.provider,
                    retention_policy=desired.retention_policy,
                    requested_at=desired.requested_at,
                    phase=weight_phase,
                    size_bytes=weight_size,
                    error=weight_error,
                    observed_at=directory.observed_at if directory is not None else None,
                    transfer_ids=[transfer.transfer_id for transfer in weight_transfers],
                    paused_at=desired.paused_at,
                    display_state=_display_state(
                        weight_phase, weight_size, weight_error, weight_transfers, desired.paused_at
                    ),
                    usage=ArtifactUsage(
                        deploy_profiles=[],
                        inference_services=[],
                        removal_blocked_reason=None,
                    ),
                )
                continue
            # A stored source that no longer reads is listed with its stored name and the
            # reason, never a failure of the whole list: the operator removes it here.
            try:
                display = model_weight_display(
                    model_weight_source_from_columns(
                        desired.provider, desired.repository, desired.revision, desired.files
                    )
                )
            except Exception as error:  # noqa: BLE001 - one unreadable row is reported and listed, never fatal to the list
                weight_error, error_report_id = await report_unreadable_desired_entry(
                    inference_node.display_name,
                    UnreadableDesiredEntry(
                        entry=f"cached file set {desired.provider}/{desired.cache_key}",
                        involved_object_ids={
                            "inference_node_id": str(inference_node.inference_node_id),
                            "provider": desired.provider,
                            "cache_key": desired.cache_key,
                        },
                        error=error,
                    ),
                )
                weight_error = weight_error.model_copy(
                    update={"context": {**weight_error.context, "error_report_id": error_report_id}}
                )
                display = ModelWeightDisplay(org=None, title=desired.repository, details=[])
            model_weights_by_id[model_weight_inventory_key(*desired_key)] = ModelWeightStatus(
                model_weights_cache_key=desired.cache_key,
                provider=desired.provider,
                retention_policy=desired.retention_policy,
                requested_at=desired.requested_at,
                phase=weight_phase,
                size_bytes=weight_size,
                unshared_size_bytes=directory.unshared_size_bytes if directory is not None else None,
                error=weight_error,
                observed_at=directory.observed_at if directory is not None else None,
                last_used_at=directory.last_used_at if directory is not None else None,
                display=display,
                usage=grouping.weight_usage_by_key[model_weight_inventory_key(*desired_key)],
                transfer_ids=[transfer.transfer_id for transfer in weight_transfers],
                paused_at=desired.paused_at,
                display_state=_display_state(
                    weight_phase, weight_size, weight_error, weight_transfers, desired.paused_at
                ),
            )
        observed_images = observed_images_by_inference_node_id.get(
            inference_node.inference_node_id, []
        )
        observed_images_by_model_image_id = {
            observed.model_image_id: observed
            for observed in observed_images
            if observed.model_image_id is not None
        }
        observed_images_by_reference = {
            observed.image_reference: observed for observed in observed_images
        }
        model_images_by_id: dict[str, ModelImageStatus] = {}
        for desired_image in desired_images_by_inference_node_id.get(
            inference_node.inference_node_id, []
        ):
            observed = observed_images_by_model_image_id.get(
                desired_image.model_image_id
            ) or observed_images_by_reference.get(desired_image.image_reference)
            image_phase = observed.phase if observed is not None else None
            image_size = observed.size_bytes if observed is not None else None
            image_error = _error_status(observed.error) if observed is not None else None
            image_transfers = _transfers_of(
                transfers_by_id, "RESOURCE_KIND_MODEL_IMAGE", desired_image.model_image_id
            )
            model_images_by_id[desired_image.model_image_id] = ModelImageStatus(
                model_image_id=desired_image.model_image_id,
                image_reference=desired_image.image_reference,
                expected_digest=desired_image.expected_digest,
                retention_policy=desired_image.retention_policy,
                requested_at=desired_image.requested_at,
                phase=image_phase,
                digest=observed.digest if observed is not None else None,
                size_bytes=image_size,
                error=image_error,
                observed_at=observed.observed_at if observed is not None else None,
                last_used_at=observed.last_used_at if observed is not None else None,
                usage=grouping.image_usage_by_id[desired_image.model_image_id],
                transfer_ids=[transfer.transfer_id for transfer in image_transfers],
                paused_at=desired_image.paused_at,
                display_state=_display_state(
                    image_phase, image_size, image_error, image_transfers, desired_image.paused_at
                ),
            )
        inference_node_id = str(inference_node.inference_node_id)
        inventories[inference_node_id] = InferenceNodeModelArtifactInventory(
            inference_node_id=inference_node_id,
            display_name=inference_node.display_name,
            connection_status=inference_node.connection_status,
            applied_desired_state_revision=inference_node.applied_desired_state_revision,
            storage=[
                StorageInventoryEntry.model_validate(entry)
                for entry in (
                    storage_by_inference_node_id.get(inference_node.inference_node_id) or []
                )
            ],
            model_weights_by_id=model_weights_by_id,
            model_images_by_id=model_images_by_id,
            benchmark_file_sets_by_id=benchmark_file_sets_by_id,
            benchmark_file_set_keys=benchmark_keys_by_inference_node_id.get(
                inference_node.inference_node_id, []
            ),
            transfers_by_id=transfers_by_id,
            model_weight_keys=weight_keys_by_inference_node_id.get(
                inference_node.inference_node_id, []
            ),
            model_image_ids=image_ids_by_inference_node_id.get(
                inference_node.inference_node_id, []
            ),
            deploy_profile_groups=grouping.groups,
            unlinked_model_weight_keys=grouping.unlinked_model_weight_keys,
            unlinked_model_image_ids=grouping.unlinked_model_image_ids,
            # Filled by the verdict below, which needs every node's artifacts judged.
            ready_to_deploy_deploy_profiles=[],
        )
    statuses = deploy_profile_download_statuses(
        _profiles_on_nodes(inventories),
        await read_expected_deploy_profile_artifacts(
            database_session,
            {
                (group.model_catalog_id, group.deploy_profile_path)
                for inventory in inventories.values()
                for group in inventory.deploy_profile_groups
            },
        ),
    )
    _add_ready_to_deploy_deploy_profiles(inventories, statuses)
    return inventories, statuses


async def build_model_artifact_inventory(
    database_session: AsyncSession,
    observed_progress_cache: InferenceNodeObservedProgressCache | None = None,
) -> ModelArtifactInventorySnapshot:
    inference_nodes = await read_inference_nodes(database_session)
    inventories, statuses = await _load_inventories(
        database_session,
        inference_nodes,
        await _read_transfer_progress(observed_progress_cache, inference_nodes),
    )
    return ModelArtifactInventorySnapshot(
        generated_at=datetime.now(UTC),
        inference_nodes_by_id=inventories,
        deploy_profile_download_statuses=statuses,
    )


def _add_ready_to_deploy_deploy_profiles(
    inventories: dict[str, InferenceNodeModelArtifactInventory],
    statuses: list[DeployProfileDownloadStatus],
) -> None:
    """Fill each node's ready-to-deploy profiles from the one verdict the Models page
    reads too (``downloaded_on``), leaving out the profiles deployed on the node, so the
    Servers page and the Models page never disagree on what is downloaded where."""
    downloaded_on = {
        (status.model_catalog_id, status.deploy_profile_path): {
            reference.inference_node_id for reference in status.downloaded_on
        }
        for status in statuses
    }
    for inference_node_id, inventory in inventories.items():
        inventory.ready_to_deploy_deploy_profiles = [
            ReadyToDeployDeployProfile(
                model_catalog_id=group.model_catalog_id,
                deploy_profile_path=group.deploy_profile_path,
                deploy_profile_display_name=group.deploy_profile_display_name,
                deploy_profile_display_subtitle=group.deploy_profile_display_subtitle,
            )
            for group in inventory.deploy_profile_groups
            if not group.inference_services
            and inference_node_id
            in downloaded_on.get((group.model_catalog_id, group.deploy_profile_path), set())
        ]


def _profiles_on_nodes(
    inventories: dict[str, InferenceNodeModelArtifactInventory],
) -> list[ProfileArtifactsOnNode]:
    """Each group of each node, with the display states of the artifacts it lists."""
    return [
        ProfileArtifactsOnNode(
            inference_node_id=uuid.UUID(inventory.inference_node_id),
            display_name=inventory.display_name,
            model_catalog_id=group.model_catalog_id,
            deploy_profile_path=group.deploy_profile_path,
            weights=[
                (
                    inventory.model_weights_by_id[key].model_weights_cache_key,
                    key,
                    inventory.model_weights_by_id[key].display_state,
                )
                for key in group.model_weight_keys
            ],
            images=[
                (image_id, image_id, inventory.model_images_by_id[image_id].display_state)
                for image_id in group.model_image_ids
            ],
        )
        for inventory in inventories.values()
        for group in inventory.deploy_profile_groups
    ]


async def build_inference_node_model_artifact_inventory(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    observed_progress_cache: InferenceNodeObservedProgressCache | None = None,
) -> InferenceNodeModelArtifactInventory:
    inference_nodes = await read_inference_nodes(
        database_session, include_removed=True, inference_node_id=inference_node_id
    )
    if not inference_nodes:
        raise UnknownInferenceNodeError(inference_node_id)
    inventories, _statuses = await _load_inventories(
        database_session,
        inference_nodes,
        await _read_transfer_progress(observed_progress_cache, inference_nodes),
    )
    return inventories[str(inference_node_id)]


async def _read_transfer_progress(
    observed_progress_cache: InferenceNodeObservedProgressCache | None,
    inference_nodes: list[InferenceNodeResponse],
) -> dict[uuid.UUID, dict[str, TransferProgressSnapshot]]:
    """Transfer progress lives in Redis only; without a cache it is simply blank."""
    if observed_progress_cache is None:
        return {}
    return await observed_progress_cache.read_transfer_progress(
        [inference_node.inference_node_id for inference_node in inference_nodes]
    )


def observed_progress_cache_of(request: Request) -> InferenceNodeObservedProgressCache | None:
    """The Redis progress cache registered on this control-plane backend instance.

    Shared with ``control_plane.inference_services``: the deploy route reads it too when
    it builds the inventory view of the service it just deployed.
    """
    return getattr(request.app.state, "inference_node_observed_progress_cache", None)


async def announce_desired_state_change(
    request: Request,
    inference_node_id: uuid.UUID,
    *,
    force_new_revision: bool = False,
) -> None:
    """Build/push the node's new desired state locally, then tell other instances.

    The local push persists the new revision in PostgreSQL even when this instance holds
    no stream for the node; the Redis notification lets the instance that does hold the
    stream push it. Redis is a non-authoritative hint only.

    Shared with ``control_plane.inference_services``: a deploy announces one desired-state
    change for the service, its replica, and every artifact it wrote, the same way a
    download request does.
    """
    # Both side effects run, whatever the first one does: the local push
    # failing must not cost the bus publish (the instance holding the stream
    # would never learn the revision changed), and the guard logs the one
    # that failed with its complete reason.
    inference_management_service = getattr(
        request.app.state, "inference_management_service", None
    )
    if inference_management_service is None:
        logger.warning(
            "No management service is registered on this control-plane backend instance; "
            "desired state for inference node %s is not built locally",
            inference_node_id,
        )

    async def push_locally() -> None:
        if inference_management_service is not None:
            await inference_management_service.push_desired_state(
                inference_node_id, force_new_revision=force_new_revision
            )

    async def publish_the_hint() -> None:
        await request.app.state.control_plane_notification_bus.publish_inference_node_state_changed(
            event_type=INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED,
            inference_node_id=inference_node_id,
        )

    await run_post_commit_steps([
        ("push the new desired state locally", push_locally),
        ("publish the desired-state hint on the notification bus", publish_the_hint),
    ])


def _still_needed_detail(
    what: str,
    inference_node_id: uuid.UUID,
    holders: list[ReferencingInferenceServiceReplica],
) -> str:
    """Why one artifact cannot be removed, and the action the operator actually has.

    Names the replicas that still need it and the inference services that own them: an
    operator undeploys an inference service, never a replica, so a message listing only
    replica ids leaves them without a next step. Ids are comma-joined, never rendered as
    a Python list.
    """
    running = [holder for holder in holders if not holder.being_removed]
    stopping = [holder for holder in holders if holder.being_removed]
    detail = (
        f"{what} on inference node {inference_node_id} is used by inference service "
        "replicas "
        + ", ".join(holder.inference_service_replica_id for holder in holders)
    )
    if running:
        detail += (
            "; undeploy inference services "
            + ", ".join(sorted({holder.inference_service_id for holder in running}))
            + " before removing it"
        )
    if stopping:
        detail += (
            ("; " if not running else ". ")
            + "replicas "
            + ", ".join(holder.inference_service_replica_id for holder in stopping)
            + " are undeployed and the inference node is stopping them: remove it once "
            "they are gone from the Servers page"
        )
    return detail


async def require_inference_node(
    database_session: AsyncSession, inference_node_id: uuid.UUID, *, for_update: bool = False
) -> InferenceNodeRow:
    """The registered inference node, or the one operator-facing 404 for an unknown one.

    Shared with ``control_plane.inference_services``: one message names an unregistered
    node everywhere it is looked up by id.

    ``for_update`` locks the node row for the rest of the transaction, which is how a
    caller whose decision depends on the node's *other* rows serializes against a
    concurrent one: a deploy warns about every service already placed on the GPUs it
    selects, and two deploys reading that set at the same time would neither see the
    other. The desired-state builder locks the same row for the
    same reason. PostgreSQL is where this holds; SQLite has no row locks and ignores the
    clause, so the unit suite can assert the statement but never the serialization.
    """
    if for_update:
        inference_node = await database_session.scalar(
            select(InferenceNodeRow)
            .where(InferenceNodeRow.inference_node_id == inference_node_id)
            .with_for_update()
        )
    else:
        inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
    if inference_node is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Inference node {inference_node_id} is not registered with the control plane",
        )
    return inference_node


async def _require_desired_cached_file_set(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    provider: str,
    cache_key: str,
) -> DesiredInferenceNodeCachedFileSetRow:
    await require_inference_node(database_session, inference_node_id)
    if provider not in provider_names():
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"Provider {provider!r} is not known; cached file sets come from "
                f"{' or '.join(repr(known) for known in provider_names())}"
            ),
        )
    cached_file_set = await database_session.get(
        DesiredInferenceNodeCachedFileSetRow, (inference_node_id, provider, cache_key)
    )
    if cached_file_set is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"Cached file set {provider}/{cache_key} is not requested on inference node "
                f"{inference_node_id}"
            ),
        )
    return cached_file_set


async def _require_desired_model_image(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    model_image_id: str,
) -> DesiredInferenceNodeModelImageRow:
    await require_inference_node(database_session, inference_node_id)
    model_image = await database_session.get(
        DesiredInferenceNodeModelImageRow, (inference_node_id, model_image_id)
    )
    if model_image is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"Model image {model_image_id} is not requested on inference node "
                f"{inference_node_id}"
            ),
        )
    return model_image


async def _load_deploy_profile_artifacts(
    download_request: ModelArtifactDownloadRequest,
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
) -> DeployProfileArtifacts:
    """One deploy profile's weights and images, read from the catalog it lives in.

    The model catalog id is resolved here (the request's, or the default) and the
    reference comes back with the artifacts, so the caller records on every row the
    same catalog, and the same revision, the errors name.
    """
    model_catalog_id = download_request.model_catalog_id
    try:
        return await load_deploy_profile_artifacts(
            database_session,
            object_store,
            model_catalog_id,
            download_request.deploy_profile_path,
        )
    except DeployProfileNotFoundError as error:
        raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail=str(error)) from error
    except DeployProfileError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)
        ) from error


#: The storages the node reports: its cached file set directory, and its image store.
MODEL_WEIGHTS_STORAGE_KIND = pb.StorageKind.Name(pb.STORAGE_KIND_MODEL_WEIGHTS)
MODEL_IMAGES_STORAGE_KIND = pb.StorageKind.Name(pb.STORAGE_KIND_MODEL_REGISTRY)


class NodeStorageFacts(BaseModel):
    """What a space check reads from the node's row, read before any registry call."""

    model_config = ConfigDict(extra="forbid", strict=True)

    display_name: str
    # Free and total bytes of each storage the node reported without an error.
    weights_available_bytes: int | None
    weights_capacity_bytes: int | None
    images_available_bytes: int | None
    images_capacity_bytes: int | None
    # ``amd64`` or ``arm64`` as the node reports it; None before it has.
    architecture: str | None


def _reported_storage(storage_inventory: list[dict] | None, kind: str) -> dict | None:
    return next(
        (
            entry
            for entry in storage_inventory or []
            if entry.get("kind") == kind and entry.get("error") is None
        ),
        None,
    )


def node_storage_facts(inference_node: InferenceNodeRow) -> NodeStorageFacts:
    """The free space and the architecture ``inference_node`` last reported."""
    return storage_facts_of(
        inference_node.display_name,
        inference_node.storage_inventory,
        inference_node.hardware_inventory,
    )


def storage_facts_of(
    display_name: str, storage_inventory: list[dict] | None, hardware_inventory: dict | None
) -> NodeStorageFacts:
    """``node_storage_facts`` from the node row's columns, for a read that selects only them."""
    weights = _reported_storage(storage_inventory, MODEL_WEIGHTS_STORAGE_KIND)
    images = _reported_storage(storage_inventory, MODEL_IMAGES_STORAGE_KIND)
    operating_system = (hardware_inventory or {}).get("operating_system") or {}
    architecture = operating_system.get("architecture")
    return NodeStorageFacts(
        display_name=display_name,
        weights_available_bytes=int(weights["available_bytes"]) if weights else None,
        weights_capacity_bytes=int(weights["capacity_bytes"]) if weights else None,
        images_available_bytes=int(images["available_bytes"]) if images else None,
        images_capacity_bytes=int(images["capacity_bytes"]) if images else None,
        architecture=architecture if isinstance(architecture, str) else None,
    )


class RequestedOnNode(BaseModel):
    """The model weights and images already desired on one inference node."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # ``(provider, cache_key)`` of every desired cached file set.
    weight_keys: set[tuple[str, str]]
    model_image_ids: set[str]


async def requested_on_nodes(
    database_session: AsyncSession, inference_node_ids: list[uuid.UUID]
) -> dict[uuid.UUID, RequestedOnNode]:
    """What each of ``inference_node_ids`` already has desired, read in two queries."""
    requested = {
        inference_node_id: RequestedOnNode(weight_keys=set(), model_image_ids=set())
        for inference_node_id in inference_node_ids
    }
    for inference_node_id, provider, cache_key in (
        await database_session.execute(
            select(
                DesiredInferenceNodeCachedFileSetRow.inference_node_id,
                DesiredInferenceNodeCachedFileSetRow.provider,
                DesiredInferenceNodeCachedFileSetRow.cache_key,
            ).where(DesiredInferenceNodeCachedFileSetRow.inference_node_id.in_(inference_node_ids))
        )
    ).tuples():
        requested[inference_node_id].weight_keys.add((provider, cache_key))
    for inference_node_id, model_image_id in (
        await database_session.execute(
            select(
                DesiredInferenceNodeModelImageRow.inference_node_id,
                DesiredInferenceNodeModelImageRow.model_image_id,
            ).where(DesiredInferenceNodeModelImageRow.inference_node_id.in_(inference_node_ids))
        )
    ).tuples():
        requested[inference_node_id].model_image_ids.add(model_image_id)
    return requested


async def image_download_bytes_by_id(
    registry_client: AsyncHttpClient,
    images: list[CatalogModelImage],
    architecture: str | None,
) -> dict[str, int]:
    """What each of ``images`` downloads onto a node of ``architecture``, asked from the
    registries at once; an image whose size its registry cannot say is left out."""
    sizes = await asyncio.gather(
        *(image_download_bytes(registry_client, image, architecture) for image in images)
    )
    return {
        image.model_image_id: size
        for image, size in zip(images, sizes, strict=True)
        if size is not None
    }


def weights_shortfall(
    node: NodeStorageFacts,
    weights_disk_size_bytes: int | None,
    sources: list[ModelWeightSourceModel],
    already_requested_weight_keys: set[tuple[str, str]],
) -> str | None:
    """The sentence saying the weights do not fit; None when they fit or cannot be judged.

    Judged only with the profile's declared ``model.weights_disk_size_bytes``. A profile
    that declares none, a node that has not reported the storage (or reported it with
    an error), and a profile some of whose weights are already requested on the node
    (the size covers all of them together, so the remainder is unknown) are not judged.
    """
    if weights_disk_size_bytes is None or not sources or node.weights_available_bytes is None:
        return None
    profile_keys = {(source.provider, model_weights_cache_key_for(source)) for source in sources}
    if profile_keys & already_requested_weight_keys:
        return None
    if weights_disk_size_bytes <= node.weights_available_bytes:
        return None
    return (
        f"Its model weights need {gib_words(weights_disk_size_bytes)}, but the storage for "
        f"model weights has {gib_words(node.weights_available_bytes)} free of "
        f"{gib_words(node.weights_capacity_bytes or 0)}."
    )


def images_shortfall(
    node: NodeStorageFacts, download_bytes_by_image_id: dict[str, int]
) -> str | None:
    """The sentence saying the images do not fit; None when they fit or cannot be judged.

    The sizes are what the images download, a lower bound of the space they take once
    unpacked, so the sentence names only what cannot fit even then.
    """
    if not download_bytes_by_image_id or node.images_available_bytes is None:
        return None
    required_bytes = sum(download_bytes_by_image_id.values())
    if required_bytes <= node.images_available_bytes:
        return None
    return (
        f"Its images ({', '.join(sorted(download_bytes_by_image_id))}) download "
        f"{gib_words(required_bytes)} and take more once unpacked, but the storage for "
        f"images has {gib_words(node.images_available_bytes)} free of "
        f"{gib_words(node.images_capacity_bytes or 0)}."
    )


async def require_space_for_model_artifacts(
    database_session: AsyncSession,
    request: Request,
    inference_node: InferenceNodeRow,
    artifacts: DeployProfileArtifacts,
) -> None:
    """Refuse a download whose weights or images cannot fit the inference node.

    Weights: the profile's declared size against the free space the node last reported
    for its model weights. Images: what each image not yet requested on the node
    downloads, asked from its registry now (``image_registry_sizes``), against the free
    space the node last reported for its images. Each storage is judged on its own. A
    size or a free space that is not known is never a refusal: that part is not judged.
    A deploy judges the same way and warns instead (``control_plane.inference_services``).

    The registry calls run after the request's read transaction has ended, so a slow
    registry holds no database connection; nothing has been written by then.
    """
    inference_node_id = inference_node.inference_node_id
    node = node_storage_facts(inference_node)
    requested = (await requested_on_nodes(database_session, [inference_node_id]))[
        inference_node_id
    ]
    new_images = [
        image for image in artifacts.images if image.model_image_id not in requested.model_image_ids
    ]
    download_bytes_by_image_id: dict[str, int] = {}
    if new_images and node.images_available_bytes is not None:
        await database_session.commit()
        download_bytes_by_image_id = await image_download_bytes_by_id(
            image_registry_client_of(request), new_images, node.architecture
        )
    shortfalls = [
        sentence
        for sentence in (
            weights_shortfall(
                node, artifacts.weights_disk_size_bytes, artifacts.sources, requested.weight_keys
            ),
            images_shortfall(node, download_bytes_by_image_id),
        )
        if sentence is not None
    ]
    if not shortfalls:
        return
    raise HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail=(
            f"Deploy profile {artifacts.reference.deploy_profile_path!r} does not fit on "
            f"inference node {node.display_name}. "
            + " ".join(shortfalls)
            + " Nothing was requested. Free space under Downloads by removing model "
            "weights or images that no deployed model uses, or choose another inference "
            "node, then request the download again."
        ),
    )


async def _record_weight_requests(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    weight_keys: list[tuple[str, str]],
    reference: DeployProfileReference,
    requested_at: datetime,
    requested_by_user_id: uuid.UUID | None,
) -> None:
    """Record that this deploy profile requested each weight; a repeat moves it forward.
    A profile in no catalog has no identity to record: the service that runs it says
    what it needs."""
    if reference.model_catalog_id is None:
        return
    for provider, model_weights_cache_key in weight_keys:
        request_row = await database_session.get(
            DesiredInferenceNodeCachedFileSetProfileRequestRow,
            (
                inference_node_id,
                provider,
                model_weights_cache_key,
                reference.model_catalog_id,
                reference.deploy_profile_path,
            ),
        )
        if request_row is None:
            database_session.add(
                DesiredInferenceNodeCachedFileSetProfileRequestRow(
                    inference_node_id=inference_node_id,
                    provider=provider,
                    cache_key=model_weights_cache_key,
                    model_catalog_id=reference.model_catalog_id,
                    deploy_profile_path=reference.deploy_profile_path,
                    deploy_profile_digest=reference.deploy_profile_digest,
                    deploy_profile_display_name=reference.deploy_profile_display_name,
                    deploy_profile_display_subtitle=(
                        reference.deploy_profile_display_subtitle
                    ),
                    requested_at=requested_at,
                    requested_by_user_id=requested_by_user_id,
                )
            )
            continue
        request_row.deploy_profile_digest = reference.deploy_profile_digest
        request_row.deploy_profile_display_name = reference.deploy_profile_display_name
        request_row.deploy_profile_display_subtitle = (
            reference.deploy_profile_display_subtitle
        )
        request_row.requested_at = requested_at
        request_row.requested_by_user_id = requested_by_user_id


async def _record_image_requests(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    model_image_ids: list[str],
    reference: DeployProfileReference,
    requested_at: datetime,
    requested_by_user_id: uuid.UUID | None,
) -> None:
    """Record that this deploy profile requested each image; a repeat moves it forward.
    A profile in no catalog records nothing, as with the weights."""
    if reference.model_catalog_id is None:
        return
    for model_image_id in model_image_ids:
        request_row = await database_session.get(
            DesiredInferenceNodeModelImageRequestRow,
            (
                inference_node_id,
                model_image_id,
                reference.model_catalog_id,
                reference.deploy_profile_path,
            ),
        )
        if request_row is None:
            database_session.add(
                DesiredInferenceNodeModelImageRequestRow(
                    inference_node_id=inference_node_id,
                    model_image_id=model_image_id,
                    model_catalog_id=reference.model_catalog_id,
                    deploy_profile_path=reference.deploy_profile_path,
                    deploy_profile_digest=reference.deploy_profile_digest,
                    deploy_profile_display_name=reference.deploy_profile_display_name,
                    deploy_profile_display_subtitle=(
                        reference.deploy_profile_display_subtitle
                    ),
                    requested_at=requested_at,
                    requested_by_user_id=requested_by_user_id,
                )
            )
            continue
        request_row.deploy_profile_digest = reference.deploy_profile_digest
        request_row.deploy_profile_display_name = reference.deploy_profile_display_name
        request_row.deploy_profile_display_subtitle = (
            reference.deploy_profile_display_subtitle
        )
        request_row.requested_at = requested_at
        request_row.requested_by_user_id = requested_by_user_id


async def add_desired_model_weights(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    reference: DeployProfileReference,
    deploy_profile_sources: list[ModelWeightSourceModel],
    requested_at: datetime,
    requested_by_user_id: uuid.UUID | None,
) -> tuple[list[str], list[str]]:
    """Add the deploy profile's model weights not yet desired on the node; returns (added, existing).

    Shared with ``control_plane.inference_services``: a deploy desires a replica's weights
    on the same node in the same transaction, because the node refuses a replica whose
    weights the revision does not list. Every row records the model catalog the weights
    were requested from, so the signing policy the node verifies with is the policy of
    the catalog its weights came from. Every weight of the profile, added or already
    desired, records that this profile requested it.
    """
    # load_deploy_profile_artifacts already proved every source identifiable.
    sources_by_key = {
        (source.provider, model_weights_cache_key_for(source)): source for source in deploy_profile_sources
    }
    if not sources_by_key:
        return [], []
    already_requested_keys = {
        (provider, cache_key)
        for provider, cache_key in (
            await database_session.execute(
                select(
                    DesiredInferenceNodeCachedFileSetRow.provider,
                    DesiredInferenceNodeCachedFileSetRow.cache_key,
                ).where(
                    DesiredInferenceNodeCachedFileSetRow.inference_node_id == inference_node_id,
                    DesiredInferenceNodeCachedFileSetRow.cache_key.in_(
                        [model_weights_cache_key for _, model_weights_cache_key in sources_by_key]
                    ),
                )
            )
        ).tuples().all()
    } & set(sources_by_key)
    added_keys: list[str] = []
    for (provider, model_weights_cache_key), source in sources_by_key.items():
        if (provider, model_weights_cache_key) in already_requested_keys:
            continue
        database_session.add(
            DesiredInferenceNodeCachedFileSetRow(
                inference_node_id=inference_node_id,
                cache_key=model_weights_cache_key,
                content_kind=MODEL_WEIGHTS_CONTENT_KIND,
                model_catalog_id=reference.model_catalog_id,
                **model_weight_source_columns(source),
                retention_policy=DEFAULT_RETENTION_POLICY,
                requested_at=requested_at,
                requested_by_user_id=requested_by_user_id,
            )
        )
        added_keys.append(model_weight_inventory_key(provider, model_weights_cache_key))
    # The request rows reference the weight rows: these mappers have no relationship,
    # so the weights reach the database first, by this flush.
    await database_session.flush()
    await _record_weight_requests(
        database_session,
        inference_node_id,
        list(sources_by_key),
        reference,
        requested_at,
        requested_by_user_id,
    )
    return added_keys, sorted(model_weight_inventory_key(*key) for key in already_requested_keys)


async def add_desired_model_images(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    reference: DeployProfileReference,
    deploy_profile_images: list[CatalogModelImage],
    requested_at: datetime,
    requested_by_user_id: uuid.UUID | None,
) -> tuple[list[str], list[str]]:
    """Add the deploy profile's model images not yet desired on the node; returns (added, existing).

    Shared with ``control_plane.inference_services``: a deploy desires a replica's images
    on the same node in the same transaction, because the node refuses a replica whose
    images the revision does not list. Every image of the profile, added or already
    desired, records that this profile requested it.
    """
    if not deploy_profile_images:
        return [], []
    already_requested_ids = set(
        (
            await database_session.scalars(
                select(DesiredInferenceNodeModelImageRow.model_image_id).where(
                    DesiredInferenceNodeModelImageRow.inference_node_id == inference_node_id,
                    DesiredInferenceNodeModelImageRow.model_image_id.in_(
                        [image.model_image_id for image in deploy_profile_images]
                    ),
                )
            )
        ).all()
    )
    added_ids: list[str] = []
    for image in deploy_profile_images:
        if image.model_image_id in already_requested_ids:
            continue
        database_session.add(
            DesiredInferenceNodeModelImageRow(
                inference_node_id=inference_node_id,
                model_image_id=image.model_image_id,
                image_reference=image.image_reference,
                expected_digest=image.expected_digest,
                retention_policy=DEFAULT_RETENTION_POLICY,
                requested_at=requested_at,
                requested_by_user_id=requested_by_user_id,
            )
        )
        added_ids.append(image.model_image_id)
    await database_session.flush()
    await _record_image_requests(
        database_session,
        inference_node_id,
        list(dict.fromkeys(image.model_image_id for image in deploy_profile_images)),
        reference,
        requested_at,
        requested_by_user_id,
    )
    return added_ids, sorted(already_requested_ids)


@router.get(
    "/model-artifacts/list",
    **admin_ui(replaced_for_agents("inference_nodes_model_artifacts.overview")),
)
async def read_inference_node_model_artifacts(
    inference_node_id: Annotated[
        uuid.UUID,
        Query(
            description=(
                "The inference node whose model artifacts are listed, as a UUID; the "
                "inference node ids come from GET /api/v1/inference-nodes/list."
            )
        ),
    ],
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceNodeModelArtifactInventory:
    """List the model weights, model images, and downloads of one inference node.

    Read-only. Answers the node's storage, every model weight and model image requested
    on it with its download state and the deploy profiles and inference services that use
    it, the downloads in progress, and the deploy profiles ready to deploy there without
    a download. Refused with 404 when the inference node is not registered; the inference
    node ids come from GET /api/v1/inference-nodes/list.
    """
    try:
        return await build_inference_node_model_artifact_inventory(
            database_session,
            inference_node_id,
            observed_progress_cache_of(request),
        )
    except UnknownInferenceNodeError as error:
        raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail=str(error)) from error


class WaitForDownloadsChangeRequest(WaitForChangeRequest):
    inference_node_id: uuid.UUID = Field(
        strict=False,
        description="The inference node that downloads, from GET /api/v1/inference-nodes/list.",
    )
    artifact_ids: list[str] | None = Field(
        default=None,
        min_length=1,
        description=(
            "Only these downloads: keys of model_weights_by_id, model_images_by_id or "
            "benchmark_file_sets_by_id in GET .../model-artifacts/list. Left out: every "
            "model weight, model image and benchmark file set requested on the node."
        ),
    )


_DOWNLOADS_WAIT_POLL_SECONDS = 2.0


def _downloads_state(kinds: dict[str, ModelArtifactDisplayState]) -> StateNow:
    """The downloads as one state: how many are in which display state, and the reason of
    each that failed or waits to try again."""
    counts = Counter(state.kind for state in kinds.values())
    progress: Progress = "running"
    # A paused download does not move until someone resumes it: the wait ends.
    if set(counts) <= {"downloaded", "failed", "paused"}:
        progress = "failed" if counts["failed"] else "finished"
    details = []
    for artifact_id, state in sorted(kinds.items()):
        if state.kind == "paused":
            kept = f", keeps {state.completed_bytes} of {state.size_bytes} bytes" if state.size_bytes and state.completed_bytes is not None else ""
            details.append(f"{artifact_id}: {state.label.lower()}{kept}; resume it to continue")
        elif state.kind == "downloading" and state.size_bytes and state.completed_bytes is not None:
            eta = f", about {state.eta_seconds} s left" if state.eta_seconds is not None else ""
            details.append(f"{artifact_id}: {state.completed_bytes} of {state.size_bytes} bytes{eta}")
        elif state.kind != "downloaded" and state.error_message is not None:
            report = f" (error report {state.error_report_id})" if state.error_report_id else ""
            details.append(f"{artifact_id}: {state.error_message}{report}")
    return StateNow(
        progress=progress,
        state=", ".join(f"{count} {kind}" for kind, count in sorted(counts.items())) or "nothing requested",
        detail="\n".join(details) or None,
    )


@router.post("/model-artifacts/wait-for-change", **shared_with_agents())
async def wait_for_inference_node_downloads_change(
    wait_request: WaitForDownloadsChangeRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> WaitedState:
    """Wait until a download on one inference node starts, ends or fails, and answer the
    node's downloads in short.

    It answers as soon as ``state`` is another than ``known_state``, or after
    ``wait_seconds`` with the state as it still is. ``state`` counts the downloads by what
    they do, such as "3 downloaded, 1 downloading"; ``detail`` has a line for each one
    that runs (bytes, time left), is paused (bytes kept) or has an error. ``progress`` is
    finished when nothing runs any more and none failed: all are on the node, or the rest
    are paused (resume them with .../cached-file-sets/resume or .../model-images/resume);
    failed when nothing runs any more and one failed (retry it with
    .../cached-file-sets/retry or .../model-images/retry). Reads only; starts no
    download. 404 for an inference node or an artifact id that is not there."""

    async def read() -> StateNow:
        try:
            inventory = await build_inference_node_model_artifact_inventory(
                database_session, wait_request.inference_node_id, observed_progress_cache_of(request)
            )
        except UnknownInferenceNodeError as error:
            raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail=str(error)) from error
        # Ends the transaction: the wait holds no connection.
        await database_session.rollback()
        states = {
            artifact_id: artifact.display_state
            for artifacts in (
                inventory.model_weights_by_id,
                inventory.model_images_by_id,
                inventory.benchmark_file_sets_by_id,
            )
            for artifact_id, artifact in artifacts.items()
        }
        if wait_request.artifact_ids is not None:
            absent = [each for each in wait_request.artifact_ids if each not in states]
            if absent:
                raise HTTPException(
                    status_code=status.HTTP_404_NOT_FOUND,
                    detail=(
                        f"Inference node {inventory.display_name} has no requested model artifact "
                        f"{', '.join(absent)}. GET /api/v1/inference-nodes/model-artifacts/list "
                        "answers the ids; a removed one is on it no more."
                    ),
                )
            states = {each: states[each] for each in wait_request.artifact_ids}
        return _downloads_state(states)

    return await wait_for_change(
        read, wait_request.known_state, wait_request.wait_seconds, poll_seconds=_DOWNLOADS_WAIT_POLL_SECONDS
    )


@router.post(
    "/model-artifacts/request-download",
    status_code=status.HTTP_202_ACCEPTED,
    responses={
        status.HTTP_404_NOT_FOUND: {
            "description": "The inference node is not registered, or the deploy profile is not in its catalog."
        },
        status.HTTP_409_CONFLICT: {
            "description": (
                "Nothing was requested: the inference node was removed; its release is "
                "too old to download the profile's weights (Hugging Face weights: the "
                "detail names the release needed; update the node first); or the "
                "artifacts do not fit its storage (the detail names each storage, what "
                "is needed and what is free)."
            )
        }
    },
    **admin_ui(),
)
async def request_model_artifact_downloads(
    download_request: ModelArtifactDownloadRequest,
    request: Request,
    authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceNodeModelArtifactInventory:
    """Request every model weight and model image of one deploy profile on one node.

    Idempotent: artifacts already desired on the node are kept as they are. Weights and
    images are written in one transaction and announced as one desired-state change.
    Refused with 409, requesting nothing, when the inference node was removed, when its
    release is too old to download the profile's weights (Hugging Face weights: the
    refusal names the release needed; update the node first), or when the artifacts
    cannot fit the free space the node last reported, each storage judged on its own:

    - model weights, by the size the deploy profile declares, when none of the
      profile's weights is requested on the node yet;
    - images not yet requested on the node, by what their registry says they download,
      asked now by the control plane. That is less than they take once unpacked, so a
      refusal only says what cannot fit even then.

    A size or a free space that is not known is never a refusal: a profile without a
    declared size, a node that has not reported its storage, and a registry that
    cannot answer within 3 seconds (unreachable, private, offline) leave that part
    unjudged and the request goes ahead.
    """
    inference_node_id = download_request.inference_node_id
    inference_node = await require_inference_node(database_session, inference_node_id)
    if inference_node.administrative_state == InferenceNodeAdministrativeState.REMOVED:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference node {inference_node_id} has been removed; model artifacts cannot "
                "be requested on it"
            ),
        )
    artifacts = await _load_deploy_profile_artifacts(
        download_request, database_session, document_object_store_of(request)
    )
    model_catalog_id = artifacts.reference.model_catalog_id
    await require_space_for_model_artifacts(database_session, request, inference_node, artifacts)
    requested_by_user_id = await database_session.scalar(
        select(UserRow.user_id).where(UserRow.username == authenticated_user.username)
    )
    requested_at = datetime.now(UTC)
    added_weight_keys, existing_weight_keys = await add_desired_model_weights(
        database_session,
        inference_node_id,
        artifacts.reference,
        artifacts.sources,
        requested_at,
        requested_by_user_id,
    )
    added_image_ids, existing_image_ids = await add_desired_model_images(
        database_session,
        inference_node_id,
        artifacts.reference,
        artifacts.images,
        requested_at,
        requested_by_user_id,
    )
    await database_session.commit()
    logger.info(
        "Model artifacts requested: inference_node_id=%s model_catalog_id=%s "
        "deploy_profile_path=%r deploy_profile_digest=%s model_weights_added=%s model_weights_already_requested=%s model_images_added=%s "
        "model_images_already_requested=%s",
        inference_node_id,
        model_catalog_id,
        download_request.deploy_profile_path,
        artifacts.reference.deploy_profile_digest,
        added_weight_keys,
        existing_weight_keys,
        added_image_ids,
        existing_image_ids,
    )
    await announce_desired_state_change(request, inference_node_id)
    return await build_inference_node_model_artifact_inventory(
        database_session, inference_node_id, observed_progress_cache_of(request)
    )


async def _desired_state_revision_of(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> int:
    """The node's desired state revision, read fresh: the push builds and stores it in a
    session of its own."""
    revision = await database_session.scalar(
        select(InferenceNodeRow.desired_state_revision)
        .where(InferenceNodeRow.inference_node_id == inference_node_id)
        .execution_options(populate_existing=True)
    )
    if revision is None:
        raise RuntimeError(
            f"Inference node {inference_node_id} has no row after its desired state was "
            "announced; the revision cannot be answered"
        )
    return revision


def _expected_freed_bytes(observed: ObservedInferenceNodeCachedFileSetRow | None) -> int | None:
    """What removing an observed cached file set frees: its bytes no other set shares,
    or its whole size from a node that does not report them; None without a size."""
    if observed is None or not observed.size_bytes:
        return None
    if observed.unshared_size_bytes is not None:
        return observed.unshared_size_bytes
    return observed.size_bytes


async def drop_desired_cached_file_set(
    database_session: AsyncSession, cached_file_set: DesiredInferenceNodeCachedFileSetRow
) -> None:
    """Take a cached fileset out of its node's desired state; the node deletes its files
    once it applies the revision without it. The caller checks that no replica uses it,
    audits, commits and announces the change.

    Shared with ``control_plane.disk_usage_prune``: prune takes out several at once."""
    # The set's request rows first: each references the set's row.
    await database_session.execute(
        delete(DesiredInferenceNodeCachedFileSetProfileRequestRow).where(
            DesiredInferenceNodeCachedFileSetProfileRequestRow.inference_node_id
            == cached_file_set.inference_node_id,
            DesiredInferenceNodeCachedFileSetProfileRequestRow.provider == cached_file_set.provider,
            DesiredInferenceNodeCachedFileSetProfileRequestRow.cache_key == cached_file_set.cache_key,
        )
    )
    await database_session.delete(cached_file_set)


async def drop_desired_model_image(
    database_session: AsyncSession, model_image: DesiredInferenceNodeModelImageRow
) -> None:
    """Take a model image out of its node's desired state; the node deletes it once it
    applies the revision without it. The caller checks that no replica uses it, audits,
    commits and announces the change.

    Shared with ``control_plane.disk_usage_prune``: prune takes out several at once."""
    # The image's request rows first: each references the image row.
    await database_session.execute(
        delete(DesiredInferenceNodeModelImageRequestRow).where(
            DesiredInferenceNodeModelImageRequestRow.inference_node_id == model_image.inference_node_id,
            DesiredInferenceNodeModelImageRequestRow.model_image_id == model_image.model_image_id,
        )
    )
    await database_session.delete(model_image)


@router.post(
    "/cached-file-sets/remove",
    responses={
        status.HTTP_404_NOT_FOUND: {
            "description": "The inference node is not registered, or the artifact is not requested on it."
        },
        status.HTTP_409_CONFLICT: {
            "description": "Nothing was removed: an inference service replica on the node uses the artifact; undeploy that service first."
        },
    },
    **admin_ui(audited("cached-file-set.remove")),
)
async def remove_cached_file_set(
    remove_request: CachedFileSetRemoveRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> CachedFileSetRemovalResponse:
    """Remove one cached file set from an inference node: a model weight or a set of
    benchmark files.

    The set leaves the node's desired state, and the node deletes it from its disk once
    it applies the desired state revision without it (a disconnected node, when it
    reconnects); the removal is audited. Answers the set removed, the space its deletion
    is expected to free (its last reported size), and that revision: the node deleted it
    once its applied_desired_state_revision reaches it. Refused with 404 when the node is
    not registered, the provider is not known, or the set is not requested on the node,
    and with 409 while an inference service replica on the node uses it (undeploy that
    inference service first). A benchmark that needs a removed set requests it again
    when it starts. The provider and cache key come from
    GET /api/v1/inference-nodes/model-artifacts/list.

    With untracked_directory_name instead of cache_key: a directory of the cached fileset
    directory the node does not track (copied in by hand, kept from an earlier
    installation). The node deletes it during the call, for good, and refuses one a
    running replica may use or a download writes into. Names: kept_untracked_cached_fileset_directories
    of disk_usage_change, operation prune, with dry_run. Nothing downloads it again: ask
    the operator first. Its answer: expected_freed_bytes is its last reported size, freed
    before the answer; desired_state_revision is null. A node not connected: 409, nothing
    deleted; retry once it is.
    """
    if remove_request.untracked_directory_name is not None:
        return await _remove_untracked_directory(
            remove_request.inference_node_id,
            remove_request.provider,
            remove_request.untracked_directory_name,
            request,
            _authenticated_user,
            database_session,
        )
    inference_node_id = remove_request.inference_node_id
    provider = str(remove_request.provider)
    cache_key = str(remove_request.cache_key)
    cached_file_set = await _require_desired_cached_file_set(
        database_session, inference_node_id, provider, cache_key
    )
    holders = await replicas_referencing_model_weight_directory(
        database_session, inference_node_id, model_weight_inventory_key(provider, cache_key)
    )
    observed_directory = await database_session.get(
        ObservedInferenceNodeCachedFileSetRow, (inference_node_id, provider, cache_key)
    )
    freed_bytes = _expected_freed_bytes(observed_directory)
    if holders:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=_still_needed_detail(
                f"Cached file set {provider}/{cache_key}", inference_node_id, holders
            ),
        )
    await drop_desired_cached_file_set(database_session, cached_file_set)
        # The audit record joins this transaction.
    await record_audit(
        database_session,
        action="cached-file-set.remove",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-nodes/cached-file-sets/remove",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_authenticated_user),
        targets=[AuditTarget(kind="cached-file-set", id=f"{provider}/{cache_key}")],
        parameters={"cache_key": cache_key, "provider": provider, "content_kind": cached_file_set.content_kind},
        outcome="succeeded",
    )
    await database_session.commit()
    logger.info(
        "Cached file set removed: inference_node_id=%s provider=%s cache_key=%s",
        inference_node_id,
        provider,
        cache_key,
    )
    await announce_desired_state_change(request, inference_node_id)
    return CachedFileSetRemovalResponse(
        provider=provider,
        cache_key=cache_key,
        untracked_directory_name=None,
        expected_freed_bytes=freed_bytes,
        desired_state_revision=await _desired_state_revision_of(database_session, inference_node_id),
    )


#: The refusals of an inference node that an operator resolves: undeploy what may use
#: the directory, wait for a download, or name another directory.
_UNTRACKED_DIRECTORY_REFUSALS = {
    "untracked-directory-invalid",
    "untracked-directory-tracked",
    "untracked-directory-in-use",
    "untracked-directory-download-active",
}


async def _remove_untracked_directory(
    inference_node_id: uuid.UUID,
    provider: str | None,
    directory_name: str,
    request: Request,
    authenticated_user: User,
    database_session: AsyncSession,
) -> CachedFileSetRemovalResponse:
    """Have the node delete one directory it does not track, then audit it."""
    await require_inference_node(database_session, inference_node_id)
    directory = f"{provider}/{directory_name}" if provider else directory_name
    observed = await database_session.get(
        ObservedInferenceNodeCachedFileSetRow, (inference_node_id, provider or "", directory_name)
    )
    if observed is None or observed.cache_key is not None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"Nothing was deleted: inference node {inference_node_id} does not report "
                f"{directory} as a directory it does not track.\n"
                "Fix: take the names from kept_untracked_cached_fileset_directories of "
                "POST /api/v1/disk-usage/prune with dry_run; a cached file set is removed "
                "by its cache_key."
            ),
        )
    if provider is not None and await database_session.get(
        DesiredInferenceNodeCachedFileSetRow, (inference_node_id, provider, directory_name)
    ):
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Nothing was deleted: {directory} is the directory of a cached file set "
                "requested on this node, which is about to take it over.\n"
                "Fix: remove it by its cache_key instead."
            ),
        )
    service = getattr(request.app.state, "inference_management_service", None)
    remove = getattr(service, "remove_untracked_cached_fileset_directory", None)
    try:
        if remove is None:
            raise InferenceNodeDidNotAccept("no inference node connection is reachable from this caller")
        failure = await remove(inference_node_id, provider or "", directory_name)
    except (InferenceNodeDidNotAccept, InferenceNodeDidNotAnswer) as error:
        raise ExpectedWaitRefusal(
            f"{directory} was not deleted: inference node {inference_node_id} is not connected "
            "to the control plane right now, or did not answer in time.\n"
            "Fix: check under Servers that the node shows as connected, then try again."
        ) from error
    if failure is not None:
        if failure.code in _UNTRACKED_DIRECTORY_REFUSALS:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail=f"{directory} was not deleted.\nCause: {failure.message}",
            )
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                f"The inference node could not delete {directory} ({failure.code}: "
                f"{failure.message}). This is a defect, not something you can fix from here. "
                "An error report has been generated; contact support with the error report id "
                "in this response."
            ),
        )
    freed_bytes = _expected_freed_bytes(observed)
    await record_audit(
        database_session,
        action="cached-file-set.remove",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-nodes/cached-file-sets/remove",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(authenticated_user),
        inference_node_id=inference_node_id,
        targets=[AuditTarget(kind="untracked-cached-fileset-directory", id=directory)],
        parameters={"provider": provider, "untracked_directory_name": directory_name},
        outcome="succeeded",
    )
    await database_session.commit()
    logger.info(
        "Untracked directory deleted: inference_node_id=%s directory=%s", inference_node_id, directory
    )
    return CachedFileSetRemovalResponse(
        provider=provider,
        cache_key=None,
        untracked_directory_name=directory_name,
        expected_freed_bytes=freed_bytes,
        desired_state_revision=None,
    )


@router.post(
    "/model-artifacts/deploy-profiles/remove",
    **admin_ui(audited("deploy-profile-artifacts.remove")),
)
async def remove_deploy_profile_artifacts(
    remove_request: DeployProfileArtifactsRemoveRequest,
    request: Request,
    authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileArtifactsRemoveResponse:
    """Remove one deploy profile's model weights and container images from one node.

    Every weight and image the profile requested on the node stops being the profile's.
    One no other deploy profile requested is removed from the node, as its own Delete
    would; one another profile needs too stays, for that profile. Refused while an
    inference service deployed from the profile runs a replica on the node: undeploy it
    first. A replica that is being undeployed counts until its node confirms the stop. Nothing is removed from the node's disk here; the node removes what its next
    desired state no longer lists.
    """
    inference_node_id = remove_request.inference_node_id
    profile = (remove_request.model_catalog_id, remove_request.deploy_profile_path)
    await require_inference_node(database_session, inference_node_id)
    running_services = (
        await database_session.scalars(
            select(DesiredInferenceServiceRow.routing_model_id)
            .join(
                DesiredInferenceServiceReplicaRow,
                DesiredInferenceServiceReplicaRow.inference_service_id
                == DesiredInferenceServiceRow.inference_service_id,
            )
            .where(
                DesiredInferenceServiceReplicaRow.inference_node_id == inference_node_id,
                DesiredInferenceServiceRow.model_catalog_id == profile[0],
                DesiredInferenceServiceRow.deploy_profile_path == profile[1],
            )
            .distinct()
        )
    ).all()
    if running_services:
        names = ", ".join(sorted(name or "an unnamed service" for name in running_services))
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"This model is deployed on this inference node ({names}); undeploy it "
                "there before deleting its downloads."
            ),
        )
    weight_requests = (
        await database_session.scalars(
            select(DesiredInferenceNodeCachedFileSetProfileRequestRow).where(
                DesiredInferenceNodeCachedFileSetProfileRequestRow.inference_node_id == inference_node_id
            )
        )
    ).all()
    image_requests = (
        await database_session.scalars(
            select(DesiredInferenceNodeModelImageRequestRow).where(
                DesiredInferenceNodeModelImageRequestRow.inference_node_id == inference_node_id
            )
        )
    ).all()
    mine_weights = sorted(
        {
            (row.provider, row.cache_key)
            for row in weight_requests
            if (row.model_catalog_id, row.deploy_profile_path) == profile
        }
    )
    mine_images = sorted(
        {
            row.model_image_id
            for row in image_requests
            if (row.model_catalog_id, row.deploy_profile_path) == profile
        }
    )
    if not mine_weights and not mine_images:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"Deploy profile {profile[1]!r} of model catalog {profile[0]!r} has no "
                "downloads on this inference node; it may already be deleted."
            ),
        )
    others_weights = {
        (row.provider, row.cache_key)
        for row in weight_requests
        if (row.model_catalog_id, row.deploy_profile_path) != profile
    }
    others_images = {
        row.model_image_id
        for row in image_requests
        if (row.model_catalog_id, row.deploy_profile_path) != profile
    }
    removed_weights: list[tuple[str, str]] = []
    kept_weights: list[tuple[str, str]] = []
    for provider, model_weights_cache_key in mine_weights:
        shared = (provider, model_weights_cache_key) in others_weights or bool(
            await replicas_referencing_model_weight_directory(
                database_session,
                inference_node_id,
                model_weight_inventory_key(provider, model_weights_cache_key),
            )
        )
        (kept_weights if shared else removed_weights).append((provider, model_weights_cache_key))
    removed_images: list[str] = []
    kept_images: list[str] = []
    for model_image_id in mine_images:
        shared = model_image_id in others_images or bool(
            await replicas_referencing_model_image(
                database_session, inference_node_id, model_image_id
            )
        )
        (kept_images if shared else removed_images).append(model_image_id)

    # The profile's own request rows go, whatever else needs the artifact.
    await database_session.execute(
        delete(DesiredInferenceNodeCachedFileSetProfileRequestRow).where(
            DesiredInferenceNodeCachedFileSetProfileRequestRow.inference_node_id == inference_node_id,
            DesiredInferenceNodeCachedFileSetProfileRequestRow.model_catalog_id == profile[0],
            DesiredInferenceNodeCachedFileSetProfileRequestRow.deploy_profile_path == profile[1],
        )
    )
    await database_session.execute(
        delete(DesiredInferenceNodeModelImageRequestRow).where(
            DesiredInferenceNodeModelImageRequestRow.inference_node_id == inference_node_id,
            DesiredInferenceNodeModelImageRequestRow.model_catalog_id == profile[0],
            DesiredInferenceNodeModelImageRequestRow.deploy_profile_path == profile[1],
        )
    )
    # The artifacts nothing else needs leave the node's desired state.
    for provider, model_weights_cache_key in removed_weights:
        await database_session.execute(
            delete(DesiredInferenceNodeCachedFileSetRow).where(
                DesiredInferenceNodeCachedFileSetRow.inference_node_id == inference_node_id,
                DesiredInferenceNodeCachedFileSetRow.provider == provider,
                DesiredInferenceNodeCachedFileSetRow.cache_key == model_weights_cache_key,
            )
        )
    for model_image_id in removed_images:
        await database_session.execute(
            delete(DesiredInferenceNodeModelImageRow).where(
                DesiredInferenceNodeModelImageRow.inference_node_id == inference_node_id,
                DesiredInferenceNodeModelImageRow.model_image_id == model_image_id,
            )
        )
    response = DeployProfileArtifactsRemoveResponse(
        removed_model_weight_keys=[
            model_weight_inventory_key(provider, model_weights_cache_key)
            for provider, model_weights_cache_key in removed_weights
        ],
        removed_model_image_ids=removed_images,
        kept_model_weight_keys=[
            model_weight_inventory_key(provider, model_weights_cache_key)
            for provider, model_weights_cache_key in kept_weights
        ],
        kept_model_image_ids=kept_images,
    )
    # The audit record joins this transaction.
    await record_audit(
        database_session,
        action="deploy-profile-artifacts.remove",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-nodes/model-artifacts/deploy-profiles/remove",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(authenticated_user),
        inference_node_id=inference_node_id,
        targets=[
            *[AuditTarget(kind="model-weight", id=key) for key in response.removed_model_weight_keys],
            *[AuditTarget(kind="model-image", id=image_id) for image_id in removed_images],
        ],
        parameters={
            "model_catalog_id": profile[0],
            "deploy_profile_path": profile[1],
            **response.model_dump(),
        },
        outcome="succeeded",
    )
    await database_session.commit()
    logger.info(
        "Deploy profile downloads removed: inference_node_id=%s model_catalog_id=%s "
        "deploy_profile_path=%r removed_model_weights=%s removed_model_images=%s "
        "kept_model_weights=%s kept_model_images=%s",
        inference_node_id,
        profile[0],
        profile[1],
        response.removed_model_weight_keys,
        removed_images,
        response.kept_model_weight_keys,
        kept_images,
    )
    await announce_desired_state_change(request, inference_node_id)
    return response


def _refuse_a_retry_of_what_is_downloaded(artifact_words: str, phase: str | None) -> None:
    """A retry restarts a download that failed or waits to retry (its backoff is skipped);
    one the node holds already needs none, and the node would keep it as it is. Every
    other phase may be retried: a download waiting out its backoff reports itself in
    progress, and an artifact not reported yet may never have reached the node."""
    if phase != RESOURCE_PHASE_READY:
        return
    raise HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail=(
            f"{artifact_words} is already downloaded on the inference node, so there is "
            "nothing to retry and nothing was sent."
        ),
    )


def _refuse_a_retry_of_a_paused_download(
    artifact_words: str, paused_at: datetime | None, resume_route: str
) -> None:
    """A paused download runs again only when it is resumed: a retry would start nothing,
    since the pause holds it, so the refusal names the resume."""
    if paused_at is None:
        return
    raise HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail=(
            f"{artifact_words} is paused, so there is nothing to retry and nothing was "
            f"sent. Resume it ({resume_route}): it continues from what the inference node "
            "kept."
        ),
    )


def _refuse_a_retry_of_a_permanent_failure(
    artifact_words: str, error: dict | None, next_step: str
) -> None:
    """Refuse a retry the node already said cannot succeed: its last failure carries
    retryable false (an invalid spec, a provider it cannot download, a digest that does
    not match). Sending a new revision would only repeat it, and the artifact would wait
    on a node that has nothing to do; the refusal quotes the node's reason instead."""
    if error is None or error.get("retryable", True):
        return
    raise HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail=(
            f"{artifact_words} failed in a way a retry cannot fix, so nothing was retried. "
            f"The inference node said: {error.get('message') or error.get('code')}. "
            f"{next_step}"
        ),
    )


async def _retry_answer(
    database_session: AsyncSession,
    request: Request,
    inference_node_id: uuid.UUID,
    *,
    model_weight_key: str | None = None,
    model_image_id: str | None = None,
) -> ModelArtifactRetryResponse:
    """The answer to a retry: the revision it built, and the inventory with the retried
    artifact shown as requested again. The node's last report still says failed until it
    applies the new revision; answering that would tell the caller nothing changed."""
    inventory = await build_inference_node_model_artifact_inventory(
        database_session, inference_node_id, observed_progress_cache_of(request)
    )
    revision = await _desired_state_revision_of(database_session, inference_node_id)
    requested_again = ModelArtifactDisplayState(
        kind="queued",
        label="Retry requested",
        active=True,
        latest_transfer_id=None,
        error_message=None,
        error_report_id=None,
        error_dismissible=False,
        size_bytes=None,
        completed_bytes=None,
        bytes_per_second=None,
        eta_seconds=None,
    )
    if model_weight_key is not None and model_weight_key in inventory.model_weights_by_id:
        weight = inventory.model_weights_by_id[model_weight_key]
        inventory.model_weights_by_id[model_weight_key] = weight.model_copy(
            update={"display_state": requested_again}
        )
    if model_image_id is not None and model_image_id in inventory.model_images_by_id:
        image = inventory.model_images_by_id[model_image_id]
        inventory.model_images_by_id[model_image_id] = image.model_copy(
            update={"display_state": requested_again}
        )
    return ModelArtifactRetryResponse(
        desired_state_revision=revision, inference_node_model_artifacts=inventory
    )


@router.post(
    "/cached-file-sets/retry",
    status_code=status.HTTP_202_ACCEPTED,
    responses={
        status.HTTP_404_NOT_FOUND: {
            "description": (
                "The inference node is not registered, the provider is not known, or the "
                "artifact is not requested on the node."
            )
        },
        status.HTTP_409_CONFLICT: {
            "description": (
                "Nothing was retried: the node's last failure of the artifact is one a "
                "retry cannot fix (retryable false), or the artifact is already "
                "downloaded. The detail says which."
            )
        },
    },
    **admin_ui(),
)
async def retry_cached_file_set_download(
    retry_request: CachedFileSetActionRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelArtifactRetryResponse:
    """Retry the download of one cached file set on an inference node: a model weight
    or a set of benchmark files.

    The set's request is kept as it is; a new desired state revision is created and sent
    to the node, which makes the node start the download again. Answers that revision and
    the node's model artifacts, the retried set shown as "Retry requested" (queued) until
    the node reports on the new revision. Refused with 404 when the node is not
    registered, the provider is not known, or the set is not requested on the node; with
    409, retrying nothing, when the set is already downloaded or the node's last failure
    of it is one a retry cannot fix (retryable false), quoting the node's reason. A
    download waiting to retry is retried at once, skipping its backoff. The provider and
    cache key come from GET /api/v1/inference-nodes/model-artifacts/list.
    """
    inference_node_id = retry_request.inference_node_id
    provider = retry_request.provider
    cache_key = retry_request.cache_key
    cached_file_set = await _require_desired_cached_file_set(
        database_session, inference_node_id, provider, cache_key
    )
    observed_directory = await database_session.get(
        ObservedInferenceNodeCachedFileSetRow, (inference_node_id, provider, cache_key)
    )
    _refuse_a_retry_of_what_is_downloaded(
        f"The download of cached file set {provider}/{cache_key}",
        observed_directory.phase if observed_directory is not None else None,
    )
    _refuse_a_retry_of_a_paused_download(
        f"The download of cached file set {provider}/{cache_key}",
        cached_file_set.paused_at,
        "POST /api/v1/inference-nodes/cached-file-sets/resume",
    )
    _refuse_a_retry_of_a_permanent_failure(
        f"The download of cached file set {provider}/{cache_key}",
        observed_directory.error if observed_directory is not None else None,
        (
            "The fix is in the deploy profile that requests it: correct it and push the "
            "catalog, remove this download under Downloads (a download request keeps an "
            "existing one as it is), then request the download again."
            if cached_file_set.content_kind == MODEL_WEIGHTS_CONTENT_KIND
            else "Remove these benchmark files under Downloads, then start the benchmark "
            "that reads them again: it requests them anew."
        ),
    )
    logger.info(
        "Cached file set retry requested: inference_node_id=%s provider=%s cache_key=%s",
        inference_node_id,
        provider,
        cache_key,
    )
    await announce_desired_state_change(request, inference_node_id, force_new_revision=True)
    return await _retry_answer(
        database_session,
        request,
        inference_node_id,
        model_weight_key=model_weight_inventory_key(provider, cache_key),
    )


@router.post(
    "/model-artifacts/model-images/remove",
    responses={
        status.HTTP_404_NOT_FOUND: {
            "description": "The inference node is not registered, or the artifact is not requested on it."
        },
        status.HTTP_409_CONFLICT: {
            "description": "Nothing was removed: an inference service replica on the node uses the artifact; undeploy that service first."
        },
    },
    **admin_ui(audited("model-image.remove")),
)
async def remove_model_image(
    remove_request: ModelImageRemoveRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelImageRemovalResponse:
    """Remove one model image from an inference node. First ask with dry_run=true whether
    its registry still has it: source_check not-found means removing it may be final; ask
    the operator before you do.

    The image leaves the node's desired state, and the node deletes it once its next
    desired state no longer lists it; the removal is audited. Answers the image
    removed, the space its deletion is expected to free (its last reported size), and
    the desired state revision without it: the node deleted it once its
    applied_desired_state_revision reaches it. Refused with 404 when the
    node is not registered or the image is not requested on the node, and with 409 while
    an inference service replica on the node uses it (undeploy that inference service
    first). The model image ids come from GET /api/v1/inference-nodes/model-artifacts/list.
    """
    inference_node_id = remove_request.inference_node_id
    model_image_id = remove_request.model_image_id
    model_image = await _require_desired_model_image(
        database_session, inference_node_id, model_image_id
    )
    holders = await replicas_referencing_model_image(
        database_session, inference_node_id, model_image_id
    )
    observed_image = await database_session.scalar(
        select(ObservedInferenceNodeModelImageRow).where(
            ObservedInferenceNodeModelImageRow.inference_node_id == inference_node_id,
            or_(
                ObservedInferenceNodeModelImageRow.model_image_id == model_image_id,
                ObservedInferenceNodeModelImageRow.image_reference == model_image.image_reference,
            ),
        )
    )
    freed_bytes = (
        observed_image.size_bytes if observed_image is not None and observed_image.size_bytes else None
    )
    if holders:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=_still_needed_detail(
                f"Model image {model_image_id}", inference_node_id, holders
            ),
        )
    if remove_request.dry_run:
        image = CatalogModelImage(
            image_reference=model_image.image_reference, expected_digest=model_image.expected_digest
        )
        await end_transaction_before_waiting(database_session)
        return ModelImageRemovalResponse(
            model_image_id=model_image_id,
            dry_run=True,
            expected_freed_bytes=freed_bytes,
            desired_state_revision=None,
            source_check=await image_registry_offer(image_registry_client_of(request), image),
        )
    await drop_desired_model_image(database_session, model_image)
        # The audit record joins this transaction.
    await record_audit(
        database_session,
        action="model-image.remove",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-nodes/model-artifacts/model-images/remove",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_authenticated_user),
        targets=[AuditTarget(kind="model-image", id=remove_request.model_image_id)],
        parameters={"model_image_id": remove_request.model_image_id},
        outcome="succeeded",
    )
    await database_session.commit()
    logger.info(
        "Model image removed: inference_node_id=%s model_image_id=%s",
        inference_node_id,
        model_image_id,
    )
    await announce_desired_state_change(request, inference_node_id)
    return ModelImageRemovalResponse(
        model_image_id=model_image_id,
        dry_run=False,
        source_check=None,
        expected_freed_bytes=freed_bytes,
        desired_state_revision=await _desired_state_revision_of(database_session, inference_node_id),
    )


@router.post(
    "/model-artifacts/model-images/retry",
    status_code=status.HTTP_202_ACCEPTED,
    responses={
        status.HTTP_404_NOT_FOUND: {
            "description": (
                "The inference node is not registered, or the "
                "artifact is not requested on the node."
            )
        },
        status.HTTP_409_CONFLICT: {
            "description": (
                "Nothing was retried: the node's last failure of the artifact is one a "
                "retry cannot fix (retryable false), or the artifact is already "
                "downloaded. The detail says which."
            )
        },
    },
    **admin_ui(audited("model-image.retry")),
)
async def retry_model_image_pull(
    retry_request: ModelImageActionRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelArtifactRetryResponse:
    """Retry the pull of one model image on an inference node.

    Records the retry in the audit log and sends the node a new desired state revision,
    which makes the node pull the image again. Answers that revision and the node's
    model artifacts, the retried image shown as "Retry requested" (queued) until the
    node reports on the new revision. Refused with 404 when the node is not registered
    or the image is not requested on the node; with 409, retrying nothing, when the
    image is already downloaded or the node's last failure of it is one a retry cannot
    fix (retryable false: the pulled image's digest does not match the one the profile
    pins), quoting the node's reason. The model image ids come from
    GET /api/v1/inference-nodes/model-artifacts/list.
    """
    inference_node_id = retry_request.inference_node_id
    model_image_id = retry_request.model_image_id
    desired_image = await _require_desired_model_image(
        database_session, inference_node_id, model_image_id
    )
    observed_image = await database_session.scalar(
        select(ObservedInferenceNodeModelImageRow).where(
            ObservedInferenceNodeModelImageRow.inference_node_id == inference_node_id,
            or_(
                ObservedInferenceNodeModelImageRow.model_image_id == model_image_id,
                ObservedInferenceNodeModelImageRow.image_reference
                == desired_image.image_reference,
            ),
        )
    )
    _refuse_a_retry_of_what_is_downloaded(
        f"The download of model image {model_image_id}",
        observed_image.phase if observed_image is not None else None,
    )
    _refuse_a_retry_of_a_paused_download(
        f"The download of model image {model_image_id}",
        desired_image.paused_at,
        "POST /api/v1/inference-nodes/model-artifacts/model-images/resume",
    )
    _refuse_a_retry_of_a_permanent_failure(
        f"The download of model image {model_image_id}",
        observed_image.error if observed_image is not None else None,
        "The fix is in the deploy profile that requests it (its image and pinned "
        "digest): correct it and push the catalog, remove this download under "
        "Downloads (a download request keeps an existing one as it is), then request "
        "the download again.",
    )
    logger.info(
        "Model image retry requested: inference_node_id=%s model_image_id=%s",
        inference_node_id,
        model_image_id,
    )
    # The audit record joins the desired-state transaction this retry drives.
    await record_audit(
        database_session,
        action="model-image.retry",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-nodes/model-artifacts/model-images/retry",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_authenticated_user),
        inference_node_id=inference_node_id,
        targets=[AuditTarget(kind="model-image", id=model_image_id)],
        parameters={"model_image_id": model_image_id},
        outcome="succeeded",
    )
    await database_session.commit()
    await announce_desired_state_change(request, inference_node_id, force_new_revision=True)
    return await _retry_answer(
        database_session, request, inference_node_id, model_image_id=model_image_id
    )


_PAUSE_RESPONSES: dict[int | str, dict[str, Any]] = {
    status.HTTP_404_NOT_FOUND: {
        "description": (
            "The inference node is not registered, the provider is not known, or the "
            "artifact is not requested on the node."
        )
    },
    status.HTTP_409_CONFLICT: {
        "description": "Nothing was paused: the artifact is already downloaded on the node."
    },
}


class _PauseTarget(BaseModel):
    """One download a pause or a resume acts on, as the audit log and the refusals name it."""

    model_config = ConfigDict(extra="forbid", strict=True, arbitrary_types_allowed=True)

    row: DesiredInferenceNodeCachedFileSetRow | DesiredInferenceNodeModelImageRow
    words: str
    observed_phase: str | None
    audit_kind: str
    audit_id: str
    parameters: dict[str, str] = Field(default_factory=dict)


async def _set_download_pause(
    database_session: AsyncSession,
    request: Request,
    user: User,
    inference_node_id: uuid.UUID,
    target: _PauseTarget,
    *,
    paused: bool,
    action: str,
    route: str,
) -> ModelArtifactPauseResponse:
    """Pause or resume one download: record it on the desired row and in the audit log,
    and send the node the revision that carries it. A download already as asked changes
    nothing and answers the revision that is live. A pause of a downloaded artifact is
    refused: nothing of it runs."""
    if paused and target.observed_phase == RESOURCE_PHASE_READY:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"{target.words} is already downloaded on the inference node, so there is "
                "nothing to pause and nothing was sent."
            ),
        )
    changed = (target.row.paused_at is not None) != paused
    if changed:
        target.row.paused_at = datetime.now(UTC) if paused else None
        # The audit record joins the desired-state transaction this change drives.
        await record_audit(
            database_session,
            action=action,
            trigger=AuditTrigger(
                kind="api",
                context={"method": "POST", "route": route, "request_id": str(uuid.uuid4())},
            ),
            actor=UserActor.of(user),
            inference_node_id=inference_node_id,
            targets=[AuditTarget(kind=target.audit_kind, id=target.audit_id)],
            parameters=target.parameters,
            outcome="succeeded",
        )
        await database_session.commit()
        logger.info(
            "Download %s: inference_node_id=%s %s",
            "paused" if paused else "resumed",
            inference_node_id,
            target.audit_id,
        )
        await announce_desired_state_change(request, inference_node_id)
    inventory = await build_inference_node_model_artifact_inventory(
        database_session, inference_node_id, observed_progress_cache_of(request)
    )
    return ModelArtifactPauseResponse(
        desired_state_revision=await _desired_state_revision_of(database_session, inference_node_id),
        changed=changed,
        inference_node_model_artifacts=inventory,
    )


async def _cached_file_set_pause_target(
    database_session: AsyncSession, action_request: CachedFileSetActionRequest
) -> _PauseTarget:
    provider, cache_key = action_request.provider, action_request.cache_key
    cached_file_set = await _require_desired_cached_file_set(
        database_session, action_request.inference_node_id, provider, cache_key
    )
    observed_directory = await database_session.get(
        ObservedInferenceNodeCachedFileSetRow,
        (action_request.inference_node_id, provider, cache_key),
    )
    return _PauseTarget(
        row=cached_file_set,
        words=f"The download of cached file set {provider}/{cache_key}",
        observed_phase=observed_directory.phase if observed_directory is not None else None,
        audit_kind="cached-file-set",
        audit_id=f"{provider}/{cache_key}",
        parameters={
            "cache_key": cache_key,
            "provider": provider,
            "content_kind": cached_file_set.content_kind,
        },
    )


async def _model_image_pause_target(
    database_session: AsyncSession, action_request: ModelImageActionRequest
) -> _PauseTarget:
    model_image_id = action_request.model_image_id
    desired_image = await _require_desired_model_image(
        database_session, action_request.inference_node_id, model_image_id
    )
    observed_image = await database_session.scalar(
        select(ObservedInferenceNodeModelImageRow).where(
            ObservedInferenceNodeModelImageRow.inference_node_id == action_request.inference_node_id,
            or_(
                ObservedInferenceNodeModelImageRow.model_image_id == model_image_id,
                ObservedInferenceNodeModelImageRow.image_reference == desired_image.image_reference,
            ),
        )
    )
    return _PauseTarget(
        row=desired_image,
        words=f"The download of model image {model_image_id}",
        observed_phase=observed_image.phase if observed_image is not None else None,
        audit_kind="model-image",
        audit_id=model_image_id,
        parameters={"model_image_id": model_image_id},
    )


@router.post(
    "/cached-file-sets/pause",
    responses=_PAUSE_RESPONSES,
    **admin_ui(audited("cached-file-set.pause")),
)
async def pause_cached_file_set_download(
    pause_request: CachedFileSetActionRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelArtifactPauseResponse:
    """Pause the download of one cached file set on an inference node (a model weight or
    a set of benchmark files), to give another download the node's bandwidth and disk.

    The node stops the download at once and keeps every byte it downloaded; a paused
    download takes no download slot, so the next queued one starts. The pause is kept
    in the desired state (it survives a node restart) and in the audit log. The set is
    listed with display_state kind "paused" ("Pausing" until the node applied the
    revision answered, then "Paused") and its paused_at; a deploy that needs it waits
    until it is resumed. Resume it with POST /api/v1/inference-nodes/cached-file-sets/resume;
    nothing else resumes it (a new download request or a deploy keeps the pause). A
    running model is not affected: only a download that is not finished can be paused.
    A set already paused answers changed false. Refused with 409 when the set is already
    downloaded, and with 404 when the node, the provider or the set is not there. The
    provider and cache key come from GET /api/v1/inference-nodes/model-artifacts/list.
    """
    target = await _cached_file_set_pause_target(database_session, pause_request)
    return await _set_download_pause(
        database_session,
        request,
        _authenticated_user,
        pause_request.inference_node_id,
        target,
        paused=True,
        action="cached-file-set.pause",
        route="/api/v1/inference-nodes/cached-file-sets/pause",
    )


@router.post(
    "/cached-file-sets/resume",
    responses={status.HTTP_404_NOT_FOUND: _PAUSE_RESPONSES[status.HTTP_404_NOT_FOUND]},
    **admin_ui(audited("cached-file-set.resume")),
)
async def resume_cached_file_set_download(
    resume_request: CachedFileSetActionRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelArtifactPauseResponse:
    """Resume the paused download of one cached file set on an inference node.

    The node continues the download from the bytes it kept. Recorded in the audit log. A
    set that is not paused answers changed false. Refused with 404 when the node, the
    provider or the set is not there. The provider and cache key come from
    GET /api/v1/inference-nodes/model-artifacts/list.
    """
    target = await _cached_file_set_pause_target(database_session, resume_request)
    return await _set_download_pause(
        database_session,
        request,
        _authenticated_user,
        resume_request.inference_node_id,
        target,
        paused=False,
        action="cached-file-set.resume",
        route="/api/v1/inference-nodes/cached-file-sets/resume",
    )


@router.post(
    "/model-artifacts/model-images/pause",
    responses=_PAUSE_RESPONSES,
    **admin_ui(audited("model-image.pause")),
)
async def pause_model_image_pull(
    pause_request: ModelImageActionRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelArtifactPauseResponse:
    """Pause the download of one model image on an inference node, to give another
    download the node's bandwidth.

    The node stops the pull at once; the container runtime keeps the layers it
    finished, and a paused pull takes no pull slot. The pause is kept in the desired
    state and in the audit log. The image is listed with display_state kind "paused"
    ("Pausing" until the node applied the revision answered) and its paused_at; a deploy
    that needs it waits until it is resumed. Resume it with
    POST /api/v1/inference-nodes/model-artifacts/model-images/resume; nothing else resumes
    it (a new download request or a deploy keeps the pause). No container is paused: a
    running model is not affected, since only a download that is not finished can be
    paused. An image already
    paused answers changed false. Refused with 409 when the image is already downloaded,
    and with 404 when the node or the image is not there. The model image ids come from
    GET /api/v1/inference-nodes/model-artifacts/list.
    """
    target = await _model_image_pause_target(database_session, pause_request)
    return await _set_download_pause(
        database_session,
        request,
        _authenticated_user,
        pause_request.inference_node_id,
        target,
        paused=True,
        action="model-image.pause",
        route="/api/v1/inference-nodes/model-artifacts/model-images/pause",
    )


@router.post(
    "/model-artifacts/model-images/resume",
    responses={status.HTTP_404_NOT_FOUND: _PAUSE_RESPONSES[status.HTTP_404_NOT_FOUND]},
    **admin_ui(audited("model-image.resume")),
)
async def resume_model_image_pull(
    resume_request: ModelImageActionRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.MODEL_ARTIFACTS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelArtifactPauseResponse:
    """Resume the paused download of one model image on an inference node.

    The node pulls the image again; the layers it finished before the pause are not
    downloaded again. Recorded in the audit log. An image that is not paused answers
    changed false. Refused with 404 when the node or the image is not there. The model
    image ids come from GET /api/v1/inference-nodes/model-artifacts/list.
    """
    target = await _model_image_pause_target(database_session, resume_request)
    return await _set_download_pause(
        database_session,
        request,
        _authenticated_user,
        resume_request.inference_node_id,
        target,
        paused=False,
        action="model-image.resume",
        route="/api/v1/inference-nodes/model-artifacts/model-images/resume",
    )
