"""The Socket.IO channel that carries software update notices to the panel."""

from collections.abc import Awaitable, Callable

import socketio

from control_plane.live_channels import event_channel
from control_plane.software_updates.domain import SoftwareUpdateNoticeRecord

#: The channel every software update notice is emitted on. A broadcast
#: channel, not a per-stream one: the panel subscribes once and renders the
#: notices for whichever inference nodes its pages show. There is no replay
#: on subscribe -- notices are transient progress, the Servers page's
#: per-node version is the durable view, and the node's audit ledger holds
#: the history.
INFERENCE_NODE_SOFTWARE_UPDATES_CHANNEL = "inference_node_software_updates"

# The channel registers itself here, beside its own emit: it carries event
# pushes with no current state to read, so a snapshot read refuses it with
# the reason (the live channel commands) rather than an invented payload.
event_channel(
    name=INFERENCE_NODE_SOFTWARE_UPDATES_CHANNEL,
    description=(
        "Live software update progress notices for inference nodes; "
        "transient, the Servers page's per-node version is the durable view"
    ),
)


async def emit_software_update_notice(
    server: socketio.AsyncServer,
    record: SoftwareUpdateNoticeRecord,
) -> None:
    """Emit one notice to this instance's subscribers on the channel."""
    await server.emit(
        INFERENCE_NODE_SOFTWARE_UPDATES_CHANNEL,
        record.model_dump(mode="json"),
    )


