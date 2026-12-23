"""Calendar-day segment grids: the shared time math of the usage chart endpoints.

Every usage chart draws the same shape -- days in the operator's timezone, each day
split into fixed-length segments -- whatever the payload per segment is (tokens,
requests, Watt-hours, rejections). The grid builders here produce that shape exactly
once; each endpoint parametrizes the per-segment Pydantic model (a ``SegmentGridDay``
subclass and a segment factory) and how a sample value is accumulated into a segment.

The query window and the grid agree on one convention: a range-query point stamped
``T`` carries the rollup over the segment that ENDS at ``T`` (``increase_pure(x[10m])`` at
``T`` is the increase over ``(T-10m, T]``). The window therefore asks for points at
every segment end, including the end of the segment still in progress, and the fill
files each point into the segment before its timestamp.

The counters are read with ``increase_pure()``, never ``increase()``. A counter's series
begins with its first event, and the metrics database first sees it with everything
counted until that push: ``increase()`` takes that first value as the starting point and
drops it, so the first requests of every new API gateway key, model or refusal reason
were missing. ``increase_pure()`` counts from zero. Its limit: when no samples arrived at
the very start of the window (the metrics database was down) and the counter's process
kept running, the first point after the gap holds the counter's whole value.
"""

from collections.abc import Callable, Sequence
from datetime import UTC, datetime, timedelta, tzinfo

from pydantic import BaseModel, ConfigDict


class SegmentQueryWindow(BaseModel):
    """The segment-aligned window one usage read covers, and the range query it asks.

    ``grid_start_utc`` is the start of the first segment (the day range's start,
    floored to a segment boundary in the operator's timezone); ``grid_end_utc`` is now,
    inside the last, still-running segment.
    """

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    grid_start_utc: datetime
    grid_end_utc: datetime
    segment_minutes: int

    @property
    def step(self) -> str:
        return f"{self.segment_minutes}m"

    @property
    def query_start_utc(self) -> datetime:
        """The first point: the end of the first segment."""
        return self.grid_start_utc + timedelta(minutes=self.segment_minutes)

    @property
    def query_end_utc(self) -> datetime:
        """The last point: the end of the segment now falls in, which lies in the future.

        Ending the query at now instead would leave the running segment without a point
        of its own -- and VictoriaMetrics' result cache rounds ``end`` down to a step
        multiple, so the newest segment would never fill until it had closed.
        """
        segment = timedelta(minutes=self.segment_minutes)
        segments_elapsed = (self.grid_end_utc - self.grid_start_utc) // segment
        return self.grid_start_utc + (segments_elapsed + 1) * segment

    @property
    def query_needs_unaligned_steps(self) -> bool:
        """Whether the points fall off VictoriaMetrics' own step-multiple grid.

        With its result cache on, VictoriaMetrics moves ``start`` and ``end`` to epoch
        multiples of the step. Local segment boundaries are such multiples for 10- and
        30-minute segments in every half-hour timezone, but a 6-hour segment in, say,
        Europe/Berlin is not; such a query must bypass the cache, or every point would
        straddle two segments.
        """
        step_seconds = self.segment_minutes * 60
        return int(self.query_start_utc.timestamp()) % step_seconds != 0


def build_segment_query_window(
    now_utc: datetime,
    days: int,
    segment_minutes: int,
    local_tz: tzinfo,
) -> SegmentQueryWindow:
    """The window ``days`` back from now, its start floored to a local segment boundary."""
    start_local = (now_utc - timedelta(days=days)).astimezone(local_tz)
    minute_of_day = start_local.hour * 60 + start_local.minute
    floored_minute = minute_of_day - minute_of_day % segment_minutes
    segment_start_local = start_local.replace(
        hour=floored_minute // 60, minute=floored_minute % 60, second=0, microsecond=0
    )
    return SegmentQueryWindow(
        grid_start_utc=segment_start_local.astimezone(UTC),
        grid_end_utc=now_utc,
        segment_minutes=segment_minutes,
    )


class SegmentGridDay[SegmentT: BaseModel](BaseModel):
    """One calendar day of time segments."""

    date: str
    start_segment: int
    segments: list[SegmentT]


def build_empty_segment_grid[DayT: SegmentGridDay](
    start_utc: datetime,
    end_utc: datetime,
    segment_minutes: int,
    local_tz: tzinfo,
    day_class: type[DayT],
    create_empty_segment: Callable[[], BaseModel],
) -> list[DayT]:
    """Build the empty segment grid aligned to calendar days in the local timezone.

    The first day carries only the segments from the window's start, and the last only
    those before its end, so a partial day renders as a partial bar rather than one that
    pretends the whole day was in the window.
    """
    segments_per_day = 24 * 60 // segment_minutes
    result: list[DayT] = []

    start_local = start_utc.astimezone(local_tz)
    end_local = end_utc.astimezone(local_tz)

    current_date = start_local.date()
    end_date = end_local.date()

    while current_date <= end_date:
        if current_date == start_local.date():
            start_seg = (start_local.hour * 60 + start_local.minute) // segment_minutes
        else:
            start_seg = 0

        if current_date == end_date:
            end_seg = (end_local.hour * 60 + end_local.minute) // segment_minutes + 1
            end_seg = min(end_seg, segments_per_day)
        else:
            end_seg = segments_per_day

        segment_count = max(0, end_seg - start_seg)
        result.append(
            day_class(
                date=current_date.isoformat(),
                start_segment=start_seg,
                segments=[create_empty_segment() for _ in range(segment_count)],
            )
        )
        current_date += timedelta(days=1)

    return result


def copy_grid_with_empty_segments[DayT: SegmentGridDay](
    days: Sequence[DayT],
    create_empty_segment: Callable[[], BaseModel],
) -> list[DayT]:
    """Copy a day grid's shape (dates, start segments, segment counts) with zeroed segments."""
    return [
        type(day)(
            date=day.date,
            start_segment=day.start_segment,
            segments=[create_empty_segment() for _ in day.segments],
        )
        for day in days
    ]


def fill_segment_grid[SegmentT: BaseModel](
    days: Sequence[SegmentGridDay[SegmentT]],
    vm_result: list[dict],
    local_tz: tzinfo,
    segment_minutes: int,
    accumulate_segment_value: Callable[[SegmentT, float], None],
) -> None:
    """Accumulate a VictoriaMetrics range-query result into a day grid.

    Each point is the rollup over the segment ending at its timestamp, so it lands in
    the segment that starts one segment earlier, in the grid's timezone. Points outside
    the grid -- a date the window does not carry, or a segment index outside a trimmed
    day -- are skipped: they are not this window's to report.
    """
    date_index = {day.date: day for day in days}
    segment = timedelta(minutes=segment_minutes)

    for series in vm_result:
        for timestamp, value_text in series.get("values", []):
            try:
                value = float(value_text)
            except (ValueError, TypeError):
                continue

            moment_utc = datetime.fromtimestamp(float(timestamp), tz=UTC) - segment
            moment_local = moment_utc.astimezone(local_tz)
            day_data = date_index.get(moment_local.date().isoformat())
            if day_data is None:
                continue

            segment_index = (moment_local.hour * 60 + moment_local.minute) // segment_minutes
            local_index = segment_index - day_data.start_segment
            if 0 <= local_index < len(day_data.segments):
                accumulate_segment_value(day_data.segments[local_index], value)
