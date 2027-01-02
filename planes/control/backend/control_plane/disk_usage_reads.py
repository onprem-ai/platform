"""What fills the disks of the machines the platform runs on: ``disk-usage/list`` and
``disk-usage/get``.

One machine is one ``/etc/machine-id``: an inference node and a control plane node on one
machine share its disks, so they answer as one machine, each filesystem once. A part of
the disk is a *type* (cached filesets, container images, the control plane's database,
...), owned by one inference node or one control plane node. What a filesystem holds
beyond the platform's types is ``other_bytes``: the operating system, other programs.

The figures come from where they are measured: an inference node's types from its last
snapshot (``observed_inference_node_disk_use``, ``observed_inference_node_cached_file_sets``),
its filesystems from its live telemetry, and this control plane node's from its machine,
measured when asked (``control_plane_machine_disk``).
"""

from __future__ import annotations

import asyncio
import time
import uuid
from collections import defaultdict
from collections.abc import Sequence
from datetime import datetime
from typing import Annotated

from fastapi import APIRouter, Depends, HTTPException, Query, status
from pydantic import BaseModel, ConfigDict, Field, TypeAdapter
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.config import settings
from control_plane.control_plane_machine_disk import (
    ENGINE_TYPES,
    STATE_VOLUME_TYPES,
    DiskUsageType,
    MachineDiskMeasurement,
    measure_this_machine,
)
from control_plane.database import get_session
from control_plane.inference_node_administrative_state import InferenceNodeAdministrativeState
from control_plane.live_channels import SNAPSHOT_CHANNELS
from control_plane.model_weights import MODEL_WEIGHTS_STORAGE_KIND, StorageInventoryEntry
from control_plane.models import (
    ControlPlaneNodeRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaRow,
    InferenceNodeHardwareIdentityRow,
    InferenceNodeRow,
    ObservedInferenceNodeCachedFileSetRow,
    ObservedInferenceNodeDiskUseRow,
)
from control_plane.permissions import Permission
from control_plane.schemas import User
from control_plane.socketio_server import (
    INFERENCE_NODE_INVENTORY_CHANNEL,
    InferenceNodeInventorySnapshot,
)

router = APIRouter(prefix="/api/v1/disk-usage", tags=["disk usage"])

_STRICT = ConfigDict(extra="forbid", strict=True)

LIST_DEFAULT_LIMIT = 20
LIST_MAXIMUM_LIMIT = 100

#: How long one measurement of this control plane node's machine answers again: the
#: engine adds up its stores for every measurement, which takes seconds to minutes.
CONTROL_PLANE_MEASUREMENT_REUSE_SECONDS = 60.0

#: What an inference node measures itself, beside the container engine's types.
INFERENCE_NODE_FOLDER_TYPES: tuple[DiskUsageType, ...] = ("console-logs", "inference-node-data")

#: The first release whose inference node measures its disk use by type and names the
#: filesystem of its cached filesets.
FIRST_RELEASE_REPORTING_DISK_USE = "5.10.11"

#: A stored row's type, checked as the read answers it (the table's check constraint
#: holds the same list).
_STORED_TYPE: TypeAdapter[DiskUsageType] = TypeAdapter(DiskUsageType)


class DiskUseOfType(BaseModel):
    """One type's part of the disk, owned by one inference node or one control plane
    node (exactly one of the two ids is set)."""

    model_config = _STRICT

    type: DiskUsageType
    inference_node_id: uuid.UUID | None
    control_plane_node_id: uuid.UUID | None
    size_bytes: int
    reclaimable_bytes: int = Field(
        description=(
            "What nothing uses now: removing it frees the space, and it is downloaded or made "
            "again when needed. Always 0: console-logs, inference-node-data, database, object-storage, "
            "metrics, and untracked-cached-fileset-directories: directories in the cached "
            "fileset directory the node does not track (copied in by hand, kept from an earlier "
            "installation); nothing downloads them again."
        )
    )
    measured_at: datetime


class UntracedDiskUseOfType(DiskUseOfType):
    """A type whose filesystem is not known, with why."""

    untraced_reason: str


class UnmeasuredTypes(BaseModel):
    """Types one inference node or one control plane node could not measure, for one
    reason; absent from every filesystem and total."""

    model_config = _STRICT

    types: list[DiskUsageType]
    inference_node_id: uuid.UUID | None
    control_plane_node_id: uuid.UUID | None
    error_message: str
    error_report_id: str | None


