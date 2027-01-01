"""Long requests through a real gateway: a real HTTP server, a real tunnel session.

Exercise a prefill longer than a proxy's idle limit, a pause between chunks,
a client that gives up before the first byte, an inference node with every request
slot busy, and a first-token deadline that grows with the prompt. The timings are shortened here (the production values are code in
``request_timing.py``); every assertion is about ordering and bytes on the wire.
"""

from __future__ import annotations

import asyncio
import json
import socket

import httpx
import pytest
import uvicorn
from prometheus_client import CollectorRegistry
from registry_support import samples_of
from tunnel_support import TunnelNode, TunnelReply, openai_upstreams

from api_gateway import long_requests, main, tunnel
from api_gateway.gateway_metrics import GatewayMetrics
from api_gateway.request_timing import (
    FIRST_TOKEN_DEADLINE_FLOOR_SECONDS,
    REQUEST_TIMEOUT_SECONDS,
    first_token_deadline_seconds,
)
from api_gateway.token_experience import GenerationBatch, GenerationRecorder
from api_gateway.tunnel import InferenceTunnelRegistry
from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb

MODEL = "qwen3.8-flash-next"


def _free_port() -> int:
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        return probe.getsockname()[1]


@pytest.fixture
async def gateway(monkeypatch: pytest.MonkeyPatch):
    """A real uvicorn server running the gateway app, with one connected inference node
    serving ``MODEL``, and the request-path timings shortened."""
    metrics = GatewayMetrics(registry=CollectorRegistry())
    registry = InferenceTunnelRegistry(metrics=metrics)
    engine = TunnelNode()
    await engine.serve()
    connection = engine.connection()
    await registry.register(connection)
    await registry.replace_routes(
        connection,
        pb.InferenceGatewayRouteSet(
            route_set_revision=1,
            routes=[
                pb.InferenceGatewayRoute(
                    inference_service_id="service-a",
                    inference_service_replica_id="replica-a",
                    routing_model_id=MODEL,
                    api_family_upstreams=openai_upstreams(),
                )
            ],
        ),
    )
    monkeypatch.setattr(main, "registry", registry)
    monkeypatch.setattr(main, "gateway_metrics", metrics)
    monkeypatch.setattr(main, "api_key_auth", None)
    monkeypatch.setattr(main, "EARLY_COMMIT_SECONDS", 0.2)
    monkeypatch.setattr(long_requests, "STREAM_KEEPALIVE_INTERVAL_SECONDS", 0.1)
    monkeypatch.setattr(main, "first_token_deadline_seconds", lambda _characters: 3.0)
    port = _free_port()
    server = uvicorn.Server(
        uvicorn.Config(main.app, host="127.0.0.1", port=port, lifespan="off", log_level="warning")
    )
    serving = asyncio.ensure_future(server.serve())
    while not server.started:
        await asyncio.sleep(0.01)
    try:
        yield f"http://127.0.0.1:{port}", engine, connection, metrics
    finally:
        server.should_exit = True
        await serving
        await engine.aclose()
        await registry.aclose()


def _chat(stream: bool) -> dict:
    return {"model": MODEL, "stream": stream, "messages": [{"role": "user", "content": "hi"}]}


async def _stream_bytes(url: str, payload: dict) -> tuple[int, dict, list[tuple[float, bytes]]]:
    """Status, headers, and every chunk with the moment it arrived."""
    loop = asyncio.get_running_loop()
    started = loop.time()
    chunks: list[tuple[float, bytes]] = []
    async with (
        httpx.AsyncClient(timeout=30) as client,
        client.stream("POST", f"{url}/v1/chat/completions", json=payload) as response,
    ):
        async for chunk in response.aiter_raw():
            chunks.append((loop.time() - started, chunk))
        return response.status_code, dict(response.headers), chunks


async def test_a_long_prefill_commits_early_and_keeps_the_connection_warm(gateway) -> None:
    """The engine takes 1.5 s to its first token -- seven early-commit windows. The
    client has headers and a first byte within the window, keepalives while it waits,
    and then the engine's own stream, with the anti-buffering headers."""
    url, engine, _connection, _metrics = gateway

    async def slow_prefill(engine: TunnelNode, request: TunnelReply) -> None:
        await asyncio.sleep(1.5)
        request.respond_start(200, "text/event-stream")
        await request.respond_body(b'data: {"choices":[]}\n\n')
        await request.respond_body(b"data: [DONE]\n\n")
        await request.respond_end()

    engine.script = slow_prefill
    status, headers, chunks = await _stream_bytes(url, _chat(stream=True))

    assert status == 200
    assert headers["x-accel-buffering"] == "no"
    assert "no-transform" in headers["cache-control"]
    first_at, first = chunks[0]
    assert first == long_requests.STREAM_OPEN_COMMENT
    assert first_at < 1.0, f"the first byte took {first_at:.2f}s: the prefill was silent"
    body = b"".join(chunk for _at, chunk in chunks)
    assert body.count(long_requests.KEEPALIVE_COMMENT) >= 3
    assert body.endswith(b"data: [DONE]\n\n")


