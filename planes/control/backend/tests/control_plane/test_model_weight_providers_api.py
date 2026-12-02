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
from control_plane.models import ControlPlaneAuditLogRow, CachedFileSetProviderSigningPolicyRow
from control_plane.permissions import Role
from tests.control_plane.accounts import account
from tests.control_plane.model_weight_test_support import (
    add_model_catalog,
    desired_model_weight_row,
    inference_node_row,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

PROVIDERS = "/api/v1/settings/model-weight-providers"


@pytest.fixture
async def api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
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
    huggingface = providers["huggingface"]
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
