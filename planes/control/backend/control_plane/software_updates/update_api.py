"""The update API: the release server names the next update for this installation.

``POST <software release URL>/v1/updates/get-next-update`` (docs/architecture/updates.md,
"The request and the answer"). The control plane sends one entry for each control-plane
machine and each inference node; the release server answers each machine's next release,
and for each inference node how it gets there. No code here computes an update path: the rules are
the release server's, and they change without a release of this platform.

The answer is read with a tolerant reader (``extra="ignore"``): the release server may add
fields at any time, and a field this release does not know must never refuse the answer.
That is the contract's own rule, and the reason these models differ from the strict ones
everywhere else in this package.
"""

from __future__ import annotations

from collections.abc import Callable
from typing import Literal

import httpx
from fastapi import HTTPException, status
from pydantic import BaseModel, ConfigDict, Field, ValidationError
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.outbound_http import AsyncHttpClient
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    ControlPlaneNodeRow,
    ControlPlaneSettingsRow,
)

#: The path of the update API under the software release URL.
GET_NEXT_UPDATE_PATH = "/v1/updates/get-next-update"

#: The channel the operator chose on the Configuration page; empty is stable.
STABLE_CHANNEL = "stable"

#: The ranges ``compute_devices_range`` takes (docs/architecture/updates.md).
_COMPUTE_DEVICE_RANGES: tuple[tuple[int, int, str], ...] = (
    (1, 1, "1"),
    (2, 2, "2"),
    (3, 4, "3-4"),
    (5, 8, "5-8"),
    (9, 16, "9-16"),
    (17, 32, "17-32"),
    (33, 64, "33-64"),
    (65, 128, "65-128"),
    (129, 256, "129-256"),
    (257, 512, "257-512"),
    (513, 1024, "513-1024"),
    (1025, 2048, "1025-2048"),
)


def compute_devices_range(count: int) -> str | None:
    """The range a count of GPUs falls into; None for none (the field is then left out)."""
    if count < 1:
        return None
    for lowest, highest, name in _COMPUTE_DEVICE_RANGES:
        if lowest <= count <= highest:
            return name
    return "more than 2048"


# --- The request ---------------------------------------------------------------------

_REQUEST = ConfigDict(extra="forbid", strict=True, frozen=True)


class MachineEntry(BaseModel):
    """One machine of the installation, as the request names it."""

    model_config = _REQUEST

    #: The machine's id in the platform: control_plane_node_id or inference_node_id.
    #: Not the operating system's /etc/machine-id.
    machine_id: str
    #: The release it runs now; None when it reported none.
    installed_release: str | None
    #: The kernel's name, lowercase ("linux"); None when it reported none.
    operating_system: str | None
    #: The release targets' spelling (amd64, arm64); None when it reported none.
    architecture: str | None


class GetNextUpdateRequest(BaseModel):
    model_config = _REQUEST

    channel: str
    control_planes: list[MachineEntry]
    #: None (left out of the request) means the inference nodes are not known.
    inference_nodes: list[MachineEntry] | None
    compute_devices_range: str | None = None

    def body(self) -> dict[str, object]:
        """The JSON body: an absent fact is left out, never sent as null."""
        return self.model_dump(exclude_none=True)


# --- The answer ----------------------------------------------------------------------

#: The contract's rule: a field this release does not know is ignored, never refused.
_TOLERANT = ConfigDict(extra="ignore", frozen=True)


class UpdateReason(BaseModel):
    model_config = _TOLERANT

    code: str = Field(min_length=1)
    message: str = Field(min_length=1)
    details_url: str | None = None


class ControlPlaneAnswer(BaseModel):
    model_config = _TOLERANT

    #: None for a fresh machine's entry, which names no id.
    machine_id: str | None = None
    next_release: str | None = None
    reason: UpdateReason | None = None


UpdateMethod = Literal["in-place", "in-place-with-maintenance", "reinstall"]


class InferenceNodeAnswer(BaseModel):
    model_config = _TOLERANT

    machine_id: str
    next_release: str | None = None
    #: A method this release does not know is kept as text and treated as a reinstall:
    #: the one method that changes nothing on the node by itself.
    update_method: str | None = None
    reason: UpdateReason | None = None

    @property
    def known_update_method(self) -> UpdateMethod | None:
        if self.update_method is None:
            return None
        if self.update_method in ("in-place", "in-place-with-maintenance", "reinstall"):
            return self.update_method  # type: ignore[return-value]
        return "reinstall"


class GetNextUpdateAnswer(BaseModel):
    model_config = _TOLERANT

    newest_release: str | None = None
    control_planes: list[ControlPlaneAnswer] = []
    inference_nodes: list[InferenceNodeAnswer] = []

    def control_plane(self) -> ControlPlaneAnswer | None:
        """The control plane's step: every control-plane machine gets the same one, so
        the first entry with a step is the installation's."""
        for entry in self.control_planes:
            if entry.next_release is not None:
                return entry
        return self.control_planes[0] if self.control_planes else None

    def inference_node(self, inference_node_id: str) -> InferenceNodeAnswer | None:
        for entry in self.inference_nodes:
            if entry.machine_id == inference_node_id:
                return entry
        return None


