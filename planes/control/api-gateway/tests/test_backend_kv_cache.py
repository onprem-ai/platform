"""The gateway's poll of each engine's KV cache utilization and capacity.

The parser tests pin the engine families and the anchored name match. The collector tests
pin the contract the Usage page and later routing read: a replica that answered carries a
gauge series and a snapshot entry; a replica whose engine states no KV cache family or
whose poll failed carries neither -- absent never means zero -- and a failed poll is
counted with its reason, because an operator who sees a missing replica has to be able to
find out why from the counter and the log. The capacity series follows the same rule on
its own: each gauge carries a replica only for a value its engine actually stated.
"""

from collections.abc import AsyncIterator

import pytest
from prometheus_client import CollectorRegistry
from tunnel_support import TunnelNode, TunnelReply, openai_upstreams

from api_gateway.backend_kv_cache import (
    REQUESTS_WAITING_FAMILIES,
    BackendKvCacheCollector,
    parse_engine_figure,
    parse_kv_cache_capacity_tokens,
    parse_kv_cache_utilization,
)
from api_gateway.gateway_metrics import GatewayMetrics
from api_gateway.tunnel import GatewayRoute, GatewayUpstream, TunnelHttpResponseHead


class _FakeReplica:
    """One routable replica the fake registry serves: a route and an answer shape."""

    def __init__(
        self,
        *,
        routing_model_id: str = "llama-3.1-8b",
        service_id: str = "service-a",
        replica_id: str = "replica-a",
        exposition: str | None = 'vllm:kv_cache_usage_perc{model_name="x"} 0.42\n',
        status_code: int = 200,
        error: Exception | None = None,
        route: GatewayRoute | None = None,
    ) -> None:
        self.route = route or GatewayRoute(
            inference_node_id="node-a",
            inference_gateway_session_id="session-a",
            inference_service_id=service_id,
            inference_service_replica_id=replica_id,
            routing_model_id=routing_model_id,
        )
        self._exposition = exposition
        self._status_code = status_code
        self._error = error
        self.forwarded_paths: list[str] = []
        self.forwarded_upstreams: list[GatewayUpstream | None] = []

    def fail_with(self, error: Exception) -> None:
        """Make every later poll of this replica fail, as an engine that stopped answering."""
        self._error = error

    async def forward(
        self,
        route: GatewayRoute,
        connection: object,
        *,
        method: str,
        path: str,
        upstream: GatewayUpstream | None = None,
        **_: object,
    ) -> tuple[TunnelHttpResponseHead, AsyncIterator[bytes]]:
        assert route is self.route
        self.forwarded_paths.append(path)
        self.forwarded_upstreams.append(upstream)
        if self._error is not None:
            raise self._error

        async def body() -> AsyncIterator[bytes]:
            assert self._exposition is not None
            yield self._exposition.encode("utf-8")

        return (
            TunnelHttpResponseHead(
                status_code=self._status_code, headers=(("content-type", b"text/plain"),)
            ),
            body(),
        )


class _FakeRegistry:
    """The registry surface the collector reads: the routable replica pairs, and the
    forward a poll travels, delegated to the replica the route names."""

    def __init__(self, *replicas: _FakeReplica) -> None:
        self._replicas = replicas

    def set_replicas(self, *replicas: _FakeReplica) -> None:
        """Change the route table, as a node disconnecting or reconnecting does."""
        self._replicas = replicas

    async def routable_replicas(self) -> list[tuple[GatewayRoute, object]]:
        return [(replica.route, object()) for replica in self._replicas]

    async def forward(
        self, route: GatewayRoute, connection: object, **kwargs: object
    ) -> tuple[TunnelHttpResponseHead, AsyncIterator[bytes]]:
        return await self.replica(route.inference_service_replica_id).forward(
            route, connection, **kwargs
        )

    def replica(self, replica_id: str) -> _FakeReplica:
        for replica in self._replicas:
            if replica.route.inference_service_replica_id == replica_id:
                return replica
        raise KeyError(replica_id)


