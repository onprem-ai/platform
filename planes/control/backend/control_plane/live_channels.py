"""The live channel registry: each channel registers itself where its own
code lives.

One extension, one edit (the Open/Closed rule, DEVELOPMENT.md): a channel
that carries current state is its builder wearing ``@snapshot_channel`` --
name, description, and heartbeat cadence in the decorator, the queries in
the function -- and every consumer follows the registration: the Socket.IO
subscribe answer, the periodic heartbeat broadcaster, the live channel
commands (``live_snapshots.py``), and the MCP tools that arrive next. A
channel that carries only event pushes declares itself beside its emit with
``event_channel``. No central list exists to forget to edit: the
supported-channel inventory is computed from what registered.
"""

import asyncio
import sys
from collections.abc import Awaitable, Callable

from pydantic import BaseModel

from control_plane.live_chart_windows import LiveChartWindow, LiveChartWindowChoices

#: What one channel's snapshot builder produces, before the wire conversion:
#: a strict model (converted by ``wire_payload_of``), a plain dict or list
#: (carried verbatim), or nothing right now (``None`` -- the channel is wired
#: but has nothing to say; no stand-in payload exists anywhere).
SnapshotBuilder = Callable[[], Awaitable[BaseModel | dict | list | None]]
#: A live chart channel's builder: the same, for the one window it is asked for.
WindowedSnapshotBuilder = Callable[[LiveChartWindow], Awaitable[BaseModel | dict | list | None]]


class SnapshotChannel:
    """One live channel whose current payload one builder produces.

    Every consumer of a channel's current state reads the entry: the
    Socket.IO subscribe path answers a subscription with the entry's
    snapshot, the periodic heartbeat broadcaster re-sends it while anyone
    listens, and the live channel commands answer with it -- so the
    browser's push and every other consumer's read come from the same
    function and can never disagree about what the channel says.

    ``snapshot`` resolves the builder through its own module at call time,
    so the entry follows a builder replaced after registration (a test
    patching it) without re-registering. ``interval`` is the heartbeat
    cadence -- how often the broadcaster re-sends the payload while anyone
    listens; ``None`` marks a channel pushed on change only, with no
    heartbeat loop. ``enabled`` says whether the heartbeat starts at all,
    for the channels whose wiring depends on the configuration (a
    sparkline reader, an alert evaluation service).

    ``window_choices`` marks a live chart channel: its builder takes the window
    an operator picked, each window is its own room (``room_of``), and a read
    that names no window gets the default one.

    Reads of one channel and window that arrive while its build runs share
    that build: the first read starts it, the others await the same task,
    and everyone gets the same payload or the same failure. Nothing is kept
    once the build ends, so every read after it builds afresh: this joins
    concurrent reads (ten browsers opening a page at once, the heartbeat
    and an agent's read in the same moment), it never answers from a copy.
    """

    def __init__(
        self,
        *,
        name: str,
        description: str,
        snapshot: Callable[[LiveChartWindow | None], Awaitable[BaseModel | dict | list | None]],
        interval: Callable[[], float] | None = None,
        enabled: Callable[[], bool] = lambda: True,
        window_choices: LiveChartWindowChoices | None = None,
    ) -> None:
        self.name = name
        self.description = description
        self._snapshot = snapshot
        self.interval = interval
        self.enabled = enabled
        self.window_choices = window_choices
        #: The build running now per room, shared by every read that arrives
        #: while it runs; removed when it ends.
        self._builds_in_flight: dict[str, asyncio.Task[BaseModel | dict | list | None]] = {}

    async def snapshot(
        self, window: LiveChartWindow | None = None
    ) -> BaseModel | dict | list | None:
        """The channel's current payload; for a live chart channel, of ``window``
        (the default window when None). A read that arrives while the same
        room's build runs awaits that build instead of starting another."""
        # Keyed by the window the builder will draw: a read naming no window
        # gets the default one, and shares a build with a read naming it.
        if window is None and self.window_choices is not None:
            window = self.window_choices.default()
        room = self.room_of(window)
        build = self._builds_in_flight.get(room)
        if build is None:
            build = asyncio.ensure_future(self._snapshot(window))
            self._builds_in_flight[room] = build
            build.add_done_callback(lambda done: self._forget_build(room, done))
        # shield: a reader cancelled while it waits (a browser that left)
        # must not cancel the build the other readers await.
        return await asyncio.shield(build)

    def _forget_build(
        self, room: str, done: "asyncio.Task[BaseModel | dict | list | None]"
    ) -> None:
        if self._builds_in_flight.get(room) is done:
            del self._builds_in_flight[room]

    def rooms(self) -> list[tuple[str, LiveChartWindow | None]]:
        """Every room this channel broadcasts to, with the window each carries."""
        if self.window_choices is None:
            return [(self.name, None)]
        windows = self.window_choices.windows
        if self.window_choices.token_experience is not None:
            windows = (*windows, *self.window_choices.token_experience.windows)
        return [(self.room_of(window), window) for window in windows]

    def room_of(self, window: LiveChartWindow | None) -> str:
        """The room of one window of a live chart channel; the channel's own name
        for every other channel."""
        if self.window_choices is None or window is None:
            return self.name
        suffix = ":token_experience" if window.include_token_experience else ""
        return f"{self.name}:{window.window_minutes}{suffix}"