class LatestNextUpdateAnswer:
    """The answer this control-plane backend instance read last, in memory only.

    The Servers page's live inventory reads no network; it words an update_required
    node's next step with this answer. Losing it costs only that wording until the
    next read: every update request asks the release server again."""

    def __init__(self) -> None:
        self._answer: GetNextUpdateAnswer | None = None

    def remember(self, answer: GetNextUpdateAnswer) -> None:
        self._answer = answer

    def latest(self) -> GetNextUpdateAnswer | None:
        return self._answer


#: The one per process.
latest_next_update_answer = LatestNextUpdateAnswer()


# --- Building the request ------------------------------------------------------------


async def channel_of(database_session: AsyncSession) -> str:
    """The channel the operator chose: stable, or a release candidate suffix."""
    settings_row = await database_session.get(ControlPlaneSettingsRow, 1)
    return settings_row.software_update_channel if settings_row else STABLE_CHANNEL


async def build_get_next_update_request(database_session: AsyncSession) -> GetNextUpdateRequest:
    """The request for this installation, read from where each fact lives: the
    control-plane machines and their live backend instances' version and architecture,
    and the registered inference nodes with their version and hardware inventory."""
    current_time = await database_session.scalar(select(func.now()))
    control_planes: list[MachineEntry] = []
    machines = (
        await database_session.scalars(
            select(ControlPlaneNodeRow).order_by(ControlPlaneNodeRow.hostname)
        )
    ).all()
    for machine in machines:
        instance = await database_session.scalar(
            select(ControlPlaneBackendInstanceRow)
            .where(
                ControlPlaneBackendInstanceRow.control_plane_node_id
                == machine.control_plane_node_id,
                ControlPlaneBackendInstanceRow.process_ended_at.is_(None),
                ControlPlaneBackendInstanceRow.lease_expires_at > current_time,
            )
            .order_by(ControlPlaneBackendInstanceRow.process_started_at.desc())
            .limit(1)
        )
        if instance is None:
            # A machine with no live process runs nothing the update could change.
            continue
        control_planes.append(
            MachineEntry(
                machine_id=str(machine.control_plane_node_id),
                installed_release=instance.control_plane_version,
                # The control plane runs in Linux containers.
                operating_system="linux",
                architecture=instance.architecture,
            )
        )
    # Imported here: the inference node list imports the software update package.
    from control_plane.inference_nodes import read_inference_nodes

    inference_nodes: list[MachineEntry] = []
    compute_devices = 0
    for node in await read_inference_nodes(database_session):
        inventory = node.hardware_inventory
        operating_system: str | None = None
        architecture: str | None = None
        if inventory is not None:
            kernel_name = inventory.operating_system.kernel_name
            operating_system = kernel_name.lower() if kernel_name else None
            architecture = inventory.operating_system.architecture
            # The physical GPUs: a partition (a MIG instance) is part of its parent.
            compute_devices += sum(
                1
                for device in inventory.compute_devices
                if device.parent_compute_device_id is None
            )
        inference_nodes.append(
            MachineEntry(
                machine_id=str(node.inference_node_id),
                installed_release=node.lifecycle_manager_version or None,
                operating_system=operating_system,
                architecture=architecture,
            )
        )
    return GetNextUpdateRequest(
        channel=await channel_of(database_session),
        control_planes=control_planes,
        inference_nodes=inference_nodes,
        compute_devices_range=compute_devices_range(compute_devices),
    )


# --- Asking ----------------------------------------------------------------------------


def _bounded(text: str, limit: int = 500) -> str:
    text = text.strip()
    return text if len(text) <= limit else text[:limit] + " [shortened]"


async def ask_get_next_update(
    http_client: AsyncHttpClient,
    base_url: str,
    request: GetNextUpdateRequest,
    unreachable_detail: Callable[[str, str, Exception], str],
) -> GetNextUpdateAnswer:
    """Ask the release server. Every failure raises HTTP 502 with the complete reason in
    the operator layout: the release server's address, its answer or the connection
    error, and the next step. ``unreachable_detail`` is the shared layout of a
    connection failure (a certificate the control plane does not trust included)."""
    url = base_url.rstrip("/") + GET_NEXT_UPDATE_PATH
    try:
        response = await http_client.post(url, json=request.body())
    except httpx.RequestError as request_error:
        raise HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail=unreachable_detail(
                f"Could not ask the release server ({base_url}) for the next software update",
                ". Check the network and proxy settings of the control plane's machine, "
                "then open the Updates page again.",
                request_error,
            ),
        ) from request_error
    if response.status_code != 200:
        raise HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail=(
                "The release server could not name the next software update.\n"
                f"Cause: {base_url} answered HTTP {response.status_code}: "
                f"{_bounded(response.text) or 'no detail'}\n"
                "Fix: 1. Open the Updates page again in a moment. "
                "2. If it keeps failing, contact support with this message."
            ),
        )
    try:
        return GetNextUpdateAnswer.model_validate_json(response.content)
    except ValidationError as parse_error:
        raise HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail=(
                "The release server's answer about the next software update is not readable.\n"
                f"Cause: {base_url}: {_bounded(str(parse_error))}\n"
                "Fix: Contact support with this message."
            ),
        ) from parse_error
