import asyncio

import pytest
from tunnel_support import ENGINE_UPSTREAM, TunnelNode, TunnelReply, openai_upstreams

from api_gateway.gateway_metrics import ReplicaSelectionMethod
from api_gateway.tunnel import (
    ConnectedInferenceNode,
    GatewayRoute,
    GatewayUpstream,
    InferenceTunnelRegistry,
    ReplicaRequestFailed,
    RoutingRequest,
)
from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb
from onprem_ai.platform.v1 import inference_management_pb2 as management_pb

#: A request no endpoint picker reads: selection is a random pick among the candidates.
_ANY_REQUEST = RoutingRequest(method="GET", path="/health")


async def test_route_set_accepts_each_valid_replica_and_replaces_the_previous_set() -> None:
    registry = InferenceTunnelRegistry()
    connection = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    await registry.register(connection)

    result = await registry.replace_routes(
        connection,
        pb.InferenceGatewayRouteSet(
            route_set_revision=4,
            routes=[
                pb.InferenceGatewayRoute(
                    inference_service_id="service-a",
                    api_family_upstreams=openai_upstreams(),
                    inference_service_replica_id="replica-a",
                    protocols=[management_pb.API_PROTOCOL_OPENAI],
                    paths=["/v1"],
                )
            ],
        ),
    )

    assert result.route_set_revision == 4
    assert result.routes[0].phase == management_pb.INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE
    await registry.replace_routes(connection, pb.InferenceGatewayRouteSet(route_set_revision=5))
    with pytest.raises(LookupError, match="service-a has no routable replicas"):
        await registry.request_for_inference_service(
            inference_service_id="service-a",
            upstream=ENGINE_UPSTREAM,
            method="GET",
            path="/health",
            headers=[],
            body=b"",
        )


async def test_stale_route_set_is_rejected_without_replacing_routable_state() -> None:
    registry = InferenceTunnelRegistry()
    connection = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    await registry.register(connection)
    route_set = pb.InferenceGatewayRouteSet(
        route_set_revision=2,
        routes=[
            pb.InferenceGatewayRoute(
                inference_service_id="service-a",
                api_family_upstreams=openai_upstreams(),
                inference_service_replica_id="replica-a",
            )
        ],
    )
    await registry.replace_routes(connection, route_set)
    with pytest.raises(ValueError, match="not newer than accepted revision 2"):
        await registry.replace_routes(connection, route_set)


async def test_a_request_reaches_the_replica_through_its_nodes_tunnel() -> None:
    node = TunnelNode()
    await node.serve()
    registry = InferenceTunnelRegistry()
    connection = node.connection()
    try:
        await registry.register(connection)
        await registry.replace_routes(
            connection,
            pb.InferenceGatewayRouteSet(
                route_set_revision=1,
                routes=[
                    pb.InferenceGatewayRoute(
                        inference_service_id="service-a",
                        inference_service_replica_id="replica-a",
                        api_family_upstreams=openai_upstreams(),
                    )
                ],
            ),
        )

        request_task = asyncio.create_task(
            registry.request_for_inference_service(
                inference_service_id="service-a",
                upstream=ENGINE_UPSTREAM,
                method="POST",
                path="/v1/chat/completions",
                headers=[("content-type", b"application/json")],
                body=b'{"model":"a"}',
            )
        )
        request = await node.next_request()
        assert request.path == "/inference-node/v1/tunnel/replicas/replica-a/engine/8080/v1/chat/completions"
        assert request.headers["x-onprem-ai-inference-node-id"] == "node-a"
        assert "x-onprem-ai-request-deadline" in request.headers
        assert request.body == b'{"model":"a"}'

        request.respond_start(201)
        _route, response_head, response_body = await request_task
        await request.respond_body(b"ok")
        await request.respond_end()
        assert response_head.status_code == 201
        assert b"".join([chunk async for chunk in response_body]) == b"ok"
    finally:
        await node.aclose()
        await registry.aclose()


