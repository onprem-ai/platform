"""The llm-d router's endpoint picker, asked per request: its answer is followed, and every
way it can fail to answer routes the request at random, counted and reported.

A fake external processing server plays the picker: each test scripts what it answers,
and the fake records what the gateway sent. No test sleeps: the deadline test's picker
waits on an event the test never sets, and the decision deadline is what ends the wait.
"""

from __future__ import annotations

import asyncio
import json
import random
from collections.abc import AsyncIterator, Awaitable, Callable

import pytest
from google.protobuf import struct_pb2
from grpc import aio
from tunnel_support import openai_upstreams

from api_gateway import error_reports
from api_gateway.endpoint_picker import (
    DESTINATION_KEY,
    DESTINATION_NAMESPACE,
    DESTINATION_SERVED_KEY,
    PICKER_METRICS_REFRESH_INTERVAL,
    PICKER_METRICS_STALENESS_THRESHOLD,
    PICKER_PEAK_PREFILL_TOKENS_PER_SECOND,
    PICKER_PREFIX_AFFINITY_THRESHOLD,
    SUBSET_HINT_KEY,
    SUBSET_HINT_NAMESPACE,
    EndpointPicker,
    EndpointPickerProcess,
    picker_arguments,
    picker_configuration,
)
from api_gateway.error_reports import ErrorReportOutbox, configure_error_reports
from api_gateway.gateway_metrics import ReplicaSelectionMethod
from api_gateway.replica_addresses import REPLICA_ADDRESS_PORT, ReplicaAddressBook
from api_gateway.tunnel import (
    ConnectedInferenceNode,
    GatewayRoute,
    InferenceTunnelRegistry,
    RoutingRequest,
    TunnelHttpResponseHead,
)
from envoy.service.ext_proc.v3 import external_processor_pb2 as ext_proc_pb
from envoy.service.ext_proc.v3 import external_processor_pb2_grpc as ext_proc_grpc
from envoy.type.v3 import http_status_pb2
from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb

CHAT = "/v1/chat/completions"
BODY = json.dumps(
    {"model": "___probe___-model", "messages": [{"role": "user", "content": "hello"}]}
).encode()


def _route(replica: str, service: str = "service-a", model: str = "___probe___-model") -> GatewayRoute:
    return GatewayRoute(
        inference_node_id="node-a",
        inference_gateway_session_id="session-a",
        inference_service_id=service,
        inference_service_replica_id=replica,
        routing_model_id=model,
    )


class _Exchange:
    """One stream the fake picker received: what the gateway sent, in order."""

    def __init__(self) -> None:
        self.received: list[ext_proc_pb.ProcessingRequest] = []
        self.ended = asyncio.Event()

    @property
    def subset(self) -> list[str]:
        first = self.received[0]
        hint = first.metadata_context.filter_metadata[SUBSET_HINT_NAMESPACE]
        return [
            value.string_value for value in hint.fields[SUBSET_HINT_KEY].list_value.values
        ]

    def headers(self, index: int = 0) -> dict[str, str]:
        message = self.received[index]
        header_map = (
            message.request_headers.headers
            if message.HasField("request_headers")
            else message.response_headers.headers
        )
        return {header.key: header.raw_value.decode() for header in header_map.headers}


#: What the fake picker does with one exchange: given the exchange and a way to send,
#: it answers (or not).
Script = Callable[[_Exchange, Callable[[ext_proc_pb.ProcessingResponse], Awaitable[None]]], Awaitable[None]]


def _answer_with(endpoint: str) -> Script:
    async def script(exchange: _Exchange, send) -> None:  # type: ignore[no-untyped-def]
        metadata = struct_pb2.Struct()
        metadata.update({DESTINATION_NAMESPACE: {DESTINATION_KEY: endpoint}})
        await send(
            ext_proc_pb.ProcessingResponse(
                request_headers=ext_proc_pb.HeadersResponse(), dynamic_metadata=metadata
            )
        )
        await send(
            ext_proc_pb.ProcessingResponse(
                request_body=ext_proc_pb.BodyResponse(
                    response=ext_proc_pb.CommonResponse(
                        body_mutation=ext_proc_pb.BodyMutation(
                            streamed_response=ext_proc_pb.StreamedBodyResponse(
                                body=BODY, end_of_stream=True
                            )
                        )
                    )
                )
            )
        )

    return script


