"""A moment in a request: an ISO 8601 date-time, or a time relative to now.

An agent that is asked about "the last 15 minutes" has no clock, so every filter that
takes a moment also takes ``-15m`` and ``now`` (issue #109, D42).
"""

import re
from datetime import UTC, datetime, timedelta
from typing import Annotated, Any

from pydantic import BeforeValidator, WithJsonSchema

_RELATIVE = re.compile(r"-(\d{1,6})([smhd])")
_UNIT = {"s": "seconds", "m": "minutes", "h": "hours", "d": "days"}

#: What a moment argument's description says about its forms.
RELATIVE_MOMENT_HINT = "Also relative to now: -90s, -15m, -2h, -3d, or now."


def relative_moment(value: str) -> datetime | None:
    """``now`` or ``-15m`` as a UTC time; None when the text is neither."""
    text = value.strip()
    if text == "now":
        return datetime.now(UTC)
    if re.fullmatch(r"-\d+", text):
        # A number alone would be read as unix seconds, in 1969.
        raise ValueError(f"{value!r} names no unit: write {text}s, {text}m, {text}h or {text}d")
    found = _RELATIVE.fullmatch(text)
    if found is None:
        return None
    try:
        return datetime.now(UTC) - timedelta(**{_UNIT[found.group(2)]: int(found.group(1))})
    except OverflowError as error:
        raise ValueError(f"{value!r} is too far in the past: {error}") from error


def _moment(value: Any) -> Any:
    if isinstance(value, str) and (relative := relative_moment(value)) is not None:
        return relative
    return value


#: A request field's moment. The field itself stays ``strict=False``: JSON carries it as
#: text. The schema names no ``date-time`` format, because ``-15m`` is not one.
RequestMoment = Annotated[datetime, BeforeValidator(_moment), WithJsonSchema({"type": "string"})]
