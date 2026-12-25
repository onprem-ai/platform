"""A deploy of a whole profile sent in the request, in no catalog (issue #83)."""

import base64
import uuid
from typing import Any

import pytest
from sqlalchemy import select

from control_plane.auth import require_user
from control_plane.deployed_profile_snapshots import read_deployed_profile_snapshot
from control_plane.models import (
    DesiredInferenceNodeCachedFileSetProfileRequestRow,
    DesiredInferenceServiceRow,
)
from control_plane.permissions import Role
from tests.control_plane.accounts import account
from tests.control_plane.catalog_test_support import (
    TEST_MODEL_CATALOG_ID,
    test_profile_compose as profile_compose,
    test_profile_marker as profile_marker,
)
from tests.control_plane.test_inference_services_api import (  # noqa: F401 (the fixture)
    ServicesHarness,
    _give_eight_gpus,
    _on,
    _set_replicas,
    api,
)

pytestmark = pytest.mark.asyncio

SERVICES = "/api/v1/inference-services"
PATH = "nvidia-rtx-pro-6000-blackwell/___probe___-model"
LOGO = b"\x89PNG\r\n\x1a\n\xff"


def _sent(**overrides: Any) -> dict[str, Any]:
    return {
        "model_catalog_id": None,
        "deploy_profile_path": PATH,
        "files": {"ai-deploy.yaml": profile_marker("sent-model"), "compose.yaml": profile_compose()},
        "files_base64": {"logo.png": base64.b64encode(LOGO).decode("ascii")},
        **overrides,
    }


async def test_a_sent_profile_runs_and_says_it_is_in_no_catalog(api: ServicesHarness) -> None:  # noqa: F811
    view, _warnings = await api.deployed(**_sent())
    assert view["model_catalog_id"] is None and view["model_catalog_revision_id"] is None
    assert view["deploy_profile_path"] == PATH
    assert view["routing_model_id"] == "sent-model"
    assert view["deploy_profile_edited"] is False
    assert view["deploy_profile_changed_since_deploy"] is None
    assert "in no catalog" in view["redeploy_unavailable_reason"]
    assert view["replicas"][0]["model_catalog_id"] is None

    stored = await read_deployed_profile_snapshot(api.object_store, view["deployed_profile_snapshot_digest"])
    assert stored["logo.png"] == LOGO and set(stored) == {"ai-deploy.yaml", "compose.yaml", "logo.png"}
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceNodeCachedFileSetProfileRequestRow))).all() == []

    service_id = view["inference_service_id"]
    kept = await api.client.post(f"{SERVICES}/deployed-profiles/list-files", json={"deployed_profile": service_id})
    assert kept.status_code == 200, kept.text
    assert kept.json()["catalog_profile"] is None
    assert "in no catalog" in kept.json()["not_compared_reason"]
    refused = await api.client.post(f"{SERVICES}/redeploy", json={"inference_service_id": service_id})
    assert refused.status_code == 409
    assert "save-running-deploy-profile" in refused.json()["detail"]

    # Everything that lists services or a node's artifacts answers with it running.
    for path in (f"{SERVICES}/list", f"{SERVICES}/overview"):
        listed = await api.client.get(path)
        assert listed.status_code == 200, listed.text
        assert service_id in listed.text
    artifacts = await api.client.get(
        "/api/v1/inference-nodes/model-artifacts/list", params={"inference_node_id": str(api.inference_node_id)}
    )
    assert artifacts.status_code == 200, artifacts.text
    assert artifacts.json()["deploy_profile_groups"] == []
    [weight] = artifacts.json()["model_weights_by_id"].values()
    assert [service["inference_service_id"] for service in weight["usage"]["inference_services"]] == [service_id]


async def test_a_dry_run_of_a_sent_profile_answers_its_plan_and_stores_nothing(
    api: ServicesHarness,  # noqa: F811
) -> None:
    answer = await api.deploy(**_sent(dry_run=True))
    assert answer.status_code == 200, answer.text
    assert answer.json()["dry_run_result"]["model_catalog_id"] is None
    assert answer.json()["dry_run_result"]["replicas"][0]["files"]
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceRow))).all() == []


async def test_a_replica_added_later_runs_the_services_own_copy(api: ServicesHarness) -> None:  # noqa: F811
    await _give_eight_gpus(api, api.inference_node_id)
    view, _warnings = await api.deployed(**_sent(gpu_uuids=["GPU-0"]))
    grown = await _set_replicas(api, view["inference_service_id"], [_on(api, "GPU-0"), _on(api, "GPU-1")])
    assert grown.status_code == 202, grown.text
    service = grown.json()["inference_service"]
    assert len(service["replicas"]) == 2 and service["model_catalog_id"] is None
    assert service["deployed_profile_snapshot_digest"] == view["deployed_profile_snapshot_digest"]


@pytest.mark.parametrize(
    ("overrides", "reason"),
    [
        ({"model_catalog_id": TEST_MODEL_CATALOG_ID}, "name the profile one way"),
        ({"files": None, "files_base64": None}, "name the profile one way"),
        ({"model_catalog_revision_id": "a" * 40}, "belong to a catalog's profile"),
        ({"deploy_profile_path": "../escape"}, "not a relative path"),
        ({"files_base64": {"compose.yaml": "eA=="}}, "in files and in files_base64"),
        ({"files_base64": {"logo.png": "no base64"}}, "is not base64"),
        ({"files_base64": {"../logo.png": "eA=="}}, "not a relative path"),
        ({"files": {"compose.yaml": "services: {}"}}, "0 marker files"),
    ],
)
async def test_an_unusable_sent_profile_is_refused_with_its_reason(
    api: ServicesHarness, overrides: dict[str, Any], reason: str  # noqa: F811
) -> None:
    refused = await api.deploy(**_sent(**overrides))
    assert refused.status_code == 422, refused.text
    assert reason in refused.text


@pytest.mark.parametrize("dry_run", [False, True])
async def test_a_sent_profile_needs_the_permission_to_author_profiles(
    api: ServicesHarness, dry_run: bool  # noqa: F811
) -> None:
    from control_plane.main import fastapi_app

    fastapi_app.dependency_overrides[require_user] = lambda: account(
        "___probe___-operator", Role.OPERATOR, user_id=uuid.uuid4()
    )
    refused = await api.deploy(**_sent(dry_run=dry_run))
    assert refused.status_code == 403
    assert "model-catalog:write" in refused.text
