"""The live channels as request-response reads: the same payloads the Socket.IO
channels push, on demand.

The browser subscribes to a channel and receives its snapshot; every other
consumer -- an operator's script, the platform's own automation, the agent
surface this module exists for -- asks for it here. Both answers come from the
one registry (``control_plane/live_channels.py``, where each channel registers
itself beside its own code), so the pushes and the reads can never disagree
about what a channel says. The Socket.IO layer stays the one real-time
transport for the frontend; these commands add reads, not a transport.
"""

from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel, ConfigDict, Field

from control_plane.agent_reads import not_for_agents
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.live_channels import (
    EVENT_CHANNELS,
    SNAPSHOT_CHANNELS,
    wire_payload_of,
)
from control_plane.schemas import User
from control_plane.socketio_server import SUPPORTED_CHANNELS

_STRICT = ConfigDict(extra="forbid", strict=True)

router = APIRouter(prefix="/api/v1/live-channels", tags=["live channels"])

_NOT_FOR_AGENTS = "a page's live payload; each area has a read made for agents"

#: What the list answers for one channel: its name, its description in operator
#: words, and
#: whether a snapshot read answers for it.
LiveChannelDescription = dict[str, object]


class LiveChannelSnapshotRequest(BaseModel):
    model_config = _STRICT

    channel: str = Field(
        description=(
            "The name of the live channel to read, as listed by GET /api/v1/live-channels/list. "
            "Only channels listed with snapshot true answer; an event-only channel is "
            "refused (422) and an unknown name (404)."
        ),
    )
    window_minutes: int | None = Field(
        default=None,
        description=(
            "For a live chart channel (listed with window_minutes_choices), the window "
            "to read in minutes, one of those choices; omitted, the default window. "
            "Another channel refuses it (422)."
        ),
    )


async def _snapshot_of(
    channel: str, window_minutes: int | None
) -> dict[str, object]:
    """One channel's current payload as the get command answers with it."""
    entry = SNAPSHOT_CHANNELS[channel]
    window = None
    if window_minutes is not None:
        if entry.window_choices is None:
            raise HTTPException(
                status_code=422,
                detail=(
                    f"The channel {channel!r} has no time window to pick; read it without "
                    f"window_minutes. The channels that take one are "
                    f"{sorted(name for name, each in SNAPSHOT_CHANNELS.items() if each.window_choices)}"
                ),
            )
        window = entry.window_choices.find(window_minutes)
        if window is None:
            raise HTTPException(
                status_code=422,
                detail=f"The channel {channel!r}: {entry.window_choices.refusal(window_minutes)}",
            )
    payload = await entry.snapshot(window)
    return {
        "channel": entry.name,
        "description": entry.description,
        # None is the wire's absence convention: the channel is wired but has
        # nothing to say right now, never a stand-in payload.
        "payload": None if payload is None else wire_payload_of(payload),
    }


@router.get("/list", **not_for_agents(_NOT_FOR_AGENTS))
async def list_live_channels(
    _authenticated_user: User = Depends(require_permission(Permission.LIVE_CHANNELS_READ)),
) -> list[LiveChannelDescription]:
    """Every live channel this control plane carries, and which of them a
    snapshot read answers for.

    The honest inventory: the snapshot channels say so, and the event-only
    channels (the Docker container verifications, the software update notices,
    the per-stream console logs) say so too, rather than hiding -- a consumer
    that reads this list knows every channel that exists, what each carries,
    and what reading it will and will not answer.
    """
    descriptions: list[LiveChannelDescription] = []
    for name in sorted(SUPPORTED_CHANNELS):
        entry = SNAPSHOT_CHANNELS.get(name)
        window_choices = entry.window_choices if entry is not None else None
        descriptions.append(
            {
                "channel": name,
                "description": (
                    entry.description if entry is not None else EVENT_CHANNELS[name]
                ),
                "snapshot": entry is not None,
                # The windows a live chart channel offers; null for every other one.
                "window_minutes_choices": (
                    window_choices.window_minutes_choices if window_choices else None
                ),
                "default_window_minutes": (
                    window_choices.default_window_minutes if window_choices else None
                ),
            }
        )
    return descriptions


@router.post("/get", **not_for_agents(_NOT_FOR_AGENTS))
async def get_live_channel_snapshot(
    request: LiveChannelSnapshotRequest,
    _authenticated_user: User = Depends(require_permission(Permission.LIVE_CHANNELS_READ)),
) -> dict[str, object]:
    """One live channel's current payload, from the same builder the channel
    pushes to the browser with.

    A channel that exists but carries event pushes rather than state, and a
    channel this control plane does not carry at all, are refused with the
    complete reason and the channels that answer -- never an invented payload.
    """
    if request.channel in SNAPSHOT_CHANNELS:
        return await _snapshot_of(request.channel, request.window_minutes)
    if request.channel in SUPPORTED_CHANNELS:
        raise HTTPException(
            status_code=422,
            detail=(
                f"The channel {request.channel!r} carries event pushes, not a "
                f"snapshot: a read has no current state of the whole channel to "
                f"answer with. The channels a snapshot read answers for are "
                f"{sorted(SNAPSHOT_CHANNELS)}"
            ),
        )
    raise HTTPException(
        status_code=404,
        detail=(
            f"The channel {request.channel!r} is not one this control plane "
            f"carries. The channels are {sorted(SUPPORTED_CHANNELS)}"
        ),
    )
