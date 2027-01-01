"""The token counts and the live window: what the engine reported, and what left.

Two properties carry most of the value here. First, tokens are the engine's own numbers
-- read out of responses this gateway forwards anyway, in either API family's shape,
split across chunks or not -- and a response that reported nothing counts nothing.
Second, the live traffic window is derived entirely from the counters: raw counts per
2-second bucket, appended to a Redis Stream one entry per closed bucket, quiet buckets
included, so a missing entry means "not measured" and never zero.
"""

import json
from typing import Any, Self

import pytest

from api_gateway.sparklines import SparklinePublisher, SparklineRecorder
from api_gateway.usage_scan import (
    MAX_SCANNED_JSON_RESPONSE_BYTES,
    JsonBufferingUsageScan,
    ResponseUsageScan,
    StreamingResponseUsageScan,
    usage_from_payload,
)


class TestUsageShapes:
    def test_openai_non_streaming(self) -> None:
        usage = usage_from_payload(
            {"choices": [], "usage": {"prompt_tokens": 9, "completion_tokens": 4}}
        )
        assert (usage.input_tokens, usage.output_tokens) == (9, 4)

    def test_anthropic_non_streaming(self) -> None:
        usage = usage_from_payload(
            {"type": "message", "usage": {"input_tokens": 5, "output_tokens": 6}}
        )
        assert (usage.input_tokens, usage.output_tokens) == (5, 6)

    def test_anthropic_stream_events_report_each_side(self) -> None:
        start = usage_from_payload(
            {"type": "message_start", "message": {"usage": {"input_tokens": 5}}}
        )
        delta = usage_from_payload({"type": "message_delta", "usage": {"output_tokens": 6}})
        assert (start.input_tokens, start.output_tokens) == (5, 0)
        assert (delta.input_tokens, delta.output_tokens) == (0, 6)

    def test_openai_cached_prompt_tokens_are_part_of_the_prompt(self) -> None:
        usage = usage_from_payload(
            {
                "usage": {
                    "prompt_tokens": 9,
                    "completion_tokens": 4,
                    "prompt_tokens_details": {"cached_tokens": 8},
                }
            }
        )
        assert (usage.input_tokens, usage.cached_input_tokens) == (9, 8)

    def test_anthropic_input_tokens_are_what_the_cache_did_not_answer(self) -> None:
        """Anthropic's prompt is input_tokens plus both cache counts; the metrics count
        the whole prompt for either API family."""
        usage = usage_from_payload(
            {
                "type": "message",
                "usage": {
                    "input_tokens": 5,
                    "cache_read_input_tokens": 100,
                    "cache_creation_input_tokens": 20,
                    "output_tokens": 6,
                },
            }
        )
        assert (usage.input_tokens, usage.cached_input_tokens) == (125, 100)

    @pytest.mark.parametrize(
        "details", [None, {}, {"cached_tokens": None}, {"cached_tokens": "8"}, "8"]
    )
    def test_an_engine_that_states_no_cached_count_leaves_it_unknown(self, details: Any) -> None:
        usage = usage_from_payload(
            {
                "usage": {
                    "prompt_tokens": 9,
                    "completion_tokens": 4,
                    "prompt_tokens_details": details,
                }
            }
        )
        assert usage.cached_input_tokens is None

    def test_a_stated_zero_is_a_count(self) -> None:
        usage = usage_from_payload(
            {
                "usage": {
                    "prompt_tokens": 9,
                    "completion_tokens": 4,
                    "prompt_tokens_details": {"cached_tokens": 0},
                }
            }
        )
        assert usage.cached_input_tokens == 0

    def test_a_response_without_usage_reports_none(self) -> None:
        assert usage_from_payload({"choices": [{"delta": {"content": "hi"}}]}) is None
        assert usage_from_payload({"type": "message", "content": []}) is None
        assert usage_from_payload({}) is None