async def test_a_request_the_node_refuses_fails_with_its_reason() -> None:
    node = TunnelNode()
    await node.serve()
    registry = InferenceTunnelRegistry()
    connection = node.connection()

    async def refuse(_node: TunnelNode, request: TunnelReply) -> None:
        request.refuse(
            "inference-service-replica-not-routable",
            "Inference service replica replica-a is not routable on this inference node",
        )

    node.script = refuse
    try:
        await registry.register(connection)
        await registry.replace_routes(
            connection,
            pb.InferenceGatewayRouteSet(
                route_set_revision=1,
                routes=[
                    pb.InferenceGatewayRoute(
                        inference_service_id="service-a",
                        inference_service_replica_id="replica-a",
                        api_family_upstreams=openai_upstreams(),
                    )
                ],
            ),
        )
        with pytest.raises(RuntimeError) as refused:
            await registry.request_for_inference_service(
                inference_service_id="service-a", upstream=ENGINE_UPSTREAM, method="POST",
                path="/v1/chat/completions",
                headers=[], body=b"{}",
            )
        assert "(inference-service-replica-not-routable)" in str(refused.value)
        assert "not routable on this inference node" in str(refused.value)
        # The failure carries the replica it was sent to and the route set it was
        # routable in, for the error report.
        assert isinstance(refused.value, ReplicaRequestFailed)
        assert refused.value.involved_object_ids() == {
            "inference_node_id": "node-a",
            "inference_service_id": "service-a",
            "inference_service_replica_id": "replica-a",
        }
        assert refused.value.routing_context()["route_set_revision"] == "1"
        assert connection.pending == {}
    finally:
        await node.aclose()
        await registry.aclose()


async def test_route_changes_name_each_replica_that_entered_or_left_the_routable_set() -> None:
    """The history a report's timeline carries: which replica became routable or stopped
    being routable, with the route set revision or the session end that caused it."""
    registry = InferenceTunnelRegistry()
    connection = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    await registry.register(connection)

    def route(replica_id: str) -> pb.InferenceGatewayRoute:
        return pb.InferenceGatewayRoute(
            inference_service_id="service-a",
            inference_service_replica_id=replica_id,
            routing_model_id="qwen",
            api_family_upstreams=openai_upstreams(),
        )

    await registry.replace_routes(
        connection,
        pb.InferenceGatewayRouteSet(route_set_revision=1, routes=[route("replica-a"), route("replica-b")]),
    )
    await registry.replace_routes(
        connection, pb.InferenceGatewayRouteSet(route_set_revision=2, routes=[route("replica-a")])
    )
    await registry.unregister(connection)

    summaries = [change.summary for change in registry.route_changes.recent()]
    assert summaries[0].startswith(
        "Accepted route set revision 1 of inference node node-a (session session-a): "
        "2 routable replica(s), 2 added, 0 removed"
    )
    assert any(
        summary.startswith("Replica replica-b of inference service service-a (model qwen) became routable with route set revision 1")
        for summary in summaries
    )
    assert any(
        summary.startswith("Replica replica-b of inference service service-a (model qwen) stopped being routable with route set revision 2")
        and "no longer announces it" in summary
        for summary in summaries
    )
    assert summaries[-1].startswith(
        "Replica replica-a of inference service service-a (model qwen) stopped being routable: "
        "the inference API tunnel session session-a of inference node node-a ended"
    )
    assert all(change.source == "api-gateway-route" for change in registry.route_changes.recent())
    await registry.aclose()


def _route_set_with_name(
    revision: int, *, inference_service_id: str, inference_service_replica_id: str,
    routing_model_id: str,
) -> pb.InferenceGatewayRouteSet:
    return pb.InferenceGatewayRouteSet(
        route_set_revision=revision,
        routes=[
            pb.InferenceGatewayRoute(
                inference_service_id=inference_service_id,
                inference_service_replica_id=inference_service_replica_id,
                routing_model_id=routing_model_id,
                api_family_upstreams=openai_upstreams(),
            )
        ],
    )


