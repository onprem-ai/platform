"""Model-name routing: the request body's `model` value picks the replica.

The gateway-level contract these tests hold: only `model` is read out of a body, the bytes
forwarded are the client's own, and every refusal arrives in the shape the client on that
path parses with the reason the registry actually gave.
"""

import json
from collections.abc import AsyncIterator
from typing import Any

import httpx
import pytest
from registry_support import FakeSelection

from api_gateway import main
from api_gateway.api_translation import buffered
from api_gateway.gateway_metrics import GatewayMetrics
from api_gateway.token_experience import GenerationBatch, GenerationRecorder
from api_gateway.tunnel import GatewayRoute, GatewayUpstream, TunnelHttpResponseHead

REPLICA_JSON = b'{"choices": [{"text": "hi"}]}'
OPENAI_UPSTREAM = GatewayUpstream(container="engine", port=8080)
#: A second port, so a test can tell which one a request went to.
ANTHROPIC_UPSTREAM = GatewayUpstream(container="engine", port=8081)


class _FakeRegistry(FakeSelection):
    """Stands in for the route table: which names are routable, and what forwarding does."""

    def __init__(self, *, routable_models: tuple[str, ...]) -> None:
        self.routable_models = routable_models
        self.forwarded: list[dict[str, Any]] = []
        self.failure: Exception | None = None
        self.metrics = GatewayMetrics()
        self.reply = REPLICA_JSON
        self.content_type = b"application/json"
        self.status = 200

    def advertised_routing_model_ids(self) -> tuple[str, ...]:
        return tuple(sorted(self.routable_models))

    def _route_for(self, routing_model_id: str) -> GatewayRoute:
        if routing_model_id not in self.routable_models:
            # Short on purpose: this test asserts the HTTP layer preserves whatever reason
            # the registry gives, and the registry's own tests assert its full wording.
            raise LookupError(f"no routable replica serves {routing_model_id!r}")
        # Advertised with a port that speaks the Messages API, so the auto translation
        # decision passes these routes through: this file pins the passthrough contract,
        # and the translation behaviours are pinned in test_translation_streaming.py
        # against routes that advertise OpenAI only.
        return GatewayRoute(
            inference_node_id="node-a",
            inference_gateway_session_id="session-a",
            inference_service_id="service-for-" + routing_model_id,
            inference_service_replica_id="replica-for-" + routing_model_id,
            routing_model_id=routing_model_id,
            protocols=("API_PROTOCOL_ANTHROPIC", "API_PROTOCOL_OPENAI"),
            api_family_upstreams=(
                ("API_PROTOCOL_OPENAI", OPENAI_UPSTREAM),
                ("API_PROTOCOL_ANTHROPIC", ANTHROPIC_UPSTREAM),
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
    ) -> tuple[TunnelHttpResponseHead, AsyncIterator[bytes]]:
        self.forwarded.append(
            {
                "routing_model_id": route.routing_model_id,
                "method": method,
                "path": path,
                "headers": headers,
                "body": body,
            }
        )
        if self.failure is not None:
            raise self.failure

        async def replica_body() -> AsyncIterator[bytes]:
            yield self.reply[:9]
            yield self.reply[9:]

        return (
            TunnelHttpResponseHead(
                status_code=self.status,
                headers=(("content-type", self.content_type), ("x-replica", b"ready")),
            ),
            replica_body(),
        )



@pytest.fixture
async def client(request: pytest.FixtureRequest, monkeypatch: pytest.MonkeyPatch):
    registry = _FakeRegistry(routable_models=getattr(request, "param", ("llama-3.1-8b",)))
    monkeypatch.setattr(main, "registry", registry)
    # A metrics object with its own CollectorRegistry: each test observes only its own
    # counters, which is what the registry argument exists for. Reaching into private
    # state to clear a shared registry would make the tests depend on prometheus_client
    # internals they do not own.
    monkeypatch.setattr(main, "gateway_metrics", registry.metrics)
    transport = httpx.ASGITransport(app=main.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://gateway") as http_client:
        yield http_client, registry


async def test_the_body_model_name_selects_the_replica(client) -> None:
    http_client, registry = client
    # Sent as bytes the gateway could not have produced itself, so the assertion below can
    # only pass if the body was forwarded rather than parsed and re-serialized.
    sent = b'{"model":"llama-3.1-8b",  "messages":[{"role":"user","content":"hi"}]}'

    response = await http_client.post(
        "/v1/chat/completions", content=sent, headers={"content-type": "application/json"}
    )

    assert response.status_code == 200
    assert response.content == REPLICA_JSON
    assert response.headers["x-replica"] == "ready"
    (forwarded,) = registry.forwarded
    assert forwarded["routing_model_id"] == "llama-3.1-8b"
    # The engine sees the name the client sent, so it agrees with the gateway about which
    # model is answering. Re-serializing here would also drop fields the gateway does not know.
    assert forwarded["body"] == sent
    assert forwarded["path"] == "/v1/chat/completions"
    assert forwarded["method"] == "POST"


async def test_a_query_string_reaches_the_replica(client) -> None:
    http_client, registry = client

    response = await http_client.post("/v1/completions?stream=true", json={"model": "llama-3.1-8b"})

    assert response.status_code == 200
    assert registry.forwarded[0]["path"] == "/v1/completions?stream=true"


async def test_an_anthropic_request_is_routed_by_its_model_name(client) -> None:
    http_client, registry = client

    response = await http_client.post(
        "/v1/messages", json={"model": "llama-3.1-8b", "max_tokens": 32, "messages": []}
    )

    assert response.status_code == 200
    assert registry.forwarded[0]["routing_model_id"] == "llama-3.1-8b"
    assert registry.forwarded[0]["path"] == "/v1/messages"


async def test_each_api_family_is_forwarded_to_the_port_that_answers_it(client) -> None:
    """The route names a port per API family: a Chat Completions request goes to the
    OpenAI port, a Messages request to the Anthropic port."""
    http_client, registry = client

    chat = await http_client.post(
        "/v1/chat/completions", json={"model": "llama-3.1-8b", "messages": []}
    )
    messages = await http_client.post(
        "/v1/messages", json={"model": "llama-3.1-8b", "max_tokens": 32, "messages": []}
    )

    assert chat.status_code == 200
    assert messages.status_code == 200
    assert [entry["path"] for entry in registry.forwarded] == ["/v1/chat/completions", "/v1/messages"]
    assert registry.upstreams == [OPENAI_UPSTREAM, ANTHROPIC_UPSTREAM]


async def test_every_response_names_the_replica_that_answered(client) -> None:
    http_client, _registry = client

    response = await http_client.post(
        "/v1/chat/completions", json={"model": "llama-3.1-8b", "messages": []}
    )

    assert response.status_code == 200
    assert response.headers[main.REPLICA_ID_RESPONSE_HEADER] == "replica-for-llama-3.1-8b"


@pytest.mark.parametrize(
    ("body", "expected_reason"),
    [
        (b"", "carries no request body"),
        (b"not json", "must carry a JSON request body"),
        (b"[" * 100_000, "nested too deeply"),
        (b"[1,2]", "must be a JSON object"),
        (b'{"messages": []}', "has no `model` field"),
        (b'{"model": 7}', "must be a string"),
        (b'{"model": "   "}', "`model` is empty"),
    ],
)
async def test_a_request_that_does_not_name_a_model_is_refused_with_its_reason(
    client, body: bytes, expected_reason: str
) -> None:
    http_client, registry = client

    response = await http_client.post(
        "/v1/chat/completions", content=body, headers={"content-type": "application/json"}
    )

    assert response.status_code == 400
    assert expected_reason in response.json()["error"]["message"]
    assert registry.forwarded == []


async def test_an_unroutable_model_name_keeps_the_refusal_reason(client) -> None:
    """A deployed model with no replica ready right now: 503, the registry's reason."""
    http_client, registry = client
    registry.deployed_but_down = ("qwen-72b",)

    response = await http_client.post("/v1/chat/completions", json={"model": "qwen-72b"})

    assert response.status_code == 503
    error = response.json()["error"]
    assert error["type"] == "model_not_available"
    # Nothing was swallowed at the HTTP boundary: the client sees the registry's own reason.
    assert "no routable replica serves 'qwen-72b'" in error["message"]
    # A back-off hint, so clients that retry at once do not turn the moment into a
    # retry storm.
    assert response.headers["retry-after"] == "5"


async def test_a_replica_failure_is_forwarded_whole_with_its_error_report(client) -> None:
    http_client, registry = client
    registry.failure = RuntimeError(
        "Inference service replica replica-a belongs to an inference API tunnel session "
        "that is no longer connected"
    )

    response = await http_client.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})

    assert response.status_code == 502
    error = response.json()["error"]
    assert error["type"] == "api_error"
    # Nothing was swallowed: the client sees the reason whole, and, unexpected, the id
    # the operator hands to support.
    assert "RuntimeError" in error["message"]
    assert "session that is no longer connected" in error["message"]
    assert error["error_report_id"] in error["message"]
    assert "a retry may succeed" in error["message"]


