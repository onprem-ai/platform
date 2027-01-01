"""Reading the API gateways' live traffic streams into one snapshot.

The properties pinned here: two gateway instances are two streams and the fleet's chart
shows the sum; counts become rates over each step with no smoothing, a wider step sums
its buckets; a step no gateway measured has no point while a measured quiet step is
zero; an unreadable entry or a dead Redis never takes the channel down; and "no gateway
is publishing" is None rather than a flat zero line, because a dead fleet and a quiet
fleet are different states.
"""

import json
from datetime import UTC, datetime
from typing import Any

import pytest
from redis.exceptions import ConnectionError as RedisConnectionError

from control_plane.api_gateway_sparklines import (
    API_GATEWAY_BUCKET_SECONDS,
    API_GATEWAY_CHART_WINDOWS,
    TOKEN_EXPERIENCE_WINDOWS,
    ApiGatewaySparklineReader,
    window_extent,
)
from control_plane.live_chart_windows import LiveChartWindow
from control_plane.usage_agent_reads import live_traffic

# A step boundary for every step the windows use (2, 4 and 6 seconds).
NOW = datetime.fromtimestamp(1_790_755_200, tz=UTC)
END = int(NOW.timestamp())
FIVE_MINUTES = API_GATEWAY_CHART_WINDOWS.default()
FIFTEEN_MINUTES = API_GATEWAY_CHART_WINDOWS.windows[-1]


def bucket(
    *, gateway_bytes: int = 0, models: dict[str, dict[str, int]] | None = None
) -> dict[str, Any]:
    return {"bucket_seconds": 2, "gateway_bytes": gateway_bytes, "models": models or {}}


def entry(start_seconds: int, document: dict[str, Any] | str) -> tuple[bytes, dict[bytes, bytes]]:
    raw = document if isinstance(document, str) else json.dumps(document)
    return (f"{start_seconds * 1000}-0".encode(), {b"bucket": raw.encode()})


class _FakeRedis:
    """Streams by key, answering XRANGE by entry id the way Redis does."""

    def __init__(
        self,
        streams: dict[str, list[tuple[bytes, dict[bytes, bytes]]]] | None = None,
        *,
        broken: bool = False,
    ) -> None:
        self._streams = streams or {}
        self._broken = broken
        self.scanned_types: list[str] = []

    async def scan_iter(self, match: str, count: int, _type: str):  # noqa: ARG002
        # An async generator, exactly as redis-py yields keys.
        self.scanned_types.append(_type)
        if self._broken:
            raise RedisConnectionError("redis is down (test)")
        for key in self._streams:
            yield key.encode()

    async def xrange(self, key: bytes, min: str, max: str):  # noqa: A002
        if self._broken:
            raise RedisConnectionError("redis is down (test)")
        low = int(min.split("-")[0])
        high = int(max.split("-")[0])
        return [
            each
            for each in self._streams[key.decode()]
            if low <= int(each[0].decode().split("-")[0]) <= high
        ]


def reader_of(redis: _FakeRedis) -> ApiGatewaySparklineReader:
    return ApiGatewaySparklineReader(redis)  # type: ignore[arg-type]


def test_every_window_ends_on_its_step_and_spans_its_minutes() -> None:
    moment = END + 5.5
    for window in API_GATEWAY_CHART_WINDOWS.windows:
        start, end = window_extent(datetime.fromtimestamp(moment, tz=UTC), window)
        assert end % window.step_seconds == 0
        assert end <= moment < end + window.step_seconds
        assert end - start == window.window_minutes * 60


def test_each_chart_step_contains_whole_gateway_buckets() -> None:
    for window in API_GATEWAY_CHART_WINDOWS.windows:
        assert window.step_seconds % API_GATEWAY_BUCKET_SECONDS == 0


def test_a_window_the_channel_does_not_offer_is_refused_with_the_choices() -> None:
    assert API_GATEWAY_CHART_WINDOWS.find(7) is None
    assert "[3, 5, 10, 15]" in API_GATEWAY_CHART_WINDOWS.refusal(7)
    assert LiveChartWindow(window_minutes=5, step_seconds=2) == FIVE_MINUTES


