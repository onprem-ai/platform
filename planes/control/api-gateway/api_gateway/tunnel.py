"""Inference API tunnel registry and asynchronous gRPC service."""

from __future__ import annotations

import asyncio
import contextlib
import logging
import random
import time
import uuid
from collections import defaultdict
from collections.abc import AsyncIterator, Awaitable, Callable
from datetime import UTC, datetime, timedelta
from typing import NoReturn

import grpc
import httpx
from grpc import aio
from pydantic import BaseModel, ConfigDict

from api_gateway.endpoint_picker import EndpointPicker, PickerDecision, ServedReport
from api_gateway.gateway_metrics import (
    GatewayMetrics,
    ReplicaSelectionMethod,
    TunnelSessionEndReason,
)
from api_gateway.grpc_transport import MAX_MESSAGE_BYTES
from api_gateway.inference_node_authentication import (
    INFERENCE_GATEWAY_ROUTE_NOT_DESIRED_CODE,
    INFERENCE_NODE_MEMBERSHIP_UNAVAILABLE_CODE,
    InferenceApiTunnelSecurity,
    PresentedCertificate,
    TunnelRefusal,
    forwarded_client_address,
    presented_certificate,
    reached_another_api_gateway,
    tunnel_refusal_status,
)
from api_gateway.outbound_http import AsyncHttpClient, internal_service_http_client
from api_gateway.replica_addresses import ReplicaAddressBook
from api_gateway.replica_retries import ReplicaRetrySettingsSource, never_took_the_request
from api_gateway.request_timing import REQUEST_SLOT_WAIT_SECONDS, REQUEST_TIMEOUT_SECONDS
from api_gateway.route_changes import RouteChangeHistory
from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb
from onprem_ai.platform.v1 import inference_api_tunnel_pb2_grpc as pb_grpc
from onprem_ai.platform.v1 import inference_management_pb2 as management_pb

logger = logging.getLogger("uvicorn.error")

#: The random choice among candidates when no endpoint picker decides: one generator
#: for the process, so tests can seed it.
_random = random.Random()


async def _abort_with_refusal(context: aio.ServicerContext, refusal: TunnelRefusal) -> NoReturn:
    """End the call with a refusal's rich status (contracts/management.md, "Refusals"):
    ``abort`` with its trailing ``grpc-status-details-bin``, which is what grpcio's
    ``abort_with_status`` does, spelled with the method the typed context declares."""
    rich_status = tunnel_refusal_status(refusal)
    await context.abort(rich_status.code, rich_status.details, rich_status.trailing_metadata)
    raise AssertionError("context.abort returned")  # pragma: no cover - abort raises

MAX_REQUEST_BYTES = 16 * 1024 * 1024
MAX_RESPONSE_BYTES = 64 * 1024 * 1024
#: Requests one inference API tunnel session carries at once. This is not admission: an
#: engine already bounds what it runs at once (vLLM's ``--max-num-seqs``, SGLang's
#: ``--max-running-requests``) and queues the rest, and a per-node count near what the
#: engines run throttled every model on the node to a quarter of what its engine could
#: run. Admission by the size of the work, per model, belongs where the KV cache pool is
#: known. The bound is the tunnel connection's own limit: it stays below the streams the
#: node's HTTP/2 server takes on one connection (``TunnelMaxConcurrentStreams``, 2048, in
#: contracts/transport/go/tunnel.go), so the control stream and byte streams always find
#: one, and a request beyond it is refused at once with a retry hint
#: (``RequestSlotsExhausted``) instead of waiting unseen in the transport endpoint for a
#: stream until its first-token deadline. The value travels to the node in the welcome,
#: and the node applies the same bound.
MAX_CONCURRENT_REQUESTS = 2000

#: How often the gateway sends a ``TunnelHeartbeat`` on every open session, starting once
#: the welcome is sent, whatever else flows. Liveness is carried by messages because the
#: node's TLS connection ends at the control plane's edge proxy: HTTP/2 PING frames do
#: not cross it, ordinary messages do. The inference node sends its own at the same
#: interval.
HEARTBEAT_INTERVAL_SECONDS = 3.0

#: How many heartbeat intervals may pass with no message of any kind from the inference
#: node before the gateway treats it as gone and ends the session as a lost connection.
HEARTBEAT_MISSES_BEFORE_DEAD = 3


# The inference API tunnel's requests (contracts/inference-node-transport.md, "Inference
# API tunnel"): each request to a replica goes to the request listener of the control
# plane's transport endpoint that carries the node's connection, which sends it as one
# HTTP/2 stream on that connection; the node forwards it to the replica's engine.

#: The path of a request to a replica: this prefix, the replica's id, the engine path.
TUNNEL_REQUEST_PATH_PREFIX = "/inference-node/v1/tunnel/replicas/"
#: The inference node whose tunnel carries the request.
TUNNEL_NODE_HEADER = "x-onprem-ai-inference-node-id"
#: When the node stops the engine request (RFC 3339).
TUNNEL_DEADLINE_HEADER = "x-onprem-ai-request-deadline"
#: Every header of the tunnel and of this gateway's answers starts with it; a client's
#: request header with it is removed before the request is sent to a node.
TUNNEL_HEADER_PREFIX = "x-onprem-ai-"
#: Set on an answer the node or the endpoint refused, naming why (a tunnel error code);
#: the body carries the reason.
TUNNEL_REFUSAL_HEADER = "x-onprem-ai-tunnel-refusal"
#: The inference node's refusals of a container port the replica does not answer
#: requests on: the request named a route the gateway does not have, never a failure.
NO_SUCH_PORT_REFUSALS = frozenset({"gateway-upstream-unknown", "gateway-upstream-not-http"})


class NoSuchGatewayRoute(LookupError):
    """A request named a route this API gateway does not have: a model name nobody
    deployed, or a container port a replica does not answer requests on. The client's
    to correct (404), not a failure of an engine or of the gateway."""


class ReplicaAttempt(BaseModel):
    """One replica a request was sent to, and why it did not answer it."""

    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)

    inference_service_replica_id: str
    # The inference node's refusal code, or the failure's class when the node gave none.
    outcome: str


class ReplicaRequestFailed(RuntimeError):
    """A request sent to one replica failed before its response head arrived: the
    tunnel session ended, the request timed out, the transport failed, or the inference
    node refused it.

    Carries the replica the request was sent to, so the failure's error report names
    the inference node, the inference service and the replica, and the route set
    revision the replica was routable in, not only the address the node used.
    """

    def __init__(
        self,
        message: str,
        *,
        route: GatewayRoute,
        route_set_revision: int,
        refusal_code: str | None = None,
    ) -> None:
        super().__init__(message)
        self.route = route
        self.route_set_revision = route_set_revision
        # The inference node's refusal code when the node refused the request; None for
        # a failure of the transport or the session.
        self.refusal_code = refusal_code
        # Every attempt of the request, this one included, when it was sent to more than
        # one replica; empty for one attempt.
        self.attempts: tuple[ReplicaAttempt, ...] = ()

    def with_attempts(self, attempts: list[ReplicaAttempt]) -> ReplicaRequestFailed:
        """This failure, naming every attempt of the request when there was more than
        one, in its message and for its error report."""
        if len(attempts) > 1:
            self.attempts = tuple(attempts)
            self.args = (
                f"{self.args[0]} (attempts: "
                + ", ".join(f"replica {a.inference_service_replica_id}: {a.outcome}" for a in attempts)
                + ")",
            )
        return self

    def involved_object_ids(self) -> dict[str, str]:
        """The ids of what the failed request touched, as an error report names them."""
        involved = {
            "inference_node_id": self.route.inference_node_id,
            "inference_service_id": self.route.inference_service_id,
            "inference_service_replica_id": self.route.inference_service_replica_id,
        }
        if self.route.routing_model_id:
            involved["routing_model_id"] = self.route.routing_model_id
        return involved

    def routing_context(self) -> dict[str, str]:
        """The replica's routing state at the moment of the failure, as this API
        gateway saw it."""
        return {
            "route_set_revision": str(self.route_set_revision),
            "inference_gateway_session_id": self.route.inference_gateway_session_id,
            **(
                {
                    "attempts": ", ".join(
                        f"{attempt.inference_service_replica_id}={attempt.outcome}"
                        for attempt in self.attempts
                    )
                }
                if self.attempts
                else {}
            ),
        }


#: The tunnel call's metadata naming the endpoint's request listener (host:port).
TUNNEL_ENDPOINT_METADATA_KEY = "x-inference-node-transport-endpoint"

#: The HTTP/1 connection headers no hop passes on.
_HOP_HEADERS = frozenset(
    {"connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade", "te", "host"}
)


def tunnel_http_client() -> AsyncHttpClient:
    """The client the requests to inference nodes travel on: plain HTTP/1.1 to the
    transport endpoints on the compose network, one connection per request in flight. A
    request whose caller stops waiting closes its connection, which the endpoint answers by
    resetting the node's stream, and the engine request ends there. No limit on the
    connections: how many requests run at once is the engines' to bound.

    The transport endpoints are the control plane's own services, so the client
    comes from the one builder (api_gateway/outbound_http.py) and never uses
    the operator's proxy."""
    return internal_service_http_client(
        limits=httpx.Limits(max_connections=None, max_keepalive_connections=256),
        follow_redirects=False,
    )


