"""API gateway key enforcement at the gateway's entry points.

The properties these tests pin:

- Every path that reaches an engine is behind the key check, including the debug paths
  by inference service id and by replica id -- leaving them open would make them the
  way around every key -- and `/v1/models`, because a deployment's model names are not
  public.
- `/healthz` stays open: liveness must not depend on credentials.
- The check precedes routing and body reading: a client that cannot authenticate has
  no claim on a 503's worth of route-table work, and an unroutable model is not
  revealed to an unauthenticated one.
- The refusal arrives in the shape the client's SDK parses, with the reason the check
  actually found -- missing, unrecognized, revoked, or the database being unreachable,
  which is a 503 rather than a guess in either direction.
- The presented key never reaches a log line; its first characters do, which is how an
  operator tells which key a failing client keeps sending.
"""

import asyncio
import logging
import uuid
from collections.abc import AsyncIterator, Callable
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

import httpx
import pytest
from registry_support import selected

from api_gateway import api_key_auth as api_key_auth_module
from api_gateway import main
from api_gateway.api_key_auth import (
    ApiKeyCheck,
    ApiKeyCheckOutcome,
    ApiKeyDatabaseUnavailable,
    PostgresApiKeyTable,
    hash_presented_api_key,
)
from api_gateway.gateway_metrics import GatewayMetrics
from api_gateway.tunnel import GatewayRoute, GatewayUpstream, TunnelHttpResponseHead

REPLICA_JSON = b'{"choices": [{"text": "hi"}]}'
VALID_KEY = "onprem-valid-key-material"
REVOKED_KEY = "onprem-revoked-key-material"
UNKNOWN_KEY = "onprem-nobody-has-this"
ENGINE = GatewayUpstream(container="engine", port=8080)


class _FakeAuth:
    """Stands in for the PostgreSQL check with the same three answers it can give."""

    def __init__(self, *, unavailable: bool = False) -> None:
        self.unavailable = unavailable
        self.checks: list[str] = []

    async def check(self, presented_key: str) -> ApiKeyCheckOutcome:
        self.checks.append(presented_key)
        if self.unavailable:
            raise ApiKeyDatabaseUnavailable("the API gateway key database could not be asked (test)")
        if presented_key == VALID_KEY:
            return ApiKeyCheckOutcome(ApiKeyCheck.VALID, key_name="ci")
        if presented_key == REVOKED_KEY:
            return ApiKeyCheckOutcome(ApiKeyCheck.REVOKED)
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

    def advertised_routing_model_ids(self) -> tuple[str, ...]:
        return ("qwen3.8-27b",)

    def _answer(
        self, *, inference_service_id: str, inference_service_replica_id: str, routing_model_id: str
    ):
        async def replica_body() -> AsyncIterator[bytes]:
            yield REPLICA_JSON

        return (
            selected(GatewayRoute(
                inference_node_id="node-a",
                inference_gateway_session_id="session-a",
                inference_service_id=inference_service_id,
                inference_service_replica_id=inference_service_replica_id,
                routing_model_id=routing_model_id,
                api_family_upstreams=(("API_PROTOCOL_OPENAI", ENGINE),),
            )),
            TunnelHttpResponseHead(
                status_code=200,
                headers=(
                    ("content-type", b"application/json"),
                    # An engine that sends the header itself: the gateway's value replaces it.
                    (main.REPLICA_ID_RESPONSE_HEADER, b"___probe___"),
                ),
            ),
            replica_body(),
        )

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
    ):
        self.forwarded.append({"path": path, "body": body, "api_protocol": api_protocol})
        return self._answer(
            inference_service_id="service-a",
            inference_service_replica_id="replica-a",
            routing_model_id=routing_model_id,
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
    ):
        self.forwarded.append({"path": path, "body": body, "upstream": upstream})
        return self._answer(
            inference_service_id=inference_service_id,
            inference_service_replica_id="replica-a",
            routing_model_id="",
        )

    async def request_for_inference_service_replica(
        self,
        *,
        inference_service_replica_id: str,
        upstream: GatewayUpstream,
        method: str,
        path: str,
        headers: list[tuple[str, bytes]],
        body: bytes,
    ):
        self.forwarded.append({"path": path, "body": body, "upstream": upstream})
        return self._answer(
            inference_service_id="service-a",
            inference_service_replica_id=inference_service_replica_id,
            routing_model_id="",
        )


