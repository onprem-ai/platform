"""The outbound proxy on the Configuration page (GET and POST
/api/config/outbound-proxy, issue #348, decision E9): the saved proxy and the
operator's own exceptions, read from the environment the control plane's own clients
read, the sign-in never shown; and the check of every outside destination the control
plane itself reaches, each destination answered for itself, any TLS-verified answer
counting as reached, with the report a failure writes and the next step for its
reason -- the message laid out as one operator message, its report id in the
answer's own field, and the Report line in the log, the one surface that shows the
message without that field. The check needs the write permission, because it sends
the proxy's credentials and traffic outside the machine."""

import logging
import ssl
import tempfile
import uuid
from collections.abc import AsyncIterator
from pathlib import Path
from types import SimpleNamespace
from typing import Any

import httpx
import pytest
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.scratch import scratch_directory_for
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.error_reports.store import get_error_report
from control_plane.outbound_proxy import (
    ALWAYS_ADDED_NO_PROXY_NAMES,
    proxy_address_to_complete,
    redacted_proxy_address,
)
from control_plane.outbound_http import AsyncHttpClient, external_http_client
from control_plane.package_store import MemoryPackageStore
from control_plane.permissions import Role
from control_plane.settings_api import (
    config_router,
    outbound_destination_check_client,
)
from tests.control_plane.accounts import account
from tests.control_plane.operator_message_support import assert_is_operator_layout
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

GET_PATH = "/api/config/outbound-proxy"
CHECK_PATH = "/api/config/outbound-proxy/check-destinations"

#: The proxy variables the environment-trusting clients read, upper and lower, so the
#: fixture leaves none of them able to change what a test proves.
_PROXY_ENVIRONMENT_VARIABLES = (
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "ALL_PROXY",
    "http_proxy",
    "https_proxy",
    "all_proxy",
)

#: The addresses of the three destinations, unmistakably not real, as the fixture
#: points the control plane's own settings at them.
SOFTWARE_RELEASE_SERVER_URL = "https://software-release-server.___probe___.test"
LICENSE_SERVER_URL = "https://license-server.___probe___.test/v1/entitlement"
MODEL_STORAGE_URL = "https://model-storage.___probe___.test"


async def _no_package_collection(error_report_id: str) -> None:
    """A collector that never runs: the reports stay in the test database."""
    del error_report_id


@pytest.fixture
async def outbound_proxy_api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    """The Configuration page's outbound proxy routes, the three destinations pointed
    at addresses a test answers in process, the proxy environment empty, and error
    reports written into the test database (their package files into the test's own
    scratch directory) so a failed check's report is a row and a package the test can
    read. An administrator is signed in; a test overrides that."""
    for name in _PROXY_ENVIRONMENT_VARIABLES:
        monkeypatch.delenv(name, raising=False)
    for name in ("NO_PROXY", "no_proxy"):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.setattr(settings, "software_release_url", SOFTWARE_RELEASE_SERVER_URL)
    monkeypatch.setattr(settings, "license_server_entitlement_url", LICENSE_SERVER_URL)
    monkeypatch.setattr(settings, "model_storage_api_url", MODEL_STORAGE_URL)
    # The scratch directory the report packages are written into: the test's own,
    # never this machine's shared temporary directory.
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "outbound-proxy.sqlite"
    )
    configure_error_reports(
        database_sessions=session_factory,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_no_package_collection,
    )
    application = FastAPI()
    application.include_router(config_router)
    application.dependency_overrides[require_user] = lambda: account(
        "___probe___admin", Role.ADMINISTRATOR, user_id=uuid.uuid4()
    )
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as client:
        yield SimpleNamespace(client=client, sessions=session_factory, app=application)
    configure_error_reports()
    await database_engine.dispose()


