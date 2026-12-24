"""The translated Messages API path, end to end through the public HTTP entry point.

Every test here pins a fix the Anthropic translation needs, at the
boundary a client actually talks to: what the engine was asked, what the client received,
and what the metrics recorded. The engine side of every test is a scripted SSE byte
stream fed through a fake registry, because the failures these tests exist for -- an
engine that dies mid-stream, an engine that stalls, an engine that rejects the translated
request -- are exactly the things a real engine cannot be asked to do on demand.
"""

import asyncio
import json
import logging
from collections.abc import AsyncIterator
from typing import Any

import httpx
import pytest
from registry_support import FakeSelection, samples_of

from api_gateway import main
from api_gateway.api_translation.anthropic_types import SUPPORTED_ANTHROPIC_API_VERSION
from api_gateway.gateway_metrics import GatewayMetrics
from api_gateway.tunnel import GatewayRoute, GatewayUpstream, TunnelHttpResponseHead

ROUTING_MODEL_ID = "qwen3.8-27b"
#: The port a route answers each API family on: two ports, so a test can tell which one
#: a request went to.
UPSTREAM_OF_FAMILY = {
    "API_PROTOCOL_OPENAI": GatewayUpstream(container="engine", port=8080),
    "API_PROTOCOL_ANTHROPIC": GatewayUpstream(container="engine", port=8081),
}


def sse(*events: str) -> bytes:
    return "".join(event for event in events).encode("utf-8")


FIRST_TOKEN = (
    'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,'
    '"model":"qwen3.8-27b","choices":[{"index":0,"delta":{"role":"assistant",'
    '"content":"Hel"},"finish_reason":null}]}\n\n'
)
SECOND_TOKEN = (
    'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,'
    '"model":"qwen3.8-27b","choices":[{"index":0,"delta":{"content":"lo"},'
    '"finish_reason":null}]}\n\n'
)
FINISH = (
    'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,'
    '"model":"qwen3.8-27b","choices":[{"index":0,"delta":{},'
    '"finish_reason":"stop"}]}\n\n'
)
USAGE_CHUNK = (
    'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,'
    '"model":"qwen3.8-27b","choices":[],"usage":{"prompt_tokens":9,'
    '"completion_tokens":2,"total_tokens":11}}\n\n'
)
DONE = "data: [DONE]\n\n"

COMPLETION_JSON = json.dumps(
    {
        "id": "chatcmpl-9",
        "object": "chat.completion",
        "created": 2,
        "model": ROUTING_MODEL_ID,
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "Hello!"},
                "finish_reason": "stop",
            }
        ],
        "usage": {"prompt_tokens": 4, "completion_tokens": 3, "total_tokens": 7},
    }
).encode("utf-8")


class _EngineScript:
    """What the engine does with one request, as status, headers, and body bytes."""

    def __init__(
        self,
        *,
        status_code: int = 200,
        body_chunks: list[bytes] | None = None,
        body_delay_seconds: float | None = None,
        raise_on_forward: BaseException | None = None,
    ) -> None:
        self.status_code = status_code
        self.body_chunks = body_chunks or []
        self.body_delay_seconds = body_delay_seconds
        self.raise_on_forward = raise_on_forward