async def test_counts_become_rates_over_their_own_step_with_no_smoothing() -> None:
    reader = reader_of(
        _FakeRedis(
            {
                "onprem_ai:api_gateway_sparklines:gateway-a": [
                    entry(
                        END - 6,
                        bucket(
                            gateway_bytes=300,
                            models={"qwen3.8-27b": {"requests": 1, "tokens": 40, "bytes": 200}},
                        ),
                    ),
                    entry(END - 4, bucket()),
                    entry(END - 2, bucket()),
                ]
            }
        )
    )

    snapshot = await reader.read_snapshot(FIVE_MINUTES, NOW)

    assert snapshot is not None
    assert snapshot.bucket_seconds == 2
    assert snapshot.window_minutes == 5
    assert snapshot.window_minutes_choices == [3, 5, 10, 15]
    assert snapshot.default_window_minutes == 5
    (tokens,) = snapshot.model_tokens.series
    (requests,) = snapshot.model_requests.series
    (data_rate,) = snapshot.model_data_rate.series
    (gateway,) = snapshot.gateway_data_rate.series
    # 40 tokens in a 2-second step is 20 t/s, and the quiet steps after it are zero,
    # not a fading tail.
    assert [(p.timestamp - END, p.value) for p in tokens.points] == [(-6, 20.0), (-4, 0.0), (-2, 0.0)]
    # One request in 2 seconds is 30 requests a minute.
    assert [p.value for p in requests.points] == [30.0, 0.0, 0.0]
    assert [p.value for p in data_rate.points] == [100.0, 0.0, 0.0]
    # The gateway's total carries unattributed bytes too.
    assert [p.value for p in gateway.points] == [150.0, 0.0, 0.0]


async def test_a_wider_step_sums_its_buckets() -> None:
    reader = reader_of(
        _FakeRedis(
            {
                "onprem_ai:api_gateway_sparklines:gateway-a": [
                    entry(END - 6, bucket(models={"m": {"requests": 1, "tokens": 30, "bytes": 0}})),
                    entry(END - 4, bucket(models={"m": {"requests": 2, "tokens": 30, "bytes": 0}})),
                    entry(END - 2, bucket()),
                ]
            }
        )
    )

    snapshot = await reader.read_snapshot(FIFTEEN_MINUTES, NOW)

    assert snapshot is not None
    assert snapshot.bucket_seconds == 6
    (tokens,) = snapshot.model_tokens.series
    (requests,) = snapshot.model_requests.series
    # One 6-second step from END-6: 60 tokens is 10 t/s, 3 requests is 30 per minute.
    assert [(p.timestamp - END, p.value) for p in tokens.points] == [(-6, 10.0)]
    assert [p.value for p in requests.points] == [30.0]


async def test_two_gateway_instances_are_summed_into_one_fleet_window() -> None:
    reader = reader_of(
        _FakeRedis(
            {
                "onprem_ai:api_gateway_sparklines:gateway-a": [
                    entry(END - 2, bucket(models={"m": {"requests": 0, "tokens": 4, "bytes": 0}}))
                ],
                "onprem_ai:api_gateway_sparklines:gateway-b": [
                    entry(END - 2, bucket(models={"m": {"requests": 0, "tokens": 6, "bytes": 0}}))
                ],
            }
        )
    )

    snapshot = await reader.read_snapshot(FIVE_MINUTES, NOW)

    assert snapshot is not None
    (series,) = snapshot.model_tokens.series
    assert series.labels == {"model": "m"}
    assert [p.value for p in series.points] == [5.0]