class DiskUsageFilesystem(BaseModel):
    model_config = _STRICT

    #: The filesystem's device, as the machine's mount table names it.
    device: str
    size_bytes: int
    used_bytes: int
    free_bytes: int
    used_percent: float
    other_bytes: int = Field(
        description=(
            "used_bytes minus the types on it, never below 0: the operating system, other "
            "programs, and any type of types_on_untraced_filesystem that is on it."
        )
    )
    types: list[DiskUseOfType]


class UnmeasuredFilesystem(BaseModel):
    model_config = _STRICT

    #: The device, when the failure names one.
    device: str | None
    error_message: str
    error_report_id: str | None


class DiskUsageMachine(BaseModel):
    model_config = _STRICT

    #: The machine's /etc/machine-id; None when neither plane on it reported one.
    machine_id: str | None
    hostname: str
    inference_node_ids: list[uuid.UUID]
    control_plane_node_ids: list[uuid.UUID]
    filesystems: list[DiskUsageFilesystem]
    types_on_untraced_filesystem: list[UntracedDiskUseOfType] = Field(
        description=(
            "Types whose filesystem is not known, each with untraced_reason. Their "
            "bytes are inside some filesystem's other_bytes. One container engine serves a machine: "
            "with a control plane node on it, the engine's types are its, never repeated "
            "under the inference node."
        )
    )
    unmeasured_filesystems: list[UnmeasuredFilesystem] = Field(
        description="Filesystems that were not measured, with why; absent from filesystems."
    )
    unmeasured_types: list[UnmeasuredTypes]
    platform_size_bytes: int = Field(
        description="What the platform's measured types hold together, on every filesystem."
    )
    platform_reclaimable_bytes: int = Field(
        description="What of platform_size_bytes nothing uses now; by type in filesystems."
    )


class DiskUsageListTypeSizes(BaseModel):
    model_config = _STRICT

    type: DiskUsageType
    size_bytes: int | None = Field(
        description="null: not measured on this machine; get says why in unmeasured_types."
    )
    reclaimable_bytes: int | None = Field(description="null with size_bytes.")


class DiskUsageLeastFreeFilesystem(BaseModel):
    """The filesystem holding the platform's types with the least free space."""

    model_config = _STRICT

    device: str
    size_bytes: int
    free_bytes: int
    used_percent: float


class DiskUsageListRow(BaseModel):
    """One machine; disk-usage/get answers it in full, by any of its ids."""

    model_config = _STRICT

    machine_id: str | None
    hostname: str
    inference_node_ids: list[uuid.UUID]
    control_plane_node_ids: list[uuid.UUID]
    least_free_filesystem: DiskUsageLeastFreeFilesystem | None = Field(
        description=(
            "Of the filesystems holding the platform's types, the one with the least free "
            "space; null when none was traced. The list is ordered by its free_bytes, least "
            "free first."
        )
    )
    platform_size_bytes: int = Field(
        description="What the platform's measured types hold together, on every filesystem."
    )
    platform_reclaimable_bytes: int = Field(
        description="What of platform_size_bytes nothing uses now; get: by type, with what removing costs."
    )
    measured_at: datetime | None = Field(
        description="The oldest measurement in the row; null when nothing was measured."
    )
    type_sizes: DiskUsageListTypeSizes | None = Field(
        description="The sizes of the type asked for with type; null without it."
    )


class DiskUsageListResponse(BaseModel):
    model_config = _STRICT

    machines: list[DiskUsageListRow]
    #: How many machines there are, on every page together.
    total: int
    next_cursor: str | None


_control_plane_measurement: tuple[float, MachineDiskMeasurement] | None = None
_control_plane_measurement_lock = asyncio.Lock()


async def _this_control_plane_machine() -> MachineDiskMeasurement:
    """This machine's measurement, measured again when the last one is older than
    CONTROL_PLANE_MEASUREMENT_REUSE_SECONDS; concurrent asks share one measurement."""
    global _control_plane_measurement
    async with _control_plane_measurement_lock:
        now = time.monotonic()
        if (
            _control_plane_measurement is None
            or now - _control_plane_measurement[0] > CONTROL_PLANE_MEASUREMENT_REUSE_SECONDS
        ):
            _control_plane_measurement = (now, await measure_this_machine())
        return _control_plane_measurement[1]