class _FakePicker(ext_proc_grpc.ExternalProcessorServicer):
    def __init__(self) -> None:
        self.script: Script = _answer_with("unset")
        self.exchanges: list[_Exchange] = []
        self.exchange_arrived = asyncio.Condition()

    async def Process(
        self, request_iterator: AsyncIterator[ext_proc_pb.ProcessingRequest], context
    ) -> AsyncIterator[ext_proc_pb.ProcessingResponse]:
        exchange = _Exchange()
        self.exchanges.append(exchange)
        outbound: asyncio.Queue[ext_proc_pb.ProcessingResponse | None] = asyncio.Queue()

        async def send(message: ext_proc_pb.ProcessingResponse) -> None:
            await outbound.put(message)

        async def receive() -> None:
            async for message in request_iterator:
                exchange.received.append(message)
                async with self.exchange_arrived:
                    self.exchange_arrived.notify_all()
                if len(exchange.received) == 2:
                    await self.script(exchange, send)
                if message.HasField("response_body") and message.response_body.end_of_stream:
                    await outbound.put(
                        ext_proc_pb.ProcessingResponse(
                            response_headers=ext_proc_pb.HeadersResponse()
                        )
                    )
            exchange.ended.set()
            async with self.exchange_arrived:
                self.exchange_arrived.notify_all()
            await outbound.put(None)

        receiving = asyncio.ensure_future(receive())
        try:
            while (message := await outbound.get()) is not None:
                yield message
        finally:
            receiving.cancel()

    async def wait_for(self, fact: Callable[[], bool]) -> None:
        async with self.exchange_arrived:
            await self.exchange_arrived.wait_for(fact)


@pytest.fixture
async def picker_server():
    fake = _FakePicker()
    server = aio.server()
    ext_proc_grpc.add_ExternalProcessorServicer_to_server(fake, server)
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()
    yield fake, f"127.0.0.1:{port}"
    await server.stop(grace=None)


@pytest.fixture
def reports():
    """The error reports written during the test, kept in memory."""
    outbox = ErrorReportOutbox(control_plane_url=None, control_plane_api_key=None)
    configure_error_reports(outbox)
    written: list[error_reports.GatewayErrorReport] = []
    original = outbox.add

    def add(report, **kwargs):  # type: ignore[no-untyped-def]
        written.append(report)
        return original(report, **kwargs)

    outbox.add = add  # type: ignore[method-assign]
    yield written
    configure_error_reports(None)


def _book(*replicas: str) -> ReplicaAddressBook:
    book = ReplicaAddressBook()
    book.assign([_route(replica) for replica in replicas])
    return book


async def _pick(picker: EndpointPicker, *candidates: str, path: str = CHAT):
    return await picker.pick(
        candidates=list(candidates),
        method="POST",
        path=path,
        headers=[("content-type", b"application/json"), ("authorization", b"Bearer sk-x")],
        body=BODY,
        routing_model_id="___probe___-model",
    )


async def test_the_pickers_answer_routes_the_request(picker_server, reports) -> None:
    fake, address = picker_server
    book = _book("replica-a", "replica-b")
    chosen = book.of_replica("replica-b")
    assert chosen is not None
    fake.script = _answer_with(chosen.endpoint)
    picker = EndpointPicker(book=book, address=address)
    decision, report = await _pick(picker, "replica-a", "replica-b")
    assert decision.inference_service_replica_id == "replica-b"
    assert decision.replica_selection is ReplicaSelectionMethod.LLM_D_ROUTER
    (exchange,) = fake.exchanges
    # The picker chooses only among the candidates, by their loopback endpoints.
    assert sorted(exchange.subset) == sorted(
        entry.endpoint for entry in book.all()
    )
    headers = exchange.headers()
    assert headers[":path"] == CHAT and headers[":method"] == "POST"
    # The client's credentials never reach the picker.
    assert "authorization" not in headers
    assert exchange.received[1].request_body.body == BODY
    assert reports == []

    # What was served goes back to the picker on the same stream, without the client
    # waiting for it.
    picker.served(report, 200, [("content-type", b"application/json")])
    await fake.wait_for(lambda: exchange.ended.is_set())
    served = exchange.received[2]
    assert served.metadata_context.filter_metadata[DESTINATION_NAMESPACE].fields[
        DESTINATION_SERVED_KEY
    ].string_value == chosen.endpoint
    assert exchange.headers(2)[":status"] == "200"
    assert exchange.received[3].response_body.end_of_stream
    await picker.aclose()


