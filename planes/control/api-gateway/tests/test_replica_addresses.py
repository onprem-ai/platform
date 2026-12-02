"""Replica addresses: each routable replica answers HTTP at its own loopback address,
through the inference API tunnel, and the endpoints file lists exactly the routable
replicas."""

from __future__ import annotations

import asyncio
import json

import httpx
from tunnel_support import ENGINE_PATH_SEGMENT, TunnelNode, openai_upstreams

from api_gateway.replica_addresses import REPLICA_ADDRESS_PORT, ReplicaAddressServer
from api_gateway.tunnel import InferenceTunnelRegistry
from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb


def _route_set(revision: int, *replicas: str) -> pb.InferenceGatewayRouteSet:
    return pb.InferenceGatewayRouteSet(
        route_set_revision=revision,
        routes=[
            pb.InferenceGatewayRoute(
                inference_service_id="service-a",
                inference_service_replica_id=replica,
                routing_model_id="___probe___-model",
                api_family_upstreams=openai_upstreams(),
            )
            for replica in replicas
        ],
    )


class _Following:
    """The address server running, with a way to wait until it caught up."""

    def __init__(self, registry: InferenceTunnelRegistry, endpoints_file) -> None:  # type: ignore[no-untyped-def]
        self.server = ReplicaAddressServer(
            registry=registry, book=registry.replica_addresses, endpoints_file=endpoints_file
        )
        self.endpoints_file = endpoints_file
        self._book = registry.replica_addresses
        self.task = asyncio.create_task(self.server.run())

    async def caught_up(self) -> dict:
        """The endpoints file once it lists exactly the address book, re-checked after
        every reconciliation the server finishes."""

        def written_as_wanted() -> bool:
            if not self.endpoints_file.exists():
                return False
            written = json.loads(self.endpoints_file.read_text())
            listed = {(e["name"], e["address"]) for e in written["endpoints"]}
            wanted = {
                (entry.inference_service_replica_id, entry.address)
                for entry in self._book.all()
            }
            return listed == wanted

        async with self.server.reconciled:
            await self.server.reconciled.wait_for(written_as_wanted)
        return json.loads(self.endpoints_file.read_text())

    async def stop(self) -> None:
        self.task.cancel()
        await asyncio.gather(self.task, return_exceptions=True)


async def test_a_replica_address_reaches_the_replica_through_its_tunnel(tmp_path) -> None:
    node = TunnelNode()
    await node.serve()
    registry = InferenceTunnelRegistry()
    connection = node.connection()
    await registry.register(connection)
    following = _Following(registry, tmp_path / "endpoints.json")
    try:
        await registry.replace_routes(connection, _route_set(1, "replica-a"))
        endpoints = await following.caught_up()
        (endpoint,) = endpoints["endpoints"]
        assert endpoint["name"] == "replica-a"
        assert endpoint["port"] == str(REPLICA_ADDRESS_PORT)
        assert endpoint["labels"] == {
            "routing_model_id": "___probe___-model",
            "inference_service_id": "service-a",
        }
        assert endpoint["address"].startswith("127.77.")

        async with httpx.AsyncClient() as client:
            asking = asyncio.create_task(
                client.get(f"http://{endpoint['address']}:{REPLICA_ADDRESS_PORT}/metrics")
            )
            request = await node.next_request()
            assert request.path == f"/inference-node/v1/tunnel/replicas/replica-a/{ENGINE_PATH_SEGMENT}/metrics"
            request.respond_start(200, "text/plain")
            await request.respond_body(b"vllm:num_requests_waiting 0\n")
            await request.respond_end()
            response = await asyncio.wait_for(asking, 10)
        assert response.status_code == 200
        assert response.text == "vllm:num_requests_waiting 0\n"
        # The gateway's own read: nothing about it counts as a client request.
        assert connection.pending == {}
    finally:
        await following.stop()
        await node.aclose()
        await registry.aclose()


async def test_a_replica_that_leaves_leaves_the_file_and_its_address_stops_answering(
    tmp_path,
) -> None:
    registry = InferenceTunnelRegistry()
    node = TunnelNode()
    await node.serve()
    connection = node.connection()
    await registry.register(connection)
    following = _Following(registry, tmp_path / "endpoints.json")
    try:
        await registry.replace_routes(connection, _route_set(1, "replica-a", "replica-b"))
        endpoints = await following.caught_up()
        addresses = {entry["name"]: entry["address"] for entry in endpoints["endpoints"]}
        assert set(addresses) == {"replica-a", "replica-b"}

        await registry.replace_routes(connection, _route_set(2, "replica-b"))
        endpoints = await following.caught_up()
        # The replica that stays keeps its address.
        assert [(e["name"], e["address"]) for e in endpoints["endpoints"]] == [
            ("replica-b", addresses["replica-b"])
        ]
        async with httpx.AsyncClient() as client:
            try:
                await client.get(f"http://{addresses['replica-a']}:{REPLICA_ADDRESS_PORT}/metrics")
                answered = True
            except httpx.ConnectError:
                answered = False
        assert not answered

        await registry.unregister(connection)
        endpoints = await following.caught_up()
        assert endpoints == {"endpoints": []}
    finally:
        await following.stop()
        await node.aclose()
        await registry.aclose()