async def test_a_replica_failure_report_names_the_replica_it_was_sent_to(
    client, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The report of a request that failed on a replica names the inference node, the
    inference service and the replica, and the route set revision the replica was
    routable in: the investigation starts from the replica, not from a loopback port."""
    http_client, registry = client
    route = registry._route_for("llama-3.1-8b")
    registry.failure = main.ReplicaRequestFailed(
        "Inference node node-a rejected request r-1 (inference-service-request-failed): "
        'Post "http://127.0.0.1:32779/v1/chat/completions": write: broken pipe',
        route=route,
        route_set_revision=41,
    )
    reports: list[dict] = []

    def capture(**report) -> str:
        reports.append(report)
        return "01a1c063-9293-716f-b343-f837173a20a9"

    monkeypatch.setattr(main, "report_failure", capture)

    response = await http_client.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})

    assert response.status_code == 502
    (report,) = reports
    assert report["involved_object_ids"] == {
        "inference_node_id": "node-a",
        "inference_service_id": "service-for-llama-3.1-8b",
        "inference_service_replica_id": "replica-for-llama-3.1-8b",
        "routing_model_id": "llama-3.1-8b",
    }
    assert report["context"] == {
        "route_set_revision": "41",
        "inference_gateway_session_id": "session-a",
    }
    assert "replica replica-for-llama-3.1-8b" in report["message"]
    assert "on inference node node-a" in report["message"]
    # The node's own words are kept whole.
    assert "broken pipe" in report["message"]
    assert "replica replica-for-llama-3.1-8b" in response.json()["error"]["message"]


async def test_a_failure_before_a_replica_was_chosen_names_what_was_asked_for(
    client, monkeypatch: pytest.MonkeyPatch
) -> None:
    http_client, registry = client
    registry.failure = RuntimeError("the route table is broken")
    reports: list[dict] = []

    def capture(**report) -> str:
        reports.append(report)
        return "01a1c063-9293-716f-b343-f837173a20a9"

    monkeypatch.setattr(main, "report_failure", capture)

    await http_client.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})

    (report,) = reports
    assert report["involved_object_ids"] == {"subject": "model 'llama-3.1-8b'"}


async def test_the_messages_api_reports_refusals_in_its_own_shape(client) -> None:
    """An SDK that cannot parse an error body reports a transport failure, not the reason.

    Anthropic has no word for "nothing here serves that model"; its set is invalid_request,
    request_too_large, rate_limit_error, api_error, overloaded_error. The honest translation
    is an overload, because the client's correct action is identical: back off and retry.
    """
    http_client, registry = client
    registry.deployed_but_down = ("qwen-72b",)

    response = await http_client.post("/v1/messages", json={"model": "qwen-72b", "max_tokens": 1})

    assert response.status_code == 503
    assert response.json()["type"] == "error"
    assert response.json()["error"]["type"] == "overloaded_error"
    assert response.json()["error"]["code"] == "model_not_available"
    assert "qwen-72b" in response.json()["error"]["message"]
    assert response.headers["retry-after"] == "5"


async def test_both_refusal_shapes_carry_the_reason_code(client) -> None:
    """``code`` is the gateway's mechanism, not the HTTP status repeated back.

    Anthropic's ``overloaded_error`` also covers the first-token deadline, so the Anthropic
    body carries the same ``code`` the OpenAI body does, and a client can tell the two apart.
    """
    http_client, registry = client
    registry.deployed_but_down = ("qwen-72b",)

    openai_shaped = await http_client.post("/v1/chat/completions", json={"model": "qwen-72b"})
    anthropic_shaped = await http_client.post(
        "/v1/messages", json={"model": "qwen-72b", "max_tokens": 1}
    )

    assert openai_shaped.status_code == 503
    assert openai_shaped.json()["error"] == {
        "message": openai_shaped.json()["error"]["message"],
        "type": "model_not_available",
        "code": "model_not_available",
    }
    assert anthropic_shaped.status_code == 503
    assert anthropic_shaped.json() == {
        "type": "error",
        "error": {
            "type": "overloaded_error",
            "message": anthropic_shaped.json()["error"]["message"],
            "code": "model_not_available",
        },
    }


@pytest.mark.parametrize("client", [("served-a", "served-b")], indirect=True)
async def test_the_model_list_reports_only_the_names_this_gateway_can_route(client) -> None:
    http_client, _registry = client

    response = await http_client.get("/v1/models")

    assert response.status_code == 200
    assert response.json() == {
        "object": "list",
        "data": [
            {"id": "served-a", "object": "model", "owned_by": "onprem-ai"},
            {"id": "served-b", "object": "model", "owned_by": "onprem-ai"},
        ],
    }


async def test_a_model_name_nobody_deployed_is_a_404_from_the_gateway(client) -> None:
    """Retrying cannot help: the API gateway has no route for the name. The answer says
    the refusal is the gateway's, in both error shapes, and writes no error report."""
    http_client, registry = client

    openai_shaped = await http_client.post("/v1/chat/completions", json={"model": "nobody"})
    anthropic_shaped = await http_client.post(
        "/v1/messages", json={"model": "nobody", "max_tokens": 1}
    )

    assert openai_shaped.status_code == 404
    error = openai_shaped.json()["error"]
    assert error["code"] == "no_such_route"
    assert "The API gateway has no route for model 'nobody'" in error["message"]
    assert "error_report_id" not in error
    assert anthropic_shaped.status_code == 404
    assert anthropic_shaped.json()["error"]["type"] == "not_found_error"
    assert anthropic_shaped.json()["error"]["code"] == "no_such_route"
    assert registry.forwarded == []


async def test_the_attempts_header_names_every_replica_tried(client) -> None:
    from api_gateway.tunnel import ReplicaAttempt

    http_client, registry = client
    registry.attempts_for_next = (
        ReplicaAttempt(inference_service_replica_id="replica-gone", outcome="inference-service-request-not-delivered"),
    )
    response = await http_client.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})
    assert response.headers[main.ATTEMPTS_RESPONSE_HEADER] == (
        "replica-gone=inference-service-request-not-delivered, replica-for-llama-3.1-8b=answered"
    )


