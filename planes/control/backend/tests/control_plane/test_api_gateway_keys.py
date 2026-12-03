"""The API gateway key lifecycle: what is stored, what is shown once, and what never returns.

The security properties these tests pin:

- The secret exists in the create/regenerate response body. Every list, every row,
  every log line carries only the digest and a display prefix -- this stays true
  when the administrator opts in to a stored copy, which serves only the reveal.
- The stored digest is the SHA-256 the API gateway computes independently -- the
  cross-plane contract -- so a key made here is accepted there without either side
  importing anything from the other.
- The opt-in stored copy is ciphertext, not the secret: bound to this purpose by
  its associated data, written in the same commit as the digest, cleared by
  revocation, and read back only by the administrator's per-key reveal.
- Revocation is immediate and auditable; there is no delete, and names are forever.
"""

import hashlib
import re
import logging
from collections.abc import AsyncIterator
from datetime import UTC, datetime
from pathlib import Path

import pytest
import uuid
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.api_gateway_keys import hash_api_gateway_key
from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.models import SYSTEM_USER_ID, SYSTEM_USERNAME, ApiGatewayKeyRow

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account, store_account
from control_plane.permissions import Role
from control_plane.request_identity import AuthenticationMethod


@pytest.fixture
async def keys_api(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[tuple[AsyncClient, object]]:
    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "api-keys.sqlite")
    async with session_factory() as session:
        now = datetime.now(UTC)
        await store_account(session, "admin", Role.ADMINISTRATOR, created_at=now)
        await store_account(session, "operator", Role.OPERATOR, created_at=now)
        await session.commit()

    # The encryption secret the stored copy is keyed by -- the same secret the
    # license key uses in production, pointed at a per-test file so the tests never
    # depend on (or touch) a deployment secret.
    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("test-only-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))

    application = FastAPI()
    from control_plane.api_gateway_keys import router

    application.include_router(router)
    administrator = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: administrator

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with session_factory() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as client:
        yield client, session_factory
    await database_engine.dispose()


async def create_key(client: AsyncClient, name: str = "ci-key", *, store: bool = False) -> dict:
    response = await client.post(
        "/api/v1/api-gateway/keys/create",
        json={"name": name, "store_secret_value": store},
    )
    assert response.status_code == status.HTTP_201_CREATED, response.text
    return response.json()


async def test_a_created_key_carries_its_secret_once_and_its_digest_is_the_gateways(
    keys_api,
) -> None:
    """The one response with the secret, and the digest spelled the way the API gateway
    spells it -- SHA-256 of the UTF-8 secret, lowercase hex -- because the gateway
    computes its own and the two must agree without sharing code."""
    client, session_factory = keys_api

    created = await create_key(client)

    assert created["name"] == "ci-key"
    assert created["created_by_username"] == "admin"
    assert created["revoked_at"] is None
    secret = created["key"]
    assert re.fullmatch(r"onprem-gw-[A-Za-z0-9]{32}", secret), secret
    assert created["key_prefix"] == secret[:16]
    assert len(created["key_prefix"]) < len(secret)

    async with session_factory() as session:
        row = (await session.scalars(select(ApiGatewayKeyRow))).first()
        assert row is not None
        assert row.key_digest == hash_api_gateway_key(secret)
        assert row.key_digest == hashlib.sha256(secret.encode("utf-8")).hexdigest()
        assert row.key_digest != secret
        # The secret is nowhere in the row, prefix included.
        assert secret not in (row.name, row.key_prefix, row.key_digest)


async def test_no_list_ever_carries_the_secret_not_even_a_stored_one(keys_api) -> None:
    """The list answers "which keys exist", never "what are they" -- and opting in to
    a stored copy changes nothing about that: the copy serves the reveal command,
    not the list."""
    client, _session_factory = keys_api
    created = await create_key(client, store=True)

    listed = await client.get("/api/v1/api-gateway/keys/list")

    assert listed.status_code == 200
    entries = listed.json()["api_gateway_keys"]
    assert len(entries) == 1
    assert "key" not in entries[0]
    assert created["key"] not in listed.text
    assert entries[0]["key_prefix"] == created["key_prefix"]
    # The one thing the opt-in adds to a list: the boolean, and nothing usable.
    assert entries[0]["secret_stored"] is True


async def test_a_names_lifetime_is_forever_and_the_refusal_says_which_state(keys_api) -> None:
    client, _ = keys_api
    await create_key(client)

    active_conflict = await client.post(
        "/api/v1/api-gateway/keys/create", json={"name": "ci-key"}
    )
    assert active_conflict.status_code == status.HTTP_409_CONFLICT
    assert "an active API gateway key" in active_conflict.json()["detail"]

    key_id = (await client.get("/api/v1/api-gateway/keys/list")).json()["api_gateway_keys"][0][
        "api_gateway_key_id"
    ]
    await client.post("/api/v1/api-gateway/keys/revoke", json={"api_gateway_key_id": key_id})

    revoked_conflict = await client.post(
        "/api/v1/api-gateway/keys/create", json={"name": "ci-key"}
    )
    assert revoked_conflict.status_code == status.HTTP_409_CONFLICT
    assert "a revoked API gateway key" in revoked_conflict.json()["detail"]


@pytest.mark.parametrize(
    "bad_name",
    ["CI-Key", "ci_key", "", "-ci", "a" * 65],
)
async def test_a_key_name_must_carry_nothing_a_shell_cannot(keys_api, bad_name: str) -> None:
    client, _ = keys_api

    response = await client.post("/api/v1/api-gateway/keys/create", json={"name": bad_name})

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


async def test_revocation_is_immediate_idempotent_and_recorded(keys_api) -> None:
    client, session_factory = keys_api
    created = await create_key(client)
    key_id = created["api_gateway_key_id"]

    first = await client.post(
        "/api/v1/api-gateway/keys/revoke", json={"api_gateway_key_id": key_id}
    )
    second = await client.post(
        "/api/v1/api-gateway/keys/revoke", json={"api_gateway_key_id": key_id}
    )

    assert first.status_code == 200
    assert first.json()["revoked_at"] is not None
    assert second.status_code == 200
    # The same moment, not the same string: sqlite returns the re-read timestamp
    # without its timezone marker, and idempotency is about the value.
    first_revoked_at = datetime.fromisoformat(first.json()["revoked_at"].replace("Z", "+00:00"))
    second_revoked_at = datetime.fromisoformat(second.json()["revoked_at"])
    assert second_revoked_at.replace(tzinfo=None) == first_revoked_at.replace(tzinfo=None)
    listed = await client.get(
        "/api/v1/api-gateway/keys/list", params={"include_revoked": True}
    )
    assert listed.json()["api_gateway_keys"][0]["revoked_at"] is not None


async def test_regeneration_rotates_the_secret_and_kills_the_old_one(keys_api) -> None:
    """The one reason to regenerate is that the old secret escaped, so the old digest
    must be gone the moment the new one is written."""
    client, session_factory = keys_api
    created = await create_key(client)
    key_id = created["api_gateway_key_id"]

    regenerated = await client.post(
        "/api/v1/api-gateway/keys/regenerate", json={"api_gateway_key_id": key_id}
    )

    assert regenerated.status_code == 200
    new_secret = regenerated.json()["key"]
    assert new_secret != created["key"]
    assert regenerated.json()["key_prefix"] == new_secret[:16]
    async with session_factory() as session:
        row = (await session.scalars(select(ApiGatewayKeyRow))).first()
        assert row is not None
        assert row.key_digest == hash_api_gateway_key(new_secret)
        assert row.key_digest != hash_api_gateway_key(created["key"])


async def test_a_revoked_key_is_not_regenerated(keys_api) -> None:
    client, _ = keys_api
    created = await create_key(client)
    await client.post(
        "/api/v1/api-gateway/keys/revoke",
        json={"api_gateway_key_id": created["api_gateway_key_id"]},
    )

    response = await client.post(
        "/api/v1/api-gateway/keys/regenerate",
        json={"api_gateway_key_id": created["api_gateway_key_id"]},
    )

    assert response.status_code == status.HTTP_409_CONFLICT
    assert "create a new key" in response.json()["detail"]


async def test_unknown_and_malformed_key_ids_are_told_apart(keys_api) -> None:
    client, _ = keys_api

    unknown = await client.post(
        "/api/v1/api-gateway/keys/revoke",
        json={"api_gateway_key_id": "5f0c1e0a-0000-4000-8000-000000000000"},
    )
    malformed = await client.post(
        "/api/v1/api-gateway/keys/revoke", json={"api_gateway_key_id": "ci-key"}
    )

    assert unknown.status_code == status.HTTP_404_NOT_FOUND
    assert malformed.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "not a valid API gateway key id" in malformed.json()["detail"]


async def test_reading_is_open_to_operators_and_making_keys_is_not(
    keys_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Knowing which keys exist is diagnosis; making and unmaking them is an
    administrator's act. The user override returning an Operator is the signed-in
    non-administrator: the route's permission check runs against it."""
    client, _session_factory = keys_api
    await create_key(client)
    application: FastAPI = client._transport.app  # type: ignore[attr-defined]
    operator = account("operator", Role.OPERATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: operator

    listed = await client.get("/api/v1/api-gateway/keys/list")
    created = await client.post("/api/v1/api-gateway/keys/create", json={"name": "another"})

    assert listed.status_code == 200
    assert len(listed.json()["api_gateway_keys"]) == 1
    assert created.status_code == status.HTTP_403_FORBIDDEN


# ---------------------------------------------------------------------------
# The opt-in stored copy of the secret, and the reveal that reads it back
# ---------------------------------------------------------------------------


async def test_opting_in_stores_ciphertext_and_reveal_returns_the_secret(keys_api) -> None:
    """What "Store API secret value" buys: a copy that is ciphertext at rest, agrees
    with the digest, and comes back whole from the one command allowed to read it."""
    from control_plane.api_gateway_keys import _decrypt_api_gateway_key_secret

    client, session_factory = keys_api
    created = await create_key(client, store=True)
    secret = created["key"]

    async with session_factory() as session:
        row = (await session.scalars(select(ApiGatewayKeyRow))).first()
        assert row is not None
        # The digest contract is unaffected by the opt-in.
        assert row.key_digest == hash_api_gateway_key(secret)
        # The stored copy is enveloped ciphertext, not the secret, and decrypts to it.
        assert row.encrypted_secret_value is not None
        assert row.encrypted_secret_value.startswith("v1:")
        assert secret not in row.encrypted_secret_value
        assert _decrypt_api_gateway_key_secret(row.encrypted_secret_value) == secret

    revealed = await client.post(
        "/api/v1/api-gateway/keys/reveal-secret",
        json={"api_gateway_key_id": created["api_gateway_key_id"]},
    )

    assert revealed.status_code == 200
    assert revealed.json() == {"name": "ci-key", "key": secret}


async def test_the_default_is_no_stored_copy_and_reveal_says_why_not(keys_api) -> None:
    """Off by default: the empty cell, and a reveal that names the one honest path to
    a stored copy rather than pretending a secret was lost."""
    client, session_factory = keys_api
    created = await create_key(client)

    async with session_factory() as session:
        row = (await session.scalars(select(ApiGatewayKeyRow))).first()
        assert row is not None
        assert row.encrypted_secret_value is None

    listed = await client.get("/api/v1/api-gateway/keys/list")
    assert listed.json()["api_gateway_keys"][0]["secret_stored"] is False

    revealed = await client.post(
        "/api/v1/api-gateway/keys/reveal-secret",
        json={"api_gateway_key_id": created["api_gateway_key_id"]},
    )

    assert revealed.status_code == status.HTTP_409_CONFLICT
    assert "No stored copy" in revealed.json()["detail"]
    assert "Regenerate the key" in revealed.json()["detail"]


async def test_a_stored_copy_is_bound_to_its_purpose_not_just_its_secret(keys_api) -> None:
    """Two fences hold this column to its purpose. The inner one is AES-GCM
    associated data: the real secret, enveloped exactly like a stored copy but
    written under the license key's associated data, fails authentication here.
    The outer one is the envelope: a license-key value planted wholesale is
    refused before it is even parsed. Neither path returns anything."""
    import base64 as base64_module
    import os as os_module

    from cryptography.hazmat.primitives.ciphers.aead import AESGCM

    from control_plane.config_encryption import (
        CONFIG_ENCRYPTION_ENVELOPE,
        CONFIG_ENCRYPTION_NONCE_BYTES,
        config_encryption_key,
    )
    from control_plane.license_keys import _LICENSE_KEY_ASSOCIATED_DATA, _encrypt_license_key

    client, session_factory = keys_api
    created = await create_key(client, store=True)
    secret = created["key"]

    nonce = os_module.urandom(CONFIG_ENCRYPTION_NONCE_BYTES)
    wrong_purpose_ciphertext = AESGCM(config_encryption_key()).encrypt(
        nonce, secret.encode("utf-8"), _LICENSE_KEY_ASSOCIATED_DATA
    )
    wrong_purpose_payload = f"{CONFIG_ENCRYPTION_ENVELOPE}:" + base64_module.urlsafe_b64encode(
        nonce + wrong_purpose_ciphertext
    ).decode("ascii")
    license_key_value = _encrypt_license_key("ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE")

    for planted, must_not_appear in (
        (wrong_purpose_payload, secret),
        (license_key_value, "ONPRM"),
    ):
        async with session_factory() as session:
            row = (await session.scalars(select(ApiGatewayKeyRow))).first()
            assert row is not None
            row.encrypted_secret_value = planted
            await session.commit()

        revealed = await client.post(
            "/api/v1/api-gateway/keys/reveal-secret",
            json={"api_gateway_key_id": created["api_gateway_key_id"]},
        )

        assert revealed.status_code == status.HTTP_409_CONFLICT
        detail = revealed.json()["detail"]
        # The operator wording carries the action; which fence refused
        # (authentication, envelope) is support's question, answered by the
        # error report, not by a library class name in the response.
        assert "cannot be read" in detail
        assert "Restore the control plane's encryption secret" in detail
        assert "InvalidTag" not in detail
        assert "ValueError" not in detail
        assert must_not_appear not in detail


async def test_a_corrupt_or_unenveloped_stored_copy_is_refused_with_the_reason(
    keys_api,
) -> None:
    client, session_factory = keys_api
    created = await create_key(client, store=True)

    for damaged in ("not-a-v1-payload", "v1:####"):
        async with session_factory() as session:
            row = (await session.scalars(select(ApiGatewayKeyRow))).first()
            assert row is not None
            row.encrypted_secret_value = damaged
            await session.commit()

        revealed = await client.post(
            "/api/v1/api-gateway/keys/reveal-secret",
            json={"api_gateway_key_id": created["api_gateway_key_id"]},
        )

        assert revealed.status_code == status.HTTP_409_CONFLICT
        assert "cannot be read" in revealed.json()["detail"]


async def test_reveal_is_an_administrators_act(keys_api, monkeypatch: pytest.MonkeyPatch) -> None:
    """The stored copy must not turn every reader of the list into a user of every
    key: reveal refuses a signed-in non-administrator exactly as create does."""
    client, _session_factory = keys_api
    created = await create_key(client, store=True)
    application: FastAPI = client._transport.app  # type: ignore[attr-defined]
    operator = account("operator", Role.OPERATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: operator

    listed = await client.get("/api/v1/api-gateway/keys/list")
    revealed = await client.post(
        "/api/v1/api-gateway/keys/reveal-secret",
        json={"api_gateway_key_id": created["api_gateway_key_id"]},
    )

    assert listed.status_code == 200
    assert listed.json()["api_gateway_keys"][0]["secret_stored"] is True
    assert revealed.status_code == status.HTTP_403_FORBIDDEN


async def test_revocation_clears_the_stored_copy_and_reveal_names_the_moment(keys_api) -> None:
    client, session_factory = keys_api
    created = await create_key(client, store=True)

    revoked = await client.post(
        "/api/v1/api-gateway/keys/revoke",
        json={"api_gateway_key_id": created["api_gateway_key_id"]},
    )

    assert revoked.status_code == 200
    assert revoked.json()["secret_stored"] is False
    async with session_factory() as session:
        row = (await session.scalars(select(ApiGatewayKeyRow))).first()
        assert row is not None
        assert row.revoked_at is not None
        # The row, the digest, and the audit trail remain; the secret material does not.
        assert row.encrypted_secret_value is None
        assert row.key_digest == hash_api_gateway_key(created["key"])

    revealed = await client.post(
        "/api/v1/api-gateway/keys/reveal-secret",
        json={"api_gateway_key_id": created["api_gateway_key_id"]},
    )

    assert revealed.status_code == status.HTTP_409_CONFLICT
    assert "was revoked at" in revealed.json()["detail"]
    assert "cleared with the revocation" in revealed.json()["detail"]


async def test_regeneration_replaces_digest_and_stored_copy_in_one_write(keys_api) -> None:
    """The digest and the stored copy travel together: after a regenerate the copy is
    the new secret, never the old one, and the storage choice can be flipped either
    way -- the one documented path into and out of keeping a copy."""
    from control_plane.api_gateway_keys import _decrypt_api_gateway_key_secret

    client, session_factory = keys_api
    created = await create_key(client, store=True)
    key_id = created["api_gateway_key_id"]

    async def stored_value() -> str | None:
        async with session_factory() as session:
            row = (await session.scalars(select(ApiGatewayKeyRow))).first()
            assert row is not None
            return row.encrypted_secret_value

    # Unset keeps the choice: the copy follows the new secret.
    kept = await client.post(
        "/api/v1/api-gateway/keys/regenerate", json={"api_gateway_key_id": key_id}
    )
    assert kept.status_code == 200
    new_secret = kept.json()["key"]
    assert _decrypt_api_gateway_key_secret((await stored_value()) or "") == new_secret
    async with session_factory() as session:
        row = (await session.scalars(select(ApiGatewayKeyRow))).first()
        assert row is not None
        assert row.key_digest == hash_api_gateway_key(new_secret)
        assert created["key"] not in (row.encrypted_secret_value or "")

    # Explicit off empties the cell; the response still shows the secret once.
    stopped = await client.post(
        "/api/v1/api-gateway/keys/regenerate",
        json={"api_gateway_key_id": key_id, "store_secret_value": False},
    )
    assert stopped.status_code == 200
    assert stopped.json()["key"]
    assert await stored_value() is None

    # Explicit on refills it with the newest secret.
    restarted = await client.post(
        "/api/v1/api-gateway/keys/regenerate",
        json={"api_gateway_key_id": key_id, "store_secret_value": True},
    )
    assert restarted.status_code == 200
    assert _decrypt_api_gateway_key_secret((await stored_value()) or "") == restarted.json()["key"]

    # And a key created without the choice can opt in the same way.
    plain = await create_key(client, name="plain-key")
    opted_in = await client.post(
        "/api/v1/api-gateway/keys/regenerate",
        json={"api_gateway_key_id": plain["api_gateway_key_id"], "store_secret_value": True},
    )
    assert opted_in.status_code == 200


async def test_an_unreadable_stored_copy_names_the_key_the_impact_and_the_fix(
    keys_api, monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    """A stored copy keyed by a different encryption secret is an expected, fixable
    state: the message says which key, that the API gateway still accepts it, and
    what to do -- and carries neither the secret nor a bare exception class."""
    client, _session_factory = keys_api
    created = await create_key(client, store=True)

    other_secret_path = tmp_path / "a-different-encryption-key"
    other_secret_path.write_text("a-different-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(other_secret_path))

    revealed = await client.post(
        "/api/v1/api-gateway/keys/reveal-secret",
        json={"api_gateway_key_id": created["api_gateway_key_id"]},
    )

    assert revealed.status_code == status.HTTP_409_CONFLICT
    detail = revealed.json()["detail"]
    assert "'ci-key'" in detail
    assert "still accepts this key" in detail
    assert "Restore the control plane's encryption secret" in detail
    assert "regenerate the key" in detail
    assert created["key"] not in detail


async def test_the_reveal_log_line_carries_the_name_never_the_secret(
    keys_api, caplog: pytest.LogCaptureFixture
) -> None:
    client, _session_factory = keys_api
    created = await create_key(client, store=True)

    with caplog.at_level(logging.INFO, logger="uvicorn.error"):
        revealed = await client.post(
            "/api/v1/api-gateway/keys/reveal-secret",
            json={"api_gateway_key_id": created["api_gateway_key_id"]},
        )

    assert revealed.status_code == 200
    assert "ci-key" in caplog.text
    assert "Revealed the stored API gateway key secret" in caplog.text
    assert created["key"] not in caplog.text


# ---------------------------------------------------------------------------
# What the operator never sees: the internals behind a refused write or a
# unreadable stored copy (the redaction layer's HTTP edge)
# ---------------------------------------------------------------------------


async def test_a_failed_write_answers_the_defect_shape_not_the_internals(
    tmp_path,
) -> None:
    """A commit failure is a defect: the operator gets the report pointer, never
    the exception class name or the store's own text."""
    engine, session_factory = await create_sqlite_sessions(
        tmp_path / "api-keys-failing-commit.sqlite"
    )
    # The creator row must exist before every commit starts refusing.
    async with session_factory() as session:
        await store_account(session, "admin", Role.ADMINISTRATOR, created_at=datetime.now(UTC))
        await session.commit()
    from control_plane.api_gateway_keys import router as api_gateway_keys_router

    application = FastAPI()
    application.include_router(api_gateway_keys_router)
    administrator = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: administrator

    class CommitRefusingSession:
        def __init__(self, inner: AsyncSession) -> None:
            self._inner = inner

        def __getattr__(self, name: str) -> object:
            return getattr(self._inner, name)

        async def commit(self) -> None:
            raise RuntimeError(
                "sqlite3.OperationalError: no such table: /var/lib/sgx/enclave.sock"
            )

    async def override_session():
        async with session_factory() as session:
            yield CommitRefusingSession(session)  # type: ignore[misc]

    application.dependency_overrides[get_session] = override_session
    try:
        async with AsyncClient(
            transport=ASGITransport(app=application), base_url="http://test"
        ) as client:
            response = await client.post(
                "/api/v1/api-gateway/keys/create",
                json={"name": "ci-key", "store_secret_value": False},
            )
        assert response.status_code == 500, response.text
        detail = str(response.json().get("detail", ""))
        assert "error report has been generated" in detail
        assert "RuntimeError" not in detail
        assert "sqlite3" not in detail
        assert "/var/lib" not in detail
    finally:
        await engine.dispose()


async def test_an_unreadable_stored_copy_names_the_action_not_the_crypto(
    keys_api,
) -> None:
    """A stored copy the encryption secret cannot unlock: the refusal keeps its
    operator action and carries no exception class names or library internals."""
    client, session_factory = keys_api
    created = await create_key(client, store=True)

    async with session_factory() as session:
        row = (await session.scalars(select(ApiGatewayKeyRow))).first()
        assert row is not None
        row.encrypted_secret_value = "v1:not-valid-base64-!!!"
        await session.commit()

    revealed = await client.post(
        "/api/v1/api-gateway/keys/reveal-secret",
        json={"api_gateway_key_id": created["api_gateway_key_id"]},
    )

    assert revealed.status_code == 409, revealed.text
    detail = str(revealed.json().get("detail", ""))
    assert "Restore the control plane's encryption secret" in detail
    assert "ValueError" not in detail
    assert "binascii" not in detail


async def test_a_malformed_key_id_is_refused_without_the_librarys_words(
    keys_api,
) -> None:
    client, _session_factory = keys_api
    response = await client.post(
        "/api/v1/api-gateway/keys/reveal-secret",
        json={"api_gateway_key_id": "not-a-uuid"},
    )
    assert response.status_code == 422, response.text
    detail = str(response.json().get("detail", ""))
    assert "not a valid API gateway key id" in detail
    assert "badly formed" not in detail
    assert "hexadecimal" not in detail


async def test_the_list_says_why_each_key_action_is_unavailable(keys_api) -> None:
    """Show Key, Regenerate and Revoke are always drawn on the page; the list carries,
    per key, the operator-worded reason each one is disabled, and None exactly when
    the command would accept it."""
    client, _session_factory = keys_api
    stored = await create_key(client, "stored-key", store=True)
    unstored = await create_key(client, "unstored-key")
    revoked = await create_key(client, "revoked-key", store=True)
    await client.post(
        "/api/v1/api-gateway/keys/revoke",
        json={"api_gateway_key_id": revoked["api_gateway_key_id"]},
    )

    listed = await client.get(
        "/api/v1/api-gateway/keys/list", params={"include_revoked": True}
    )
    entries = {entry["name"]: entry for entry in listed.json()["api_gateway_keys"]}

    assert entries["stored-key"]["secret_unavailable_reason"] is None
    assert entries["stored-key"]["regenerate_unavailable_reason"] is None
    assert entries["stored-key"]["revoke_unavailable_reason"] is None
    assert "Regenerate it with" in entries["unstored-key"]["secret_unavailable_reason"]
    assert entries["unstored-key"]["regenerate_unavailable_reason"] is None
    assert "revoked" in entries["revoked-key"]["secret_unavailable_reason"]
    assert "create a new key" in entries["revoked-key"]["regenerate_unavailable_reason"]
    assert "already revoked" in entries["revoked-key"]["revoke_unavailable_reason"]
    # The list's "available" agrees with the command: the stored key reveals.
    revealed = await client.post(
        "/api/v1/api-gateway/keys/reveal-secret",
        json={"api_gateway_key_id": stored["api_gateway_key_id"]},
    )
    assert revealed.status_code == 200
    assert unstored["secret_stored"] is False


async def test_a_non_administrator_sees_every_key_action_unavailable_with_the_reason(
    keys_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    client, _session_factory = keys_api
    await create_key(client, store=True)
    application: FastAPI = client._transport.app  # type: ignore[attr-defined]
    operator = account("operator", Role.OPERATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: operator

    entry = (await client.get("/api/v1/api-gateway/keys/list")).json()["api_gateway_keys"][0]

    assert "api-gateway-keys:reveal" in entry["secret_unavailable_reason"]
    assert "Administrator role" in entry["secret_unavailable_reason"]
    assert "api-gateway-keys:write" in entry["regenerate_unavailable_reason"]
    assert "api-gateway-keys:write" in entry["revoke_unavailable_reason"]


async def test_the_list_leaves_out_revoked_and_system_keys_unless_asked(keys_api) -> None:
    """Active operator keys by default; revoked keys and the control plane's own
    service keys (created by the system user) each on their own request."""
    client, session_factory = keys_api
    await create_key(client, "active-key")
    revoked = await create_key(client, "revoked-key")
    await client.post(
        "/api/v1/api-gateway/keys/revoke",
        json={"api_gateway_key_id": revoked["api_gateway_key_id"]},
    )
    async with session_factory() as session:
        now = datetime.now(UTC)
        await store_account(session, SYSTEM_USERNAME, Role.VIEWER, user_id=SYSTEM_USER_ID, password_hash=None, account_kind="service-account", created_at=now,)
        await session.flush()
        session.add(
            ApiGatewayKeyRow(
                api_gateway_key_id=uuid.uuid4(),
                name="service-___probe___",
                key_prefix="onprem-gw-probe0",
                key_digest=hash_api_gateway_key("onprem-gw-___probe___"),
                created_by_user_id=SYSTEM_USER_ID,
                created_at=now,
            )
        )
        await session.commit()

    async def listed_names(**params: bool) -> set[str]:
        response = await client.get("/api/v1/api-gateway/keys/list", params=params)
        assert response.status_code == 200, response.text
        return {entry["name"] for entry in response.json()["api_gateway_keys"]}

    assert await listed_names() == {"active-key"}
    assert await listed_names(include_revoked=True) == {"active-key", "revoked-key"}
    assert await listed_names(include_system=True) == {"active-key", "service-___probe___"}
    assert await listed_names(include_revoked=True, include_system=True) == {
        "active-key",
        "revoked-key",
        "service-___probe___",
    }


async def test_a_control_plane_api_key_makes_and_regenerates_an_api_gateway_key(
    tmp_path: Path,
) -> None:
    """An agent holds what the browser holds: with api-gateway-keys:write, a control
    plane API key makes the API gateway key it tests a deployed model with, and the
    audit log names the control plane API key that made it."""
    from control_plane.api_gateway_keys import router
    from control_plane.models import ControlPlaneAuditLogRow

    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "agent.sqlite")
    administrator_id = uuid.uuid4()
    async with session_factory() as session:
        await store_account(
            session, "agent-owner", Role.ADMINISTRATOR, user_id=administrator_id,
            created_at=datetime.now(UTC),
        )
        await session.commit()
    control_plane_api_key_id = uuid.uuid4()
    agent = account(
        "agent-owner",
        Role.ADMINISTRATOR,
        user_id=administrator_id,
        authentication_method=AuthenticationMethod.CONTROL_PLANE_API_KEY,
    ).model_copy(update={"control_plane_api_key_id": control_plane_api_key_id})
    application = FastAPI()
    application.include_router(router)
    application.dependency_overrides[require_user] = lambda: agent

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with session_factory() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    try:
        async with AsyncClient(
            transport=ASGITransport(app=application), base_url="http://test"
        ) as client:
            created = await client.post(
                "/api/v1/api-gateway/keys/create", json={"name": "probe-agent-test"}
            )
            assert created.status_code == status.HTTP_201_CREATED, created.text
            secret = created.json()["key"]
            assert re.fullmatch(r"onprem-gw-[A-Za-z0-9]{32}", secret)

            regenerated = await client.post(
                "/api/v1/api-gateway/keys/regenerate",
                json={"api_gateway_key_id": created.json()["api_gateway_key_id"]},
            )
            assert regenerated.status_code == status.HTTP_200_OK, regenerated.text
            assert regenerated.json()["key"] != secret

            # Revealing an API gateway key's stored secret is not privileged either:
            # the key reaches the route, which answers that no copy was stored.
            revealed = await client.post(
                "/api/v1/api-gateway/keys/reveal-secret",
                json={"api_gateway_key_id": created.json()["api_gateway_key_id"]},
            )
            assert revealed.status_code == status.HTTP_409_CONFLICT, revealed.text
            assert "No stored copy" in revealed.json()["detail"]

        async with session_factory() as session:
            records = (
                await session.scalars(
                    select(ControlPlaneAuditLogRow).order_by(ControlPlaneAuditLogRow.occurred_at)
                )
            ).all()
        assert [record.action for record in records] == [
            "api-gateway-key.create",
            "api-gateway-key.regenerate",
        ]
        assert {record.actor_control_plane_api_key_id for record in records} == {
            control_plane_api_key_id
        }
    finally:
        await database_engine.dispose()


async def test_a_control_plane_api_key_without_the_permission_makes_no_api_gateway_key(
    tmp_path: Path,
) -> None:
    from control_plane.api_gateway_keys import router

    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "viewer.sqlite")
    viewer = account(
        "viewer", Role.VIEWER, authentication_method=AuthenticationMethod.CONTROL_PLANE_API_KEY
    )
    application = FastAPI()
    application.include_router(router)
    application.dependency_overrides[require_user] = lambda: viewer

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with session_factory() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    try:
        async with AsyncClient(
            transport=ASGITransport(app=application), base_url="http://test"
        ) as client:
            refused = await client.post(
                "/api/v1/api-gateway/keys/create", json={"name": "probe-viewer"}
            )
        assert refused.status_code == status.HTTP_403_FORBIDDEN, refused.text
        assert "api-gateway-keys:write" in refused.json()["detail"]
    finally:
        await database_engine.dispose()
