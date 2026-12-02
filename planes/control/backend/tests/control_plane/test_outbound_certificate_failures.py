"""The message each external call site produces when a destination's certificate is
not trusted (issue #350, decision C7, the message half).

Every client ``external_http_client`` builds verifies TLS with the system trust
store plus the operator's certificate authorities loaded at start, so a
destination whose certificate chains to none of them is refused, and the operator
message that refusal becomes is laid out as one operator message: the site's own
first line, the certificate failure's Cause lines with the original error text,
and the folder on the control plane's machine and ``sudo onprem-ai-ctl restart``
as numbered Fix steps. A connection refused for any other reason keeps the message
it had.

Each destination is a TLS server in this process whose certificate comes from an
authority of the operator's (``OperatorCertificateAuthority``), with the trusted
folder set to the test's own empty folder: the certificate is untrusted exactly
as on a machine where the operator has not copied the authority's file in. The
refused destination is a loopback port the test holds bound and never listens
on, so the refusal is immediate and no wait exists in these tests."""

import functools
import http.server
import logging
import socket
import ssl
import threading
from collections.abc import Awaitable, Callable, Iterator
from contextlib import contextmanager
from pathlib import Path

import pytest
from fastapi import HTTPException

from control_plane.catalog import CatalogModelImage
from control_plane.config import settings
from control_plane.image_registry_sizes import image_download_bytes
from control_plane.license_validation import LicenseValidationError, LicenseValidationClient
from control_plane.model_storage import ModelStorageClient, ModelStorageTransientError
from control_plane.outbound_http import external_http_client
from control_plane.software_updates.routes import DistributionServiceClient
from control_plane.software_updates.update_api import GetNextUpdateRequest
from control_plane.trusted_certificate_authorities import (
    load_trusted_certificate_authorities_at_start,
)
from tests.control_plane.operator_certificate_support import OperatorCertificateAuthority
from tests.control_plane.operator_message_support import assert_is_operator_layout
from tests.control_plane.tls_http_server import TLSThreadingHTTPServer

#: A license key of the documented shape; the server never reads it.
LICENSE_KEY = "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"

#: The two reads a software update performs from the release server, as the
#: parametrizations name them, with the first line of the operator message each failure
#: starts with: the update API's answer, and the verification of one release's manifest.
DISTRIBUTION_SERVICE_READS = {
    "the next update": "Could not ask the release server",
    "the release manifest": "Could not reach the distribution service",
}


