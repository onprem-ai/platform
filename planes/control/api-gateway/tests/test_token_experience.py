"""Request timing uses only data already forwarded by the gateway."""

import asyncio
import json
import threading
import time
from unittest.mock import patch

import pytest

from api_gateway import token_experience
from api_gateway.gateway_metrics import GatewayMetrics, RejectionReason, RequestAccounting
from api_gateway.token_experience import GenerationBatch, GenerationRecorder
from api_gateway.usage_scan import JsonBufferingUsageScan, StreamingResponseUsageScan


def monitored_metrics():
    metrics = GatewayMetrics()
    metrics.sparklines.generations = GenerationRecorder()
    return metrics


def start(metrics, operation="chat_completions", **options):
    request = RequestAccounting(
        metrics=metrics, operation=operation, api="openai", request_bytes=1,
        started_at=time.perf_counter() - 0.25, api_gateway_key_name="___probe___private", **options,
    )
    request.record_routing_model("___probe___model")
    return request


async def latest(metrics):
    raw = await metrics.sparklines.generations.take()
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
    metrics = monitored_metrics()
    accounting = start(metrics, operation)
    chunks = [
        b': keepalive\n\ndata: {"choices":[{"delta":{"role":"assistant"}}]}\n\n',
        b'data: ' + output[:5], output[5:] + b'\n\n',
        b'data: {"usage":{"prompt_tokens":5,"completion_tokens":21}}\n\n',
        b'data: ' + finish + b'\n\n',
    ]
    stream = accounting.wrapped(body(*chunks), 200, StreamingResponseUsageScan())
    waiting, = await latest(metrics)
    assert waiting.outcome == "running" and waiting.first_token_ms is None
    for i, chunk in enumerate(chunks):
        assert await anext(stream) == chunk
        row, = await latest(metrics)
        assert row.request_id == waiting.request_id
        assert (row.first_token_ms is not None) == (i >= 2)
    assert await anext(stream, None) is None
    done, = await latest(metrics)
    assert done.first_token_ms >= 250 and done.duration_ms >= done.first_token_ms
    assert done.outcome == "served" and done.output_events == 1
    assert done.output_tokens == 21 and not await latest(metrics)


@pytest.mark.parametrize("last,reason", [
    (b'data: {"error":{"message":"private"}}\n\n', "stream_error"),
    (b'event: error\ndata: private\n\n', "stream_error"),
    (b'data: {"choices":[{"finish_reason":"error"}]}\n\n', "stream_error"),
    (b'data: {"choices":[{"text":"x"},{"finish_reason":"error"}]}\n\n', "stream_error"),
    (b'', "stream_cut"),
])
async def test_interrupted_200_does_not_become_a_success(last, reason):
    metrics = monitored_metrics()
    stream = start(metrics).wrapped(body(b'data: {"choices":[{"text":"a"}]}\n\n', last),
                                    200, StreamingResponseUsageScan())
    assert len([part async for part in stream]) == 2
    row, = await latest(metrics)
    assert (row.outcome, row.http_status, row.failure) == ("failed", 200, reason)


async def test_non_streamed_output_has_no_first_token_or_estimated_counts():
    metrics = monitored_metrics()
    stream = start(metrics).wrapped(body(b'{"usage":{"prompt_tokens":1,"completion_tokens":23}}'),
                                    200, JsonBufferingUsageScan())
    assert [part async for part in stream]
    row, = await latest(metrics)
    assert row.first_token_ms is None and row.output_tokens == 23
    request = start(metrics)
    request.rejected(RejectionReason.CLIENT_DISCONNECTED)
    row, = await latest(metrics)
    assert row.outcome == "aborted" and row.failure == "client_disconnected"
    start(metrics, "embeddings").rejected(RejectionReason.NO_SUCH_ROUTE)
    assert not await latest(metrics)


async def test_request_bursts_are_bounded_and_visible():
    recorder = GenerationRecorder()
    with patch("api_gateway.token_experience.MAX_REQUESTS", 1):
        first = recorder.start(time.perf_counter())
        assert recorder.start(time.perf_counter()) is None
        assert json.loads(await recorder.take())["truncated"]
        recorder.finish(first)
        recorder.finish(recorder.start(time.perf_counter()))
        batch = json.loads(await recorder.take())
        assert batch["truncated"] and len(batch["requests"]) == 1
        assert not json.loads(await recorder.take())["truncated"]


