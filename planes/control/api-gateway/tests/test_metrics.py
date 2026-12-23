"""The gateway's own metrics: what it counts, what it refuses to count, and how it leaves.

The cardinality tests are the important ones. A metric label is a promise to the metrics
backend about how many time series will exist, and both the model name and the request path
arrive from clients. Without the rules asserted here, a single client posting a thousand
invented model names would create a thousand series and take down the thing an operator
looks at to find out why the gateway is unhealthy.
"""

import gzip
import json
import time
from collections.abc import AsyncIterator
from typing import Any

import httpx
import pytest
from prometheus_client import CollectorRegistry
from registry_support import selected

from api_gateway import main
from api_gateway.gateway_metrics import (
    GatewayMetrics,
    RejectionReason,
    ReplicaSelectionMethod,
    RequestAccounting,
    VictoriaMetricsPusher,
    operation_label,
    routed_model_label,
    validate_import_url,
)
from api_gateway.tunnel import GatewayRoute, InferenceTunnelRegistry, TunnelHttpResponseHead
from api_gateway.usage_scan import JsonBufferingUsageScan

REPLICA_JSON = b'{"choices": []}'


class _StubRegistry:
    def __init__(self, *, routable: tuple[str, ...] = ()) -> None:
        self.routable = routable
        self.advertised = routable
        #: Deployed names no replica serves at the moment.
        self.deployed: tuple[str, ...] = ()

    def is_known_model_name(self, routing_model_id: str) -> bool:
        return routing_model_id in self.routable or routing_model_id in self.deployed

    def model_unknown_reason(self, routing_model_id: str) -> str | None:
        # The metrics tests count the 503 of a deployed model with no ready replica; every
        # name they send is deployed.
        return None

    async def request_for_routing_model_id(
        self, **kwargs: Any
    ) -> tuple[GatewayRoute, TunnelHttpResponseHead, AsyncIterator[bytes]]:
        requested = kwargs["routing_model_id"]
        if requested not in self.routable:
            raise LookupError(f"No routable inference service replica serves model {requested!r}.")

        async def body() -> AsyncIterator[bytes]:
            # One JSON document, as a real engine sends: with usage when asked for it.
            if getattr(self, "with_usage", False):
                yield b'{"choices": [], "usage": {"prompt_tokens": 21, "completion_tokens": 12}}'
            else:
                yield REPLICA_JSON

        return (
            selected(GatewayRoute(
                inference_node_id="node-a",
                inference_gateway_session_id="session-a",
                inference_service_id="service-a",
                inference_service_replica_id="replica-a",
                routing_model_id=requested,
            )),
            TunnelHttpResponseHead(status_code=200, headers=(("content-type", b"application/json"),)),
            body(),
        )

    def advertised_routing_model_ids(self) -> tuple[str, ...]:
        return self.advertised

    def apply_metrics_snapshot(self) -> None:
        return None


@pytest.fixture
async def client(request: pytest.FixtureRequest, monkeypatch: pytest.MonkeyPatch):
    metrics = GatewayMetrics(registry=CollectorRegistry())
    routable = getattr(request, "param", ("llama-3.1-8b",))
    monkeypatch.setattr(main, "registry", _StubRegistry(routable=routable))
    monkeypatch.setattr(main, "gateway_metrics", metrics)
    transport = httpx.ASGITransport(app=main.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://gateway") as http_client:
        yield http_client, metrics


async def test_a_routed_request_is_attributed_to_the_replica_that_answered(client) -> None:
    """A count with no identity behind it cannot answer 'which service is failing?'."""
    http_client, metrics = client

    response = await http_client.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})

    assert response.status_code == 200
    exposition = metrics.render()
    assert (
        'onprem_ai_api_gateway_requests_total{api="openai",api_gateway_key_name="",'
        'inference_service_id="service-a"' in exposition
    )
    assert 'inference_service_replica_id="replica-a"' in exposition
    assert 'operation="chat_completions"' in exposition
    assert 'routing_model_id="llama-3.1-8b"' in exposition
    # The gateway runs with authentication off in these tests, so the key label is the
    # empty string -- present, empty, exactly what an unauthenticated request is.
    assert 'api_gateway_key_name=""' in exposition
    assert 'outcome="served"' in exposition
    assert 'status_class="2xx"} 1.0' in exposition
    assert "onprem_ai_api_gateway_time_to_first_token_seconds" in exposition


