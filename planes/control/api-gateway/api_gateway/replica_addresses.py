"""Loopback addresses for routable replicas, for programs that dial ``address:port``.

The inference API tunnel reaches a replica by its id, through the inference node that
holds it; a program written for a network of servers (the llm-d router's endpoint picker
is the one this gateway runs) reaches a server by an address and a port instead. This
module gives every routable replica one address of its own on the loopback network
(``127.77.x.y``: Linux routes all of ``127.0.0.0/8`` to the loopback interface, with no
configuration), and serves HTTP on port ``REPLICA_ADDRESS_PORT`` at each one, forwarding
every request through the inference API tunnel to that replica. Nothing here knows which
program dials the addresses; ``endpoint_picker`` is one reader of the address book and of
the endpoints file this module writes.

- **One address per replica, stable while it stays routable.** A replica keeps its
  address across route set revisions and reconnects of its inference node; the address
  is freed when the replica leaves the route table, and reused only after every other
  address of the range was handed out once.
- **Nothing published.** The addresses exist only inside this process's network
  namespace (the gateway's container); no port is published and nothing outside the
  container can dial one.
- **A request on an address is the gateway's own read**, not a client's: it travels with
  ``client_request=False``, like the KV cache poll, so a session that ends under it does
  not count as an interrupted client request.
"""

from __future__ import annotations

import asyncio
import contextlib
import ipaddress
import logging
import os
import tempfile
from collections.abc import Callable
from pathlib import Path
from typing import TYPE_CHECKING

import h11
from pydantic import BaseModel, ConfigDict

if TYPE_CHECKING:
    # Types only: the route table (tunnel.py) owns an address book and imports this
    # module, so this module must not import it back at run time.
    from api_gateway.tunnel import GatewayRoute, InferenceTunnelRegistry

logger = logging.getLogger("uvicorn.error")

#: The loopback network the replica addresses come from: 65 534 addresses, far more
#: than the replicas one gateway routes to. Its first and last address are never handed
#: out, so no replica sits on the network or broadcast address of the range.
REPLICA_ADDRESS_NETWORK = ipaddress.IPv4Network("127.77.0.0/16")

#: The port every replica address serves HTTP on.
REPLICA_ADDRESS_PORT = 8000

#: The largest request body a replica address accepts. The programs dialing these
#: addresses read metrics and send small control requests; inference requests reach a
#: replica through the gateway's public routes.
MAX_REPLICA_ADDRESS_REQUEST_BYTES = 1024 * 1024

#: How long one request on a replica address may wait for its response head. A read
#: through the tunnel answers in milliseconds; this bound keeps a stalled path from
#: holding a connection of the dialing program open for the tunnel's whole timeout.
REPLICA_ADDRESS_REQUEST_DEADLINE_SECONDS = 10.0

#: The HTTP headers a replica address never passes on, whichever side sent them.
_CONNECTION_HEADERS = frozenset(
    {b"connection", b"keep-alive", b"proxy-connection", b"transfer-encoding", b"upgrade",
     b"te", b"host", b"content-length"}
)

_STRICT = ConfigDict(extra="forbid", frozen=True, strict=True)


class ReplicaAddress(BaseModel):
    """One routable replica's loopback address."""

    model_config = _STRICT

    address: str
    inference_service_id: str
    inference_service_replica_id: str
    routing_model_id: str

    @property
    def endpoint(self) -> str:
        """``address:port``, the form the endpoint picker names an endpoint in."""
        return f"{self.address}:{REPLICA_ADDRESS_PORT}"


class _EndpointsFileEntry(BaseModel):
    model_config = _STRICT

    name: str
    address: str
    port: str
    labels: dict[str, str]


class _EndpointsFile(BaseModel):
    model_config = _STRICT

    endpoints: list[_EndpointsFileEntry]


