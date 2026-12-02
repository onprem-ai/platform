"""The API gateway's one outbound client builder: a service of the control
plane is never reached through the operator's proxy, no caller can supply the
two settings the builder owns, and every other option reaches the client
unchanged, a transport a test injects included (issues #350 and #348)."""

import asyncio
import socket
from collections.abc import AsyncIterator, Iterator
from contextlib import asynccontextmanager, contextmanager

import httpx
import pytest

from api_gateway.outbound_http import internal_service_http_client

#: The one response every destination below answers with, so a test that connects
#: proves it reached the server and read its answer.
_OK_RESPONSE = (
    b"HTTP/1.1 200 OK\r\n"
    b"content-type: text/plain\r\n"
    b"content-length: 2\r\n"
    b"connection: close\r\n"
    b"\r\n"
    b"ok"
)

#: The proxy variables an environment-trusting client reads, upper and lower, so
#: the test leaves none of them able to route the request another way.
_PROXY_VARIABLES = (
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "ALL_PROXY",
    "http_proxy",
    "https_proxy",
    "all_proxy",
)
_NO_PROXY_VARIABLES = ("NO_PROXY", "no_proxy")


@asynccontextmanager
async def _destination_server() -> AsyncIterator[str]:
    """A one-request plain-HTTP server on 127.0.0.1: a service of the control
    plane, as the gateway's destinations answer on the compose network."""
    async def answer(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        await reader.readuntil(b"\r\n\r\n")
        writer.write(_OK_RESPONSE)
        await writer.drain()
        writer.close()
        await writer.wait_closed()

    server = await asyncio.start_server(answer, "127.0.0.1", 0)
    port = server.sockets[0].getsockname()[1]
    try:
        yield f"http://127.0.0.1:{port}"
    finally:
        server.close()
        await server.wait_closed()


@contextmanager
def _unreachable_proxy() -> Iterator[str]:
    """A proxy address no connection can reach: a loopback port this test holds
    bound and never listens on, so every connect is refused at once and no other
    process can take the port meanwhile."""
    holder = socket.socket()
    holder.bind(("127.0.0.1", 0))
    port = holder.getsockname()[1]
    try:
        yield f"http://127.0.0.1:{port}"
    finally:
        holder.close()


async def test_a_service_of_the_control_plane_is_never_reached_through_the_operator_proxy(
    monkeypatch,
) -> None:
    with _unreachable_proxy() as proxy_url:
        for name in _PROXY_VARIABLES:
            monkeypatch.setenv(name, proxy_url)
        for name in _NO_PROXY_VARIABLES:
            monkeypatch.delenv(name, raising=False)
        async with _destination_server() as url:
            # The control: with the proxy in the environment, a client that
            # trusts the environment cannot reach the server.
            env_trusting = httpx.AsyncClient()
            async with env_trusting:
                with pytest.raises(httpx.ConnectError):
                    await env_trusting.get(url)
            # A service of the control plane is reached anyway: its client never
            # uses the operator's proxy.
            client = internal_service_http_client()
            async with client:
                response = await client.get(url)
            assert response.status_code == 200
            assert response.text == "ok"


async def test_the_builder_refuses_the_two_settings_it_owns() -> None:
    for option in ("verify", "trust_env"):
        # The same value the builder would set is refused too: the setting is
        # the builder's, whatever the caller asks for.
        for value in (False, True):
            with pytest.raises(TypeError) as refusal:
                internal_service_http_client(**{option: value})
            message = str(refusal.value)
            assert "internal_service_http_client" in message
            assert option in message
            assert "Remove the argument" in message


async def test_every_other_option_reaches_the_client_unchanged() -> None:
    transport = httpx.MockTransport(lambda request: httpx.Response(200, text="___probe___"))

    client = internal_service_http_client(
        transport=transport,
        timeout=httpx.Timeout(8.0),
        headers={"x-probe": "___probe___"},
        follow_redirects=False,
        limits=httpx.Limits(max_connections=None, max_keepalive_connections=256),
    )
    async with client:
        assert (await client.get("http://127.0.0.1:1/___probe___")).text == "___probe___"
        assert client.timeout == httpx.Timeout(8.0)
        assert client.headers["x-probe"] == "___probe___"
        assert client.follow_redirects is False
        assert client.trust_env is False