async def test_the_in_flight_gauge_is_left_balanced_after_a_stream(client) -> None:
    http_client, metrics = client

    await http_client.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})

    assert 'onprem_ai_api_gateway_in_flight_requests{operation="chat_completions"} 0.0' in metrics.render()


@pytest.mark.parametrize(
    ("client",),
    [pytest.param(("served",), id="one-routable-name")],
    indirect=True,
)
async def test_a_name_that_matched_nothing_never_becomes_a_label(client) -> None:
    """Client input may be logged, but it must not be turned into a time series.

    One hundred and fifty invented names is the attack and the accident alike: a typo loop in
    a client library produces the same shape. Every refusal still names the model in its body
    and in the log; only the label set stays bounded.
    """
    http_client, metrics = client
    invented = [f"invented-model-{index}" for index in range(150)]

    for name in invented:
        response = await http_client.post("/v1/chat/completions", json={"model": name})
        assert response.status_code == 503

    exposition = metrics.render()
    for name in invented:
        assert name not in exposition
    # One series carried all 150 refusals, and the unbounded label was never created at
    # all. The one empty-model series that does exist is the unattributed request-bytes
    # bucket -- a single bounded value meaning "no route ever matched", not a per-name
    # series. The rejection series is the same story: no route matched, so the model
    # label is the empty "never attributed" value, once, not 150 times.
    assert (
        'onprem_ai_api_gateway_rejections_total{api_gateway_key_name="",'
        'operation="chat_completions",reason="model_not_available",'
        'routing_model_id=""} 150.0' in exposition
    )
    # One sample line (plus prometheus_client's automatic _created twin) -- a single
    # unattributed bucket, and no per-request series at all: nothing was served.
    assert (
        exposition.count(
            'onprem_ai_api_gateway_request_bytes_total{api_gateway_key_name="",'
            'operation="chat_completions",routing_model_id=""}'
        )
        == 1
    )
    assert "onprem_ai_api_gateway_requests_total{" not in exposition


@pytest.mark.parametrize("path", ["/v1/nonsense", "/v1/a/b/c", "/v1/chat/completionszzz"])
async def test_paths_the_gateway_does_not_know_share_one_operation_label(client, path: str) -> None:
    http_client, _metrics = client

    await http_client.post(path, json={"model": "nothing-routable"})

    assert operation_label(path) == "other"


def test_the_routed_model_label_is_only_ever_an_advertised_name() -> None:
    assert routed_model_label("llama-3.1-8b", matched_a_route=True) == "llama-3.1-8b"
    assert routed_model_label("whatever-the-client-sent", matched_a_route=False) == ""
    assert routed_model_label(None, matched_a_route=True) == ""


def test_every_rejection_reason_carries_a_client_code_and_a_distinct_metric_label() -> None:
    """The pairing that the old gateway got wrong: a code shipped to clients and the label
    an operator queries must not be spellable differently, and one reason must not quietly
    share another's series."""
    reasons = list(RejectionReason)

    assert len({reason.metrics_label for reason in reasons}) == len(reasons)
    for reason in reasons:
        assert reason.error_type and reason.error_code and reason.metrics_label
        assert reason.anthropic_error_type


async def test_a_refusal_increments_its_own_reason_series(client) -> None:
    http_client, metrics = client

    await http_client.post("/v1/chat/completions", json={"no_model_field": True})

    assert (
        'onprem_ai_api_gateway_rejections_total{api_gateway_key_name="",'
        'operation="chat_completions",reason="invalid_request",'
        'routing_model_id=""} 1.0' in metrics.render()
    )


async def test_a_refusal_after_a_route_matched_is_attributed_to_it(client) -> None:
    """The attribution a refusal can honestly carry: the key it authenticated with, and
    the model a route already matched.

    The refusal this test drives is the translated-Messages first-token deadline: the
    route has matched and ``record_replica`` has run by the time the stream misses its
    deadline, so the rejection says which model failed to start answering -- the one
    question an operator asks of a deadline rejection. Refusals before any route matched
    keep the empty labels, which the invented-names test above pins.
    """
    metrics = GatewayMetrics(registry=CollectorRegistry())
    accounting = RequestAccounting(
        metrics=metrics,
        operation="messages",
        api="anthropic",
        request_bytes=10,
        started_at=time.perf_counter(),
        api_gateway_key_name="operator-key",
    )
    accounting.record_replica(
        inference_service_id="service-a",
        inference_service_replica_id="replica-a",
        routing_model_id="llama-3.1-8b",
        replica_selection=ReplicaSelectionMethod.LLM_D_ROUTER,
    )

    accounting.rejected(RejectionReason.TTFT_DEADLINE)

    assert (
        'onprem_ai_api_gateway_rejections_total{api_gateway_key_name="operator-key",'
        'operation="messages",reason="ttft_deadline",'
        'routing_model_id="llama-3.1-8b"} 1.0' in metrics.render()
    )


