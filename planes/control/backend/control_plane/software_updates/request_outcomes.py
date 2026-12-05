"""The state of an inference node's software update requests.

A request is open from the moment the control plane accepts it until its outcome is
written. The node's pin names the request it belongs to, so the open request is read
through the pin: one row to follow, never a scan of the node's history.
"""

import uuid

from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.models import (
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    InferenceNodeSoftwareUpdateRequestRow,
)


async def open_software_update_request(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> InferenceNodeSoftwareUpdateRequestRow | None:
    """The request the node's pin points at, when that request has no outcome yet.

    None when the node has no pin, when its pin names no request (a pin written before
    requests were linked to pins), or when the request it names has an outcome.
    """
    pin = await database_session.get(
        DesiredInferenceNodeLifecycleManagerReleaseRow, inference_node_id
    )
    if pin is None or pin.inference_node_software_update_request_id is None:
        return None
    request_row = await database_session.get(
        InferenceNodeSoftwareUpdateRequestRow,
        pin.inference_node_software_update_request_id,
    )
    if request_row is None or request_row.outcome is not None:
        return None
    return request_row