def _collector(registry: _FakeRegistry) -> tuple[BackendKvCacheCollector, GatewayMetrics]:
    metrics = GatewayMetrics(registry=CollectorRegistry())
    return (
        BackendKvCacheCollector(registry=registry, metrics=metrics),  # type: ignore[arg-type]
        metrics,
    )


@pytest.mark.parametrize(
    ("exposition", "expected"),
    [
        ('vllm:kv_cache_usage_perc 0.42\n', 0.42),
        ('vllm:kv_cache_usage_perc{model_name="m"} 0.7\n', 0.7),
        ('# HELP vllm:gpu_cache_usage_perc gauge\nvllm:gpu_cache_usage_perc 0.11\n', 0.11),
        ('sglang:kv_cache_usage_perc 0.9\n', 0.9),
        (
            'vllm:gpu_cache_usage_perc 0.11\nvllm:kv_cache_usage_perc 0.42\n',
            0.42,
        ),
    ],
)
def test_the_first_stated_kv_cache_family_is_read(exposition: str, expected: float) -> None:
    """vLLM's two spellings and sGLang's own, each read where the engine stated it.

    The second case is the fleet's real shape: vLLM states the family with a label block.
    The last pins the try-order: a deployment whose engine states both families reports
    the one the collector's order names, not whichever line happened to come first.
    """
    assert parse_kv_cache_utilization(exposition) == expected


@pytest.mark.parametrize(
    "exposition",
    [
        "",
        "# HELP something else\n",
        "vllm:num_requests_waiting 3\n",
        "vllm:gpu_cache_usage_perc_avg 0.5\n",
        "sglang:kv_cache_usage_perc_ratio 0.5\n",
    ],
)
def test_an_exposition_without_a_kv_cache_family_reads_as_none(exposition: str) -> None:
    """No stated family is the engine's own "I have none to report": None, never 0.

    The anchored match matters here: ``..._avg`` and ``..._ratio`` are families whose
    names merely start with a known one, and mistaking either for the utilization gauge
    would put a different quantity on the Usage page's KV cache bars.
    """
    assert parse_kv_cache_utilization(exposition) is None


def test_an_unparseable_value_is_none_with_a_log_line(
    caplog: pytest.LogCaptureFixture,
) -> None:
    assert parse_kv_cache_utilization("vllm:kv_cache_usage_perc not-a-number\n") is None
    assert "not a number" in caplog.text


_VLLM_CACHE_CONFIG_INFO = (
    'vllm:cache_config_info{block_size="16",cache_dtype="auto",'
    'gpu_memory_utilization="0.9",num_gpu_blocks="2048"} 1.0\n'
)


@pytest.mark.parametrize(
    ("exposition", "expected"),
    [
        (_VLLM_CACHE_CONFIG_INFO, 2048 * 16),
        # A model whose layers keep several caches in the same blocks: the size vLLM
        # states is far below the product, and it is the one that limits requests.
        (
            (
                'vllm:cache_config_info{block_size="16",kv_cache_size_tokens="9596",'
                'num_gpu_blocks="32768"} 1.0\n'
            ),
            9596,
        ),
        (
            (
                'vllm:cache_config_info{block_size="16",kv_cache_size_tokens="None",'
                'num_gpu_blocks="2048"} 1.0\n'
            ),
            2048 * 16,
        ),
        ("sglang:max_total_num_tokens 262144.0\n", 262144),
        ('sglang:max_total_num_tokens{model_name="m"} 1.5e5\n', 150000),
        (
            "sglang:max_total_num_tokens 262144.0\n" + _VLLM_CACHE_CONFIG_INFO,
            2048 * 16,
        ),
    ],
)
def test_the_stated_kv_cache_capacity_is_read(exposition: str, expected: int) -> None:
    """vLLM's pool geometry (blocks times block size) and SGLang's token count.

    The last case pins the try-order: vLLM's info gauge decides over SGLang's gauge,
    whichever line came first.
    """
    assert parse_kv_cache_capacity_tokens(exposition) == expected