async def test_a_deployed_model_without_a_replica_is_named_on_its_refusals(client) -> None:
    """No replica ever took the request, but the name is a deployed model's: the refusal
    counts against it, or an operator could not see which model clients ask for in vain."""
    http_client, metrics = client
    main.registry.deployed = ("qwen3.8-27b",)

    response = await http_client.post("/v1/chat/completions", json={"model": "qwen3.8-27b"})

    assert response.status_code == 503
    assert (
        'onprem_ai_api_gateway_rejections_total{api_gateway_key_name="",'
        'operation="chat_completions",reason="model_not_available",'
        'routing_model_id="qwen3.8-27b"} 1.0' in metrics.render()
    )


def test_a_name_is_known_only_when_it_is_certainly_a_deployed_models() -> None:
    """While the gateway cannot tell which models are deployed, a requested name is client
    input: it is routed and refused as before, but never becomes a label."""
    registry = InferenceTunnelRegistry()
    assert registry.model_unknown_reason("qwen3.8-27b") is None
    assert registry.is_known_model_name("qwen3.8-27b") is False

    registry.know_deployed_models_by(lambda: frozenset({"qwen3.8-27b"}))
    assert registry.is_known_model_name("qwen3.8-27b") is True
    assert registry.is_known_model_name("invented-model") is False


async def test_the_push_sends_gzipped_exposition_text() -> None:
    sent: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        sent.append(request)
        return httpx.Response(204)

    metrics = GatewayMetrics(registry=CollectorRegistry())
    metrics.rejection(reason=RejectionReason.CONCURRENCY_BUDGET, operation="chat_completions")
    pusher = VictoriaMetricsPusher(
        metrics=metrics,
        import_url="http://vm:8428/api/v1/import/prometheus",
        client=httpx.AsyncClient(transport=httpx.MockTransport(handler)),
    )

    assert await pusher.push_once() is True

    (request,) = sent
    assert str(request.url) == "http://vm:8428/api/v1/import/prometheus"
    assert request.headers["content-encoding"] == "gzip"
    body = gzip.decompress(request.content).decode("utf-8")
    assert (
        'onprem_ai_api_gateway_rejections_total{api_gateway_key_name="",'
        'operation="chat_completions",reason="concurrency_budget",'
        'routing_model_id=""} 1.0' in body
    )
    await pusher.aclose()


async def test_a_failed_push_is_counted_and_says_what_was_lost(
    caplog: pytest.LogCaptureFixture,
) -> None:
    def handler(_request: httpx.Request) -> httpx.Response:
        return httpx.Response(503, text="vm: no space left on device")

    metrics = GatewayMetrics(registry=CollectorRegistry())
    pusher = VictoriaMetricsPusher(
        metrics=metrics,
        import_url="http://vm:8428/api/v1/import/prometheus",
        client=httpx.AsyncClient(transport=httpx.MockTransport(handler)),
    )

    assert await pusher.push_once() is False

    assert "onprem_ai_api_gateway_metrics_push_failures_total 1.0" in metrics.render()
    assert "HTTP 503" in caplog.text
    assert "no space left" in caplog.text
    await pusher.aclose()


async def test_a_refused_connection_is_reported_with_its_own_reason(
    caplog: pytest.LogCaptureFixture,
) -> None:
    class _Boom(httpx.AsyncBaseTransport):
        async def handle_async_request(self, _request: httpx.Request) -> httpx.Response:
            raise httpx.ConnectError("connection refused by 10.0.0.8:8428")

    metrics = GatewayMetrics(registry=CollectorRegistry())
    pusher = VictoriaMetricsPusher(
        metrics=metrics,
        import_url="http://vm:8428/api/v1/import/prometheus",
        client=httpx.AsyncClient(transport=_Boom()),
    )

    assert await pusher.push_once() is False

    assert "connection refused by 10.0.0.8:8428" in caplog.text
    await pusher.aclose()


