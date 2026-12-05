"""The software update notice record and its validation.

The phases are the contract's stable vocabulary (SoftwareUpdateNotice in the
management contract); the message is the node's operator wording and is
bounded before it crosses the bus, exactly as the console log chunk is.
"""

import logging
import uuid
from datetime import datetime

from pydantic import BaseModel, Field, field_validator

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.smoke_test_failures import (
    OPERATOR_MESSAGE_MAX_CHARACTERS,
    bounded_error_message,
)

logger = logging.getLogger("uvicorn.error")

#: The notice phases the contract names; anything else is refused, not
#: paraphrased into a nearby phase.
SOFTWARE_UPDATE_NOTICE_PHASES = frozenset(
    {
        "downloading",
        "verifying",
        "installing",
        "switching",
        "healthy",
        "rolled-back",
        "failed",
    }
)


class SoftwareUpdateNoticeRecord(BaseModel):
    """One progress line of an inference node's software update."""

    inference_node_id: uuid.UUID
    phase: str
    message: str = Field(min_length=1, max_length=500)
    occurred_at: datetime
    #: The software update request the node named in the notice; None when it named
    #: none, or named something that is no request id.
    software_update_request_id: uuid.UUID | None = None


def software_update_notice_record_from_protobuf(
    *,
    inference_node_id: uuid.UUID,
    notice: pb.SoftwareUpdateNotice,
    occurred_at: datetime,
) -> SoftwareUpdateNoticeRecord:
    """Validate one ``SoftwareUpdateNotice`` into the record shape.

    Raises ``ValueError`` with the complete reason for an unknown phase or an
    empty message: the notice is refused rather than repaired, because a
    phase the panel does not know how to render is a contract defect to see,
    not to paper over.
    """
    if notice.phase not in SOFTWARE_UPDATE_NOTICE_PHASES:
        raise ValueError(
            f"Software update notice carries unknown phase {notice.phase!r}; the "
            f"contract names {sorted(SOFTWARE_UPDATE_NOTICE_PHASES)}"
        )
    if not notice.message.strip():
        raise ValueError("Software update notice carries an empty message")
    return SoftwareUpdateNoticeRecord(
        inference_node_id=inference_node_id,
        phase=notice.phase,
        # Cropped, never refused: a node's long message still reaches the history.
        message=bounded_error_message(notice.message.strip(), OPERATOR_MESSAGE_MAX_CHARACTERS),
        occurred_at=occurred_at,
        software_update_request_id=_named_request_id(inference_node_id, notice),
    )


def _named_request_id(
    inference_node_id: uuid.UUID, notice: pb.SoftwareUpdateNotice
) -> uuid.UUID | None:
    """The request a notice names; None when it names none. A value that is no request
    id is logged with the value and read as naming none: the notice itself (its phase
    and message) is still the node's report, and it is matched to the open request by
    its time, as a notice of a node that names no request is."""
    if not notice.software_update_request_id:
        return None
    try:
        return uuid.UUID(notice.software_update_request_id)
    except ValueError as invalid:
        logger.warning(
            "Inference node %s sent a software update notice (phase %s) naming request "
            "%r, which is not a request id (%s); the notice is matched to the open "
            "request by its time instead",
            inference_node_id,
            notice.phase,
            notice.software_update_request_id,
            invalid,
        )
        return None


#: The installation a node reports when the development launcher started it
#: (NodeCapabilities.installation): the one value that refuses software updates.
DEVELOPMENT_CHECKOUT_INSTALLATION = "development"


def software_update_unavailable_reason(
    installation: str,
    display_name: str,
    node_reported_reason: str | None,
) -> str | None:
    """Why this inference node cannot be updated from the control plane, in
    operator words; None when it can.

    The node's own reason comes first (NodeCapabilities.
    software_update_unavailable_reason, stored on its row): it names what on
    the node stands in the way -- a directory it cannot write, with the path,
    owner, mode and the command that fixes it -- and is passed through
    unchanged. The node reports it at every start, so a fixed node clears it.

    A node the development launcher started says so itself, and refuses every
    pin: nothing starts it again after the switch. The control plane refuses
    the request up front and the panel disables the action with this reason,
    so a pin that can never apply never lands in the node's desired state or
    its update history. Every other node -- including one that has not
    reported its installation yet -- can be updated: a node is never read as
    a development checkout unless it says so.
    """
    if node_reported_reason:
        return node_reported_reason
    if installation != DEVELOPMENT_CHECKOUT_INSTALLATION:
        return None
    return (
        f"Inference node {display_name} runs from a development checkout, not an "
        "installed release, so it cannot be updated from here: nothing would start "
        "it again after the update. Restart its development session to run newer code."
    )