async def test_a_request_answered_at_once_names_one_attempt(client) -> None:
    http_client, _registry = client
    response = await http_client.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})
    assert response.headers[main.ATTEMPTS_RESPONSE_HEADER] == "replica-for-llama-3.1-8b=answered"


def sse(*events):
    return b"".join(
        b"data: " + (json.dumps(event).encode() if isinstance(event, dict) else event) + b"\n\n"
        for event in events
    )


@pytest.fixture
def internal_stream(client, monkeypatch):
    http, registry = client
    monkeypatch.setattr(main.gateway_settings, "stream_from_engine_return_json", True)
    registry.metrics.sparklines.generations = GenerationRecorder()
    registry.content_type = b"text/event-stream; charset=utf-8"
    registry.reply = sse(
        {"id": "a", "created": 1234, "model": "llama-3.1-8b", "object": "chat.completion.chunk",
         "choices": [{"index": 0, "delta": {"role": "assistant", "content": ""}}]},
        {"choices": [{"index": 0, "delta": {"content": "hello "}}]},
        {"choices": [{"index": 0, "delta": {"content": "world"}, "finish_reason": "stop"}]},
        {"choices": [], "usage": {"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5}},
        b"[DONE]",
    )
    return http, registry


@pytest.mark.parametrize("options", [{}, {"stream": False, "stream_options": {"extra": True}}])
async def test_internal_stream_is_measured_but_delivers_one_json_answer(internal_stream, options):
    http, registry = internal_stream
    result = await http.post(
        "/v1/chat/completions", json={"model": "llama-3.1-8b", "messages": [], **options}
    )
    assert result.status_code == 200, result.text
    assert result.headers["content-type"] == "application/json"
    assert result.headers["x-replica"] == "ready"
    assert "answered" in result.headers[main.ATTEMPTS_RESPONSE_HEADER]
    sent, = registry.forwarded
    assert json.loads(sent["body"]) == {
        "model": "llama-3.1-8b", "messages": [], "stream": True,
        "stream_options": {**options.get("stream_options", {}), "include_usage": True},
    }
    assert dict(sent["headers"])["accept-encoding"] == b"identity"
    answer = result.json()
    assert answer["object"] == "chat.completion"
    assert answer["choices"] == [{
        "index": 0, "message": {"role": "assistant", "content": "hello world"},
        "finish_reason": "stop",
    }]
    assert answer["usage"]["completion_tokens"] == 2
    raw = await registry.metrics.sparklines.generations.take()
    assert "hello" not in raw
    row, = GenerationBatch.model_validate_json(raw).requests
    assert row.outcome == "served" and row.first_token_ms is not None
    assert row.output_events == 2 and row.output_tokens == 2
    assert row.inference_service_id == "service-for-llama-3.1-8b"
    assert row.inference_service_replica_id == "replica-for-llama-3.1-8b"


async def test_internal_stream_combines_tool_arguments_and_choices(internal_stream):
    http, registry = internal_stream
    first = {"index": 0, "id": "call", "type": "function",
             "function": {"name": "lookup", "arguments": '{"q":'}}
    last = {"index": 0, "function": {"arguments": '"x"}'}}
    registry.reply = sse(
        {"choices": [{"index": 1, "delta": {"reasoning_content": "why", "content": "A"}},
                     {"index": 0, "delta": {"tool_calls": [first]}}]},
        {"choices": [{"index": 0, "delta": {"tool_calls": [last]}, "finish_reason": "tool_calls"},
                     {"index": 1, "delta": {"content": "B"}, "finish_reason": "stop"}]},
        b"[DONE]",
    )
    result = await http.post("/v1/chat/completions", json={"model": "llama-3.1-8b", "n": 2})
    one, two = result.json()["choices"]
    assert one["message"]["tool_calls"] == [
        {"id": "call", "type": "function", "function": {"name": "lookup", "arguments": '{"q":"x"}'}}
    ]
    assert two["message"]["content"] == "AB" and two["message"]["reasoning_content"] == "why"


async def test_text_completion_and_logprobs(internal_stream):
    http, registry = internal_stream
    registry.reply = sse(
        {"choices": [{"text": "lo", "logprobs": {"tokens": ["lo"]}}]},
        {"choices": [{"text": "ok", "logprobs": {"tokens": ["ok"]}, "finish_reason": "stop"}]},
        b"[DONE]",
    )
    result = await http.post("/v1/completions", json={"model": "llama-3.1-8b"})
    choice, = result.json()["choices"]
    assert choice["text"] == "look" and choice["logprobs"]["tokens"] == ["lo", "ok"]


async def test_native_messages_stream_preserves_tool_input_and_usage(internal_stream):
    http, registry = internal_stream
    registry.reply = sse(
        {"type": "message_start", "message": {"id": "m", "content": [], "usage": {"input_tokens": 3}}},
        {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}},
        {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": "hey"}},
        {"type": "content_block_stop", "index": 0},
        {"type": "content_block_start", "index": 1, "content_block": {"type": "tool_use", "input": {}}},
        {"type": "content_block_delta", "index": 1,
         "delta": {"type": "input_json_delta", "partial_json": '{"a":3}'}},
        {"type": "content_block_stop", "index": 1},
        {"type": "message_delta", "delta": {"stop_reason": "tool_use"}, "usage": {"output_tokens": 7}},
        {"type": "message_stop"},
    )
    result = await http.post("/v1/messages", json={"model": "llama-3.1-8b", "messages": [], "max_tokens": 9})
    assert result.status_code == 200, result.text
    assert result.json()["content"] == [{"type": "text", "text": "hey"}, {"type": "tool_use", "input": {"a": 3}}]
    assert result.json()["usage"] == {"input_tokens": 3, "output_tokens": 7}
    sent = json.loads(registry.forwarded[0]["body"])
    assert sent["stream"] and "stream_options" not in sent


async def test_translated_messages_still_return_a_single_message(internal_stream, monkeypatch):
    http, registry = internal_stream
    monkeypatch.setenv("ANTHROPIC_REQUEST_TRANSLATION", "always")
    result = await http.post("/v1/messages", json={"model": "llama-3.1-8b", "max_tokens": 32, "messages": []})
    assert result.status_code == 200, result.text
    assert registry.forwarded[0]["path"] == "/v1/chat/completions"
    assert json.loads(registry.forwarded[0]["body"])["stream"] is True
    assert result.json()["content"] == [{"type": "text", "text": "hello world"}]
    assert result.json()["usage"]["output_tokens"] == 2


@pytest.mark.parametrize("event", [b"not json", {"error": {"message": "busy"}}, None])
async def test_bad_stream_never_returns_partial_json_or_replays(internal_stream, event):
    http, registry = internal_stream
    registry.reply = sse({"choices": [{"delta": {"content": "partial"}}]})
    if event is not None:
        registry.reply += sse(event, b"[DONE]")
    result = await http.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})
    assert result.status_code == 502 and "error" in result.json()
    assert "partial" not in result.text and len(registry.forwarded) == 1
    row, = GenerationBatch.model_validate_json(await registry.metrics.sparklines.generations.take()).requests
    assert row.outcome == "failed"