async def test_a_fast_engine_failure_keeps_its_own_status(gateway) -> None:
    """An engine that refuses inside the early-commit window is passed through as it
    answered: the client reads a 400 and the engine's reason, not a 200 stream."""
    url, engine, _connection, _metrics = gateway

    async def refuse(engine: TunnelNode, request: TunnelReply) -> None:
        request.respond_start(400, "application/json")
        await request.respond_body(b'{"error":{"message":"bad temperature"}}')
        await request.respond_end()

    engine.script = refuse
    status, _headers, chunks = await _stream_bytes(url, _chat(stream=True))

    assert status == 400
    assert b"bad temperature" in b"".join(chunk for _at, chunk in chunks)


async def test_a_pause_between_chunks_is_kept_alive_not_cut(gateway, monkeypatch) -> None:
    """A reasoning pause longer than the keepalive interval gets keepalives; the stream
    finishes. The gap limit is what ends a stall, and a pause inside it is not one."""
    url, engine, _connection, _metrics = gateway

    async def pause(engine: TunnelNode, request: TunnelReply) -> None:
        request.respond_start(200, "text/event-stream")
        await request.respond_body(b'data: {"choices":[{"delta":{}}]}\n\n')
        await asyncio.sleep(0.8)
        await request.respond_body(b"data: [DONE]\n\n")
        await request.respond_end()

    engine.script = pause
    status, _headers, chunks = await _stream_bytes(url, _chat(stream=True))

    body = b"".join(chunk for _at, chunk in chunks)
    assert status == 200
    assert body.count(long_requests.KEEPALIVE_COMMENT) >= 3
    assert body.endswith(b"data: [DONE]\n\n")


async def test_a_stalled_stream_ends_with_an_error_event(gateway, monkeypatch) -> None:
    url, engine, _connection, _metrics = gateway
    monkeypatch.setattr(long_requests, "STREAM_CHUNK_IDLE_TIMEOUT_SECONDS", 0.5)

    async def stall(engine: TunnelNode, request: TunnelReply) -> None:
        request.respond_start(200, "text/event-stream")
        await request.respond_body(b'data: {"choices":[{"delta":{}}]}\n\n')

    engine.script = stall
    status, _headers, chunks = await _stream_bytes(url, _chat(stream=True))

    body = b"".join(chunk for _at, chunk in chunks)
    assert status == 200
    last_event = body.strip().split(b"\n\n")[-1]
    assert b'"error"' in last_event and b"produced no data" in last_event
    async with asyncio.timeout(5):
        await engine.wait_for(lambda: bool(engine.cancelled))


async def test_past_the_first_token_deadline_a_committed_stream_says_so(gateway) -> None:
    url, engine, _connection, _metrics = gateway

    async def never(engine: TunnelNode, request: TunnelReply) -> None:
        return

    engine.script = never
    status, _headers, chunks = await _stream_bytes(url, _chat(stream=True))

    body = b"".join(chunk for _at, chunk in chunks)
    assert status == 200
    assert b"ttft_deadline_exceeded" in body
    async with asyncio.timeout(5):
        await engine.wait_for(lambda: bool(engine.cancelled))


def _requests_by_ending(metrics: GatewayMetrics) -> dict[tuple[str, ...], float]:
    """Every counted request: ("answered", status class, outcome) or ("refused", reason)."""
    endings = {
        ("answered", labels["status_class"], labels["outcome"]): count
        for labels, count in samples_of(metrics, "onprem_ai_api_gateway_requests_total")
    }
    for labels, count in samples_of(metrics, "onprem_ai_api_gateway_rejections_total"):
        endings[("refused", labels["reason"])] = count
    return endings


async def _never_answers(engine: TunnelNode, request: TunnelReply) -> None:
    return


async def _sends_only_its_head(engine: TunnelNode, request: TunnelReply) -> None:
    request.respond_start(200, "text/event-stream")


async def _falls_silent(engine: TunnelNode, request: TunnelReply) -> None:
    request.respond_start(200, "text/event-stream")
    await request.respond_body(b'data: {"choices":[{"delta":{}}]}\n\n')


