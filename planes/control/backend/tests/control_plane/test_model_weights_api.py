import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path
from unittest.mock import AsyncMock

import httpx
import pytest
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.model_weight_providers import (
    OnpremAiModelWeightSource,
    model_weight_display,
)
from control_plane.model_weights import (
    ModelArtifactInventorySnapshot,
    build_model_artifact_inventory,
)
from control_plane.models import (
    ControlPlaneAuditLogRow,
    ObservedInferenceNodeCachedFileSetRow,
    DesiredInferenceNodeModelImageRow,
    DesiredInferenceNodeCachedFileSetRow,
    InferenceNodeRow,
)
from control_plane.notifications import INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from control_plane.observed_progress import (
    InferenceNodeObservedProgressCache,
    TransferProgressSnapshot,
)

from tests.control_plane.catalog_test_support import (
    TEST_MODEL_CATALOG_ID,
    CatalogDirectoryForTests,
    catalog_directory_for_tests,
    profile_model_weights_cache_key,
    test_profile_compose,
    test_profile_marker,
    MemoryDocumentObjectStore,
    import_default_model_catalog,
)
from tests.control_plane.model_weight_test_support import (
    FakeRegistry,
    add_connected_inference_node,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.observed_progress_test_support import FakeRedis
from tests.control_plane.accounts import account
from control_plane.permissions import Role

VLLM_IMAGE_ID = "vllm/vllm-openai:v0.19.1-cu130"
MODEL_A_WEIGHT_ID = profile_model_weights_cache_key("model-a")
VLLM_DIGEST = "sha256:2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c"


class ApiHarness:
    def __init__(
        self, client, sessions, service, bus, inference_node_id, progress_cache, registry=None
    ) -> None:
        self.registry = registry
        self.client = client
        self.sessions = sessions
        self.service = service
        self.bus = bus
        self.inference_node_id = inference_node_id
        self.progress_cache = progress_cache


@pytest.fixture
async def api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[ApiHarness]:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    catalog_dir = tmp_path / "catalog"
    for name in ("model-a", "model-b"):
        entry = catalog_dir / "rtx6k" / name
        entry.mkdir(parents=True)
        (entry / "ai-deploy.yaml").write_text(
            test_profile_marker(name), encoding="utf-8"
        )
        (entry / "compose.yaml").write_text(
            test_profile_compose(), encoding="utf-8"
        )
    # A profile declaring the size of its weights: 40 GiB.
    sized = catalog_dir / "rtx6k" / "sized"
    sized.mkdir(parents=True)
    (sized / "ai-deploy.yaml").write_text(
        test_profile_marker("sized").replace(
            "model:\n  format:", "model:\n  weights_disk_size_bytes: 42949672960\n  format:"
        ),
        encoding="utf-8",
    )
    (sized / "compose.yaml").write_text(test_profile_compose(), encoding="utf-8")
    monkeypatch.setattr(CatalogDirectoryForTests, "path", catalog_dir)

    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "api.sqlite")
    object_store = MemoryDocumentObjectStore()
    await import_default_model_catalog(sessions, object_store)
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)

    async def override_get_session():
        async with sessions() as session:
            yield session

    operator = account("operator", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = lambda: operator
    fastapi_app.dependency_overrides[get_session] = override_get_session
    service = AsyncMock()
    service.push_desired_state.return_value = True
    bus = AsyncMock()
    progress_cache = InferenceNodeObservedProgressCache(FakeRedis())
    fastapi_app.state.inference_management_service = service
    fastapi_app.state.control_plane_notification_bus = bus
    fastapi_app.state.inference_node_observed_progress_cache = progress_cache
    fastapi_app.state.document_object_store = object_store
    registry = FakeRegistry()
    fastapi_app.state.image_registry_client = httpx.AsyncClient(
        transport=httpx.MockTransport(registry.handle)
    )
    async with AsyncClient(
        transport=ASGITransport(app=fastapi_app), base_url="http://test"
    ) as client:
        yield ApiHarness(
            client, sessions, service, bus, inference_node_id, progress_cache, registry
        )
    fastapi_app.dependency_overrides.clear()
    del fastapi_app.state.document_object_store
    await fastapi_app.state.image_registry_client.aclose()
    del fastapi_app.state.image_registry_client
    del fastapi_app.state.inference_management_service
    del fastapi_app.state.control_plane_notification_bus
    del fastapi_app.state.inference_node_observed_progress_cache
    await engine.dispose()


COMMAND_PATH = "/api/v1/inference-nodes"


def _download_body(inference_node_id: uuid.UUID, deploy_profile_path: str) -> dict[str, str]:
    return {
        "inference_node_id": str(inference_node_id),
        "model_catalog_id": TEST_MODEL_CATALOG_ID,
        "deploy_profile_path": deploy_profile_path,
    }


def _weight_body(inference_node_id: uuid.UUID, provider: str, cache_key: str) -> dict[str, str]:
    return {
        "inference_node_id": str(inference_node_id),
        "provider": provider,
        "cache_key": cache_key,
    }


def _image_body(inference_node_id: uuid.UUID, model_image_id: str) -> dict[str, str]:
    return {"inference_node_id": str(inference_node_id), "model_image_id": model_image_id}


@pytest.mark.asyncio
async def test_request_download_is_accepted_idempotent_and_announced(api: ApiHarness) -> None:
    path = f"{COMMAND_PATH}/model-artifacts/request-download"
    response = await api.client.post(
        path, json=_download_body(api.inference_node_id, "rtx6k/model-a")
    )
    assert response.status_code == 202, response.text
    inventory = response.json()
    assert inventory["inference_node_id"] == str(api.inference_node_id)
    assert inventory["connection_status"] == "connected"
    assert inventory["storage"] == []
    assert inventory["transfers_by_id"] == {}
    assert list(inventory["model_weights_by_id"]) == [f"onprem-ai/{MODEL_A_WEIGHT_ID}"]
    # Both containers reference one image: one desired model image, keyed by its id.
    assert list(inventory["model_images_by_id"]) == [VLLM_IMAGE_ID]
    (model_image,) = inventory["model_images_by_id"].values()
    assert model_image["model_image_id"] == VLLM_IMAGE_ID
    assert model_image["image_reference"] == VLLM_IMAGE_ID
    assert model_image["expected_digest"] == VLLM_DIGEST
    assert model_image["retention_policy"] == "RETENTION_POLICY_RETAIN"
    assert model_image["phase"] is None
    assert model_image["digest"] is None
    assert model_image["error"] is None
    (model_weight,) = inventory["model_weights_by_id"].values()
    assert model_weight["model_weights_cache_key"] == MODEL_A_WEIGHT_ID
    assert model_weight["provider"] == "onprem-ai"
    source = OnpremAiModelWeightSource(
        repository="org--model-a--model", files=["config.json", "model.safetensors"]
    )
    assert model_weight["display"] == model_weight_display(source).model_dump(mode="json")
    # The org is the repository name before its first "--"; the title drops a trailing
    # "--model".
    assert (model_weight["display"]["org"], model_weight["display"]["title"]) == (
        "org",
        "model-a",
    )
    assert {
        "source",
        "display_name",
        "directory_name",
        "download_provider",
    }.isdisjoint(model_weight)
    assert model_weight["retention_policy"] == "RETENTION_POLICY_RETAIN"
    assert model_weight["phase"] is None
    assert model_weight["error"] is None
    # The request records the profile: the node's artifacts form its one group, and
    # nothing uses them yet, so both can be removed.
    (group,) = inventory["deploy_profile_groups"]
    assert (group["model_catalog_id"], group["deploy_profile_path"]) == (TEST_MODEL_CATALOG_ID, "rtx6k/model-a")
    assert group["in_model_catalog"] is True
    assert group["model_weight_keys"] == [f"onprem-ai/{MODEL_A_WEIGHT_ID}"]
    assert group["model_image_ids"] == [VLLM_IMAGE_ID]
    assert group["inference_services"] == []
    assert group["requested_deploy_profile_digest"] is not None
    assert group["requested_deploy_profile_digest"] == group["current_deploy_profile_digest"]
    assert group["deploy_profile_changed_since_request"] is False
    assert inventory["unlinked_model_weight_keys"] == []
    assert inventory["unlinked_model_image_ids"] == []
    for artifact in (model_weight, model_image):
        assert [
            (profile["model_catalog_id"], profile["deploy_profile_path"])
            for profile in artifact["usage"]["deploy_profiles"]
        ] == [(TEST_MODEL_CATALOG_ID, "rtx6k/model-a")]
        assert artifact["usage"]["inference_services"] == []
        assert artifact["usage"]["removal_blocked_reason"] is None
    api.service.push_desired_state.assert_awaited_once_with(
        api.inference_node_id, force_new_revision=False
    )
    api.bus.publish_inference_node_state_changed.assert_awaited_once_with(
        event_type=INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED,
        inference_node_id=api.inference_node_id,
    )

    second = await api.client.post(
        path, json=_download_body(api.inference_node_id, "rtx6k/model-a")
    )
    assert second.status_code == 202
    assert len(second.json()["model_weights_by_id"]) == 1
    assert len(second.json()["model_images_by_id"]) == 1
    async with api.sessions() as session:
        rows = (await session.scalars(select(DesiredInferenceNodeCachedFileSetRow))).all()
        image_rows = (await session.scalars(select(DesiredInferenceNodeModelImageRow))).all()
    assert [(row.provider, row.cache_key) for row in rows] == [
        ("onprem-ai", MODEL_A_WEIGHT_ID)
    ]
    assert [(row.model_image_id, row.expected_digest) for row in image_rows] == [
        (VLLM_IMAGE_ID, VLLM_DIGEST)
    ]
    # Weights and images of one request are announced as one desired-state change each.
    assert api.service.push_desired_state.await_count == 2

    listed = await api.client.get(
        f"{COMMAND_PATH}/model-artifacts/list",
        params={"inference_node_id": str(api.inference_node_id)},
    )
    assert listed.status_code == 200
    assert listed.json()["model_weights_by_id"] == second.json()["model_weights_by_id"]
    assert listed.json()["model_images_by_id"] == second.json()["model_images_by_id"]

    # The CRUD-shaped routes are gone, not retained as compatibility aliases.
    old_node_path = f"/api/inference-nodes/{api.inference_node_id}"
    assert (await api.client.get(f"{old_node_path}/model-artifacts")).status_code == 404
    assert (
        await api.client.post(
            f"{old_node_path}/downloads",
            json={"model_catalog_id": TEST_MODEL_CATALOG_ID, "deploy_profile_path": "rtx6k/model-a"},
        )
    ).status_code == 404
    assert (
        await api.client.delete(f"{old_node_path}/model-weights/onprem-ai/{MODEL_A_WEIGHT_ID}")
    ).status_code == 404


@pytest.mark.asyncio
async def test_command_requests_reject_unknown_properties(api: ApiHarness) -> None:
    response = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/retry",
        json={
            **_weight_body(api.inference_node_id, "onprem-ai", "missing"),
            "unexpected": True,
        },
    )
    assert response.status_code == 422
    assert response.json()["detail"][0]["loc"] == ["body", "unexpected"]


