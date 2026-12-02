"""Where each machine is: the license server lookup, the stored answers, one error report
per failing streak, operator words in every reason, and the Locations page's read.

control_plane/ip_locations.py and control_plane/locations.py.
"""

import json
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from unittest.mock import patch

import httpx
import pytest
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane import ip_locations, locations
from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.ip_locations import (
    IP_LOCATION_VALIDITY,
    IpLocationLookup,
    IpLocationLookupError,
    LicenseServerLocationClient,
    RequesterLocationCache,
)
from control_plane.models import ControlPlaneNodeRow, InferenceNodeRow
from tests.control_plane.accounts import operator
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

LICENSE_KEY = "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"
BASE_URL = "https://license.example.test"

#: Words an operator never reads (CLAUDE.md, error classification).
INTERNAL_WORDS = ("reconciler", "lifespan", "httpx", "backend instance", "management stream")


class _LicenseServer:
    """A scripted license server: geolocation answers from a table, or a scripted failure."""

    def __init__(self) -> None:
        self.locations: dict[str, dict | str] = {}
        self.failures: list[httpx.Response | Exception] = []
        self.source_address = "198.51.100.20"
        self.requests: list[httpx.Request] = []

    def handle(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        if self.failures:
            failure = self.failures.pop(0)
            if isinstance(failure, Exception):
                raise failure
            return failure
        if request.url.path == "/v1/network/get-source-address":
            return httpx.Response(200, json={"source_address": self.source_address, "family": "ipv4"})
        addresses = json.loads(request.content)["addresses"]
        answers = []
        for address in addresses:
            known = self.locations.get(address, "address-not-found")
            if isinstance(known, str):
                answers.append({"address": address, "location": None, "no_location_reason": known})
            else:
                answers.append({"address": address, "location": known, "no_location_reason": None})
        return httpx.Response(200, json={"address_locations": answers})


@pytest.fixture
def license_server() -> _LicenseServer:
    server = _LicenseServer()
    server.locations = {
        "203.0.113.9": {"latitude": 47.69, "longitude": 8.63, "city": "Schaffhausen", "country_code": "CH"},
        "198.51.100.20": {"latitude": 47.37, "longitude": 8.54, "city": "Zurich", "country_code": "CH"},
        "192.0.2.44": {"latitude": 37.75, "longitude": -97.82, "city": None, "country_code": "US"},
    }
    return server


#: The documentation ranges these tests use for "public" addresses (RFC 5737): never a
#: real machine, and not globally routable, so the tests count them as public.
_DOCUMENTATION_NETWORKS = ("192.0.2.", "198.51.100.", "203.0.113.")


@pytest.fixture(autouse=True)
def documentation_addresses_count_as_public(monkeypatch: pytest.MonkeyPatch) -> None:
    real = ip_locations.is_public_address

    def is_public(address: str) -> bool:
        return address.startswith(_DOCUMENTATION_NETWORKS) or real(address)

    monkeypatch.setattr(ip_locations, "is_public_address", is_public)
    monkeypatch.setattr(locations, "is_public_address", is_public)


def test_only_globally_routable_addresses_are_public() -> None:
    assert ip_locations.is_public_address("10.0.0.5") is False
    assert ip_locations.is_public_address("192.168.1.20") is False
    assert ip_locations.is_public_address("not-an-ip") is False


@pytest.fixture
def reports(monkeypatch: pytest.MonkeyPatch) -> list[dict]:
    written: list[dict] = []

    async def record(**kwargs) -> str:
        written.append(kwargs)
        return f"___probe___-report-{len(written)}"

    monkeypatch.setattr(ip_locations, "record_error_report", record)
    monkeypatch.setattr(locations, "record_error_report", record)
    return written


def _client(server: _LicenseServer, http: httpx.AsyncClient) -> LicenseServerLocationClient:
    async def read_key() -> str | None:
        return LICENSE_KEY

    return LicenseServerLocationClient(http, read_key, base_url=BASE_URL, timeout_seconds=5)


async def _node_with_public_address(sessions, address: str | None, name: str = "gpu-1") -> uuid.UUID:
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id, display_name=name)
    async with sessions() as session:
        row = await session.get(InferenceNodeRow, inference_node_id)
        assert row is not None
        row.observed_public_address = address
        await session.commit()
    return inference_node_id