async def test_a_picker_that_does_not_answer_in_time_falls_back_at_random(
    picker_server, reports
) -> None:
    fake, address = picker_server
    never = asyncio.Event()

    async def silent(_exchange, _send) -> None:  # type: ignore[no-untyped-def]
        await never.wait()

    fake.script = silent
    picker = EndpointPicker(
        book=_book("replica-a"), address=address, decision_deadline_seconds=0.05
    )
    decision, report = await _pick(picker, "replica-a")
    await picker.aclose()

    assert decision.replica_selection is ReplicaSelectionMethod.RANDOM_FALLBACK
    assert decision.inference_service_replica_id == "replica-a"
    assert report is None
    (written,) = reports
    assert "gave no decision within 50 ms" in written.error_message
    # The operator reads that requests are still served, in operator words.
    assert "Requests keep being served" in written.error_message


async def test_an_error_answer_falls_back_with_the_pickers_own_words(
    picker_server, reports
) -> None:
    fake, address = picker_server

    async def refuse(_exchange, send) -> None:  # type: ignore[no-untyped-def]
        await send(
            ext_proc_pb.ProcessingResponse(
                immediate_response=ext_proc_pb.ImmediateResponse(
                    status=http_status_pb2.HttpStatus(code=503),
                    body=b"inference error: ServiceUnavailable - failed to find endpoint candidates",
                )
            )
        )

    fake.script = refuse
    picker = EndpointPicker(book=_book("replica-a"), address=address)
    decision, _report = await _pick(picker, "replica-a")
    await picker.aclose()

    assert decision.replica_selection is ReplicaSelectionMethod.RANDOM_FALLBACK
    (written,) = reports
    assert "HTTP 503" in written.error_message
    assert "failed to find endpoint candidates" in written.error_message


async def test_an_answer_outside_the_candidates_is_a_failed_answer(
    picker_server, reports
) -> None:
    fake, address = picker_server
    fake.script = _answer_with(f"127.77.200.1:{REPLICA_ADDRESS_PORT}")
    picker = EndpointPicker(book=_book("replica-a"), address=address)
    decision, _report = await _pick(picker, "replica-a")
    await picker.aclose()

    assert decision.replica_selection is ReplicaSelectionMethod.RANDOM_FALLBACK
    assert decision.inference_service_replica_id == "replica-a"
    (written,) = reports
    assert "127.77.200.1:8000, which is not one of the candidates" in written.error_message


async def test_a_protocol_violation_is_a_failed_answer(picker_server, reports) -> None:
    fake, address = picker_server

    async def wrong_message(_exchange, send) -> None:  # type: ignore[no-untyped-def]
        await send(ext_proc_pb.ProcessingResponse(response_body=ext_proc_pb.BodyResponse()))

    fake.script = wrong_message
    picker = EndpointPicker(book=_book("replica-a"), address=address)
    decision, _report = await _pick(picker, "replica-a")
    await picker.aclose()

    assert decision.replica_selection is ReplicaSelectionMethod.RANDOM_FALLBACK
    (written,) = reports
    assert "response_body message, which the Endpoint Picker Protocol does not send" in (
        written.error_message
    )


async def test_an_unreachable_picker_falls_back_and_one_streak_is_one_report(reports) -> None:
    """A picker that is not running fails every request the same way: one report for the
    streak, every repeat joined to it."""
    picker = EndpointPicker(book=_book("replica-a"), address="127.0.0.1:1")
    first, _ = await _pick(picker, "replica-a")
    second, _ = await _pick(picker, "replica-a")
    await picker.aclose()

    assert first.replica_selection is ReplicaSelectionMethod.RANDOM_FALLBACK
    assert second.replica_selection is ReplicaSelectionMethod.RANDOM_FALLBACK
    assert "not reachable on its loopback port" in reports[0].error_message
    # Both failures joined one report: the second answered the first one's id.
    assert picker.failure_error_report_id == reports[0].error_report_id