class TestStreamingScan:
    def test_usage_arriving_in_a_final_chunk_split_across_tcp_boundaries(self) -> None:
        scan = StreamingResponseUsageScan()
        stream = (
            b'data: {"choices":[{"delta":{"content":"Hel'
            b'lo"}}]}\n\ndata: {"choices":[],"usage":{"prompt_tok'
            b'ens":9,"completion_tokens":4}}\n\ndata: [DONE]\n\n'
        )
        for start in range(0, len(stream), 7):
            scan.feed(stream[start : start + 7])
        usage = scan.finish()

        assert (usage.input_tokens, usage.output_tokens) == (9, 4)

    def test_anthropic_events_count_both_sides(self) -> None:
        scan = StreamingResponseUsageScan()
        scan.feed(b'event: message_start\ndata: {"type":"message_start","message":{"usage":{"input_tokens":5}}}\n\n')
        scan.feed(b'event: content_block_delta\ndata: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}\n\n')
        scan.feed(b'event: message_delta\ndata: {"type":"message_delta","usage":{"output_tokens":6}}\n\n')

        usage = scan.finish()
        assert (usage.input_tokens, usage.output_tokens) == (5, 6)

    def test_the_final_event_carries_the_whole_anthropic_usage(self) -> None:
        """A translated stream opens before the engine stated any count, so its
        message_delta carries the prompt's counts too."""
        scan = StreamingResponseUsageScan()
        scan.feed(b'data: {"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}\n\n')
        scan.feed(
            b'data: {"type":"message_delta","usage":{"input_tokens":5,'
            b'"cache_read_input_tokens":100,"output_tokens":6}}\n\n'
        )

        usage = scan.finish()
        assert (usage.input_tokens, usage.cached_input_tokens, usage.output_tokens) == (105, 100, 6)

    def test_a_stream_of_pings_and_done_reports_none(self) -> None:
        scan = StreamingResponseUsageScan()
        scan.feed(b'event: ping\ndata: {"type":"ping"}\n\n')
        scan.feed(b"data: [DONE]\n\n")

        assert scan.finish() is None

    def test_a_later_more_complete_report_wins(self) -> None:
        scan = StreamingResponseUsageScan()
        scan.feed(b'data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1}}\n\n')
        scan.feed(b'data: {"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":4}}\n\n')

        usage = scan.finish()
        assert (usage.input_tokens, usage.output_tokens) == (9, 4)


class TestJsonScan:
    def test_a_json_body_reports_usage(self) -> None:
        scan = JsonBufferingUsageScan()
        scan.feed(b'{"usage":{"prompt_tokens":9,')
        scan.feed(b'"completion_tokens":4}}')

        usage = scan.finish()
        assert (usage.input_tokens, usage.output_tokens) == (9, 4)

    def test_a_body_past_the_cap_reports_nothing_rather_than_guessing(self) -> None:
        scan = JsonBufferingUsageScan()
        scan.feed(b'{"usage":{"prompt_tokens":9,"completion_tokens":4}}')
        scan.feed(b"x" * (MAX_SCANNED_JSON_RESPONSE_BYTES + 1))

        assert scan.finish() is None

    def test_an_answer_nested_too_deeply_reports_nothing(self) -> None:
        scan = JsonBufferingUsageScan()
        scan.feed(b"[" * 100_000)

        assert scan.finish() is None

    def test_content_type_routing(self) -> None:
        assert isinstance(
            ResponseUsageScan.for_content_type("text/event-stream"), StreamingResponseUsageScan
        )
        assert isinstance(
            ResponseUsageScan.for_content_type("application/json; charset=utf-8"),
            JsonBufferingUsageScan,
        )
        assert ResponseUsageScan.for_content_type("text/plain") is None
        assert ResponseUsageScan.for_content_type(None) is None


class _Clock:
    """A settable wall clock, so bucket boundaries are exact rather than raced."""

    def __init__(self, now: float) -> None:
        self.now = now

    def __call__(self) -> float:
        return self.now


class _FakePipeline:
    def __init__(self, redis: "_FakeRedis") -> None:
        self._redis = redis
        self._commands: list[tuple[str, tuple[Any, ...], dict[str, Any]]] = []

    async def __aenter__(self) -> Self:
        return self

    async def __aexit__(self, *_exc: object) -> None:
        return None

    def xadd(self, name: str, fields: dict[str, str], *, id: str, minid: str) -> None:
        self._commands.append(("xadd", (name, fields), {"id": id, "minid": minid}))

    def expire(self, name: str, seconds: int) -> None:
        self._commands.append(("expire", (name, seconds), {}))

    async def execute(self) -> None:
        if self._redis.error is not None:
            raise self._redis.error
        self._redis.executed.append(self._commands)