@pytest.mark.asyncio
async def test_the_client_sends_the_key_and_reads_each_answer_in_order(license_server) -> None:
    async with httpx.AsyncClient(transport=httpx.MockTransport(license_server.handle)) as http:
        answers = await _client(license_server, http).look_up_locations(
            ["203.0.113.9", "10.0.0.5", "192.0.2.44"]
        )
    license_server.locations["10.0.0.5"] = "not-public-address"
    assert [answer.address for answer in answers] == ["203.0.113.9", "10.0.0.5", "192.0.2.44"]
    assert answers[0].location is not None and answers[0].location.city == "Schaffhausen"
    assert answers[2].location is not None and answers[2].location.city is None
    [request] = license_server.requests
    assert str(request.url) == f"{BASE_URL}/v1/network/get-address-locations"
    assert request.headers["Authorization"] == f"Bearer {LICENSE_KEY}"


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("failure", "expected_words"),
    [
        (httpx.ConnectError("connection refused"), "cannot reach the license server"),
        (
            httpx.Response(401, json={"code": "license-key-refused", "detail": f"key {LICENSE_KEY} unknown"}),
            "Configuration → License key",
        ),
        (
            httpx.Response(429, json={"code": "rate-limited", "detail": "slow down"}, headers={"Retry-After": "120"}),
            "tries again on its own",
        ),
        (
            httpx.Response(503, json={"code": "geolocation-unavailable", "detail": "provider timed out"}),
            "provider timed out",
        ),
        (httpx.Response(200, json={"unexpected": True}), "Send this error report to support"),
    ],
)
async def test_every_failure_names_the_next_step_and_never_the_key(
    license_server, failure, expected_words: str
) -> None:
    license_server.failures = [failure]
    async with httpx.AsyncClient(transport=httpx.MockTransport(license_server.handle)) as http:
        with pytest.raises(IpLocationLookupError) as raised:
            await _client(license_server, http).look_up_locations(["203.0.113.9"])
    assert expected_words in raised.value.message
    assert LICENSE_KEY not in raised.value.message
    for word in INTERNAL_WORDS:
        assert word not in raised.value.message.lower()
    if isinstance(failure, httpx.Response) and failure.status_code == 429:
        assert raised.value.retry_after_seconds == 120.0


@pytest.mark.asyncio
async def test_an_answer_for_other_addresses_is_refused(license_server) -> None:
    license_server.failures = [
        httpx.Response(
            200,
            json={"address_locations": [{"address": "192.0.2.1", "location": None, "no_location_reason": "address-not-found"}]},
        )
    ]
    async with httpx.AsyncClient(transport=httpx.MockTransport(license_server.handle)) as http:
        with pytest.raises(IpLocationLookupError, match="other addresses"):
            await _client(license_server, http).look_up_locations(["203.0.113.9"])


@pytest.mark.asyncio
async def test_a_private_source_address_is_never_recorded(license_server) -> None:
    license_server.source_address = "10.1.2.3"
    async with httpx.AsyncClient(transport=httpx.MockTransport(license_server.handle)) as http:
        with pytest.raises(IpLocationLookupError, match="not a public address"):
            await _client(license_server, http).observe_source_address()


