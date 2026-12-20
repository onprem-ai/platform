"""Tests for control-plane timezone and API gateway endpoint settings."""

from collections.abc import AsyncIterator
from pathlib import Path
from unittest.mock import AsyncMock

import pytest
import uuid
from datetime import UTC, datetime
from fastapi import FastAPI, status
import httpx
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.api_gateway_health import get_api_gateway_health_client
from control_plane.auth import require_user
from control_plane.certificate_authority import ensure_root
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.models import (
    ControlPlaneEndpointRow,
    ControlPlaneNodeRow,
    ControlPlaneSettingsRow,
    ControlPlaneTopologyRow,
    InferenceNodeRow,
)
from control_plane.notifications import INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED
from control_plane.settings_api import (
    config_router,
    ensure_control_plane_settings,
    gateway_router,
)

from tests.control_plane.machine_address_support import this_machine_row
from tests.control_plane.model_weight_test_support import inference_node_row
from control_plane.stored_moments import as_utc
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role


_HEALTHY = httpx.Response(200, json={"status": "ok"})
#: What the fake API gateway answers its health check with; a test replaces it.
_gateway_health: dict[str, httpx.Response | Exception] = {"answer": _HEALTHY}
_gateway_health_requests: list[str] = []


def _fake_gateway_health(request: httpx.Request) -> httpx.Response:
    _gateway_health_requests.append(str(request.url))
    answer = _gateway_health["answer"]
    if isinstance(answer, Exception):
        raise answer
    return answer


async def _with_root(tmp_path: Path, monkeypatch: pytest.MonkeyPatch, session_factory) -> None:
    """The control plane's root certificate, which the desired state's trust bundle
    carries."""
    encryption_key = tmp_path / "config-encryption-key"
    encryption_key.write_text("___probe___-config-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_key))
    await ensure_root(session_factory)


@pytest.fixture
async def settings_api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "settings.sqlite"
    )
    await _with_root(tmp_path, monkeypatch, session_factory)

    application = FastAPI()
    application.include_router(config_router)
    application.include_router(gateway_router)

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with session_factory() as session:
            yield session

    admin = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: admin
    # The API gateway's /healthz, answered in process: healthy unless a test sets
    # gateway_health to another answer.
    async with httpx.AsyncClient(transport=httpx.MockTransport(_fake_gateway_health)) as health:
        application.dependency_overrides[get_api_gateway_health_client] = lambda: health
        async with AsyncClient(
            transport=ASGITransport(app=application),
            base_url="http://test",
        ) as client:
            yield client, session_factory

    _gateway_health["answer"] = _HEALTHY
    await database_engine.dispose()


@pytest.fixture
async def inference_node_endpoints_api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    """The settings app plus the notification bus the endpoint store announces on, over
    a database holding the control plane's root certificate."""
    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "inference-node-endpoints.sqlite"
    )
    await _with_root(tmp_path, monkeypatch, session_factory)

    application = FastAPI()
    application.include_router(config_router)
    notification_bus = AsyncMock()
    application.state.control_plane_notification_bus = notification_bus

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with session_factory() as session:
            yield session

    admin = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: admin

    async with AsyncClient(
        transport=ASGITransport(app=application),
        base_url="http://test",
    ) as client:
        yield client, session_factory, notification_bus

    await database_engine.dispose()


@pytest.mark.asyncio
async def test_timezone_defaults_to_utc_and_persists(settings_api) -> None:
    client, session_factory = settings_api

    initial_response = await client.get("/api/config/system")
    update_response = await client.put(
        "/api/config/system",
        json={"timezone": "Europe/Zurich"},
    )

    assert initial_response.json() == {"timezone": "UTC", "software_update_channel": "stable"}
    assert update_response.status_code == 200
    assert update_response.json() == {"timezone": "Europe/Zurich", "software_update_channel": "stable"}
    async with session_factory() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        assert row is not None
        assert row.timezone == "Europe/Zurich"