def _machine_key(
    machine_id: str | None,
    inference_node_id: uuid.UUID | None = None,
    control_plane_node_id: uuid.UUID | None = None,
) -> str:
    if machine_id is not None:
        return f"machine/{machine_id}"
    if inference_node_id is not None:
        return f"inference-node/{inference_node_id}"
    return f"control-plane-node/{control_plane_node_id}"


class _MachineParts:
    def __init__(self, machine_id: str | None) -> None:
        self.machine_id = machine_id
        self.hostnames: list[str] = []
        self.inference_node_ids: list[uuid.UUID] = []
        self.control_plane_node_ids: list[uuid.UUID] = []
        self.filesystems: dict[str, tuple[int, int, int, float]] = {}
        self.types: list[tuple[str | None, DiskUseOfType]] = []
        # inference node -> the software version it runs
        self.software_versions: dict[uuid.UUID, str] = {}
        self.unmeasured: list[UnmeasuredFilesystem] = []
        # (inference node, control plane node, error message, error report) -> types
        self.failed: dict[
            tuple[uuid.UUID | None, uuid.UUID | None, str, str | None], list[DiskUsageType]
        ] = {}


def _error_of(stored: dict | None) -> tuple[str | None, str | None]:
    if not stored:
        return None, None
    context = stored.get("context") or {}
    return stored.get("message"), context.get("error_report_id")


async def _assemble(database_session: AsyncSession) -> list[DiskUsageMachine]:
    # Measured before the first query: the engine may take minutes to answer, and no
    # database transaction waits for it.
    this_measurement = await _this_control_plane_machine()
    # A removed registration's last report is not what the machine holds now: a node
    # installed again on the same machine reports it anew.
    nodes = (
        await database_session.scalars(
            select(InferenceNodeRow).where(
                InferenceNodeRow.administrative_state != InferenceNodeAdministrativeState.REMOVED
            )
        )
    ).all()
    machine_ids = dict(
        (
            await database_session.execute(
                select(
                    InferenceNodeHardwareIdentityRow.inference_node_id,
                    InferenceNodeHardwareIdentityRow.machine_id,
                )
            )
        ).tuples().all()
    )
    disk_uses = (await database_session.scalars(select(ObservedInferenceNodeDiskUseRow))).all()
    cached_filesets = (
        await database_session.scalars(select(ObservedInferenceNodeCachedFileSetRow))
    ).all()
    # In use: a replica the desired state places on the node mounts it, as the model
    # artifacts read counts it.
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
            )
        ).tuples().all()
    )
    control_plane_nodes = (await database_session.scalars(select(ControlPlaneNodeRow))).all()
    inventory = InferenceNodeInventorySnapshot.model_validate(
        await SNAPSHOT_CHANNELS[INFERENCE_NODE_INVENTORY_CHANNEL].snapshot(None)
    )
    return machines_of(
        nodes=nodes,
        machine_ids=machine_ids,
        disk_uses=disk_uses,
        cached_filesets=cached_filesets,
        mounted=mounted,
        control_plane_nodes=control_plane_nodes,
        inventory=inventory,
        this_measurement=this_measurement,
        this_control_plane_node_id=settings.control_plane_node_id,
    )


