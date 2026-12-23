"""What the HTTP tests' stand-ins for the route table share.

Each test file's fake registry answers routes its own way (``_route_for``) and records
what it forwards (``forward``); this mixin adds the route table's selection interface on
top: the routability check, selection with the request the endpoint picker would read,
and the forwarding calls that take a selection. The selection a fake makes is always
``random``: these tests are about the HTTP paths, and the endpoint picker's choices are
pinned in ``test_endpoint_picker.py``.
"""

from __future__ import annotations

from collections.abc import AsyncIterator, Callable
from typing import Any

from api_gateway.gateway_metrics import GatewayMetrics, ReplicaSelectionMethod
from api_gateway.tunnel import (
    GatewayRoute,
    GatewayUpstream,
    RoutingRequest,
    SelectedReplica,
    TunnelHttpResponseHead,
)


class FakeSelection:
    """Selection for a fake registry that defines ``_route_for(name) -> GatewayRoute``
    (raising ``LookupError`` for a name it does not serve) and ``forward``."""

    #: Every request the endpoint picker would have read: (routing model id, request).
    selections: list[tuple[str, RoutingRequest]]
    #: The upstream each forwarded request went to, as the registry would resolve it:
    #: the one the caller named, else the API family's, else the route's main API.
    upstreams: list[GatewayUpstream | None]

    def _route_for(self, routing_model_id: str) -> GatewayRoute:  # pragma: no cover
        raise NotImplementedError

    async def forward(
        self, route: GatewayRoute, connection: Any, **kwargs: Any
    ) -> tuple[TunnelHttpResponseHead, AsyncIterator[bytes]]:  # pragma: no cover
        raise NotImplementedError

    def is_known_model_name(self, routing_model_id: str) -> bool:
        return self.model_unknown_reason(routing_model_id) is None

    def model_unknown_reason(self, routing_model_id: str) -> str | None:
        """Like the registry: a name with no route that nobody deployed has no route at
        all. These fakes deploy exactly what they route, plus ``deployed_but_down``."""
        if self.model_not_routable_reason(routing_model_id) is None:
            return None
        if routing_model_id in getattr(self, "deployed_but_down", ()):
            return None
        return f"The API gateway has no route for model {routing_model_id!r}"

    def model_not_routable_reason(self, routing_model_id: str) -> str | None:
        try:
            self._route_for(routing_model_id)
        except LookupError as error:
            return str(error)
        return None

    async def select_routable_replica_of_model(
        self, routing_model_id: str, request: RoutingRequest
    ) -> SelectedReplica:
        if not hasattr(self, "selections"):
            self.selections = []
        self.selections.append((routing_model_id, request))
        return SelectedReplica(
            route=self._route_for(routing_model_id),
            connection=None,  # type: ignore[arg-type]
            replica_selection=ReplicaSelectionMethod.RANDOM,
        )

    async def forward_selected(
        self, selected: SelectedReplica, *, upstream: GatewayUpstream | None = None, **kwargs: Any
    ) -> tuple[TunnelHttpResponseHead, AsyncIterator[bytes]]:
        if not hasattr(self, "upstreams"):
            self.upstreams = []
        self.upstreams.append(upstream if upstream is not None else selected.route.main_upstream())
        return await self.forward(selected.route, selected.connection, **kwargs)

    async def request_for_routing_model_id(
        self,
        *,
        routing_model_id: str,
        method: str,
        path: str,
        headers: list[tuple[str, bytes]],
        body: bytes,
        api_protocol: str | None = None,
        upstream_of: Callable[[GatewayRoute], GatewayUpstream | None] | None = None,
    ) -> tuple[SelectedReplica, TunnelHttpResponseHead, AsyncIterator[bytes]]:
        selected = await self.select_routable_replica_of_model(
            routing_model_id,
            RoutingRequest(method=method, path=path, headers=tuple(headers), body=body),
        )
        if upstream_of is not None:
            upstream = upstream_of(selected.route)
        elif api_protocol is not None:
            upstream = selected.route.upstream_of_family(api_protocol)
        else:
            upstream = None
        response_head, response_body = await self.forward_selected(
            selected, method=method, path=path, headers=headers, body=body, upstream=upstream
        )
        # A test that sets attempts_for_next stands in for the registry's retries.
        selected.attempts = getattr(self, "attempts_for_next", ())
        return selected, response_head, response_body


def selected(route: GatewayRoute) -> SelectedReplica:
    """A selection of ``route`` made at random, for a fake that answers whole requests."""
    return SelectedReplica(
        route=route,
        connection=None,  # type: ignore[arg-type]
        replica_selection=ReplicaSelectionMethod.RANDOM,
    )


def samples_of(metrics: GatewayMetrics, counter: str) -> list[tuple[dict[str, str], float]]:
    """Every sample of one counter: its labels and its value."""
    return [
        (sample.labels, sample.value)
        for family in metrics._registry.collect()
        for sample in family.samples
        if sample.name == counter
    ]