@pytest.mark.asyncio
async def test_system_config_rejects_removed_fields(settings_api) -> None:
    client, _session_factory = settings_api

    response = await client.put(
        "/api/config/system",
        json={"timezone": "UTC", "syslog_server": "logs.example.com"},
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


@pytest.mark.asyncio
async def test_system_config_rejects_unknown_timezone(settings_api) -> None:
    client, _session_factory = settings_api

    response = await client.put("/api/config/system", json={"timezone": "Mars/Olympus"})

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "Unknown IANA timezone" in response.text


@pytest.mark.asyncio
async def test_both_gateway_base_urls_are_normalized_and_returned_by_endpoints(settings_api) -> None:
    client, session_factory = settings_api

    update_response = await client.put(
        "/api/config/api-gateway-endpoints",
        json={
            "api_gateway_public_base_url": "https://api.example.com/gateway/",
            "api_gateway_lan_base_url": "http://192.168.1.20:8450/",
            "api_gateway_lan_base_url_mode": "manual",
        },
    )
    endpoints_response = await client.get("/api/gateway/endpoints")

    assert update_response.status_code == 200
    assert update_response.json() == {
        "api_gateway_public_base_url": "https://api.example.com/gateway",
        "api_gateway_lan_base_url": "http://192.168.1.20:8450",
        "api_gateway_lan_base_url_mode": "manual",
    }
    # The same names the settings carry, so an operator tracing a URL from the /apis
    # page to the database meets one spelling of it the whole way.
    assert endpoints_response.json() == {
        "api_gateway_lan_base_url": "http://192.168.1.20:8450",
        "api_gateway_lan_base_url_mode": "manual",
        "api_gateway_public_base_url": "https://api.example.com/gateway",
        # 'manual' mode detects nothing.
        "api_gateway_lan_base_url_detected": None,
        "api_gateway_lan_base_url_detection_unavailable_reason": None,
    }
    async with session_factory() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        assert row is not None
        assert row.api_gateway_public_base_url == "https://api.example.com/gateway"
        assert row.api_gateway_lan_base_url == "http://192.168.1.20:8450"
        assert row.api_gateway_lan_base_url_mode == "manual"


#: The name a browser may open the admin UI under: a public name, no LAN address at
#: all. The control plane never derives an address from it.
BROWSER_HOST = "platform-admin-demo.example.test"


@pytest.mark.asyncio
async def test_the_lan_url_mode_defaults_to_automatic(settings_api) -> None:
    """A fresh installation detects the LAN URL; manual entry is the option. Before the
    machine-address-detector service wrote its file there is no LAN URL, and the reason
    names the service and the way out."""
    client, _session_factory = settings_api

    config_response = await client.get("/api/config/api-gateway-endpoints")
    endpoints_response = await client.get("/api/gateway/endpoints")

    assert config_response.json() == {
        "api_gateway_public_base_url": None,
        "api_gateway_lan_base_url": None,
        "api_gateway_lan_base_url_mode": "automatic",
    }
    payload = endpoints_response.json()
    assert payload["api_gateway_lan_base_url"] is None
    assert payload["api_gateway_lan_base_url_mode"] == "automatic"
    assert payload["api_gateway_public_base_url"] is None
    assert payload["api_gateway_lan_base_url_detected"] is None
    reason = payload["api_gateway_lan_base_url_detection_unavailable_reason"]
    assert "machine-address-detector" in reason
    assert "enter the LAN URL manually" in reason


@pytest.mark.asyncio
async def test_the_detected_lan_url_is_this_machines_lan_address_on_the_inference_port(
    settings_api, monkeypatch: pytest.MonkeyPatch, machine_addresses_file
) -> None:
    """This machine's own network address, as the machine-address-detector service
    detected it, on the inference port (443, omitted); detected by the control plane, so
    it works on a computer whose browser does not trust the inference port's
    certificate."""
    client, _session_factory = settings_api
    machine_addresses_file.write("192.0.2.20", ["192.0.2.20", "172.17.0.1"])

    default_port = (await client.get("/api/gateway/endpoints")).json()
    machine_addresses_file.write("fd00::5", ["fd00::5"])
    monkeypatch.setattr(settings, "inference_port", 8444)
    other_port = (await client.get("/api/gateway/endpoints")).json()

    assert default_port["api_gateway_lan_base_url_detected"] == "https://192.0.2.20"
    assert default_port["api_gateway_lan_base_url_detection_unavailable_reason"] is None
    assert other_port["api_gateway_lan_base_url_detected"] == "https://[fd00::5]:8444"


@pytest.mark.asyncio
async def test_the_browsers_host_header_never_changes_the_detected_lan_url(
    settings_api, machine_addresses_file
) -> None:
    """An administrator may open the admin UI under a public name; the LAN URL stays
    this machine's own network address, whatever the Host header says."""
    client, _session_factory = settings_api
    machine_addresses_file.write("192.0.2.20", ["192.0.2.20"])

    without_host = await client.get("/api/gateway/endpoints")
    with_public_host = await client.get(
        "/api/gateway/endpoints", headers={"Host": f"{BROWSER_HOST}:3443"}
    )
    with_loopback_host = await client.get(
        "/api/gateway/endpoints", headers={"Host": "127.0.0.1:3443"}
    )

    assert without_host.json()["api_gateway_lan_base_url_detected"] == "https://192.0.2.20"
    assert with_public_host.json() == without_host.json()
    assert with_loopback_host.json() == without_host.json()
    assert BROWSER_HOST not in with_public_host.text


@pytest.mark.asyncio
async def test_a_machine_without_a_lan_address_gets_a_reason_not_a_lan_url(
    settings_api, machine_addresses_file
) -> None:
    client, _session_factory = settings_api
    machine_addresses_file.write(None, ["172.17.0.1"])

    payload = (await client.get("/api/gateway/endpoints")).json()

    assert payload["api_gateway_lan_base_url_detected"] is None
    reason = payload["api_gateway_lan_base_url_detection_unavailable_reason"]
    assert "no default route" in reason
    assert "enter the LAN URL manually" in reason


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("answer", "expected_detail"),
    [
        (httpx.ConnectError("___probe___ connection refused"), "___probe___ connection refused"),
        (httpx.Response(503, text="___probe___ starting"), "HTTP 503 (___probe___ starting)"),
        (httpx.Response(200, json={"status": "___probe___down"}), "___probe___down"),
    ],
)
async def test_a_gateway_that_does_not_answer_gets_a_reason_not_a_lan_url(
    settings_api, answer: httpx.Response | Exception, expected_detail: str, machine_addresses_file
) -> None:
    """The control plane asks the API gateway's health itself; when the gateway does
    not answer healthy, the page shows why, with the complete detail, and no URL."""
    client, _session_factory = settings_api
    machine_addresses_file.write("192.0.2.20", ["192.0.2.20"])
    _gateway_health["answer"] = answer

    payload = (await client.get("/api/gateway/endpoints")).json()

    assert payload["api_gateway_lan_base_url_detected"] is None
    reason = payload["api_gateway_lan_base_url_detection_unavailable_reason"]
    assert expected_detail in reason
    assert "Check that the API gateway is running" in reason
    assert _gateway_health_requests[-1] == f"{settings.api_gateway_http_url.rstrip('/')}/healthz"


