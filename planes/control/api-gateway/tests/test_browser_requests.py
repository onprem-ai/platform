"""Browser (cross-origin) requests: the CORS policy that lets the playground in.

The playground calls this gateway directly from the operator's browser, so the gateway
must answer a browser's CORS preflight -- which by protocol carries no key -- BEFORE the
key gate runs, and must mark its responses readable from the calling origin. These tests
pin that, and pin everything the policy must never change:

- the preflight is answered, not authenticated (the 401 that once broke the playground);
- keys still decide every real request, with the same message as before;
- no cookie ever crosses: allow_credentials is false, and wildcard origins are only
  safe on a cookieless API;
- requests without an Origin header -- every server-side client -- are untouched;
- the off state ('false') is exactly today's behavior, byte for byte.
"""

import importlib
from collections.abc import AsyncIterator
from typing import Any

import httpx
import pytest
from fastapi import FastAPI
from registry_support import selected

from api_gateway import main
from api_gateway.api_key_auth import ApiKeyCheck, ApiKeyCheckOutcome
from api_gateway.gateway_metrics import GatewayMetrics
from api_gateway.tunnel import GatewayRoute, TunnelHttpResponseHead

VALID_KEY = "onprem-valid-key-material"
ROUTING_MODEL_ID = "qwen3.8-27b"
ORIGIN = "http://192.168.0.241:5173"


class _FakeAuth:
    """Stands in for the PostgreSQL check with the same answers it can give."""

    def __init__(self) -> None:
        self.checks: list[str] = []

    async def check(self, presented_key: str) -> ApiKeyCheckOutcome:
        self.checks.append(presented_key)
        if presented_key == VALID_KEY:
            return ApiKeyCheckOutcome(ApiKeyCheck.VALID, key_name="ci")
        return ApiKeyCheckOutcome(ApiKeyCheck.INVALID)


class _FakeRegistry:
    def is_known_model_name(self, routing_model_id: str) -> bool:
        return self.model_unknown_reason(routing_model_id) is None

    def model_unknown_reason(self, routing_model_id: str) -> str | None:
        # Every model name these tests send is deployed: they are about other checks.
        return None

    def __init__(self) -> None:
        self.metrics = GatewayMetrics()
        self.forwarded: list[dict[str, Any]] = []
        # What the engine's response head carries. CORS headers here simulate an
        # engine with its own browser policy enabled -- vLLM's default.
        self.engine_response_headers: tuple[tuple[str, bytes], ...] = (
            ("content-type", b"application/json"),
        )

    def advertised_routing_model_ids(self) -> tuple[str, ...]:
        return (ROUTING_MODEL_ID,)

    async def request_for_routing_model_id(self, **kwargs: Any):
        self.forwarded.append(kwargs)
        route = GatewayRoute(
            inference_node_id="node-a",
            inference_gateway_session_id="session-a",
            inference_service_id="service-a",
            inference_service_replica_id="replica-a",
            routing_model_id=kwargs["routing_model_id"],
        )

        async def replica_body() -> AsyncIterator[bytes]:
            yield b'{"choices": [{"text": "hi"}]}'

        return (
            selected(route),
            TunnelHttpResponseHead(
                status_code=200,
                headers=self.engine_response_headers,
            ),
            replica_body(),
        )


