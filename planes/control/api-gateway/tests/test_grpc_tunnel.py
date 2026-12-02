import asyncio

from tunnel_support import (
    ENGINE_PATH_SEGMENT,
    ENGINE_UPSTREAM,
    TestRoot,
    TunnelNode,
    connect_inference,
    desired_replica,
    node_channel,
    openai_upstreams,
    serve_tunnel,
    tunnel_security,
)

from api_gateway.tunnel import InferenceTunnelRegistry
from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb
from onprem_ai.platform.v1 import inference_management_pb2 as management_pb


async def test_outbound_node_stream_registers_and_carries_an_http_round_trip() -> None:
    registry = InferenceTunnelRegistry()
    root = TestRoot()
    node = root.inference_node_identity()
    server, port = await serve_tunnel(
        registry,
        tunnel_security(node, desired_replicas={"replica-a": desired_replica(node, "service-a")}),
    )
    node_server = TunnelNode()
    await node_server.serve()
    channel = node_channel(port)
    call = connect_inference(channel, node, transport_endpoint=node_server.address)
    try:
        await call.write(
            pb.NodeTunnelMessage(
                hello=pb.TunnelHello(
                    inference_node_id=str(node.inference_node_id),
                    lifecycle_manager_version="test",
                )
            )
        )
        welcome = await call.read()
        assert welcome.welcome.inference_gateway_session_id

        await call.write(
            pb.NodeTunnelMessage(
                route_set=pb.InferenceGatewayRouteSet(
                    route_set_revision=1,
                    routes=[
                        pb.InferenceGatewayRoute(
                            inference_service_id="service-a",
                            inference_service_replica_id="replica-a",
                            api_family_upstreams=openai_upstreams(),
                        )
                    ],
                )
            )
        )
        result = await call.read()
        assert (
            result.route_set_result.routes[0].phase
            == management_pb.INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE
        )

        # The tunnel call named its transport endpoint: the request goes there.
        request_task = asyncio.create_task(
            registry.request_for_inference_service(
                inference_service_id="service-a",
                upstream=ENGINE_UPSTREAM,
                method="POST",
                path="/v1/chat/completions",
                headers=[("content-type", b"application/json")],
                body=b'{"stream":true}',
            )
        )
        request = await node_server.next_request()
        assert request.path == f"/inference-node/v1/tunnel/replicas/replica-a/{ENGINE_PATH_SEGMENT}/v1/chat/completions"
        assert request.body == b'{"stream":true}'
        request.respond_start(200, "text/event-stream")
        _route, response_head, response_stream = await request_task
        await request.respond_body(b"data: one\n\n")
        await request.respond_body(b"data: two\n\n")
        await request.respond_end()
        assert response_head.status_code == 200
        assert b"".join([chunk async for chunk in response_stream]) == (
            b"data: one\n\ndata: two\n\n"
        )
    finally:
        await call.done_writing()
        call.cancel()
        await channel.close()
        await server.stop(grace=0)
        await node_server.aclose()
        await registry.aclose()