async def test_a_model_name_served_by_several_inference_services_reaches_all_of_them() -> None:
    """The name is a routing label, so several services may carry one and none is preferred.

    Sixty draws over two equally routable services would miss one of them with probability
    2**-60; the point of the assertion is that selection has no hidden favourite, such as the
    service that was deployed first or the node that reconnects fastest.
    """
    registry = InferenceTunnelRegistry()
    first_node = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    second_node = ConnectedInferenceNode(inference_node_id="node-b", session_id="session-b")
    await registry.register(first_node)
    await registry.register(second_node)
    await registry.replace_routes(
        first_node,
        _route_set_with_name(
            1,
            inference_service_id="service-a",
            inference_service_replica_id="replica-a",
            routing_model_id="llama-3.1-8b",
        ),
    )
    await registry.replace_routes(
        second_node,
        _route_set_with_name(
            1,
            inference_service_id="service-b",
            inference_service_replica_id="replica-b",
            routing_model_id="llama-3.1-8b",
        ),
    )

    chosen = {
        (await registry.select_routable_replica_of_model("llama-3.1-8b", _ANY_REQUEST)).route.inference_service_id
        for _ in range(60)
    }

    assert chosen == {"service-a", "service-b"}
    assert registry.advertised_routing_model_ids() == ("llama-3.1-8b",)


async def test_a_request_routed_by_model_name_carries_the_clients_own_body() -> None:
    node = TunnelNode()
    await node.serve()
    registry = InferenceTunnelRegistry()
    connection = node.connection()
    try:
        await registry.register(connection)
        await registry.replace_routes(
            connection,
            _route_set_with_name(
                1,
                inference_service_id="service-a",
                inference_service_replica_id="replica-a",
                routing_model_id="llama-3.1-8b",
            ),
        )
        sent = b'{"model":"llama-3.1-8b","messages":[]}'

        request_task = asyncio.create_task(
            registry.request_for_routing_model_id(
                routing_model_id="llama-3.1-8b",
                method="POST",
                path="/v1/chat/completions",
                headers=[("content-type", b"application/json")],
                body=sent,
            )
        )
        request = await node.next_request()
        assert request.path == "/inference-node/v1/tunnel/replicas/replica-a/engine/8080/v1/chat/completions"
        assert request.body == sent

        request.respond_start(200)
        _route, response_head, response_body = await request_task
        await request.respond_body(b"{}")
        await request.respond_end()
        assert response_head.status_code == 200
        assert b"".join([chunk async for chunk in response_body]) == b"{}"
    finally:
        await node.aclose()
        await registry.aclose()


async def test_a_service_with_no_model_name_is_routed_by_id_only() -> None:
    """Blank and absent are the same thing: no name to match, so no name is advertised.

    A deploy profile with no model name is common, and inventing one -- least of all the
    deploy profile path -- would advertise a template as if it were a model.
    """
    registry = InferenceTunnelRegistry()
    connection = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    await registry.register(connection)
    for blank in ("", "   "):
        await registry.replace_routes(
            connection,
            _route_set_with_name(
                2 if blank == "" else 3,
                inference_service_id="service-a",
                inference_service_replica_id="replica-a",
                routing_model_id=blank,
            ),
        )
        assert registry.advertised_routing_model_ids() == ()
        with pytest.raises(LookupError, match="No routable inference service replica serves"):
            await registry.select_routable_replica_of_model("anything", _ANY_REQUEST)
        # Still reachable, because it has an inference service id.
        route, _connection = await registry.select_routable_replica_of_service(
            "service-a", _ANY_REQUEST
        )
        assert route.inference_service_replica_id == "replica-a"