def machines_of(
    *,
    nodes: Sequence[InferenceNodeRow],
    machine_ids: dict[uuid.UUID, str | None],
    disk_uses: Sequence[ObservedInferenceNodeDiskUseRow],
    cached_filesets: Sequence[ObservedInferenceNodeCachedFileSetRow],
    mounted: set[tuple[uuid.UUID, str]],
    control_plane_nodes: Sequence[ControlPlaneNodeRow],
    inventory: InferenceNodeInventorySnapshot,
    this_measurement: MachineDiskMeasurement,
    this_control_plane_node_id: uuid.UUID,
) -> list[DiskUsageMachine]:
    """Every machine, from what was read: the rows, the live filesystems and this
    control plane node's measurement."""
    parts: dict[str, _MachineParts] = {}

    def machine_of(key: str, machine_id: str | None) -> _MachineParts:
        return parts.setdefault(key, _MachineParts(machine_id))

    # The control plane nodes first: a machine with one answers the engine's types under
    # it, so the inference node's copies of them are left out below.
    for control_plane_node in control_plane_nodes:
        machine = machine_of(
            _machine_key(control_plane_node.machine_id, None, control_plane_node.control_plane_node_id),
            control_plane_node.machine_id,
        )
        machine.hostnames.append(control_plane_node.hostname)
        machine.control_plane_node_ids.append(control_plane_node.control_plane_node_id)
        if control_plane_node.control_plane_node_id != this_control_plane_node_id:
            reason = (
                "Not measured: a control plane node's disk is measured by its own "
                "control-plane backend instance, and this answer came from another machine's."
            )
            machine.failed[(None, control_plane_node.control_plane_node_id, reason, None)] = [
                *ENGINE_TYPES,
                *STATE_VOLUME_TYPES.values(),
            ]
            continue
        if this_measurement.filesystem_error_message is not None:
            machine.unmeasured.append(
                UnmeasuredFilesystem(
                    device=None,
                    error_message=this_measurement.filesystem_error_message,
                    error_report_id=this_measurement.filesystem_error_report_id,
                )
            )
        for filesystem in this_measurement.filesystems:
            if filesystem.device is not None:
                machine.filesystems[filesystem.device] = (
                    filesystem.total_bytes,
                    filesystem.used_bytes,
                    filesystem.available_bytes,
                    # As the inference node computes it: of what an unprivileged
                    # writer can use, without the blocks reserved for root.
                    round(
                        100
                        * filesystem.used_bytes
                        / (filesystem.used_bytes + filesystem.available_bytes),
                        1,
                    )
                    if filesystem.used_bytes + filesystem.available_bytes
                    else 0.0,
                )
        for measured in this_measurement.types:
            if measured.error_message is not None:
                machine.failed.setdefault(
                    (
                        None,
                        control_plane_node.control_plane_node_id,
                        measured.error_message,
                        measured.error_report_id,
                    ),
                    [],
                ).append(measured.type)
                continue
            machine.types.append(
                (
                    None,
                    DiskUseOfType(
                        type=measured.type,
                        inference_node_id=None,
                        control_plane_node_id=control_plane_node.control_plane_node_id,
                        size_bytes=measured.size_bytes,
                        reclaimable_bytes=measured.reclaimable_bytes,
                        measured_at=measured.measured_at,
                    ),
                )
            )

    # The engine types a control plane node on the machine measured: the inference
    # node's copies of them are left out. One it could not measure stays the
    # inference node's.
    engine_types_measured = {
        key: {
            each.type
            for _device, each in machine.types
            if each.control_plane_node_id is not None and each.type in ENGINE_TYPES
        }
        for key, machine in parts.items()
    }
    disk_uses_by_node: dict[uuid.UUID, list[ObservedInferenceNodeDiskUseRow]] = defaultdict(list)
    for disk_use in disk_uses:
        disk_uses_by_node[disk_use.inference_node_id].append(disk_use)
    filesets_by_node: dict[uuid.UUID, list[ObservedInferenceNodeCachedFileSetRow]] = defaultdict(list)
    for fileset in cached_filesets:
        filesets_by_node[fileset.inference_node_id].append(fileset)

    # One engine per machine: of several inference node registrations on one machine,
    # the one that measured the engine last answers for it.
    engine_reporter: dict[str, uuid.UUID] = {}
    newest_engine_measurement: dict[str, datetime] = {}
    for node in nodes:
        key = _machine_key(machine_ids.get(node.inference_node_id), node.inference_node_id)
        for disk_use in disk_uses_by_node[node.inference_node_id]:
            if disk_use.type in ENGINE_TYPES and (
                key not in newest_engine_measurement
                or disk_use.measured_at > newest_engine_measurement[key]
            ):
                newest_engine_measurement[key] = disk_use.measured_at
                engine_reporter[key] = node.inference_node_id

    for node in nodes:
        node_id = node.inference_node_id
        machine_id = machine_ids.get(node_id)
        key = _machine_key(machine_id, node_id)
        machine = machine_of(key, machine_id)
        machine.hostnames.append(node.hostname)
        machine.inference_node_ids.append(node_id)
        machine.software_versions[node_id] = node.lifecycle_manager_version
        entry = inventory.inference_nodes_by_id.get(str(node_id))
        if entry is not None and entry.stats is not None:
            for filesystem in entry.stats.host.filesystem_usage:
                if filesystem.error is not None:
                    machine.unmeasured.append(
                        UnmeasuredFilesystem(
                            device=filesystem.device,
                            error_message=filesystem.error.message,
                            error_report_id=filesystem.error.context.get("error_report_id"),
                        )
                    )
                else:
                    machine.filesystems[filesystem.device] = (
                        filesystem.total_bytes,
                        filesystem.used_bytes,
                        filesystem.available_bytes,
                        round(filesystem.used_percent, 1),
                    )
        if not disk_uses_by_node[node_id]:
            # The engine's types are another reporter's when it measured them.
            engine_answered = engine_types_measured.get(key, set())
            unreported: list[DiskUsageType] = [
                *(each for each in ENGINE_TYPES if key not in engine_reporter and each not in engine_answered),
                *INFERENCE_NODE_FOLDER_TYPES,
            ]
            machine.failed[(node_id, None, _unreported_reason(node.lifecycle_manager_version), None)] = unreported
        for disk_use in disk_uses_by_node[node_id]:
            if disk_use.type in ENGINE_TYPES and engine_reporter.get(key) != node_id:
                # Another registration on the same machine (a node installed again
                # beside an old registration) reported the same engine more recently.
                continue
            if disk_use.type in engine_types_measured.get(key, set()):
                # The control plane node's figure stands; the inference node traced the
                # engine's filesystem, which the control plane node cannot see.
                _place_on(machine, disk_use.type, disk_use.device)
                continue
            stored_type = _STORED_TYPE.validate_python(disk_use.type)
            message, report_id = _error_of(disk_use.error)
            if message is not None:
                machine.failed.setdefault((node_id, None, message, report_id), []).append(stored_type)
                continue
            machine.types.append(
                (
                    disk_use.device,
                    DiskUseOfType(
                        type=stored_type,
                        inference_node_id=node_id,
                        control_plane_node_id=None,
                        size_bytes=disk_use.size_bytes,
                        reclaimable_bytes=disk_use.reclaimable_bytes,
                        measured_at=disk_use.measured_at,
                    ),
                )
            )
        # The node's own partial downloads are hidden and never reported; a directory it
        # reports without a cache key is one it does not track. The filesystem's own
        # lost+found is neither.
        filesets = [each for each in filesets_by_node[node_id] if each.cache_key is not None]
        untracked = [
            each
            for each in filesets_by_node[node_id]
            if each.cache_key is None and not (each.provider == "" and each.directory_name == "lost+found")
        ]
        if filesets or untracked or node.storage_inventory:
            weights_storage = next(
                (
                    StorageInventoryEntry.model_validate(each)
                    for each in node.storage_inventory or []
                    if each.get("kind") == MODEL_WEIGHTS_STORAGE_KIND
                ),
                None,
            )
            machine.types.append(
                (
                    weights_storage.device if weights_storage else None,
                    DiskUseOfType(
                        type="cached-filesets",
                        inference_node_id=node_id,
                        control_plane_node_id=None,
                        size_bytes=sum(each.size_bytes for each in filesets),
                        # A cached fileset no replica on the node mounts: removing it
                        # frees what it shares with no other.
                        reclaimable_bytes=sum(
                            each.size_bytes if each.unshared_size_bytes is None else each.unshared_size_bytes
                            for each in filesets
                            if (node_id, f"{each.provider}/{each.directory_name}") not in mounted
                        ),
                        measured_at=min(
                            (each.observed_at for each in filesets),
                            default=node.latest_snapshot_at or node.first_seen_at,
                        ),
                    ),
                )
            )
            machine.types.append(
                (
                    weights_storage.device if weights_storage else None,
                    DiskUseOfType(
                        type="untracked-cached-fileset-directories",
                        inference_node_id=node_id,
                        control_plane_node_id=None,
                        size_bytes=sum(
                            each.size_bytes if each.unshared_size_bytes is None else each.unshared_size_bytes
                            for each in untracked
                        ),
                        # Nothing downloads them again, so none of it counts as
                        # reclaimable: a person decides whether they go.
                        reclaimable_bytes=0,
                        measured_at=min(
                            (each.observed_at for each in untracked),
                            default=node.latest_snapshot_at or node.first_seen_at,
                        ),
                    ),
                )
            )

    return [_machine_of_parts(machine) for machine in parts.values()]