@pytest.mark.asyncio
async def test_removed_node_rejects_download_requests(tmp_path: Path, api: ApiHarness) -> None:
    removed_id = uuid.uuid4()
    await add_connected_inference_node(
        api.sessions, removed_id, display_name="gone", administrative_state="removed"
    )
    response = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(removed_id, "rtx6k/model-a"),
    )
    assert response.status_code == 409
    assert str(removed_id) in response.json()["detail"]


@pytest.mark.asyncio
async def test_retry_forces_new_revision_and_delete_removes_desired_weight(
    api: ApiHarness,
) -> None:
    path = f"{COMMAND_PATH}/cached-file-sets"
    created = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    (inventory_key,) = created.json()["model_weights_by_id"].keys()
    assert inventory_key == f"onprem-ai/{MODEL_A_WEIGHT_ID}"
    api.service.push_desired_state.reset_mock()

    retried = await api.client.post(
        f"{path}/retry",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )
    assert retried.status_code == 202
    answered = retried.json()
    # The revision the push stored (the harness's push is a fake that builds none).
    assert isinstance(answered["desired_state_revision"], int)
    retried_weight = answered["inference_node_model_artifacts"]["model_weights_by_id"][inventory_key]
    # Shown requested again until the node reports on the new revision.
    assert retried_weight["display_state"]["kind"] == "queued"
    assert retried_weight["display_state"]["label"] == "Retry requested"
    api.service.push_desired_state.assert_awaited_once_with(
        api.inference_node_id, force_new_revision=True
    )

    deleted = await api.client.post(
        f"{path}/remove",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )
    assert deleted.status_code == 200, deleted.text
    assert (deleted.json()["provider"], deleted.json()["cache_key"]) == ("onprem-ai", MODEL_A_WEIGHT_ID)
    assert api.service.push_desired_state.await_count == 2
    assert api.bus.publish_inference_node_state_changed.await_count == 3
    listed = await api.client.get(
        f"{COMMAND_PATH}/model-artifacts/list",
        params={"inference_node_id": str(api.inference_node_id)},
    )
    assert listed.json()["model_weights_by_id"] == {}
    # Removing the weight leaves the config's image desired.
    assert list(listed.json()["model_images_by_id"]) == [VLLM_IMAGE_ID]


