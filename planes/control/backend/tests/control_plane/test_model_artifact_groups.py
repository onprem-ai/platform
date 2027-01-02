"""An inference node's model artifacts, grouped by the deploy profile they belong to.

Every artifact records each deploy profile that requested it, by a download request or a
deploy, with the catalog revision and the profile's name at that moment; the inventory
lists the node's artifacts under those profiles. These tests pin the promises the page
depends on: a shared artifact is in every profile's group; a deploy of an artifact
already downloaded records the deploy's profile too; an undeploy keeps the group; a
removal drops the artifact's records; the catalog's later update and removal of a
profile are reported, never guessed; and the reason an artifact cannot be removed is the
same the removal itself gives.
"""

from datetime import UTC, datetime
from typing import Any

import httpx
import pytest
from sqlalchemy import select

from control_plane import model_weights
from control_plane.model_weights import build_model_artifact_inventory
from control_plane.models import (
    ControlPlaneAuditLogRow,
    ObservedInferenceNodeModelImageRow,
    ObservedInferenceNodeCachedFileSetRow,
    DesiredInferenceNodeModelImageRequestRow,
    DesiredInferenceNodeModelImageRow,
    DesiredInferenceNodeCachedFileSetProfileRequestRow,
    ModelCatalogRow,
)
from tests.control_plane.catalog_test_support import (
    TEST_MODEL_CATALOG_ID,
    built_deploy_profile,
    change_built_deploy_profile,
    profile_model_weights_cache_key,
    remove_built_deploy_profiles,
)
from tests.control_plane.model_weight_test_support import desired_model_image_row
from tests.control_plane.test_inference_services_api import (  # noqa: F401
    VLLM_DIGEST,
    VLLM_IMAGE,
    ServicesHarness,
    _node_confirms_the_stops,
    api,
)

ARTIFACTS_PATH = "/api/v1/inference-nodes/model-artifacts"
MODEL_A_WEIGHT_ID = profile_model_weights_cache_key("model-a")
MODEL_A_WEIGHT = f"onprem-ai/{MODEL_A_WEIGHT_ID}"
CONVERTED_WEIGHT = f"onprem-ai/{profile_model_weights_cache_key('converted-model')}"


async def _download(api: ServicesHarness, deploy_profile_path: str) -> dict[str, Any]:
    response = await api.client.post(
        f"{ARTIFACTS_PATH}/request-download",
        json={"inference_node_id": str(api.inference_node_id), "model_catalog_id": TEST_MODEL_CATALOG_ID, "deploy_profile_path": deploy_profile_path},
    )
    assert response.status_code == 202, response.text
    return response.json()


async def _inventory(api: ServicesHarness) -> dict[str, Any]:
    response = await api.client.get(
        f"{ARTIFACTS_PATH}/list", params={"inference_node_id": str(api.inference_node_id)}
    )
    assert response.status_code == 200, response.text
    return response.json()


def _group(inventory: dict[str, Any], deploy_profile_path: str) -> dict[str, Any]:
    (group,) = [
        group
        for group in inventory["deploy_profile_groups"]
        if group["deploy_profile_path"] == deploy_profile_path
    ]
    return group


def _profile_ids(usage: dict[str, Any]) -> list[str]:
    return [profile["deploy_profile_path"] for profile in usage["deploy_profiles"]]


@pytest.mark.asyncio
async def test_an_image_two_profiles_request_is_listed_under_both(api: ServicesHarness) -> None:
    await _download(api, "rtx6k/model-a")
    inventory = await _download(api, "rtx6k/converted")

    # One image on the node, with a record of each profile that asked for it.
    assert list(inventory["model_images_by_id"]) == [VLLM_IMAGE]
    async with api.sessions() as session:
        requests = (await session.scalars(select(DesiredInferenceNodeModelImageRequestRow))).all()
    assert sorted(row.deploy_profile_path for row in requests) == [
        "rtx6k/converted",
        "rtx6k/model-a",
    ]
    # Each profile's group lists its own weight and the shared image, in name order.
    assert [group["deploy_profile_path"] for group in inventory["deploy_profile_groups"]] == [
        "rtx6k/converted",
        "rtx6k/model-a",
    ]
    assert _group(inventory, "rtx6k/model-a")["model_weight_keys"] == [MODEL_A_WEIGHT]
    assert _group(inventory, "rtx6k/converted")["model_weight_keys"] == [CONVERTED_WEIGHT]
    for deploy_profile_path in ("rtx6k/model-a", "rtx6k/converted"):
        assert _group(inventory, deploy_profile_path)["model_image_ids"] == [VLLM_IMAGE]
    assert _profile_ids(inventory["model_images_by_id"][VLLM_IMAGE]["usage"]) == [
        "rtx6k/converted",
        "rtx6k/model-a",
    ]
    assert _profile_ids(inventory["model_weights_by_id"][MODEL_A_WEIGHT]["usage"]) == [
        "rtx6k/model-a"
    ]