class GatewayUpstream(BaseModel):
    """A port of one of a replica's containers that this gateway sends requests to,
    as the node advertised it with the route."""

    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)

    container: str
    port: int

    def path_segment(self) -> str:
        """The upstream as the tunnel request path names it: ``<container>/<port>``."""
        return f"{self.container}/{self.port}"


class GatewayRoute(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)

    inference_node_id: str
    inference_gateway_session_id: str
    inference_service_id: str
    inference_service_replica_id: str
    # The model name this replica answers to, as advertised by the node: empty when the
    # inference service has none and is reachable only by its inference service id.
    routing_model_id: str = ""
    # The API protocols this replica was advertised to speak, as contract enum names
    # (``API_PROTOCOL_OPENAI`` and friends). The advertisement is the node's claim, not a
    # measurement: the gateway decides translation against it, and an advertisement that
    # overstates what the engine accepts shows up as an engine-side rejection that reaches
    # the client verbatim rather than as a silent mismatch.
    protocols: tuple[str, ...] = ()
    # The replica's passthrough API path prefixes: (the prefix clients call under, the
    # prefix the engine receives in its place, the container and port that answer).
    # Empty for a replica without a passthrough API.
    gateway_path_prefixes: tuple[tuple[str, str, GatewayUpstream], ...] = ()
    # The container and port of each API family routed by the request's ``model``, by
    # contract enum name (``API_PROTOCOL_OPENAI``).
    api_family_upstreams: tuple[tuple[str, GatewayUpstream], ...] = ()

    def upstream_of_family(self, api_protocol: str) -> GatewayUpstream | None:
        """The container and port this replica answers ``api_protocol`` on, or None."""
        for family, upstream in self.api_family_upstreams:
            if family == api_protocol:
                return upstream
        return None

    def main_upstream(self) -> GatewayUpstream | None:
        """The replica's main API: OpenAI's, else Anthropic's, else the first
        passthrough path prefix's; None for a replica that advertised none."""
        for family in ("API_PROTOCOL_OPENAI", "API_PROTOCOL_ANTHROPIC"):
            upstream = self.upstream_of_family(family)
            if upstream is not None:
                return upstream
        if self.gateway_path_prefixes:
            return self.gateway_path_prefixes[0][2]
        return None


def path_segments(path: str) -> list[str]:
    """A path's segments, empty ones dropped: ``/a/b/`` is ``["a", "b"]``."""
    return [segment for segment in path.split("/") if segment]


class GatewayPathMatch(BaseModel):
    """A request path matched to a passthrough API: the prefix it matched, and the path
    the engine receives (the upstream prefix, then the rest)."""

    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)

    path_prefix: str
    engine_path: str
    # The container and port that answer the matched path; None from the bare path
    # match, set by the registry from the route that declared the prefix.
    upstream: GatewayUpstream | None = None


def match_gateway_path(
    path: str, path_prefix: str, upstream_path_prefix: str
) -> GatewayPathMatch | None:
    """The match of ``path`` (without its query) under ``path_prefix``, by whole path
    segments, or None: ``/ocr-prod/ocr/parse`` matches ``/ocr-prod/ocr`` and the engine
    receives ``<upstream_path_prefix>/parse``; ``/ocr-prod/ocrx`` does not match."""
    wanted = path_segments(path_prefix)
    segments = path_segments(path)
    if segments[: len(wanted)] != wanted:
        return None
    rest = "/".join(segments[len(wanted) :])
    trailing = "/" if path.endswith("/") and rest else ""
    base = upstream_path_prefix.rstrip("/")
    engine_path = f"{base}/{rest}{trailing}" if rest else (base or "/")
    return GatewayPathMatch(path_prefix=path_prefix, engine_path=engine_path)


class TunnelHttpResponseHead(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)

    status_code: int
    headers: tuple[tuple[str, bytes], ...]


class SelectedReplica:
    """One request's replica: the route, the session that reaches it, how it was chosen,
    and what the endpoint picker is told once the response starts.

    ``served`` and ``abandoned`` are the two ends a selection can have: the response's
    head arrived (the picker learns its status and that the replica served it), or
    nothing was sent after all (the picker's stream for this request is ended). Calling
    either for a replica the picker did not choose does nothing.
    """

    def __init__(
        self,
        *,
        route: GatewayRoute,
        connection: ConnectedInferenceNode,
        replica_selection: ReplicaSelectionMethod,
        picker: EndpointPicker | None = None,
        served_report: ServedReport | None = None,
    ) -> None:
        self.route = route
        self.connection = connection
        self.replica_selection = replica_selection
        self._picker = picker
        self._served_report = served_report
        # The replicas this request was sent to before this one, and why they did not
        # answer it; empty for a request this replica took at the first attempt.
        self.attempts: tuple[ReplicaAttempt, ...] = ()

    def __iter__(self):  # type: ignore[no-untyped-def]
        """Unpacks as ``route, connection``."""
        return iter((self.route, self.connection))

    def served(self, response_head: TunnelHttpResponseHead) -> None:
        if self._picker is not None:
            self._picker.served(
                self._served_report, response_head.status_code, response_head.headers
            )
            self._picker = None

    def abandoned(self) -> None:
        if self._picker is not None:
            self._picker.abandoned(self._served_report)
            self._picker = None


class RoutingRequest(BaseModel):
    """What the endpoint picker reads to choose a replica: the request as the engine will
    receive it. The method and the engine path decide whether the picker can read it at
    all; the headers and the body are what it scores."""

    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)

    method: str
    path: str
    headers: tuple[tuple[str, bytes], ...] = ()
    body: bytes = b""


class RequestSlotsExhausted(RuntimeError):
    """Every request slot of the inference node stayed held for the whole wait."""


class PendingRequest:
    """One request in flight on a session: who waits on it, for the session's metrics and
    for the end of a session that cuts it."""

    def __init__(self, *, routing_model_id: str = "", client_request: bool = True) -> None:
        self.response_bytes = 0
        # Set when the session ends under the request: the reason it failed, which the
        # request's waiter and its response body raise.
        self.session_ended: asyncio.Future[RuntimeError] = (
            asyncio.get_running_loop().create_future()
        )
        # Who is waiting on this request: a client of the API (counted as an interrupted
        # request when its session ends under it) or one of the gateway's own reads.
        self.routing_model_id = routing_model_id
        self.client_request = client_request


class ConnectedInferenceNode:
    def __init__(
        self,
        *,
        inference_node_id: str,
        session_id: str,
        presented: PresentedCertificate | None = None,
        claimed_inference_node_id: str | None = None,
        client_address: str | None = None,
        transport_endpoint: str | None = None,
    ) -> None:
        self.inference_node_id = inference_node_id
        # Where this session's requests go: the request listener of the control plane's
        # transport endpoint that carries the node's connection (host:port on the compose
        # network), as the endpoint named it on the tunnel call. None for a session built
        # without a connection (a test of the registry alone).
        self.transport_endpoint = transport_endpoint
        self.session_id = session_id
        # The node's address as the edge proxy forwarded it (``x-forwarded-for``), for
        # the log lines; None when the call carried none.
        self.client_address = client_address
        # The certificate the edge forwarded and the node its hello claimed: what
        # every refresh checks the open tunnel against again. None for a session built
        # without a connection (a test of the registry alone).
        self.presented = presented
        self.claimed_inference_node_id = claimed_inference_node_id or inference_node_id
        # Set when a refresh found the session no longer authenticated: the refusal the
        # stream ends with.
        self.ended_by: TunnelRefusal | None = None
        # Set when the node stayed silent for ``HEARTBEAT_MISSES_BEFORE_DEAD`` heartbeat
        # intervals: the reason the session ends as a lost connection.
        self.silent_for: str | None = None
        # When the last message of any kind arrived from the node, on the tunnel
        # service's clock; set by the service when the session opens.
        self.last_received_at = 0.0
        self.outbound: asyncio.Queue[pb.GatewayTunnelMessage | None] = asyncio.Queue()
        self.pending: dict[str, PendingRequest] = {}
        self.routes: dict[str, GatewayRoute] = {}
        self.route_set_revision = 0
        # None when unlimited: no slot is taken or released at all.
        self.request_slots: asyncio.Semaphore | None = (
            asyncio.Semaphore(MAX_CONCURRENT_REQUESTS) if MAX_CONCURRENT_REQUESTS > 0 else None
        )
        self.started_at = time.monotonic()
        # Set by the registry when a newer session of the same inference node takes this
        # one's place, so the end is recorded as a replacement, not as a lost connection.
        self.replaced = False