@pytest.mark.asyncio
async def test_model_image_retry_and_delete_accept_ids_with_slashes_and_colons(
    api: ApiHarness,
) -> None:
    created = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    assert list(created.json()["model_images_by_id"]) == [VLLM_IMAGE_ID]
    api.service.push_desired_state.reset_mock()
    images_path = f"{COMMAND_PATH}/model-artifacts/model-images"

    retried = await api.client.post(
        f"{images_path}/retry", json=_image_body(api.inference_node_id, VLLM_IMAGE_ID)
    )
    assert retried.status_code == 202, retried.text
    assert VLLM_IMAGE_ID in retried.json()["inference_node_model_artifacts"]["model_images_by_id"]
    assert (
        retried.json()["inference_node_model_artifacts"]["model_images_by_id"][VLLM_IMAGE_ID][
            "display_state"
        ]["label"]
        == "Retry requested"
    )
    api.service.push_desired_state.assert_awaited_once_with(
        api.inference_node_id, force_new_revision=True
    )

    deleted = await api.client.post(
        f"{images_path}/remove", json=_image_body(api.inference_node_id, VLLM_IMAGE_ID)
    )
    assert deleted.status_code == 200, deleted.text
    assert deleted.json()["model_image_id"] == VLLM_IMAGE_ID
    api.service.push_desired_state.assert_awaited_with(
        api.inference_node_id, force_new_revision=False
    )
    listed = await api.client.get(
        f"{COMMAND_PATH}/model-artifacts/list",
        params={"inference_node_id": str(api.inference_node_id)},
    )
    assert listed.json()["model_images_by_id"] == {}
    # The config's weight stays desired; the image alone was removed.
    assert list(listed.json()["model_weights_by_id"]) == [f"onprem-ai/{MODEL_A_WEIGHT_ID}"]
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceNodeModelImageRow))).all() == []

    # Requesting the config again re-adds only the missing image.
    again = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    assert again.status_code == 202
    assert list(again.json()["model_images_by_id"]) == [VLLM_IMAGE_ID]
    assert len(again.json()["model_weights_by_id"]) == 1