async def test_internal_stream_enforces_buffer_limit(internal_stream, monkeypatch):
    http, _registry = internal_stream
    monkeypatch.setattr(buffered, "MAX_TRANSLATED_RESPONSE_BYTES", 10)
    result = await http.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})
    assert result.status_code == 502 and "10-byte" in result.text


async def test_client_stream_and_other_operations_are_unchanged(internal_stream):
    http, registry = internal_stream
    result = await http.post("/v1/chat/completions", json={"model": "llama-3.1-8b", "stream": True})
    assert result.content == registry.reply
    assert result.headers["content-type"].startswith("text/event-stream")
    registry.content_type = b"application/json"
    registry.reply = REPLICA_JSON
    for path in ("/v1/embeddings", "/v1/chat/completions"):
        result = await http.post(path, json={"model": "llama-3.1-8b"})
        assert result.content == REPLICA_JSON
    assert "stream" not in json.loads(registry.forwarded[1]["body"])


async def test_engine_rejection_passes_through_without_replay(internal_stream):
    http, registry = internal_stream
    registry.status = 429
    registry.content_type = b"application/json"
    registry.reply = b'{"error":{"message":"busy"}}'
    result = await http.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})
    assert result.status_code == 429 and result.content == registry.reply
    assert len(registry.forwarded) == 1
