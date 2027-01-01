"""Request timing uses only data already forwarded by the gateway."""

import json
import time
from unittest.mock import patch

import pytest

from api_gateway.gateway_metrics import GatewayMetrics, RejectionReason, RequestAccounting
from api_gateway.token_experience import GenerationBatch, GenerationRecorder
from api_gateway.usage_scan import JsonBufferingUsageScan, StreamingResponseUsageScan


def start(metrics, operation="chat_completions", **options):
    request = RequestAccounting(
        metrics=metrics, operation=operation, api="openai", request_bytes=1,
        started_at=time.perf_counter() - 0.25, api_gateway_key_name="___probe___private", **options,
    )
    request.record_routing_model("___probe___model")
    return request


def latest(metrics):
    raw = metrics.sparklines.generations.take()
    assert "private" not in raw
    return GenerationBatch.model_validate_json(raw).requests


async def body(*chunks):
    for chunk in chunks:
        yield chunk


@pytest.mark.parametrize("operation,output,finish", [
    ("chat_completions", b'{"choices":[{"delta":{"reasoning_content":"private"}}]}', b'[DONE]'),
    ("chat_completions", b'{"choices":[{"delta":{"tool_calls":[{"id":"private"}]}}]}', b'[DONE]'),
    ("completions", b'{"choices":[{"text":"private"}]}', b'{"choices":[{"finish_reason":"stop"}]}'),
    ("messages", b'{"type":"content_block_delta","delta":{"thinking":"private"}}', b'{"type":"message_stop"}'),
])
async def test_first_output_excludes_headers_keepalives_and_empty_events(operation, output, finish):
    metrics = GatewayMetrics()
    accounting = start(metrics, operation)
    chunks = [
        b': keepalive\n\ndata: {"choices":[{"delta":{"role":"assistant"}}]}\n\n',
        b'data: ' + output[:5], output[5:] + b'\n\n',
        b'data: {"usage":{"prompt_tokens":5,"completion_tokens":21}}\n\n',
        b'data: ' + finish + b'\n\n',
    ]
    stream = accounting.wrapped(body(*chunks), 200, StreamingResponseUsageScan())
    waiting, = latest(metrics)
    assert waiting.outcome == "running" and waiting.first_token_ms is None
    for i, chunk in enumerate(chunks):
        assert await anext(stream) == chunk
        row, = latest(metrics)
        assert row.request_id == waiting.request_id
        assert (row.first_token_ms is not None) == (i >= 2)
    assert await anext(stream, None) is None
    done, = latest(metrics)
    assert done.first_token_ms >= 250 and done.duration_ms >= done.first_token_ms
    assert done.outcome == "served" and done.output_events == 1
    assert done.output_tokens == 21 and not latest(metrics)


@pytest.mark.parametrize("last,reason", [
    (b'data: {"error":{"message":"private"}}\n\n', "stream_error"),
    (b'event: error\ndata: private\n\n', "stream_error"),
    (b'data: {"choices":[{"finish_reason":"error"}]}\n\n', "stream_error"),
    (b'', "stream_cut"),
])
async def test_interrupted_200_does_not_become_a_success(last, reason):
    metrics = GatewayMetrics()
    stream = start(metrics).wrapped(body(b'data: {"choices":[{"text":"a"}]}\n\n', last),
                                    200, StreamingResponseUsageScan())
    assert len([part async for part in stream]) == 2
    row, = latest(metrics)
    assert (row.outcome, row.http_status, row.failure) == ("failed", 200, reason)


async def test_non_streamed_output_has_no_first_token_or_estimated_counts():
    metrics = GatewayMetrics()
    stream = start(metrics).wrapped(body(b'{"usage":{"prompt_tokens":1,"completion_tokens":23}}'),
                                    200, JsonBufferingUsageScan())
    assert [part async for part in stream]
    row, = latest(metrics)
    assert row.first_token_ms is None and row.output_tokens == 23
    request = start(metrics)
    request.rejected(RejectionReason.CLIENT_DISCONNECTED)
    row, = latest(metrics)
    assert row.outcome == "aborted" and row.failure == "client_disconnected"
    start(metrics, "embeddings").rejected(RejectionReason.NO_SUCH_ROUTE)
    assert not latest(metrics)


def test_request_bursts_are_bounded_and_visible():
    recorder = GenerationRecorder()
    with patch("api_gateway.token_experience.MAX_REQUESTS", 1):
        first = recorder.start(time.perf_counter())
        assert recorder.start(time.perf_counter()) is None
        assert json.loads(recorder.take())["truncated"]
        recorder.finish(first)
        assert len(json.loads(recorder.take())["requests"]) == 1


def test_model_prefixed_generation_keeps_the_passthrough_metric_label():
    metrics = GatewayMetrics()
    request = start(metrics, "passthrough_route", engine_operation="messages")
    assert request.operation == "passthrough_route"
    request.rejected(RejectionReason.NO_SUCH_ROUTE)
    row, = latest(metrics)
    assert row.outcome == "failed" and row.failure == RejectionReason.NO_SUCH_ROUTE.metrics_label


async def test_a_json_error_inside_200_surfaces_without_the_engine_body():
    metrics = GatewayMetrics()
    stream = start(metrics).wrapped(body(b'{"error":{"message":"private"}}'),
                                    200, JsonBufferingUsageScan())
    assert [part async for part in stream]
    row, = latest(metrics)
    assert (row.outcome, row.http_status, row.failure) == ("failed", 200, "response_error")


async def test_a_cancelled_iterator_and_an_engine_refusal_have_different_outcomes():
    metrics = GatewayMetrics()
    chunk = b'data: {"choices":[{"text":"private"}]}\n\n'
    stream = start(metrics).wrapped(body(chunk, chunk), 200, StreamingResponseUsageScan())
    assert await anext(stream) == chunk
    await stream.aclose()
    row, = latest(metrics)
    assert row.outcome == "aborted" and row.first_token_ms is not None
    request = start(metrics)
    request.engine_refused_in_stream(503)
    stream = request.wrapped(body(b'event: error\ndata: private\n\n'), 200, StreamingResponseUsageScan())
    assert [part async for part in stream]
    row, = latest(metrics)
    assert (row.outcome, row.http_status, row.failure) == ("failed", 200, "engine_http_503")