@pytest.mark.parametrize(
    "exposition",
    [
        "",
        "# HELP vllm:cache_config_info Information of the LLMEngine CacheConfig\n",
        "vllm:kv_cache_usage_perc 0.42\n",
        'vllm:cache_config_info_extra{block_size="16",num_gpu_blocks="2048"} 1.0\n',
        "sglang:max_total_num_tokens_limit 262144.0\n",
    ],
)
def test_an_exposition_without_a_capacity_reads_as_none(exposition: str) -> None:
    """No stated capacity is None, never 0; the family names match anchored."""
    assert parse_kv_cache_capacity_tokens(exposition) is None


def test_a_vllm_engine_that_has_not_sized_its_cache_states_no_capacity(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """``num_gpu_blocks="None"`` is vLLM before profiling: no value, and not an error."""
    exposition = 'vllm:cache_config_info{block_size="16",num_gpu_blocks="None"} 1.0\n'
    assert parse_kv_cache_capacity_tokens(exposition) is None
    assert caplog.text == ""


@pytest.mark.parametrize(
    "line",
    [
        'vllm:cache_config_info{block_size="sixteen",num_gpu_blocks="2048"} 1.0',
        'vllm:cache_config_info{block_size="16",num_gpu_blocks="many"} 1.0',
        "sglang:max_total_num_tokens not-a-number",
    ],
)
def test_an_unparseable_capacity_is_none_with_a_log_line_naming_it(
    line: str, caplog: pytest.LogCaptureFixture
) -> None:
    assert parse_kv_cache_capacity_tokens(line + "\n") is None
    assert "not a number" in caplog.text or "both a number" in caplog.text
    assert repr(line) in caplog.text


async def test_a_replica_that_answered_carries_a_series_and_a_snapshot_entry() -> None:
    registry = _FakeRegistry(_FakeReplica(replica_id="replica-a"))
    collector, metrics = _collector(registry)

    await collector.poll_once()

    exposition = metrics.render()
    assert (
        'onprem_ai_api_gateway_backend_kv_cache_utilization{inference_node_id="node-a",inference_service_id="service-a",'
        'inference_service_replica_id="replica-a",routing_model_id="llama-3.1-8b"} 0.42'
        in exposition
    )
    snapshot = collector.utilization_snapshot()
    assert snapshot["replica-a"].utilization == 0.42
    assert registry.replica("replica-a").forwarded_paths == ["/metrics"]
    # A poll that answered is not a failure: the counter never gained a child.
    assert "onprem_ai_api_gateway_backend_kv_cache_poll_failures_total{" not in metrics.render()


async def test_a_replica_served_only_through_a_passthrough_api_is_polled_on_its_port() -> None:
    """A model with no OpenAI API (speech-to-text behind a passthrough path) still has an
    engine that states its KV cache: the poll goes to the replica's main port, never
    refused for lacking an OpenAI one."""
    transcription = GatewayUpstream(container="inference", port=8080)
    route = GatewayRoute(
        inference_node_id="node-a",
        inference_gateway_session_id="session-a",
        inference_service_id="service-a",
        inference_service_replica_id="replica-a",
        routing_model_id="___probe___-transcribe",
        gateway_path_prefixes=(("/v1/audio", "/v1/audio", transcription),),
    )
    registry = _FakeRegistry(_FakeReplica(route=route))
    collector, metrics = _collector(registry)

    await collector.poll_once()

    assert registry.replica("replica-a").forwarded_upstreams == [transcription]
    assert collector.utilization_snapshot()["replica-a"].utilization == 0.42
    assert "onprem_ai_api_gateway_backend_kv_cache_poll_failures_total{" not in metrics.render()


async def test_an_engine_without_a_kv_cache_family_gets_no_series_and_no_failure() -> None:
    registry = _FakeRegistry(
        _FakeReplica(replica_id="replica-a", exposition="vllm:num_requests_waiting 3\n")
    )
    collector, metrics = _collector(registry)

    await collector.poll_once()

    assert collector.utilization_snapshot() == {}
    assert 'onprem_ai_api_gateway_backend_kv_cache_utilization{' not in metrics.render()
    assert "onprem_ai_api_gateway_backend_kv_cache_poll_failures_total{" not in metrics.render()


async def test_a_failed_poll_counts_its_reason_and_leaves_the_series_absent(
    caplog: pytest.LogCaptureFixture,
) -> None:
    registry = _FakeRegistry(
        _FakeReplica(replica_id="replica-a", error=RuntimeError("tunnel stream ended")),
        _FakeReplica(replica_id="replica-b", status_code=503, exposition=""),
    )
    collector, metrics = _collector(registry)

    await collector.poll_once()

    exposition = metrics.render()
    assert (
        'onprem_ai_api_gateway_backend_kv_cache_poll_failures_total{inference_node_id="node-a",'
        'inference_service_id="service-a",inference_service_replica_id="replica-a",'
        'routing_model_id="llama-3.1-8b"} 1.0' in exposition
    )
    assert (
        'onprem_ai_api_gateway_backend_kv_cache_poll_failures_total{inference_node_id="node-a",'
        'inference_service_id="service-a",inference_service_replica_id="replica-b",'
        'routing_model_id="llama-3.1-8b"} 1.0' in exposition
    )
    assert "tunnel stream ended" in caplog.text
    assert "HTTP 503" in caplog.text
    assert collector.utilization_snapshot() == {}
    assert 'onprem_ai_api_gateway_backend_kv_cache_utilization{' not in exposition


async def test_a_replica_that_stops_answering_loses_its_series() -> None:
    """Unknown is absent, never a frozen stale reading.

    The first poll answers 0.42; the second fails. A gauge that kept the child would keep
    reporting 0.42 forever -- the reconciliation removes it, and the snapshot a routing
    decision would read no longer names the replica.
    """
    replica = _FakeReplica(replica_id="replica-a")
    registry = _FakeRegistry(replica)
    collector, metrics = _collector(registry)

    await collector.poll_once()
    assert collector.utilization_snapshot()["replica-a"].utilization == 0.42

    replica.fail_with(RuntimeError("engine closed the stream"))
    await collector.poll_once()

    assert collector.utilization_snapshot() == {}
    assert 'onprem_ai_api_gateway_backend_kv_cache_utilization{' not in metrics.render()


async def test_a_replica_that_leaves_the_route_table_loses_its_series() -> None:
    replica = _FakeReplica(replica_id="replica-a")
    registry = _FakeRegistry(replica)
    collector, metrics = _collector(registry)

    await collector.poll_once()

    registry.set_replicas()  # the route set emptied: the node disconnected
    await collector.poll_once()

    assert collector.utilization_snapshot() == {}
    assert 'onprem_ai_api_gateway_backend_kv_cache_utilization{' not in metrics.render()


async def test_two_replicas_are_polled_concurrently_and_reported_separately() -> None:
    registry = _FakeRegistry(
        _FakeReplica(replica_id="replica-a", routing_model_id="llama-3.1-8b"),
        _FakeReplica(
            replica_id="replica-b",
            routing_model_id="qwen-2.5-72b",
            service_id="service-b",
            exposition="sglang:kv_cache_usage_perc 0.9\n",
        ),
    )
    collector, metrics = _collector(registry)

    await collector.poll_once()

    exposition = metrics.render()
    assert 'routing_model_id="llama-3.1-8b"} 0.42' in exposition
    assert (
        'onprem_ai_api_gateway_backend_kv_cache_utilization{inference_node_id="node-a",inference_service_id="service-b",'
        'inference_service_replica_id="replica-b",routing_model_id="qwen-2.5-72b"} 0.9'
        in exposition
    )
    assert set(collector.utilization_snapshot()) == {"replica-a", "replica-b"}


async def test_a_poll_that_times_out_is_counted_apart_from_a_refused_one() -> None:
    """A stalled path and an engine without metrics are different problems.

    A timeout means nothing on the path answered -- the connection stall alert reads it --
    while an HTTP 404 is an engine that answered quickly without a reading, which the
    missing KV cache alert reads. One counter for both would page the wrong fix.
    """
    registry = _FakeRegistry(
        _FakeReplica(replica_id="replica-a", error=TimeoutError()),
        _FakeReplica(replica_id="replica-b", status_code=404, exposition=""),
    )
    collector, metrics = _collector(registry)

    await collector.poll_once()

    exposition = metrics.render()
    assert (
        'onprem_ai_api_gateway_backend_kv_cache_poll_timeouts_total{inference_node_id="node-a",'
        'inference_service_id="service-a",inference_service_replica_id="replica-a",'
        'routing_model_id="llama-3.1-8b"} 1.0' in exposition
    )
    assert 'poll_failures_total{inference_node_id="node-a",inference_service_id="service-a",' \
        'inference_service_replica_id="replica-a"' not in exposition
    assert (
        'onprem_ai_api_gateway_backend_kv_cache_poll_failures_total{inference_node_id="node-a",'
        'inference_service_id="service-a",inference_service_replica_id="replica-b",'
        'routing_model_id="llama-3.1-8b"} 1.0' in exposition
    )


async def test_a_refused_poll_closes_its_response_and_frees_its_request_slot() -> None:
    """An engine answering 404 must not cost the session a request slot per poll.

    The poll never reads a refused body, and the body iterator is what releases the slot:
    without an explicit close, a node whose engine publishes no metrics lost one of its 32
    slots every 15 seconds until client requests could no longer be sent at all.
    """

    import api_gateway.tunnel as tunnel_module
    from api_gateway.tunnel import InferenceTunnelRegistry
    from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb

    # A bounded session, the case where a leaked slot would starve clients.
    tunnel_module.MAX_CONCURRENT_REQUESTS, restore = 32, tunnel_module.MAX_CONCURRENT_REQUESTS
    node = TunnelNode()
    await node.serve()
    try:
        connection = node.connection()
    finally:
        tunnel_module.MAX_CONCURRENT_REQUESTS = restore
    registry = InferenceTunnelRegistry()
    await registry.register(connection)
    await registry.replace_routes(
        connection,
        pb.InferenceGatewayRouteSet(
            route_set_revision=1,
            routes=[
                pb.InferenceGatewayRoute(
                    inference_service_id="service-a",
                    inference_service_replica_id="replica-a",
                    routing_model_id="llama-3.1-8b",
                    api_family_upstreams=openai_upstreams(),
                )
            ],
        ),
    )

    async def engine_without_metrics(_node: TunnelNode, request: TunnelReply) -> None:
        request.respond_start(404)
        await request.respond_end()

    node.script = engine_without_metrics
    try:
        collector = BackendKvCacheCollector(
            registry=registry, metrics=GatewayMetrics(registry=CollectorRegistry())
        )
        for _ in range(3):
            await collector.poll_once()
        assert len(node.started) == 3
        assert connection.pending == {}
        assert connection.request_slots is not None
        assert connection.request_slots._value == 32
    finally:
        await node.aclose()
        await registry.aclose()


_CAPACITY_SERIES_A = (
    'onprem_ai_api_gateway_backend_kv_cache_capacity_tokens{inference_node_id="node-a",inference_service_id="service-a",'
    'inference_service_replica_id="replica-a",routing_model_id="llama-3.1-8b"}'
)


async def test_a_replica_stating_both_carries_both_series() -> None:
    registry = _FakeRegistry(
        _FakeReplica(
            replica_id="replica-a",
            exposition="vllm:kv_cache_usage_perc 0.42\n" + _VLLM_CACHE_CONFIG_INFO,
        )
    )
    collector, metrics = _collector(registry)

    await collector.poll_once()

    exposition = metrics.render()
    assert f"{_CAPACITY_SERIES_A} 32768.0" in exposition
    assert 'routing_model_id="llama-3.1-8b"} 0.42' in exposition
    assert collector.utilization_snapshot()["replica-a"].utilization == 0.42
    # One poll reads both from the same exposition: no second request.
    assert registry.replica("replica-a").forwarded_paths == ["/metrics"]


async def test_a_utilization_only_replica_gets_no_capacity_series() -> None:
    registry = _FakeRegistry(_FakeReplica(replica_id="replica-a"))
    collector, metrics = _collector(registry)

    await collector.poll_once()

    exposition = metrics.render()
    assert "onprem_ai_api_gateway_backend_kv_cache_utilization{" in exposition
    assert "onprem_ai_api_gateway_backend_kv_cache_capacity_tokens{" not in exposition


async def test_a_capacity_only_replica_gets_its_capacity_series_and_no_utilization() -> None:
    """A capacity is not a utilization: the routing snapshot does not name the replica."""
    registry = _FakeRegistry(
        _FakeReplica(replica_id="replica-a", exposition="sglang:max_total_num_tokens 4096.0\n")
    )
    collector, metrics = _collector(registry)

    await collector.poll_once()

    exposition = metrics.render()
    assert f"{_CAPACITY_SERIES_A} 4096.0" in exposition
    assert "onprem_ai_api_gateway_backend_kv_cache_utilization{" not in exposition
    assert collector.utilization_snapshot() == {}
    assert "onprem_ai_api_gateway_backend_kv_cache_poll_failures_total{" not in exposition


async def test_a_replica_that_stops_answering_loses_its_capacity_series() -> None:
    replica = _FakeReplica(replica_id="replica-a", exposition=_VLLM_CACHE_CONFIG_INFO)
    registry = _FakeRegistry(replica)
    collector, metrics = _collector(registry)

    await collector.poll_once()
    assert f"{_CAPACITY_SERIES_A} 32768.0" in metrics.render()

    replica.fail_with(RuntimeError("engine closed the stream"))
    await collector.poll_once()

    assert "onprem_ai_api_gateway_backend_kv_cache_capacity_tokens{" not in metrics.render()


async def test_a_replica_that_leaves_the_route_table_loses_its_capacity_series() -> None:
    registry = _FakeRegistry(
        _FakeReplica(replica_id="replica-a", exposition=_VLLM_CACHE_CONFIG_INFO)
    )
    collector, metrics = _collector(registry)

    await collector.poll_once()
    assert f"{_CAPACITY_SERIES_A} 32768.0" in metrics.render()

    registry.set_replicas()  # the route set emptied: the node disconnected
    await collector.poll_once()

    assert "onprem_ai_api_gateway_backend_kv_cache_capacity_tokens{" not in metrics.render()


async def test_a_capacity_the_engine_stops_stating_is_removed_not_frozen() -> None:
    """The poll answers but no longer states a capacity: the series goes, utilization stays."""
    registry = _FakeRegistry(
        _FakeReplica(
            replica_id="replica-a",
            exposition="vllm:kv_cache_usage_perc 0.42\n" + _VLLM_CACHE_CONFIG_INFO,
        )
    )
    collector, metrics = _collector(registry)

    await collector.poll_once()
    assert f"{_CAPACITY_SERIES_A} 32768.0" in metrics.render()

    registry.set_replicas(_FakeReplica(replica_id="replica-a"))
    await collector.poll_once()

    exposition = metrics.render()
    assert "onprem_ai_api_gateway_backend_kv_cache_capacity_tokens{" not in exposition
    assert 'routing_model_id="llama-3.1-8b"} 0.42' in exposition
    assert collector.utilization_snapshot()["replica-a"].utilization == 0.42


_ENGINE_LABELS_A = (
    '{inference_node_id="node-a",inference_service_id="service-a",'
    'inference_service_replica_id="replica-a",routing_model_id="llama-3.1-8b"}'
)
_VLLM_REQUEST_FIGURES = """\
vllm:num_requests_running{engine="0",model_name="x"} 6.0
vllm:num_requests_running{engine="1",model_name="x"} 5.0
vllm:num_requests_waiting{engine="0",model_name="x"} 3.0
vllm:num_requests_waiting_by_reason{engine="0",model_name="x",reason="capacity"} 99.0
vllm:num_preemptions_total{engine="0",model_name="x"} 2.0
vllm:num_preemptions_created{engine="0",model_name="x"} 1.79e+09
vllm:spec_decode_num_draft_tokens_total{engine="0",model_name="x"} 1000.0
vllm:spec_decode_num_accepted_tokens_total{engine="0",model_name="x"} 640.0
"""


def _engine_series(metrics: GatewayMetrics) -> dict[str, float]:
    """The engine's request figures the gateway writes for replica-a, by short name."""
    written: dict[str, float] = {}
    for line in metrics.render().splitlines():
        name, _, value = line.rpartition(" ")
        for figure in (
            "requests_running",
            "requests_waiting",
            "preemptions_total",
            "draft_tokens_total",
            "accepted_draft_tokens_total",
        ):
            if name == f"onprem_ai_api_gateway_backend_{figure}{_ENGINE_LABELS_A}":
                written[figure] = float(value)
    return written


async def test_a_vllm_replica_carries_its_engines_request_figures() -> None:
    registry = _FakeRegistry(
        _FakeReplica(replica_id="replica-a", exposition=_VLLM_REQUEST_FIGURES)
    )
    collector, metrics = _collector(registry)

    await collector.poll_once()

    assert _engine_series(metrics) == {
        "requests_running": 11.0,  # both data parallel ranks
        "requests_waiting": 3.0,
        "preemptions_total": 2.0,
        "draft_tokens_total": 1000.0,
        "accepted_draft_tokens_total": 640.0,
    }


async def test_an_sglang_replica_carries_only_the_figures_its_engine_states() -> None:
    registry = _FakeRegistry(
        _FakeReplica(
            replica_id="replica-a",
            exposition=(
                "sglang:num_running_reqs 4.0\n"
                "sglang:num_queue_reqs 0.0\n"
                "sglang:num_retracted_requests_total 7.0\n"
                "sglang:spec_accept_rate 0.61\n"
            ),
        )
    )
    collector, metrics = _collector(registry)

    await collector.poll_once()

    assert _engine_series(metrics) == {
        "requests_running": 4.0,
        "requests_waiting": 0.0,
        "preemptions_total": 7.0,
    }


async def test_the_engines_count_is_written_as_stated_after_the_engine_restarted() -> None:
    registry = _FakeRegistry(
        _FakeReplica(replica_id="replica-a", exposition="vllm:num_preemptions_total 40.0\n")
    )
    collector, metrics = _collector(registry)
    await collector.poll_once()
    registry.set_replicas(
        _FakeReplica(replica_id="replica-a", exposition="vllm:num_preemptions_total 1.0\n")
    )

    await collector.poll_once()

    assert _engine_series(metrics) == {"preemptions_total": 1.0}


async def test_a_replica_that_stops_answering_loses_its_engine_figures() -> None:
    replica = _FakeReplica(replica_id="replica-a", exposition=_VLLM_REQUEST_FIGURES)
    collector, metrics = _collector(_FakeRegistry(replica))
    await collector.poll_once()
    assert _engine_series(metrics)

    replica.fail_with(RuntimeError("engine closed the stream"))
    await collector.poll_once()

    assert _engine_series(metrics) == {}


def test_a_figure_with_one_unreadable_line_is_none_and_the_line_is_logged(
    caplog: pytest.LogCaptureFixture,
) -> None:
    exposition = (
        'vllm:num_requests_waiting{engine="0"} 3.0\nvllm:num_requests_waiting{engine="1"} NaN\n'
    )
    assert parse_engine_figure(exposition, REQUESTS_WAITING_FAMILIES) is None
    assert "vllm:num_requests_waiting line carries a value that is not a number" in caplog.text


def test_a_timestamp_after_the_value_is_not_the_value() -> None:
    assert (
        parse_engine_figure(
            'vllm:num_requests_waiting{engine="0"} 3.0 1790000000000\n', REQUESTS_WAITING_FAMILIES
        )
        == 3.0
    )
