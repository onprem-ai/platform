"""Configuration → Providers: the signing policy belongs to the model weight provider."""

import uuid
from pathlib import Path
from unittest.mock import AsyncMock

import pytest
from fastapi import status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.models import (
    CachedFileSetProviderSigningPolicyRow,
    ControlPlaneAuditLogRow,
    ControlPlaneSecretRow,
)
from control_plane.permissions import Role
from tests.control_plane.accounts import account
from tests.control_plane.model_weight_test_support import (
    add_model_catalog,
    desired_model_weight_row,
    inference_node_row,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

PROVIDERS = "/api/v1/settings/model-weight-providers"
#: Shaped like a Hugging Face access token and unmistakably not one.
ACCESS_TOKEN = "hf_" + "probe0" * 6


@pytest.fixture
async def api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("___probe___-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "providers.sqlite")

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    from control_plane.main import fastapi_app

    admin = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = lambda: admin
    fastapi_app.dependency_overrides[get_session] = override_get_session
    notification_bus = AsyncMock()
    fastapi_app.state.control_plane_notification_bus = notification_bus
    try:
        async with AsyncClient(transport=ASGITransport(app=fastapi_app), base_url="http://test") as client:
            yield client, sessions, notification_bus, fastapi_app
    finally:
        fastapi_app.dependency_overrides.clear()
        del fastapi_app.state.control_plane_notification_bus
        await engine.dispose()


async def test_the_list_names_every_provider_with_the_installation_policy(api) -> None:
    """The first read makes each provider's row from the installation's settings:
    OnPrem AI's signer, the identity alone. Hugging Face says why it is not verified."""
    client, sessions, _bus, _app = api
    async with sessions() as database_session:
        node_id = uuid.uuid4()
        database_session.add(inference_node_row(node_id))
        await database_session.flush()
        await add_model_catalog(database_session)
        database_session.add(desired_model_weight_row(node_id, "org--Model-A--model"))
        await database_session.commit()

    answer = await client.get(f"{PROVIDERS}/list")

    assert answer.status_code == 200, answer.text
    providers = {item["provider"]: item for item in answer.json()["model_weight_providers"]}
    assert list(providers) == ["onprem-ai", "huggingface"]
    onprem = providers["onprem-ai"]
    assert onprem["label"] == "OnPrem AI model storage"
    assert onprem["access"] == "license-key"
    assert onprem["signs_model_weights"] is True
    assert onprem["signing_unavailable_reason"] is None
    assert onprem["verify_signatures"] is True
    assert onprem["sigstore_identity"] == "https://onprem.ai/signing/model-weights"
    assert onprem["sigstore_issuer"] is None
    assert onprem["model_weight_count"] == 1
    assert onprem["access_token_configured"] is None
    assert "license key" in onprem["access_token_unavailable_reason"]
    huggingface = providers["huggingface"]
    assert huggingface["access_token_unavailable_reason"] is None
    assert huggingface["access"] == "access-token"
    assert huggingface["access_token_configured"] is False
    assert huggingface["signs_model_weights"] is False
    assert "publishes no signatures" in huggingface["signing_unavailable_reason"]
    assert huggingface["model_weight_count"] == 0


async def test_setting_the_policy_tells_every_inference_node_and_is_audited(api) -> None:
    client, sessions, notification_bus, _app = api
    node_ids = [uuid.uuid4(), uuid.uuid4()]
    async with sessions() as database_session:
        for node_id in node_ids:
            database_session.add(inference_node_row(node_id))
        await database_session.commit()

    answer = await client.post(
        f"{PROVIDERS}/update-signing-policy",
        json={
            "provider": "onprem-ai",
            "verify_signatures": True,
            "sigstore_identity": "  release@onprem.ai  ",
            "sigstore_issuer": "",
        },
    )

    assert answer.status_code == 200, answer.text
    onprem = answer.json()["model_weight_providers"][0]
    assert onprem["sigstore_identity"] == "release@onprem.ai"
    assert onprem["sigstore_issuer"] is None
    assert notification_bus.publish_inference_node_state_changed.await_count == len(node_ids)
    async with sessions() as database_session:
        row = await database_session.get(CachedFileSetProviderSigningPolicyRow, "onprem-ai")
        assert row is not None and row.sigstore_identity == "release@onprem.ai"
        (record,) = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "model-weight-provider.update-signing-policy"
                )
            )
        ).all()
    assert record.parameters is not None
    assert record.parameters["sigstore_identity"] == "release@onprem.ai"