def _unreported_reason(software_version: str) -> str:
    return (
        f"Not reported by the inference node (software {software_version}).\n"
        f"Cause: software before {FIRST_RELEASE_REPORTING_DISK_USE} does not measure these; later software "
        "measures them first a few minutes after its start.\n"
        f"Fix: update the inference node when its software is before {FIRST_RELEASE_REPORTING_DISK_USE}, "
        "else ask again in 10 minutes."
    )


def _untraced_reason(machine: _MachineParts, device: str | None, use: DiskUseOfType) -> str:
    if device is not None:
        return f"On {device}, whose size is not known: the inference node reports no live figures for it now."
    if use.inference_node_id is None:
        return "The control plane cannot see which filesystem holds its container engine's data."
    return (
        f"The inference node (software {machine.software_versions[use.inference_node_id]}) did not name "
        f"the filesystem. Software before {FIRST_RELEASE_REPORTING_DISK_USE} never does: update it. Later software "
        "could not trace it, as for images in Docker's containerd store."
    )


def _place_on(machine: _MachineParts, type_name: str, device: str | None) -> None:
    """Put the control plane node's untraced type on the filesystem an inference node
    on the same machine traced it to."""
    if device is None:
        return
    machine.types = [
        (device if traced is None and each.type == type_name and each.control_plane_node_id else traced, each)
        for traced, each in machine.types
    ]