class ReplicaAddressBook:
    """Which loopback address each routable replica has.

    ``assign`` is called by the route table (``InferenceTunnelRegistry``) under its lock,
    with the complete set of routable replicas after every change, so the book always
    matches the route table: a replica gets its address in the same step it becomes
    routable and loses it in the same step it stops being routable. Lookups by address
    and by replica id are plain dictionary reads.
    """

    def __init__(self, network: ipaddress.IPv4Network = REPLICA_ADDRESS_NETWORK) -> None:
        self._network = network
        self._by_replica_id: dict[str, ReplicaAddress] = {}
        self._by_address: dict[str, ReplicaAddress] = {}
        # The next host number to try; it walks the whole range before it wraps, so a
        # freed address is handed out again as late as possible.
        self._next_host = 1
        self._host_count = network.num_addresses - 2
        self._observers: list[Callable[[], None]] = []

    def add_observer(self, observer: Callable[[], None]) -> None:
        """Call ``observer`` (synchronously, under the route table's lock: it must only
        note that something changed) after every change of the book."""
        self._observers.append(observer)

    def assign(self, routes: list[GatewayRoute]) -> None:
        """Make the book match ``routes``, the complete set of routable replicas."""
        wanted = {route.inference_service_replica_id: route for route in routes}
        changed = False
        for replica_id in list(self._by_replica_id):
            if replica_id not in wanted:
                freed = self._by_replica_id.pop(replica_id)
                del self._by_address[freed.address]
                changed = True
        for replica_id, route in wanted.items():
            current = self._by_replica_id.get(replica_id)
            if (
                current is not None
                and current.routing_model_id == route.routing_model_id
                and current.inference_service_id == route.inference_service_id
            ):
                continue
            address = current.address if current is not None else self._free_address()
            entry = ReplicaAddress(
                address=address,
                inference_service_id=route.inference_service_id,
                inference_service_replica_id=replica_id,
                routing_model_id=route.routing_model_id,
            )
            self._by_replica_id[replica_id] = entry
            self._by_address[address] = entry
            changed = True
        if changed:
            for observer in self._observers:
                observer()

    def _free_address(self) -> str:
        for _attempt in range(self._host_count):
            host = self._next_host
            self._next_host = 1 if self._next_host >= self._host_count else self._next_host + 1
            address = str(self._network.network_address + host)
            if address not in self._by_address:
                return address
        raise RuntimeError(
            f"Every one of the {self._host_count} replica addresses in {self._network} is "
            "taken; the API gateway cannot give one more routable replica an address"
        )

    def of_replica(self, inference_service_replica_id: str) -> ReplicaAddress | None:
        return self._by_replica_id.get(inference_service_replica_id)

    def at_endpoint(self, endpoint: str) -> ReplicaAddress | None:
        """The replica at ``address:port``, or None when that is no replica's endpoint."""
        address, separator, port = endpoint.rpartition(":")
        if not separator or port != str(REPLICA_ADDRESS_PORT):
            return None
        return self._by_address.get(address)

    def all(self) -> list[ReplicaAddress]:
        return sorted(self._by_replica_id.values(), key=lambda entry: entry.address)


def render_endpoints_file(addresses: list[ReplicaAddress]) -> str:
    """The endpoints file the endpoint picker's ``file-discovery`` plugin reads: one
    endpoint per replica, named by its replica id, labeled with its model name and its
    inference service. JSON, which the plugin reads as it reads YAML (it converts YAML
    to JSON first)."""
    document = _EndpointsFile(
        endpoints=[
            _EndpointsFileEntry(
                name=entry.inference_service_replica_id,
                address=entry.address,
                port=str(REPLICA_ADDRESS_PORT),
                labels={
                    "routing_model_id": entry.routing_model_id,
                    "inference_service_id": entry.inference_service_id,
                },
            )
            for entry in addresses
        ]
    )
    return document.model_dump_json(indent=2) + "\n"


