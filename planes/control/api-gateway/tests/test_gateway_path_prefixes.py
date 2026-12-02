"""A passthrough API's declared path prefix routes its requests: the
longest prefix matching by whole path segments decides the model, and the engine
receives the upstream prefix followed by the rest."""


import httpx
import pytest
from prometheus_client import CollectorRegistry
from tunnel_support import TunnelNode, TunnelReply

from api_gateway import main
from api_gateway.gateway_metrics import GatewayMetrics
from api_gateway.tunnel import (
    GatewayRoute,
    GatewayUpstream,
    InferenceTunnelRegistry,
    match_gateway_path,
)
from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb
from onprem_ai.platform.v1 import inference_management_pb2 as management_pb

ENGINE = GatewayUpstream(container="engine", port=8080)
PARSER = GatewayUpstream(container="parser", port=9000)


@pytest.mark.parametrize(
    ("path", "prefix", "upstream", "engine_path"),
    [
        ("/ocr-prod/parse", "/ocr-prod", "/", "/parse"),
        ("/ocr-prod/ocr/parse", "/ocr-prod/ocr", "/api/v2", "/api/v2/parse"),
        ("/ocr-prod/ocr", "/ocr-prod/ocr", "/api/v2", "/api/v2"),
        ("/ocr-prod", "/ocr-prod", "/", "/"),
        ("/ocr-prod/a/b/", "/ocr-prod", "/v1", "/v1/a/b/"),
    ],
)
def test_a_declared_path_maps_to_the_engine_path(
    path: str, prefix: str, upstream: str, engine_path: str
) -> None:
    match = match_gateway_path(path, prefix, upstream)
    assert match is not None
    assert match.engine_path == engine_path


@pytest.mark.parametrize(
    ("path", "prefix"),
    [("/ocr-prod/ocrx/parse", "/ocr-prod/ocr"), ("/ocr-production", "/ocr-prod"), ("/other", "/ocr-prod")],
)
def test_a_prefix_matches_only_whole_path_segments(path: str, prefix: str) -> None:
    assert match_gateway_path(path, prefix, "/") is None


def test_the_route_carries_its_declared_paths() -> None:
    route = GatewayRoute(
        inference_node_id="___probe___node",
        inference_gateway_session_id="___probe___session",
        inference_service_id="___probe___service",
        inference_service_replica_id="___probe___replica",
        routing_model_id="ocr-prod",
        gateway_path_prefixes=(("/ocr-prod/ocr", "/api/v2", PARSER),),
    )
    assert route.gateway_path_prefixes == (("/ocr-prod/ocr", "/api/v2", PARSER),)
    # No API family port: the first passthrough path prefix's port is the replica's main API.
    assert route.main_upstream() == PARSER


def _ocr_route_set() -> pb.InferenceGatewayRouteSet:
    """One replica of ``ocr-prod``: its OpenAI API on engine/8080, and a declared passthrough
    path ``/ocr-prod/ocr`` answered by its parser container on port 9000."""
    return pb.InferenceGatewayRouteSet(
        route_set_revision=1,
        routes=[
            pb.InferenceGatewayRoute(
                inference_service_id="service-a",
                inference_service_replica_id="replica-a",
                routing_model_id="ocr-prod",
                api_family_upstreams=[
                    management_pb.ApiFamilyUpstream(
                        api_protocol=management_pb.API_PROTOCOL_OPENAI,
                        gateway_upstream=management_pb.GatewayUpstream(
                            container="engine", port=8080
                        ),
                    )
                ],
                gateway_path_prefixes=[
                    management_pb.GatewayPathPrefix(
                        path_prefix="/ocr-prod/ocr",
                        upstream_path_prefix="/api/v2",
                        gateway_upstream=management_pb.GatewayUpstream(
                            container="parser", port=9000
                        ),
                    )
                ],
            )
        ],
    )


async def test_an_advertised_path_carries_its_port_into_the_route_and_the_match() -> None:
    registry = InferenceTunnelRegistry()
    node = TunnelNode()
    await node.serve()
    try:
        connection = node.connection()
        await registry.register(connection)
        await registry.replace_routes(connection, _ocr_route_set())

        routed = await registry.route_of_replica("replica-a")
        assert routed is not None
        route, _connection = routed
        assert route.gateway_path_prefixes == (("/ocr-prod/ocr", "/api/v2", PARSER),)
        assert route.api_family_upstreams == (("API_PROTOCOL_OPENAI", ENGINE),)
        assert route.main_upstream() == ENGINE
        match = registry.match_gateway_path("/ocr-prod/ocr/parse")
        assert match is not None
        assert match[0] == "ocr-prod"
        assert match[1].engine_path == "/api/v2/parse"
        assert match[1].upstream == PARSER
    finally:
        await node.aclose()
        await registry.aclose()


async def test_the_passthrough_route_forwards_a_declared_path_to_its_own_port(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A declared path reaches the container and port it was declared with, beside the
    replica's OpenAI port; the model's other paths go to the main API."""
    metrics = GatewayMetrics(registry=CollectorRegistry())
    registry = InferenceTunnelRegistry(metrics=metrics)
    node = TunnelNode()
    await node.serve()

    async def answer(_node: TunnelNode, request: TunnelReply) -> None:
        request.respond_start(200)
        await request.respond_body(b"{}")
        await request.respond_end()

    node.script = answer
    try:
        connection = node.connection()
        await registry.register(connection)
        await registry.replace_routes(connection, _ocr_route_set())
        monkeypatch.setattr(main, "registry", registry)
        monkeypatch.setattr(main, "gateway_metrics", metrics)
        monkeypatch.setattr(main, "api_key_auth", None)
        transport = httpx.ASGITransport(app=main.app)
        async with httpx.AsyncClient(transport=transport, base_url="http://gateway") as client:
            declared = await client.post("/ocr-prod/ocr/parse?pages=1", content=b"x")
            undeclared = await client.get("/ocr-prod/v1/models")

        assert declared.status_code == 200, declared.text
        assert undeclared.status_code == 200, undeclared.text
        assert [request.path for request in node.received] == [
            "/inference-node/v1/tunnel/replicas/replica-a/parser/9000/api/v2/parse",
            "/inference-node/v1/tunnel/replicas/replica-a/engine/8080/v1/models",
        ]
        assert declared.headers[main.REPLICA_ID_RESPONSE_HEADER] == "replica-a"
    finally:
        await node.aclose()
        await registry.aclose()