async def test_an_answer_after_failures_ends_the_streak(picker_server, reports) -> None:
    fake, address = picker_server
    book = _book("replica-a")
    entry = book.of_replica("replica-a")
    assert entry is not None

    async def refuse(_exchange, send) -> None:  # type: ignore[no-untyped-def]
        await send(
            ext_proc_pb.ProcessingResponse(
                immediate_response=ext_proc_pb.ImmediateResponse(
                    status=http_status_pb2.HttpStatus(code=500), body=b"broken"
                )
            )
        )

    fake.script = refuse
    picker = EndpointPicker(book=book, address=address)
    await _pick(picker, "replica-a")
    assert picker.failure_error_report_id is not None
    fake.script = _answer_with(entry.endpoint)
    decision, report = await _pick(picker, "replica-a")
    picker.abandoned(report)
    await picker.aclose()

    assert decision.replica_selection is ReplicaSelectionMethod.LLM_D_ROUTER
    assert picker.failure_error_report_id is None


async def test_a_request_the_picker_cannot_read_is_random_by_rule(
    picker_server, reports
) -> None:
    """An engine path the picker does not parse is not a failure: no stream, no report."""
    fake, address = picker_server
    picker = EndpointPicker(book=_book("replica-a"), address=address)
    decision, report = await _pick(picker, "replica-a", path="/v1/embeddings")
    await picker.aclose()

    assert decision.replica_selection is ReplicaSelectionMethod.RANDOM
    assert report is None
    assert fake.exchanges == []
    assert reports == []


# --- Through the route table ----------------------------------------------------------


async def _registry_with(picker_address: str, *replicas: str) -> InferenceTunnelRegistry:
    registry = InferenceTunnelRegistry()
    connection = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    await registry.register(connection)
    await registry.replace_routes(
        connection,
        pb.InferenceGatewayRouteSet(
            route_set_revision=1,
            routes=[
                pb.InferenceGatewayRoute(
                    inference_service_id="service-a",
                    api_family_upstreams=openai_upstreams(),
                    inference_service_replica_id=replica,
                    routing_model_id="___probe___-model",
                )
                for replica in replicas
            ],
        ),
    )
    registry.route_replicas_with(
        EndpointPicker(book=registry.replica_addresses, address=picker_address)
    )
    return registry


async def test_selection_by_model_name_and_by_service_both_follow_the_picker(
    picker_server, reports
) -> None:
    """Both ways a request names its target ask the picker; round-robin is gone."""
    fake, address = picker_server
    registry = await _registry_with(address, "replica-a", "replica-b")
    entry = registry.replica_addresses.of_replica("replica-a")
    assert entry is not None
    fake.script = _answer_with(entry.endpoint)
    request = RoutingRequest(method="POST", path=CHAT, body=BODY)

    by_model = await registry.select_routable_replica_of_model("___probe___-model", request)
    by_service = await registry.select_routable_replica_of_service("service-a", request)

    for selected in (by_model, by_service):
        assert selected.route.inference_service_replica_id == "replica-a"
        assert selected.replica_selection is ReplicaSelectionMethod.LLM_D_ROUTER
        selected.served(TunnelHttpResponseHead(status_code=200, headers=()))
    await fake.wait_for(lambda: all(exchange.ended.is_set() for exchange in fake.exchanges))
    assert len(fake.exchanges) == 2
    await registry.aclose()