def write_endpoints_file(path: Path, text: str) -> None:
    """Replace ``path`` with ``text`` in one step: a temporary file in the same directory,
    renamed over it, so a reader never sees half a file (the ``file-discovery`` plugin
    reloads on the rename)."""
    descriptor, temporary = tempfile.mkstemp(prefix=f".{path.name}.", dir=path.parent)
    try:
        with os.fdopen(descriptor, "w", encoding="utf-8") as handle:
            handle.write(text)
        os.replace(temporary, path)
    except BaseException:
        with contextlib.suppress(FileNotFoundError):
            os.unlink(temporary)
        raise


class ReplicaAddressServer:
    """Serves HTTP on every replica address and keeps the endpoints file current.

    One asyncio server per address, opened when the replica gets its address and closed
    when it loses it. Each connection is HTTP/1.1 parsed with ``h11`` (the parser uvicorn
    itself uses), one request at a time, forwarded through the inference API tunnel to the
    replica at that address. ``run`` follows the address book until cancelled.
    """

    def __init__(
        self,
        *,
        registry: InferenceTunnelRegistry,
        book: ReplicaAddressBook,
        endpoints_file: Path,
    ) -> None:
        self._registry = registry
        self._book = book
        self._endpoints_file = endpoints_file
        self._servers: dict[str, asyncio.Server] = {}
        self._changed = asyncio.Event()
        book.add_observer(self._changed.set)
        #: How many reconciliations finished, and the condition notified after each: a
        #: waiter re-checks what it waits for after every one, so none is missed.
        self.reconciliations = 0
        self.reconciled = asyncio.Condition()

    async def run(self, ready: asyncio.Event | None = None) -> None:
        """Follow the address book until cancelled: bind every new address, close every
        freed one, rewrite the endpoints file. ``ready`` is set once the first
        reconciliation is done."""
        try:
            while True:
                self._changed.clear()
                await self._reconcile()
                async with self.reconciled:
                    self.reconciliations += 1
                    self.reconciled.notify_all()
                if ready is not None:
                    ready.set()
                await self._changed.wait()
        finally:
            for server in self._servers.values():
                server.close()
            for server in self._servers.values():
                await server.wait_closed()
            self._servers.clear()

    async def _reconcile(self) -> None:
        wanted = {entry.address for entry in self._book.all()}
        for address in [address for address in self._servers if address not in wanted]:
            server = self._servers.pop(address)
            server.close()
            await server.wait_closed()
        for address in sorted(wanted - set(self._servers)):
            try:
                self._servers[address] = await asyncio.start_server(
                    self._serve_connection, host=address, port=REPLICA_ADDRESS_PORT
                )
            except OSError as error:
                # The address book only hands out addresses of a loopback range nothing
                # else in this container binds: a refusal here is a broken invariant, and
                # the replica stays unreachable for the endpoint picker until it is fixed.
                raise RuntimeError(
                    f"The API gateway could not serve replica address "
                    f"{address}:{REPLICA_ADDRESS_PORT} ({type(error).__name__}): {error}"
                ) from error
        text = render_endpoints_file(self._book.all())
        await asyncio.to_thread(write_endpoints_file, self._endpoints_file, text)

    async def _serve_connection(
        self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter
    ) -> None:
        local_address = writer.get_extra_info("sockname")[0]
        connection = h11.Connection(h11.SERVER)
        try:
            while True:
                request, body = await _read_request(connection, reader)
                if request is None:
                    return
                await self._answer(local_address, request, body, connection, writer)
                if connection.our_state is h11.MUST_CLOSE or connection.their_state is h11.MUST_CLOSE:
                    return
                connection.start_next_cycle()
        except (h11.RemoteProtocolError, ConnectionError, asyncio.IncompleteReadError) as error:
            logger.debug("A connection to replica address %s ended: %s", local_address, error)
        finally:
            writer.close()
            with contextlib.suppress(ConnectionError):
                await writer.wait_closed()

    async def _answer(
        self,
        local_address: str,
        request: h11.Request,
        body: bytes,
        connection: h11.Connection,
        writer: asyncio.StreamWriter,
    ) -> None:
        entry = self._book.at_endpoint(f"{local_address}:{REPLICA_ADDRESS_PORT}")
        routed = (
            await self._registry.route_of_replica(entry.inference_service_replica_id)
            if entry is not None
            else None
        )
        if routed is None:
            await _send_plain(
                connection, writer, 503,
                f"No routable replica has the address {local_address} any more",
            )
            return
        route, tunnel_connection = routed
        try:
            response_head, response_body = await asyncio.wait_for(
                self._registry.forward(
                    route,
                    tunnel_connection,
                    method=request.method.decode("ascii"),
                    path=request.target.decode("latin-1"),
                    headers=[
                        (name.decode("latin-1"), value)
                        for name, value in request.headers
                        if name.lower() not in _CONNECTION_HEADERS
                    ],
                    body=body,
                    client_request=False,
                ),
                timeout=REPLICA_ADDRESS_REQUEST_DEADLINE_SECONDS,
            )
        except Exception as error:  # noqa: BLE001 -- answered whole to the dialing program
            await _send_plain(
                connection, writer, 502,
                f"Replica {route.inference_service_replica_id} could not be reached through "
                f"the inference API tunnel ({type(error).__name__}): {error}",
            )
            return
        try:
            writer.write(
                connection.send(
                    h11.Response(
                        status_code=response_head.status_code,
                        headers=[
                            (name.encode("latin-1"), value)
                            for name, value in response_head.headers
                            if name.lower().encode("latin-1") not in _CONNECTION_HEADERS
                        ]
                        + [(b"transfer-encoding", b"chunked")],
                    )
                )
            )
            async for chunk in response_body:
                if chunk:
                    writer.write(connection.send(h11.Data(data=chunk)))
                    await writer.drain()
            writer.write(connection.send(h11.EndOfMessage()))
            await writer.drain()
        finally:
            close = getattr(response_body, "aclose", None)
            if close is not None:
                await close()