@pytest.mark.parametrize(
    ("url", "expected_reason"),
    [
        ("metrics://vm:8428", "http:// or https://"),
        ("http://user:secretpassword@vm:8428/api/v1/import/prometheus", "user information"),
        ("not a url", "must be an http:// or https:// URL"),
        ("https://", "host"),
    ],
)
def test_a_metrics_endpoint_this_process_cannot_use_fails_at_startup(
    url: str, expected_reason: str
) -> None:
    """A bad URL is worth one loud failure, not one silent interval forever."""
    with pytest.raises(ValueError) as captured:
        validate_import_url(url)

    assert expected_reason in str(captured.value)


def test_the_gateway_still_offers_no_metrics_endpoint_of_its_own() -> None:
    """The invariant, pinned: metrics leave this process, they are never read out of it.

    The inference nodes follow the same rule -- their metrics endpoint is loopback-only and
    scraped by a local vmagent, not by a stranger. A gateway that grew a public /metrics
    while holding API gateway keys would be advertising a new way in.
    """
    paths = {str(getattr(route, "path_format", route.path)) for route in main.app.routes}

    assert not any(path.startswith("/metrics") for path in paths)


async def test_abandoned_accounting_closes_its_books_once() -> None:
    """A client that hangs up mid-generation must not leave the gauge raised forever."""
    metrics = GatewayMetrics(registry=CollectorRegistry())
    accounting = RequestAccounting(
        metrics=metrics,
        operation="chat_completions",
        api="openai",
        request_bytes=10,
        started_at=time.perf_counter(),
    )

    async def half_a_stream() -> AsyncIterator[bytes]:
        yield b"first"
        raise ConnectionResetError("client stopped reading")

    drained = accounting.wrapped(half_a_stream(), 200)
    assert await drained.__anext__() == b"first"
    with pytest.raises(ConnectionResetError):
        await drained.__anext__()

    exposition = metrics.render()
    assert 'onprem_ai_api_gateway_in_flight_requests{operation="chat_completions"} 0.0' in exposition
    # The request was still counted even though the client never saw a complete answer: it
    # got bytes, and the replica did the work -- and the outcome label says the upstream
    # failed, not that the request was served.
    assert 'onprem_ai_api_gateway_requests_total{api="openai"' in exposition
    assert 'outcome="failed"' in exposition
    assert (
        'onprem_ai_api_gateway_response_bytes_total{api_gateway_key_name="",operation='
        '"chat_completions",routing_model_id=""} 5.0' in exposition
    )

    # Closing a second time (the handler finishing after the generator already did) must not
    # take the gauge below zero.
    accounting.rejected(RejectionReason.UPSTREAM_FAILURE)
    assert 'onprem_ai_api_gateway_in_flight_requests{operation="chat_completions"} 0.0' in metrics.render()


async def test_the_engines_reported_tokens_are_counted_on_the_passthrough_path(client) -> None:
    """The engine's own numbers, read out of the response this gateway forwards anyway:
    prompt and completion counted separately, labelled with the model and the key."""
    http_client, metrics = client
    main.registry.with_usage = True  # type: ignore[attr-defined]

    await http_client.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})

    exposition = metrics.render()
    assert (
        'onprem_ai_api_gateway_tokens_total{api="openai",api_gateway_key_name="",operation='
        '"chat_completions",routing_model_id="llama-3.1-8b",token_type="input"} 21.0'
        in exposition
    )
    assert (
        'onprem_ai_api_gateway_tokens_total{api="openai",api_gateway_key_name="",operation='
        '"chat_completions",routing_model_id="llama-3.1-8b",token_type="output"} 12.0'
        in exposition
    )


def _accounting(metrics: GatewayMetrics) -> RequestAccounting:
    return RequestAccounting(
        metrics=metrics,
        operation="chat_completions",
        api="openai",
        request_bytes=10,
        started_at=time.perf_counter(),
    )


async def _serve(metrics: GatewayMetrics, body: bytes) -> None:
    async def answer() -> AsyncIterator[bytes]:
        yield body

    async for _chunk in _accounting(metrics).wrapped(answer(), 200, JsonBufferingUsageScan()):
        pass


