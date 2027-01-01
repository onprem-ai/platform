"""Prune: get disk space back on a machine by removing the cached filesets and model
images no replica uses, least recently used first.

The decision (what goes, in which order, how much) is the control plane's; the removal is
the node's, the same as for the remove routes: the items leave the node's desired state,
and the node deletes their files once it applies the revision without them. What the
platform did not download (other images, volumes, build cache) is never pruned here.

Two callers: the operator's route below, and the automatic cleanup, which prunes a node
whose filesystem of cached filesets reached AUTOMATIC_CLEANUP_START_PERCENT down to
AUTOMATIC_CLEANUP_STOP_PERCENT when the setting is on.
"""

from __future__ import annotations

import asyncio
import logging
import math
import uuid
from collections.abc import Sequence
from datetime import UTC, datetime, timedelta
from typing import Annotated, Literal

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field, model_validator
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.audit import (
    Actor,
    AuditTarget,
    AuditTrigger,
    SystemActor,
    UserActor,
    record_audit,
)
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.error_reports.seed import record_error_report
from control_plane.error_detail import ErrorDetailView
from control_plane.inference_node_administrative_state import InferenceNodeAdministrativeState
from control_plane.model_weights import (
    MODEL_WEIGHTS_STORAGE_KIND,
    StorageInventoryEntry,
    announce_desired_state_change,
    drop_desired_cached_file_set,
    drop_desired_model_image,
)
from control_plane.models import (
    ControlPlaneNodeRow,
    ControlPlaneSettingsRow,
    DesiredInferenceNodeCachedFileSetProfileRequestRow,
    DesiredInferenceNodeCachedFileSetRow,
    DesiredInferenceNodeModelImageRequestRow,
    DesiredInferenceNodeModelImageRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaModelImageRow,
    DesiredInferenceServiceReplicaRow,
    InferenceNodeHardwareIdentityRow,
    InferenceNodeRow,
    ObservedInferenceNodeCachedFileSetRow,
    ObservedInferenceNodeDiskUseRow,
    ObservedInferenceNodeModelImageRow,
)
from control_plane.permissions import Permission
from control_plane.schemas import User
from control_plane.stored_moments import as_utc

logger = logging.getLogger(__name__)

router = APIRouter(prefix="/api/v1/disk-usage", tags=["disk usage"])

#: What was used or requested this recently is never pruned: a model taken down this
#: week is likely deployed again, and downloading it again costs hours.
KEPT_WHEN_USED_WITHIN = timedelta(days=7)
AUTOMATIC_CLEANUP_START_PERCENT = 90.0
AUTOMATIC_CLEANUP_STOP_PERCENT = 80.0

PruneItemType = Literal["cached-fileset", "model-image"]


class DiskUsagePruneRequest(BaseModel):
    """The machine to prune and how much to free."""

    model_config = ConfigDict(extra="forbid")

    machine_id: str | None = Field(default=None, description="The machine's /etc/machine-id.")
    inference_node_id: uuid.UUID | None = Field(
        default=None, description="Or: the machine this inference node runs on."
    )
    control_plane_node_id: uuid.UUID | None = Field(
        default=None, description="Or: the machine this control plane node runs on."
    )
    free_bytes: int | None = Field(
        default=None, gt=0, description="Stop once this many bytes are expected to be freed."
    )
    until_used_percent: float | None = Field(
        default=None,
        ge=0,
        le=100,
        description=(
            "Stop once the filesystem holding the cached filesets is expected to be this "
            "full, in percent. Model images count toward it only when they are on the "
            "same filesystem."
        ),
    )
    dry_run: bool = Field(
        default=False,
        description="true: remove nothing, answer what a real call would remove.",
    )

    @model_validator(mode="after")
    def _one_machine_at_most_one_target(self) -> DiskUsagePruneRequest:
        named = [each for each in (self.machine_id, self.inference_node_id, self.control_plane_node_id) if each]
        if len(named) != 1:
            raise ValueError(
                "Name exactly one of machine_id, inference_node_id and control_plane_node_id; "
                f"this request named {len(named)}."
            )
        if self.free_bytes is not None and self.until_used_percent is not None:
            raise ValueError(
                "Name at most one target, free_bytes or until_used_percent; without one, "
                "everything that may go is removed."
            )
        return self