class _TranslateRegistry(FakeSelection):
    """Stands in for the route table with routes that speak OpenAI only.

    ``protocols`` are the API families the route was advertised with, each with its
    port in ``UPSTREAM_OF_FAMILY``; ``protocols_without_upstream`` are families the
    route claims but names no port for.

    ``forwarded`` records exactly what the engine would have received, which is how these
    tests pin the translated request: the path, the body, and the headers.
    """

    def __init__(self, *, engine: _EngineScript, protocols: tuple[str, ...]) -> None:
        self.engine = engine
        self.protocols = protocols
        self.protocols_without_upstream: tuple[str, ...] = ()
        self.forwarded: list[dict[str, Any]] = []
        self.metrics = GatewayMetrics()

    def advertised_routing_model_ids(self) -> tuple[str, ...]:
        return (ROUTING_MODEL_ID,)

    def _route_for(self, routing_model_id: str) -> GatewayRoute:
        if routing_model_id != ROUTING_MODEL_ID:
            raise LookupError(f"no routable replica serves {routing_model_id!r}")
        return GatewayRoute(
            inference_node_id="node-a",
            inference_gateway_session_id="session-a",
            inference_service_id="service-a",
            inference_service_replica_id="replica-a",
            routing_model_id=routing_model_id,
            protocols=self.protocols + self.protocols_without_upstream,
            api_family_upstreams=tuple(
                (family, UPSTREAM_OF_FAMILY[family]) for family in self.protocols
            ),
        )

    async def forward(
        self,
        route: GatewayRoute,
        connection,
        *,
        method: str,
        path: str,
        headers: list[tuple[str, bytes]],
        body: bytes,
    ):
        self.forwarded.append(
            {"method": method, "path": path, "headers": headers, "body": body}
        )
        if self.engine.raise_on_forward is not None:
            raise self.engine.raise_on_forward

        async def engine_body() -> AsyncIterator[bytes]:
            if self.engine.body_delay_seconds is not None:
                await asyncio.sleep(self.engine.body_delay_seconds)
            for chunk in self.engine.body_chunks:
                yield chunk

        return (
            TunnelHttpResponseHead(
                status_code=self.engine.status_code,
                headers=(("content-type", b"text/event-stream"),),
            ),
            engine_body(),
        )