async def test_a_step_no_gateway_measured_has_no_point() -> None:
    # The gateway was down between END-8 and END-2: nothing was measured there, and the
    # chart shows a gap rather than a zero it never counted.
    reader = reader_of(
        _FakeRedis(
            {
                "onprem_ai:api_gateway_sparklines:gateway-a": [
                    entry(END - 10, bucket(models={"m": {"requests": 1, "tokens": 0, "bytes": 0}})),
                    entry(END - 2, bucket()),
                ]
            }
        )
    )

    snapshot = await reader.read_snapshot(FIVE_MINUTES, NOW)

    assert snapshot is not None
    (requests,) = snapshot.model_requests.series
    assert [p.timestamp - END for p in requests.points] == [-10, -2]


async def test_a_model_starts_its_series_at_its_first_traffic() -> None:
    reader = reader_of(
        _FakeRedis(
            {
                "onprem_ai:api_gateway_sparklines:gateway-a": [
                    entry(END - 6, bucket()),
                    entry(END - 4, bucket(models={"m": {"requests": 1, "tokens": 0, "bytes": 0}})),
                    entry(END - 2, bucket()),
                ]
            }
        )
    )

    snapshot = await reader.read_snapshot(FIVE_MINUTES, NOW)

    assert snapshot is not None
    (requests,) = snapshot.model_requests.series
    assert [p.timestamp - END for p in requests.points] == [-4, -2]


async def test_only_the_picked_window_is_read() -> None:
    three_minutes = API_GATEWAY_CHART_WINDOWS.windows[0]
    reader = reader_of(
        _FakeRedis(
            {
                "onprem_ai:api_gateway_sparklines:gateway-a": [
                    entry(END - 4 * 60, bucket(models={"old": {"requests": 1, "tokens": 0, "bytes": 0}})),
                    entry(END - 2, bucket(models={"new": {"requests": 1, "tokens": 0, "bytes": 0}})),
                ]
            }
        )
    )

    snapshot = await reader.read_snapshot(three_minutes, NOW)

    assert snapshot is not None
    assert [series.labels for series in snapshot.model_requests.series] == [{"model": "new"}]
    assert snapshot.window_end_timestamp - snapshot.window_start_timestamp == 180


async def test_the_open_step_is_left_for_the_next_tick() -> None:
    # A bucket starting at the window's end is still counting; drawn now it would read
    # as a drop.
    reader = reader_of(
        _FakeRedis(
            {
                "onprem_ai:api_gateway_sparklines:gateway-a": [
                    entry(END - 2, bucket()),
                    entry(END, bucket(models={"m": {"requests": 1, "tokens": 0, "bytes": 0}})),
                ]
            }
        )
    )

    snapshot = await reader.read_snapshot(FIVE_MINUTES, NOW)

    assert snapshot is not None
    assert snapshot.model_requests.series == []


async def test_a_live_gateway_with_nothing_in_the_window_is_a_snapshot_not_none() -> None:
    reader = reader_of(_FakeRedis({"onprem_ai:api_gateway_sparklines:gateway-a": []}))

    snapshot = await reader.read_snapshot(FIVE_MINUTES, NOW)

    assert snapshot is not None
    assert snapshot.model_tokens.series == []


async def test_only_streams_are_scanned() -> None:
    redis = _FakeRedis({})

    await reader_of(redis).read_snapshot(FIVE_MINUTES, NOW)

    assert redis.scanned_types == ["stream"]


async def test_no_gateway_publishing_is_none_not_a_flat_zero_line() -> None:
    assert await reader_of(_FakeRedis({})).read_snapshot(FIVE_MINUTES, NOW) is None


async def test_a_dead_redis_is_reported_and_the_channel_survives(
    caplog: pytest.LogCaptureFixture,
) -> None:
    assert await reader_of(_FakeRedis(broken=True)).read_snapshot(FIVE_MINUTES, NOW) is None
    assert "redis is down (test)" in caplog.text