@pytest.fixture
async def gateway(request: pytest.FixtureRequest, monkeypatch: pytest.MonkeyPatch):
    registry = _FakeRegistry()
    auth = _FakeAuth(unavailable=getattr(request, "param", False))
    monkeypatch.setattr(main, "registry", registry)
    monkeypatch.setattr(main, "gateway_metrics", registry.metrics)
    monkeypatch.setattr(main, "api_key_auth", auth)
    transport = httpx.ASGITransport(app=main.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://gateway") as client:
        yield client, registry, auth


def chat_body() -> dict[str, Any]:
    return {"model": "qwen3.8-27b", "messages": [{"role": "user", "content": "hi"}]}


async def test_a_valid_key_in_either_header_family_reaches_the_model(gateway) -> None:
    client, registry, _auth = gateway

    bearer = await client.post(
        "/v1/chat/completions", json=chat_body(), headers={"authorization": f"Bearer {VALID_KEY}"}
    )
    anthropic_style = await client.post(
        "/v1/chat/completions", json=chat_body(), headers={"x-api-key": VALID_KEY}
    )
    lowercase_scheme = await client.post(
        "/v1/chat/completions", json=chat_body(), headers={"authorization": f"bearer {VALID_KEY}"}
    )

    assert bearer.status_code == 200, bearer.text
    assert anthropic_style.status_code == 200
    assert lowercase_scheme.status_code == 200
    assert len(registry.forwarded) == 3


async def test_no_key_is_a_401_in_the_shape_the_clients_path_parses(gateway) -> None:
    client, _registry, _auth = gateway

    openai_shaped = await client.post("/v1/chat/completions", json=chat_body())
    anthropic_shaped = await client.post(
        "/v1/messages",
        json={"model": "qwen3.8-27b", "max_tokens": 8, "messages": [{"role": "user", "content": "hi"}]},
    )

    assert openai_shaped.status_code == 401
    assert openai_shaped.json()["error"]["code"] == "missing_api_key"
    assert "Authorization: Bearer" in openai_shaped.json()["error"]["message"]
    assert anthropic_shaped.status_code == 401
    assert anthropic_shaped.json()["error"]["type"] == "authentication_error"
    assert anthropic_shaped.json()["error"]["code"] == "missing_api_key"


async def test_the_anthropic_shaped_401_names_which_key_refusal_it_is(gateway) -> None:
    """Anthropic's ``authentication_error`` covers all three key refusals; ``code`` tells them apart."""
    client, _registry, _auth = gateway
    body = {"model": "qwen3.8-27b", "max_tokens": 8, "messages": [{"role": "user", "content": "hi"}]}

    unrecognized = await client.post("/v1/messages", json=body, headers={"x-api-key": UNKNOWN_KEY})
    revoked = await client.post("/v1/messages", json=body, headers={"x-api-key": REVOKED_KEY})

    assert unrecognized.status_code == 401
    assert unrecognized.json()["type"] == "error"
    assert unrecognized.json()["error"]["type"] == "authentication_error"
    assert unrecognized.json()["error"]["code"] == "invalid_api_key"
    assert revoked.status_code == 401
    assert revoked.json()["error"]["type"] == "authentication_error"
    assert revoked.json()["error"]["code"] == "revoked_api_key"


async def test_an_unrecognized_key_and_a_revoked_key_are_told_apart(gateway) -> None:
    client, _registry, _auth = gateway

    unrecognized = await client.post(
        "/v1/chat/completions", json=chat_body(), headers={"authorization": f"Bearer {UNKNOWN_KEY}"}
    )
    revoked = await client.post(
        "/v1/chat/completions", json=chat_body(), headers={"authorization": f"Bearer {REVOKED_KEY}"}
    )

    assert unrecognized.status_code == 401
    assert unrecognized.json()["error"]["code"] == "invalid_api_key"
    assert revoked.status_code == 401
    assert revoked.json()["error"]["code"] == "revoked_api_key"
    assert "revoked" in revoked.json()["error"]["message"]


async def test_the_check_precedes_routing_so_an_unauthenticated_client_learns_nothing(
    gateway,
) -> None:
    """Not even which models exist: an unroutable model name behind a bad key is a 401,
    not the 503 that would name the models this gateway serves."""
    client, registry, _auth = gateway

    response = await client.post(
        "/v1/chat/completions",
        json={"model": "a-model-nobody-deployed", "messages": []},
        headers={"authorization": f"Bearer {UNKNOWN_KEY}"},
    )

    assert response.status_code == 401
    assert registry.forwarded == []


async def test_the_key_database_being_unreachable_is_a_503_never_a_guess(
    gateway, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A gateway that cannot ask its key database cannot authenticate, and must not
    either wave clients through or lock them out under a 401 that blames their key."""
    client, registry, auth = gateway
    auth.unavailable = True

    response = await client.post(
        "/v1/chat/completions", json=chat_body(), headers={"authorization": f"Bearer {VALID_KEY}"}
    )

    assert response.status_code == 503
    assert response.json()["error"]["code"] == "auth_unavailable"
    assert "could not authenticate" in response.json()["error"]["message"]
    assert registry.forwarded == []


async def test_both_debug_paths_are_behind_the_same_check(gateway) -> None:
    """They reach the same engines as the model-name paths, so leaving them open would
    make them the way around every key."""
    client, registry, _auth = gateway

    for path in (
        "/_debug/services/service-a/engine/8080/v1/chat/completions",
        "/_debug/replicas/replica-a/engine/8080/v1/chat/completions",
    ):
        refused = await client.post(path, json={})
        unrecognized = await client.post(path, json={}, headers={"x-api-key": UNKNOWN_KEY})
        allowed = await client.post(path, json=chat_body(), headers={"x-api-key": VALID_KEY})

        assert refused.status_code == 401, path
        assert refused.json()["error"]["code"] == "missing_api_key"
        assert unrecognized.status_code == 401, path
        assert unrecognized.json()["error"]["code"] == "invalid_api_key"
        assert allowed.status_code == 200, allowed.text

    assert [(entry["path"], entry["upstream"]) for entry in registry.forwarded] == [
        ("/v1/chat/completions", ENGINE),
        ("/v1/chat/completions", ENGINE),
    ]


async def test_a_debug_path_forwards_the_rest_of_the_path_and_the_query_to_the_named_port(
    gateway,
) -> None:
    client, registry, _auth = gateway

    response = await client.get(
        "/_debug/replicas/replica-a/parser/9000/metrics/raw?format=text",
        headers={"x-api-key": VALID_KEY},
    )

    assert response.status_code == 200, response.text
    assert registry.forwarded == [
        {
            "path": "/metrics/raw?format=text",
            "body": b"",
            "upstream": GatewayUpstream(container="parser", port=9000),
        }
    ]


@pytest.mark.parametrize("port", ["0", "65536", "08080", "http", "-1", "80a"])
async def test_a_debug_path_with_a_port_that_is_not_a_port_number_is_a_400_naming_the_shape(
    gateway, port: str
) -> None:
    client, registry, _auth = gateway

    for path in (
        f"/_debug/services/service-a/engine/{port}/v1/models",
        f"/_debug/replicas/replica-a/engine/{port}/v1/models",
    ):
        response = await client.get(path, headers={"x-api-key": VALID_KEY})

        assert response.status_code == 400, path
        message = response.json()["error"]["message"]
        assert f"{port!r} is not a port number between 1 and 65535" in message
        assert "/_debug/services/<inference service id>/<container>/<port>/<path>" in message
        assert "/_debug/replicas/<replica id>/<container>/<port>/<path>" in message
    assert registry.forwarded == []


async def test_a_bad_debug_port_is_refused_only_after_the_key_check(gateway) -> None:
    """An unauthenticated client learns nothing about the path's shape either."""
    client, registry, _auth = gateway

    response = await client.get("/_debug/services/service-a/engine/0/v1/models")

    assert response.status_code == 401
    assert registry.forwarded == []


async def test_every_forwarded_response_names_the_replica_that_answered(gateway) -> None:
    client, _registry, _auth = gateway

    by_model = await client.post(
        "/v1/chat/completions", json=chat_body(), headers={"x-api-key": VALID_KEY}
    )
    by_replica = await client.post(
        "/_debug/replicas/replica-b/engine/8080/v1/chat/completions",
        json=chat_body(),
        headers={"x-api-key": VALID_KEY},
    )

    assert by_model.status_code == 200
    assert by_model.headers[main.REPLICA_ID_RESPONSE_HEADER] == "replica-a"
    assert by_replica.status_code == 200
    assert by_replica.headers[main.REPLICA_ID_RESPONSE_HEADER] == "replica-b"
    # One header, the gateway's: the engine's own copy never reaches the client.
    assert by_model.headers.get_list(main.REPLICA_ID_RESPONSE_HEADER) == ["replica-a"]
    assert by_replica.headers.get_list(main.REPLICA_ID_RESPONSE_HEADER) == ["replica-b"]


async def test_the_model_list_is_behind_the_check_and_health_is_not(gateway) -> None:
    """A deployment's model names are not public information; liveness is for the
    infrastructure, and must not depend on credentials."""
    client, _registry, _auth = gateway

    refused = await client.get("/v1/models")
    allowed = await client.get("/v1/models", headers={"x-api-key": VALID_KEY})
    health = await client.get("/healthz")

    assert refused.status_code == 401
    assert allowed.status_code == 200
    assert "qwen3.8-27b" in allowed.json()["data"][0]["id"]
    assert health.status_code == 200
    # Liveness of the HTTP API and nothing else: the gateway holds no certificate whose
    # state it could report.
    assert health.json() == {"status": "ok"}


async def test_the_presented_key_never_reaches_a_log_line_but_its_head_does(
    gateway, caplog: pytest.LogCaptureFixture
) -> None:
    client, _registry, _auth = gateway

    with caplog.at_level(logging.WARNING):
        await client.post(
            "/v1/chat/completions",
            json=chat_body(),
            headers={"authorization": f"Bearer {UNKNOWN_KEY}"},
        )

    assert UNKNOWN_KEY not in caplog.text
    assert UNKNOWN_KEY[:12] in caplog.text


async def test_every_refusal_is_counted_with_its_own_reason(gateway) -> None:
    client, registry, _auth = gateway

    await client.post("/v1/chat/completions", json=chat_body())
    await client.post(
        "/v1/chat/completions", json=chat_body(), headers={"authorization": f"Bearer {UNKNOWN_KEY}"}
    )
    await client.post(
        "/v1/chat/completions", json=chat_body(), headers={"authorization": f"Bearer {REVOKED_KEY}"}
    )

    exposition = registry.metrics.render()
    # Authentication refusals happen before a route matched and before the key was
    # accepted, so both attribution labels are the empty "never attributed" value.
    assert (
        'onprem_ai_api_gateway_rejections_total{api_gateway_key_name="",'
        'operation="chat_completions",reason="missing_api_key",'
        'routing_model_id=""} 1.0' in exposition
    )
    assert (
        'onprem_ai_api_gateway_rejections_total{api_gateway_key_name="",'
        'operation="chat_completions",reason="invalid_api_key",'
        'routing_model_id=""} 1.0' in exposition
    )
    assert (
        'onprem_ai_api_gateway_rejections_total{api_gateway_key_name="",'
        'operation="chat_completions",reason="revoked_api_key",'
        'routing_model_id=""} 1.0' in exposition
    )


async def test_the_digest_spelling_is_the_one_both_planes_agree_on() -> None:
    """The cross-plane contract, pinned on both sides of it: lowercase hex SHA-256 of
    the UTF-8 secret, with no shared code to drift."""
    import hashlib

    secret = "onprem-some-secret-material"
    assert hash_presented_api_key(secret) == hashlib.sha256(secret.encode("utf-8")).hexdigest()
    assert hash_presented_api_key(secret) == hash_presented_api_key(secret)
    assert hash_presented_api_key("onprem-other") != hash_presented_api_key(secret)


async def test_a_gateway_without_keys_configured_accepts_as_it_always_did(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Auth disabled is None, not a flag: the handlers cannot distinguish 'off' from
    'not yet started', so the startup log is the one place the state is stated."""
    registry = _FakeRegistry()
    monkeypatch.setattr(main, "registry", registry)
    monkeypatch.setattr(main, "gateway_metrics", registry.metrics)
    monkeypatch.setattr(main, "api_key_auth", None)
    transport = httpx.ASGITransport(app=main.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://gateway") as client:
        response = await client.post("/v1/chat/completions", json=chat_body())

    assert response.status_code == 200


# ---------------------------------------------------------------------------
# The key table in memory: one refresh per second, checks that touch no database
# ---------------------------------------------------------------------------

NEW_SECRET = "onprem-brand-new-key-material"
KEY_ID = uuid.UUID("b1867cf2-4c1e-4b0e-9d92-8d63a2f60a71")


def _key_row(digest: str, *, name: str = "ci", revoked: bool = False) -> dict[str, Any]:
    return {
        "api_gateway_key_id": KEY_ID,
        "name": name,
        "key_digest": digest,
        "revoked_at": datetime(2026, 9, 13, 12, 0, tzinfo=UTC) if revoked else None,
    }


class _FakePool:
    """Stands in for the asyncpg pool: hands back whatever rows it holds, or raises
    the exception it holds -- the two things the real one can do to a refresh."""

    def __init__(self, rows: Any) -> None:
        self.rows = rows
        self.fetch_calls = 0
        self.closed = False

    async def fetch(self, query: str) -> Any:
        self.fetch_calls += 1
        if isinstance(self.rows, Exception):
            raise self.rows
        return self.rows

    async def close(self) -> None:
        self.closed = True


async def _started_table(
    monkeypatch: pytest.MonkeyPatch, pool: _FakePool
) -> PostgresApiKeyTable:
    async def fake_create_pool(*args: Any, **kwargs: Any) -> _FakePool:
        return pool

    monkeypatch.setattr(api_key_auth_module.asyncpg, "create_pool", fake_create_pool)
    # An interval of an hour: the refresh LOOP never fires inside a test; the
    # tests drive _refresh_once directly, which is the unit the loop schedules.
    table = PostgresApiKeyTable(
        database_url="postgresql://onprem_ai:onprem_ai@postgres:5432/onprem_ai",
        refresh_interval_seconds=3600.0,
    )
    await table.start()
    return table


async def test_startup_takes_one_snapshot_and_checks_touch_no_database(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The point of the mechanism: the first snapshot is part of startup, and a
    request's check is a hash and a dictionary lookup -- the pool is asked once,
    never per request."""
    pool = _FakePool(
        [
            _key_row(hash_presented_api_key(VALID_KEY), name="ci"),
            _key_row(hash_presented_api_key(REVOKED_KEY), name="nightly", revoked=True),
        ]
    )
    table = await _started_table(monkeypatch, pool)

    assert pool.fetch_calls == 1
    assert (await table.check(VALID_KEY)).check is ApiKeyCheck.VALID
    assert (await table.check(VALID_KEY)).key_name == "ci"
    assert (await table.check(UNKNOWN_KEY)).check is ApiKeyCheck.INVALID
    assert (await table.check(REVOKED_KEY)).check is ApiKeyCheck.REVOKED
    # Three checks, still one database question.
    assert pool.fetch_calls == 1

    await table.aclose()
    assert pool.closed


async def test_a_refresh_carries_made_and_revoked_keys_within_one_interval(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The contract the refresh buys: whatever the control plane did to the table --
    a new key, a revocation -- reaches the gateway's answers on the next refresh."""
    pool = _FakePool([_key_row(hash_presented_api_key(VALID_KEY), name="ci")])
    table = await _started_table(monkeypatch, pool)
    assert (await table.check(NEW_SECRET)).check is ApiKeyCheck.INVALID

    pool.rows = [
        _key_row(hash_presented_api_key(VALID_KEY), name="ci", revoked=True),
        _key_row(hash_presented_api_key(NEW_SECRET), name="fresh"),
    ]
    await table._refresh_once()

    assert (await table.check(VALID_KEY)).check is ApiKeyCheck.REVOKED
    fresh_outcome = await table.check(NEW_SECRET)
    assert fresh_outcome.check is ApiKeyCheck.VALID
    assert fresh_outcome.key_name == "fresh"

    await table.aclose()


async def test_a_failed_refresh_serves_the_last_good_snapshot_until_it_is_too_stale(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A brief database blip must not lock every client out, and a long one must not
    wave everyone through: the last good snapshot serves while it is fresher than
    the threshold, and beyond it the check refuses rather than guess."""
    pool = _FakePool([_key_row(hash_presented_api_key(VALID_KEY), name="ci")])

    async def fake_create_pool(*args: Any, **kwargs: Any) -> _FakePool:
        return pool

    monkeypatch.setattr(api_key_auth_module.asyncpg, "create_pool", fake_create_pool)
    table = PostgresApiKeyTable(
        database_url="postgresql://onprem_ai:onprem_ai@postgres:5432/onprem_ai",
        refresh_interval_seconds=3600.0,
        max_stale_seconds=0.05,
    )
    await table.start()

    # The database goes away: the refresh fails loudly...
    pool.rows = RuntimeError("connection refused (test)")
    with pytest.raises(RuntimeError, match="connection refused"):
        await table._refresh_once()
    # ...and the last good snapshot keeps answering.
    assert (await table.check(VALID_KEY)).check is ApiKeyCheck.VALID

    # Until it is older than the threshold -- then authentication refuses.
    await asyncio.sleep(0.08)
    with pytest.raises(ApiKeyDatabaseUnavailable, match="not fresh"):
        await table.check(VALID_KEY)

    await table.aclose()


async def test_a_table_that_never_refreshed_refuses_rather_than_guess() -> None:
    """No snapshot at all is the startup state's failure mode made visible: not
    every-key-valid, not every-key-invalid, an explicit unavailability."""
    table = PostgresApiKeyTable(
        database_url="postgresql://onprem_ai:onprem_ai@postgres:5432/onprem_ai"
    )

    with pytest.raises(ApiKeyDatabaseUnavailable, match="<never>"):
        await table.check(VALID_KEY)


# -- the gateway's own read-only database role -----------------------------------------


def test_the_database_url_carries_the_gateways_role_and_its_secret_password() -> None:
    from api_gateway.api_key_auth import api_gateway_database_url

    url = api_gateway_database_url(
        "postgresql://postgres:5432/onprem_ai", "___probe___p@ss/w:rd"
    )
    assert url == "postgresql://onprem_ai_api_gateway:___probe___p%40ss%2Fw%3Ard@postgres:5432/onprem_ai"


@pytest.mark.parametrize(
    ("raw", "reason"),
    [
        ("postgresql://onprem_ai:owner@postgres:5432/onprem_ai", "no user and no password"),
        ("postgresql://onprem_ai@postgres:5432/onprem_ai", "no user and no password"),
        ("mysql://postgres:5432/onprem_ai", "postgres:// or postgresql://"),
        ("postgresql://postgres:5432/", "must name a database"),
    ],
)
def test_a_database_url_with_credentials_or_unusable_is_refused(raw: str, reason: str) -> None:
    from api_gateway.api_key_auth import api_gateway_database_url

    with pytest.raises(ValueError, match=reason) as refused:
        api_gateway_database_url(raw, "___probe___secret")
    # The refusal never repeats a credential the URL carried.
    assert "owner" not in str(refused.value)
    assert "___probe___secret" not in str(refused.value)


def test_the_password_file_is_read_and_its_absence_named(tmp_path: Path) -> None:
    from api_gateway.api_key_auth import read_api_gateway_database_password

    secret = tmp_path / "api_gateway_database_password"
    secret.write_text("___probe___secret\n", encoding="utf-8")
    assert read_api_gateway_database_password(str(secret)) == "___probe___secret"
    with pytest.raises(ValueError, match=str(tmp_path / "missing")):
        read_api_gateway_database_password(str(tmp_path / "missing"))