def _refuses_late(status: int):
    async def script(engine: TunnelNode, request: TunnelReply) -> None:
        # Past the early commit: the client already has its 200.
        await asyncio.sleep(0.5)
        request.respond_start(status, "application/json")
        await request.respond_body(b'{"error":{"message":"the prompt is too long"}}')
        await request.respond_end()

    return script


@pytest.mark.parametrize(
    ("script", "ending"),
    [
        (_never_answers, ("refused", "ttft_deadline")),
        (_sends_only_its_head, ("refused", "ttft_deadline")),
        (_falls_silent, ("answered", "2xx", "failed")),
        (_refuses_late(400), ("answered", "4xx", "served")),
        (_refuses_late(500), ("answered", "5xx", "served")),
    ],
)
async def test_a_stream_that_fails_after_its_200_is_counted_once_as_what_it_was(
    gateway, monkeypatch, script, ending: tuple[str, ...]
) -> None:
    """The client's 200 says nothing about how the request ended. Counted as a success
    beside its failure, it was two requests, and the client's own mistake (a prompt that
    is too long) read as an engine failure."""
    url, engine, _connection, metrics = gateway
    monkeypatch.setattr(long_requests, "STREAM_CHUNK_IDLE_TIMEOUT_SECONDS", 0.5)
    engine.script = script

    status, _headers, chunks = await _stream_bytes(url, _chat(stream=True))

    assert status == 200
    assert b'"error"' in chunks[-1][1]
    assert _requests_by_ending(metrics) == {ending: 1.0}


async def test_an_answer_cut_off_at_the_size_limit_names_its_model(gateway, monkeypatch) -> None:
    url, engine, _connection, metrics = gateway
    monkeypatch.setattr(tunnel, "MAX_RESPONSE_BYTES", 10)
    engine.script = _falls_silent

    with pytest.raises(httpx.RemoteProtocolError):
        await _stream_bytes(url, _chat(stream=True))

    assert samples_of(metrics, "onprem_ai_api_gateway_response_limit_trips_total") == [
        ({"routing_model_id": MODEL, "api_gateway_key_name": ""}, 1.0)
    ]
    assert _requests_by_ending(metrics) == {("answered", "2xx", "failed"): 1.0}


@pytest.mark.parametrize("stream", [False, True])
async def test_a_client_that_leaves_before_the_first_byte_cancels_the_engine(
    gateway, stream: bool
) -> None:
    """Before this, a client that gave up during a long prefill left the engine
    generating to the end for nobody: the gateway never wrote to the client, so it
    never noticed it was gone."""
    url, engine, _connection, _metrics = gateway

    async def never(engine: TunnelNode, request: TunnelReply) -> None:
        return

    engine.script = never
    async with httpx.AsyncClient() as client:
        with pytest.raises(httpx.ReadTimeout):
            await client.post(
                f"{url}/v1/chat/completions", json=_chat(stream), timeout=0.1
            )
    async with asyncio.timeout(5):
        await engine.wait_for(lambda: bool(engine.started) and engine.cancelled == engine.started)


async def test_a_node_with_every_slot_busy_is_a_clear_retryable_refusal(
    gateway, monkeypatch
) -> None:
    """When a bound is set, a request that cannot get a slot in time is refused plainly."""
    url, _engine, connection, _metrics = gateway
    monkeypatch.setattr(tunnel, "REQUEST_SLOT_WAIT_SECONDS", 0.2)
    connection.request_slots = asyncio.Semaphore(2)
    for _ in range(2):
        await connection.request_slots.acquire()
    async with httpx.AsyncClient(timeout=10) as client:
        response = await client.post(f"{url}/v1/chat/completions", json=_chat(False))
    assert response.status_code == 503
    assert response.headers["retry-after"] == "2"
    assert "concurrent requests" in response.json()["error"]["message"]


async def test_the_tunnel_does_not_throttle_below_its_stream_limit(gateway) -> None:
    """Many more requests than any engine runs at once are carried at once: the engine,
    not the tunnel, decides how much runs concurrently. The tunnel's own bound is its
    connection's stream limit (2048 streams on the node's side), kept below it so the
    control stream always finds one."""
    url, engine, _connection, _metrics = gateway
    assert 1024 <= tunnel.MAX_CONCURRENT_REQUESTS < 2048
    release = asyncio.Event()

    async def held(engine: TunnelNode, request: TunnelReply) -> None:
        await release.wait()
        request.respond_start(200, "application/json")
        await request.respond_body(b"{}")
        await request.respond_end()

    engine.script = held
    async with httpx.AsyncClient(timeout=30, limits=httpx.Limits(max_connections=200)) as client:
        requests = [
            asyncio.ensure_future(client.post(f"{url}/v1/chat/completions", json=_chat(False)))
            for _ in range(100)
        ]
        async with asyncio.timeout(10):
            await engine.wait_for(lambda: len(engine.started) >= 100)
        release.set()
        responses = await asyncio.gather(*requests)
    assert [response.status_code for response in responses] == [200] * 100