async def test_an_unreadable_bucket_is_skipped_with_its_reason_logged(
    caplog: pytest.LogCaptureFixture,
) -> None:
    reader = reader_of(
        _FakeRedis(
            {
                "onprem_ai:api_gateway_sparklines:gateway-a": [
                    entry(END - 4, "{not json"),
                    entry(END - 2, bucket(models={"m": {"requests": 1, "tokens": 0, "bytes": 0}})),
                ]
            }
        )
    )

    with caplog.at_level("WARNING"):
        snapshot = await reader.read_snapshot(FIVE_MINUTES, NOW)

    assert snapshot is not None
    assert "unreadable" in caplog.text
    assert "gateway-a" in caplog.text
    (requests,) = snapshot.model_requests.series
    assert [p.timestamp - END for p in requests.points] == [-2]


def observation(number: int, **changes: Any) -> dict[str, Any]:
    return {
        "request_id": f"{number:032x}", "routing_model_id": "___probe___model",
        "started_at_ms": END * 1000 - 5500, "first_token_ms": 1000,
        "duration_ms": 5000, "output_events": 10, "output_tokens": 80,
        "outcome": "served", "http_status": 200, **changes,
    }


def measured(at: int, *requests: dict[str, Any]) -> tuple[bytes, dict[bytes, bytes]]:
    item = entry(at - 2, bucket())
    item[1][b"generations"] = json.dumps({
        "observed_at_ms": at * 1000, "requests": requests, "truncated": False,
    }).encode()
    return item


async def test_token_experience_counts_a_stream_once_and_only_measures_successful_decode() -> None:
    open_call = {"outcome": "running", "duration_ms": None, "output_tokens": None}
    reader = reader_of(_FakeRedis({
        "gateway-a": [
            measured(END - 2, observation(1, output_events=4, **open_call), observation(2, **open_call)),
            measured(END, observation(1), observation(3, duration_ms=1200),
                     observation(4, outcome="failed", failure="stream_error"),
                     observation(5, **open_call)),
        ],
        "gateway-b": [
            measured(END - 70, observation(6, started_at_ms=(END - 76) * 1000)),
            measured(END, observation(7, output_tokens=40), observation(8, output_tokens=120),
                     observation(9, first_token_ms=None), observation(10, outcome="aborted")),
        ],
    }))
    ordinary = await reader.read_snapshot(FIVE_MINUTES, NOW)
    assert ordinary and ordinary.token_experience is None
    snapshot = await reader.read_snapshot(TOKEN_EXPERIENCE_WINDOWS.default(), NOW)
    assert snapshot and snapshot.token_experience
    data = snapshot.token_experience
    assert data.measured_requests == 4
    assert data.decode_tokens_per_second
    assert data.decode_tokens_per_second.model_dump() == {"p10": 10, "p50": 20, "p90": 30}
    assert data.time_to_first_token_seconds and data.time_to_first_token_seconds.p50 == 1
    assert len(data.medians) == 1 and data.medians[0].decode_tokens_per_second == 20
    assert data.running_requests == data.failed_requests == data.aborted_requests == 1
    rows = {int(row.request_id, 16): row for row in data.requests}
    assert len(rows) == 9 and 2 not in rows
    assert rows[1].progress == [(END * 1000, 6)]
    assert rows[4].http_status == 200 and rows[4].failure == "stream_error"
    assert all(rows[n].decode_tokens_per_second is None for n in [3, 4, 5, 9, 10])
    assert rows[6].decode_tokens_per_second == 20