class PruneItem(BaseModel):
    """One cached fileset or model image, in prune order."""

    model_config = ConfigDict(extra="forbid", strict=True)

    type: PruneItemType
    inference_node_id: uuid.UUID
    provider: str | None = Field(description="Of a cached fileset; null for a model image.")
    cache_key: str | None = Field(description="Of a cached fileset; null for a model image.")
    model_image_id: str | None = Field(description="Of a model image; null for a cached fileset.")
    expected_freed_bytes: int = Field(
        description="Its last reported size: of a cached fileset the bytes it shares with no other."
    )
    last_used_at: datetime | None = Field(
        description="When a replica that used it was last released; null: not since recorded."
    )
    requested_at: datetime = Field(description="When it was last asked for: a download, a deploy, a benchmark.")
    expected_freed_bytes_so_far: int = Field(description="This item and every one before it.")


class DiskUsagePruneResponse(BaseModel):
    """What a prune removed, or with dry_run would remove, in prune order."""

    model_config = ConfigDict(extra="forbid", strict=True)

    dry_run: bool
    machine_id: str | None
    inference_node_ids: list[uuid.UUID]
    device: str | None = Field(
        description="The filesystem holding the cached filesets; null when not reported."
    )
    used_percent: float | None = Field(description="How full it was, as last reported.")
    target_freed_bytes: int | None = Field(
        description="What the target asks to free; null without a target: everything that may go."
    )
    expected_freed_bytes: int
    target_reached: bool
    items: list[PruneItem]
    kept_in_use: int = Field(description="Items kept: a replica the desired state places uses them.")
    kept_recently_used: int = Field(description="Items kept: used or requested in the last 7 days.")
    desired_state_revisions: dict[str, int] = Field(
        description=(
            "Per inference node, the desired state revision without the removed items: the "
            "node deleted them once its applied_desired_state_revision reaches it. Empty "
            "for a dry run or when nothing was removed."
        )
    )


class _Candidate(BaseModel):
    """An item that may be pruned, with the desired row that removes it."""

    model_config = ConfigDict(extra="forbid", arbitrary_types_allowed=True)

    item: PruneItem
    on_weights_filesystem: bool
    desired_row: DesiredInferenceNodeCachedFileSetRow | DesiredInferenceNodeModelImageRow


class _Pruned(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    response: DiskUsagePruneResponse
    changed_inference_node_ids: list[uuid.UUID]


async def nodes_of_machine(
    database_session: AsyncSession, prune_request: DiskUsagePruneRequest
) -> tuple[str | None, list[InferenceNodeRow]]:
    """The machine a request names, and the inference nodes registered on it."""
    machine_id = prune_request.machine_id
    if prune_request.inference_node_id is not None:
        machine_id = await database_session.scalar(
            select(InferenceNodeHardwareIdentityRow.machine_id).where(
                InferenceNodeHardwareIdentityRow.inference_node_id == prune_request.inference_node_id
            )
        )
        if machine_id is None:
            node = await database_session.get(InferenceNodeRow, prune_request.inference_node_id)
            if node is None or node.administrative_state == InferenceNodeAdministrativeState.REMOVED:
                raise _no_such_machine()
            return None, [node]
    elif prune_request.control_plane_node_id is not None:
        control_plane_node = await database_session.get(
            ControlPlaneNodeRow, prune_request.control_plane_node_id
        )
        if control_plane_node is None:
            raise _no_such_machine()
        machine_id = control_plane_node.machine_id
        if machine_id is None:
            return None, []
    nodes = (
        await database_session.scalars(
            select(InferenceNodeRow)
            .join(
                InferenceNodeHardwareIdentityRow,
                InferenceNodeHardwareIdentityRow.inference_node_id == InferenceNodeRow.inference_node_id,
            )
            .where(
                InferenceNodeHardwareIdentityRow.machine_id == machine_id,
                InferenceNodeRow.administrative_state != InferenceNodeAdministrativeState.REMOVED,
            )
            .order_by(InferenceNodeRow.inference_node_id)
        )
    ).all()
    if not nodes and prune_request.machine_id is not None:
        known = await database_session.scalar(
            select(ControlPlaneNodeRow.control_plane_node_id).where(
                ControlPlaneNodeRow.machine_id == machine_id
            )
        )
        if known is None:
            raise _no_such_machine()
    return machine_id, list(nodes)


def _no_such_machine() -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_404_NOT_FOUND,
        detail=(
            "No machine the platform runs on has this id. "
            "disk_usage_read, operation list, lists every machine with its ids."
        ),
    )