def test_the_first_token_deadline_grows_with_the_prompt() -> None:
    small = first_token_deadline_seconds(1_000)
    large = first_token_deadline_seconds(500_000)
    huge = first_token_deadline_seconds(5_000_000)
    assert small == FIRST_TOKEN_DEADLINE_FLOOR_SECONDS
    # The old fixed 90 s cut a half-megabyte prompt off; the curve allows ~5 minutes.
    assert large > 240
    assert huge == REQUEST_TIMEOUT_SECONDS


async def test_a_cancel_whose_cleanup_fails_leaves_an_error_report(monkeypatch) -> None:
    """A forward whose cleanup raises (the cancel did not reach the inference node) may
    leave the engine generating for nobody: the failure is reported, never discarded."""
    reports: list[dict[str, object]] = []

    def capture(**kwargs: object) -> str:
        reports.append(kwargs)
        return "report-1"

    monkeypatch.setattr(long_requests.error_reports, "report_failure", capture)
    started = asyncio.Event()

    async def forward() -> None:
        try:
            started.set()
            await asyncio.Event().wait()
        finally:
            raise ConnectionError("the inference node's tunnel is down")

    task = asyncio.ensure_future(forward())
    await started.wait()
    await long_requests.cancel_and_wait(task)

    assert len(reports) == 1
    assert reports[0]["operation"] == "cancel an abandoned request"
    assert "the inference node's tunnel is down" in str(reports[0]["message"])
    assert isinstance(reports[0]["exception"], ConnectionError)


async def test_a_cancelled_caller_stays_cancelled_while_it_waits_for_a_cancel() -> None:
    """The caller's own cancellation is never absorbed with the forward's."""
    forward_started = asyncio.Event()
    forward_entered_cleanup = asyncio.Event()
    finish_cleanup = asyncio.Event()

    async def forward() -> None:
        try:
            forward_started.set()
            await asyncio.Event().wait()
        finally:
            forward_entered_cleanup.set()
            await finish_cleanup.wait()

    task = asyncio.ensure_future(forward())
    await forward_started.wait()
    caller = asyncio.ensure_future(long_requests.cancel_and_wait(task))
    await forward_entered_cleanup.wait()
    caller.cancel()
    with pytest.raises(asyncio.CancelledError):
        await caller
    finish_cleanup.set()
    with pytest.raises(asyncio.CancelledError):
        await task


@pytest.mark.parametrize("disconnect", [False, True])
async def test_internal_stream_keeps_the_client_waiting_and_releases_the_tunnel(
    gateway, monkeypatch, disconnect: bool
) -> None:
    url, engine, connection, metrics = gateway
    metrics.sparklines.generations = GenerationRecorder()
    monkeypatch.setattr(main.gateway_settings, "stream_for_non_streaming_clients", True)
    observed = asyncio.Event()
    original = main.RequestAccounting.observe_engine_event

    def observe(accounting, payload):
        original(accounting, payload)
        observed.set()

    monkeypatch.setattr(main.RequestAccounting, "observe_engine_event", observe)
    async with asyncio.timeout(8), httpx.AsyncClient(timeout=6) as client:
        waiting = asyncio.create_task(client.post(f"{url}/v1/chat/completions", json=_chat(False)))
        request = await engine.next_request()
        assert json.loads(request.body)["stream"] is True
        request.respond_start(200, "text/event-stream")
        await request.respond_body(b'data: {"choices":[{"delta":{"content":"abc"}}]}\n\n')
        await observed.wait()
        assert not waiting.done()
        row, = GenerationBatch.model_validate_json(await metrics.sparklines.generations.take()).requests
        assert row.outcome == "running" and row.first_token_ms is not None and row.output_events == 1
        # Changing the setting mid-answer only affects subsequent calls.
        monkeypatch.setattr(main.gateway_settings, "stream_for_non_streaming_clients", False)
        if disconnect:
            waiting.cancel()
            with pytest.raises(asyncio.CancelledError):
                await waiting
            await engine.wait_for(lambda: bool(engine.cancelled))
        else:
            await request.respond_body(b'data: {"choices":[{"delta":{},"finish_reason":"stop"}]}\n\n')
            await request.respond_body(b'data: [DONE]\n\n')
            await request.respond_end()
            response = await waiting
            assert response.json()["choices"][0]["message"]["content"] == "abc"
            assert _requests_by_ending(metrics) == {("answered", "2xx", "served"): 1.0}
        assert not connection.pending
        assert len(engine.started) == 1