@pytest.mark.asyncio
async def test_inventory_snapshot_is_keyed_by_ids(api: ApiHarness) -> None:
    created = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    (inventory_key,) = created.json()["model_weights_by_id"].keys()
    model_weights_cache_key = created.json()["model_weights_by_id"][inventory_key]["model_weights_cache_key"]
    await api.progress_cache.store_transfer_progress(
        api.inference_node_id,
        TransferProgressSnapshot(
            transfer_id="t-1",
            resource_id=model_weights_cache_key,
            resource_kind="RESOURCE_KIND_MODEL_WEIGHT",
            phase="TRANSFER_PHASE_DOWNLOADING",
            completed_bytes=400,
            total_bytes=1000,
            progress_percent=40,
            bytes_per_second=1024,
            status_message="Downloading 3 of 12 files",
            error=None,
            started_at=datetime.now(UTC).isoformat(),
            updated_at=datetime.now(UTC).isoformat(),
        ),
    )
    # A transfer waiting out its retry backoff carries its next attempt's
    # deadline, so the operator-facing inventory can say when it retries.
    next_retry_at = datetime.now(UTC) + timedelta(seconds=45)
    await api.progress_cache.store_transfer_progress(
        api.inference_node_id,
        TransferProgressSnapshot(
            transfer_id="t-2",
            resource_id=model_weights_cache_key,
            resource_kind="RESOURCE_KIND_MODEL_WEIGHT",
            phase="TRANSFER_PHASE_DOWNLOADING",
            completed_bytes=0,
            total_bytes=1000,
            progress_percent=0,
            bytes_per_second=0,
            status_message="Waiting to retry: temporary refusal",
            error=None,
            started_at=datetime.now(UTC).isoformat(),
            updated_at=datetime.now(UTC).isoformat(),
            next_retry_at=next_retry_at.isoformat(),
        ),
    )
    async with api.sessions() as session:
        snapshot = await build_model_artifact_inventory(session, api.progress_cache)
    assert isinstance(snapshot, ModelArtifactInventorySnapshot)
    payload = snapshot.model_dump(mode="json")
    node = payload["inference_nodes_by_id"][str(api.inference_node_id)]
    assert node["display_name"] == "gpu-1"
    assert node["connection_status"] == "connected"
    assert list(node["model_weights_by_id"]) == [inventory_key]
    assert list(node["model_images_by_id"]) == [VLLM_IMAGE_ID]
    assert node["model_images_by_id"][VLLM_IMAGE_ID]["expected_digest"] == VLLM_DIGEST
    assert node["transfers_by_id"]["t-1"]["status_message"] == "Downloading 3 of 12 files"
    assert node["transfers_by_id"]["t-1"]["bytes_per_second"] == 1024
    assert node["transfers_by_id"]["t-1"]["resource_id"] == model_weights_cache_key
    assert node["transfers_by_id"]["t-1"]["next_retry_at"] is None
    assert node["transfers_by_id"]["t-2"]["status_message"] == "Waiting to retry: temporary refusal"
    # The deadline rides as an instant; JSON renders UTC with a Z suffix,
    # so compare the parsed times rather than the spelling.
    assert datetime.fromisoformat(node["transfers_by_id"]["t-2"]["next_retry_at"]) == next_retry_at


def _weights_storage(available_bytes: int, *, error: dict | None = None) -> list[dict]:
    return [
        {
            "kind": "STORAGE_KIND_MODEL_WEIGHTS",
            "storage_id": "model-weights",
            "capacity_bytes": 100 << 30,
            "used_bytes": (100 << 30) - available_bytes,
            "available_bytes": available_bytes,
            "writable": True,
            "error": error,
        }
    ]


async def _set_storage(api: ApiHarness, storage: list[dict] | None) -> None:
    async with api.sessions() as session:
        node = await session.get(InferenceNodeRow, api.inference_node_id)
        node.storage_inventory = storage
        await session.commit()


@pytest.mark.asyncio
async def test_a_download_that_cannot_fit_is_refused_with_the_numbers(api: ApiHarness) -> None:
    await _set_storage(api, _weights_storage(49152))

    response = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/sized"),
    )

    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert "rtx6k/sized" in detail
    assert "need 40 GiB" in detail
    assert "storage for model weights has 0 GiB free of 100 GiB" in detail
    assert "Nothing was requested" in detail
    assert "under Downloads" in detail
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceNodeCachedFileSetRow))).all() == []
        assert (await session.scalars(select(DesiredInferenceNodeModelImageRow))).all() == []
    api.service.push_desired_state.assert_not_awaited()


@pytest.mark.asyncio
async def test_a_download_that_fits_or_cannot_be_judged_is_accepted(api: ApiHarness) -> None:
    path = f"{COMMAND_PATH}/model-artifacts/request-download"
    # Enough space.
    await _set_storage(api, _weights_storage(41 << 30))
    assert (
        await api.client.post(path, json=_download_body(api.inference_node_id, "rtx6k/sized"))
    ).status_code == 202
    # Already requested: the declared size covers weights the node already holds, so
    # the remainder is unknown and a repeat is never refused.
    await _set_storage(api, _weights_storage(49152))
    assert (
        await api.client.post(path, json=_download_body(api.inference_node_id, "rtx6k/sized"))
    ).status_code == 202
    # A profile that declares no size is not judged.
    assert (
        await api.client.post(path, json=_download_body(api.inference_node_id, "rtx6k/model-a"))
    ).status_code == 202


@pytest.mark.asyncio
async def test_an_unreported_storage_is_not_judged(api: ApiHarness) -> None:
    await _set_storage(api, None)
    response = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/sized"),
    )
    assert response.status_code == 202, response.text


@pytest.mark.asyncio
async def test_a_storage_reported_with_an_error_is_not_judged(api: ApiHarness) -> None:
    await _set_storage(
        api,
        _weights_storage(
            0,
            error={
                "code": "storage-unavailable",
                "message": "Could not inspect the cached file set directory",
                "retryable": True,
                "context": {},
            },
        ),
    )
    response = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/sized"),
    )
    assert response.status_code == 202, response.text


def _images_storage(available_bytes: int) -> dict:
    return {
        "kind": "STORAGE_KIND_MODEL_REGISTRY",
        "storage_id": "container-images",
        "capacity_bytes": 200 << 30,
        "used_bytes": (200 << 30) - available_bytes,
        "available_bytes": available_bytes,
        "writable": True,
        "error": None,
    }


@pytest.mark.asyncio
async def test_images_that_cannot_fit_are_refused_by_their_registry_size(
    api: ApiHarness,
) -> None:
    """The profile declares no image size; the registry's manifest says the image
    downloads 12 GiB, and the node's image storage has 5 GiB free."""
    api.registry.layer_sizes_by_digest[VLLM_DIGEST] = [8 << 30, 4 << 30]
    await _set_storage(api, [_images_storage(5 << 30)])

    response = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )

    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert VLLM_IMAGE_ID in detail
    assert "download 12 GiB and take more once unpacked" in detail
    assert "storage for images has 5 GiB free of 200 GiB" in detail
    assert "Nothing was requested" in detail
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceNodeModelImageRow))).all() == []