async def test_a_provider_that_signs_nothing_and_an_unknown_one_are_refused(api) -> None:
    client, _sessions, notification_bus, _app = api

    unsigned = await client.post(
        f"{PROVIDERS}/update-signing-policy",
        json={"provider": "huggingface", "verify_signatures": False},
    )
    unknown = await client.post(
        f"{PROVIDERS}/update-signing-policy",
        json={"provider": "___probe___-nothing", "verify_signatures": False},
    )

    assert unsigned.status_code == status.HTTP_409_CONFLICT
    assert "publishes no signatures" in unsigned.json()["detail"]
    assert unknown.status_code == status.HTTP_404_NOT_FOUND
    assert "onprem-ai, huggingface" in unknown.json()["detail"]
    notification_bus.publish_inference_node_state_changed.assert_not_awaited()


async def test_the_trust_the_policy_narrows_is_read_here(api) -> None:
    client, _sessions, _bus, _app = api

    answer = await client.get(f"{PROVIDERS}/model-signing-trust")

    assert answer.status_code == 200, answer.text


async def _audit_records(sessions, action: str) -> list[ControlPlaneAuditLogRow]:
    async with sessions() as database_session:
        return list(
            (
                await database_session.scalars(
                    select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == action)
                )
            ).all()
        )


async def test_setting_the_access_token_stores_it_encrypted_and_tells_every_inference_node(
    api,
) -> None:
    """The token is stored as ciphertext, the answer says only that one is configured,
    every registered node is told so its next desired state carries it, and the audit
    record names the provider and never the token."""
    client, sessions, notification_bus, _app = api
    node_ids = [uuid.uuid4(), uuid.uuid4()]
    async with sessions() as database_session:
        for node_id in node_ids:
            database_session.add(inference_node_row(node_id))
        await database_session.commit()

    answer = await client.post(
        f"{PROVIDERS}/set-access-token",
        json={"provider": "huggingface", "access_token": f"  {ACCESS_TOKEN}\n"},
    )

    assert answer.status_code == 200, answer.text
    assert ACCESS_TOKEN not in answer.text
    providers = {item["provider"]: item for item in answer.json()["model_weight_providers"]}
    assert providers["huggingface"]["access_token_configured"] is True
    assert providers["onprem-ai"]["access_token_configured"] is None
    assert notification_bus.publish_inference_node_state_changed.await_count == len(node_ids)
    async with sessions() as database_session:
        row = await database_session.get(ControlPlaneSecretRow, "huggingface_access_token")
        assert row is not None
        assert ACCESS_TOKEN not in row.encrypted_value
        assert row.encrypted_value.startswith("v1:")
    (record,) = await _audit_records(sessions, "model-weight-provider.set-access-token")
    assert record.parameters == {"provider": "huggingface"}


async def test_a_stored_access_token_reads_back_for_the_desired_state_and_is_replaced(api) -> None:
    client, sessions, _bus, _app = api
    from control_plane.model_weight_provider_access_tokens import read_huggingface_access_token

    async with sessions() as database_session:
        assert await read_huggingface_access_token(database_session) is None

    first = await client.post(
        f"{PROVIDERS}/set-access-token",
        json={"provider": "huggingface", "access_token": ACCESS_TOKEN},
    )
    replacement = ACCESS_TOKEN + "replaced"
    second = await client.post(
        f"{PROVIDERS}/set-access-token",
        json={"provider": "huggingface", "access_token": replacement},
    )

    assert first.status_code == 200, first.text
    assert second.status_code == 200, second.text
    async with sessions() as database_session:
        assert await read_huggingface_access_token(database_session) == replacement


