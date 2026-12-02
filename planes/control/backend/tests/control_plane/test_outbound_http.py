"""The two outbound client builders: a destination outside the machine is reached
through the operator's certificate authorities in trusted-certificate-authorities/
-- the set loaded at start, so a file copied in is trusted after the restart that
loads the folder again -- and refused with a certificate error while that set lacks
the authority, a service of the control plane is never reached through the
operator's proxy, no caller can supply the two settings the builders own, and
importing the control plane injects truststore into the ssl module, with the
operator's authority still trusted through that context (issue #350's backstop for
libraries that build their own SSL context).

The certificate refusal is laid out as one operator message through the parts
``certificate_failure_layout`` returns (issue #350, decision C7, the message half):
the first line, the Cause lines and the Fix steps for exactly the failures whose
cause chain holds the SSL verification error, never for a connection refused for
another reason."""

import asyncio
import socket
import ssl
import subprocess
import sys
from collections.abc import AsyncIterator, Iterator
from contextlib import asynccontextmanager, contextmanager
from pathlib import Path

import httpx
import pytest
import truststore

import control_plane
from control_plane.config import settings
from control_plane.outbound_http import (
    certificate_failure_layout,
    external_http_client,
    internal_service_http_client,
)
from control_plane.smoke_test_failures import operator_message
from control_plane.trusted_certificate_authorities import (
    load_trusted_certificate_authorities_at_start,
    ssl_context,
)
from tests.control_plane.operator_certificate_support import OperatorCertificateAuthority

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


def _trusted_folder(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    """The trusted-certificate-authorities folder, as the release's compose file
    mounts it into the control plane: the settings point at a folder this test
    fills and empties."""
    folder = tmp_path / "trusted-certificate-authorities"
    folder.mkdir()
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(folder))
    return folder


def _destination_tls_context(
    tmp_path: Path, authority: OperatorCertificateAuthority
) -> ssl.SSLContext:
    """A server whose certificate the operator's certificate authority signed: the
    chain it presents (leaf, intermediate, root) and the leaf's key."""
    _, chain, key = authority.server_certificate(["127.0.0.1"])
    certificate_path = tmp_path / "server-chain.pem"
    key_path = tmp_path / "server-key.pem"
    certificate_path.write_text(chain, encoding="ascii")
    key_path.write_text(key, encoding="ascii")
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certificate_path, key_path)
    return context