@pytest.mark.asyncio
async def test_saving_one_gateway_url_leaves_the_other_as_it_is(settings_api) -> None:
    """The PUT saves the fields the body names. A caller updating the LAN URL must not
    silently blank the public one, and a body that sets ``null`` resets only the field
    it names -- ``exclude_unset`` is the difference between those two."""
    client, session_factory = settings_api
    await client.put(
        "/api/config/api-gateway-endpoints",
        json={
            "api_gateway_public_base_url": "https://api.example.com",
            "api_gateway_lan_base_url": "http://192.168.1.20:8450",
            "api_gateway_lan_base_url_mode": "manual",
        },
    )

    # The mode is stored, so a caller naming only the URL keeps the manual mode.
    lan_only = await client.put(
        "/api/config/api-gateway-endpoints",
        json={"api_gateway_lan_base_url": "http://10.0.0.5:8450"},
    )
    cleared_public = await client.put(
        "/api/config/api-gateway-endpoints",
        json={"api_gateway_public_base_url": None},
    )

    assert lan_only.json()["api_gateway_public_base_url"] == "https://api.example.com"
    assert cleared_public.json() == {
        "api_gateway_public_base_url": None,
        "api_gateway_lan_base_url": "http://10.0.0.5:8450",
        "api_gateway_lan_base_url_mode": "manual",
    }
    async with session_factory() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        assert row is not None
        assert row.api_gateway_public_base_url is None
        assert row.api_gateway_lan_base_url == "http://10.0.0.5:8450"
        assert row.api_gateway_lan_base_url_mode == "manual"


@pytest.mark.asyncio
async def test_switching_to_automatic_clears_the_stored_lan_url(settings_api) -> None:
    """There is no manual statement to keep in automatic mode, and a stored value
    would be dead data a later switch back to 'manual' would resurrect."""
    client, session_factory = settings_api
    await client.put(
        "/api/config/api-gateway-endpoints",
        json={
            "api_gateway_lan_base_url": "http://192.168.1.20:8450",
            "api_gateway_lan_base_url_mode": "manual",
        },
    )

    switched = await client.put(
        "/api/config/api-gateway-endpoints",
        json={"api_gateway_lan_base_url_mode": "automatic"},
    )

    assert switched.status_code == 200
    assert switched.json()["api_gateway_lan_base_url"] is None
    assert switched.json()["api_gateway_lan_base_url_mode"] == "automatic"
    async with session_factory() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        assert row is not None
        assert row.api_gateway_lan_base_url is None
        assert row.api_gateway_lan_base_url_mode == "automatic"


@pytest.mark.asyncio
async def test_a_lan_url_is_refused_while_detection_is_automatic(settings_api) -> None:
    """A stored URL would be ignored in automatic mode, so saving one is refused
    with the operator-facing fix, not accepted and silently unused."""
    client, session_factory = settings_api

    refused = await client.put(
        "/api/config/api-gateway-endpoints",
        json={
            "api_gateway_lan_base_url": "http://192.168.1.20:8450",
            "api_gateway_lan_base_url_mode": "automatic",
        },
    )
    # The stored mode (automatic on a fresh installation) refuses it too: the
    # consistency rule is about the resulting mode, not only the named one.
    refused_by_stored_mode = await client.put(
        "/api/config/api-gateway-endpoints",
        json={"api_gateway_lan_base_url": "http://192.168.1.20:8450"},
    )

    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "detected automatically" in refused.text
    assert "api_gateway_lan_base_url_mode='manual'" in refused.text
    assert refused_by_stored_mode.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert refused_by_stored_mode.json()["detail"] == refused.json()["detail"]
    async with session_factory() as session:
        assert await session.get(ControlPlaneSettingsRow, 1) is None


@pytest.mark.asyncio
async def test_a_read_modify_write_round_trip_works_in_automatic_mode(settings_api) -> None:
    """GET hands back the automatic mode with a null LAN URL; PUTting that exact
    body back must succeed, or every read-modify-write caller would be refused."""
    client, _session_factory = settings_api
    get_response = await client.get("/api/config/api-gateway-endpoints")

    put_response = await client.put(
        "/api/config/api-gateway-endpoints",
        json=get_response.json(),
    )

    assert put_response.status_code == 200
    assert put_response.json() == get_response.json()


@pytest.mark.asyncio
@pytest.mark.parametrize("invalid_mode", ["auto", "Automatic", "detected", ""])
async def test_the_lan_url_mode_rejects_unknown_values(
    settings_api, invalid_mode: str
) -> None:
    client, _session_factory = settings_api

    response = await client.put(
        "/api/config/api-gateway-endpoints",
        json={"api_gateway_lan_base_url_mode": invalid_mode},
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "api_gateway_lan_base_url_mode" in response.text


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "field_name",
    ["api_gateway_public_base_url", "api_gateway_lan_base_url"],
)
@pytest.mark.parametrize(
    "invalid_url",
    [
        "api.example.com",
        "ftp://api.example.com",
        "https://user:secret@api.example.com",
        "https://api.example.com?token=secret",
        "https://api.example.com/#fragment",
    ],
)
async def test_each_gateway_base_url_rejects_invalid_values(
    settings_api, field_name: str, invalid_url: str
) -> None:
    """Both URLs are operator statements clients will paste into code, so both earn the
    same validation: absolute HTTP(S), no credentials, no query or fragment."""
    client, session_factory = settings_api
    body = {field_name: invalid_url}
    # The LAN URL is validated in manual mode; in automatic mode a different rule
    # (no URL at all) would refuse the body before this validation is reached.
    if field_name == "api_gateway_lan_base_url":
        body["api_gateway_lan_base_url_mode"] = "manual"

    response = await client.put("/api/config/api-gateway-endpoints", json=body)

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    async with session_factory() as session:
        assert await session.get(ControlPlaneSettingsRow, 1) is None