@pytest.mark.asyncio
async def test_images_that_fit_or_whose_size_is_unknown_are_accepted(api: ApiHarness) -> None:
    path = f"{COMMAND_PATH}/model-artifacts/request-download"
    # The registry does not know the image: its size is unknown, never a refusal.
    await _set_storage(api, [_images_storage(1 << 20)])
    assert (
        await api.client.post(path, json=_download_body(api.inference_node_id, "rtx6k/model-a"))
    ).status_code == 202
    assert api.registry.calls == 1


@pytest.mark.asyncio
async def test_an_image_already_requested_is_not_asked_again(api: ApiHarness) -> None:
    api.registry.layer_sizes_by_digest[VLLM_DIGEST] = [1 << 30]
    await _set_storage(api, [_images_storage(10 << 30)])
    path = f"{COMMAND_PATH}/model-artifacts/request-download"
    assert (
        await api.client.post(path, json=_download_body(api.inference_node_id, "rtx6k/model-a"))
    ).status_code == 202
    # Both test profiles run the same image: the second request adds nothing to pull.
    assert (
        await api.client.post(path, json=_download_body(api.inference_node_id, "rtx6k/model-b"))
    ).status_code == 202
    assert api.registry.calls == 1


@pytest.mark.asyncio
async def test_no_registry_is_asked_without_a_reported_image_storage(api: ApiHarness) -> None:
    await _set_storage(api, None)
    response = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    assert response.status_code == 202, response.text
    assert api.registry.calls == 0


async def _fail_the_weight(api: ApiHarness, *, retryable: bool) -> None:
    """The node's last report: the weight failed, with the node's own reason."""
    async with api.sessions() as session:
        session.add(
            ObservedInferenceNodeCachedFileSetRow(
                inference_node_id=api.inference_node_id,
                provider="onprem-ai",
                directory_name=MODEL_A_WEIGHT_ID,
                cache_key=MODEL_A_WEIGHT_ID,
                size_bytes=0,
                phase="RESOURCE_PHASE_FAILED",
                observed_at=datetime.now(UTC),
                error={
                    "code": "invalid-model-weight-spec" if not retryable else "download-failed",
                    "message": (
                        f"model weight spec '{MODEL_A_WEIGHT_ID}' is invalid: ___probe___"
                        if not retryable
                        else "the network dropped"
                    ),
                    "retryable": retryable,
                    "context": {},
                },
            )
        )
        await session.commit()


@pytest.mark.asyncio
async def test_a_retry_of_a_failure_a_retry_cannot_fix_is_refused_with_the_nodes_reason(
    api: ApiHarness,
) -> None:
    """A permanent failure (retryable false) is not retried: a new revision would only
    repeat it, and the weight would wait forever."""
    await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    await _fail_the_weight(api, retryable=False)
    pushes_before = api.service.push_desired_state.await_count

    refused = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/retry",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )

    assert refused.status_code == 409, refused.text
    detail = refused.json()["detail"]
    assert "a retry cannot fix, so nothing was retried" in detail
    assert "is invalid: ___probe___" in detail
    assert "The fix is in the deploy profile" in detail
    assert api.service.push_desired_state.await_count == pushes_before


@pytest.mark.asyncio
async def test_a_retryable_failure_is_retried(api: ApiHarness) -> None:
    await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    await _fail_the_weight(api, retryable=True)

    async def push_that_stores_a_revision(inference_node_id, *, force_new_revision=False):
        async with api.sessions() as session:
            node = await session.get(InferenceNodeRow, inference_node_id)
            node.desired_state_revision = 42
            await session.commit()
        return True

    api.service.push_desired_state.side_effect = push_that_stores_a_revision

    retried = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/retry",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )

    assert retried.status_code == 202, retried.text
    # The answer carries the revision the push stored, read fresh after it.
    assert retried.json()["desired_state_revision"] == 42
    weight = retried.json()["inference_node_model_artifacts"]["model_weights_by_id"][
        f"onprem-ai/{MODEL_A_WEIGHT_ID}"
    ]
    assert weight["display_state"]["label"] == "Retry requested"
    assert weight["display_state"]["error_message"] is None



@pytest.mark.asyncio
async def test_a_retry_of_a_downloaded_weight_is_refused(api: ApiHarness) -> None:
    await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    async with api.sessions() as session:
        session.add(
            ObservedInferenceNodeCachedFileSetRow(
                inference_node_id=api.inference_node_id,
                provider="onprem-ai",
                directory_name=MODEL_A_WEIGHT_ID,
                cache_key=MODEL_A_WEIGHT_ID,
                size_bytes=1 << 30,
                phase="RESOURCE_PHASE_READY",
                observed_at=datetime.now(UTC),
                error=None,
            )
        )
        await session.commit()

    refused = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/retry",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )

    assert refused.status_code == 409, refused.text
    assert "already downloaded" in refused.json()["detail"]



@pytest.mark.asyncio
async def test_a_removal_answers_what_it_removed_the_space_and_the_revision(
    api: ApiHarness,
) -> None:
    """A removal says what it did: the weight, the space the node
    frees by deleting it (its last reported size), and the revision that carries it."""
    await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    async with api.sessions() as session:
        session.add(
            ObservedInferenceNodeCachedFileSetRow(
                inference_node_id=api.inference_node_id,
                provider="onprem-ai",
                directory_name=MODEL_A_WEIGHT_ID,
                cache_key=MODEL_A_WEIGHT_ID,
                size_bytes=5 << 30,
                phase="RESOURCE_PHASE_READY",
                observed_at=datetime.now(UTC),
                error=None,
            )
        )
        await session.commit()

    async def push_that_stores_a_revision(inference_node_id, *, force_new_revision=False):
        async with api.sessions() as session:
            node = await session.get(InferenceNodeRow, inference_node_id)
            node.desired_state_revision = 7
            await session.commit()
        return True

    api.service.push_desired_state.side_effect = push_that_stores_a_revision

    removed = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/remove",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )

    assert removed.status_code == 200, removed.text
    assert removed.json() == {
        "provider": "onprem-ai",
        "cache_key": MODEL_A_WEIGHT_ID,
        "untracked_directory_name": None,
        "expected_freed_bytes": 5 << 30,
        "desired_state_revision": 7,
    }


