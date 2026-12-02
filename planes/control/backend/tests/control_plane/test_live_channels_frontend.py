"""The browser's live channels are the control plane's: the channels the frontend's
live store declares and listens for are exactly the ones this control plane carries.

A channel the control plane retires while the store still declares it leaves a view
waiting for a snapshot that never comes; a channel the control plane adds that the store
does not declare is one no page can subscribe to. Both happened (issue #207: five
channels the store kept for months after the control plane stopped carrying them), so
the two lists are compared here, where the control plane's registry is the source.
"""

import re
from pathlib import Path

from control_plane import socketio_server
from control_plane.devops_agent import socket_events as devops_agent_socket_events

REPOSITORY_ROOT = Path(__file__).resolve().parents[5]
LIVE_STORE = REPOSITORY_ROOT / "planes" / "control" / "frontend" / "src" / "stores" / "liveStats.ts"

#: The events the store listens for that are the Socket.IO connection's own or the
#: subscription's answer, not a channel.
CONNECTION_EVENTS = {"connect", "disconnect", "connect_error", "subscription_refused"}

#: The DevOps agent's run events (``control_plane.devops_agent.socket_events``): the
#: answer to the page's chat, not a channel.
DEVOPS_AGENT_EVENT = devops_agent_socket_events.EVENT


def _store_source() -> str:
    return LIVE_STORE.read_text(encoding="utf-8")


def _declared_channels(source: str) -> set[str]:
    """The members of the store's LiveStreamChannel union, and its console log stream
    channel, which is declared apart because its scope is one stream."""
    union = re.search(r"export type LiveStreamChannel =((?:\s*\|\s*'[a-z_]+')+)", source)
    assert union is not None, f"no LiveStreamChannel union in {LIVE_STORE}"
    channels = set(re.findall(r"'([a-z_]+)'", union.group(1)))
    console = re.search(r"export const CONSOLE_LOG_STREAM_CHANNEL = '([a-z_]+)'", source)
    assert console is not None, f"no CONSOLE_LOG_STREAM_CHANNEL in {LIVE_STORE}"
    return channels | {console.group(1)}


def _listened_events(source: str) -> set[str]:
    """Every event the store registers a handler for: by its name, written on the same
    line or the next, or by the console log stream channel's constant."""
    named = set(re.findall(r"socket\.on\(\s*'([a-z_]+)'", source))
    if re.search(r"socket\.on\(\s*CONSOLE_LOG_STREAM_CHANNEL\b", source):
        named.add(socketio_server.CONSOLE_LOG_STREAM_CHANNEL)
    if re.search(r"socket\.on\(\s*DEVOPS_AGENT_EVENT\b", source):
        named.add(DEVOPS_AGENT_EVENT)
    unread = re.findall(
        r"socket\.on\(\s*(?!'|CONSOLE_LOG_STREAM_CHANNEL\b|DEVOPS_AGENT_EVENT\b)([^,\s)]+)",
        source,
    )
    assert unread == [], f"socket.on registrations this test cannot read the event of: {unread}"
    return named


def _carried_channels() -> set[str]:
    return set(socketio_server.SUPPORTED_CHANNELS) | {socketio_server.CONSOLE_LOG_STREAM_CHANNEL}


def test_the_store_listens_for_every_channel_it_declares() -> None:
    """A declared channel with no handler is subscribed to and never read."""
    source = _store_source()
    unread = _declared_channels(source) - _listened_events(source)
    assert unread == set(), f"the frontend's live store declares but never reads: {sorted(unread)}"


def test_the_store_declares_exactly_the_channels_the_control_plane_carries() -> None:
    declared = _declared_channels(_store_source())
    carried = _carried_channels()
    assert declared - carried == set(), (
        f"the frontend's live store declares channels this control plane does not carry: "
        f"{sorted(declared - carried)}. Remove them from LiveStreamChannel and their "
        f"socket.on handlers in {LIVE_STORE.relative_to(REPOSITORY_ROOT)}"
    )
    assert carried - declared == set(), (
        f"this control plane carries channels the frontend's live store does not declare: "
        f"{sorted(carried - declared)}. Declare them in LiveStreamChannel in "
        f"{LIVE_STORE.relative_to(REPOSITORY_ROOT)}, or retire them here"
    )


def test_the_store_listens_only_for_channels_the_control_plane_carries() -> None:
    """Every event the store listens for, beyond the connection's own, is a channel."""
    listened = _listened_events(_store_source()) - CONNECTION_EVENTS - {DEVOPS_AGENT_EVENT}
    stray = listened - _carried_channels()
    assert stray == set(), (
        f"the frontend's live store listens for events no channel of this control plane "
        f"sends: {sorted(stray)}"
    )


def test_the_store_listens_for_the_refusal_of_a_subscription() -> None:
    """A refused subscription (a permission the account lacks, a channel this control
    plane does not carry) is answered with subscription_refused; a store that does not
    listen for it leaves the view waiting with no reason."""
    assert "subscription_refused" in _listened_events(_store_source())