@pytest.mark.asyncio
async def test_a_request_records_the_profiles_content_digest_and_name(
    api: ServicesHarness,
) -> None:
    await _download(api, "rtx6k/model-a")
    async with api.sessions() as session:
        catalog = await session.get(ModelCatalogRow, TEST_MODEL_CATALOG_ID)
        (request,) = (
            await session.scalars(select(DesiredInferenceNodeCachedFileSetProfileRequestRow))
        ).all()
    assert catalog is not None
    index_row = built_deploy_profile(TEST_MODEL_CATALOG_ID, "rtx6k/model-a")
    assert index_row is not None and index_row.deploy_profile_digest.startswith("tree-")
    assert request.model_catalog_id == TEST_MODEL_CATALOG_ID
    assert request.deploy_profile_digest == index_row.deploy_profile_digest
    assert request.deploy_profile_display_name == "Test Model"
    assert request.deploy_profile_display_subtitle == "Test subtitle"


@pytest.mark.asyncio
async def test_a_deploy_of_downloaded_artifacts_records_its_profile_and_undeploy_keeps_it(
    api: ServicesHarness,
) -> None:
    # The image is already on the node from another profile's download.
    await _download(api, "rtx6k/converted")
    deployed, _ = await api.deployed()

    inventory = await _inventory(api)
    group = _group(inventory, "rtx6k/model-a")
    assert group["model_image_ids"] == [VLLM_IMAGE]
    assert [service["inference_service_id"] for service in group["inference_services"]] == [
        deployed["inference_service_id"]
    ]
    # The deploy's own request, recorded against the image the download already
    # created, with the content digest of the profile the deploy read.
    async with api.sessions() as session:
        catalog = await session.get(ModelCatalogRow, TEST_MODEL_CATALOG_ID)
        deploy_request = await session.get(
            DesiredInferenceNodeModelImageRequestRow,
            (api.inference_node_id, VLLM_IMAGE, TEST_MODEL_CATALOG_ID, "rtx6k/model-a"),
        )
    assert catalog is not None and deploy_request is not None
    assert deploy_request.deploy_profile_digest.startswith("tree-")
    image_usage = inventory["model_images_by_id"][VLLM_IMAGE]["usage"]
    assert _profile_ids(image_usage) == ["rtx6k/converted", "rtx6k/model-a"]
    assert [service["routing_model_id"] for service in image_usage["inference_services"]] == [
        "model-a"
    ]

    undeployed = await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    assert undeployed.status_code == 204, undeployed.text
    # Until the node confirms the stop, the stopping replica still runs from the
    # artifacts; then the service leaves the group.
    await _node_confirms_the_stops(api)
    after = await _inventory(api)
    # The artifacts are still the profile's: its group stays, with no service.
    group_after = _group(after, "rtx6k/model-a")
    assert group_after["model_weight_keys"] == [MODEL_A_WEIGHT]
    assert group_after["model_image_ids"] == [VLLM_IMAGE]
    assert group_after["inference_services"] == []


@pytest.mark.asyncio
async def test_the_removal_reason_names_the_service_the_removal_refuses_for(
    api: ServicesHarness,
) -> None:
    deployed, _ = await api.deployed()
    inventory = await _inventory(api)
    reason = inventory["model_weights_by_id"][MODEL_A_WEIGHT]["usage"]["removal_blocked_reason"]
    assert reason is not None
    assert "model-a" in reason and "undeploy it before removing it" in reason
    # Operator wording: the page never names internal components.
    for internal in ("replica", "desired", "lifecycle manager", "compute device"):
        assert internal not in reason

    refused = await api.client.post(
        "/api/v1/inference-nodes/cached-file-sets/remove",
        json={
            "inference_node_id": str(api.inference_node_id),
            "provider": "onprem-ai",
            "cache_key": MODEL_A_WEIGHT_ID,
        },
    )
    assert refused.status_code == 409
    assert deployed["inference_service_id"] in refused.json()["detail"]