async def _report_untracked(api: ApiHarness, provider: str, directory_name: str, size_bytes: int) -> None:
    async with api.sessions() as session:
        session.add(
            ObservedInferenceNodeCachedFileSetRow(
                inference_node_id=api.inference_node_id,
                provider=provider,
                directory_name=directory_name,
                cache_key=None,
                size_bytes=size_bytes,
                phase="RESOURCE_PHASE_READY",
                observed_at=datetime.now(UTC),
                error=None,
            )
        )
        await session.commit()


@pytest.mark.asyncio
async def test_an_untracked_directory_is_deleted_by_the_node_during_the_call_and_audited(
    api: ApiHarness,
) -> None:
    """A directory the node does not track never was in the desired state: the node
    deletes it while the caller waits, and the answer says so with no revision."""
    await _report_untracked(api, "", "kept-from-before", 2 << 30)
    api.service.remove_untracked_cached_fileset_directory = AsyncMock(return_value=None)

    removed = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/remove",
        json={"inference_node_id": str(api.inference_node_id), "untracked_directory_name": "kept-from-before"},
    )

    assert removed.status_code == 200, removed.text
    assert removed.json() == {
        "provider": None,
        "cache_key": None,
        "untracked_directory_name": "kept-from-before",
        "expected_freed_bytes": 2 << 30,
        "desired_state_revision": None,
    }
    api.service.remove_untracked_cached_fileset_directory.assert_awaited_once_with(
        api.inference_node_id, "", "kept-from-before"
    )
    api.service.push_desired_state.assert_not_awaited()
    async with api.sessions() as session:
        [record] = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == "cached-file-set.remove")
            )
        ).all()
        assert record.parameters == {"provider": None, "untracked_directory_name": "kept-from-before"}


@pytest.mark.asyncio
async def test_an_untracked_directory_the_node_refuses_stays_with_the_nodes_reason(
    api: ApiHarness,
) -> None:
    await _report_untracked(api, "onprem-ai", "org--mounted", 1 << 30)
    api.service.remove_untracked_cached_fileset_directory = AsyncMock(
        return_value=pb.ErrorDetail(
            code="untracked-directory-in-use",
            message="A replica running on this node may use onprem-ai/org--mounted",
        )
    )

    refused = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/remove",
        json={
            "inference_node_id": str(api.inference_node_id),
            "provider": "onprem-ai",
            "untracked_directory_name": "org--mounted",
        },
    )

    assert refused.status_code == 409, refused.text
    assert "may use onprem-ai/org--mounted" in refused.text


@pytest.mark.asyncio
async def test_a_removal_names_exactly_one_thing_and_only_a_reported_untracked_directory(
    api: ApiHarness,
) -> None:
    """A tracked set is not deleted by its directory name, and a name the node never
    reported as untracked deletes nothing."""
    api.service.remove_untracked_cached_fileset_directory = AsyncMock(return_value=None)
    both = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/remove",
        json={
            "inference_node_id": str(api.inference_node_id),
            "provider": "onprem-ai",
            "cache_key": MODEL_A_WEIGHT_ID,
            "untracked_directory_name": MODEL_A_WEIGHT_ID,
        },
    )
    assert both.status_code == 422, both.text

    async with api.sessions() as session:
        session.add(
            ObservedInferenceNodeCachedFileSetRow(
                inference_node_id=api.inference_node_id,
                provider="onprem-ai",
                directory_name=MODEL_A_WEIGHT_ID,
                cache_key=MODEL_A_WEIGHT_ID,
                size_bytes=5 << 30,
                phase="RESOURCE_PHASE_READY",
                observed_at=datetime.now(UTC),
                error=None,
            )
        )
        await session.commit()
    tracked = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/remove",
        json={
            "inference_node_id": str(api.inference_node_id),
            "provider": "onprem-ai",
            "untracked_directory_name": MODEL_A_WEIGHT_ID,
        },
    )
    assert tracked.status_code == 404, tracked.text
    api.service.remove_untracked_cached_fileset_directory.assert_not_awaited()


@pytest.mark.asyncio
async def test_a_set_that_shares_files_lists_and_frees_only_its_unshared_bytes(
    api: ApiHarness,
) -> None:
    """Two sets with the same files share them on disk: the listing
    carries the bytes only this set holds beside its size, and its removal expects to
    free those, not the whole size."""
    await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    async with api.sessions() as session:
        session.add(
            ObservedInferenceNodeCachedFileSetRow(
                inference_node_id=api.inference_node_id,
                provider="onprem-ai",
                directory_name=MODEL_A_WEIGHT_ID,
                cache_key=MODEL_A_WEIGHT_ID,
                size_bytes=5 << 30,
                unshared_size_bytes=3 << 20,
                phase="RESOURCE_PHASE_READY",
                observed_at=datetime.now(UTC),
                error=None,
            )
        )
        await session.commit()

    listed = await api.client.get(
        f"{COMMAND_PATH}/model-artifacts/list",
        params={"inference_node_id": str(api.inference_node_id)},
    )
    weight = listed.json()["model_weights_by_id"][f"onprem-ai/{MODEL_A_WEIGHT_ID}"]
    assert (weight["size_bytes"], weight["unshared_size_bytes"]) == (5 << 30, 3 << 20)

    removed = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/remove",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )

    assert removed.status_code == 200, removed.text
    assert removed.json()["expected_freed_bytes"] == 3 << 20


