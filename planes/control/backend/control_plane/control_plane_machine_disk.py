"""What this control plane node's machine holds on disk, measured when it is asked.

The control plane's own state (PostgreSQL, object storage, metrics) lives in named
volumes of the container engine; the engine answers their sizes, with those of its
images, containers and build cache, on ``GET /system/df`` through this machine's
container admission control. The data folder, mounted read-only, gives the filesystem
it is on. Nothing here is stored: every answer is measured anew.
"""

from __future__ import annotations

import asyncio
import logging
import os
from datetime import UTC, datetime
from typing import Literal

import httpx
from pydantic import BaseModel, ConfigDict

from control_plane.config import settings
from control_plane.outbound_http import internal_service_http_client

#: How long the engine may take to add up its stores; a large one takes minutes.
SYSTEM_DF_TIMEOUT_SECONDS = 300.0

#: The parts of a machine's disk the disk usage read answers.
DiskUsageType = Literal[
    "cached-filesets",
    "untracked-cached-fileset-directories",
    "container-images",
    "containers",
    "container-volumes",
    "container-build-cache",
    "console-logs",
    "inference-node-data",
    "database",
    "object-storage",
    "metrics",
]

#: The container engine's own types.
ENGINE_TYPES: tuple[DiskUsageType, ...] = (
    "container-images",
    "containers",
    "container-volumes",
    "container-build-cache",
)

#: The compose project's named volumes that hold the control plane's state, by the
#: type the disk usage read names them with.
STATE_VOLUME_TYPES: dict[str, DiskUsageType] = {
    "postgres-data": "database",
    "object-storage-data": "object-storage",
    "victoria-metrics-data": "metrics",
}

_STRICT = ConfigDict(extra="forbid", strict=True)

logger = logging.getLogger("uvicorn.error")


class MeasuredFilesystem(BaseModel):
    model_config = _STRICT

    device: str | None
    mount_point: str
    total_bytes: int
    used_bytes: int
    available_bytes: int


class MeasuredType(BaseModel):
    model_config = _STRICT

    type: DiskUsageType
    size_bytes: int
    reclaimable_bytes: int
    error_message: str | None
    error_report_id: str | None = None
    measured_at: datetime


class MachineDiskMeasurement(BaseModel):
    model_config = _STRICT

    filesystems: list[MeasuredFilesystem]
    #: Why the data folder's filesystem could not be measured; None when it was.
    filesystem_error_message: str | None
    filesystem_error_report_id: str | None = None
    types: list[MeasuredType]


def _read_machine_id() -> str | None:
    try:
        with open(settings.machine_id_file, encoding="ascii") as file:
            value = file.read().strip().lower()
    except (FileNotFoundError, IsADirectoryError):
        # A machine without /etc/machine-id: the container engine then makes the mount
        # point an empty directory.
        return None
    except OSError as error:
        # The control plane runs without it: the machine then answers as its own in
        # the disk usage read, apart from an inference node on it.
        logger.warning(
            "The machine id at %s could not be read (%s): %s; this control plane node "
            "registers without one.",
            settings.machine_id_file,
            type(error).__name__,
            error,
        )
        return None
    return value or None


async def read_machine_id() -> str | None:
    """The machine's /etc/machine-id as mounted; None when the file is not mounted or
    empty (a machine without one)."""
    return await asyncio.to_thread(_read_machine_id)


def _device_of(path: str) -> str | None:
    """The device of the longest mount point that holds path, from this process's mount
    table: inside the container, the host's device the bind mount comes from."""
    best_mount_point = ""
    best_device: str | None = None
    with open("/proc/self/mountinfo", encoding="utf-8") as file:
        for line in file:
            before, separator, after = line.partition(" - ")
            if not separator:
                continue
            fields = before.split()
            source = after.split()
            if len(fields) < 5 or len(source) < 2:
                continue
            mount_point = fields[4].replace("\\040", " ")
            inside = path == mount_point or path.startswith(mount_point.rstrip("/") + "/")
            if inside and len(mount_point) > len(best_mount_point):
                best_mount_point, best_device = mount_point, source[1]
    return best_device


def _measure_filesystem(path: str) -> MeasuredFilesystem:
    stat = os.statvfs(path)
    total = stat.f_blocks * stat.f_frsize
    available = stat.f_bavail * stat.f_frsize
    return MeasuredFilesystem(
        device=_device_of(path),
        mount_point=settings.control_plane_data_directory_mount,
        total_bytes=total,
        used_bytes=total - stat.f_bfree * stat.f_frsize,
        available_bytes=available,
    )


async def _system_df() -> dict:
    async with await internal_service_http_client(
        base_url=f"http://{settings.container_admission_control_address}",
        timeout=SYSTEM_DF_TIMEOUT_SECONDS,
    ) as client:
        response = await client.get("/system/df")
        if response.status_code != 200:
            raise RuntimeError(
                f"the container admission control answered HTTP {response.status_code}: "
                f"{response.text[:1000]}"
            )
        answer = response.json()
        if not isinstance(answer, dict):
            raise RuntimeError(f"the engine's answer is not an object: {response.text[:200]}")
        return answer