@pytest.fixture
async def browser_gateway(monkeypatch: pytest.MonkeyPatch):
    registry = _FakeRegistry()
    auth = _FakeAuth()
    monkeypatch.setattr(main, "registry", registry)
    monkeypatch.setattr(main, "gateway_metrics", registry.metrics)
    monkeypatch.setattr(main, "api_key_auth", auth)
    transport = httpx.ASGITransport(app=main.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://gateway") as client:
        yield client, auth


def chat_body() -> dict[str, Any]:
    return {"model": ROUTING_MODEL_ID, "messages": [{"role": "user", "content": "hi"}]}


def preflight(client: httpx.AsyncClient) -> httpx.Response:
    """A browser's CORS preflight: never carries a key, by protocol."""
    return client.options(  # type: ignore[return-value]
        "/v1/chat/completions",
        headers={
            "Origin": ORIGIN,
            "Access-Control-Request-Method": "POST",
            "Access-Control-Request-Headers": "authorization, content-type",
        },
    )


async def test_a_preflight_is_answered_not_authenticated(browser_gateway) -> None:
    """The exact request the playground's failure was made of: a preflight that once
    died as 401 missing_api_key, because the key gate ran before anything answered
    it. It must be answered by the CORS layer, and the key gate must never see it."""
    client, auth = browser_gateway

    response = await preflight(client)

    assert response.status_code == 200, response.text
    assert response.headers["access-control-allow-origin"] == "*"
    assert "POST" in response.headers["access-control-allow-methods"]
    # The headers the browser declared are the headers it may send.
    allow_headers = response.headers["access-control-allow-headers"].lower()
    assert "authorization" in allow_headers
    assert "content-type" in allow_headers
    # Preflights are cached: one OPTIONS per browser per day, not per request.
    assert response.headers["access-control-max-age"] == "86400"
    # The one line that must never change: no cookie ever crosses. Wildcard origins
    # are only safe on a cookieless API, and this API must stay that way.
    assert response.headers.get("access-control-allow-credentials") != "true"
    # The proof the key gate never ran: the auth fake was never asked anything.
    assert auth.checks == []


async def test_a_real_request_without_a_key_is_still_refused_the_same_way(
    browser_gateway,
) -> None:
    """CORS decides which browsers may ATTEMPT a call; the key decides everything
    else. The refusal is the same one a curl without a key gets, and the browser can
    read it."""
    client, _auth = browser_gateway

    response = await client.post(
        "/v1/chat/completions", json=chat_body(), headers={"Origin": ORIGIN}
    )

    assert response.status_code == 401
    assert response.json()["error"]["code"] == "missing_api_key"
    assert response.headers["access-control-allow-origin"] == "*"


async def test_a_real_request_with_a_key_is_served_and_readable(
    browser_gateway,
) -> None:
    client, _auth = browser_gateway

    response = await client.post(
        "/v1/chat/completions",
        json=chat_body(),
        headers={"Origin": ORIGIN, "Authorization": f"Bearer {VALID_KEY}"},
    )

    assert response.status_code == 200, response.text
    assert response.headers["access-control-allow-origin"] == "*"


async def test_the_engines_own_cors_headers_stop_at_the_tunnel_boundary(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """vLLM enables wildcard CORS by default, so the ENGINE's response carries its
    own Access-Control-Allow-Origin. Forwarding it verbatim gave the browser two
    of the header -- which the fetch spec reads as a failed CORS check, the exact
    'NetworkError' the playground showed while the gateway logged 200. The gateway
    is the one CORS voice on the browser-facing response; the engine's policy
    headers describe a server-to-server hop and must not cross this boundary."""
    registry = _FakeRegistry()
    registry.engine_response_headers = (
        ("content-type", b"text/event-stream"),
        ("access-control-allow-origin", b"*"),
        ("access-control-allow-credentials", b"true"),
        ("server", b"uvicorn"),
    )
    auth = _FakeAuth()
    monkeypatch.setattr(main, "registry", registry)
    monkeypatch.setattr(main, "gateway_metrics", registry.metrics)
    monkeypatch.setattr(main, "api_key_auth", auth)
    transport = httpx.ASGITransport(app=main.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://gateway") as client:
        response = await client.post(
            "/v1/chat/completions",
            json=chat_body(),
            headers={"Origin": ORIGIN, "Authorization": f"Bearer {VALID_KEY}"},
        )

        assert response.status_code == 200, response.text
        # Exactly one CORS voice: the gateway's own, added once by its middleware.
        assert response.headers.get_list("access-control-allow-origin") == ["*"]
        # The engine's credentials claim -- true on the engine's own policy -- never
        # reaches the browser either.
        assert "access-control-allow-credentials" not in response.headers


async def test_a_browser_can_read_which_replica_answered(browser_gateway) -> None:
    """The replica id header is not a CORS-safelisted response header, so a browser
    reads it only when the gateway exposes it."""
    client, _auth = browser_gateway

    response = await client.post(
        "/v1/chat/completions",
        json=chat_body(),
        headers={"Origin": ORIGIN, "Authorization": f"Bearer {VALID_KEY}"},
    )

    assert response.status_code == 200, response.text
    assert response.headers[main.REPLICA_ID_RESPONSE_HEADER] == "replica-a"
    exposed = {
        name.strip().lower()
        for name in response.headers["access-control-expose-headers"].split(",")
    }
    assert main.REPLICA_ID_RESPONSE_HEADER.lower() in exposed


async def test_a_request_without_an_origin_is_untouched(browser_gateway) -> None:
    """Every server-side client -- curl, SDKs, node tooling -- sends no Origin
    header, and must get exactly the responses it always got, CORS headers
    included nowhere."""
    client, _auth = browser_gateway

    response = await client.post("/v1/chat/completions", json=chat_body())

    assert response.status_code == 401
    assert "access-control-allow-origin" not in response.headers


async def test_the_off_state_is_today_byte_for_byte(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """"false" mounts no CORS middleware at all: the preflight dies as the 401 it
    always was -- the incident this feature fixed, pinned as the deliberate off
    posture rather than something a refactor could silently lose. The fake auth is
    set AFTER the reload (the reload resets every module global), because the
    incident's 401 came from a live key gate, not from auth being off."""
    monkeypatch.setenv("API_GATEWAY_ALLOW_BROWSER_REQUESTS", "false")
    importlib.reload(main)
    monkeypatch.setattr(main, "api_key_auth", _FakeAuth())
    try:
        transport = httpx.ASGITransport(app=main.app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://gateway"
        ) as client:
            response = await preflight(client)

            assert response.status_code == 401
            assert response.json()["error"]["code"] == "missing_api_key"
            assert "access-control-allow-origin" not in response.headers
    finally:
        monkeypatch.delenv("API_GATEWAY_ALLOW_BROWSER_REQUESTS", raising=False)
        importlib.reload(main)


@pytest.mark.parametrize(
    ("raw", "expected"),
    [
        ("true", True),
        ("TRUE", True),
        ("1", True),
        ("false", False),
        (" False ", False),
        ("0", False),
    ],
)
def test_the_switch_parses_true_and_false_only(raw: str, expected: bool) -> None:
    assert main._parse_allow_browser_requests(raw) is expected


@pytest.mark.parametrize("raw", ["yes", "", "on/", "maybe"])
def test_anything_else_fails_startup_with_the_reason(raw: str) -> None:
    with pytest.raises(ValueError, match="API_GATEWAY_ALLOW_BROWSER_REQUESTS"):
        main._parse_allow_browser_requests(raw)


def test_the_default_is_on() -> None:
    """The playground is a shipped feature, so the gateway accepts browsers out of
    the box; the opt-out is the operator's explicit act."""
    assert main.ALLOW_BROWSER_REQUESTS is True


def test_the_app_only_mounts_the_policy_when_it_is_on() -> None:
    """On: the middleware stack holds exactly one CORS layer, outermost. Off (the
    reloaded module in the off-state test), none -- mounted conditionally, not
    parameterized, so 'off' cannot leak headers through a dormant layer."""
    application: FastAPI = main.app
    middleware_names = [m.cls.__name__ for m in application.user_middleware]
    assert middleware_names == ["CORSMiddleware"]