@pytest.mark.asyncio
async def test_removing_an_artifact_removes_its_records_and_a_new_request_starts_fresh(
    api: ServicesHarness,
) -> None:
    await _download(api, "rtx6k/model-a")
    await _download(api, "rtx6k/converted")
    removed = await api.client.post(
        f"{ARTIFACTS_PATH}/model-images/remove",
        json={"inference_node_id": str(api.inference_node_id), "model_image_id": VLLM_IMAGE},
    )
    assert removed.status_code == 200, removed.text
    assert removed.json()["model_image_id"] == VLLM_IMAGE
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceNodeModelImageRequestRow))).all() == []
    inventory = await _inventory(api)
    assert _group(inventory, "rtx6k/model-a")["model_image_ids"] == []

    again = await _download(api, "rtx6k/model-a")
    assert _profile_ids(again["model_images_by_id"][VLLM_IMAGE]["usage"]) == ["rtx6k/model-a"]


@pytest.mark.asyncio
@pytest.mark.parametrize(("registry_status", "result"), [(200, "offered"), (404, "not-found")])
async def test_the_preview_of_an_image_removal_asks_its_registry_and_removes_nothing(
    api: ServicesHarness, monkeypatch: pytest.MonkeyPatch, registry_status: int, result: str
) -> None:
    await _download(api, "rtx6k/model-a")
    asked: list[str] = []

    def registry(request: httpx.Request) -> httpx.Response:
        asked.append(f"{request.method} {request.url.path.rsplit('/', 1)[1]}")
        return httpx.Response(registry_status)

    target = {"inference_node_id": str(api.inference_node_id), "model_image_id": VLLM_IMAGE}
    async with httpx.AsyncClient(transport=httpx.MockTransport(registry)) as registry_client:
        monkeypatch.setattr(model_weights, "image_registry_client_of", lambda _request: registry_client)
        previewed = await api.client.post(f"{ARTIFACTS_PATH}/model-images/remove", json={**target, "dry_run": True})
        assert previewed.status_code == 200, previewed.text
        answer = previewed.json()
        assert (answer["dry_run"], answer["desired_state_revision"]) == (True, None)
        assert answer["source_check"]["result"] == result
        # What a node pulls: the digest the profile pins.
        assert asked == [f"HEAD {VLLM_DIGEST}"]
        assert VLLM_IMAGE in (await _inventory(api))["model_images_by_id"]

        removed = await api.client.post(f"{ARTIFACTS_PATH}/model-images/remove", json=target)
    assert removed.status_code == 200, removed.text
    assert (removed.json()["dry_run"], removed.json()["source_check"]) == (False, None)
    assert len(asked) == 1
    assert VLLM_IMAGE not in (await _inventory(api))["model_images_by_id"]


@pytest.mark.asyncio
async def test_an_artifact_no_profile_is_recorded_for_is_listed_as_unlinked(
    api: ServicesHarness,
) -> None:
    other_image = "___probe___/unlinked:v1"
    async with api.sessions() as session:
        session.add(desired_model_image_row(api.inference_node_id, other_image, VLLM_DIGEST))
        await session.commit()
    inventory = await _inventory(api)
    assert inventory["deploy_profile_groups"] == []
    assert inventory["unlinked_model_image_ids"] == [other_image]
    assert inventory["unlinked_model_weight_keys"] == []
    usage = inventory["model_images_by_id"][other_image]["usage"]
    assert usage == {"deploy_profiles": [], "inference_services": [], "removal_blocked_reason": None}