@pytest.mark.parametrize("minutes", [5, 10, 15])
async def test_traffic_window_covers_the_same_calls_in_charts_and_summary(minutes: int) -> None:
    entries = []
    for age in (720, 420, 120):
        at = END - age
        entries.append(measured(at, *(
            observation(age + i, started_at_ms=(at - 6) * 1000) for i in range(3)
        )))
    # A late report for a request outside the window must not reappear.
    entries.append(measured(END, observation(1, started_at_ms=(END - 950) * 1000)))
    window = TOKEN_EXPERIENCE_WINDOWS.find(minutes)
    assert window
    snapshot = await reader_of(_FakeRedis({"gateway": entries})).read_snapshot(window, NOW)
    assert snapshot and snapshot.token_experience
    assert snapshot.window_minutes_choices == [15, 10, 5]
    assert snapshot.default_window_minutes == 5 and snapshot.window_minutes == minutes
    data = snapshot.token_experience
    assert data.summary_seconds == minutes * 60
    assert data.measured_requests == len(data.requests) == 3 * (minutes // 5)
    assert min(point.at.timestamp() for point in data.medians) == END - (minutes * 60 - 180)


async def test_traffic_focus_separates_services_sharing_a_name_and_preserves_unrouted_calls() -> None:
    def served(n: int, service: str, replica: str, tokens: int) -> dict[str, Any]:
        return observation(n, inference_service_id=service, inference_service_replica_id=replica,
                           output_tokens=tokens)

    reader = reader_of(_FakeRedis({"gateway": [measured(
        END, served(1, "one", "a", 8), served(2, "one", "a", 12), served(3, "one", "a", 16),
        served(4, "one", "b", 40), served(5, "two", "c", 400), observation(6, outcome="failed"),
    )]}))
    snapshot = await reader.read_snapshot(TOKEN_EXPERIENCE_WINDOWS.default(), NOW)
    assert snapshot and snapshot.token_experience
    data = snapshot.token_experience
    assert data.request_count == 6 and data.failed_requests == 1
    assert data.by_service["one"].request_count == 4 and data.by_service["one"].failed_requests == 0
    assert data.by_service["two"].measured_requests == 1
    assert data.by_replica["a"].measured_requests == 3
    assert data.by_replica["a"].medians[0].decode_tokens_per_second == 3
    assert data.by_replica["b"].medians == []
    spread = data.by_replica["b"].decode_tokens_per_second
    assert spread and spread.p50 == 10
    assert data.requests[-1].inference_service_replica_id is None
    assert "by_replica" not in live_traffic(snapshot).model_dump_json()


async def test_agent_summary_limits_detail_and_omits_event_history() -> None:
    reader = reader_of(_FakeRedis({"gateway": [measured(END, *map(observation, range(12)))]}))
    snapshot = await reader.read_snapshot(TOKEN_EXPERIENCE_WINDOWS.default(), NOW)
    assert snapshot
    summary = live_traffic(snapshot).token_experience
    assert summary and summary.measured_requests == 12 and len(summary.recent_requests) == 10
    assert "progress" not in summary.model_dump_json() and "medians" not in summary.model_dump_json()


async def test_unmeasured_is_distinct_from_quiet_and_stale_calls_do_not_stay_open() -> None:
    old = entry(END - 4, bucket())
    reader = reader_of(_FakeRedis({"gateway": [old]}))
    snapshot = await reader.read_snapshot(TOKEN_EXPERIENCE_WINDOWS.default(), NOW)
    assert snapshot and snapshot.token_experience is None
    old[1][b"generations"] = b"invalid"
    reader = reader_of(_FakeRedis({
        "gateway": [old, measured(END)],
        "stale": [measured(END - 8, observation(1, outcome="running", duration_ms=None))],
    }))
    snapshot = await reader.read_snapshot(TOKEN_EXPERIENCE_WINDOWS.default(), NOW)
    assert snapshot and snapshot.token_experience
    data = snapshot.token_experience
    assert data.truncated and data.requests == [] and data.decode_tokens_per_second is None


async def test_token_experience_limit_keeps_newer_calls_across_gateways(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr("control_plane.token_experience.MAX_REQUESTS", 2)
    reader = reader_of(_FakeRedis({
        "gateway-a": [
            measured(END - 2, observation(1, started_at_ms=END * 1000 - 8000)),
            measured(END, observation(2)),
        ],
        "gateway-b": [measured(END, observation(3))],
    }))
    snapshot = await reader.read_snapshot(TOKEN_EXPERIENCE_WINDOWS.default(), NOW)
    assert snapshot and snapshot.token_experience
    assert snapshot.token_experience.truncated
    assert [int(row.request_id, 16) for row in snapshot.token_experience.requests] == [2, 3]