@pytest.mark.asyncio
async def test_a_benchmark_file_set_is_listed_apart_and_retried_and_removed_like_any_set(
    api: ApiHarness,
) -> None:
    """Benchmark files share the node's cache with model weights: an operator sees them
    in their own list, and retries or removes them with the same cached file set
    operations as model weights."""
    from control_plane.models import DesiredInferenceNodeCachedFileSetRow
    from tests.control_plane.model_weight_test_support import desired_model_weight_row

    async with api.sessions() as session:
        pages = desired_model_weight_row(api.inference_node_id, "___probe___-pages")
        pages.content_kind = "benchmarks"
        pages.model_catalog_id = None
        session.add(pages)
        await session.commit()
    listed = await api.client.get(
        f"{COMMAND_PATH}/model-artifacts/list",
        params={"inference_node_id": str(api.inference_node_id)},
    )
    assert listed.status_code == 200, listed.text
    inventory = listed.json()
    assert inventory["model_weights_by_id"] == {}
    assert inventory["model_weight_keys"] == []
    assert inventory["benchmark_file_set_keys"] == ["onprem-ai/___probe___-pages"]
    (pages_status,) = inventory["benchmark_file_sets_by_id"].values()
    assert (pages_status["cache_key"], pages_status["provider"], pages_status["phase"]) == (
        "___probe___-pages", "onprem-ai", None
    )
    retried = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/retry",
        json=_weight_body(api.inference_node_id, "onprem-ai", "___probe___-pages"),
    )
    assert retried.status_code == 202, retried.text
    removed = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/remove",
        json=_weight_body(api.inference_node_id, "onprem-ai", "___probe___-pages"),
    )
    assert removed.status_code == 200, removed.text
    assert (removed.json()["provider"], removed.json()["cache_key"]) == ("onprem-ai", "___probe___-pages")
    async with api.sessions() as session:
        assert await session.get(
            DesiredInferenceNodeCachedFileSetRow, (api.inference_node_id, "onprem-ai", "___probe___-pages")
        ) is None


async def test_a_model_weight_the_control_plane_cannot_read_is_listed_with_its_reason_and_removable(
    api: ApiHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A stored model weight whose source no longer reads (a name an earlier release
    stored that a rule now refuses) never fails the node's list: it is listed by the
    name it was stored under, with the reason and the error report's id, and the
    operator removes it here, as its error says."""
    from control_plane import desired_state as desired_state_module

    reports: list[dict] = []

    async def record(**report: object) -> str:
        reports.append(report)
        return "___probe___-report"

    monkeypatch.setattr(desired_state_module, "record_error_report", record)
    async with api.sessions() as session:
        session.add(
            DesiredInferenceNodeCachedFileSetRow(
                inference_node_id=api.inference_node_id,
                provider="onprem-ai",
                cache_key="___probe___-old-name",
                content_kind="model-weights",
                repository="onprem-ai/___probe___-old-name",
                retention_policy="RETENTION_POLICY_RETAIN",
                requested_at=datetime.now(UTC),
            )
        )
        await session.commit()

    listed = await api.client.get(
        f"{COMMAND_PATH}/model-artifacts/list",
        params={"inference_node_id": str(api.inference_node_id)},
    )
    assert listed.status_code == 200, listed.text
    (status,) = [
        weight
        for weight in listed.json()["model_weights_by_id"].values()
        if weight["model_weights_cache_key"] == "___probe___-old-name"
    ]
    assert status["display"] == {"org": None, "title": "onprem-ai/___probe___-old-name", "details": []}
    assert status["error"]["code"] == "desired-entry-unreadable"
    assert status["error"]["context"]["error_report_id"] == "___probe___-report"
    assert "Remove it under Servers" in status["error"]["message"]
    assert reports and reports[0]["involved_object_ids"]["cache_key"] == "___probe___-old-name"

    removed = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/remove",
        json=_weight_body(api.inference_node_id, "onprem-ai", "___probe___-old-name"),
    )
    assert removed.status_code == 200, removed.text
    async with api.sessions() as session:
        assert await session.get(
            DesiredInferenceNodeCachedFileSetRow, (api.inference_node_id, "onprem-ai", "___probe___-old-name")
        ) is None


def _paused_transfer(resource_id: str, resource_kind: str, completed_bytes: int) -> TransferProgressSnapshot:
    """The transfer a node reports for a download it stopped for an operator's pause."""
    return TransferProgressSnapshot(
        transfer_id=f"paused-{resource_id}",
        resource_id=resource_id,
        resource_kind=resource_kind,
        phase="TRANSFER_PHASE_PAUSED",
        completed_bytes=completed_bytes,
        total_bytes=1000,
        progress_percent=completed_bytes // 10,
        bytes_per_second=0,
        status_message="Paused; it keeps what it downloaded and continues when it is resumed",
        error=None,
        started_at=datetime.now(UTC).isoformat(),
        updated_at=datetime.now(UTC).isoformat(),
    )


@pytest.mark.asyncio
async def test_a_pause_reaches_the_node_and_a_resume_lets_the_download_continue(
    api: ApiHarness,
) -> None:
    """A pause is desired state the node acts on: the answer shows it "Pausing" until the
    node reports the transfer paused, then "Paused" with the bytes kept; the downloads
    wait ends on it; a resume clears it."""
    await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    weight_key = f"onprem-ai/{MODEL_A_WEIGHT_ID}"
    pushes_before = api.service.push_desired_state.await_count

    paused = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/pause",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )

    assert paused.status_code == 200, paused.text
    assert paused.json()["changed"] is True
    weight = paused.json()["inference_node_model_artifacts"]["model_weights_by_id"][weight_key]
    assert weight["paused_at"] is not None
    assert (weight["display_state"]["kind"], weight["display_state"]["label"]) == ("paused", "Pausing")
    assert api.service.push_desired_state.await_count == pushes_before + 1
    async with api.sessions() as session:
        row = await session.get(
            DesiredInferenceNodeCachedFileSetRow, (api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID)
        )
        assert row is not None and row.paused_at is not None
        from control_plane.desired_state import cached_file_set_spec_from_row

        assert cached_file_set_spec_from_row(row).paused is True

    # A second pause changes nothing and sends nothing.
    again = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/pause",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )
    assert again.status_code == 200 and again.json()["changed"] is False
    assert api.service.push_desired_state.await_count == pushes_before + 1

    # The node stopped it: "Paused", with the bytes it kept, and the wait is over.
    await api.progress_cache.store_transfer_progress(
        api.inference_node_id, _paused_transfer(MODEL_A_WEIGHT_ID, "RESOURCE_KIND_MODEL_WEIGHT", 400)
    )
    listed = await api.client.get(
        f"{COMMAND_PATH}/model-artifacts/list",
        params={"inference_node_id": str(api.inference_node_id)},
    )
    state = listed.json()["model_weights_by_id"][weight_key]["display_state"]
    assert (state["kind"], state["label"], state["completed_bytes"]) == ("paused", "Paused", 400)
    assert state["bytes_per_second"] is None and state["eta_seconds"] is None
    waited = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/wait-for-change",
        json={
            "inference_node_id": str(api.inference_node_id),
            "artifact_ids": [weight_key],
            "wait_seconds": 1,
        },
    )
    assert waited.status_code == 200, waited.text
    assert waited.json()["progress"] == "finished"
    assert waited.json()["state"] == "1 paused"
    assert "keeps 400 of 1000 bytes; resume it to continue" in waited.json()["detail"]

    # A retry of a paused download names the resume instead.
    refused = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/retry",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )
    assert refused.status_code == 409, refused.text
    assert "is paused" in refused.json()["detail"]
    assert "cached-file-sets/resume" in refused.json()["detail"]

    resumed = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/resume",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )
    assert resumed.status_code == 200, resumed.text
    assert resumed.json()["changed"] is True
    weight = resumed.json()["inference_node_model_artifacts"]["model_weights_by_id"][weight_key]
    assert weight["paused_at"] is None
    # The node has not applied the resume yet and still reports the transfer paused.
    assert weight["display_state"]["kind"] == "queued"
    assert api.service.push_desired_state.await_count == pushes_before + 2


