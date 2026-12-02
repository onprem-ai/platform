"""How protobuf values are stored in PostgreSQL.

Two conversions are shared by every ingest path -- the node registry, the model artifact
loops, and the inference service replica loop -- so they live below all of them and none
of those modules imports another to reach them.
"""

import logging
from datetime import UTC, datetime

from google.protobuf.timestamp_pb2 import Timestamp

from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")

# Bounded so one enormous message from a node cannot fill a column; large enough that no
# real error is ever truncated.
ERROR_MESSAGE_MAX_CHARACTERS = 32_768


def timestamp_to_datetime(timestamp: Timestamp) -> datetime | None:
    """Convert a protobuf Timestamp to an aware datetime; an unusable one is None.

    An unset timestamp is None, and so is one outside the bounds a working
    clock on this network can produce (before 2020, or more than two days
    ahead of this control plane): proto3 carries raw unix seconds, and a
    zero-garbage or far-future value must not reach a record as if it were
    when something happened -- the callers' own 'or now' fallbacks take over.
    """
    if timestamp.seconds == 0 and timestamp.nanos == 0:
        return None
    if timestamp.seconds < _EARLIEST_USABLE_TIMESTAMP_SECONDS:
        return None
    if timestamp.seconds > _LATEST_USABLE_TIMESTAMP_SECONDS():
        return None
    return timestamp.ToDatetime(tzinfo=UTC)


#: No fact this plane records predates its own software's lifetime.
_EARLIEST_USABLE_TIMESTAMP_SECONDS = 1_577_836_800  # 2020-01-01T00:00:00Z


def _LATEST_USABLE_TIMESTAMP_SECONDS() -> int:
    """Two days of clock-skew headroom, measured per call: a node's clock a
    little ahead of the control plane's is normal; years ahead is garbage."""
    import time

    return int(time.time()) + 2 * 24 * 60 * 60


def validated_enum_name(enum_class: type, value: int, *, described_as: str) -> str:
    """The enum's name for a wire value, or its unspecified member's name.

    Proto3 keeps a value this build has never heard of as the raw number it
    arrived as, and a ``Name()`` lookup on it raises -- costing the whole
    payload its ingest. The validated lookup maps the unknown to the enum's
    own zero member (proto3 guarantees one: the unspecified spelling) and
    logs the anomaly with what was read, so the record keeps a value this
    build understands and the anomaly is named, not silent.
    """
    try:
        name: str = enum_class.Name(value)
        return name
    except ValueError:
        unspecified = enum_class.Name(0)
        logger.warning(
            "A %s arrived as %d, which this control plane build has no member "
            "for; it is recorded as %s, the unspecified member, and the "
            "sender's build knows a newer contract than this one",
            described_as,
            value,
            unspecified,
        )
        return unspecified


def error_detail_to_storage(error: pb.ErrorDetail) -> dict:
    """The complete reason, kept: code, message, retry classification, and context."""
    return {
        "code": error.code,
        "message": error.message[:ERROR_MESSAGE_MAX_CHARACTERS],
        "retryable": error.retryable,
        "context": dict(error.context),
    }