@pytest.mark.asyncio
async def test_the_lookup_stores_locations_and_reasons(tmp_path, license_server, reports) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "lookup.sqlite")
    located = await _node_with_public_address(sessions, "203.0.113.9", "gpu-located")
    unknown = await _node_with_public_address(sessions, "192.0.2.99", "gpu-unknown")
    without_address = await _node_with_public_address(sessions, None, "gpu-no-address")
    now = datetime(2026, 11, 2, 12, 0, tzinfo=UTC)
    async with httpx.AsyncClient(transport=httpx.MockTransport(license_server.handle)) as http:
        lookup = IpLocationLookup(sessions, _client(license_server, http), clock=lambda: now)
        assert await lookup.run_once() is None
        # Nothing is due a second time: one request in all.
        assert await lookup.run_once() is None
    assert len(license_server.requests) == 1
    async with sessions() as session:
        row = await session.get(InferenceNodeRow, located)
        assert row is not None
        assert (row.ip_location_latitude, row.ip_location_city) == (47.69, "Schaffhausen")
        assert row.ip_location_address == "203.0.113.9"
        assert row.ip_location_looked_up_at is not None
        missing = await session.get(InferenceNodeRow, unknown)
        assert missing is not None
        assert missing.ip_location_latitude is None
        assert missing.ip_location_unavailable_reason == (
            "No location is known for the public address of inference node gpu-unknown."
        )
        untouched = await session.get(InferenceNodeRow, without_address)
        assert untouched is not None and untouched.ip_location_address is None
    assert reports == []
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_answer_older_than_its_validity_is_asked_again(tmp_path, license_server, reports) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "stale.sqlite")
    await _node_with_public_address(sessions, "203.0.113.9")
    now = datetime(2026, 11, 2, 12, 0, tzinfo=UTC)
    clock = {"now": now}
    async with httpx.AsyncClient(transport=httpx.MockTransport(license_server.handle)) as http:
        lookup = IpLocationLookup(sessions, _client(license_server, http), clock=lambda: clock["now"])
        await lookup.run_once()
        clock["now"] = now + IP_LOCATION_VALIDITY - timedelta(minutes=1)
        await lookup.run_once()
        assert len(license_server.requests) == 1
        clock["now"] = now + IP_LOCATION_VALIDITY
        await lookup.run_once()
    assert len(license_server.requests) == 2
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_failing_streak_writes_one_report_named_on_each_row(tmp_path, license_server, reports) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "streak.sqlite")
    inference_node_id = await _node_with_public_address(sessions, "203.0.113.9")
    license_server.failures = [httpx.ConnectError("no route to host"), httpx.ConnectError("no route to host")]
    async with httpx.AsyncClient(transport=httpx.MockTransport(license_server.handle)) as http:
        lookup = IpLocationLookup(sessions, _client(license_server, http))
        assert await lookup.run_once() == "___probe___-report-1"
        # The streak continues: its one report stands.
        assert await lookup.run_once() is None
        async with sessions() as session:
            row = await session.get(InferenceNodeRow, inference_node_id)
            assert row is not None
            assert row.ip_location_error_report_id == "___probe___-report-1"
            assert "cannot reach the license server" in (row.ip_location_unavailable_reason or "")
            assert "no route to host" in (row.ip_location_unavailable_reason or "")
        # The license server answers again: the location lands and the reason goes.
        assert await lookup.run_once() is None
    assert len(reports) == 1
    assert reports[0]["error"].code == "ip-location-lookup-failed"
    async with sessions() as session:
        row = await session.get(InferenceNodeRow, inference_node_id)
        assert row is not None
        assert row.ip_location_city == "Schaffhausen"
        assert row.ip_location_unavailable_reason is None
        assert row.ip_location_error_report_id is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_answer_for_an_address_the_node_no_longer_has_is_not_written(
    tmp_path, license_server, reports
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "guard.sqlite")
    inference_node_id = await _node_with_public_address(sessions, "203.0.113.9")

    def moving_server(request: httpx.Request) -> httpx.Response:
        # The node reports a new address while the license server is answering.
        import sqlite3

        connection = sqlite3.connect(tmp_path / "guard.sqlite")
        connection.execute(
            "UPDATE inference_nodes SET observed_public_address = '192.0.2.44' WHERE inference_node_id = ?",
            (inference_node_id.hex,),
        )
        connection.commit()
        connection.close()
        return license_server.handle(request)

    async with httpx.AsyncClient(transport=httpx.MockTransport(moving_server)) as http:
        await IpLocationLookup(sessions, _client(license_server, http)).run_once()
    async with sessions() as session:
        row = await session.get(InferenceNodeRow, inference_node_id)
        assert row is not None
        assert row.observed_public_address == "192.0.2.44"
        assert row.ip_location_city is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_this_machines_public_address_is_stored_on_its_row(tmp_path, license_server, reports) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "public.sqlite")
    control_plane_node_id = uuid.uuid4()
    now = datetime.now(UTC)
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="cp-1",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        await session.commit()
    async with httpx.AsyncClient(transport=httpx.MockTransport(license_server.handle)) as http:
        lookup = IpLocationLookup(sessions, _client(license_server, http))
        with patch.object(ip_locations.settings, "control_plane_node_id", control_plane_node_id):
            assert await lookup.observe_public_address() is None
        await lookup.run_once()
    async with sessions() as session:
        row = await session.get(ControlPlaneNodeRow, control_plane_node_id)
        assert row is not None
        assert row.observed_public_address == "198.51.100.20"
        assert row.ip_location_city == "Zurich"
    assert reports == []
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_requester_location_is_kept_for_an_hour_and_never_stored(license_server) -> None:
    clock = {"now": 1000.0}
    async with httpx.AsyncClient(transport=httpx.MockTransport(license_server.handle)) as http:
        cache = RequesterLocationCache(_client(license_server, http), monotonic=lambda: clock["now"])
        await cache.location_of("203.0.113.9")
        clock["now"] += 3599
        await cache.location_of("203.0.113.9")
        assert len(license_server.requests) == 1
        clock["now"] += 1
        await cache.location_of("203.0.113.9")
    assert len(license_server.requests) == 2


def _control_plane_app(tmp_path, monkeypatch: pytest.MonkeyPatch):
    """The control plane answering HTTP, with the session secret a running instance needs."""
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    from control_plane.config import settings

    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane.main import fastapi_app

    return fastapi_app