async def test_clearing_the_access_token_removes_it_and_is_safe_to_repeat(api) -> None:
    client, sessions, notification_bus, _app = api
    async with sessions() as database_session:
        database_session.add(inference_node_row(uuid.uuid4()))
        await database_session.commit()
    stored = await client.post(
        f"{PROVIDERS}/set-access-token",
        json={"provider": "huggingface", "access_token": ACCESS_TOKEN},
    )
    assert stored.status_code == 200, stored.text
    notification_bus.publish_inference_node_state_changed.reset_mock()

    cleared = await client.post(f"{PROVIDERS}/clear-access-token", json={"provider": "huggingface"})
    again = await client.post(f"{PROVIDERS}/clear-access-token", json={"provider": "huggingface"})

    for answer in (cleared, again):
        assert answer.status_code == 200, answer.text
        providers = {item["provider"]: item for item in answer.json()["model_weight_providers"]}
        assert providers["huggingface"]["access_token_configured"] is False
    async with sessions() as database_session:
        assert await database_session.get(ControlPlaneSecretRow, "huggingface_access_token") is None
    # Only the clear that removed a token changes what the nodes are sent.
    assert notification_bus.publish_inference_node_state_changed.await_count == 1
    assert len(await _audit_records(sessions, "model-weight-provider.clear-access-token")) == 2


async def test_an_access_token_is_refused_for_a_provider_that_takes_none_and_an_unknown_one(
    api,
) -> None:
    client, sessions, notification_bus, _app = api

    license_keyed = await client.post(
        f"{PROVIDERS}/set-access-token",
        json={"provider": "onprem-ai", "access_token": ACCESS_TOKEN},
    )
    unknown = await client.post(
        f"{PROVIDERS}/set-access-token",
        json={"provider": "___probe___-nothing", "access_token": ACCESS_TOKEN},
    )
    cleared_license_keyed = await client.post(
        f"{PROVIDERS}/clear-access-token", json={"provider": "onprem-ai"}
    )

    assert license_keyed.status_code == status.HTTP_409_CONFLICT
    assert "license key" in license_keyed.json()["detail"]
    assert "Configuration" in license_keyed.json()["detail"]
    assert cleared_license_keyed.status_code == status.HTTP_409_CONFLICT
    assert unknown.status_code == status.HTTP_404_NOT_FOUND
    assert "onprem-ai, huggingface" in unknown.json()["detail"]
    for answer in (license_keyed, unknown, cleared_license_keyed):
        assert ACCESS_TOKEN not in answer.text
    notification_bus.publish_inference_node_state_changed.assert_not_awaited()
    async with sessions() as database_session:
        assert await database_session.get(ControlPlaneSecretRow, "huggingface_access_token") is None


@pytest.mark.parametrize(
    "malformed",
    ["   ", "hf_probe with a space", "hf_probe\twith-a-tab", "hf_pr\u00f6be", "x" * 513],
    ids=["blank", "space", "tab", "not-ascii", "too-long"],
)
async def test_a_malformed_access_token_is_refused_with_the_reason_and_never_echoed(
    api, malformed: str
) -> None:
    """A token goes into an HTTP header as it is, so one that cannot be a header value is
    refused before it is stored, and the refusal never repeats what was typed."""
    client, sessions, notification_bus, _app = api

    answer = await client.post(
        f"{PROVIDERS}/set-access-token",
        json={"provider": "huggingface", "access_token": malformed},
    )

    assert answer.status_code == status.HTTP_422_UNPROCESSABLE_ENTITY, answer.text
    if malformed.strip():
        assert malformed not in answer.text
    notification_bus.publish_inference_node_state_changed.assert_not_awaited()
    async with sessions() as database_session:
        assert await database_session.get(ControlPlaneSecretRow, "huggingface_access_token") is None