def _weights_storage(node: InferenceNodeRow) -> StorageInventoryEntry | None:
    return next(
        (
            StorageInventoryEntry.model_validate(each)
            for each in node.storage_inventory or []
            if each.get("kind") == MODEL_WEIGHTS_STORAGE_KIND
        ),
        None,
    )


def used_percent_of(storage: StorageInventoryEntry) -> float:
    """As the inference node computes it: of what an unprivileged writer can use."""
    usable = storage.used_bytes + storage.available_bytes
    return 100 * storage.used_bytes / usable if usable else 0.0


async def _candidates(
    database_session: AsyncSession,
    nodes: Sequence[InferenceNodeRow],
    weights_device: str | None,
    now: datetime,
) -> tuple[list[_Candidate], int, int]:
    """Every item with bytes on disk that no replica uses and that was not used in the
    last 7 days, in prune order; and how many were kept for each reason."""
    node_ids = [node.inference_node_id for node in nodes]
    weights_device_of = {
        node.inference_node_id: (storage.device if (storage := _weights_storage(node)) else None)
        for node in nodes
    }
    mounted = set(
        (
            await database_session.execute(
                select(
                    DesiredInferenceServiceReplicaRow.inference_node_id,
                    DesiredInferenceServiceReplicaCachedFileSetMountRow.cached_file_set_path,
                ).join(
                    DesiredInferenceServiceReplicaRow,
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id
                    == DesiredInferenceServiceReplicaCachedFileSetMountRow.inference_service_replica_id,
                )
                .where(DesiredInferenceServiceReplicaRow.inference_node_id.in_(node_ids))
            )
        ).tuples().all()
    )
    images_run = set(
        (
            await database_session.execute(
                select(
                    DesiredInferenceServiceReplicaRow.inference_node_id,
                    DesiredInferenceServiceReplicaModelImageRow.model_image_id,
                ).join(
                    DesiredInferenceServiceReplicaRow,
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id
                    == DesiredInferenceServiceReplicaModelImageRow.inference_service_replica_id,
                )
                .where(DesiredInferenceServiceReplicaRow.inference_node_id.in_(node_ids))
            )
        ).tuples().all()
    )
    # A repeated request (another profile, a download asked for again) updates its request
    # row, not the set's own row: the newest of them is when it was last asked for.
    fileset_requested = {
        (node_id, provider, cache_key): as_utc(latest)
        for node_id, provider, cache_key, latest in (
            await database_session.execute(
                select(
                    DesiredInferenceNodeCachedFileSetProfileRequestRow.inference_node_id,
                    DesiredInferenceNodeCachedFileSetProfileRequestRow.provider,
                    DesiredInferenceNodeCachedFileSetProfileRequestRow.cache_key,
                    func.max(DesiredInferenceNodeCachedFileSetProfileRequestRow.requested_at),
                )
                .where(DesiredInferenceNodeCachedFileSetProfileRequestRow.inference_node_id.in_(node_ids))
                .group_by(
                    DesiredInferenceNodeCachedFileSetProfileRequestRow.inference_node_id,
                    DesiredInferenceNodeCachedFileSetProfileRequestRow.provider,
                    DesiredInferenceNodeCachedFileSetProfileRequestRow.cache_key,
                )
            )
        ).tuples().all()
    }
    image_requested = {
        (node_id, model_image_id): as_utc(latest)
        for node_id, model_image_id, latest in (
            await database_session.execute(
                select(
                    DesiredInferenceNodeModelImageRequestRow.inference_node_id,
                    DesiredInferenceNodeModelImageRequestRow.model_image_id,
                    func.max(DesiredInferenceNodeModelImageRequestRow.requested_at),
                )
                .where(DesiredInferenceNodeModelImageRequestRow.inference_node_id.in_(node_ids))
                .group_by(
                    DesiredInferenceNodeModelImageRequestRow.inference_node_id,
                    DesiredInferenceNodeModelImageRequestRow.model_image_id,
                )
            )
        ).tuples().all()
    }
    observed_filesets = {
        (each.inference_node_id, each.provider, each.cache_key): each
        for each in await database_session.scalars(
            select(ObservedInferenceNodeCachedFileSetRow).where(
                ObservedInferenceNodeCachedFileSetRow.inference_node_id.in_(node_ids),
                ObservedInferenceNodeCachedFileSetRow.cache_key.is_not(None),
            )
        )
    }
    observed_images = (
        await database_session.scalars(
            select(ObservedInferenceNodeModelImageRow).where(
                ObservedInferenceNodeModelImageRow.inference_node_id.in_(node_ids)
            )
        )
    ).all()
    image_device_of = dict(
        (
            await database_session.execute(
                select(ObservedInferenceNodeDiskUseRow.inference_node_id, ObservedInferenceNodeDiskUseRow.device).where(
                    ObservedInferenceNodeDiskUseRow.inference_node_id.in_(node_ids),
                    ObservedInferenceNodeDiskUseRow.type == "container-images",
                )
            )
        ).tuples().all()
    )

    found: list[tuple[PruneItem, bool, DesiredInferenceNodeCachedFileSetRow | DesiredInferenceNodeModelImageRow]] = []
    kept_in_use = kept_recently_used = 0
    kept_after = now - KEPT_WHEN_USED_WITHIN

    def consider(
        item: PruneItem,
        in_use: bool,
        on_weights_filesystem: bool,
        row: DesiredInferenceNodeCachedFileSetRow | DesiredInferenceNodeModelImageRow,
    ) -> None:
        nonlocal kept_in_use, kept_recently_used
        if in_use:
            kept_in_use += 1
        elif _recency(item) > kept_after:
            kept_recently_used += 1
        else:
            found.append((item, on_weights_filesystem, row))

    for fileset in await database_session.scalars(
        select(DesiredInferenceNodeCachedFileSetRow).where(
            DesiredInferenceNodeCachedFileSetRow.inference_node_id.in_(node_ids)
        )
    ):
        observed = observed_filesets.get((fileset.inference_node_id, fileset.provider, fileset.cache_key))
        if observed is None or not observed.size_bytes:
            continue
        freed = observed.size_bytes if observed.unshared_size_bytes is None else observed.unshared_size_bytes
        consider(
            PruneItem(
                type="cached-fileset",
                inference_node_id=fileset.inference_node_id,
                provider=fileset.provider,
                cache_key=fileset.cache_key,
                model_image_id=None,
                expected_freed_bytes=freed,
                last_used_at=as_utc(observed.last_used_at),
                requested_at=_latest(
                    as_utc(fileset.requested_at),
                    fileset_requested.get((fileset.inference_node_id, fileset.provider, fileset.cache_key)),
                ),
                expected_freed_bytes_so_far=0,
            ),
            (fileset.inference_node_id, f"{fileset.provider}/{fileset.cache_key}") in mounted,
            weights_device is None or weights_device_of[fileset.inference_node_id] == weights_device,
            fileset,
        )
    for image in await database_session.scalars(
        select(DesiredInferenceNodeModelImageRow).where(
            DesiredInferenceNodeModelImageRow.inference_node_id.in_(node_ids)
        )
    ):
        observed_image = next(
            (
                each
                for each in observed_images
                if each.inference_node_id == image.inference_node_id
                and (each.model_image_id == image.model_image_id or each.image_reference == image.image_reference)
            ),
            None,
        )
        if observed_image is None or not observed_image.size_bytes:
            continue
        image_device = image_device_of.get(image.inference_node_id)
        consider(
            PruneItem(
                type="model-image",
                inference_node_id=image.inference_node_id,
                provider=None,
                cache_key=None,
                model_image_id=image.model_image_id,
                expected_freed_bytes=observed_image.size_bytes,
                last_used_at=as_utc(observed_image.last_used_at),
                requested_at=_latest(
                    as_utc(image.requested_at),
                    image_requested.get((image.inference_node_id, image.model_image_id)),
                ),
                expected_freed_bytes_so_far=0,
            ),
            (image.inference_node_id, image.model_image_id) in images_run,
            weights_device is not None and image_device == weights_device,
            image,
        )
    # Least recently used first; of two used alike, the larger first, so fewer go.
    found.sort(
        key=lambda each: (
            _recency(each[0]),
            -each[0].expected_freed_bytes,
            each[0].type,
            each[0].provider or "",
            each[0].cache_key or each[0].model_image_id or "",
        )
    )
    return (
        [
            _Candidate(item=item, on_weights_filesystem=on_weights, desired_row=row)
            for item, on_weights, row in found
        ],
        kept_in_use,
        kept_recently_used,
    )