@pytest.mark.asyncio
async def test_control_plane_has_no_data_directories_endpoint(settings_api) -> None:
    client, _ = settings_api

    get_response = await client.get("/api/config/data-directories")
    put_response = await client.put("/api/config/data-directories", json={})

    assert get_response.status_code == status.HTTP_404_NOT_FOUND
    assert put_response.status_code == status.HTTP_404_NOT_FOUND


# --------------------------------------------------------------------------------------
# The node-facing endpoints: each control-plane machine's address for inference nodes,
# detected ('automatic': the machine's own LAN address, as its detector reported it into
# its row) or stated ('manual'), pushed to every node on the topology. The inference API
# tunnel and metrics URLs are derived from it, on the machine's inference port.
# --------------------------------------------------------------------------------------

THIS_MACHINE = str(settings.control_plane_node_id)


async def _register_this_machine(session_factory, lan_address: str | None = "192.0.2.45") -> None:
    """This machine's row, as registration leaves it: automatic, with its detector's
    LAN address reported."""
    async with session_factory() as session:
        session.add(this_machine_row(lan_address_detected=lan_address, hostname="cp-1"))
        await session.commit()


async def _add_machine(
    session_factory,
    hostname: str,
    *,
    mode: str = "automatic",
    address: str | None = None,
    lan_address: str | None = None,
    announced: list[tuple[str, int]] | None = None,
) -> uuid.UUID:
    """Another control-plane machine, with the endpoint rows it announces."""
    control_plane_node_id = uuid.uuid4()
    now = datetime.now(UTC)
    async with session_factory() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname=hostname,
                first_registered_at=now,
                last_registered_at=now,
                control_plane_address_mode=mode,
                control_plane_address=address,
                lan_address_detected=lan_address,
                lan_address_reported_at=now,
            )
        )
        await session.flush()
        for management_address, management_port in announced or []:
            session.add(
                ControlPlaneEndpointRow(
                    control_plane_node_id=control_plane_node_id,
                    management_address=management_address,
                    management_port=management_port,
                    enabled=True,
                    updated_at=now,
                )
            )
        await session.commit()
    return control_plane_node_id


def _this_machine(payload: dict) -> dict:
    return next(
        machine
        for machine in payload["control_plane_machines"]
        if machine["control_plane_node_id"] == THIS_MACHINE
    )


async def _enabled_endpoint_addresses(session_factory) -> list[str]:
    async with session_factory() as session:
        return sorted(
            await session.scalars(
                select(ControlPlaneEndpointRow.management_address).where(
                    ControlPlaneEndpointRow.enabled.is_(True)
                )
            )
        )


async def _put(client, body: dict, machine: str = THIS_MACHINE, **kwargs):
    return await client.put(
        "/api/config/inference-node-endpoints",
        json={"control_plane_node_id": machine, **body},
        **kwargs,
    )


@pytest.mark.asyncio
async def test_inference_node_endpoints_answer_this_machines_detected_lan_address(
    settings_api,
) -> None:
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    async with session_factory() as session:
        machine = await session.get(ControlPlaneNodeRow, settings.control_plane_node_id)
        assert machine is not None
        reported_at = as_utc(machine.lan_address_reported_at)
        assert reported_at is not None

    response = await client.get(
        "/api/config/inference-node-endpoints", headers={"Host": f"{BROWSER_HOST}:3443"}
    )

    assert response.status_code == 200, response.text
    assert response.json() == {
        "control_plane_machines": [
            {
                "control_plane_node_id": THIS_MACHINE,
                "hostname": "cp-1",
                "control_plane_address_mode": "automatic",
                "control_plane_address": None,
                "control_plane_address_detected": "192.0.2.45",
                "control_plane_address_detection_unavailable_reason": None,
                "lan_address_reported_at": reported_at.isoformat().replace("+00:00", "Z"),
                "control_plane_address_in_effect": "192.0.2.45",
                # host:port as inference nodes report it: the port always named.
                "control_plane_endpoint": "192.0.2.45:443",
                "address_change": None,
                "control_plane_address_warning": None,
            }
        ]
    }
    # The browser's address plays no part.
    assert BROWSER_HOST not in response.text


@pytest.mark.parametrize(
    ("address", "warned"),
    [
        ("127.0.0.1", True),
        ("127.0.1.1", True),
        ("::1", True),
        ("localhost", True),
        ("192.0.2.45", False),
        ("10.0.0.19", False),
        ("node-a.example.com", False),
        (None, False),
    ],
)
def test_a_loopback_address_in_effect_is_answered_with_a_warning(
    address: str | None, warned: bool
) -> None:
    """A fresh agent called a platform healthy whose inference node address was
    127.0.0.1, and found the problem only when asked how to add a second GPU server:
    the answer says it, with where to set another address."""
    from control_plane.settings_api import only_this_machine_reaches

    warning = only_this_machine_reaches(address)
    assert (warning is not None) is warned
    if warning is not None:
        assert "only an inference node on this machine" in warning
        assert "Configuration → Network → Inference node endpoints" in warning


@pytest.mark.asyncio
async def test_two_machines_answer_two_different_addresses(settings_api) -> None:
    """The defect #208 fixes: each machine announces its own address, so a topology of
    two machines holds two addresses, never one address twice."""
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    other = await _add_machine(
        session_factory,
        "cp-2",
        lan_address="192.0.2.46",
        announced=[("192.0.2.46", 8443)],
    )

    payload = (await client.get("/api/config/inference-node-endpoints")).json()

    by_machine = {
        machine["hostname"]: (
            machine["control_plane_address_in_effect"],
            machine["control_plane_endpoint"],
        )
        for machine in payload["control_plane_machines"]
    }
    assert by_machine == {
        "cp-1": ("192.0.2.45", "192.0.2.45:443"),
        # Another machine's port is the one its own endpoint row names.
        "cp-2": ("192.0.2.46", "192.0.2.46:8443"),
    }
    assert [machine["hostname"] for machine in payload["control_plane_machines"]] == [
        "cp-1",
        "cp-2",
    ]
    assert str(other) in payload["control_plane_machines"][1]["control_plane_node_id"]