@pytest.mark.asyncio
async def test_a_changed_profile_and_a_removed_profile_are_reported_not_guessed(
    api: ServicesHarness,
) -> None:
    await _download(api, "rtx6k/model-a")
    # A new catalog commit that leaves this profile's files alone changes nothing for it.
    async with api.sessions() as session:
        catalog = await session.get(ModelCatalogRow, TEST_MODEL_CATALOG_ID)
        assert catalog is not None
        catalog.current_model_catalog_revision_id = "0" * 40
        await session.commit()
    unchanged = _group(await _inventory(api), "rtx6k/model-a")
    assert unchanged["deploy_profile_changed_since_request"] is False
    # Its own files changed: reported.
    change_built_deploy_profile(TEST_MODEL_CATALOG_ID, "rtx6k/model-a", deploy_profile_digest="tree-" + "0" * 64)
    updated = _group(await _inventory(api), "rtx6k/model-a")
    assert updated["deploy_profile_changed_since_request"] is True
    assert updated["current_deploy_profile_digest"] == "tree-" + "0" * 64
    assert updated["in_model_catalog"] is True

    # The catalog no longer lists the profile: the group keeps the name recorded at the
    # request, and says the profile is gone.
    remove_built_deploy_profiles(TEST_MODEL_CATALOG_ID, "rtx6k/model-a")
    removed = _group(await _inventory(api), "rtx6k/model-a")
    assert removed["in_model_catalog"] is False
    assert removed["deploy_profile_changed_since_request"] is None
    assert removed["deploy_profile_display_name"] == "Test Model"
    assert removed["deploy_profile_display_subtitle"] == "Test subtitle"
    assert removed["model_weight_keys"] == [MODEL_A_WEIGHT]


@pytest.mark.asyncio
async def test_the_desired_image_row_no_longer_names_one_profile(api: ServicesHarness) -> None:
    await _download(api, "rtx6k/model-a")
    async with api.sessions() as session:
        (image,) = (await session.scalars(select(DesiredInferenceNodeModelImageRow))).all()
    assert not hasattr(image, "deploy_profile_path")


@pytest.mark.asyncio
async def test_the_snapshot_says_what_each_download_shows_and_where_each_profile_stands(
    api: ServicesHarness,
) -> None:
    await _download(api, "rtx6k/model-a")
    await _download(api, "rtx6k/converted")
    async with api.sessions() as session:
        snapshot = await build_model_artifact_inventory(session, api.progress_cache)
    node = snapshot.inference_nodes_by_id[str(api.inference_node_id)]
    weight = node.model_weights_by_id[MODEL_A_WEIGHT]
    # Nothing reported yet: the page waits for the node, and the download is active.
    assert weight.display_state.kind == "waiting_for_inference_node"
    assert weight.display_state.active is True
    assert weight.transfer_ids == []
    statuses = {status.deploy_profile_path: status for status in snapshot.deploy_profile_download_statuses}
    assert [ref.display_name for ref in statuses["rtx6k/model-a"].downloading_on] == ["gpu-1"]

    # The node reports model-a's weight and the shared image downloaded.
    now = datetime.now(UTC)
    async with api.sessions() as session:
        session.add(
            ObservedInferenceNodeCachedFileSetRow(
                inference_node_id=api.inference_node_id,
                provider="onprem-ai",
                directory_name=MODEL_A_WEIGHT_ID,
                cache_key=MODEL_A_WEIGHT_ID,
                size_bytes=4096,
                phase="RESOURCE_PHASE_READY",
                error=None,
                observed_at=now,
            )
        )
        session.add(
            ObservedInferenceNodeModelImageRow(
                inference_node_id=api.inference_node_id,
                image_reference=VLLM_IMAGE,
                model_image_id=VLLM_IMAGE,
                digest=VLLM_DIGEST,
                size_bytes=2048,
                phase="RESOURCE_PHASE_READY",
                error=None,
                observed_at=now,
            )
        )
        await session.commit()
        snapshot = await build_model_artifact_inventory(session, api.progress_cache)
    node = snapshot.inference_nodes_by_id[str(api.inference_node_id)]
    assert node.model_weights_by_id[MODEL_A_WEIGHT].display_state.kind == "downloaded"
    assert node.model_weights_by_id[MODEL_A_WEIGHT].display_state.size_bytes == 4096
    statuses = {status.deploy_profile_path: status for status in snapshot.deploy_profile_download_statuses}
    # model-a: its weight and image are both there. converted: its weight is not.
    assert [ref.display_name for ref in statuses["rtx6k/model-a"].downloaded_on] == ["gpu-1"]
    assert statuses["rtx6k/model-a"].downloading_on == []
    assert [ref.display_name for ref in statuses["rtx6k/converted"].downloading_on] == ["gpu-1"]