def _latest(first: datetime, second: datetime | None) -> datetime:
    return first if second is None else max(first, second)


def _recency(item: PruneItem) -> datetime:
    """When it was last used or asked for, whichever is later: a set downloaded
    yesterday and never used yet is as new as one used yesterday."""
    if item.last_used_at is None:
        return item.requested_at
    return max(item.last_used_at, item.requested_at)


async def prune_machine(
    database_session: AsyncSession,
    *,
    machine_id: str | None,
    nodes: Sequence[InferenceNodeRow],
    free_bytes: int | None,
    until_used_percent: float | None,
    dry_run: bool,
    actor: Actor,
    trigger: AuditTrigger,
    now: datetime,
) -> _Pruned:
    """Choose what to prune and, without dry_run, take it out of the desired state and
    audit it in the caller's transaction. The caller commits and announces the new
    desired state of every changed node."""
    if not dry_run:
        # The nodes locked in the order a deploy locks them: a deploy that starts using
        # an item commits before this reads what is in use, or waits until this commits.
        await database_session.execute(
            select(InferenceNodeRow.inference_node_id)
            .where(InferenceNodeRow.inference_node_id.in_([node.inference_node_id for node in nodes]))
            .order_by(InferenceNodeRow.inference_node_id)
            .with_for_update()
        )
    if until_used_percent is not None:
        for node in nodes:
            if await removal_pending(database_session, node.inference_node_id):
                raise HTTPException(
                    status_code=status.HTTP_409_CONFLICT,
                    detail=(
                        "Nothing was removed: the inference node is still deleting what an "
                        "earlier prune or removal took out, and how full its disk is still "
                        "counts those files, so until_used_percent would remove too much.\n"
                        "Fix: retry once disk_usage_read no longer shows them, or name "
                        "free_bytes instead."
                    ),
                )
    storages = [
        (as_utc(node.latest_snapshot_at), storage)
        for node in nodes
        if (storage := _weights_storage(node)) is not None and storage.error is None
    ]
    # Of several registrations on one machine, the newest report stands.
    storage = max(storages, key=lambda each: each[0] or datetime.min.replace(tzinfo=UTC))[1] if storages else None
    if until_used_percent is not None and storage is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "Nothing was removed: how full the filesystem of the cached filesets is has "
                "not been reported yet, so until_used_percent cannot be turned into bytes.\n"
                "Fix: name free_bytes instead, or retry once the inference node is connected."
            ),
        )
    target: int | None = free_bytes
    if until_used_percent is not None and storage is not None:
        usable = storage.used_bytes + storage.available_bytes
        target = max(0, storage.used_bytes - math.floor(until_used_percent / 100 * usable))
    candidates, kept_in_use, kept_recently_used = await _candidates(
        database_session, nodes, storage.device if storage else None, now
    )
    chosen: list[_Candidate] = []
    freed = 0
    for candidate in candidates:
        if target is not None and freed >= target:
            break
        if until_used_percent is not None and not candidate.on_weights_filesystem:
            continue
        freed += candidate.item.expected_freed_bytes
        chosen.append(
            candidate.model_copy(
                update={"item": candidate.item.model_copy(update={"expected_freed_bytes_so_far": freed})}
            )
        )
    changed: list[uuid.UUID] = []
    if not dry_run and chosen:
        for candidate in chosen:
            if isinstance(candidate.desired_row, DesiredInferenceNodeCachedFileSetRow):
                await drop_desired_cached_file_set(database_session, candidate.desired_row)
            else:
                await drop_desired_model_image(database_session, candidate.desired_row)
        changed = sorted({candidate.item.inference_node_id for candidate in chosen})
        await record_audit(
            database_session,
            action="disk-usage.prune",
            trigger=trigger,
            actor=actor,
            inference_node_id=changed[0] if len(changed) == 1 else None,
            targets=[AuditTarget(kind="inference-node", id=str(each)) for each in changed],
            parameters={
                "machine_id": machine_id,
                "free_bytes": free_bytes,
                "until_used_percent": until_used_percent,
                "expected_freed_bytes": freed,
                "removed": [
                    f"{each.item.type} {each.item.inference_node_id} "
                    f"{each.item.model_image_id or f'{each.item.provider}/{each.item.cache_key}'}"
                    for each in chosen
                ],
            },
            outcome="succeeded",
        )
    return _Pruned(
        response=DiskUsagePruneResponse(
            dry_run=dry_run,
            machine_id=machine_id,
            inference_node_ids=[node.inference_node_id for node in nodes],
            device=storage.device if storage else None,
            used_percent=round(used_percent_of(storage), 1) if storage else None,
            target_freed_bytes=target,
            expected_freed_bytes=freed,
            target_reached=target is None or freed >= target,
            items=[candidate.item for candidate in chosen],
            kept_in_use=kept_in_use,
            kept_recently_used=kept_recently_used,
            desired_state_revisions={},
        ),
        changed_inference_node_ids=changed,
    )