@pytest.mark.asyncio
async def test_a_public_url_is_never_a_machines_address(settings_api) -> None:
    """The API gateway public base URL is one name for every machine, for API clients:
    it is no machine's address for inference nodes."""
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    stored = await client.put(
        "/api/config/api-gateway-endpoints",
        json={"api_gateway_public_base_url": "https://api.example.test/gateway"},
    )
    assert stored.status_code == 200, stored.text

    machine = _this_machine((await client.get("/api/config/inference-node-endpoints")).json())

    assert machine["control_plane_address_in_effect"] == "192.0.2.45"
    assert "api.example.test" not in str(machine)
    assert await _enabled_endpoint_addresses(session_factory) == []


@pytest.mark.asyncio
async def test_automatic_mode_without_a_detected_address_answers_the_machines_reason(
    settings_api,
) -> None:
    client, session_factory = settings_api
    async with session_factory() as session:
        row = this_machine_row(lan_address_detected=None, hostname="cp-1")
        row.lan_address_detection_unavailable_reason = (
            "This machine's network address has not been detected yet: the file "
            "/var/lib/onprem-ai/machine-addresses/machine-addresses.json does not exist. "
            "The machine-address-detector service writes it when it starts."
        )
        session.add(row)
        await session.commit()

    response = await client.get(
        "/api/config/inference-node-endpoints", headers={"Host": BROWSER_HOST}
    )

    assert response.status_code == 200, response.text
    machine = _this_machine(response.json())
    assert machine["control_plane_address_mode"] == "automatic"
    assert machine["control_plane_address_detected"] is None
    assert "machine-address-detector" in machine[
        "control_plane_address_detection_unavailable_reason"
    ]
    for derived in ("control_plane_address_in_effect", "control_plane_endpoint", "address_change"):
        assert machine[derived] is None
    assert BROWSER_HOST not in response.text


@pytest.mark.asyncio
async def test_storing_a_manual_address_derives_every_node_connection_on_the_inference_port(
    settings_api,
) -> None:
    client, session_factory = settings_api
    await _register_this_machine(session_factory)

    stored = await _put(
        client,
        {"control_plane_address_mode": "manual", "control_plane_address": " 192.168.0.245 "},
        headers={"Host": BROWSER_HOST},
    )

    assert stored.status_code == 200, stored.text
    machine = _this_machine(stored.json())
    assert machine["control_plane_address_mode"] == "manual"
    assert machine["control_plane_address"] == "192.168.0.245"
    # 'manual' mode reports no detection.
    assert machine["control_plane_address_detected"] is None
    assert machine["control_plane_address_detection_unavailable_reason"] is None
    assert machine["control_plane_address_in_effect"] == "192.168.0.245"
    assert machine["control_plane_endpoint"] == "192.168.0.245:443"
    assert machine["address_change"] is None
    async with session_factory() as session:
        row = await session.get(ControlPlaneNodeRow, settings.control_plane_node_id)
        assert row is not None
        assert row.control_plane_address_mode == "manual"
        assert row.control_plane_address == "192.168.0.245"
        # The address records this machine's endpoint on the topology, on the
        # inference port, so connected nodes learn where to dial.
        endpoint = (await session.scalars(select(ControlPlaneEndpointRow))).one()
        assert endpoint.management_address == "192.168.0.245"
        assert endpoint.management_port == 443
        assert endpoint.enabled is True
        topology = await session.get(ControlPlaneTopologyRow, 1)
        assert topology is not None
        assert topology.topology_revision == 1
    read_back = await client.get("/api/config/inference-node-endpoints")
    assert read_back.json() == stored.json()


@pytest.mark.asyncio
async def test_saving_another_machine_changes_only_its_setting_and_leaves_its_rows_to_it(
    inference_node_endpoints_api,
) -> None:
    """Only a machine writes its own endpoint rows (they name its inference port, and its
    certificates follow them): a save for another machine stores its setting, which that
    machine follows at its next heartbeat; this machine's address stays as it is."""
    client, session_factory, notification_bus = inference_node_endpoints_api
    await _register_this_machine(session_factory)
    other = await _add_machine(
        session_factory, "cp-2", lan_address="192.0.2.46", announced=[("192.0.2.46", 443)]
    )

    saved = await _put(
        client,
        {"control_plane_address_mode": "manual", "control_plane_address": "198.51.100.46"},
        machine=str(other),
    )

    assert saved.status_code == 200, saved.text
    machines = {machine["hostname"]: machine for machine in saved.json()["control_plane_machines"]}
    assert machines["cp-2"]["control_plane_address_in_effect"] == "198.51.100.46"
    # Not announced yet: the machine announces it within one heartbeat.
    assert machines["cp-2"]["control_plane_endpoint"] is None
    assert machines["cp-1"]["control_plane_address_in_effect"] == "192.0.2.45"
    assert await _enabled_endpoint_addresses(session_factory) == ["192.0.2.46"]
    notification_bus.publish_inference_node_state_changed.assert_not_awaited()