@pytest.fixture
async def maps_client(
    tmp_path, monkeypatch: pytest.MonkeyPatch, license_server
) -> AsyncIterator[tuple[AsyncClient, object]]:
    fastapi_app = _control_plane_app(tmp_path, monkeypatch)
    engine, sessions = await create_sqlite_sessions(tmp_path / "route.sqlite")

    async def _session_override() -> AsyncIterator[AsyncSession]:
        async with sessions() as session:
            yield session

    http = httpx.AsyncClient(transport=httpx.MockTransport(license_server.handle))
    fastapi_app.dependency_overrides[get_session] = _session_override
    fastapi_app.dependency_overrides[require_user] = lambda: operator()
    fastapi_app.state.requester_location_cache = RequesterLocationCache(_client(license_server, http))
    try:
        async with AsyncClient(
            transport=ASGITransport(app=fastapi_app, client=("203.0.113.9", 50000)),
            base_url="http://control-plane",
        ) as client:
            yield client, sessions
    finally:
        fastapi_app.dependency_overrides.clear()
        del fastapi_app.state.requester_location_cache
        await http.aclose()
        await engine.dispose()


@pytest.mark.asyncio
async def test_the_route_answers_every_machine_with_a_location_or_a_reason(maps_client, reports) -> None:
    client, sessions = maps_client
    located = await _node_with_public_address(sessions, "203.0.113.9", "gpu-located")
    waiting = await _node_with_public_address(sessions, None, "gpu-waiting")
    async with sessions() as session:
        row = await session.get(InferenceNodeRow, located)
        assert row is not None
        row.ip_location_address = "203.0.113.9"
        row.ip_location_latitude = 47.69
        row.ip_location_longitude = 8.63
        row.ip_location_city = "Schaffhausen"
        row.ip_location_country_code = "CH"
        row.ip_location_looked_up_at = datetime(2026, 11, 2, 12, 0, tzinfo=UTC)
        await session.commit()

    response = await client.get("/api/v1/locations/list")

    assert response.status_code == 200, response.text
    body = response.json()
    assert set(body) == {"requester", "control_plane_nodes", "inference_nodes"}
    assert body["requester"]["address"] == "203.0.113.9"
    assert body["requester"]["location"]["city"] == "Schaffhausen"
    assert body["requester"]["location"]["source"] == "ip_geolocation"
    by_name = {node["display_name"]: node for node in body["inference_nodes"]}
    assert by_name["gpu-located"]["location"] == {
        "latitude": 47.69,
        "longitude": 8.63,
        "city": "Schaffhausen",
        "country_code": "CH",
        "source": "ip_geolocation",
        "located_at": "2026-11-02T12:00:00Z",
    }
    assert by_name["gpu-located"]["operator_connection_status"] == "connected"
    assert by_name["gpu-waiting"]["location"] is None
    assert "No public address is known for inference node gpu-waiting" in (
        by_name["gpu-waiting"]["no_location_reason"]
    )
    assert str(waiting) == by_name["gpu-waiting"]["inference_node_id"]
    # The control-plane machines the node fixture made, each with a reason.
    assert body["control_plane_nodes"]
    for control_plane_node in body["control_plane_nodes"]:
        assert control_plane_node["location"] is None
        assert control_plane_node["no_location_reason"]
    assert reports == []


@pytest.mark.asyncio
async def test_a_failed_requester_lookup_answers_the_reason_and_its_report(
    maps_client, license_server, reports
) -> None:
    client, _sessions = maps_client
    license_server.failures = [httpx.ConnectError("no route to host")]

    response = await client.get("/api/v1/locations/list")

    assert response.status_code == 200, response.text
    requester = response.json()["requester"]
    assert requester["location"] is None
    assert "cannot reach the license server" in requester["no_location_reason"]
    assert requester["error_report_id"] == "___probe___-report-1"
    assert len(reports) == 1


@pytest.mark.asyncio
async def test_a_private_requester_address_is_never_sent(
    tmp_path, monkeypatch: pytest.MonkeyPatch, license_server, reports
) -> None:
    fastapi_app = _control_plane_app(tmp_path, monkeypatch)
    engine, sessions = await create_sqlite_sessions(tmp_path / "private.sqlite")

    async def _session_override() -> AsyncIterator[AsyncSession]:
        async with sessions() as session:
            yield session

    http = httpx.AsyncClient(transport=httpx.MockTransport(license_server.handle))
    fastapi_app.dependency_overrides[get_session] = _session_override
    fastapi_app.dependency_overrides[require_user] = lambda: operator()
    fastapi_app.state.requester_location_cache = RequesterLocationCache(_client(license_server, http))
    try:
        async with AsyncClient(
            transport=ASGITransport(app=fastapi_app, client=("192.168.1.20", 50000)),
            base_url="http://control-plane",
        ) as client:
            response = await client.get("/api/v1/locations/list")
    finally:
        fastapi_app.dependency_overrides.clear()
        del fastapi_app.state.requester_location_cache
        await http.aclose()
        await engine.dispose()
    assert response.status_code == 200, response.text
    assert response.json()["requester"]["no_location_reason"].startswith(
        "Only a private address is known for this browser"
    )
    assert license_server.requests == []