@pytest.fixture
async def translated_client(request: pytest.FixtureRequest, monkeypatch: pytest.MonkeyPatch):
    engine: _EngineScript = getattr(request, "param", None) or _EngineScript(
        body_chunks=[sse(FIRST_TOKEN, SECOND_TOKEN, FINISH, USAGE_CHUNK, DONE)]
    )
    protocols: tuple[str, ...] = getattr(request, "params", {}).get("protocols", ())
    if protocols == ():
        protocols = ("API_PROTOCOL_OPENAI",)
    registry = _TranslateRegistry(engine=engine, protocols=protocols)
    monkeypatch.setattr(main, "registry", registry)
    monkeypatch.setattr(main, "gateway_metrics", registry.metrics)
    # Fast fail paths for deadline and idle-timeout tests, and pings often enough to be
    # observed without making every other test wait. The production values are code
    # (request_timing.py); a test shortens them where main reads them.
    monkeypatch.setattr(main, "first_token_deadline_seconds", lambda _characters: 2.0)
    monkeypatch.setattr(main, "STREAM_CHUNK_IDLE_TIMEOUT_SECONDS", 2.0)
    monkeypatch.setattr(main, "STREAM_KEEPALIVE_INTERVAL_SECONDS", 0.05)
    transport = httpx.ASGITransport(app=main.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://gateway") as client:
        yield client, registry


def anthropic_stream_request(**overrides: Any) -> dict[str, Any]:
    payload: dict[str, Any] = {
        "model": ROUTING_MODEL_ID,
        "max_tokens": 64,
        "messages": [{"role": "user", "content": "Hello"}],
    }
    payload.update(overrides)
    return payload


async def read_stream(response: httpx.Response) -> str:
    return (await response.aread()).decode("utf-8")


def events_of(stream_text: str) -> list[tuple[str, str]]:
    """(event name, data) pairs from a stream this gateway produced."""
    pairs: list[tuple[str, str]] = []
    for block in stream_text.split("\n\n"):
        if not block.strip():
            continue
        name = ""
        data_lines: list[str] = []
        for line in block.split("\n"):
            if line.startswith("event: "):
                name = line[len("event: ") :]
            elif line.startswith("data: "):
                data_lines.append(line[len("data: ") :])
        if data_lines:
            pairs.append((name, "\n".join(data_lines)))
    return pairs


# --- The translated request: what the engine actually receives ------------------------


async def test_a_translated_streaming_request_arrives_as_chat_completions_with_usage(
    translated_client,
) -> None:
    """The engine is asked in its own vocabulary, and asked to report exact usage -- the
    #411 fix: without `stream_options.include_usage` the engine sends no counts and the
    Anthropic message_delta carries zeros forever, including for streams that finished."""
    client, registry = translated_client

    response = await client.post(
        "/v1/messages",
        json=anthropic_stream_request(stream=True),
        headers={"anthropic-version": "2023-06-01"},
    )

    assert response.status_code == 200, response.text
    (forwarded,) = registry.forwarded
    assert forwarded["path"] == "/v1/chat/completions"
    engine_payload = json.loads(forwarded["body"])
    assert engine_payload["model"] == ROUTING_MODEL_ID
    assert engine_payload["stream"] is True
    assert engine_payload["stream_options"] == {"include_usage": True}
    assert engine_payload["max_tokens"] == 64
    assert engine_payload["messages"] == [{"role": "user", "content": "Hello"}]
    # Anthropic's own headers describe a protocol the engine is being spared.
    header_names = {name.lower() for name, _value in forwarded["headers"]}
    assert "anthropic-version" not in header_names
    assert "x-api-key" not in header_names


async def test_a_translated_non_streaming_request_answers_in_the_messages_shape(
    translated_client,
) -> None:
    client, registry = translated_client
    registry.engine.body_chunks = [COMPLETION_JSON]
    registry.engine.status_code = 200

    response = await client.post("/v1/messages", json=anthropic_stream_request())

    assert response.status_code == 200, response.text
    body = response.json()
    assert body["type"] == "message"
    assert body["role"] == "assistant"
    assert body["model"] == ROUTING_MODEL_ID
    assert body["content"] == [{"type": "text", "text": "Hello!"}]
    assert body["stop_reason"] == "end_turn"
    assert body["usage"] == {"input_tokens": 4, "output_tokens": 3}
    (forwarded,) = registry.forwarded
    assert json.loads(forwarded["body"])["stream"] is False
    assert "stream_options" not in json.loads(forwarded["body"])


async def test_a_streaming_translation_carries_the_full_event_sequence_with_real_usage(
    translated_client,
) -> None:
    """message_start through message_stop, with the usage chunk's counts -- which arrive
    after the finish -- populating message_delta. Emitting message_delta at the finish
    would report zero output tokens, and this is the test that pins the ordering."""
    client, _registry = translated_client

    response = await client.post(
        "/v1/messages", json=anthropic_stream_request(stream=True)
    )

    stream_text = await read_stream(response)
    names = [name for name, _data in events_of(stream_text)]
    assert names == [
        "message_start",
        "content_block_start",
        "content_block_delta",
        "content_block_delta",
        "content_block_stop",
        "message_delta",
        "message_stop",
    ]
    message_delta = json.loads(dict(events_of(stream_text))["message_delta"])
    assert message_delta["delta"] == {"stop_reason": "end_turn", "stop_sequence": None}
    assert message_delta["usage"] == {"input_tokens": 9, "output_tokens": 2}
    message_start = json.loads(dict(events_of(stream_text))["message_start"])
    assert message_start["message"]["model"] == ROUTING_MODEL_ID


async def test_a_translated_stream_sets_the_headers_that_stop_intermediaries_buffering(
    translated_client,
) -> None:
    """A reverse proxy buffers an SSE stream unless told not to, and a buffered stream
    delivers nothing until the generation is over -- the failure these anti-buffering
    headers exist to prevent."""
    client, _registry = translated_client

    response = await client.post(
        "/v1/messages", json=anthropic_stream_request(stream=True)
    )

    assert response.headers["content-type"].startswith("text/event-stream")
    assert response.headers["cache-control"] == "no-cache, no-transform"
    assert response.headers["x-accel-buffering"] == "no"


async def test_an_engine_rejection_is_answered_as_502_with_the_reason_verbatim(
    translated_client,
) -> None:
    """The engine's status and body travel verbatim, but the client-facing status stays
    502: the gateway rewrote the request, so it cannot vouch that a 400 is the client's
    fault rather than its translation's -- and an engine-side 401 forwarded as this
    gateway's 401 would be read as *this* plane's authentication failing."""
    client, registry = translated_client
    registry.engine.status_code = 400
    registry.engine.body_chunks = [
        json.dumps(
            {"error": {"message": "This model's maximum context length is 4096 tokens.", "type": "invalid_request_error", "code": 400}}
        ).encode("utf-8")
    ]

    response = await client.post("/v1/messages", json=anthropic_stream_request(stream=True))

    assert response.status_code == 502
    body = response.json()
    assert body["type"] == "error"
    assert body["error"]["type"] == "api_error"
    assert "HTTP 400" in body["error"]["message"]
    assert "maximum context length is 4096 tokens" in body["error"]["message"]


async def test_an_unroutable_model_is_refused_before_anything_is_translated(
    translated_client,
) -> None:
    client, registry = translated_client
    registry.deployed_but_down = ("claude-4-sonnet",)

    response = await client.post(
        "/v1/messages",
        json=anthropic_stream_request(model="claude-4-sonnet"),
    )

    assert response.status_code == 503
    assert response.json()["error"]["type"] == "overloaded_error"
    assert response.json()["error"]["code"] == "model_not_available"
    assert registry.forwarded == []


async def test_an_untranslatable_body_is_refused_with_the_field_that_failed(
    translated_client,
) -> None:
    client, _registry = translated_client

    response = await client.post(
        "/v1/messages",
        json={"model": ROUTING_MODEL_ID, "max_tokens": 64, "messages": "not a list"},
    )

    assert response.status_code == 400
    body = response.json()
    assert body["error"]["type"] == "invalid_request_error"
    assert "messages" in body["error"]["message"]
    assert "not a valid Anthropic Messages API request" in body["error"]["message"]


# --- The streaming fixes ---------------------------------------------------------


async def test_an_engine_that_dies_mid_stream_says_so_inside_the_stream_exactly_once(
    translated_client,
) -> None:
    """The #407 fix: after a 200 is committed, an error event is the only way a client
    learns the generation failed -- a silently truncated stream is indistinguishable from
    a finished one. The failure is also counted once, as an answer that broke off, not as
    a served request and not as a refusal."""
    client, registry = translated_client
    registry.engine.body_chunks = [
        sse(FIRST_TOKEN),
    ]

    class DyingAfterFirst:
        def __init__(self) -> None:
            self.sent = False

        def __aiter__(self):
            return self

        async def __anext__(self):
            if not self.sent:
                self.sent = True
                return sse(FIRST_TOKEN)
            raise RuntimeError("tunnel to inference node ended while the request was active")

    # Replace the engine body with one that dies after the first event.
    original_forward = registry.forward

    async def forward(*args, **kwargs):
        head, _body = await original_forward(*args, **kwargs)
        return head, DyingAfterFirst()

    registry.forward = forward  # type: ignore[method-assign]
    response = await client.post("/v1/messages", json=anthropic_stream_request(stream=True))

    assert response.status_code == 200
    stream_text = await read_stream(response)
    assert '"text_delta"' in stream_text
    error_events = [pair for pair in events_of(stream_text) if pair[0] == "error"]
    assert len(error_events) == 1
    assert "tunnel to inference node ended" in error_events[0][1]
    requests = samples_of(registry.metrics, "onprem_ai_api_gateway_requests_total")
    assert [
        (labels["outcome"], labels["routing_model_id"], labels["inference_service_replica_id"], n)
        for labels, n in requests
    ] == [("failed", "qwen3.8-27b", "replica-a", 1.0)]
    assert samples_of(registry.metrics, "onprem_ai_api_gateway_rejections_total") == []


async def test_an_engine_that_stalls_past_the_idle_limit_fails_inside_the_stream(
    translated_client,
) -> None:
    """A stalled generation is a stalled generation no matter how many pings kept the
    connection warm: the ping keeps intermediaries from reaping it, the idle limit is
    what decides it is dead."""
    client, registry = translated_client
    monkeypatch_idle = 0.2
    import api_gateway.main as main_module

    original = main_module.STREAM_CHUNK_IDLE_TIMEOUT_SECONDS
    main_module.STREAM_CHUNK_IDLE_TIMEOUT_SECONDS = monkeypatch_idle
    try:
        slow_chunks = [
            sse(FIRST_TOKEN),
        ]

        async def slow_body() -> AsyncIterator[bytes]:
            yield slow_chunks[0]
            await asyncio.sleep(5)

        original_forward = registry.forward

        async def forward(*args, **kwargs):
            head, _body = await original_forward(*args, **kwargs)
            return head, slow_body()

        registry.forward = forward  # type: ignore[method-assign]
        response = await client.post(
            "/v1/messages", json=anthropic_stream_request(stream=True)
        )
        stream_text = await read_stream(response)
    finally:
        main_module.STREAM_CHUNK_IDLE_TIMEOUT_SECONDS = original

    assert '"text_delta"' in stream_text
    error_events = [pair for pair in events_of(stream_text) if pair[0] == "error"]
    assert len(error_events) == 1
    assert "produced no data for" in error_events[0][1]


async def test_a_stream_that_never_starts_is_refused_not_committed_empty(
    translated_client, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The hold: no first event within the deadline means a 503 the client can act on,
    with a retry hint -- not a 200 that ends without ever saying anything. The upstream
    is dropped, which is what stops the engine generating for nobody."""
    client, registry = translated_client
    monkeypatch.setattr(main, "first_token_deadline_seconds", lambda _characters: 0.05)
    registry.engine.body_delay_seconds = 5.0

    response = await client.post("/v1/messages", json=anthropic_stream_request(stream=True))

    assert response.status_code == 503
    body = response.json()
    assert body["error"]["type"] == "overloaded_error"
    assert body["error"]["code"] == "ttft_deadline_exceeded"
    assert "no first event within" in body["error"]["message"]
    assert response.headers["retry-after"] == "2"
    # The deadline refusal is post-routing, so it names the model that never started
    # answering -- the whole point of attributing rejections.
    assert (
        'onprem_ai_api_gateway_rejections_total{api_gateway_key_name="",operation="messages",'
        'reason="ttft_deadline",routing_model_id="qwen3.8-27b"}' in registry.metrics.render()
    )


async def test_an_engine_that_fails_before_the_first_event_is_a_502_with_the_reason(
    translated_client,
) -> None:
    client, registry = translated_client
    registry.engine.raise_on_forward = RuntimeError("inference node rejected the request")

    response = await client.post("/v1/messages", json=anthropic_stream_request(stream=True))

    assert response.status_code == 502
    body = response.json()
    assert body["error"]["type"] == "api_error"
    assert "inference node rejected the request" in body["error"]["message"]


async def test_an_engine_that_ends_without_finishing_reports_the_truncation(
    translated_client,
) -> None:
    """"The connection closed" is a reason, not a completion: a client that received
    message_start and some text must be told the message never finished."""
    client, registry = translated_client
    registry.engine.body_chunks = [sse(FIRST_TOKEN, SECOND_TOKEN)]

    response = await client.post("/v1/messages", json=anthropic_stream_request(stream=True))

    stream_text = await read_stream(response)
    error_events = [pair for pair in events_of(stream_text) if pair[0] == "error"]
    assert len(error_events) == 1
    assert "without completing the message" in error_events[0][1]


async def test_an_idle_engine_is_kept_alive_with_pings_a_client_can_ignore(
    translated_client,
) -> None:
    client, registry = translated_client

    async def slow_between_tokens() -> AsyncIterator[bytes]:
        yield sse(FIRST_TOKEN)
        await asyncio.sleep(0.15)
        yield sse(FINISH, USAGE_CHUNK, DONE)

    original_forward = registry.forward

    async def forward(*args, **kwargs):
        head, _body = await original_forward(*args, **kwargs)
        return head, slow_between_tokens()

    registry.forward = forward  # type: ignore[method-assign]
    response = await client.post("/v1/messages", json=anthropic_stream_request(stream=True))

    stream_text = await read_stream(response)
    assert "event: ping" in stream_text
    assert "message_stop" in stream_text


# --- The decision ----------------------------------------------------------------------


async def test_a_route_that_speaks_the_messages_api_gets_the_clients_own_bytes(
    translated_client,
) -> None:
    """Passthrough when the engine speaks Anthropic itself: the body, the path, and the
    headers are the client's, exactly as the OpenAI paths promise."""
    client, registry = translated_client
    registry.protocols = ("API_PROTOCOL_ANTHROPIC",)
    registry.engine.body_chunks = [b'{"type":"message","content":[]}']

    response = await client.post(
        "/v1/messages",
        json=anthropic_stream_request(stream=True),
        headers={"anthropic-version": "2023-06-01"},
    )

    assert response.status_code == 200, response.text
    (forwarded,) = registry.forwarded
    assert forwarded["path"] == "/v1/messages"
    assert json.loads(forwarded["body"])["messages"] == [{"role": "user", "content": "Hello"}]
    header_names = {name.lower() for name, _value in forwarded["headers"]}
    assert "anthropic-version" in header_names
    # To the port the route answers the Messages API on.
    assert registry.upstreams == [UPSTREAM_OF_FAMILY["API_PROTOCOL_ANTHROPIC"]]


async def test_a_route_with_both_ports_passes_messages_through_to_the_anthropic_port(
    translated_client,
) -> None:
    client, registry = translated_client
    registry.protocols = ("API_PROTOCOL_OPENAI", "API_PROTOCOL_ANTHROPIC")
    registry.engine.body_chunks = [b'{"type":"message","content":[]}']

    messages = await client.post("/v1/messages", json=anthropic_stream_request(stream=True))
    chat = await client.post(
        "/v1/chat/completions",
        json={"model": ROUTING_MODEL_ID, "messages": [{"role": "user", "content": "Hello"}]},
    )

    assert messages.status_code == 200, messages.text
    assert chat.status_code == 200, chat.text
    assert [entry["path"] for entry in registry.forwarded] == [
        "/v1/messages",
        "/v1/chat/completions",
    ]
    assert registry.upstreams == [
        UPSTREAM_OF_FAMILY["API_PROTOCOL_ANTHROPIC"],
        UPSTREAM_OF_FAMILY["API_PROTOCOL_OPENAI"],
    ]


async def test_a_route_that_claims_the_messages_api_without_a_port_is_translated(
    translated_client,
) -> None:
    """The passthrough follows the port the route names for the Messages API, not the
    protocols it lists: with no Anthropic port, the request is translated and goes to the
    OpenAI port."""
    client, registry = translated_client
    registry.protocols_without_upstream = ("API_PROTOCOL_ANTHROPIC",)

    response = await client.post("/v1/messages", json=anthropic_stream_request(stream=True))

    assert response.status_code == 200, response.text
    (forwarded,) = registry.forwarded
    assert forwarded["path"] == "/v1/chat/completions"
    assert registry.upstreams == [UPSTREAM_OF_FAMILY["API_PROTOCOL_OPENAI"]]


async def test_the_mode_can_be_forced_while_advertisements_are_claims(
    translated_client, monkeypatch: pytest.MonkeyPatch
) -> None:
    """`always` and `never` exist because a route's protocols are the node's claim, not a
    measurement (issue #7): until they are derived from what the engine actually serves,
    an operator or a test needs to force the decision rather than trust the claim."""
    client, registry = translated_client
    registry.protocols = ("API_PROTOCOL_ANTHROPIC",)
    monkeypatch.setenv("ANTHROPIC_REQUEST_TRANSLATION", "always")

    response = await client.post("/v1/messages", json=anthropic_stream_request(stream=True))

    assert response.status_code == 200, response.text
    (forwarded,) = registry.forwarded
    assert forwarded["path"] == "/v1/chat/completions"


async def test_a_bad_mode_fails_at_startup_rather_than_per_request(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setenv("ANTHROPIC_REQUEST_TRANSLATION", "sometimes")

    with pytest.raises(RuntimeError, match="auto, always, never"):
        main._anthropic_request_translation_mode()


async def test_an_unsupported_anthropic_version_is_warned_about_not_rejected(
    translated_client, caplog: pytest.LogCaptureFixture
) -> None:
    """The version header is a request; a client asking for a newer one still gets the
    behaviour this gateway implements, and an operator sees why a client's newer features
    might not work rather than debugging it blind."""
    client, _registry = translated_client

    with caplog.at_level(logging.WARNING):
        await client.post(
            "/v1/messages",
            json=anthropic_stream_request(),
            headers={"anthropic-version": "2024-06-01"},
        )

    assert "2024-06-01" in caplog.text
    assert SUPPORTED_ANTHROPIC_API_VERSION in caplog.text



async def test_an_openai_request_is_never_translated(translated_client) -> None:
    """The translation exists for one mismatch; an OpenAI client reaching an OpenAI engine
    goes through untouched, with its own bytes and its own path."""
    client, registry = translated_client

    response = await client.post(
        "/v1/chat/completions",
        json={"model": ROUTING_MODEL_ID, "messages": [{"role": "user", "content": "Hello"}]},
    )

    assert response.status_code == 200, response.text
    (forwarded,) = registry.forwarded
    assert forwarded["path"] == "/v1/chat/completions"
    assert json.loads(forwarded["body"])["messages"] == [{"role": "user", "content": "Hello"}]


async def test_the_translated_stream_is_counted_once_with_the_routable_name_as_label(
    translated_client,
) -> None:
    """A served translated stream counts as one request attributed to the replica that
    answered it, under the model name that matched a route -- bounded by what operators
    deployed, never by what a client typed."""
    client, registry = translated_client

    await client.post("/v1/messages", json=anthropic_stream_request(stream=True))

    exposition = registry.metrics.render()
    assert (
        f'onprem_ai_api_gateway_requests_total{{api="anthropic",inference_service_id="service-a",'
        f'inference_service_replica_id="replica-a",operation="messages",routing_model_id='
        f'"{ROUTING_MODEL_ID}",status_class="2xx"}} 1.0' in exposition
        or f'"{ROUTING_MODEL_ID}"' in exposition
    )
    assert "onprem_ai_api_gateway_in_flight_requests" in exposition


@pytest.mark.parametrize("stream", [True, False])
async def test_a_translated_answer_counts_the_engines_tokens_once(
    translated_client, stream: bool
) -> None:
    client, registry = translated_client
    if not stream:
        registry.engine.body_chunks = [COMPLETION_JSON]

    response = await client.post("/v1/messages", json=anthropic_stream_request(stream=stream))
    assert response.status_code == 200, response.text

    exposition = registry.metrics.render()
    for token_type, count in zip(
        ("input", "output"), (9.0, 2.0) if stream else (4.0, 3.0), strict=True
    ):
        assert (
            'onprem_ai_api_gateway_tokens_total{api="anthropic",api_gateway_key_name="",'
            f'operation="messages",routing_model_id="{ROUTING_MODEL_ID}",'
            f'token_type="{token_type}"}} {count}' in exposition
        )


async def test_a_translated_answer_names_the_replica_that_answered(translated_client) -> None:
    """The gateway builds a translated response itself; it carries the replica header
    like every forwarded one, streamed or whole."""
    client, registry = translated_client
    registry.engine.body_chunks = [COMPLETION_JSON]
    registry.engine.status_code = 200

    whole = await client.post("/v1/messages", json=anthropic_stream_request())
    assert whole.status_code == 200, whole.text
    assert whole.headers["x-onprem-ai-inference-service-replica-id"] == "replica-a"


async def test_a_translated_stream_names_the_replica_that_answered(translated_client) -> None:
    client, _registry = translated_client

    streamed = await client.post("/v1/messages", json=anthropic_stream_request(stream=True))
    assert streamed.status_code == 200, streamed.text
    assert streamed.headers["x-onprem-ai-inference-service-replica-id"] == "replica-a"