@pytest.mark.asyncio
async def test_an_unknown_machine_is_refused_with_where_to_find_one(settings_api) -> None:
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    unknown = uuid.uuid4()

    refused = await _put(
        client,
        {"control_plane_address_mode": "manual", "control_plane_address": "192.0.2.9"},
        machine=str(unknown),
    )

    assert refused.status_code == status.HTTP_404_NOT_FOUND
    detail = refused.json()["detail"]
    assert str(unknown) in detail
    assert "Configuration → Network → Inference node endpoints" in detail
    assert "control_plane_node_id" in detail


@pytest.mark.asyncio
async def test_saving_automatic_mode_records_the_detected_address_on_the_topology(
    settings_api,
) -> None:
    client, session_factory = settings_api
    await _register_this_machine(session_factory)

    saved = await _put(
        client, {"control_plane_address_mode": "automatic"}, headers={"Host": BROWSER_HOST}
    )

    assert saved.status_code == 200, saved.text
    assert _this_machine(saved.json())["control_plane_address_detected"] == "192.0.2.45"
    assert await _enabled_endpoint_addresses(session_factory) == ["192.0.2.45"]
    assert BROWSER_HOST not in saved.text


@pytest.mark.asyncio
async def test_another_inference_port_is_named_in_the_control_plane_endpoint(
    settings_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    monkeypatch.setattr(settings, "inference_port", 8444)

    stored = await _put(
        client, {"control_plane_address_mode": "manual", "control_plane_address": "fd00::5"}
    )

    assert stored.status_code == 200, stored.text
    # Spelled as inference nodes report the endpoints they use, so the two compare as
    # text: an IPv6 address unbracketed.
    assert _this_machine(stored.json())["control_plane_endpoint"] == "fd00::5:8444"


@pytest.mark.asyncio
async def test_an_omitted_field_keeps_its_stored_value_and_a_null_address_clears_it(
    settings_api,
) -> None:
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    await _put(
        client, {"control_plane_address_mode": "manual", "control_plane_address": "192.168.0.245"}
    )

    kept = _this_machine((await _put(client, {})).json())
    assert kept["control_plane_address_mode"] == "manual"
    assert kept["control_plane_address"] == "192.168.0.245"

    # The stored mode is manual, so naming only the address keeps it manual.
    changed = await _put(client, {"control_plane_address": "192.168.0.246"})
    assert changed.status_code == 200, changed.text
    assert _this_machine(changed.json())["control_plane_address"] == "192.168.0.246"

    cleared = await _put(client, {"control_plane_address": None})
    assert cleared.status_code == 200, cleared.text
    machine = _this_machine(cleared.json())
    assert machine["control_plane_address_mode"] == "manual"
    assert machine["control_plane_address"] is None
    # Manual mode without an address is the operator's choice: no reason, no endpoint.
    assert machine["control_plane_address_detection_unavailable_reason"] is None
    assert machine["control_plane_endpoint"] is None


@pytest.mark.asyncio
async def test_an_address_is_refused_while_it_is_detected_automatically(
    settings_api,
) -> None:
    """A stored address would be ignored in automatic mode, so saving one is refused
    with the operator-facing fix, not accepted and silently unused."""
    client, session_factory = settings_api
    await _register_this_machine(session_factory)

    refused = await _put(
        client,
        {"control_plane_address_mode": "automatic", "control_plane_address": "192.168.0.245"},
    )
    # The stored mode (automatic) refuses it too: the rule is about the resulting mode,
    # not only the named one.
    refused_by_stored_mode = await _put(client, {"control_plane_address": "192.168.0.245"})

    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    detail = refused.json()["detail"]
    assert "detected automatically" in detail
    assert "cp-1" in detail
    assert "Configuration → Network → Inference node endpoints" in detail
    assert "control_plane_address_mode='manual'" in detail
    assert refused_by_stored_mode.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert refused_by_stored_mode.json()["detail"] == detail
    async with session_factory() as session:
        row = await session.get(ControlPlaneNodeRow, settings.control_plane_node_id)
        assert row is not None
        assert row.control_plane_address is None


@pytest.mark.asyncio
async def test_switching_to_automatic_clears_the_stored_address(settings_api) -> None:
    """There is no manual statement to keep in automatic mode, and a stored value
    would be dead data a later switch back to 'manual' would resurrect."""
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    await _put(
        client, {"control_plane_address_mode": "manual", "control_plane_address": "192.168.0.245"}
    )
    assert await _enabled_endpoint_addresses(session_factory) == ["192.168.0.245"]

    switched = await _put(client, {"control_plane_address_mode": "automatic"})

    assert switched.status_code == 200, switched.text
    machine = _this_machine(switched.json())
    assert machine["control_plane_address_mode"] == "automatic"
    assert machine["control_plane_address"] is None
    assert machine["control_plane_address_detected"] == "192.0.2.45"
    async with session_factory() as session:
        row = await session.get(ControlPlaneNodeRow, settings.control_plane_node_id)
        assert row is not None
        assert row.control_plane_address_mode == "automatic"
        assert row.control_plane_address is None
    # The endpoint row follows the address in effect.
    assert await _enabled_endpoint_addresses(session_factory) == ["192.0.2.45"]

    back_to_manual = await _put(client, {"control_plane_address_mode": "manual"})
    assert _this_machine(back_to_manual.json())["control_plane_address"] is None


@pytest.mark.asyncio
async def test_a_read_modify_write_round_trip_of_the_inference_node_endpoints_works(
    settings_api,
) -> None:
    """The request takes the fields of one listed machine the operator edits; sending
    them back as read succeeds in automatic mode."""
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    # The save announces the detected address, so the read that follows is stable.
    await _put(client, {"control_plane_address_mode": "automatic"})
    read = (await client.get("/api/config/inference-node-endpoints")).json()
    machine = read["control_plane_machines"][0]

    written = await client.put(
        "/api/config/inference-node-endpoints",
        json={
            "control_plane_node_id": machine["control_plane_node_id"],
            "control_plane_address_mode": machine["control_plane_address_mode"],
            "control_plane_address": machine["control_plane_address"],
        },
    )

    assert written.status_code == 200, written.text
    assert written.json() == read


@pytest.mark.asyncio
@pytest.mark.parametrize("invalid_mode", ["auto", "Manual", "detected", ""])
async def test_the_address_mode_rejects_unknown_values(settings_api, invalid_mode: str) -> None:
    client, _session_factory = settings_api

    response = await _put(client, {"control_plane_address_mode": invalid_mode})

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "control_plane_address_mode" in response.text


@pytest.mark.asyncio
async def test_a_save_without_a_machine_is_refused(settings_api) -> None:
    client, _session_factory = settings_api

    response = await client.put(
        "/api/config/inference-node-endpoints",
        json={"control_plane_address_mode": "manual", "control_plane_address": "192.0.2.9"},
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "control_plane_node_id" in response.text


@pytest.mark.asyncio
async def test_a_loopback_address_is_storable_as_a_deliberate_statement(settings_api) -> None:
    """A single-machine install is legitimate: loopback is the operator's statement,
    refused nowhere and second-guessed by no automatic rewrite."""
    client, session_factory = settings_api
    await _register_this_machine(session_factory)

    response = await _put(
        client, {"control_plane_address_mode": "manual", "control_plane_address": "127.0.0.1"}
    )

    assert response.status_code == 200, response.text
    machine = _this_machine(response.json())
    assert machine["control_plane_address"] == "127.0.0.1"
    assert machine["control_plane_endpoint"] == "127.0.0.1:443"


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "address",
    ["192.168.0.245:443", "[fd00::5]:443", "https://cp.example.com", "cp.example.com/path"],
)
async def test_an_address_with_a_port_path_or_scheme_is_refused_with_the_reason(
    settings_api, address: str
) -> None:
    client, session_factory = settings_api
    await _register_this_machine(session_factory)

    response = await _put(
        client, {"control_plane_address_mode": "manual", "control_plane_address": address}
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "must be a hostname or IP address without a port" in response.json()["detail"]


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "field",
    [
        "control_plane_endpoint",
        "address_change",
        "control_plane_address_detected",
        "control_plane_address_in_effect",
        "lan_address_reported_at",
        "hostname",
    ],
)
async def test_derived_and_detected_values_cannot_be_stored(settings_api, field: str) -> None:
    client, _session_factory = settings_api

    response = await _put(client, {field: "192.0.2.7"})

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


@pytest.mark.asyncio
async def test_storing_the_address_announces_a_revision_for_every_registered_node(
    inference_node_endpoints_api,
) -> None:
    client, session_factory, notification_bus = inference_node_endpoints_api
    await _register_this_machine(session_factory)
    inference_node_id = uuid.uuid4()
    async with session_factory() as session:
        session.add(inference_node_row(inference_node_id))
        await session.commit()

    response = await _put(
        client, {"control_plane_address_mode": "manual", "control_plane_address": "192.168.0.245"}
    )

    assert response.status_code == 200, response.text
    notification_bus.publish_inference_node_state_changed.assert_awaited_once_with(
        event_type=INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED,
        inference_node_id=inference_node_id,
    )


@pytest.mark.asyncio
async def test_a_public_url_change_moves_no_endpoint_row_and_tells_no_node(
    inference_node_endpoints_api,
) -> None:
    """The public URL is for API clients; inference nodes dial each machine's own
    address, so changing the URL changes nothing for them."""
    client, session_factory, notification_bus = inference_node_endpoints_api
    await _register_this_machine(session_factory)
    inference_node_id = uuid.uuid4()
    async with session_factory() as session:
        session.add(inference_node_row(inference_node_id))
        await session.commit()
    saved = await _put(client, {"control_plane_address_mode": "automatic"})
    assert saved.status_code == 200, saved.text
    assert await _enabled_endpoint_addresses(session_factory) == ["192.0.2.45"]
    notification_bus.reset_mock()

    public_url = await client.put(
        "/api/config/api-gateway-endpoints",
        json={"api_gateway_public_base_url": "https://api.example.test"},
    )

    assert public_url.status_code == 200, public_url.text
    assert await _enabled_endpoint_addresses(session_factory) == ["192.0.2.45"]
    notification_bus.publish_inference_node_state_changed.assert_not_awaited()


@pytest.mark.asyncio
async def test_ensure_control_plane_settings_adopts_the_public_base_url_seed_once(
    tmp_path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The API gateway public base URL seed reaches the row only at its creation;
    afterwards the row is authoritative and the seed is never read again."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "ensure.sqlite")
    monkeypatch.setattr(
        settings, "api_gateway_public_base_url", "https://platform-28b5.example.test"
    )

    await ensure_control_plane_settings(sessions)
    async with sessions() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        assert row is not None
        assert row.api_gateway_public_base_url == "https://platform-28b5.example.test"

    monkeypatch.setattr(settings, "api_gateway_public_base_url", "https://other.example.test")
    await ensure_control_plane_settings(sessions)
    async with sessions() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        assert row is not None
        assert row.api_gateway_public_base_url == "https://platform-28b5.example.test"
    await engine.dispose()


@pytest.mark.parametrize(
    ("value", "stored"),
    [
        ("https://platform.example.test/", "https://platform.example.test"),
        ("  https://platform.example.test:8443/gateway/  ", "https://platform.example.test:8443/gateway"),
        ("", None),
    ],
)
def test_the_public_base_url_seed_is_stored_as_the_save_stores_it(
    monkeypatch: pytest.MonkeyPatch, value: str, stored: str | None
) -> None:
    from control_plane.config import Settings

    monkeypatch.setenv("API_GATEWAY_PUBLIC_BASE_URL", value)
    assert Settings().api_gateway_public_base_url == stored  # type: ignore[call-arg]


@pytest.mark.parametrize(
    ("value", "reason"),
    [
        ("platform.example.test", "absolute HTTP or HTTPS URL"),
        ("https://user:secret@platform.example.test", "credentials"),
        ("https://platform.example.test/?a=1", "query or fragment"),
    ],
)
def test_a_public_base_url_seed_the_save_would_refuse_stops_the_start(
    monkeypatch: pytest.MonkeyPatch, value: str, reason: str
) -> None:
    from pydantic import ValidationError

    from control_plane.config import Settings

    monkeypatch.setenv("API_GATEWAY_PUBLIC_BASE_URL", value)
    with pytest.raises(ValidationError) as raised:
        Settings()  # type: ignore[call-arg]
    assert "API_GATEWAY_PUBLIC_BASE_URL" in str(raised.value)
    assert reason in str(raised.value)


@pytest.mark.asyncio
async def test_ensure_control_plane_settings_survives_a_database_that_does_not_answer(
    tmp_path, caplog: pytest.LogCaptureFixture
) -> None:
    """Startup does not depend on the row: a database that does not answer is
    logged with its complete reason and the call returns; the row is created by
    the first settings save instead."""
    import logging
    from sqlalchemy.ext.asyncio import async_sessionmaker, create_async_engine

    from control_plane.settings_api import ensure_control_plane_settings as ensure

    broken = async_sessionmaker(
        create_async_engine(f"sqlite+aiosqlite:///{tmp_path}/___probe___-no-such-directory/s.sqlite")
    )
    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        await ensure(broken)
    assert "Ensuring the control-plane settings row failed" in caplog.text
    assert "the row is created by the first settings save instead" in caplog.text
    assert "OperationalError" in caplog.text


@pytest.mark.asyncio
async def test_a_save_while_no_address_is_detected_keeps_the_endpoint_rows(
    inference_node_endpoints_api,
) -> None:
    """A save in 'automatic' mode while the machine reports no address (its detector
    restarts, for example) keeps the address the inference nodes know, as the heartbeat
    does: only a deliberate manual 'no address' retires it."""
    client, session_factory, _notification_bus = inference_node_endpoints_api
    await _register_this_machine(session_factory)
    saved = await _put(client, {"control_plane_address_mode": "automatic"})
    assert saved.status_code == 200, saved.text
    assert await _enabled_endpoint_addresses(session_factory) == ["192.0.2.45"]

    async with session_factory() as session:
        machine = await session.get(ControlPlaneNodeRow, settings.control_plane_node_id)
        assert machine is not None
        machine.lan_address_detected = None
        machine.lan_address_detection_unavailable_reason = (
            "The machine-address-detector service has not written its file yet."
        )
        await session.commit()
    again = await _put(client, {"control_plane_address_mode": "automatic"})

    assert again.status_code == 200, again.text
    machine_view = _this_machine(again.json())
    assert machine_view["control_plane_address_in_effect"] is None
    assert "machine-address-detector" in (
        machine_view["control_plane_address_detection_unavailable_reason"]
    )
    assert await _enabled_endpoint_addresses(session_factory) == ["192.0.2.45"]

    # A manual mode with no address is the operator's choice: it retires the rows.
    cleared = await _put(
        client, {"control_plane_address_mode": "manual", "control_plane_address": None}
    )
    assert cleared.status_code == 200, cleared.text
    assert await _enabled_endpoint_addresses(session_factory) == []


def _beta_states(answer: dict) -> dict[str, bool]:
    return {feature["name"]: feature["enabled"] for feature in answer["beta_features"]}


@pytest.mark.asyncio
async def test_every_beta_feature_has_its_own_switch(settings_api) -> None:
    client, session_factory = settings_api

    initial = await client.get("/api/config/beta-features")
    assert initial.status_code == 200, initial.text
    assert _beta_states(initial.json()) == {"devops_agent": False, "locations": False}
    assert all(feature["title"] and feature["description"] for feature in initial.json()["beta_features"])

    locations_on = await client.put("/api/config/beta-features", json={"name": "locations", "enabled": True})
    assert locations_on.status_code == 200, locations_on.text
    assert _beta_states(locations_on.json()) == {"devops_agent": False, "locations": True}

    agent_on = await client.put(
        "/api/config/beta-features", json={"name": "devops_agent", "enabled": True}
    )
    assert _beta_states(agent_on.json()) == {"devops_agent": True, "locations": True}

    # Switching one off leaves the other as it is.
    locations_off = await client.put("/api/config/beta-features", json={"name": "locations", "enabled": False})
    assert _beta_states(locations_off.json()) == {"devops_agent": True, "locations": False}
    async with session_factory() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        assert row is not None
        assert row.beta_features_enabled == ["devops_agent"]

    # Switching on twice keeps one entry.
    await client.put("/api/config/beta-features", json={"name": "devops_agent", "enabled": True})
    async with session_factory() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        assert row is not None
        assert row.beta_features_enabled == ["devops_agent"]


@pytest.mark.asyncio
async def test_an_unknown_beta_feature_is_refused_with_the_known_ones(settings_api) -> None:
    client, _session_factory = settings_api

    refused = await client.put("/api/config/beta-features", json={"name": "___probe___", "enabled": True})

    assert refused.status_code == 422
    detail = refused.json()["detail"]
    assert "no beta feature '___probe___'" in detail
    assert "devops_agent, locations" in detail
    assert "Configuration → Beta features" in detail