async def test_the_refusal_names_the_requested_model_and_lists_the_served_ones() -> None:
    """The usual cause is a name that does not match, so the refusal shows the names that do."""
    registry = InferenceTunnelRegistry()
    connection = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    await registry.register(connection)
    await registry.replace_routes(
        connection,
        _route_set_with_name(
            1,
            inference_service_id="service-a",
            inference_service_replica_id="replica-a",
            routing_model_id="served-a",
        ),
    )

    with pytest.raises(LookupError) as captured:
        await registry.select_routable_replica_of_model("qwen-72b", _ANY_REQUEST)

    message = str(captured.value)
    assert "'qwen-72b'" in message
    assert "Models currently served: served-a" in message


async def test_a_route_set_that_withdraws_a_model_name_withdraws_it_from_routing() -> None:
    """A replica that stops advertising its name must stop receiving requests for it.

    The route set is a complete replacement each time, and the name index has to follow it:
    a stale entry would keep sending traffic to a replica that no longer serves the name.
    """
    registry = InferenceTunnelRegistry()
    connection = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    await registry.register(connection)
    await registry.replace_routes(
        connection,
        _route_set_with_name(
            1,
            inference_service_id="service-a",
            inference_service_replica_id="replica-a",
            routing_model_id="llama-3.1-8b",
        ),
    )
    assert registry.advertised_routing_model_ids() == ("llama-3.1-8b",)

    await registry.replace_routes(
        connection,
        _route_set_with_name(
            2,
            inference_service_id="service-a",
            inference_service_replica_id="replica-a",
            routing_model_id="",
        ),
    )

    assert registry.advertised_routing_model_ids() == ()
    with pytest.raises(LookupError, match="No routable inference service replica serves"):
        await registry.select_routable_replica_of_model("llama-3.1-8b", _ANY_REQUEST)


async def test_an_ended_tunnel_removes_its_model_names_from_routing() -> None:
    registry = InferenceTunnelRegistry()
    connection = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    await registry.register(connection)
    await registry.replace_routes(
        connection,
        _route_set_with_name(
            1,
            inference_service_id="service-a",
            inference_service_replica_id="replica-a",
            routing_model_id="llama-3.1-8b",
        ),
    )

    await registry.unregister(connection)

    assert registry.advertised_routing_model_ids() == ()


async def _serve_one_route(
    node: TunnelNode, registry: InferenceTunnelRegistry, route: pb.InferenceGatewayRoute
) -> ConnectedInferenceNode:
    connection = node.connection()
    await registry.register(connection)
    await registry.replace_routes(
        connection, pb.InferenceGatewayRouteSet(route_set_revision=1, routes=[route])
    )
    return connection


async def test_a_clients_tunnel_headers_never_reach_the_node() -> None:
    """The x-onprem-ai-* headers are the tunnel's own: a client could otherwise move the
    request's deadline or pose as another inference node. They are removed whatever their
    case, and the gateway's own values are the only ones the node sees."""
    node = TunnelNode()
    await node.serve()
    registry = InferenceTunnelRegistry()
    try:
        await _serve_one_route(
            node,
            registry,
            pb.InferenceGatewayRoute(
                inference_service_id="service-a",
                inference_service_replica_id="replica-a",
                api_family_upstreams=openai_upstreams(),
            ),
        )
        request_task = asyncio.create_task(
            registry.request_for_inference_service(
                inference_service_id="service-a",
                upstream=ENGINE_UPSTREAM,
                method="POST",
                path="/v1/chat/completions",
                headers=[
                    ("content-type", b"application/json"),
                    ("X-Onprem-Ai-Request-Deadline", b"2999-01-01T00:00:00Z"),
                    ("x-onprem-ai-foo", b"___probe___"),
                    ("X-ONPREM-AI-INFERENCE-NODE-ID", b"___probe___"),
                ],
                body=b"{}",
            )
        )
        request = await node.next_request()
        assert "x-onprem-ai-foo" not in request.headers
        assert request.headers["x-onprem-ai-request-deadline"] != "2999-01-01T00:00:00Z"
        assert request.headers["x-onprem-ai-inference-node-id"] == "node-a"
        assert request.headers["content-type"] == "application/json"

        request.respond_start(200)
        _selected, _head, response_body = await request_task
        await request.respond_end()
        assert b"".join([chunk async for chunk in response_body]) == b""
    finally:
        await node.aclose()
        await registry.aclose()


