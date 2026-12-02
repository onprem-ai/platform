"""The ``console_log_stream`` Socket.IO channel: per-stream rooms, replay on subscribe.

This is the one channel whose scope is a single entity rather than the whole
inventory, so its subscription carries the console log stream id as parameters and
its room is per stream. Subscription is answered with the stream's registry state and
then with every chunk the replay window holds, in order, so a browser that opens late
or reconnects sees exactly what it missed before the live chunks resume. A stream the
registry has never heard of still joins the room: the panel opens before the
operation prints anything, and the first chunk lights it up.

The functions take the socket server and the buffer as parameters -- no module
globals here, and no import of ``socketio_server`` -- so ``socketio_server`` can call
them without a cycle and the tests can call them with doubles.
"""

import logging
import uuid

import socketio

from control_plane.console_logs.buffer import ConsoleLogBuffer
from control_plane.console_logs.domain import ConsoleLogChunkRecord, ConsoleLogStreamState
from control_plane.console_logs.registry import read_console_log_stream_state
from control_plane.live_channels import event_channel

logger = logging.getLogger("uvicorn.error")

#: The channel name, in the ``<entity>_<view>`` family of the inventory channels.
CONSOLE_LOG_STREAM_CHANNEL = "console_log_stream"

# The channel registers itself here, beside its own definition: its scope is
# one stream, not a whole-inventory snapshot a bare read could answer with,
# so the live channel commands list it and refuse a channel-scoped read with
# the reason, while the subscription names the stream it wants.
event_channel(
    name=CONSOLE_LOG_STREAM_CHANNEL,
    description=(
        "The console log of one deployment stream: live output while it runs "
        "and the replay of a finished one; the subscription names the stream"
    ),
)


def console_log_stream_room(console_log_stream_id: uuid.UUID) -> str:
    return f"{CONSOLE_LOG_STREAM_CHANNEL}:{console_log_stream_id}"


async def join_console_log_stream(
    server: socketio.AsyncServer,
    database_sessions,
    console_log_buffer: ConsoleLogBuffer | None,
    *,
    socket_id: str,
    console_log_stream_id: uuid.UUID,
) -> None:
    """Join the stream's room and answer with its state and its replay.

    The state is emitted before the replay so a late viewer knows whether the run it
    opened is finished and where its archive lives before the lines start. Replay
    chunks are emitted one by one, in sequence order, in the same shape the live path
    uses -- the client cannot tell a replayed chunk from a live one, and should not.
    """
    # The room comes first: reading the state before joining left a window
    # in which a chunk was neither live (not in the room yet) nor replayed
    # (already past the buffer read), and it was lost to that viewer forever.
    # Joining first closes the window; a chunk that arrives during the replay
    # is delivered live and again in the replay, and the panel merges by each
    # chunk's own sequence, so the double arrival is settled there -- one
    # ordering with no loss beats two orderings with a gap.
    await server.enter_room(
        socket_id, console_log_stream_room(console_log_stream_id)
    )
    async with database_sessions() as database_session:
        state = await read_console_log_stream_state(
            database_session, console_log_stream_id
        )
    await server.emit(
        CONSOLE_LOG_STREAM_CHANNEL,
        state.model_dump(mode="json"),
        to=socket_id,
    )
    if console_log_buffer is None:
        logger.warning(
            "Socket.IO console log stream subscription for stream %s joined without "
            "a replay buffer: the subscriber receives live chunks only",
            console_log_stream_id,
        )
        return
    for record in await console_log_buffer.read_from(console_log_stream_id):
        await server.emit(
            CONSOLE_LOG_STREAM_CHANNEL,
            record.model_dump(mode="json"),
            to=socket_id,
        )


async def leave_console_log_stream(
    server: socketio.AsyncServer,
    *,
    socket_id: str,
    console_log_stream_id: uuid.UUID,
) -> None:
    await server.leave_room(
        socket_id, console_log_stream_room(console_log_stream_id)
    )


async def emit_console_log_chunk(
    server: socketio.AsyncServer, record: ConsoleLogChunkRecord
) -> None:
    """Deliver one chunk -- from the bus listener -- to every subscriber of its stream.

    Called by every control-plane backend instance's listener, the holding one
    included: one delivery path, so a chunk can never reach one instance's subscribers
    by a route that leaves another instance's subscribers behind.
    """
    await server.emit(
        CONSOLE_LOG_STREAM_CHANNEL,
        record.model_dump(mode="json"),
        room=console_log_stream_room(record.console_log_stream_id),
    )


async def emit_console_log_stream_state(
    server: socketio.AsyncServer, state: ConsoleLogStreamState
) -> None:
    """Tell a stream's subscribers its registry state changed -- its archive reference
    landed, or its outcome was recorded."""
    await server.emit(
        CONSOLE_LOG_STREAM_CHANNEL,
        state.model_dump(mode="json"),
        room=console_log_stream_room(state.console_log_stream_id),
    )