#: The channels whose current state can be read on demand, keyed by channel
#: name, filled by ``@snapshot_channel`` as the builders are defined.
SNAPSHOT_CHANNELS: dict[str, SnapshotChannel] = {}

#: The channels that carry event pushes with no current state to read, keyed
#: by channel name, each carrying its description. Filled by ``event_channel``
#: beside each channel's emit; the live channel commands list them and refuse
#: a snapshot read with the reason, never an invented payload.
EVENT_CHANNELS: dict[str, str] = {}


def _current_builder(builder: Callable) -> Callable:
    """The builder as its own module holds it now.

    A registration outlives edits to the builder's module -- a test patching
    the builder is the case the entry must follow -- so the entry calls the
    builder through its module's current attribute, resolved at call time,
    rather than holding the object it was decorated with.
    """
    module = sys.modules[getattr(builder, "__module__")]
    return getattr(module, getattr(builder, "__name__"))


def snapshot_channel(
    *,
    name: str,
    description: str,
    interval: Callable[[], float] | None = None,
    enabled: Callable[[], bool] = lambda: True,
) -> Callable[[SnapshotBuilder], SnapshotBuilder]:
    """Register the decorated builder as one live channel's snapshot source.

    The registration lives on the channel's own definition: adding a channel
    is writing its builder with this one line of metadata, and every consumer
    follows it. ``interval`` is the heartbeat cadence in seconds (``None``
    pushes on change only); ``enabled`` says whether the heartbeat starts at
    all, for the channels whose wiring depends on the configuration.
    """

    def register(builder: SnapshotBuilder) -> SnapshotBuilder:
        SNAPSHOT_CHANNELS[name] = SnapshotChannel(
            name=name,
            description=description,
            snapshot=lambda _window: _current_builder(builder)(),
            interval=interval,
            enabled=enabled,
        )
        return builder

    return register


def live_chart_channel(
    *,
    name: str,
    description: str,
    window_choices: LiveChartWindowChoices,
    interval: Callable[[], float],
    enabled: Callable[[], bool] = lambda: True,
) -> Callable[[WindowedSnapshotBuilder], WindowedSnapshotBuilder]:
    """Register the decorated builder as one live chart channel's snapshot source.

    A live chart channel is a snapshot channel whose payload depends on the time
    window an operator picked: the builder takes the window, the subscription
    and the read name it (the default when they do not), and every window
    watched is its own room, so each browser gets the window it asked for.
    """

    def register(builder: WindowedSnapshotBuilder) -> WindowedSnapshotBuilder:
        def snapshot(window: LiveChartWindow | None) -> Awaitable[BaseModel | dict | list | None]:
            return _current_builder(builder)(window or window_choices.default())

        SNAPSHOT_CHANNELS[name] = SnapshotChannel(
            name=name,
            description=description,
            snapshot=snapshot,
            interval=interval,
            enabled=enabled,
            window_choices=window_choices,
        )
        return builder

    return register


def event_channel(*, name: str, description: str) -> None:
    """Register one channel that carries event pushes, not current state.

    Declared beside the channel's emit, where its own code lives: nothing
    is read from it on demand (there is no snapshot to answer with), and the
    live channel commands refuse a read with the reason.
    """
    EVENT_CHANNELS[name] = description


def wire_payload_of(payload: BaseModel | dict | list) -> BaseModel | dict | list:
    """One channel payload as the wire carries it: a strict model as its JSON
    form, a plain dict or list verbatim (the model catalog inventory's
    envelope). The one conversion, so the Socket.IO pushes and the live
    channel snapshot commands answer byte-identical payloads."""
    if isinstance(payload, BaseModel):
        return payload.model_dump(mode="json")
    return payload