async def test_a_request_for_one_replica_reaches_that_replica_at_the_named_port() -> None:
    node = TunnelNode()
    await node.serve()
    registry = InferenceTunnelRegistry()
    try:
        await _serve_one_route(
            node,
            registry,
            pb.InferenceGatewayRoute(
                inference_service_id="service-a",
                inference_service_replica_id="replica-a",
                api_family_upstreams=openai_upstreams(),
            ),
        )
        request_task = asyncio.create_task(
            registry.request_for_inference_service_replica(
                inference_service_replica_id="replica-a",
                upstream=GatewayUpstream(container="parser", port=9000),
                method="GET",
                path="/metrics",
                headers=[],
                body=b"",
            )
        )
        request = await node.next_request()
        assert request.path == "/inference-node/v1/tunnel/replicas/replica-a/parser/9000/metrics"

        request.respond_start(200, "text/plain")
        selected, response_head, response_body = await request_task
        await request.respond_body(b"up 1")
        await request.respond_end()
        assert selected.route.inference_service_replica_id == "replica-a"
        assert selected.replica_selection == ReplicaSelectionMethod.DIRECT
        assert response_head.status_code == 200
        assert b"".join([chunk async for chunk in response_body]) == b"up 1"
    finally:
        await node.aclose()
        await registry.aclose()


async def test_a_request_for_a_replica_that_is_not_routable_names_the_replica() -> None:
    registry = InferenceTunnelRegistry()
    with pytest.raises(LookupError, match="replica-missing is not routable"):
        await registry.request_for_inference_service_replica(
            inference_service_replica_id="replica-missing",
            upstream=ENGINE_UPSTREAM,
            method="GET",
            path="/health",
            headers=[],
            body=b"",
        )


async def test_a_route_advertised_with_no_port_is_refused_with_the_reason() -> None:
    """A replica a node advertised without any port for client requests is refused in
    the route set with the reason, so it is never selected (and never sent to)."""
    registry = InferenceTunnelRegistry()
    connection = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    await registry.register(connection)
    result = await registry.replace_routes(
        connection,
        pb.InferenceGatewayRouteSet(
            route_set_revision=1,
            routes=[
                pb.InferenceGatewayRoute(
                    inference_service_id="service-a",
                    inference_service_replica_id="replica-a",
                    routing_model_id="llama-3.1-8b",
                )
            ],
        ),
    )
    (refused,) = result.routes
    assert refused.phase == management_pb.INFERENCE_GATEWAY_ROUTE_PHASE_FAILED
    assert "replica-a names no port for client requests" in refused.message
    with pytest.raises(LookupError, match="No routable inference service replica serves model"):
        await registry.request_for_routing_model_id(
            routing_model_id="llama-3.1-8b",
            method="POST",
            path="/v1/chat/completions",
            headers=[],
            body=b"{}",
        )
    await registry.aclose()