async def _unless_session_ends[T](work: Awaitable[T], pending: PendingRequest) -> T:
    """Await ``work``, unless the request's session ends first: then ``work`` is cancelled
    and the session's reason is raised."""
    task = asyncio.ensure_future(work)
    try:
        await asyncio.wait({task, pending.session_ended}, return_when=asyncio.FIRST_COMPLETED)
    except BaseException:
        task.cancel()
        raise
    if task.done():
        return task.result()
    task.cancel()
    with contextlib.suppress(asyncio.CancelledError):
        await task
    # The work's own outcome, when it finished in the same instant, is the cause.
    raise pending.session_ended.result() from (
        task.exception() if task.done() and not task.cancelled() else None
    )


class TunnelResponseBody:
    """One response's body, owning the request's slot on its session until closed.

    A class rather than an async generator because a generator's ``finally`` never runs
    when it is closed before its first iteration: a caller that reads the status, refuses
    the response and closes it unread (the KV cache poll on an HTTP 404) would leave the
    request pending and its slot held for good. ``aclose`` here always releases, iterated
    or not, exactly once; so does reaching the end, or failing, while iterating. Closing
    it before the end closes the HTTP/2 stream, which the inference node reads as the
    client stopping: the engine request ends there.
    """

    def __init__(
        self,
        connection: ConnectedInferenceNode,
        request_id: str,
        pending: PendingRequest,
        response: httpx.Response,
        metrics: GatewayMetrics | None,
    ) -> None:
        self._connection = connection
        self._request_id = request_id
        self._pending = pending
        self._response = response
        self._chunks = response.aiter_raw()
        self._metrics = metrics
        self._released = False

    def __aiter__(self) -> TunnelResponseBody:
        return self

    async def __anext__(self) -> bytes:
        if self._released:
            raise StopAsyncIteration
        try:
            chunk = await _unless_session_ends(anext(self._chunks), self._pending)
        except StopAsyncIteration:
            await self._release()
            raise
        except httpx.HTTPError as error:
            await self._release()
            raise RuntimeError(
                f"The response to inference request {self._request_id} from inference node "
                f"{self._connection.inference_node_id} ended before it was complete "
                f"({type(error).__name__}): {error}"
            ) from error
        except BaseException:
            await self._release()
            raise
        self._pending.response_bytes += len(chunk)
        if self._pending.response_bytes > MAX_RESPONSE_BYTES:
            if self._metrics is not None:
                self._metrics.response_limit_trips_total.inc()
            await self._release()
            raise RuntimeError(
                f"Inference response {self._request_id} exceeded the "
                f"{MAX_RESPONSE_BYTES}-byte API gateway limit"
            )
        return chunk

    async def aclose(self) -> None:
        await self._release()

    async def _release(self) -> None:
        if self._released:
            return
        self._released = True
        self._connection.pending.pop(self._request_id, None)
        if self._connection.request_slots is not None:
            self._connection.request_slots.release()
        await self._response.aclose()


#: Decides whether an announced route is accepted: None to accept it, else the reason
#: it is not. Arguments: inference node id, inference service id, inference service
#: replica id, routing model id.
RouteAuthorization = Callable[[str, str, str, str], str | None]


def _accept_every_route(
    inference_node_id: str,
    inference_service_id: str,
    inference_service_replica_id: str,
    routing_model_id: str,
) -> str | None:
    return None


