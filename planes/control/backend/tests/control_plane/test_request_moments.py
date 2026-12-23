"""A moment in a request, also relative to now (issue #109, D42)."""

from datetime import UTC, datetime, timedelta

import pytest
from pydantic import BaseModel, ConfigDict, Field, ValidationError

from control_plane.request_moments import RequestMoment


class _Request(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    since: RequestMoment | None = Field(default=None, strict=False, description="___probe___")


@pytest.mark.parametrize(
    ("text", "distance"),
    [
        ("now", timedelta()),
        ("-90s", timedelta(seconds=90)),
        ("-15m", timedelta(minutes=15)),
        ("-2h", timedelta(hours=2)),
        ("-3d", timedelta(days=3)),
    ],
)
def test_a_relative_moment_is_counted_from_now(text: str, distance: timedelta) -> None:
    before = datetime.now(UTC)
    since = _Request.model_validate({"since": text}).since
    after = datetime.now(UTC)

    assert since is not None
    assert before - distance <= since <= after - distance


def test_an_iso_moment_keeps_its_offset() -> None:
    since = _Request.model_validate({"since": "2026-12-23T10:00:00+01:00"}).since
    assert since == datetime(2026, 12, 23, 9, 0, tzinfo=UTC)


@pytest.mark.parametrize("text", ["15m", "-15", "-15 minutes", "yesterday", "-999999d"])
def test_any_other_text_is_refused(text: str) -> None:
    with pytest.raises(ValidationError):
        _Request.model_validate({"since": text})


def test_the_schema_promises_no_date_time_format() -> None:
    assert "date-time" not in str(_Request.model_json_schema())