async def test_a_request_by_model_name_goes_to_the_port_of_its_api_family() -> None:
    """A replica answering OpenAI and Anthropic on different ports receives each family's
    request on its own port; with no family named, on its main (OpenAI) port."""
    node = TunnelNode()
    await node.serve()
    registry = InferenceTunnelRegistry()
    try:
        await _serve_one_route(
            node,
            registry,
            pb.InferenceGatewayRoute(
                inference_service_id="service-a",
                inference_service_replica_id="replica-a",
                routing_model_id="llama-3.1-8b",
                api_family_upstreams=[
                    *openai_upstreams(),
                    management_pb.ApiFamilyUpstream(
                        api_protocol=management_pb.API_PROTOCOL_ANTHROPIC,
                        gateway_upstream=management_pb.GatewayUpstream(
                            container="messages", port=8081
                        ),
                    ),
                ],
            ),
        )
        for api_protocol, expected in (
            ("API_PROTOCOL_ANTHROPIC", "messages/8081"),
            ("API_PROTOCOL_OPENAI", "engine/8080"),
            (None, "engine/8080"),
        ):
            request_task = asyncio.create_task(
                registry.request_for_routing_model_id(
                    routing_model_id="llama-3.1-8b",
                    method="POST",
                    path="/v1/messages",
                    headers=[],
                    body=b"{}",
                    api_protocol=api_protocol,
                )
            )
            request = await node.next_request()
            assert request.path == f"/inference-node/v1/tunnel/replicas/replica-a/{expected}/v1/messages"
            request.respond_start(200)
            _selected, _head, response_body = await request_task
            await request.respond_end()
            assert b"".join([chunk async for chunk in response_body]) == b""
    finally:
        await node.aclose()
        await registry.aclose()


def test_the_main_upstream_prefers_openai_then_anthropic_then_the_first_passthrough_path_prefix() -> None:
    parser = GatewayUpstream(container="parser", port=9000)
    messages = GatewayUpstream(container="messages", port=8081)
    base = {
        "inference_node_id": "node-a",
        "inference_gateway_session_id": "session-a",
        "inference_service_id": "service-a",
        "inference_service_replica_id": "replica-a",
    }
    assert GatewayRoute(**base).main_upstream() is None
    assert (
        GatewayRoute(**base, gateway_path_prefixes=(("/m/parse", "/", parser),)).main_upstream()
        == parser
    )
    assert (
        GatewayRoute(
            **base,
            gateway_path_prefixes=(("/m/parse", "/", parser),),
            api_family_upstreams=(("API_PROTOCOL_ANTHROPIC", messages),),
        ).main_upstream()
        == messages
    )
    both = GatewayRoute(
        **base,
        api_family_upstreams=(("API_PROTOCOL_ANTHROPIC", messages), ("API_PROTOCOL_OPENAI", ENGINE_UPSTREAM)),
    )
    assert both.main_upstream() == ENGINE_UPSTREAM
    assert both.upstream_of_family("API_PROTOCOL_ANTHROPIC") == messages
    assert ENGINE_UPSTREAM.path_segment() == "engine/8080"


async def test_a_container_port_the_replica_does_not_answer_is_no_such_route() -> None:
    """The node refuses a port the replica's profile names for nothing; the gateway reads
    that as a route it does not have (a 404 to the client, no error report), never as a
    failure."""
    from api_gateway.tunnel import NoSuchGatewayRoute

    node = TunnelNode()
    await node.serve()
    registry = InferenceTunnelRegistry()
    try:
        await _serve_one_route(
            node,
            registry,
            pb.InferenceGatewayRoute(
                inference_service_id="service-a",
                inference_service_replica_id="replica-a",
                api_family_upstreams=openai_upstreams(),
            ),
        )
        request_task = asyncio.create_task(
            registry.request_for_inference_service_replica(
                inference_service_replica_id="replica-a",
                upstream=GatewayUpstream(container="engine", port=9999),
                method="GET",
                path="/v1/models",
                headers=[],
                body=b"",
            )
        )
        request = await node.next_request()
        request.respond_start(
            404,
            "text/plain",
            headers=[("x-onprem-ai-tunnel-refusal", "gateway-upstream-unknown")],
        )
        await request.respond_body(b"engine/9999 is not a port the API gateway reaches on it")
        await request.respond_end()
        with pytest.raises(NoSuchGatewayRoute) as raised:
            await request_task
        assert "The API gateway has no route to engine/9999" in str(raised.value)
        assert "engine/9999 is not a port the API gateway reaches on it" in str(raised.value)
    finally:
        await node.aclose()
        await registry.aclose()