def _size(value: object) -> int:
    """A size the engine computed; -1 (not computed) or a missing one counts as 0."""
    return value if isinstance(value, int) and value > 0 else 0


def types_of_system_df(answer: dict, measured_at: datetime) -> list[MeasuredType]:
    """The engine's answer as types: its images (shared layers once), containers,
    build cache, the control plane's state volumes by what they hold, and every other
    volume together. The reclaimable part is what nothing uses now."""
    images_size = _size(answer.get("LayersSize"))
    images_reclaimable = 0
    seen: set[str] = set()
    images_summed = 0
    for image in answer.get("Images") or []:
        if image.get("Id") in seen:
            continue
        seen.add(image.get("Id"))
        unique = max(_size(image.get("Size")) - _size(image.get("SharedSize")), 0)
        images_summed += _size(image.get("Size"))
        if image.get("Containers") == 0:
            images_reclaimable += unique
    sizes: dict[DiskUsageType, list[int]] = {
        **{engine_type: [0, 0] for engine_type in ENGINE_TYPES},
        **{volume_type: [0, 0] for volume_type in STATE_VOLUME_TYPES.values()},
    }
    sizes["container-images"] = [images_size or images_summed, images_reclaimable]
    for container in answer.get("Containers") or []:
        size = _size(container.get("SizeRw"))
        sizes["containers"][0] += size
        if container.get("State") in ("created", "exited", "dead"):
            sizes["containers"][1] += size
    for volume in answer.get("Volumes") or []:
        usage = volume.get("UsageData") or {}
        size = _size(usage.get("Size"))
        name = volume.get("Name") or ""
        state_type: DiskUsageType | None = next(
            (kind for suffix, kind in STATE_VOLUME_TYPES.items() if name.endswith("_" + suffix)), None
        )
        if state_type is not None:
            # The control plane's own state: never reclaimable.
            sizes[state_type][0] += size
            continue
        sizes["container-volumes"][0] += size
        if usage.get("RefCount") == 0:
            sizes["container-volumes"][1] += size
    for record in answer.get("BuildCache") or []:
        size = _size(record.get("Size"))
        sizes["container-build-cache"][0] += size
        if not record.get("InUse") and not record.get("Shared"):
            sizes["container-build-cache"][1] += size
    return [
        MeasuredType(
            type=type_name,
            size_bytes=size,
            reclaimable_bytes=reclaimable,
            error_message=None,
            measured_at=measured_at,
        )
        for type_name, (size, reclaimable) in sizes.items()
    ]


async def _report(code: str, operation: str, message: str, error: Exception) -> str:
    """Log the failure and write its error report (repeats within a minute coalesce into
    it); returns the report's id."""
    from control_plane.error_detail import ErrorDetailView
    from control_plane.error_reports.seed import record_error_report

    logger.warning("%s", message)
    return await record_error_report(
        domain="disk-usage",
        operation=operation,
        error=ErrorDetailView(code=code, message=message, retryable=True, context={}),
        exception=error,
        involved_object_ids={"control_plane_node_id": str(settings.control_plane_node_id)},
        request_capture=None,
        authenticated_user_id=None,
        client_ip=None,
    )


async def measure_this_machine() -> MachineDiskMeasurement:
    """Measure the data folder's filesystem and the engine's stores now. A part that
    cannot be measured carries its reason and its error report; the other part is still
    answered."""
    measured_at = datetime.now(UTC)
    filesystems: list[MeasuredFilesystem] = []
    filesystem_error: str | None = None
    filesystem_error_report_id: str | None = None
    try:
        filesystems.append(
            await asyncio.to_thread(_measure_filesystem, settings.control_plane_data_directory_mount)
        )
    except OSError as error:
        filesystem_error = (
            "The control plane's data folder was not measured.\n"
            f"Cause: {settings.control_plane_data_directory_mount} ({type(error).__name__}): {error}\n"
            "Fix: sudo onprem-ai-ctl restart; if it stays, send the error report."
        )
        filesystem_error_report_id = await _report(
            "control-plane-data-folder-unmeasured", "measure the data folder", filesystem_error, error
        )
        filesystem_error += f"\nReport: {filesystem_error_report_id}"
    try:
        types = types_of_system_df(await _system_df(), measured_at)
    except (httpx.HTTPError, RuntimeError, ValueError) as error:
        reason = (
            "Container disk use on the control plane's machine not measured.\n"
            "Cause: the container engine did not answer what it stores "
            f"({type(error).__name__}): {error}\n"
            "Fix: sudo onprem-ai-ctl status; an inference node on the same machine reports "
            "the engine's figures meanwhile."
        )
        report_id = await _report(
            "control-plane-container-disk-use-unmeasured", "measure the container engine", reason, error
        )
        types = [
            MeasuredType(
                type=type_name,
                size_bytes=0,
                reclaimable_bytes=0,
                error_message=f"{reason}\nReport: {report_id}",
                error_report_id=report_id,
                measured_at=measured_at,
            )
            for type_name in (*ENGINE_TYPES, *STATE_VOLUME_TYPES.values())
        ]
    return MachineDiskMeasurement(
        filesystems=filesystems,
        filesystem_error_message=filesystem_error,
        filesystem_error_report_id=filesystem_error_report_id,
        types=types,
    )