class InferenceTunnelRegistry:
    def __init__(
        self,
        *,
        metrics: GatewayMetrics | None = None,
        route_authorization: RouteAuthorization = _accept_every_route,
        http: AsyncHttpClient | None = None,
        replica_addresses: ReplicaAddressBook | None = None,
        route_changes: RouteChangeHistory | None = None,
        retry_settings: ReplicaRetrySettingsSource | None = None,
        retry_wait: Callable[[float], Awaitable[None]] = asyncio.sleep,
    ) -> None:
        self._metrics = metrics
        # Waits the backoff before a further attempt: asyncio.sleep, a test's gate in tests.
        self._retry_wait = retry_wait
        # When a request a replica never took goes to another one (replica_retries.py):
        # the administrator's setting, which the membership refresh keeps current.
        self.retry_settings = (
            retry_settings if retry_settings is not None else ReplicaRetrySettingsSource()
        )
        # When each replica entered or left the routable set, and why: the timeline of
        # this gateway's error reports (route_changes.py).
        self.route_changes = route_changes if route_changes is not None else RouteChangeHistory()
        # The one client every request to an inference node travels on: HTTP/2 without
        # TLS to the transport endpoints on the compose network, one connection per
        # endpoint, each request its own stream.
        self._http = http if http is not None else tunnel_http_client()
        self._route_authorization = route_authorization
        self._deployed_routing_model_ids: Callable[[], frozenset[str] | None] | None = None
        self._connections: dict[str, ConnectedInferenceNode] = {}
        self._routes_by_service: dict[str, list[GatewayRoute]] = defaultdict(list)
        # A model name is a routing label, so this index is many-to-many by design: one name
        # to every replica advertising it, across services and nodes.
        self._routes_by_routing_model_id: dict[str, list[GatewayRoute]] = defaultdict(list)
        # Every routable replica's loopback address, kept in step with the route table
        # under its lock (replica_addresses.py): the endpoint picker reads the replicas
        # at these addresses.
        self.replica_addresses = (
            replica_addresses if replica_addresses is not None else ReplicaAddressBook()
        )
        # Chooses each request's replica among the candidates; None until the gateway's
        # startup connects the llm-d router's endpoint picker, and then every request the
        # picker can read is routed by it.
        self._picker: EndpointPicker | None = None
        self._lock = asyncio.Lock()
        # Set before the gRPC server stops, so the sessions it ends are recorded as a
        # shutdown rather than as disruptions an alert should count.
        self.shutting_down = False

    @property
    def metrics(self) -> GatewayMetrics | None:
        return self._metrics

    async def aclose(self) -> None:
        """Close the client the requests travel on."""
        await self._http.aclose()

    def route_replicas_with(self, picker: EndpointPicker | None) -> None:
        """Choose replicas with ``picker`` from now on (None: at random among the
        candidates, which a registry runs with before startup connected the picker)."""
        self._picker = picker

    def know_deployed_models_by(
        self, deployed_routing_model_ids: Callable[[], frozenset[str] | None]
    ) -> None:
        """Tell a model name nobody deployed from one that is deployed but not routable
        right now, by the control plane's desired replicas."""
        self._deployed_routing_model_ids = deployed_routing_model_ids

    def is_deployed(self, routing_model_id: str) -> bool | None:
        """Whether the control plane wants a replica with this model name; None when
        this gateway does not know (no refresh yet, or no source set)."""
        if self._deployed_routing_model_ids is None:
            return None
        deployed = self._deployed_routing_model_ids()
        return None if deployed is None else routing_model_id in deployed

    def authorize_routes_with(self, route_authorization: RouteAuthorization) -> None:
        """Accept an announced route only when ``route_authorization`` does: the tunnel
        service sets the control plane's desired replicas here."""
        self._route_authorization = route_authorization

    async def end_sessions_no_longer_authenticated(
        self, security: InferenceApiTunnelSecurity
    ) -> list[str]:
        """Check every open session again against the latest snapshot and end each one
        it no longer authenticates (a revoked or expired certificate, a removed node).
        Returns the inference nodes whose session was ended."""
        async with self._lock:
            connections = list(self._connections.values())
        ended: list[str] = []
        for connection in connections:
            if connection.presented is None:
                continue
            try:
                security.authenticate(connection.presented, connection.claimed_inference_node_id)
            except TunnelRefusal as refusal:
                if refusal.code == INFERENCE_NODE_MEMBERSHIP_UNAVAILABLE_CODE:
                    # A stale snapshot refuses new tunnels; it is no proof against an
                    # open one, which the next fresh snapshot checks.
                    continue
                connection.ended_by = refusal
                async with self._lock:
                    if self._connections.get(connection.inference_node_id) is connection:
                        withdrawn = dict(connection.routes)
                        self._remove_routes(connection)
                        self._reassign_replica_addresses()
                        self._record_routes_withdrawn(
                            connection, withdrawn, "its session is no longer authenticated"
                        )
                connection.outbound.put_nowait(None)
                ended.append(connection.inference_node_id)
                logger.warning(
                    "Ending inference API tunnel session %s of inference node %s: %s",
                    connection.session_id,
                    connection.inference_node_id,
                    refusal.message,
                )
        return ended

    async def register(self, connection: ConnectedInferenceNode) -> None:
        async with self._lock:
            old = self._connections.get(connection.inference_node_id)
            if old is not None:
                old.replaced = True
                old.outbound.put_nowait(None)
                withdrawn = dict(old.routes)
                self._remove_routes(old)
                self._reassign_replica_addresses()
                self._record_routes_withdrawn(
                    old, withdrawn, f"a new session {connection.session_id} replaced it"
                )
            self._connections[connection.inference_node_id] = connection
        if self._metrics is not None:
            self._metrics.inference_api_tunnel_sessions_started_total.labels(connection.inference_node_id).inc()
        logger.info(
            "Inference node %s opened inference API tunnel session %s from %s%s",
            connection.inference_node_id,
            connection.session_id,
            _address_for_log(connection.client_address),
            " (replacing its previous session)" if old is not None else "",
        )

    async def unregister(
        self,
        connection: ConnectedInferenceNode,
        reason: TunnelSessionEndReason = TunnelSessionEndReason.CONNECTION_LOST,
        detail: str | None = None,
    ) -> None:
        """Withdraw a session and fail what was in flight on it, counting the end.

        ``reason`` is the end as the caller classified it; a session a newer one
        replaced is recorded as that, whatever the caller saw, because its stream ending
        is the consequence of the replacement and not a disruption of its own.
        """
        if connection.replaced:
            reason = TunnelSessionEndReason.REPLACED_BY_NEW_SESSION
        async with self._lock:
            if self._connections.get(connection.inference_node_id) is connection:
                del self._connections[connection.inference_node_id]
                withdrawn = dict(connection.routes)
                self._remove_routes(connection)
                self._reassign_replica_addresses()
                self._record_routes_withdrawn(
                    connection, withdrawn, f"its session ended ({reason.value})"
                )
        interrupted = len(connection.pending)
        lasted_seconds = time.monotonic() - connection.started_at
        if self._metrics is not None:
            self._metrics.inference_api_tunnel_sessions_ended_total.labels(
                connection.inference_node_id, reason.value
            ).inc()
            self._metrics.inference_api_tunnel_session_duration_seconds.labels(
                connection.inference_node_id
            ).observe(lasted_seconds)
            for pending in connection.pending.values():
                if pending.client_request:
                    self._metrics.inference_api_tunnel_requests_interrupted_total.labels(
                        connection.inference_node_id, pending.routing_model_id
                    ).inc()
        log = (
            logger.info
            if reason
            in (TunnelSessionEndReason.GATEWAY_SHUTDOWN, TunnelSessionEndReason.REPLACED_BY_NEW_SESSION)
            else logger.warning
        )
        log(
            "Inference API tunnel session %s of inference node %s (%s) ended (%s) after "
            "%.0f seconds with %d request(s) in flight%s",
            connection.session_id,
            connection.inference_node_id,
            _address_for_log(connection.client_address),
            reason.value,
            lasted_seconds,
            interrupted,
            f": {detail}" if detail else "",
        )
        # The requests in flight fail with the session, whatever their streams on the
        # node's connection are still doing: nothing this session carried is answered
        # after it ended.
        for request_id, pending in list(connection.pending.items()):
            if not pending.session_ended.done():
                pending.session_ended.set_result(
                    RuntimeError(
                        f"Inference API tunnel to inference node "
                        f"{connection.inference_node_id} ended while request {request_id} "
                        "was active"
                    )
                )

    async def replace_routes(
        self, connection: ConnectedInferenceNode, route_set: pb.InferenceGatewayRouteSet
    ) -> pb.InferenceGatewayRouteSetResult:
        if route_set.route_set_revision <= connection.route_set_revision:
            raise ValueError(
                f"Inference node {connection.inference_node_id} sent route-set revision "
                f"{route_set.route_set_revision}, which is not newer than accepted revision "
                f"{connection.route_set_revision}"
            )
        results: list[pb.InferenceGatewayRouteResult] = []
        accepted: dict[str, GatewayRoute] = {}
        seen: set[str] = set()
        for route in route_set.routes:
            reason = ""
            if not route.inference_service_id:
                reason = "inference_service_id is required"
            elif not route.inference_service_replica_id:
                reason = "inference_service_replica_id is required"
            elif route.inference_service_replica_id in seen:
                reason = (
                    f"Inference service replica {route.inference_service_replica_id} appears "
                    "more than once in the complete route set"
                )
            elif not route.api_family_upstreams and not route.gateway_path_prefixes:
                reason = (
                    f"Inference service replica {route.inference_service_replica_id} names no "
                    "port for client requests (no API family and no passthrough path prefix), "
                    "so this API gateway cannot reach it; deploy the model again with a "
                    "current release"
                )
            seen.add(route.inference_service_replica_id)
            code = "invalid-inference-gateway-route"
            if not reason:
                refusal = self._route_authorization(
                    connection.inference_node_id,
                    route.inference_service_id,
                    route.inference_service_replica_id,
                    route.routing_model_id.strip(),
                )
                if refusal is not None:
                    reason = refusal
                    code = INFERENCE_GATEWAY_ROUTE_NOT_DESIRED_CODE
            result = pb.InferenceGatewayRouteResult(
                inference_service_id=route.inference_service_id,
                inference_service_replica_id=route.inference_service_replica_id,
            )
            if reason:
                result.phase = management_pb.INFERENCE_GATEWAY_ROUTE_PHASE_FAILED
                result.message = reason
                result.error.CopyFrom(
                    pb.TunnelError(code=code, message=reason, retryable=False)
                )
            else:
                result.phase = management_pb.INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE
                result.message = "The API gateway accepted this inference service replica"
                accepted[route.inference_service_replica_id] = GatewayRoute(
                    inference_node_id=connection.inference_node_id,
                    inference_gateway_session_id=connection.session_id,
                    inference_service_id=route.inference_service_id,
                    inference_service_replica_id=route.inference_service_replica_id,
                    routing_model_id=route.routing_model_id.strip(),
                    protocols=tuple(
                        management_pb.ApiProtocol.Name(protocol) for protocol in route.protocols
                    ),
                    gateway_path_prefixes=tuple(
                        (
                            prefix.path_prefix,
                            prefix.upstream_path_prefix or "/",
                            GatewayUpstream(
                                container=prefix.gateway_upstream.container,
                                port=prefix.gateway_upstream.port,
                            ),
                        )
                        for prefix in route.gateway_path_prefixes
                    ),
                    api_family_upstreams=tuple(
                        (
                            management_pb.ApiProtocol.Name(family.api_protocol),
                            GatewayUpstream(
                                container=family.gateway_upstream.container,
                                port=family.gateway_upstream.port,
                            ),
                        )
                        for family in route.api_family_upstreams
                    ),
                )
            results.append(result)
        if self._metrics is not None:
            for result in results:
                if result.phase == management_pb.INFERENCE_GATEWAY_ROUTE_PHASE_FAILED:
                    self._metrics.route_sets_refused_total.labels(result.error.code).inc()
            self._metrics.route_sets_accepted_total.inc()
        async with self._lock:
            previous_routes = dict(connection.routes)
            self._remove_routes(connection)
            connection.routes = accepted
            connection.route_set_revision = route_set.route_set_revision
            for route in accepted.values():
                self._routes_by_service[route.inference_service_id].append(route)
                if route.routing_model_id:
                    self._routes_by_routing_model_id[route.routing_model_id].append(route)
            self._reassign_replica_addresses()
        self._record_route_set(connection, previous_routes, accepted, results)
        return pb.InferenceGatewayRouteSetResult(
            route_set_revision=route_set.route_set_revision,
            routes=results,
        )

    async def request_for_inference_service(
        self,
        *,
        inference_service_id: str,
        upstream: GatewayUpstream,
        method: str,
        path: str,
        headers: list[tuple[str, bytes]],
        body: bytes,
    ) -> tuple[SelectedReplica, TunnelHttpResponseHead, AsyncIterator[bytes]]:
        """Forward one request to one container port of one inference service, addressed
        by its id (``/_debug/services/``).

        The replica is chosen among that service's routable replicas the way a request by
        model name chooses among the name's. The caller names the container and port;
        a replica that does not answer requests on it refuses the request with the reason.
        """
        self._check_body_size(body)
        routing_request = RoutingRequest(method=method, path=path, headers=tuple(headers), body=body)
        return await self._forward_with_retries(
            lambda excluding: self.select_routable_replica_of_service(
                inference_service_id, routing_request, excluding=excluding
            ),
            lambda selected: self._forward_selected(
                selected, method, path, headers, body, upstream=upstream
            ),
        )

    async def _forward_with_retries(
        self,
        select: Callable[[frozenset[str]], Awaitable[SelectedReplica]],
        forward: Callable[
            [SelectedReplica],
            Awaitable[tuple[SelectedReplica, TunnelHttpResponseHead, AsyncIterator[bytes]]],
        ],
    ) -> tuple[SelectedReplica, TunnelHttpResponseHead, AsyncIterator[bytes]]:
        """Select a replica and forward; when the replica provably never took the request
        (replica_retries.py), select another one not tried yet and forward again, up to
        the administrator's attempt count. The first failure is raised when no attempt
        is left or no other replica is routable, carrying every attempt.

        A hand-rolled loop rather than a retry library: the next attempt's target depends
        on the failure (the failed replica is excluded), and only one class of failure is
        retried; a generic retry decorator would retry the same call."""
        settings = self.retry_settings.current()
        attempts: list[ReplicaAttempt] = []
        first_failure: ReplicaRequestFailed | None = None
        while True:
            excluding = frozenset(attempt.inference_service_replica_id for attempt in attempts)
            try:
                selected = await select(excluding)
            except LookupError:
                if first_failure is None:
                    raise
                # No other replica to try: the client gets the first replica's failure.
                raise first_failure.with_attempts(attempts) from None
            try:
                result = await forward(selected)
            except ReplicaRequestFailed as failure:
                attempts.append(
                    ReplicaAttempt(
                        inference_service_replica_id=selected.route.inference_service_replica_id,
                        outcome=failure.refusal_code or type(failure).__name__,
                    )
                )
                if first_failure is None:
                    first_failure = failure
                if (
                    not settings.enabled
                    or not never_took_the_request(failure.refusal_code)
                    or len(attempts) >= settings.max_attempts
                ):
                    raise first_failure.with_attempts(attempts) from failure
                if self._metrics is not None:
                    self._metrics.replica_retries_total.labels(failure.refusal_code or "").inc()
                logger.info(
                    "Inference service replica %s never took a request (%s); sending it to "
                    "another replica (attempt %d of %d)",
                    selected.route.inference_service_replica_id,
                    failure.refusal_code,
                    len(attempts) + 1,
                    settings.max_attempts,
                )
                if settings.backoff_milliseconds > 0:
                    await self._retry_wait(settings.backoff_milliseconds / 1000)
                continue
            selected.attempts = tuple(attempts)
            return result

    async def request_for_inference_service_replica(
        self,
        *,
        inference_service_replica_id: str,
        upstream: GatewayUpstream,
        method: str,
        path: str,
        headers: list[tuple[str, bytes]],
        body: bytes,
    ) -> tuple[SelectedReplica, TunnelHttpResponseHead, AsyncIterator[bytes]]:
        """Forward one request to one container port of one replica, with no selection
        (``/_debug/replicas/``): what a debugging operator sends to reach exactly the
        replica they look at. Refused with the reason when the replica is not routable
        here."""
        self._check_body_size(body)
        routed = await self.route_of_replica(inference_service_replica_id)
        if routed is None:
            raise LookupError(
                f"Inference service replica {inference_service_replica_id} is not routable "
                "through this API gateway: it is not running and serving, or its inference "
                "node is not connected to this control-plane machine"
            )
        route, connection = routed
        selected = SelectedReplica(
            route=route, connection=connection, replica_selection=ReplicaSelectionMethod.DIRECT
        )
        return await self._forward_selected(
            selected, method, path, headers, body, upstream=upstream
        )

    async def select_routable_replica_of_model(
        self,
        routing_model_id: str,
        request: RoutingRequest,
        *,
        excluding: frozenset[str] = frozenset(),
    ) -> SelectedReplica:
        """The replica a request for this model name goes to, without sending anything.

        Selection and forwarding are separate because a caller may need the route before it
        knows what to send: the protocols a replica was advertised to speak decide whether a
        request is translated, and translation rewrites both the body and the engine path.
        A caller that selects and then sends nothing calls ``abandoned`` on the selection;
        it took no request slot and no pending request.

        Every routable replica advertising the name is a candidate. The llm-d router's
        endpoint picker chooses among them for a request it can read (``request``: the
        engine path and body the replica will receive), by the prompt's prefix and the
        replicas' load; any other request, and every request while the picker cannot
        answer, goes to a random candidate (``endpoint_picker``). ``excluding`` names the
        replicas already tried for this request (replica_retries.py); none of them is
        chosen again.
        """
        async with self._lock:
            routes = [
                route
                for route in self._routes_by_routing_model_id.get(routing_model_id, [])
                if route.inference_service_replica_id not in excluding
            ]
            if not routes:
                raise LookupError(
                    f"No routable inference service replica serves model {routing_model_id!r}"
                    + (" besides the ones already tried for this request" if excluding else "")
                    + ". "
                    + self._served_models_phrase()
                )
        return await self._select_among(routes, routing_model_id, request)

    async def select_routable_replica_of_service(
        self,
        inference_service_id: str,
        request: RoutingRequest,
        *,
        excluding: frozenset[str] = frozenset(),
    ) -> SelectedReplica:
        """The replica a request for this inference service goes to, chosen among the
        service's routable replicas the way ``select_routable_replica_of_model`` chooses."""
        async with self._lock:
            routes = [
                route
                for route in self._routes_by_service.get(inference_service_id, [])
                if route.inference_service_replica_id not in excluding
            ]
            if not routes:
                raise LookupError(
                    f"Inference service {inference_service_id} has no routable replicas"
                    + (" besides the ones already tried for this request" if excluding else "")
                )
        return await self._select_among(routes, routes[0].routing_model_id, request)

    def match_gateway_path(self, path: str) -> tuple[str, GatewayPathMatch] | None:
        """The model name a passthrough request goes to and its engine path, by the longest
        declared path prefix that matches by whole segments; None when no routable
        replica declares one that matches (the caller then routes by the first path
        segment, the model's name). One model name holds a prefix: a deploy refuses a
        path another name already answers on."""
        best: tuple[str, GatewayPathMatch] | None = None
        for routing_model_id, routes in self._routes_by_routing_model_id.items():
            for route in routes:
                for path_prefix, upstream_path_prefix, upstream in route.gateway_path_prefixes:
                    match = match_gateway_path(path, path_prefix, upstream_path_prefix)
                    if match is None:
                        continue
                    match = match.model_copy(update={"upstream": upstream})
                    if best is None or len(path_segments(match.path_prefix)) > len(
                        path_segments(best[1].path_prefix)
                    ):
                        best = (routing_model_id, match)
        return best

    def model_not_routable_reason(self, routing_model_id: str) -> str | None:
        """Why a request for this model name cannot be routed right now, or None when a
        routable replica serves it. A read of the route table at this moment: the
        selection that follows may still find the name gone, and says so itself."""
        if self._routes_by_routing_model_id.get(routing_model_id):
            return None
        return (
            f"No routable inference service replica serves model {routing_model_id!r}. "
            + self._served_models_phrase()
        )

    def is_known_model_name(self, routing_model_id: str) -> bool:
        """Whether the name is certainly a deployed model's, so a metric may carry it as a
        label: a replica serves it, or the control plane wants one. False when the gateway
        cannot tell: the name is then client input, of any size and variety."""
        return bool(self._routes_by_routing_model_id.get(routing_model_id)) or (
            self.is_deployed(routing_model_id) is True
        )

    def model_unknown_reason(self, routing_model_id: str) -> str | None:
        """Why this API gateway has no route at all for the model name (nobody deployed
        a model with it), or None when the name is deployed or the gateway cannot tell."""
        if self._routes_by_routing_model_id.get(routing_model_id) or self.is_deployed(
            routing_model_id
        ) in (True, None):
            return None
        return (
            f"The API gateway has no route for model {routing_model_id!r}: no deployed "
            f"model is named {routing_model_id!r}. " + self._served_models_phrase()
        )

    async def route_of_replica(
        self, inference_service_replica_id: str
    ) -> tuple[GatewayRoute, ConnectedInferenceNode] | None:
        """The route a replica id has right now with the session that reaches it, or
        None when it is not routable."""
        async with self._lock:
            for connection in self._connections.values():
                route = connection.routes.get(inference_service_replica_id)
                if route is not None:
                    return self._route_with_connection(route)
        return None

    async def forward(
        self,
        route: GatewayRoute,
        connection: ConnectedInferenceNode,
        *,
        method: str,
        path: str,
        headers: list[tuple[str, bytes]],
        body: bytes,
        client_request: bool = True,
        upstream: GatewayUpstream | None = None,
    ) -> tuple[TunnelHttpResponseHead, AsyncIterator[bytes]]:
        """Send one request over an already-selected route, to ``upstream`` (the
        engine's OpenAI port when None: the port this gateway's own reads -- the KV cache
        poll, the llm-d router's requests -- go to; refused with the reason for a replica
        that serves no OpenAI API).

        Split from selection so the translated paths can choose the engine path and the
        request body after reading what the route advertises; the passthrough paths reach
        it through ``request_for_routing_model_id`` unchanged. A caller holding a
        ``SelectedReplica`` uses ``forward_selected``, which also tells the endpoint picker
        what was served.
        """
        _route, response_head, response_body = await self._forward(
            route,
            connection,
            method,
            path,
            headers,
            body,
            client_request=client_request,
            upstream=upstream or route.upstream_of_family("API_PROTOCOL_OPENAI"),
        )
        return response_head, response_body

    async def forward_selected(
        self,
        selected: SelectedReplica,
        *,
        method: str,
        path: str,
        headers: list[tuple[str, bytes]],
        body: bytes,
        upstream: GatewayUpstream | None = None,
    ) -> tuple[TunnelHttpResponseHead, AsyncIterator[bytes]]:
        """Send one client request to the replica ``selected`` names, at ``upstream``
        (refused with the reason when None: the replica does not answer that request),
        and tell the endpoint picker once the response's head arrived (or that nothing
        was sent)."""
        _selected, response_head, response_body = await self._forward_selected(
            selected, method, path, headers, body, upstream=upstream
        )
        return response_head, response_body

    async def _forward_selected(
        self,
        selected: SelectedReplica,
        method: str,
        path: str,
        headers: list[tuple[str, bytes]],
        body: bytes,
        *,
        upstream: GatewayUpstream | None,
    ) -> tuple[SelectedReplica, TunnelHttpResponseHead, AsyncIterator[bytes]]:
        try:
            _route, response_head, response_body = await self._forward(
                selected.route, selected.connection, method, path, headers, body, upstream=upstream
            )
        except BaseException:
            selected.abandoned()
            raise
        selected.served(response_head)
        return selected, response_head, response_body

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
        """Forward one request to a replica that serves ``routing_model_id``, at the
        port the selected replica answers ``api_protocol`` on (its main API when None),
        or the one ``upstream_of`` picks from the selected route.

        The name is a routing label, not an identity: several inference services, and
        several replicas of one, may advertise it, and the request body keeps the name the
        client sent rather than one the gateway rewrote -- the replica sees exactly what the
        client asked for, so an engine that validates the name it was served under agrees
        with the gateway about which model is answering. The replica is chosen as
        ``select_routable_replica_of_model`` chooses.
        """
        self._check_body_size(body)
        routing_request = RoutingRequest(method=method, path=path, headers=tuple(headers), body=body)

        def upstream_for(route: GatewayRoute) -> GatewayUpstream | None:
            if upstream_of is not None:
                return upstream_of(route)
            if api_protocol is not None:
                return route.upstream_of_family(api_protocol)
            return route.main_upstream()

        return await self._forward_with_retries(
            lambda excluding: self.select_routable_replica_of_model(
                routing_model_id, routing_request, excluding=excluding
            ),
            lambda selected: self._forward_selected(
                selected, method, path, headers, body, upstream=upstream_for(selected.route)
            ),
        )

    def advertised_routing_model_ids(self) -> tuple[str, ...]:
        """Every model name the inference plane currently answers to.

        One entry per name, not per replica or inference service: it is a list of what can be
        asked for, and a name served by three replicas of two services is one name.
        """
        return tuple(sorted(self._routes_by_routing_model_id))

    async def routable_replicas(self) -> list[tuple[GatewayRoute, ConnectedInferenceNode]]:
        """Every routable replica with the connection that reaches it.

        A snapshot under the registry lock, taken once per poll by the backend KV cache
        collector: the route table changes when a node reconnects, and a poller holding a
        stale route list would either miss new replicas or forward to a connection that is
        gone. The pairs are safe to use after the lock: ``forward`` re-acquires it for its
        own request, and a connection that died in between fails its poll honestly.
        """
        async with self._lock:
            return [
                (route, connection)
                for connection in self._connections.values()
                for route in connection.routes.values()
            ]

    def metrics_snapshot(self) -> tuple[int, int, int, int]:
        """Open sessions, routable replicas, routable routing models, requests in flight.

        Read once per metrics interval rather than on every mutation: these are gauges of
        a table that changes when a node reconnects, and a scrape-interval-stale value is
        exactly what a gauge means.
        """
        connections = len(self._connections)
        replicas = sum(len(routes) for routes in self._routes_by_service.values())
        names = len(self._routes_by_routing_model_id)
        in_flight = sum(len(node.pending) for node in self._connections.values())
        return connections, replicas, names, in_flight

    def apply_metrics_snapshot(self) -> None:
        connections, replicas, names, _in_flight = self.metrics_snapshot()
        if self._metrics is None:
            return
        self._metrics.inference_api_tunnel_sessions_open.set(connections)
        self._metrics.routable_replicas.set(replicas)
        self._metrics.routable_routing_models.set(names)
        # Per session: requests holding a slot against the fixed slot count. Cleared first
        # so an inference node whose session ended stops reporting, rather than freezing
        # its last value.
        self._metrics.inference_api_tunnel_requests_in_flight.clear()
        self._metrics.inference_api_tunnel_request_slots.clear()
        for connection in self._connections.values():
            self._metrics.inference_api_tunnel_requests_in_flight.labels(connection.inference_node_id).set(
                len(connection.pending)
            )
            if MAX_CONCURRENT_REQUESTS > 0:
                self._metrics.inference_api_tunnel_request_slots.labels(connection.inference_node_id).set(
                    MAX_CONCURRENT_REQUESTS
                )

    def _check_body_size(self, body: bytes) -> None:
        if len(body) > MAX_REQUEST_BYTES:
            raise ValueError(
                f"Inference request body is {len(body)} bytes, exceeding the "
                f"{MAX_REQUEST_BYTES}-byte API gateway limit"
            )

    async def _forward(
        self,
        route: GatewayRoute,
        connection: ConnectedInferenceNode,
        method: str,
        path: str,
        headers: list[tuple[str, bytes]],
        body: bytes,
        client_request: bool = True,
        *,
        upstream: GatewayUpstream | None,
    ) -> tuple[GatewayRoute, TunnelHttpResponseHead, AsyncIterator[bytes]]:
        """Send one request to the replica over its node's inference API tunnel: one HTTP/2
        stream through the transport endpoint that carries the node's connection, which
        the node forwards to the replica's engine. The deadline travels with it, so the
        node stops the engine at the same moment this side gives up waiting; a caller that
        stops waiting (the client left) closes the stream, which stops the engine too."""
        if connection.transport_endpoint is None:
            raise RuntimeError(
                f"Inference node {connection.inference_node_id}'s inference API tunnel "
                "session names no transport endpoint to send its requests to"
            )
        if upstream is None:
            raise NoSuchGatewayRoute(
                f"The API gateway has no route for this request on inference service "
                f"replica {route.inference_service_replica_id}: its deploy profile names "
                "no port that answers this API"
            )
        try:
            if connection.request_slots is not None:
                await asyncio.wait_for(
                    connection.request_slots.acquire(), timeout=REQUEST_SLOT_WAIT_SECONDS
                )
        except TimeoutError as exc:
            raise RequestSlotsExhausted(
                f"Inference node {connection.inference_node_id} is already serving its "
                f"maximum of {MAX_CONCURRENT_REQUESTS} concurrent requests, and none "
                f"finished within {REQUEST_SLOT_WAIT_SECONDS:.0f} seconds; retry shortly"
            ) from exc
        request_id = str(uuid.uuid4())
        pending = PendingRequest(
            routing_model_id=route.routing_model_id, client_request=client_request
        )
        connection.pending[request_id] = pending
        deadline = datetime.now(UTC) + timedelta(seconds=REQUEST_TIMEOUT_SECONDS)
        # The tunnel's own headers (x-onprem-ai-*) are this gateway's to set: one a
        # client sent never reaches the node.
        request_headers = [
            (name, value)
            for name, value in headers
            if name.lower() not in _HOP_HEADERS and not name.lower().startswith(TUNNEL_HEADER_PREFIX)
        ]
        request_headers += [
            (TUNNEL_NODE_HEADER, connection.inference_node_id.encode("ascii")),
            (TUNNEL_DEADLINE_HEADER, deadline.isoformat().encode("ascii")),
        ]
        request = self._http.build_request(
            method,
            f"http://{connection.transport_endpoint}{TUNNEL_REQUEST_PATH_PREFIX}"
            f"{route.inference_service_replica_id}/{upstream.path_segment()}{path}",
            headers=request_headers,
            content=body,
            timeout=httpx.Timeout(
                connect=REQUEST_TIMEOUT_SECONDS,
                read=None,
                write=REQUEST_TIMEOUT_SECONDS,
                pool=REQUEST_TIMEOUT_SECONDS,
            ),
        )
        def release() -> None:
            connection.pending.pop(request_id, None)
            if connection.request_slots is not None:
                connection.request_slots.release()

        def failed(message: str, refusal_code: str | None = None) -> ReplicaRequestFailed:
            return ReplicaRequestFailed(
                message,
                route=route,
                route_set_revision=connection.route_set_revision,
                refusal_code=refusal_code,
            )

        try:
            response = await _unless_session_ends(
                asyncio.wait_for(
                    self._http.send(request, stream=True), timeout=REQUEST_TIMEOUT_SECONDS
                ),
                pending,
            )
        except TimeoutError as error:
            release()
            raise failed(
                f"Inference request {request_id} through replica "
                f"{route.inference_service_replica_id} exceeded "
                f"{REQUEST_TIMEOUT_SECONDS} seconds before response headers arrived"
            ) from error
        except httpx.HTTPError as error:
            release()
            raise failed(
                f"Inference request {request_id} could not reach inference node "
                f"{connection.inference_node_id} through its inference API tunnel "
                f"({type(error).__name__}): {error}"
            ) from error
        except RuntimeError as error:
            # The session ended while the request waited for its response head.
            release()
            raise failed(str(error)) from error
        except BaseException:
            # A client that left while the request waited for its response head (the
            # caller cancels this wait): cancelling the send closes the connection, and
            # the node stops the engine.
            release()
            raise
        refusal = response.headers.get(TUNNEL_REFUSAL_HEADER)
        if refusal is not None:
            detail = (await response.aread()).decode("utf-8", "replace").strip()[:2000]
            await response.aclose()
            release()
            if refusal in NO_SUCH_PORT_REFUSALS:
                raise NoSuchGatewayRoute(
                    f"The API gateway has no route to {upstream.path_segment()} on "
                    f"inference service replica {route.inference_service_replica_id}: "
                    f"{detail}"
                )
            raise failed(
                f"Inference node {connection.inference_node_id} rejected request "
                f"{request_id} ({refusal}): {detail}",
                refusal_code=refusal,
            )
        return (
            route,
            TunnelHttpResponseHead(
                status_code=response.status_code,
                headers=tuple(
                    (name.decode("latin-1"), value)
                    for name, value in response.headers.raw
                    if name.decode("latin-1").lower() not in _HOP_HEADERS
                ),
            ),
            TunnelResponseBody(connection, request_id, pending, response, self._metrics),
        )

    async def _select_among(
        self, routes: list[GatewayRoute], routing_model_id: str, request: RoutingRequest
    ) -> SelectedReplica:
        """One replica of ``routes``, chosen by the endpoint picker or at random.

        The picker is asked outside the registry lock (its answer takes a round trip, and
        the lock serializes every route change); the chosen replica is then looked up again
        under the lock, so a replica that left the route table while the picker decided is
        never sent to: its request goes to a random replica that is still routable.
        """
        by_replica_id = {route.inference_service_replica_id: route for route in routes}
        served_report: ServedReport | None = None
        if self._picker is None:
            decision = PickerDecision(
                inference_service_replica_id=_random.choice(sorted(by_replica_id)),
                replica_selection=ReplicaSelectionMethod.RANDOM,
            )
        else:
            decision, served_report = await self._picker.pick(
                candidates=sorted(by_replica_id),
                method=request.method,
                path=request.path,
                headers=request.headers,
                body=request.body,
                routing_model_id=routing_model_id,
            )
        async with self._lock:
            current = [
                route
                for route in routes
                if self._connections.get(route.inference_node_id) is not None
                and route.inference_service_replica_id
                in self._connections[route.inference_node_id].routes
            ]
            chosen = by_replica_id[decision.inference_service_replica_id]
            if chosen not in current:
                if self._picker is not None:
                    self._picker.abandoned(served_report)
                served_report = None
                if not current:
                    raise LookupError(
                        f"Every replica serving {routing_model_id or 'this inference service'} "
                        "left the route table while the request was being routed"
                    )
                chosen = _random.choice(current)
                # A fallback stays a fallback. A replica the picker answered with that left
                # the route table in the moment since is a route change, not a picker
                # failure: the request is routed at random, by the rule for a request the
                # picker did not decide.
                decision = PickerDecision(
                    inference_service_replica_id=chosen.inference_service_replica_id,
                    replica_selection=(
                        ReplicaSelectionMethod.RANDOM_FALLBACK
                        if decision.replica_selection is ReplicaSelectionMethod.RANDOM_FALLBACK
                        else ReplicaSelectionMethod.RANDOM
                    ),
                )
            route, connection = self._route_with_connection(chosen)
        return SelectedReplica(
            route=route,
            connection=connection,
            replica_selection=decision.replica_selection,
            picker=self._picker if served_report is not None else None,
            served_report=served_report,
        )

    def _record_route_set(
        self,
        connection: ConnectedInferenceNode,
        previous_routes: dict[str, GatewayRoute],
        accepted: dict[str, GatewayRoute],
        results: list[pb.InferenceGatewayRouteResult],
    ) -> None:
        """Record what one accepted route set changed: the set itself, every replica it
        made routable, every replica it took out, and every route it refused."""
        revision = connection.route_set_revision
        origin = (
            f"route set revision {revision} of inference node {connection.inference_node_id} "
            f"(session {connection.session_id})"
        )
        added = sorted(set(accepted) - set(previous_routes))
        removed = sorted(set(previous_routes) - set(accepted))
        refused = [
            result
            for result in results
            if result.phase == management_pb.INFERENCE_GATEWAY_ROUTE_PHASE_FAILED
        ]
        self.route_changes.record(
            f"Accepted {origin}: {len(accepted)} routable replica(s), {len(added)} added, "
            f"{len(removed)} removed, {len(refused)} refused"
        )
        for replica_id in added:
            route = accepted[replica_id]
            self.route_changes.record(
                f"Replica {replica_id} of inference service {route.inference_service_id}"
                f"{_model_phrase(route)} became routable with {origin}"
            )
        for replica_id in removed:
            route = previous_routes[replica_id]
            self.route_changes.record(
                f"Replica {replica_id} of inference service {route.inference_service_id}"
                f"{_model_phrase(route)} stopped being routable with {origin}: the inference "
                "node no longer announces it"
            )
        for result in refused:
            self.route_changes.record(
                f"Replica {result.inference_service_replica_id} of inference service "
                f"{result.inference_service_id} was refused in {origin} "
                f"({result.error.code}): {result.message}"
            )

    def _record_routes_withdrawn(
        self, connection: ConnectedInferenceNode, withdrawn: dict[str, GatewayRoute], why: str
    ) -> None:
        """Record every replica a session took with it when it ended."""
        for replica_id in sorted(withdrawn):
            route = withdrawn[replica_id]
            self.route_changes.record(
                f"Replica {replica_id} of inference service {route.inference_service_id}"
                f"{_model_phrase(route)} stopped being routable: the inference API tunnel "
                f"session {connection.session_id} of inference node "
                f"{connection.inference_node_id} ended, because {why}"
            )

    def _reassign_replica_addresses(self) -> None:
        """Bring the loopback addresses in step with the route table; called under the
        registry lock after every change of it."""
        self.replica_addresses.assign(
            [route for routes in self._routes_by_service.values() for route in routes]
        )

    def _route_with_connection(
        self, route: GatewayRoute
    ) -> tuple[GatewayRoute, ConnectedInferenceNode]:
        """The route plus the live session it must travel over, or an actionable failure.

        Called with the registry lock held, so a route cannot be withdrawn between the lookup
        and the connection check.
        """
        connection = self._connections.get(route.inference_node_id)
        if connection is None or connection.session_id != route.inference_gateway_session_id:
            raise RuntimeError(
                f"Inference service replica {route.inference_service_replica_id} belongs "
                "to an inference API tunnel session that is no longer connected"
            )
        return route, connection

    def _served_models_phrase(self) -> str:
        """What *is* reachable, so the refusal is a decision the operator can act on.

        Names are listed rather than counted: the usual cause is a name that does not match
        any deployed service, and the fix is to see what the deployed ones are called.
        """
        served = sorted(self._routes_by_routing_model_id)
        if not served:
            return (
                "No inference service currently reachable through this gateway serves a "
                "model name at all; deploy one with a model name, or address it by its "
                "inference service id."
            )
        return "Models currently served: " + ", ".join(served)

    def _remove_routes(self, connection: ConnectedInferenceNode) -> None:
        for route in connection.routes.values():
            routes = self._routes_by_service.get(route.inference_service_id, [])
            self._routes_by_service[route.inference_service_id] = [
                candidate
                for candidate in routes
                if not (
                    candidate.inference_node_id == connection.inference_node_id
                    and candidate.inference_gateway_session_id == connection.session_id
                )
            ]
            if not self._routes_by_service[route.inference_service_id]:
                self._routes_by_service.pop(route.inference_service_id, None)
            if route.routing_model_id:
                named = self._routes_by_routing_model_id[route.routing_model_id]
                self._routes_by_routing_model_id[route.routing_model_id] = [
                    candidate
                    for candidate in named
                    if not (
                        candidate.inference_node_id == connection.inference_node_id
                        and candidate.inference_gateway_session_id == connection.session_id
                    )
                ]
                if not self._routes_by_routing_model_id[route.routing_model_id]:
                    self._routes_by_routing_model_id.pop(route.routing_model_id, None)
        connection.routes = {}


