"""The usage charts' window math: every segment carries its own span, the newest included.

A range-query point stamped ``T`` is the rollup over the segment ending at ``T``
(``increase(x[10m])`` at ``T`` covers ``(T-10m, T]``). These tests pin the two halves
of that contract: the window asks for a point at the end of every segment -- the
still-running newest one included, whose end lies in the future -- and the fill files
each point into the segment it closes, never the one after it.
"""

from datetime import UTC, datetime, timedelta
from zoneinfo import ZoneInfo

from pydantic import BaseModel, ConfigDict

from control_plane.metrics_segment_grid import (
    SegmentGridDay,
    build_empty_segment_grid,
    build_segment_query_window,
    fill_segment_grid,
)


class CountSegment(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    count: float


class CountDay(SegmentGridDay[CountSegment]):
    model_config = ConfigDict(extra="forbid", strict=True)


def _add_count(segment: CountSegment, value: float) -> None:
    segment.count += value


def _grid_for(window, local_tz) -> list[CountDay]:
    return build_empty_segment_grid(
        window.grid_start_utc,
        window.grid_end_utc,
        window.segment_minutes,
        local_tz,
        day_class=CountDay,
        create_empty_segment=lambda: CountSegment(count=0),
    )


def _point(moment: datetime, value: float) -> list:
    return [moment.timestamp(), str(value)]


def test_the_query_asks_for_the_end_of_the_running_segment() -> None:
    now = datetime(2026, 9, 30, 14, 47, 18, tzinfo=UTC)

    window = build_segment_query_window(now, 1, 10, UTC)

    assert window.grid_start_utc == datetime(2026, 9, 29, 14, 40, tzinfo=UTC)
    # The first point closes the first segment; the last closes the one now falls in.
    assert window.query_start_utc == datetime(2026, 9, 29, 14, 50, tzinfo=UTC)
    assert window.query_end_utc == datetime(2026, 9, 30, 14, 50, tzinfo=UTC)
    assert window.step == "10m"
    assert window.query_needs_unaligned_steps is False


def test_the_query_end_on_a_segment_boundary_still_covers_the_new_segment() -> None:
    now = datetime(2026, 9, 30, 14, 50, tzinfo=UTC)

    window = build_segment_query_window(now, 1, 10, UTC)

    assert window.query_end_utc == datetime(2026, 9, 30, 15, 0, tzinfo=UTC)


def test_a_point_lands_in_the_segment_it_closes_and_the_newest_segment_fills() -> None:
    now = datetime(2026, 9, 30, 14, 47, 18, tzinfo=UTC)
    window = build_segment_query_window(now, 1, 10, UTC)
    days = _grid_for(window, UTC)

    fill_segment_grid(
        days,
        [
            {
                "metric": {},
                "values": [
                    # (14:30, 14:40]: the traffic of the 14:30 segment.
                    _point(datetime(2026, 9, 30, 14, 40, tzinfo=UTC), 620),
                    # (14:40, 14:50]: the running segment, stamped in the future.
                    _point(datetime(2026, 9, 30, 14, 50, tzinfo=UTC), 372),
                ],
            }
        ],
        UTC,
        10,
        _add_count,
    )

    today = days[-1]
    segments_by_start_minute = {
        (today.start_segment + index) * 10: segment.count
        for index, segment in enumerate(today.segments)
    }
    assert segments_by_start_minute[14 * 60 + 30] == 620
    assert segments_by_start_minute[14 * 60 + 40] == 372
    # The newest segment is the one now falls in, and it is the grid's last.
    assert (today.start_segment + len(today.segments) - 1) * 10 == 14 * 60 + 40


def test_the_first_point_fills_the_first_segment() -> None:
    now = datetime(2026, 9, 30, 14, 47, 18, tzinfo=UTC)
    window = build_segment_query_window(now, 1, 10, UTC)
    days = _grid_for(window, UTC)

    fill_segment_grid(
        days,
        [{"metric": {}, "values": [_point(window.query_start_utc, 5)]}],
        UTC,
        10,
        _add_count,
    )

    assert days[0].segments[0].count == 5


def test_six_hour_segments_align_to_local_time_and_bypass_the_result_cache() -> None:
    berlin = ZoneInfo("Europe/Berlin")
    now = datetime(2026, 9, 30, 14, 47, 18, tzinfo=UTC)

    window = build_segment_query_window(now, 30, 360, berlin)

    # 30 days back is 2026-08-31 16:47 in Berlin (UTC+2), floored to the local 12:00
    # segment: 10:00 UTC, which is not a 6-hour multiple of the epoch.
    assert window.grid_start_utc == datetime(2026, 8, 31, 10, 0, tzinfo=UTC)
    assert window.query_start_utc == datetime(2026, 8, 31, 16, 0, tzinfo=UTC)
    assert window.query_needs_unaligned_steps is True
    # Now (16:47 Berlin) falls in the local 12:00-18:00 segment, which ends 16:00 UTC.
    assert window.query_end_utc == datetime(2026, 9, 30, 16, 0, tzinfo=UTC)


def test_six_hour_segments_in_utc_keep_the_result_cache() -> None:
    now = datetime(2026, 9, 30, 14, 47, 18, tzinfo=UTC)

    window = build_segment_query_window(now, 30, 360, UTC)

    assert window.query_needs_unaligned_steps is False


def test_every_point_the_query_returns_has_its_own_segment() -> None:
    zurich = ZoneInfo("Europe/Zurich")
    now = datetime(2026, 9, 30, 14, 47, 18, tzinfo=UTC)
    for days_back, segment_minutes in ((1, 10), (3, 30), (30, 360)):
        window = build_segment_query_window(now, days_back, segment_minutes, zurich)
        grid = _grid_for(window, zurich)
        step = timedelta(minutes=segment_minutes)
        points = []
        moment = window.query_start_utc
        while moment <= window.query_end_utc:
            points.append(_point(moment, 1))
            moment += step

        fill_segment_grid(grid, [{"metric": {}, "values": points}], zurich, segment_minutes, _add_count)

        counts = [segment.count for day in grid for segment in day.segments]
        assert counts == [1] * len(points), (days_back, segment_minutes)