def _machine_of_parts(machine: _MachineParts) -> DiskUsageMachine:
    filesystems: list[DiskUsageFilesystem] = []
    for device, (size, used, free, used_percent) in sorted(machine.filesystems.items()):
        on_it = [each for traced, each in machine.types if traced == device]
        filesystems.append(
            DiskUsageFilesystem(
                device=device,
                size_bytes=size,
                used_bytes=used,
                free_bytes=free,
                used_percent=used_percent,
                other_bytes=max(used - sum(each.size_bytes for each in on_it), 0),
                types=on_it,
            )
        )
    known = set(machine.filesystems)
    untraced = [
        UntracedDiskUseOfType(
            **each.model_dump(), untraced_reason=_untraced_reason(machine, traced, each)
        )
        for traced, each in machine.types
        if traced is None or traced not in known
    ]
    every_type = [each for _traced, each in machine.types]
    return DiskUsageMachine(
        machine_id=machine.machine_id,
        hostname=machine.hostnames[0],
        inference_node_ids=machine.inference_node_ids,
        control_plane_node_ids=machine.control_plane_node_ids,
        filesystems=filesystems,
        types_on_untraced_filesystem=untraced,
        unmeasured_filesystems=machine.unmeasured,
        unmeasured_types=[
            UnmeasuredTypes(
                types=types,
                inference_node_id=inference_node_id,
                control_plane_node_id=control_plane_node_id,
                error_message=message,
                error_report_id=report_id,
            )
            for (inference_node_id, control_plane_node_id, message, report_id), types in machine.failed.items()
        ],
        platform_size_bytes=sum(each.size_bytes for each in every_type),
        platform_reclaimable_bytes=sum(each.reclaimable_bytes for each in every_type),
    )


def _list_row(machine: DiskUsageMachine, type_name: DiskUsageType | None) -> DiskUsageListRow:
    every_type = [*machine.types_on_untraced_filesystem, *(t for f in machine.filesystems for t in f.types)]
    of_type = [each for each in every_type if each.type == type_name]
    return DiskUsageListRow(
        machine_id=machine.machine_id,
        hostname=machine.hostname,
        inference_node_ids=machine.inference_node_ids,
        control_plane_node_ids=machine.control_plane_node_ids,
        least_free_filesystem=(
            DiskUsageLeastFreeFilesystem(
                device=least_free.device,
                size_bytes=least_free.size_bytes,
                free_bytes=least_free.free_bytes,
                used_percent=least_free.used_percent,
            )
            if (least_free := _least_free_filesystem(machine)) is not None
            else None
        ),
        platform_size_bytes=machine.platform_size_bytes,
        platform_reclaimable_bytes=machine.platform_reclaimable_bytes,
        measured_at=min((each.measured_at for each in every_type), default=None),
        type_sizes=(
            DiskUsageListTypeSizes(
                type=type_name,
                size_bytes=sum(each.size_bytes for each in of_type) if of_type else None,
                reclaimable_bytes=sum(each.reclaimable_bytes for each in of_type) if of_type else None,
            )
            if type_name is not None
            else None
        ),
    )