def _model_phrase(route: GatewayRoute) -> str:
    return f" (model {route.routing_model_id})" if route.routing_model_id else ""


def _transport_endpoint(invocation_metadata) -> str | None:
    """The transport endpoint's request listener the tunnel call named, or None."""
    for key, value in invocation_metadata or ():
        if key.lower() == TUNNEL_ENDPOINT_METADATA_KEY:
            text = value.decode("ascii", "replace") if isinstance(value, bytes) else value
            return text.strip() or None
    return None


def _address_for_log(client_address: str | None) -> str:
    return client_address if client_address is not None else "an address the edge did not forward"


#: Waits one heartbeat interval: ``asyncio.sleep`` in production, a test's own gate in
#: tests.
HeartbeatWait = Callable[[float], Awaitable[None]]


class InferenceTunnelService(pb_grpc.InferenceTunnelServiceServicer):
    """The tunnel's gRPC service, served as plaintext HTTP/2 behind the control plane's
    edge proxy. ``security`` authenticates every tunnel before it is registered: the
    certificate the edge forwarded with the call must name the node the hello claims,
    and be issued and not revoked (``inference_node_authentication``).

    ``heartbeat_interval_seconds``, ``clock`` and ``wait`` are the heartbeat's timing:
    production keeps the defaults, tests drive them.
    """

    def __init__(
        self,
        registry: InferenceTunnelRegistry,
        security: InferenceApiTunnelSecurity,
        *,
        api_gateway_control_plane_node_id: uuid.UUID | None = None,
        heartbeat_interval_seconds: float = HEARTBEAT_INTERVAL_SECONDS,
        clock: Callable[[], float] = time.monotonic,
        wait: HeartbeatWait = asyncio.sleep,
    ) -> None:
        self._registry = registry
        self._metrics = registry.metrics
        self._security = security
        # The control-plane machine this API gateway runs on (CONTROL_PLANE_NODE_ID),
        # which identifies it: named in every welcome, and checked against the machine
        # each hello meant to reach. None only where no machine runs it (a test).
        self._api_gateway_control_plane_node_id = api_gateway_control_plane_node_id
        self._heartbeat_interval_seconds = heartbeat_interval_seconds
        self._clock = clock
        self._wait = wait
        # Authorization is continuous: every refresh of the control plane's records
        # checks each open tunnel again, and every announced route is checked against
        # the replicas the control plane wants on that node.
        registry.authorize_routes_with(security.route_refusal)
        registry.know_deployed_models_by(security.deployed_routing_model_ids)
        security.add_refresh_observer(self._end_sessions_no_longer_authenticated)

    async def _end_sessions_no_longer_authenticated(self) -> None:
        await self._registry.end_sessions_no_longer_authenticated(self._security)

    async def ConnectInference(
        self,
        request_iterator: AsyncIterator[pb.NodeTunnelMessage],
        context: aio.ServicerContext,
    ) -> AsyncIterator[pb.GatewayTunnelMessage]:
        invocation_metadata = context.invocation_metadata()
        client_address = forwarded_client_address(invocation_metadata)
        try:
            first = await anext(request_iterator)
        except StopAsyncIteration:
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "TunnelHello must be first")
        if first.WhichOneof("payload") != "hello" or not first.hello.inference_node_id:
            await context.abort(
                grpc.StatusCode.INVALID_ARGUMENT,
                "TunnelHello with inference_node_id must be first",
            )
        try:
            presented = presented_certificate(invocation_metadata)
            inference_node_id = self._security.authenticate(
                presented, first.hello.inference_node_id
            )
        except TunnelRefusal as refusal:
            logger.warning(
                "Refused an inference API tunnel from %s claiming inference node %s: %s",
                _address_for_log(client_address),
                first.hello.inference_node_id,
                refusal.message,
            )
            await _abort_with_refusal(context, refusal)
        dialed = first.hello.dialed_control_plane_node_id
        if (
            dialed
            and self._api_gateway_control_plane_node_id is not None
            and dialed != str(self._api_gateway_control_plane_node_id)
        ):
            refusal = reached_another_api_gateway(
                self._api_gateway_control_plane_node_id, dialed, client_address
            )
            logger.warning(
                "Refused an inference API tunnel from inference node %s: %s",
                inference_node_id,
                refusal.message,
            )
            await _abort_with_refusal(context, refusal)
        connection = ConnectedInferenceNode(
            inference_node_id=inference_node_id,
            session_id=str(uuid.uuid4()),
            presented=presented,
            claimed_inference_node_id=first.hello.inference_node_id,
            client_address=client_address,
            transport_endpoint=_transport_endpoint(invocation_metadata),
        )
        connection.last_received_at = self._clock()
        await self._registry.register(connection)
        inbound = asyncio.create_task(self._receive(request_iterator, connection))
        heartbeat: asyncio.Task[None] | None = None
        # How the session ended, as this side saw it: a stream the node half-closed and
        # drained is a clean close; anything else (the RPC cancelled under us, a read that
        # raised, a node silent for too long) is the transport going away, whose own words
        # ride the detail.
        reason = TunnelSessionEndReason.CONNECTION_LOST
        detail: str | None = None
        ending: asyncio.Task[None] | None = None

        async def withdraw() -> None:
            nonlocal reason, detail
            for task in (inbound, heartbeat):
                if task is not None and not task.done():
                    task.cancel()
            if heartbeat is not None:
                await asyncio.gather(heartbeat, return_exceptions=True)
            inbound_outcome = (await asyncio.gather(inbound, return_exceptions=True))[0]
            if (
                isinstance(inbound_outcome, BaseException)
                and not isinstance(inbound_outcome, asyncio.CancelledError)
                and connection.ended_by is None
                and connection.silent_for is None
            ):
                reason = TunnelSessionEndReason.CONNECTION_LOST
                detail = f"{type(inbound_outcome).__name__}: {inbound_outcome}"
            if self._registry.shutting_down:
                reason = TunnelSessionEndReason.GATEWAY_SHUTDOWN
            await self._registry.unregister(connection, reason, detail)

        async def end_session() -> None:
            """Stop the session's tasks and withdraw it, counting its end, exactly once.
            A session the gateway ends itself is withdrawn before the node reads the
            status that ends it, so nothing routes over it after the node was told.
            Shielded: a server stopping with no grace may cancel this handler again
            while it ends the session, and the end must still be counted."""
            nonlocal ending
            if ending is None:
                ending = asyncio.create_task(withdraw())
            await asyncio.shield(ending)

        try:
            yield pb.GatewayTunnelMessage(
                welcome=pb.TunnelWelcome(
                    inference_gateway_session_id=connection.session_id,
                    max_concurrent_requests=MAX_CONCURRENT_REQUESTS,
                    max_message_bytes=MAX_MESSAGE_BYTES,
                    api_gateway_control_plane_node_id=(
                        str(self._api_gateway_control_plane_node_id)
                        if self._api_gateway_control_plane_node_id is not None
                        else ""
                    ),
                )
            )
            heartbeat = asyncio.create_task(self._heartbeat(connection))
            while (message := await connection.outbound.get()) is not None:
                yield message
            if connection.ended_by is not None:
                reason = TunnelSessionEndReason.NO_LONGER_AUTHENTICATED
                detail = connection.ended_by.message
                await end_session()
                await _abort_with_refusal(context, connection.ended_by)
            if connection.silent_for is not None:
                detail = connection.silent_for
                await end_session()
                await context.abort(grpc.StatusCode.UNAVAILABLE, connection.silent_for)
            await inbound
            reason = TunnelSessionEndReason.INFERENCE_NODE_CLOSED
        except BaseException as exc:
            if connection.ended_by is None and connection.silent_for is None:
                detail = f"{type(exc).__name__}: {exc}" if str(exc) else type(exc).__name__
            raise
        finally:
            await end_session()

    async def _heartbeat(self, connection: ConnectedInferenceNode) -> None:
        """Send a ``TunnelHeartbeat`` every interval, and end the session when nothing at
        all arrived from the node for ``HEARTBEAT_MISSES_BEFORE_DEAD`` intervals."""
        dead_after_seconds = self._heartbeat_interval_seconds * HEARTBEAT_MISSES_BEFORE_DEAD
        sequence = 0
        while True:
            await self._wait(self._heartbeat_interval_seconds)
            silent_seconds = self._clock() - connection.last_received_at
            if silent_seconds >= dead_after_seconds:
                connection.silent_for = (
                    f"The API gateway received nothing from inference node "
                    f"{connection.inference_node_id} for {silent_seconds:.0f} seconds "
                    f"(it sends a heartbeat every {self._heartbeat_interval_seconds:g} "
                    "seconds) and ended its inference API tunnel session; the inference "
                    "node connects again on its own once it can reach the control plane."
                )
                connection.outbound.put_nowait(None)
                return
            sequence += 1
            await connection.outbound.put(
                pb.GatewayTunnelMessage(heartbeat=pb.TunnelHeartbeat(sequence=sequence))
            )

    async def _receive(
        self,
        request_iterator: AsyncIterator[pb.NodeTunnelMessage],
        connection: ConnectedInferenceNode,
    ) -> None:
        try:
            async for message in request_iterator:
                connection.last_received_at = self._clock()
                payload = message.WhichOneof("payload")
                if payload == "heartbeat":
                    # Its arrival is the whole message: the time above is what the
                    # heartbeat task reads.
                    continue
                if payload == "route_set":
                    try:
                        result = await self._registry.replace_routes(connection, message.route_set)
                    except ValueError as exc:
                        await connection.outbound.put(
                            pb.GatewayTunnelMessage(
                                route_set_result=pb.InferenceGatewayRouteSetResult(
                                    route_set_revision=message.route_set.route_set_revision,
                                    routes=[
                                        pb.InferenceGatewayRouteResult(
                                            inference_service_id=route.inference_service_id,
                                            inference_service_replica_id=(
                                                route.inference_service_replica_id
                                            ),
                                            phase=management_pb.INFERENCE_GATEWAY_ROUTE_PHASE_FAILED,
                                            message=str(exc),
                                            error=pb.TunnelError(
                                                code="stale-inference-gateway-route-set",
                                                message=str(exc),
                                                retryable=False,
                                            ),
                                        )
                                        for route in message.route_set.routes
                                    ],
                                )
                            )
                        )
                    else:
                        await connection.outbound.put(
                            pb.GatewayTunnelMessage(route_set_result=result)
                        )
        finally:
            connection.outbound.put_nowait(None)