@pytest.mark.asyncio
async def test_a_paused_image_is_its_own_state_and_its_profile_is_paused(api: ApiHarness) -> None:
    await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    paused = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/model-images/pause",
        json=_image_body(api.inference_node_id, VLLM_IMAGE_ID),
    )
    assert paused.status_code == 200, paused.text
    image = paused.json()["inference_node_model_artifacts"]["model_images_by_id"][VLLM_IMAGE_ID]
    assert image["display_state"]["kind"] == "paused"
    async with api.sessions() as session:
        row = await session.get(DesiredInferenceNodeModelImageRow, (api.inference_node_id, VLLM_IMAGE_ID))
        assert row is not None and row.paused_at is not None
        from control_plane.desired_state import model_image_spec_from_row

        assert model_image_spec_from_row(row).paused is True
        snapshot = await build_model_artifact_inventory(session, api.progress_cache)
    (status,) = [
        each
        for each in snapshot.deploy_profile_download_statuses
        if each.deploy_profile_path == "rtx6k/model-a"
    ]
    assert [node.inference_node_id for node in status.paused_on] == [str(api.inference_node_id)]
    assert status.downloading_on == []

    refused = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/model-images/retry",
        json=_image_body(api.inference_node_id, VLLM_IMAGE_ID),
    )
    assert refused.status_code == 409 and "model-images/resume" in refused.json()["detail"]

    resumed = await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/model-images/resume",
        json=_image_body(api.inference_node_id, VLLM_IMAGE_ID),
    )
    assert resumed.status_code == 200 and resumed.json()["changed"] is True


@pytest.mark.asyncio
async def test_a_pause_of_a_downloaded_weight_is_refused(api: ApiHarness) -> None:
    await api.client.post(
        f"{COMMAND_PATH}/model-artifacts/request-download",
        json=_download_body(api.inference_node_id, "rtx6k/model-a"),
    )
    async with api.sessions() as session:
        session.add(
            ObservedInferenceNodeCachedFileSetRow(
                inference_node_id=api.inference_node_id,
                provider="onprem-ai",
                directory_name=MODEL_A_WEIGHT_ID,
                cache_key=MODEL_A_WEIGHT_ID,
                size_bytes=1 << 30,
                phase="RESOURCE_PHASE_READY",
                observed_at=datetime.now(UTC),
                error=None,
            )
        )
        await session.commit()
    pushes_before = api.service.push_desired_state.await_count

    refused = await api.client.post(
        f"{COMMAND_PATH}/cached-file-sets/pause",
        json=_weight_body(api.inference_node_id, "onprem-ai", MODEL_A_WEIGHT_ID),
    )

    assert refused.status_code == 409, refused.text
    assert "already downloaded" in refused.json()["detail"]
    assert api.service.push_desired_state.await_count == pushes_before