async def test_model_prefixed_generation_keeps_the_passthrough_metric_label():
    metrics = monitored_metrics()
    request = start(metrics, "passthrough_route", engine_operation="messages")
    assert request.operation == "passthrough_route"
    request.rejected(RejectionReason.NO_SUCH_ROUTE)
    row, = await latest(metrics)
    assert row.outcome == "failed" and row.failure == RejectionReason.NO_SUCH_ROUTE.metrics_label


async def test_a_json_error_inside_200_surfaces_without_the_engine_body():
    metrics = monitored_metrics()
    stream = start(metrics).wrapped(body(b'{"error":{"message":"private"}}'),
                                    200, JsonBufferingUsageScan())
    assert [part async for part in stream]
    row, = await latest(metrics)
    assert (row.outcome, row.http_status, row.failure) == ("failed", 200, "response_error")


async def test_a_cancelled_iterator_and_an_engine_refusal_have_different_outcomes():
    metrics = monitored_metrics()
    chunk = b'data: {"choices":[{"text":"private"}]}\n\n'
    stream = start(metrics).wrapped(body(chunk, chunk), 200, StreamingResponseUsageScan())
    assert await anext(stream) == chunk
    await stream.aclose()
    row, = await latest(metrics)
    assert row.outcome == "aborted" and row.first_token_ms is not None
    request = start(metrics)
    request.engine_refused_in_stream(503)
    stream = request.wrapped(body(b'event: error\ndata: private\n\n'), 200, StreamingResponseUsageScan())
    assert [part async for part in stream]
    row, = await latest(metrics)
    assert (row.outcome, row.http_status, row.failure) == ("failed", 200, "engine_http_503")


async def test_without_a_publisher_scanning_only_counts_reported_usage():
    metrics = GatewayMetrics()
    scan = StreamingResponseUsageScan()
    chunks = [
        b'data: {"choices":[{"text":"private"}]}\n\n',
        b'data: {"usage":{"prompt_tokens":5,"completion_tokens":21}}\n\n',
        b'data: [DONE]\n\n',
    ]
    stream = start(metrics).wrapped(body(*chunks), 200, scan)
    assert [part async for part in stream] == chunks
    assert scan.generation is None
    assert scan.finish().output_tokens == 21


async def test_stream_finishes_while_a_worker_encodes_the_earlier_snapshot(monkeypatch):
    metrics = monitored_metrics()
    loop = asyncio.get_running_loop()
    entered = asyncio.Event()
    release = threading.Event()
    encode = token_experience._encode_batch
    event_loop_thread = threading.get_ident()

    def blocked_encode(*args):
        assert threading.get_ident() != event_loop_thread
        loop.call_soon_threadsafe(entered.set)
        assert release.wait(timeout=5)
        return encode(*args)

    monkeypatch.setattr(token_experience, "_encode_batch", blocked_encode)
    chunks = [
        b'data: {"choices":[{"delta":{"role":"assistant"}}]}\n\n',
        b'data: {"choices":[{"text":"private"},{"text":"second"}]}\n\n',
        b'data: [DONE]\n\n',
    ]
    stream = start(metrics).wrapped(body(*chunks), 200, StreamingResponseUsageScan())
    assert await anext(stream) == chunks[0]
    pending = asyncio.create_task(latest(metrics))
    try:
        await asyncio.wait_for(entered.wait(), timeout=5)
        assert [chunk async for chunk in stream] == chunks[1:]
        assert not pending.done()
    finally:
        release.set()
    waiting, = await pending
    done, = await latest(metrics)
    assert waiting.request_id == done.request_id
    assert waiting.outcome == "running" and waiting.first_token_ms is None
    assert waiting.output_events == 0 and waiting.duration_ms is None
    assert done.outcome == "served" and done.first_token_ms is not None
    assert done.output_events == 1 and done.duration_ms is not None