async def _read_request(
    connection: h11.Connection, reader: asyncio.StreamReader
) -> tuple[h11.Request | None, bytes]:
    """The next request on the connection with its whole body, or (None, b"") when the
    peer closed it between requests."""
    request: h11.Request | None = None
    body = bytearray()
    while True:
        event = connection.next_event()
        if event is h11.NEED_DATA:
            data = await reader.read(65536)
            connection.receive_data(data)
            continue
        if isinstance(event, h11.ConnectionClosed):
            return None, b""
        if isinstance(event, h11.Request):
            request = event
        elif isinstance(event, h11.Data):
            body.extend(event.data)
            if len(body) > MAX_REPLICA_ADDRESS_REQUEST_BYTES:
                raise h11.RemoteProtocolError(
                    f"request body over the {MAX_REPLICA_ADDRESS_REQUEST_BYTES}-byte limit"
                )
        elif isinstance(event, h11.EndOfMessage):
            assert request is not None
            return request, bytes(body)


async def _send_plain(
    connection: h11.Connection, writer: asyncio.StreamWriter, status_code: int, message: str
) -> None:
    payload = message.encode("utf-8")
    writer.write(
        connection.send(
            h11.Response(
                status_code=status_code,
                headers=[
                    (b"content-type", b"text/plain; charset=utf-8"),
                    (b"content-length", str(len(payload)).encode("ascii")),
                ],
            )
        )
    )
    writer.write(connection.send(h11.Data(data=payload)))
    writer.write(connection.send(h11.EndOfMessage()))
    await writer.drain()


__all__ = [
    "MAX_REPLICA_ADDRESS_REQUEST_BYTES",
    "REPLICA_ADDRESS_NETWORK",
    "REPLICA_ADDRESS_PORT",
    "ReplicaAddress",
    "ReplicaAddressBook",
    "ReplicaAddressServer",
    "render_endpoints_file",
    "write_endpoints_file",
]