@asynccontextmanager
async def _destination_server(tls: ssl.SSLContext | None) -> AsyncIterator[str]:
    """A one-request HTTP server on 127.0.0.1: a destination outside the machine
    over TLS, a service of the control plane in plain HTTP."""
    async def answer(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        await reader.readuntil(b"\r\n\r\n")
        writer.write(_OK_RESPONSE)
        await writer.drain()
        writer.close()
        await writer.wait_closed()

    server = await asyncio.start_server(answer, "127.0.0.1", 0, ssl=tls)
    port = server.sockets[0].getsockname()[1]
    try:
        yield f"{'https' if tls is not None else 'http'}://127.0.0.1:{port}"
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


async def test_a_destination_outside_the_machine_is_reached_through_the_operators_authority(
    tmp_path, monkeypatch
) -> None:
    authority = OperatorCertificateAuthority()
    folder = _trusted_folder(tmp_path, monkeypatch)
    async with _destination_server(_destination_tls_context(tmp_path, authority)) as url:
        # The folder is empty: the destination's authority is in neither the
        # system trust store nor the folder, and the connection is refused with
        # the certificate error and its reason intact.
        client = await external_http_client()
        async with client:
            with pytest.raises(httpx.ConnectError) as refusal:
                await client.get(url)
        assert "CERTIFICATE_VERIFY_FAILED" in str(refusal.value)

        # The operator copies the certificate authority's file into the folder.
        # Nothing changes until the restart: the builder never re-reads the
        # folder, so a client made now still refuses the connection.
        (folder / "operator-root.pem").write_text(authority.root_pem, encoding="ascii")
        before_restart = await external_http_client()
        async with before_restart:
            with pytest.raises(httpx.ConnectError) as still_refused:
                await before_restart.get(url)
        assert "CERTIFICATE_VERIFY_FAILED" in str(still_refused.value)

        # The restart, which the test performs as the start would: the load reads
        # the folder again, and the next client the builder makes trusts it.
        load_trusted_certificate_authorities_at_start()
        client = await external_http_client()
        async with client:
            response = await client.get(url)
        assert response.status_code == 200
        assert response.text == "ok"


async def test_a_service_of_the_control_plane_is_never_reached_through_the_operator_proxy(
    monkeypatch,
) -> None:
    with _unreachable_proxy() as proxy_url:
        for name in _PROXY_VARIABLES:
            monkeypatch.setenv(name, proxy_url)
        for name in _NO_PROXY_VARIABLES:
            monkeypatch.delenv(name, raising=False)
        async with _destination_server(None) as url:
            # The control: with the proxy in the environment, a client that
            # trusts the environment cannot reach the server.
            env_trusting = httpx.AsyncClient()
            async with env_trusting:
                with pytest.raises(httpx.ConnectError):
                    await env_trusting.get(url)
            # A service of the control plane is reached anyway: its client never
            # uses the operator's proxy.
            client = await internal_service_http_client()
            async with client:
                response = await client.get(url)
            assert response.status_code == 200
            assert response.text == "ok"


async def test_the_builders_refuse_the_two_settings_they_own() -> None:
    for builder in (external_http_client, internal_service_http_client):
        with pytest.raises(TypeError) as verify_refusal:
            await builder(verify=False)
        message = str(verify_refusal.value)
        assert builder.__name__ in message
        assert "verify" in message
        assert "Remove the argument" in message

        # The same value the builder would set is refused too: the setting is the
        # builder's, whatever the caller asks for.
        with pytest.raises(TypeError) as trust_refusal:
            await builder(trust_env=True)
        message = str(trust_refusal.value)
        assert builder.__name__ in message
        assert "trust_env" in message
        assert "Remove the argument" in message


async def test_every_other_option_reaches_the_client_unchanged() -> None:
    transport = httpx.MockTransport(lambda request: httpx.Response(200, text="___probe___"))

    client = await external_http_client(
        transport=transport,
        timeout=httpx.Timeout(9.0),
        headers={"x-probe": "___probe___"},
        follow_redirects=False,
    )
    async with client:
        assert (await client.get("http://127.0.0.1:1/___probe___")).text == "___probe___"
        assert client.timeout == httpx.Timeout(9.0)
        assert client.headers["x-probe"] == "___probe___"
        assert client.follow_redirects is False
        assert client.trust_env is True

    client = await internal_service_http_client(
        transport=transport,
        timeout=httpx.Timeout(8.0),
        headers={"x-probe": "___probe___"},
    )
    async with client:
        assert (await client.get("http://127.0.0.1:1/___probe___")).text == "___probe___"
        assert client.timeout == httpx.Timeout(8.0)
        assert client.headers["x-probe"] == "___probe___"
        assert client.trust_env is False


def test_importing_the_control_plane_injects_truststore_into_the_ssl_module() -> None:
    """A fresh interpreter, because this one imported the control plane (and so
    injected) long before this test ran. The package's ``__init__`` is the first
    thing every entry point loads -- uvicorn imports ``control_plane.main``,
    recovery and the migrations import the package -- so the injection is in
    place before any module of the control plane can build an ``ssl.SSLContext``
    of its own."""
    backend_directory = Path(control_plane.__file__).resolve().parents[1]

    answer = subprocess.run(
        [
            sys.executable,
            "-c",
            "import ssl\n"
            "import control_plane\n"
            "import truststore\n"
            "assert ssl.SSLContext is truststore.SSLContext, (\n"
            "    'importing the control plane did not make ssl.SSLContext the truststore class'\n"
            ")\n",
        ],
        capture_output=True,
        text=True,
        cwd=backend_directory,
        check=False,
    )

    assert answer.returncode == 0, f"the exit was {answer.returncode}: {answer.stderr}"


async def test_the_operators_authority_stays_trusted_through_the_truststore_context(
    tmp_path, monkeypatch
) -> None:
    """The backstop replaces the class every context is built from, never the
    trust the builder adds on top of it: the context ``external_http_client``
    verifies with is truststore's, and the operator's authority from the folder
    rides on it (``truststore.SSLContext`` loads it through
    ``load_verify_locations``, as before)."""
    authority = OperatorCertificateAuthority()
    folder = _trusted_folder(tmp_path, monkeypatch)
    (folder / "operator-root.pem").write_text(authority.root_pem, encoding="ascii")

    # The context the builder builds: truststore's class, because this process
    # imported the control plane, which injected it before anything else.
    assert isinstance(ssl_context(), truststore.SSLContext)

    async with _destination_server(_destination_tls_context(tmp_path, authority)) as url:
        client = await external_http_client()
        async with client:
            response = await client.get(url)
    assert response.status_code == 200
    assert response.text == "ok"


async def test_a_certificate_failure_lays_out_its_cause_and_fix(
    tmp_path, monkeypatch
) -> None:
    """The message half of issue #350's decision C7: a destination whose
    certificate this control plane does not trust is an expected error, and the
    layout parts name the destination, the SSL reason, the folder and the restart
    that applies the file -- rendering the operator layout whole when a caller
    has no first line of its own."""
    authority = OperatorCertificateAuthority()
    _trusted_folder(tmp_path, monkeypatch)
    async with _destination_server(_destination_tls_context(tmp_path, authority)) as url:
        client = await external_http_client()
        async with client:
            with pytest.raises(httpx.ConnectError) as refusal:
                await client.get(url)
    failure = certificate_failure_layout(refusal.value, "The license server")
    assert failure is not None
    assert failure.what == (
        "The license server presents a certificate this control plane does not trust."
    )
    # The SSL reason in short, never an empty pair of parentheses.
    assert failure.cause[0].startswith("the certificate did not verify (")
    assert failure.cause[0] != "the certificate did not verify ()"
    assert failure.cause[1] == (
        "a proxy inspects TLS on this network, or the server uses your own "
        "certificate authority"
    )
    assert failure.fix == [
        "Copy that certificate authority's PEM file into "
        "/etc/onprem-ai/trusted-certificate-authorities/ on the "
        "control plane's machine",
        "sudo onprem-ai-ctl restart",
    ]
    # The parts render the layout whole, one keyword line per part.
    rendered = operator_message(failure.what, failure.cause, failure.fix)
    assert rendered.split("\n")[0] == failure.what
    assert rendered.split("\n")[1] == f"Cause:   {failure.cause[0]}"


async def test_a_connection_refusal_gets_no_certificate_layout() -> None:
    """A connection refused for a reason other than the certificate is not the
    failure the layout answers: no parts, so the caller keeps its own message."""
    with _unreachable_proxy() as url:
        client = await external_http_client()
        async with client:
            with pytest.raises(httpx.ConnectError) as refusal:
                await client.get(url)
    assert certificate_failure_layout(refusal.value, "The license server") is None


def test_failures_without_a_verification_error_in_their_chain_get_no_layout() -> None:
    """The exceptions the call sites also catch -- a name that did not resolve, a
    value the caller could not use -- carry no certificate in their chain, so
    their messages stay as they were."""
    assert (
        certificate_failure_layout(ValueError("no certificate here"), "The destination")
        is None
    )
    assert (
        certificate_failure_layout(
            httpx.ConnectError("Name or service not known"), "The destination"
        )
        is None
    )
