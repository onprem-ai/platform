"""Tests for the control-plane settings and the reads of every machine's addresses."""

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
)
from control_plane.settings_api import (
    config_router,
    ensure_control_plane_settings,
    gateway_router,
)

from tests.control_plane.machine_address_support import this_machine_row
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


#: The name a browser may open the admin UI under: a public name, no address of the
#: machine at all. The control plane never derives an address from it.
BROWSER_HOST = "platform-admin-demo.example.test"


@pytest.mark.asyncio
async def test_the_api_urls_are_the_chosen_address_and_every_detected_one(
    settings_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    client, session_factory = settings_api
    await _register_this_machine(session_factory, other_lan_addresses=["10.9.0.4", "fd00::5"])
    monkeypatch.setattr(settings, "api_address", "ai.example.test")

    default_port = await client.get(
        "/api/gateway/endpoints", headers={"Host": f"{BROWSER_HOST}:3443"}
    )
    monkeypatch.setattr(settings, "api_https_port", 8444)
    other_port = (await client.get("/api/gateway/endpoints")).json()

    assert default_port.json() == {
        "control_plane_machines": [
            {
                "control_plane_node_id": THIS_MACHINE,
                "hostname": "cp-1",
                "api_url": "https://ai.example.test",
                "lan_api_urls": [
                    "https://192.0.2.45",
                    "https://10.9.0.4",
                    "https://[fd00::5]",
                ],
                "lan_api_urls_unavailable_reason": None,
                "plain_http_api_urls": [],
            }
        ],
        "api_url_for_examples": "https://ai.example.test",
        "api_gateway_not_running_reason": None,
    }
    # The browser's address plays no part.
    assert BROWSER_HOST not in default_port.text
    [machine] = other_port["control_plane_machines"]
    assert machine["api_url"] == "https://ai.example.test:8444"
    assert machine["lan_api_urls"][-1] == "https://[fd00::5]:8444"


@pytest.mark.asyncio
async def test_without_a_chosen_address_the_examples_use_the_lan_address(settings_api) -> None:
    client, session_factory = settings_api
    await _register_this_machine(session_factory, other_lan_addresses=["10.9.0.4"])

    payload = (await client.get("/api/gateway/endpoints")).json()

    assert payload["control_plane_machines"][0]["api_url"] is None
    assert payload["api_url_for_examples"] == "https://192.0.2.45"


@pytest.mark.asyncio
async def test_every_machine_answers_its_own_api_urls(settings_api) -> None:
    """Addresses and ports belong to one machine: another machine's are the ones it
    reported. The examples prefer a chosen address, whichever machine has it."""
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    await _add_machine(
        session_factory,
        "cp-2",
        lan_address="192.0.2.46",
        api_address="ai.example.test",
        api_https_port=8443,
    )
    # A machine that still runs the release before this one: it reported no port.
    await _add_machine(session_factory, "cp-3", lan_address="192.0.2.47")

    payload = (await client.get("/api/gateway/endpoints")).json()

    assert [
        (machine["hostname"], machine["api_url"], machine["lan_api_urls"])
        for machine in payload["control_plane_machines"]
    ] == [
        ("cp-1", None, ["https://192.0.2.45"]),
        ("cp-2", "https://ai.example.test:8443", ["https://192.0.2.46:8443"]),
        ("cp-3", None, []),
    ]
    assert payload["api_url_for_examples"] == "https://ai.example.test:8443"
    reason = payload["control_plane_machines"][2]["lan_api_urls_unavailable_reason"]
    assert reason.startswith("cp-3 has not reported its addresses yet.")


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("port", "expected"),
    [
        (80, ["http://ai.example.test", "http://192.0.2.45", "http://[fd00::5]"]),
        (8080, ["http://ai.example.test:8080", "http://192.0.2.45:8080", "http://[fd00::5]:8080"]),
        (443, ["http://ai.example.test:443", "http://192.0.2.45:443", "http://[fd00::5]:443"]),
    ],
)
async def test_the_plain_http_urls_are_answered_while_the_port_is_open(
    settings_api, monkeypatch: pytest.MonkeyPatch, port: int, expected: list[str]
) -> None:
    """They stand apart from the HTTPS ones, and never in an example."""
    client, session_factory = settings_api
    await _register_this_machine(session_factory, other_lan_addresses=["fd00::5"])
    monkeypatch.setattr(settings, "api_address", "ai.example.test")
    async with session_factory() as session:
        row = await session.get(ControlPlaneNodeRow, settings.control_plane_node_id)
        assert row is not None
        row.api_http_port = port
        await session.commit()

    payload = (await client.get("/api/gateway/endpoints")).json()

    [machine] = payload["control_plane_machines"]
    assert machine["plain_http_api_urls"] == expected
    assert machine["api_url"] == "https://ai.example.test"
    assert payload["api_url_for_examples"] == "https://ai.example.test"