@router.post(
    "/prune",
    responses={
        status.HTTP_404_NOT_FOUND: {"description": "No machine the platform runs on has this id."},
        status.HTTP_409_CONFLICT: {
            "description": "Nothing was removed: until_used_percent, but the filesystem was not reported yet."
        },
    },
    **audited("disk-usage.prune"),
)
async def prune_disk_usage(
    prune_request: DiskUsagePruneRequest,
    request: Request,
    user: Annotated[User, Depends(require_permission(Permission.MODEL_ARTIFACTS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> DiskUsagePruneResponse:
    """Get disk space back on one machine: remove the cached filesets and model images no
    replica uses and nobody used or requested in the last 7 days, least recently used
    first, until the target is reached; without a target, all of them. dry_run=true
    removes nothing and answers the same list: preview before removing.

    The items leave the inference node's desired state; the node deletes their files once
    it applies the revision answered (desired_state_revisions), so sizes are expected, not
    yet freed. A deploy that needs a removed item downloads it again from its source.
    Other images, volumes and build cache are never touched. One audit record per prune.
    What fills the machine: disk_usage_read."""
    machine_id, nodes = await nodes_of_machine(database_session, prune_request)
    pruned = await prune_machine(
        database_session,
        machine_id=machine_id,
        nodes=nodes,
        free_bytes=prune_request.free_bytes,
        until_used_percent=prune_request.until_used_percent,
        dry_run=prune_request.dry_run,
        actor=UserActor.of(user),
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/disk-usage/prune",
                "request_id": str(uuid.uuid4()),
            },
        ),
        now=datetime.now(UTC),
    )
    if not pruned.changed_inference_node_ids:
        return pruned.response
    await database_session.commit()
    revisions: dict[str, int] = {}
    for inference_node_id in pruned.changed_inference_node_ids:
        await announce_desired_state_change(request, inference_node_id)
        revisions[str(inference_node_id)] = await _desired_state_revision(database_session, inference_node_id)
    logger.info(
        "Disk usage pruned: machine_id=%s inference_node_ids=%s items=%d expected_freed_bytes=%d",
        machine_id,
        ",".join(str(each) for each in pruned.changed_inference_node_ids),
        len(pruned.response.items),
        pruned.response.expected_freed_bytes,
    )
    return pruned.response.model_copy(update={"desired_state_revisions": revisions})


async def _desired_state_revision(database_session: AsyncSession, inference_node_id: uuid.UUID) -> int:
    """Read fresh: the push builds and stores the revision in a session of its own."""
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


_AUTOMATIC_TRIGGER = AuditTrigger(
    kind="internal", context={"function": "control_plane.disk_usage_prune.AutomaticDiskCleanup"}
)


class AutomaticDiskCleanup:
    """Prunes a node whose filesystem of cached filesets reached 90% down to 80%, after
    each of its snapshots, when the setting is on.

    A prune waits until the node shows the result of the one before: it no longer
    reports an item the desired state dropped. Before that, its figures still count the files being deleted, and a second prune
    would remove more than the target needs."""

    def __init__(self, database_sessions: async_sessionmaker[AsyncSession]) -> None:
        self._database_sessions = database_sessions
        # Snapshots of one node arrive on the instance holding its stream, one after
        # another; the lock keeps a slow prune from overlapping the next snapshot's.
        self._locks: dict[uuid.UUID, asyncio.Lock] = {}

    async def after_snapshot(self, inference_node_id: uuid.UUID) -> bool:
        """Prune when due; True when the node's desired state changed and is to be pushed.
        Never raises: a failure is logged and reported, and the next snapshot tries again."""
        lock = self._locks.setdefault(inference_node_id, asyncio.Lock())
        if lock.locked():
            return False
        async with lock:
            try:
                return await self._clean_up(inference_node_id)
            except Exception as exc:
                error_report_id = await record_error_report(
                    domain="disk-usage",
                    operation="automatic-cleanup",
                    error=ErrorDetailView(
                        code="automatic-disk-cleanup-failed",
                        message=f"The automatic disk cleanup failed ({type(exc).__name__}): {exc}",
                        retryable=True,
                        context={},
                    ),
                    exception=exc,
                    involved_object_ids={"inference_node_id": str(inference_node_id)},
                    request_capture=None,
                    authenticated_user_id=None,
                    client_ip=None,
                )
                logger.exception(
                    "The automatic disk cleanup of inference node %s failed; error_report_id=%s",
                    inference_node_id,
                    error_report_id,
                )
                return False

    async def _clean_up(self, inference_node_id: uuid.UUID) -> bool:
        async with self._database_sessions() as database_session:
            enabled = await database_session.scalar(
                select(ControlPlaneSettingsRow.automatic_disk_cleanup_enabled).limit(1)
            )
            if not enabled:
                return False
            node = await database_session.get(InferenceNodeRow, inference_node_id)
            if node is None or node.administrative_state == InferenceNodeAdministrativeState.REMOVED:
                return False
            storage = _weights_storage(node)
            if storage is None or storage.error is not None:
                return False
            if used_percent_of(storage) < AUTOMATIC_CLEANUP_START_PERCENT:
                return False
            if await removal_pending(database_session, inference_node_id):
                return False
            pruned = await prune_machine(
                database_session,
                machine_id=await database_session.scalar(
                    select(InferenceNodeHardwareIdentityRow.machine_id).where(
                        InferenceNodeHardwareIdentityRow.inference_node_id == inference_node_id
                    )
                ),
                nodes=[node],
                free_bytes=None,
                until_used_percent=AUTOMATIC_CLEANUP_STOP_PERCENT,
                dry_run=False,
                actor=SystemActor(),
                trigger=_AUTOMATIC_TRIGGER,
                now=datetime.now(UTC),
            )
            if not pruned.changed_inference_node_ids:
                return False
            await database_session.commit()
        logger.info(
            "Automatic disk cleanup: inference_node_id=%s used_percent=%.1f items=%d "
            "expected_freed_bytes=%d target_reached=%s",
            inference_node_id,
            pruned.response.used_percent or 0.0,
            len(pruned.response.items),
            pruned.response.expected_freed_bytes,
            pruned.response.target_reached,
        )
        return True


async def removal_pending(database_session: AsyncSession, inference_node_id: uuid.UUID) -> bool:
    """The node still reports a cached fileset or model image its desired state no longer
    names: from the commit of a removal until the node's snapshot shows the files gone.
    Its applied revision is no measure: it waits for every download too, and a download
    may be what waits for the space."""
    dropped_fileset = await database_session.scalar(
        select(ObservedInferenceNodeCachedFileSetRow.cache_key)
        .outerjoin(
            DesiredInferenceNodeCachedFileSetRow,
            (DesiredInferenceNodeCachedFileSetRow.inference_node_id == ObservedInferenceNodeCachedFileSetRow.inference_node_id)
            & (DesiredInferenceNodeCachedFileSetRow.provider == ObservedInferenceNodeCachedFileSetRow.provider)
            & (DesiredInferenceNodeCachedFileSetRow.cache_key == ObservedInferenceNodeCachedFileSetRow.cache_key),
        )
        .where(
            ObservedInferenceNodeCachedFileSetRow.inference_node_id == inference_node_id,
            ObservedInferenceNodeCachedFileSetRow.cache_key.is_not(None),
            DesiredInferenceNodeCachedFileSetRow.cache_key.is_(None),
        )
        .limit(1)
    )
    if dropped_fileset is not None:
        return True
    desired_images = (
        await database_session.execute(
            select(
                DesiredInferenceNodeModelImageRow.model_image_id,
                DesiredInferenceNodeModelImageRow.image_reference,
            ).where(DesiredInferenceNodeModelImageRow.inference_node_id == inference_node_id)
        )
    ).tuples().all()
    dropped_image = await database_session.scalar(
        select(ObservedInferenceNodeModelImageRow.image_reference)
        .where(
            ObservedInferenceNodeModelImageRow.inference_node_id == inference_node_id,
            ObservedInferenceNodeModelImageRow.model_image_id.is_not(None),
            ObservedInferenceNodeModelImageRow.model_image_id.not_in([each for each, _ in desired_images] or [""]),
            ObservedInferenceNodeModelImageRow.image_reference.not_in(
                [reference for _, reference in desired_images] or [""]
            ),
        )
        .limit(1)
    )
    return dropped_image is not None