def _least_free_filesystem(machine: DiskUsageMachine) -> DiskUsageFilesystem | None:
    return min(
        (each for each in machine.filesystems if each.types),
        key=lambda each: (each.free_bytes, each.device),
        default=None,
    )


def _list_order(machine: DiskUsageMachine) -> tuple[bool, int, str]:
    least_free = _least_free_filesystem(machine)
    return (least_free is None, least_free.free_bytes if least_free else 0, _key_of(machine))


def _key_of(machine: DiskUsageMachine) -> str:
    return _machine_key(
        machine.machine_id,
        machine.inference_node_ids[0] if machine.inference_node_ids else None,
        machine.control_plane_node_ids[0] if machine.control_plane_node_ids else None,
    )


@router.get("/list", **shared_with_agents())
async def list_disk_usage(
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: Annotated[User, Depends(require_permission(Permission.INFERENCE_NODES_READ))],
    type: Annotated[  # noqa: A002 -- the query parameter's name, as the answer's field
        DiskUsageType | None,
        Query(description="Also each machine's sizes of this type (type_sizes); filters nothing."),
    ] = None,
    limit: Annotated[
        int, Query(ge=1, le=LIST_MAXIMUM_LIMIT, description="Machines per page.")
    ] = LIST_DEFAULT_LIMIT,
    cursor: Annotated[str | None, Query(description="next_cursor of the previous page.")] = None,
) -> DiskUsageListResponse:
    """Every machine the platform runs on, least free first: how much the platform's parts
    hold, and how much of that nothing uses now.

    One machine in full, by filesystem and type: get, with any id the row carries.
    """
    machines = sorted(await _assemble(database_session), key=_list_order)
    start = 0
    if cursor is not None:
        keys = [_key_of(machine) for machine in machines]
        if cursor not in keys:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=f"The cursor {cursor} names no machine now. Start again without a cursor.",
            )
        start = keys.index(cursor) + 1
    page = machines[start : start + limit]
    return DiskUsageListResponse(
        machines=[_list_row(machine, type) for machine in page],
        total=len(machines),
        next_cursor=_key_of(page[-1]) if start + limit < len(machines) and page else None,
    )


@router.get("/get", **shared_with_agents())
async def get_disk_usage(
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: Annotated[User, Depends(require_permission(Permission.INFERENCE_NODES_READ))],
    machine_id: Annotated[str | None, Query(description="The machine's /etc/machine-id.")] = None,
    inference_node_id: Annotated[
        uuid.UUID | None, Query(description="Or: the machine this inference node runs on.")
    ] = None,
    control_plane_node_id: Annotated[
        uuid.UUID | None, Query(description="Or: the machine this control plane node runs on.")
    ] = None,
) -> DiskUsageMachine:
    """What fills one machine: each filesystem with the platform's types on it, by owner,
    and other_bytes, what anything else uses. Exactly one of the three ids.

    The cached filesets and model images by name, and the deployments using each:
    inference_nodes_model_artifacts_read, operation overview. Untracked cached fileset
    directories by name: disk_usage_change, operation prune, with dry_run. Nothing downloads
    them again: ask the operator before removing large ones; remove one with
    inference_nodes_cached_file_sets_change, operation remove. Other images, volumes and
    build cache are answered as totals only.
    """
    given = [value for value in (machine_id, inference_node_id, control_plane_node_id) if value]
    if len(given) != 1:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                "Name exactly one of machine_id, inference_node_id and control_plane_node_id; "
                f"this request named {len(given)}."
            ),
        )
    for machine in await _assemble(database_session):
        if (
            (machine_id is not None and machine.machine_id == machine_id)
            or inference_node_id in machine.inference_node_ids
            or control_plane_node_id in machine.control_plane_node_ids
        ):
            return machine
    raise HTTPException(
        status_code=status.HTTP_404_NOT_FOUND,
        detail=(
            "No machine the platform runs on has this id. "
            "disk_usage_read, operation list, lists every machine with its ids."
        ),
    )