async def test_a_replica_that_leaves_while_the_picker_decides_is_never_sent_to(
    picker_server, reports
) -> None:
    fake, address = picker_server
    registry = await _registry_with(address, "replica-a", "replica-b")
    leaving = registry.replica_addresses.of_replica("replica-a")
    assert leaving is not None

    async def answer_then_withdraw(exchange, send) -> None:  # type: ignore[no-untyped-def]
        # The route set that drops replica-a lands before the answer naming it.
        await registry.replace_routes(
            registry._connections["node-a"],
            pb.InferenceGatewayRouteSet(
                route_set_revision=2,
                routes=[
                    pb.InferenceGatewayRoute(
                        inference_service_id="service-a",
                        api_family_upstreams=openai_upstreams(),
                        inference_service_replica_id="replica-b",
                        routing_model_id="___probe___-model",
                    )
                ],
            ),
        )
        await _answer_with(leaving.endpoint)(exchange, send)

    fake.script = answer_then_withdraw
    selected = await registry.select_routable_replica_of_model(
        "___probe___-model", RoutingRequest(method="POST", path=CHAT, body=BODY)
    )

    assert selected.route.inference_service_replica_id == "replica-b"
    assert selected.replica_selection is ReplicaSelectionMethod.RANDOM_FALLBACK
    assert "left the route table" in reports[0].error_message
    await registry.aclose()


async def test_without_a_picker_the_route_table_chooses_at_random() -> None:
    registry = InferenceTunnelRegistry()
    connection = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    await registry.register(connection)
    await registry.replace_routes(
        connection,
        pb.InferenceGatewayRouteSet(
            route_set_revision=1,
            routes=[
                pb.InferenceGatewayRoute(
                    inference_service_id="service-a", api_family_upstreams=openai_upstreams(), inference_service_replica_id="replica-a"
                )
            ],
        ),
    )
    selected = await registry.select_routable_replica_of_service(
        "service-a", RoutingRequest(method="POST", path=CHAT, body=BODY)
    )
    assert selected.replica_selection is ReplicaSelectionMethod.RANDOM
    await registry.aclose()


# --- The picker's own configuration ---------------------------------------------------


def test_the_configuration_reads_the_endpoints_file_and_keeps_a_prefix_on_its_replica(
    tmp_path,
) -> None:
    configuration = json.loads(picker_configuration(tmp_path / "endpoints.json"))
    # The picker's stable configuration version (v1.0.0 deprecates v1alpha1 and
    # removes it in a later release).
    assert (configuration["apiVersion"], configuration["kind"]) == (
        "llm-d.ai/v1",
        "EndpointPickerConfig",
    )
    plugins = {plugin["type"]: plugin for plugin in configuration["plugins"]}

    assert plugins["file-discovery"]["parameters"] == {
        "path": str(tmp_path / "endpoints.json"),
        "watchFile": True,
    }
    assert plugins["metrics-data-source"]["parameters"]["interval"] == "1s"
    # The affinity filter keeps the replicas holding the prompt's prefix; the load scorer
    # chooses among them. No weighted prefix score beside it: weighted against load
    # scores, it let requests of one prefix drift apart.
    assert [entry["pluginRef"] for entry in configuration["schedulingProfiles"][0]["plugins"]] == [
        "prefix-cache-affinity-filter",
        "token-load-scorer",
        "max-score-picker",
    ]
    assert "prefix-cache-scorer" not in plugins
    assert {"approx-prefix-cache-producer", "inflight-load-producer"} <= set(plugins)
    assert plugins["prefix-cache-affinity-filter"]["parameters"] == {
        "peakPrefillThroughput": PICKER_PEAK_PREFILL_TOKENS_PER_SECOND,
        "affinityThreshold": PICKER_PREFIX_AFFINITY_THRESHOLD,
    }
    # A hybrid model's 1,600-token blocks let a 12,000-token shared prompt match 3 of 4
    # blocks at most: the threshold must sit below that, or no request ever sticks.
    assert PICKER_PREFIX_AFFINITY_THRESHOLD <= 0.75


def test_the_utilization_detector_never_drops_a_replica_between_two_metric_reads(
    tmp_path,
) -> None:
    """llm-d adds a utilization detector of its own that drops every replica whose metrics
    are older than 200 ms, while they are read once a second: replicas, the one holding the
    prompt included, were dropped from decisions at random. It is configured here, with a
    staleness limit above the read interval."""
    configuration = json.loads(picker_configuration(tmp_path / "endpoints.json"))
    detector = next(p for p in configuration["plugins"] if p["type"] == "utilization-detector")
    assert configuration["flowControl"] == {
        "saturationDetector": {"pluginRef": detector["name"]}
    }
    staleness = detector["parameters"]["metricsStalenessThreshold"]
    assert staleness == PICKER_METRICS_STALENESS_THRESHOLD
    assert float(staleness.removesuffix("s")) > float(PICKER_METRICS_REFRESH_INTERVAL.removesuffix("s"))