@pytest.mark.asyncio
async def test_the_inventory_lists_every_artifact_once_by_kind_beside_the_groups(
    api: ServicesHarness,
) -> None:
    await _download(api, "rtx6k/model-a")
    inventory = await _download(api, "rtx6k/converted")
    # The shared image is in two groups but once in the flat list, in the page's order.
    assert inventory["model_weight_keys"] == [CONVERTED_WEIGHT, MODEL_A_WEIGHT]
    assert inventory["model_image_ids"] == [VLLM_IMAGE]
    assert sorted(inventory["model_weight_keys"]) == sorted(inventory["model_weights_by_id"])
    assert len(inventory["deploy_profile_groups"]) == 2


@pytest.mark.asyncio
async def test_two_related_profiles_but_only_the_deployed_one_is_in_use(
    api: ServicesHarness,
) -> None:
    # Two profiles share the image; only model-a is deployed. The image is related to
    # both and in use by one: the facts the page must not merge into "used by both".
    await _download(api, "rtx6k/converted")
    deployed, _ = await api.deployed()
    usage = (await _inventory(api))["model_images_by_id"][VLLM_IMAGE]["usage"]
    related = {
        profile["deploy_profile_path"]: profile["in_use"] for profile in usage["deploy_profiles"]
    }
    assert related == {"rtx6k/converted": False, "rtx6k/model-a": True}
    assert all(profile["deploy_profile_display_subtitle"] == "Test subtitle" for profile in usage["deploy_profiles"])
    (service,) = usage["inference_services"]
    assert service["inference_service_id"] == deployed["inference_service_id"]
    assert (service["model_catalog_id"], service["deploy_profile_path"]) == (TEST_MODEL_CATALOG_ID, "rtx6k/model-a")

    # Undeployed and stopped: still related to both, in use by none.
    await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": deployed["inference_service_id"]},
    )
    await _node_confirms_the_stops(api)
    usage = (await _inventory(api))["model_images_by_id"][VLLM_IMAGE]["usage"]
    assert {profile["deploy_profile_path"] for profile in usage["deploy_profiles"]} == {
        "rtx6k/converted",
        "rtx6k/model-a",
    }
    assert not any(profile["in_use"] for profile in usage["deploy_profiles"])
    assert usage["inference_services"] == []


async def _report_downloaded(api: ServicesHarness, *, weights: list[str], image: bool) -> None:
    """The node reports these weight directories, and the shared image, downloaded."""
    now = datetime.now(UTC)
    async with api.sessions() as session:
        for directory_name in weights:
            session.add(
                ObservedInferenceNodeCachedFileSetRow(
                    inference_node_id=api.inference_node_id,
                    provider="onprem-ai",
                    directory_name=directory_name,
                    cache_key=directory_name,
                    size_bytes=4096,
                    phase="RESOURCE_PHASE_READY",
                    error=None,
                    observed_at=now,
                )
            )
        if image:
            session.add(
                ObservedInferenceNodeModelImageRow(
                    inference_node_id=api.inference_node_id,
                    image_reference=VLLM_IMAGE,
                    model_image_id=VLLM_IMAGE,
                    digest=VLLM_DIGEST,
                    size_bytes=2048,
                    phase="RESOURCE_PHASE_READY",
                    error=None,
                    observed_at=now,
                )
            )
        await session.commit()


def _ready(inventory: dict[str, Any]) -> list[str]:
    return [profile["deploy_profile_path"] for profile in inventory["ready_to_deploy_deploy_profiles"]]


@pytest.mark.asyncio
async def test_a_profile_is_ready_to_deploy_where_everything_it_lists_is_downloaded(
    api: ServicesHarness,
) -> None:
    """model-a has its weight and image; converted only the shared image: only model-a is
    offered, by the name its card shows, and the per-node list and the snapshot agree."""
    await _download(api, "rtx6k/model-a")
    await _download(api, "rtx6k/converted")
    assert _ready(await _inventory(api)) == []

    await _report_downloaded(api, weights=[MODEL_A_WEIGHT_ID], image=True)

    inventory = await _inventory(api)
    assert _ready(inventory) == ["rtx6k/model-a"]
    (ready,) = inventory["ready_to_deploy_deploy_profiles"]
    assert ready["model_catalog_id"] == _group(inventory, "rtx6k/model-a")["model_catalog_id"]
    assert ready["deploy_profile_display_name"] == _group(inventory, "rtx6k/model-a")["deploy_profile_display_name"]
    async with api.sessions() as session:
        snapshot = await build_model_artifact_inventory(session, api.progress_cache)
    node = snapshot.inference_nodes_by_id[str(api.inference_node_id)]
    assert [profile.deploy_profile_path for profile in node.ready_to_deploy_deploy_profiles] == [
        "rtx6k/model-a"
    ]