class _FakeRedis:
    def __init__(self, error: Exception | None = None) -> None:
        self.error = error
        self.executed: list[list[tuple[str, tuple[Any, ...], dict[str, Any]]]] = []

    def pipeline(self, *, transaction: bool) -> _FakePipeline:
        assert transaction is True
        return _FakePipeline(self)


# 2026-09-30T12:00:00Z, a bucket boundary at every step the recorder uses.
T0 = 1_790_755_200.0


class TestSparklineRecorder:
    def test_counts_land_in_the_open_bucket_as_raw_counts(self) -> None:
        clock = _Clock(T0 + 0.5)
        recorder = SparklineRecorder(clock=clock)
        recorder.record_request(routing_model_id="qwen3.8-27b")
        recorder.record_tokens(routing_model_id="qwen3.8-27b", tokens=30)
        recorder.record_bytes(routing_model_id="qwen3.8-27b", byte_count=150)
        clock.now = T0 + 2.1

        ((index, bucket),) = recorder.closed_buckets(since_index=None)

        assert index * 2 == T0
        assert bucket.gateway_bytes == 150
        counts = bucket.models["qwen3.8-27b"]
        assert (counts.requests, counts.tokens, counts.bytes) == (1, 30, 150)

    def test_the_open_bucket_is_not_closed_yet(self) -> None:
        clock = _Clock(T0 + 0.5)
        recorder = SparklineRecorder(clock=clock)
        recorder.record_request(routing_model_id="qwen3.8-27b")

        (only,) = recorder.closed_buckets(since_index=None)

        # The bucket before the open one, quiet; the open one waits for its boundary.
        assert only[0] * 2 == T0 - 2
        assert only[1].models == {}

    def test_quiet_buckets_are_written_so_absent_means_not_measured(self) -> None:
        clock = _Clock(T0 + 0.5)
        recorder = SparklineRecorder(clock=clock)
        recorder.record_request(routing_model_id="qwen3.8-27b")
        clock.now = T0 + 8.5

        buckets = recorder.closed_buckets(since_index=None)

        assert [index * 2 - T0 for index, _ in buckets] == [0, 2, 4, 6]
        assert [bool(bucket.models) for _, bucket in buckets] == [True, False, False, False]

    def test_unrouted_traffic_counts_toward_the_gateway_only(self) -> None:
        clock = _Clock(T0 + 0.5)
        recorder = SparklineRecorder(clock=clock)
        recorder.record_request(routing_model_id="")
        recorder.record_bytes(routing_model_id="", byte_count=90)
        clock.now = T0 + 2.1

        ((_, bucket),) = recorder.closed_buckets(since_index=None)

        assert bucket.gateway_bytes == 90
        assert bucket.models == {}

    def test_buckets_older_than_the_window_are_dropped_whatever_redis_did(self) -> None:
        clock = _Clock(T0 + 0.5)
        recorder = SparklineRecorder(clock=clock)
        recorder.record_request(routing_model_id="qwen3.8-27b")
        # Redis took nothing for half an hour: the publisher still asks from T0.
        clock.now = T0 + 2 * 900

        buckets = recorder.closed_buckets(since_index=int(T0 // 2))

        # Memory is bounded by the window: 15 minutes of 2-second buckets.
        assert len(buckets) == 450
        assert all(not bucket.models for _, bucket in buckets)


class TestSparklinePublisher:
    async def test_each_closed_bucket_is_one_entry_trimmed_by_time_with_a_ttl(self) -> None:
        clock = _Clock(T0 + 0.5)
        recorder = SparklineRecorder(clock=clock)
        recorder.record_request(routing_model_id="qwen3.8-27b")
        clock.now = T0 + 4.2
        redis = _FakeRedis()
        publisher = SparklinePublisher(
            recorder=recorder,
            redis_url="redis://localhost:6379/0",
            instance_id="gateway-test",
            redis_client=redis,
        )

        assert await publisher.publish_once() is True

        (commands,) = redis.executed
        key = "onprem_ai:api_gateway_sparklines:gateway-test"
        assert [command[0] for command in commands] == ["xadd", "xadd", "expire"]
        first, second, expire = commands
        assert first[1][0] == key
        assert first[2]["id"] == f"{int(T0 * 1000)}-0"
        assert second[2]["id"] == f"{int((T0 + 2) * 1000)}-0"
        # Trimmed by the newest bucket's time minus the window, in the same command.
        assert first[2]["minid"] == str(int((T0 + 2) * 1000) - 900_000)
        assert expire[1] == (key, 30)
        # The latest bucket alone carries the current observation. Earlier
        # buckets can be retries and cannot reconstruct the calls in flight.
        assert "generations" not in first[1][1]
        assert json.loads(second[1][1]["generations"])["requests"] == []
        document = json.loads(first[1][1]["bucket"])
        assert document == {
            "bucket_seconds": 2,
            "gateway_bytes": 0,
            "models": {"qwen3.8-27b": {"requests": 1, "tokens": 0, "bytes": 0}},
        }

    async def test_failed_detail_encoding_keeps_aggregate_counts_and_recovers(
        self, monkeypatch, caplog
    ) -> None:
        clock = _Clock(T0 + 0.5)
        recorder = SparklineRecorder(clock=clock)
        redis = _FakeRedis()
        publisher = SparklinePublisher(
            recorder=recorder, redis_url="redis://localhost:6379/0", redis_client=redis
        )
        recorder.record_request(routing_model_id="___probe___model")
        clock.now += 2

        async def fail():
            raise RuntimeError("___probe___failed to encode batch")

        with monkeypatch.context() as patch:
            patch.setattr(recorder.generations, "take", fail)
            assert await publisher.publish_once()
        assert "___probe___failed to encode batch" in caplog.text
        fields = redis.executed[0][0][1][1]
        assert "generations" not in fields
        assert json.loads(fields["bucket"])["models"]["___probe___model"]["requests"] == 1
        clock.now += 2
        assert await publisher.publish_once()
        assert "generations" in redis.executed[1][0][1][1]
        await publisher.aclose()
        assert recorder.generations is None

    async def test_a_bucket_is_appended_once(self) -> None:
        clock = _Clock(T0 + 0.5)
        recorder = SparklineRecorder(clock=clock)
        clock.now = T0 + 2.2
        redis = _FakeRedis()
        publisher = SparklinePublisher(
            recorder=recorder,
            redis_url="redis://localhost:6379/0",
            instance_id="gateway-test",
            redis_client=redis,
        )
        await publisher.publish_once()
        clock.now = T0 + 4.2
        await publisher.publish_once()

        ids = [
            command[2]["id"]
            for commands in redis.executed
            for command in commands
            if command[0] == "xadd"
        ]
        assert ids == [f"{int(T0 * 1000)}-0", f"{int(T0 * 1000) + 2000}-0"]

    async def test_a_failed_append_is_logged_not_raised_and_the_buckets_wait(self) -> None:
        clock = _Clock(T0 + 0.5)
        recorder = SparklineRecorder(clock=clock)
        recorder.record_request(routing_model_id="qwen3.8-27b")
        clock.now = T0 + 2.2
        redis = _FakeRedis(error=ConnectionError("redis is down (test)"))
        publisher = SparklinePublisher(
            recorder=recorder,
            redis_url="redis://localhost:6379/0",
            instance_id="gateway-test",
            redis_client=redis,
        )

        assert await publisher.publish_once() is False

        redis.error = None
        assert await publisher.publish_once() is True
        (commands,) = redis.executed
        appended = [json.loads(c[1][1]["bucket"]) for c in commands if c[0] == "xadd"]
        assert appended[-1]["models"]["qwen3.8-27b"]["requests"] == 1

    async def test_a_stream_already_ahead_is_logged_and_the_publisher_moves_on(
        self, caplog: pytest.LogCaptureFixture
    ) -> None:
        from redis.exceptions import ResponseError

        clock = _Clock(T0 + 2.2)
        recorder = SparklineRecorder(clock=clock)
        redis = _FakeRedis(
            error=ResponseError(
                "The ID specified in XADD is equal or smaller than the target stream top item"
            )
        )
        publisher = SparklinePublisher(
            recorder=recorder,
            redis_url="redis://localhost:6379/0",
            instance_id="gateway-test",
            redis_client=redis,
        )

        assert await publisher.publish_once() is True
        assert "already holds buckets" in caplog.text
        assert "equal or smaller than the target stream top item" in caplog.text