def test_the_picker_runs_without_kubernetes_tls_or_profiling(tmp_path) -> None:
    arguments = picker_arguments(tmp_path / "config.json")
    assert "--secure-serving=false" in arguments
    assert "--enable-pprof=false" in arguments
    assert "--tracing=false" in arguments
    assert f"--config-file={tmp_path / 'config.json'}" in arguments


def test_the_random_choice_is_among_the_candidates_only() -> None:
    picker = EndpointPicker(book=ReplicaAddressBook(), choose=random.Random(7))
    assert {picker.choose_at_random(["a", "b"]) for _ in range(40)} == {"a", "b"}


async def test_the_address_book_frees_the_address_of_a_replica_that_left() -> None:
    book = ReplicaAddressBook()
    book.assign([_route("replica-a"), _route("replica-b")])
    first = book.of_replica("replica-a")
    assert first is not None
    book.assign([_route("replica-b")])
    assert book.of_replica("replica-a") is None
    assert book.at_endpoint(first.endpoint) is None
    # A replica keeps its address while it stays routable.
    second = book.of_replica("replica-b")
    book.assign([_route("replica-b"), _route("replica-c")])
    assert book.of_replica("replica-b") == second



# --- the picker's first start, which the gateway awaits before it accepts connections ---


async def _first_start(process: EndpointPickerProcess) -> None:
    await process.prepare()
    run = asyncio.create_task(process.run())
    try:
        await asyncio.wait_for(process.first_start_attempted(), timeout=10)
    finally:
        run.cancel()
        await asyncio.gather(run, return_exceptions=True)


async def test_the_first_start_is_not_over_before_the_picker_was_started(tmp_path) -> None:
    process = EndpointPickerProcess(binary="/bin/true", work_directory=tmp_path)
    waiting = asyncio.ensure_future(process.first_start_attempted())
    await asyncio.sleep(0)
    assert not waiting.done()
    await _first_start(process)
    await asyncio.wait_for(waiting, timeout=10)


async def test_the_first_start_is_over_when_the_picker_could_not_be_started(tmp_path) -> None:
    """A gateway whose picker cannot be started still comes up, and routes at random."""
    process = EndpointPickerProcess(
        binary=str(tmp_path / "no-such-picker"), work_directory=tmp_path
    )
    await _first_start(process)
    assert "could not be started" in (process.not_running_reason or "")


async def test_the_gateway_starts_the_picker_before_it_opens_the_tunnel_listener(monkeypatch) -> None:
    """Starting a child after nodes connect can block the gateway's health check."""
    from unittest.mock import AsyncMock

    from api_gateway import main

    class ListenerReached(Exception):
        """End startup at the first point at which a node could connect."""

    started = asyncio.Event()
    waiting = asyncio.Event()

    async def wait_for_start(self):
        waiting.set()
        await started.wait()

    async def start_picker(self):
        await waiting.wait()
        started.set()
        await asyncio.Future()

    async def serve_addresses(self, ready):
        ready.set()
        await asyncio.Future()

    async def listen(application, security):
        assert started.is_set()
        raise ListenerReached

    monkeypatch.setattr(main, "API_GATEWAY_DATABASE_URL", "postgresql://db/gateway")
    monkeypatch.setattr(main, "read_api_gateway_database_password", lambda path: "test")
    monkeypatch.setattr(main, "PostgresInferenceApiTunnelSecurity", lambda **kwargs: AsyncMock())
    monkeypatch.setattr(main.ReplicaAddressServer, "run", serve_addresses)
    monkeypatch.setattr(EndpointPickerProcess, "prepare", AsyncMock())
    monkeypatch.setattr(EndpointPickerProcess, "run", start_picker)
    monkeypatch.setattr(EndpointPickerProcess, "first_start_attempted", wait_for_start)
    monkeypatch.setattr(main, "_serve_inference_api_tunnel", listen)

    async with asyncio.timeout(5):
        with pytest.raises(ListenerReached):
            async with main.lifespan(main.app):
                pytest.fail("startup continued after the listener failed")