@pytest.mark.asyncio
async def test_a_machine_without_a_detected_address_answers_the_reason(settings_api) -> None:
    client, session_factory = settings_api
    await _register_this_machine(
        session_factory, lan_address=None, unavailable_reason="___probe___ no default route"
    )

    payload = (await client.get("/api/gateway/endpoints")).json()

    [machine] = payload["control_plane_machines"]
    assert machine["lan_api_urls"] == []
    assert machine["lan_api_urls_unavailable_reason"] == "___probe___ no default route"
    assert payload["api_url_for_examples"] is None


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("answer", "expected_detail"),
    [
        (httpx.ConnectError("___probe___ connection refused"), "___probe___ connection refused"),
        (httpx.Response(503, text="___probe___ starting"), "HTTP 503 (___probe___ starting)"),
        (httpx.Response(200, json={"status": "___probe___down"}), "___probe___down"),
    ],
)
async def test_a_gateway_that_does_not_answer_is_said_beside_the_urls(
    settings_api, answer: httpx.Response | Exception, expected_detail: str
) -> None:
    """The control plane asks the API gateway's health itself. The URLs are right while
    it does not run, so they stay, and the complete reason is answered beside them."""
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    _gateway_health["answer"] = answer

    payload = (await client.get("/api/gateway/endpoints")).json()

    assert payload["control_plane_machines"][0]["lan_api_urls"] == ["https://192.0.2.45"]
    reason = payload["api_gateway_not_running_reason"]
    assert expected_detail in reason
    assert "Check that the API gateway is running" in reason
    assert _gateway_health_requests[-1] == f"{settings.api_gateway_http_url.rstrip('/')}/healthz"


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "path", ["/api/config/api-gateway-endpoints", "/api/config/inference-node-endpoints"]
)
async def test_no_route_writes_an_address(settings_api, path: str) -> None:
    """The config file is an address's one home: a second one in the database would win
    or lose against it, and nobody could tell which."""
    client, _session_factory = settings_api

    response = await client.put(path, json={})

    assert response.status_code in (
        status.HTTP_404_NOT_FOUND,
        status.HTTP_405_METHOD_NOT_ALLOWED,
    )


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
# its row) or chosen in its config file ('manual'), pushed to every node on the topology.
# --------------------------------------------------------------------------------------

THIS_MACHINE = str(settings.control_plane_node_id)


async def _register_this_machine(
    session_factory,
    lan_address: str | None = "192.0.2.45",
    other_lan_addresses: list[str] | None = None,
    unavailable_reason: str | None = None,
) -> None:
    """This machine's row, as registration leaves it: what its detector answered."""
    async with session_factory() as session:
        row = this_machine_row(lan_address_detected=lan_address, hostname="cp-1")
        row.other_lan_addresses_detected = other_lan_addresses
        row.lan_address_detection_unavailable_reason = unavailable_reason
        session.add(row)
        await session.commit()


async def _add_machine(
    session_factory,
    hostname: str,
    *,
    mode: str = "automatic",
    address: str | None = None,
    lan_address: str | None = None,
    api_address: str | None = None,
    api_https_port: int | None = None,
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
                api_address=api_address,
                api_https_port=api_https_port,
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
        assert "NODE_CONNECT_ADDRESS" in warning
        assert "sudo onprem-ai-ctl config apply" in warning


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
async def test_the_apis_address_is_never_a_machines_address_for_inference_nodes(
    settings_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    monkeypatch.setattr(settings, "api_address", "api.example.test")

    machine = _this_machine((await client.get("/api/config/inference-node-endpoints")).json())

    assert machine["control_plane_address_in_effect"] == "192.0.2.45"
    assert "api.example.test" not in str(machine)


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
async def test_a_chosen_address_is_answered_as_manual_on_the_machines_port(
    settings_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    client, session_factory = settings_api
    await _register_this_machine(session_factory)
    monkeypatch.setattr(settings, "node_connect_address", "fd00::5")
    monkeypatch.setattr(settings, "api_https_port", 8444)

    machine = _this_machine((await client.get("/api/config/inference-node-endpoints")).json())

    assert machine["control_plane_address_mode"] == "manual"
    assert machine["control_plane_address"] == "fd00::5"
    # A chosen address reports no detection.
    assert machine["control_plane_address_detected"] is None
    assert machine["control_plane_address_detection_unavailable_reason"] is None
    # Spelled as inference nodes report the endpoints they use, so the two compare as
    # text: an IPv6 address unbracketed.
    assert machine["control_plane_endpoint"] == "fd00::5:8444"

    # A port of their own replaces the API port in what inference nodes are told.
    monkeypatch.setattr(settings, "node_connect_https_port", 9444)
    machine = _this_machine((await client.get("/api/config/inference-node-endpoints")).json())
    assert machine["control_plane_endpoint"] == "fd00::5:9444"


@pytest.mark.asyncio
async def test_the_settings_row_is_created_once_and_then_left_as_it_is(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "ensure.sqlite")
    await ensure_control_plane_settings(sessions)
    async with sessions() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        assert row is not None
        row.timezone = "Europe/Zurich"
        await session.commit()

    await ensure_control_plane_settings(sessions)

    async with sessions() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        assert row is not None
        assert row.timezone == "Europe/Zurich"
    await engine.dispose()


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