def _no_certificate_authorities_trusted(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The trusted folder as a machine where the operator has copied no certificate
    authority in: this test's own empty folder, loaded as the start loads it, so
    the destination's certificate is untrusted for every client this process
    builds (the autouse fixture unloaded the set an earlier test left)."""
    folder = tmp_path / "trusted-certificate-authorities"
    folder.mkdir()
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(folder))
    load_trusted_certificate_authorities_at_start()


@contextmanager
def _destination_with_an_untrusted_certificate(
    scratch: Path, authority: OperatorCertificateAuthority
) -> Iterator[str]:
    """One HTTPS destination whose certificate chains to ``authority``, on an
    ephemeral port of the loopback interface; the address, stopped with the
    block."""
    _, chain, key = authority.server_certificate(["127.0.0.1"])
    certificate_file = scratch / "destination-certificate.pem"
    key_file = scratch / "destination-key.pem"
    certificate_file.write_text(chain, encoding="ascii")
    key_file.write_text(key, encoding="ascii")

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self) -> None:  # noqa: N802 -- the base class's name
            body = b"{}"
            self.send_response(200)
            self.send_header("content-type", "application/json")
            self.send_header("content-length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, format: str, *args: object) -> None:  # noqa: A002
            return

    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certificate_file, key_file)
    server = TLSThreadingHTTPServer(("127.0.0.1", 0), Handler, context)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"https://127.0.0.1:{server.server_address[1]}"
    finally:
        server.shutdown()
        server.server_close()
        thread.join()


@contextmanager
def _refused_destination() -> Iterator[str]:
    """A loopback port this test holds bound and never listens on: every
    connection is refused at once, the connection failure that is not a
    certificate failure."""
    holder = socket.socket()
    holder.bind(("127.0.0.1", 0))
    port = holder.getsockname()[1]
    try:
        yield f"https://127.0.0.1:{port}"
    finally:
        holder.close()


async def _read_from_the_distribution_service(
    client: DistributionServiceClient, read: str
) -> object:
    """One of the two reads a software update performs from the release server, as
    the parametrization names it."""
    reads: dict[str, Callable[[], Awaitable[object]]] = {
        "the next update": functools.partial(
            client.get_next_update,
            GetNextUpdateRequest(channel="stable", control_planes=[], inference_nodes=[]),
        ),
        "the release manifest": functools.partial(
            client.fetch_release_manifest, "5.5.0"
        ),
    }
    return await reads[read]()


async def _license_key() -> str | None:
    return LICENSE_KEY


# -- The license check ---------------------------------------------------------------


async def test_the_license_check_names_the_destination_the_folder_and_the_restart(
    tmp_path, monkeypatch
) -> None:
    authority = OperatorCertificateAuthority()
    _no_certificate_authorities_trusted(tmp_path, monkeypatch)
    with _destination_with_an_untrusted_certificate(tmp_path, authority) as url:
        http_client = await external_http_client()
        async with http_client:
            client = LicenseValidationClient(http_client, entitlement_url=url)
            with pytest.raises(LicenseValidationError) as refusal:
                await client.validate(LICENSE_KEY)
    message = str(refusal.value)
    assert_is_operator_layout(message)
    # The first line says what failed; the original exception detail stays (error
    # transparency); the Cause lines name the destination and the SSL reason.
    assert message.split("\n")[0] == "Cannot reach the license server."
    assert "ConnectError" in message
    assert (
        "The license server presents a certificate this control plane does not trust."
        in message
    )
    # The Fix steps: the folder on the control plane's machine, and the restart.
    assert "/etc/onprem-ai/trusted-certificate-authorities" in message
    assert "sudo onprem-ai-ctl restart" in message
    assert refusal.value.status_code == 502


async def test_a_refused_license_check_keeps_its_message(
    tmp_path, monkeypatch
) -> None:
    _no_certificate_authorities_trusted(tmp_path, monkeypatch)
    with _refused_destination() as url:
        http_client = await external_http_client()
        async with http_client:
            client = LicenseValidationClient(http_client, entitlement_url=url)
            with pytest.raises(LicenseValidationError) as refusal:
                await client.validate(LICENSE_KEY)
    message = str(refusal.value)
    assert "Cannot reach the license server" in message
    assert "ConnectError" in message
    assert "presents a certificate this control plane does not trust" not in message
    assert "/etc/onprem-ai/trusted-certificate-authorities/" not in message


# -- The software update check ------------------------------------------------------


@pytest.mark.parametrize("read", DISTRIBUTION_SERVICE_READS)
async def test_the_software_update_reads_name_the_destination_the_folder_and_the_restart(
    tmp_path, monkeypatch, read: str
) -> None:
    authority = OperatorCertificateAuthority()
    _no_certificate_authorities_trusted(tmp_path, monkeypatch)
    with _destination_with_an_untrusted_certificate(tmp_path, authority) as url:
        http_client = await external_http_client()
        async with http_client:
            client = DistributionServiceClient(http_client, base_url=url)
            with pytest.raises(HTTPException) as refusal:
                await _read_from_the_distribution_service(client, read)
    assert refusal.value.status_code == 502
    detail = str(refusal.value.detail)
    assert_is_operator_layout(detail)
    # The first line says what failed -- the read the parametrization names; the
    # original exception detail stays (error transparency); the Cause lines name
    # the destination and the SSL reason.
    assert detail.split("\n")[0].startswith(DISTRIBUTION_SERVICE_READS[read])
    if read == "the next update":
        # The update API's failure names the release server's address.
        assert f"({url})" in detail.split("\n")[0]
    assert detail.split("\n")[0].endswith(".")
    assert "ConnectError" in detail
    assert (
        "The distribution service presents a certificate this control plane does "
        "not trust." in detail
    )
    # The Fix steps: the folder on the control plane's machine, and the restart.
    assert "/etc/onprem-ai/trusted-certificate-authorities" in detail
    assert "sudo onprem-ai-ctl restart" in detail


@pytest.mark.parametrize("read", DISTRIBUTION_SERVICE_READS)
async def test_a_refused_software_update_read_keeps_its_message(
    tmp_path, monkeypatch, read: str
) -> None:
    _no_certificate_authorities_trusted(tmp_path, monkeypatch)
    with _refused_destination() as url:
        http_client = await external_http_client()
        async with http_client:
            client = DistributionServiceClient(http_client, base_url=url)
            with pytest.raises(HTTPException) as refusal:
                await _read_from_the_distribution_service(client, read)
    assert refusal.value.status_code == 502
    detail = str(refusal.value.detail)
    assert detail.startswith(DISTRIBUTION_SERVICE_READS[read])
    assert "ConnectError" in detail
    assert "presents a certificate this control plane does not trust" not in detail
    assert "/etc/onprem-ai/trusted-certificate-authorities/" not in detail


# -- Model storage ------------------------------------------------------------------


async def test_model_storage_names_the_destination_the_folder_and_the_restart(
    tmp_path, monkeypatch
) -> None:
    authority = OperatorCertificateAuthority()
    _no_certificate_authorities_trusted(tmp_path, monkeypatch)
    with _destination_with_an_untrusted_certificate(tmp_path, authority) as url:
        http_client = await external_http_client()
        async with http_client:
            client = ModelStorageClient(url, _license_key, http_client=http_client)
            with pytest.raises(ModelStorageTransientError) as refusal:
                await client.list_all("___probe___-llama-3")
    message = str(refusal.value)
    assert_is_operator_layout(message)
    # The first line says what failed; the original exception detail stays (error
    # transparency); the Cause lines name the destination and the SSL reason.
    assert message.split("\n")[0] == "Cannot reach the license server."
    assert "ConnectError" in message
    assert (
        "The license server presents a certificate this control plane does not trust."
        in message
    )
    # The Fix steps: the folder on the control plane's machine, and the restart.
    assert "/etc/onprem-ai/trusted-certificate-authorities" in message
    assert "sudo onprem-ai-ctl restart" in message


async def test_a_refused_model_storage_request_keeps_its_message(
    tmp_path, monkeypatch
) -> None:
    _no_certificate_authorities_trusted(tmp_path, monkeypatch)
    with _refused_destination() as url:
        http_client = await external_http_client()
        async with http_client:
            client = ModelStorageClient(url, _license_key, http_client=http_client)
            with pytest.raises(ModelStorageTransientError) as refusal:
                await client.list_all("___probe___-llama-3")
    message = str(refusal.value)
    assert "Cannot reach the license server" in message
    assert "ConnectError" in message
    assert "presents a certificate this control plane does not trust" not in message
    assert "/etc/onprem-ai/trusted-certificate-authorities/" not in message


# -- Image registry lookups ---------------------------------------------------------


async def test_an_image_registry_lookup_names_the_destination_the_folder_and_the_restart(
    tmp_path, monkeypatch, caplog
) -> None:
    caplog.set_level(logging.INFO, logger="uvicorn.error")
    authority = OperatorCertificateAuthority()
    _no_certificate_authorities_trusted(tmp_path, monkeypatch)
    with _destination_with_an_untrusted_certificate(tmp_path, authority) as url:
        registry_host = url.removeprefix("https://")
        image = CatalogModelImage(
            image_reference=f"{registry_host}/probe/engine:v1", expected_digest=None
        )
        http_client = await external_http_client()
        async with http_client:
            assert await image_download_bytes(http_client, image, "amd64") is None
    # The log line is the operator layout: its first line says what is unknown,
    # its Cause lines carry the destination, the SSL reason and the original
    # exception detail (error transparency), and its Fix steps the folder and the
    # restart.
    logged = next(
        record.getMessage()
        for record in caplog.records
        if record.getMessage().startswith("The download size of model image")
    )
    assert_is_operator_layout(logged)
    assert logged.split("\n")[0] == (
        f"The download size of model image {image.image_reference} is unknown, "
        "so the download's space check leaves it out."
    )
    assert "ConnectError" in logged
    assert (
        f"The image registry {registry_host} presents a certificate this control "
        "plane does not trust." in logged
    )
    assert "/etc/onprem-ai/trusted-certificate-authorities" in logged
    assert "sudo onprem-ai-ctl restart" in logged


async def test_a_refused_image_registry_lookup_keeps_its_reason(
    tmp_path, monkeypatch, caplog
) -> None:
    caplog.set_level(logging.INFO, logger="uvicorn.error")
    _no_certificate_authorities_trusted(tmp_path, monkeypatch)
    with _refused_destination() as url:
        registry_host = url.removeprefix("https://")
        image = CatalogModelImage(
            image_reference=f"{registry_host}/probe/engine:v1", expected_digest=None
        )
        http_client = await external_http_client()
        async with http_client:
            assert await image_download_bytes(http_client, image, "amd64") is None
    # Only the lookup's own line: the folder's load at the start of the test logs
    # "Trusting 0 certificate authorities from <the folder>", which names the path.
    lookup = "\n".join(
        record.getMessage()
        for record in caplog.records
        if "The download size of model image" in record.getMessage()
    )
    assert lookup
    assert "ConnectError" in lookup
    assert "presents a certificate this control plane does not trust" not in lookup
    assert "/etc/onprem-ai/trusted-certificate-authorities/" not in lookup