async def test_the_cache_hit_rate_counts_only_responses_that_state_their_cached_tokens() -> None:
    """An engine that states no cached count is unknown: it adds to the tokens, and to
    neither side of the hit rate, or it would read as a cache that never answers."""
    metrics = GatewayMetrics(registry=CollectorRegistry())
    labels = 'api="openai",api_gateway_key_name="",operation="chat_completions",routing_model_id=""'

    await _serve(metrics, b'{"usage":{"prompt_tokens":1000,"completion_tokens":1}}')
    exposition = metrics.render()
    assert f"onprem_ai_api_gateway_cached_input_tokens_total{{{labels}}}" not in exposition
    assert f"onprem_ai_api_gateway_cache_reported_input_tokens_total{{{labels}}}" not in exposition

    await _serve(
        metrics,
        b'{"usage":{"prompt_tokens":100,"completion_tokens":1,'
        b'"prompt_tokens_details":{"cached_tokens":0}}}',
    )
    await _serve(
        metrics,
        b'{"usage":{"prompt_tokens":100,"completion_tokens":1,'
        b'"prompt_tokens_details":{"cached_tokens":96}}}',
    )
    exposition = metrics.render()
    assert f"onprem_ai_api_gateway_cached_input_tokens_total{{{labels}}} 96.0" in exposition
    assert (
        f"onprem_ai_api_gateway_cache_reported_input_tokens_total{{{labels}}} 200.0" in exposition
    )
    assert f'onprem_ai_api_gateway_tokens_total{{{labels},token_type="input"}} 1200.0' in exposition


async def test_a_streaming_request_is_forwarded_with_usage_asked_for(client) -> None:
    """Every streaming request on the /v1 paths asks the engine to report usage, so the
    counts come from the engine and not from an estimate. The client's other stream
    options survive."""
    http_client, _metrics = client
    sent: dict[str, Any] = {}

    original = main.registry.request_for_routing_model_id

    async def spy(**kwargs: Any) -> Any:
        sent.update(kwargs)
        return await original(**kwargs)

    main.registry.request_for_routing_model_id = spy  # type: ignore[method-assign]
    try:
        response = await http_client.post(
            "/v1/chat/completions",
            json={
                "model": "llama-3.1-8b",
                "stream": True,
                "stream_options": {"include_usage": False},
            },
        )
    finally:
        main.registry.request_for_routing_model_id = original  # type: ignore[method-assign]

    assert response.status_code == 200
    forwarded = json.loads(sent["body"])
    assert forwarded["stream_options"]["include_usage"] is True


async def test_a_client_that_never_reads_the_whole_stream_is_counted_as_aborted(
    client,
) -> None:
    """The outcome label distinguishes a request the client abandoned from one that was
    served: same bytes counted, different story told."""
    http_client, metrics = client
    await http_client.post("/v1/chat/completions", json={"model": "llama-3.1-8b"})

    accounting_books = RequestAccounting(
        metrics=metrics,
        operation="chat_completions",
        api="openai",
        request_bytes=5,
        started_at=time.perf_counter(),
    )

    async def half_read() -> AsyncIterator[bytes]:
        yield b"first"
        yield b"second"

    stream = accounting_books.wrapped(half_read(), 200)
    assert await stream.__anext__() == b"first"
    await stream.aclose()

    exposition = metrics.render()
    assert 'outcome="aborted"' in exposition
    assert (
        'onprem_ai_api_gateway_in_flight_requests{operation="chat_completions"} 0.0' in exposition
    )


def _waited(metrics: GatewayMetrics, seconds: float, reason: RejectionReason) -> None:
    accounting = RequestAccounting(
        metrics=metrics,
        operation="chat_completions",
        api="openai",
        request_bytes=10,
        started_at=time.perf_counter() - seconds,
        api_gateway_key_name="operator-key",
    )
    accounting.record_routing_model("model-a")
    accounting.rejected(reason)


def test_how_long_a_client_waited_before_it_left_is_recorded() -> None:
    """Many clients that leave after the same time are a client timeout: 300 seconds
    falls into a bucket of its own, apart from a minute and from ten."""
    metrics = GatewayMetrics()
    _waited(metrics, 300.5, RejectionReason.CLIENT_DISCONNECTED)

    labels = {
        "operation": "chat_completions",
        "routing_model_id": "model-a",
        "api_gateway_key_name": "operator-key",
        "outcome": "client_disconnected",
    }
    registry = metrics._registry
    bucket = "onprem_ai_api_gateway_request_duration_seconds_bucket"
    assert registry.get_sample_value(bucket, {**labels, "le": "300.0"}) == 0
    assert registry.get_sample_value(bucket, {**labels, "le": "330.0"}) == 1
    # Still one refusal and no handled request: it must not be counted twice.
    assert "onprem_ai_api_gateway_requests_total{" not in metrics.render()


def test_a_request_the_gateway_refused_records_no_duration() -> None:
    metrics = GatewayMetrics()
    _waited(metrics, 1, RejectionReason.CONCURRENCY_BUDGET)
    assert "request_duration_seconds_bucket{" not in metrics.render()