@pytest.mark.asyncio
async def test_a_profile_deployed_on_the_node_is_not_offered_again(api: ServicesHarness) -> None:
    await _download(api, "rtx6k/model-a")
    await _report_downloaded(api, weights=[MODEL_A_WEIGHT_ID], image=True)
    assert _ready(await _inventory(api)) == ["rtx6k/model-a"]

    await api.deployed()

    assert _ready(await _inventory(api)) == []


async def _remove_profile(api: ServicesHarness, deploy_profile_path: str):
    return await api.client.post(
        f"{ARTIFACTS_PATH}/deploy-profiles/remove",
        json={
            "inference_node_id": str(api.inference_node_id),
            "model_catalog_id": _group(await _inventory(api), deploy_profile_path)["model_catalog_id"],
            "model_catalog_id": TEST_MODEL_CATALOG_ID,
            "deploy_profile_path": deploy_profile_path,
        },
    )


@pytest.mark.asyncio
async def test_deleting_a_cached_model_removes_what_only_it_needs_and_keeps_the_shared(
    api: ServicesHarness,
) -> None:
    """model-a and converted share the container image: deleting model-a removes its own
    weight and keeps the image, which converted still needs."""
    await _download(api, "rtx6k/model-a")
    await _download(api, "rtx6k/converted")
    pushes = api.service.push_desired_state.await_count

    response = await _remove_profile(api, "rtx6k/model-a")

    assert response.status_code == 200, response.text
    body = response.json()
    assert body["removed_model_weight_keys"] == [MODEL_A_WEIGHT]
    assert body["removed_model_image_ids"] == []
    assert body["kept_model_image_ids"] == [VLLM_IMAGE]
    inventory = await _inventory(api)
    assert MODEL_A_WEIGHT not in inventory["model_weights_by_id"]
    assert list(inventory["model_images_by_id"]) == [VLLM_IMAGE]
    # The image is converted's alone now; model-a is gone from the node.
    assert [group["deploy_profile_path"] for group in inventory["deploy_profile_groups"]] == [
        "rtx6k/converted"
    ]
    assert api.service.push_desired_state.await_count == pushes + 1

    # The last model using the image takes it with it.
    last = await _remove_profile(api, "rtx6k/converted")
    assert last.status_code == 200, last.text
    assert last.json()["removed_model_image_ids"] == [VLLM_IMAGE]
    assert last.json()["removed_model_weight_keys"] == [CONVERTED_WEIGHT]
    emptied = await _inventory(api)
    assert emptied["model_weights_by_id"] == {}
    assert emptied["model_images_by_id"] == {}


@pytest.mark.asyncio
async def test_a_model_deployed_on_the_node_cannot_lose_its_downloads(api: ServicesHarness) -> None:
    await _download(api, "rtx6k/model-a")
    await api.deployed()

    response = await _remove_profile(api, "rtx6k/model-a")

    assert response.status_code == 409, response.text
    assert "undeploy it there before deleting its downloads" in response.json()["detail"]
    assert MODEL_A_WEIGHT in (await _inventory(api))["model_weights_by_id"]


@pytest.mark.asyncio
async def test_deleting_a_model_with_nothing_on_the_node_says_so(api: ServicesHarness) -> None:
    response = await api.client.post(
        f"{ARTIFACTS_PATH}/deploy-profiles/remove",
        json={
            "inference_node_id": str(api.inference_node_id),
            "model_catalog_id": TEST_MODEL_CATALOG_ID,
            "deploy_profile_path": "rtx6k/model-a",
        },
    )
    assert response.status_code == 404, response.text
    assert "may already be deleted" in response.json()["detail"]


@pytest.mark.asyncio
async def test_deleting_a_cached_model_is_audited(api: ServicesHarness) -> None:
    await _download(api, "rtx6k/model-a")
    await _remove_profile(api, "rtx6k/model-a")
    async with api.sessions() as session:
        [record] = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "deploy-profile-artifacts.remove"
                )
            )
        ).all()
    assert record.parameters["deploy_profile_path"] == "rtx6k/model-a"
    assert record.parameters["removed_model_weight_keys"] == [MODEL_A_WEIGHT]
    assert {"kind": "model-weight", "id": MODEL_A_WEIGHT} in record.targets