def _destinations_answer(
    application: FastAPI,
    answers: dict[str, httpx.Response | Exception],
) -> None:
    """Answer the destination checks in process: each checked address's answer (or
    the failure it raises), on the pool ``external_http_client`` builds -- the same
    builder the route's own client uses, with the fake as its transport, which the
    builder accepts unchanged."""

    def answer(request: httpx.Request) -> httpx.Response:
        result = answers[str(request.url)]
        if isinstance(result, Exception):
            raise result
        return result

    async def override() -> AsyncIterator[AsyncHttpClient]:
        client = await external_http_client(transport=httpx.MockTransport(answer))
        try:
            yield client
        finally:
            await client.aclose()

    application.dependency_overrides[outbound_destination_check_client] = override


def _destination(answer: dict[str, Any], destination: str) -> dict[str, Any]:
    """One destination's row out of a check's answer."""
    return next(row for row in answer["destinations"] if row["destination"] == destination)


async def _the_check(outbound_proxy_api) -> dict[str, Any]:
    """The check's answer body, as the page sends it: no parameters."""
    response = await outbound_proxy_api.client.post(CHECK_PATH, json={})
    assert response.status_code == status.HTTP_200_OK, response.text
    return response.json()


async def test_the_view_shows_the_proxy_with_its_sign_in_redacted_and_the_operators_own_list(
    outbound_proxy_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv("HTTPS_PROXY", "http://user:secret@10.0.0.9:3128")
    # The list the compose file would hand the process: the operator's entries, then
    # its own always-added names, with an empty entry where no exception is saved.
    monkeypatch.setenv(
        "NO_PROXY",
        ",mirror.example.test,.internal.example.test,localhost,127.0.0.1,::1,postgres,"
        "redis,object-storage,object-storage-init,garage,object-storage-copy,catalog-git,"
        "victoria-metrics,vmalert,vmalertmanager,directory-preparation,init,backend,"
        "api-gateway,update-sidecar,container-admission-control,machine-address-detector,"
        "edge-certificate-writer,inference-node-transport-endpoint,edge",
    )

    response = await outbound_proxy_api.client.get(GET_PATH)

    assert response.status_code == status.HTTP_200_OK, response.text
    assert response.json() == {
        "cp_backend_instance_id": str(settings.cp_backend_instance_id),
        "proxy_url": "http://[REDACTED]@10.0.0.9:3128",
        "proxy_exceptions": ["mirror.example.test", ".internal.example.test"],
        "change_command": "sudo onprem-ai-ctl config apply",
    }
    # The sign-in never reaches any surface: not in the answer, not in the log.
    assert "secret" not in response.text


async def test_the_view_without_a_proxy_answers_null_and_an_empty_list(
    outbound_proxy_api,
) -> None:
    response = await outbound_proxy_api.client.get(GET_PATH)

    assert response.status_code == status.HTTP_200_OK, response.text
    body = response.json()
    assert body["proxy_url"] is None
    assert body["proxy_exceptions"] == []
    assert body["change_command"] == "sudo onprem-ai-ctl config apply"


async def test_the_view_redacts_a_proxy_address_written_without_a_scheme(
    outbound_proxy_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv("HTTPS_PROXY", "user:secret@10.0.0.9:3128")

    response = await outbound_proxy_api.client.get(GET_PATH)

    assert response.json()["proxy_url"] == "[REDACTED]@10.0.0.9:3128"
    assert "secret" not in response.text


@pytest.mark.parametrize(
    "password", ["___probe___pw", "a/___probe___pw", "a@___probe___pw", "a ___probe___pw", "a://___probe___pw", "x" * 300 + "___probe___pw"]
)
@pytest.mark.parametrize("scheme", ["http://", "HTTP://", ""])
def test_a_password_nobody_encoded_is_never_shown(scheme: str, password: str) -> None:
    address = f"{scheme}user:{password}@proxy.example.test:3128"
    assert redacted_proxy_address(address) == f"{scheme}[REDACTED]@proxy.example.test:3128"
    assert proxy_address_to_complete(address) == f"{scheme}<user>:<password>@proxy.example.test:3128"


def test_the_stripped_names_are_the_names_the_compose_file_adds() -> None:
    """The view strips exactly what the release's compose file adds to NO_PROXY
    beside the operator's exceptions: the loopback addresses and every service of
    the stack. A service that joins the compose file joins the list there and here,
    so the list the operator sees stays theirs."""
    compose_template = (
        Path(__file__).resolve().parents[4] / "control" / "deploy" / "compose.template.yaml"
    )
    no_proxy_line = next(
        line
        for line in compose_template.read_text(encoding="utf-8").splitlines()
        if line.startswith("  NO_PROXY: &outbound-no-proxy")
    )
    _setting, always_added = no_proxy_line.split("${NO_PROXY:-},", maxsplit=1)

    assert set(always_added.strip().split(",")) == set(ALWAYS_ADDED_NO_PROXY_NAMES)


async def test_the_check_answers_each_destination_on_its_own(outbound_proxy_api) -> None:
    """Every outside destination the control plane itself reaches is checked and
    answered separately, whatever its answer's status: a TLS-verified answer of any
    status is a reached destination, and the one that failed is the one that says
    so."""
    _destinations_answer(
        outbound_proxy_api.app,
        {
            SOFTWARE_RELEASE_SERVER_URL: httpx.Response(200, text="ok"),
            LICENSE_SERVER_URL: httpx.Response(404),
            MODEL_STORAGE_URL: httpx.ConnectError(
                "[Errno 111] Connection refused (connection to model-storage failed)"
            ),
        },
    )

    answer = await _the_check(outbound_proxy_api)

    assert answer["cp_backend_instance_id"] == str(settings.cp_backend_instance_id)
    assert answer["through_proxy"] is False
    assert [row["destination"] for row in answer["destinations"]] == [
        "software-release-server",
        "license-server",
        "model-storage",
    ]
    release_server = _destination(answer, "software-release-server")
    license_server = _destination(answer, "license-server")
    model_storage = _destination(answer, "model-storage")
    assert release_server["checked_url"] == SOFTWARE_RELEASE_SERVER_URL
    assert license_server["checked_url"] == LICENSE_SERVER_URL
    assert model_storage["checked_url"] == MODEL_STORAGE_URL
    assert release_server["reachable"] is True
    assert release_server["error_report_id"] is None
    assert "answered HTTP 200" in release_server["message"]
    # Any status counts: the 404 proves the connection and the certificate.
    assert license_server["reachable"] is True
    assert "answered HTTP 404" in license_server["message"]
    assert model_storage["reachable"] is False
    assert model_storage["message"].split("\n")[0] == (
        "The control plane could not reach the model storage at "
        "model-storage.___probe___.test."
    )
    assert_is_operator_layout(model_storage["message"])
    assert model_storage["error_report_id"] is not None


async def test_a_proxy_that_requires_a_sign_in_names_the_install_command(
    outbound_proxy_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The 407 a proxy answers a tunnel request with: the next step adds the proxy's
    user name and password through the install command, the one way the setting
    changes. The sign-in reaches no surface: neither the answer nor the report the
    failure writes, whose stack trace holds the address as a local of the check."""
    monkeypatch.setenv("HTTPS_PROXY", "http://user:secret@10.0.0.9:3128")
    _destinations_answer(
        outbound_proxy_api.app,
        {
            SOFTWARE_RELEASE_SERVER_URL: httpx.Response(200, text="ok"),
            LICENSE_SERVER_URL: httpx.ProxyError("407 Proxy Authentication Required"),
            MODEL_STORAGE_URL: httpx.Response(200, text="ok"),
        },
    )

    answer = await _the_check(outbound_proxy_api)
    license_server = _destination(answer, "license-server")
    report_id = license_server["error_report_id"]

    assert answer["through_proxy"] is True
    assert license_server["reachable"] is False
    # The message is the operator layout: the proxy's 407 as the Cause, the
    # install command that adds the sign-in as the Fix step. The answer's message
    # carries no Report line -- its error_report_id field holds the id.
    assert_is_operator_layout(license_server["message"])
    assert license_server["message"].split("\n")[0] == (
        "The control plane could not reach the license server through the proxy."
    )
    assert "407" in license_server["message"]
    assert (
        "write HTTPS_PROXY=http://user:password@<host>:<port> in "
        "/etc/onprem-ai/control-plane/config.env" in license_server["message"]
    )
    assert "Run sudo onprem-ai-ctl config apply" in license_server["message"]
    assert "--outbound-proxy-url" not in license_server["message"]
    assert "Report:" not in license_server["message"]
    # The proxy's sign-in is never shown, not even in the reason it refused.
    assert "secret" not in license_server["message"]
    assert report_id is not None
    await drain_seed_tasks()

    stack_trace = (scratch_directory_for(report_id) / "stack_trace.txt").read_text(
        encoding="utf-8"
    )
    assert "secret" not in stack_trace
    assert "http://[REDACTED]@10.0.0.9:3128" in stack_trace


async def test_a_failed_destination_logs_its_message_with_the_report_id(
    outbound_proxy_api, caplog
) -> None:
    """The log line is the one surface that shows the message without the answer's
    report-id field, so it is the one that carries the Report line with the id the
    check's report returned."""
    _destinations_answer(
        outbound_proxy_api.app,
        {
            SOFTWARE_RELEASE_SERVER_URL: httpx.Response(200, text="ok"),
            LICENSE_SERVER_URL: httpx.ProxyError("407 Proxy Authentication Required"),
            MODEL_STORAGE_URL: httpx.Response(200, text="ok"),
        },
    )
    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        answer = await _the_check(outbound_proxy_api)
    license_server = _destination(answer, "license-server")
    report_id = license_server["error_report_id"]
    assert report_id is not None
    assert "Report:" not in license_server["message"]

    logged = next(
        record.getMessage()
        for record in caplog.records
        if record.getMessage().startswith(
            "The check of the outbound destinations failed at license-server"
        )
    )
    assert_is_operator_layout(logged.split(": ", 1)[1])
    assert logged.endswith(f"\nReport:  {report_id}")


async def test_a_certificate_the_control_plane_does_not_trust_names_the_folder_and_the_restart(
    outbound_proxy_api,
) -> None:
    _destinations_answer(
        outbound_proxy_api.app,
        {
            SOFTWARE_RELEASE_SERVER_URL: httpx.Response(200, text="ok"),
            LICENSE_SERVER_URL: httpx.Response(200, text="ok"),
            MODEL_STORAGE_URL: httpx.ConnectError(
                "[SSL: CERTIFICATE_VERIFY_FAILED] certificate verify failed: "
                "unable to get local issuer certificate"
            ),
        },
    )

    answer = await _the_check(outbound_proxy_api)
    model_storage = _destination(answer, "model-storage")

    assert model_storage["reachable"] is False
    assert_is_operator_layout(model_storage["message"])
    assert model_storage["message"].split("\n")[0] == (
        "The model storage at model-storage.___probe___.test presented a certificate "
        "the control plane does not trust."
    )
    assert "trusted-certificate-authorities/" in model_storage["message"]
    assert "sudo onprem-ai-ctl restart" in model_storage["message"]
    assert model_storage["error_report_id"] is not None


async def test_a_certificate_failure_in_the_cause_chain_is_known(
    outbound_proxy_api,
) -> None:
    """The verification error arrives as the cause of the connection error on a real
    connection, not in its text: the same next step is named for it."""
    verification_failure = httpx.ConnectError("connection to model-storage failed")
    verification_failure.__cause__ = ssl.SSLCertVerificationError(
        "certificate verify failed: self-signed certificate in certificate chain"
    )
    _destinations_answer(
        outbound_proxy_api.app,
        {
            SOFTWARE_RELEASE_SERVER_URL: httpx.Response(200, text="ok"),
            LICENSE_SERVER_URL: httpx.Response(200, text="ok"),
            MODEL_STORAGE_URL: verification_failure,
        },
    )

    answer = await _the_check(outbound_proxy_api)
    model_storage = _destination(answer, "model-storage")

    assert model_storage["reachable"] is False
    assert "trusted-certificate-authorities/" in model_storage["message"]


async def test_a_failed_destination_writes_one_report_per_destination_and_reason(
    outbound_proxy_api,
) -> None:
    """Two destinations failing for two reasons write two reports, each reachable in
    the error report list under its id; the same failure again joins the report it
    already wrote instead of writing another, while another destination keeps its
    own."""
    _destinations_answer(
        outbound_proxy_api.app,
        {
            SOFTWARE_RELEASE_SERVER_URL: httpx.Response(200, text="ok"),
            LICENSE_SERVER_URL: httpx.ProxyError("407 Proxy Authentication Required"),
            MODEL_STORAGE_URL: httpx.ConnectError(
                "[SSL: CERTIFICATE_VERIFY_FAILED] certificate verify failed: "
                "unable to get local issuer certificate"
            ),
        },
    )
    first = await _the_check(outbound_proxy_api)
    await drain_seed_tasks()

    first_license_report = _destination(first, "license-server")["error_report_id"]
    first_model_storage_report = _destination(first, "model-storage")["error_report_id"]
    assert first_license_report is not None
    assert first_model_storage_report is not None
    assert first_license_report != first_model_storage_report

    second = await _the_check(outbound_proxy_api)
    assert _destination(second, "license-server")["error_report_id"] == first_license_report
    assert (
        _destination(second, "model-storage")["error_report_id"] == first_model_storage_report
    )

    async with outbound_proxy_api.sessions() as session:
        license_report = await get_error_report(session, first_license_report)
        model_storage_report = await get_error_report(session, first_model_storage_report)
    assert license_report is not None
    assert license_report.involved_object_ids["destination"] == "license-server"
    assert license_report.error.code == "outbound-destination-proxy-authentication-required"
    assert model_storage_report is not None
    assert model_storage_report.involved_object_ids["destination"] == "model-storage"
    assert model_storage_report.error.code == "outbound-destination-certificate-untrusted"


async def test_the_check_says_through_the_proxy_when_the_proxy_setting_is_in_effect(
    outbound_proxy_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv("HTTPS_PROXY", "http://10.0.0.9:3128")
    _destinations_answer(
        outbound_proxy_api.app,
        {
            SOFTWARE_RELEASE_SERVER_URL: httpx.Response(200, text="ok"),
            LICENSE_SERVER_URL: httpx.Response(200, text="ok"),
            MODEL_STORAGE_URL: httpx.Response(503),
        },
    )

    answer = await _the_check(outbound_proxy_api)

    assert answer["through_proxy"] is True
    assert all(row["reachable"] for row in answer["destinations"])


async def test_the_check_refuses_a_body_with_fields(outbound_proxy_api) -> None:
    response = await outbound_proxy_api.client.post(
        CHECK_PATH, json={"destination": "license-server"}
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


async def test_the_check_needs_the_write_permission_because_it_sends_credentials_outside(
    outbound_proxy_api,
) -> None:
    """Reading the proxy settings is a read; the check is not: it sends the proxy's
    credentials and traffic outside the machine, so an account that may read the
    settings is refused the check with the permission and the roles that hold it."""
    operator = account("___probe___operator", Role.OPERATOR, user_id=uuid.uuid4())
    outbound_proxy_api.app.dependency_overrides[require_user] = lambda: operator

    view = await outbound_proxy_api.client.get(GET_PATH)
    check = await outbound_proxy_api.client.post(CHECK_PATH, json={})

    assert view.status_code == status.HTTP_200_OK, view.text
    assert check.status_code == status.HTTP_403_FORBIDDEN
    assert "settings:write" in check.text
