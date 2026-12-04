"""Deploying and redeploying a named revision of a deploy profile, and the deploy page's
reads at one: over the API, against a real git server standing in for the catalog git
server."""

import uuid
from unittest.mock import AsyncMock

import pytest
from sqlalchemy import func, select

from control_plane.observed_progress import InferenceNodeObservedProgressCache
from control_plane.models import (
    ControlPlaneAuditLogRow,
    DesiredInferenceServiceRow,
    InferenceNodeRow,
)
from tests.control_plane.catalog_history_test_support import (
    GITHUB,
    PROFILE,
    RevisionCatalogs,
    X1_MARKER,
    X1_MEMORY_BYTES_PER_DEVICE,
    revision_catalogs,  # noqa: F401 -- the fixture
)
from tests.control_plane.catalog_test_support import test_profile_marker
from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    hardware_inventory_row,
    import_shipped_hardware_catalog,
)
from tests.control_plane.observed_progress_test_support import FakeRedis

pytestmark = pytest.mark.asyncio

GPU_UUID = "GPU-1729481e-2dcd-cffc-5447-0d8eb3055c29"
LATER_MEMORY_BYTES_PER_DEVICE = 8589934592
SERVICES = "/api/v1/inference-services"
PROFILES = "/api/v1/model-catalog/deploy-profiles"


class _Deploys:
    def __init__(self, catalogs: RevisionCatalogs, inference_node_id: uuid.UUID) -> None:
        self.catalogs = catalogs
        self.client = catalogs.client
        self.commits = catalogs.commits
        self.inference_node_id = inference_node_id

    async def deploy(self, **fields):
        return await self.client.post(
            f"{SERVICES}/deploy",
            json={
                "deploy_request_id": str(uuid.uuid4()),
                "model_catalog_id": GITHUB,
                "deploy_profile_path": PROFILE,
                "replicas": [{"inference_node_id": str(self.inference_node_id), "gpu_uuids": [GPU_UUID]}],
                **fields,
            },
        )

    async def service_row(self, inference_service_id: str) -> DesiredInferenceServiceRow:
        async with self.catalogs.sessions() as database_session:
            return await database_session.get(DesiredInferenceServiceRow, inference_service_id)

    async def service_count(self) -> int:
        async with self.catalogs.sessions() as database_session:
            return await database_session.scalar(select(func.count()).select_from(DesiredInferenceServiceRow))


@pytest.fixture
async def deploys(revision_catalogs: RevisionCatalogs):  # noqa: F811 -- the fixture
    from control_plane.main import fastapi_app

    await import_shipped_hardware_catalog(revision_catalogs.sessions, revision_catalogs.object_store)
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(revision_catalogs.sessions, inference_node_id)
    async with revision_catalogs.sessions() as database_session:
        inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
        inference_node.hardware_inventory = hardware_inventory_row(gpu_uuid=GPU_UUID, capacity_bytes=96 << 30)
        await database_session.commit()
    management = AsyncMock()
    management.push_desired_state.return_value = True
    fastapi_app.state.inference_management_service = management
    fastapi_app.state.control_plane_notification_bus = AsyncMock()
    fastapi_app.state.inference_node_observed_progress_cache = InferenceNodeObservedProgressCache(FakeRedis())
    try:
        yield _Deploys(revision_catalogs, inference_node_id)
    finally:
        for attribute in (
            "inference_management_service",
            "control_plane_notification_bus",
            "inference_node_observed_progress_cache",
        ):
            delattr(fastapi_app.state, attribute)


async def test_a_deploy_at_an_older_revision_runs_the_profile_as_that_commit_holds_it(deploys: _Deploys):
    current = await deploys.deploy()
    older = await deploys.deploy(model_catalog_revision_id=deploys.commits["x1"])

    assert current.status_code == 202, current.text
    assert older.status_code == 202, older.text
    current_row = await deploys.service_row(current.json()["inference_service"]["inference_service_id"])
    older_row = await deploys.service_row(older.json()["inference_service"]["inference_service_id"])
    assert current_row.model_catalog_revision_id == deploys.commits["x3"]
    assert older_row.model_catalog_revision_id == deploys.commits["x1"]
    assert older_row.routing_model_id == "model-x-1"
    assert older_row.deployed_profile_snapshot_digest != current_row.deployed_profile_snapshot_digest
    assert older_row.deploy_profile_digest == older_row.deployed_profile_snapshot_digest
    # The catalog stays where it was.
    listed = (
        await deploys.client.get(
            f"{PROFILES}/revisions/list", params={"model_catalog_id": GITHUB, "deploy_profile_path": PROFILE}
        )
    ).json()
    assert listed["catalog_current_model_catalog_revision_id"] == deploys.commits["x3"]


async def test_a_dry_run_at_a_revision_answers_it_and_writes_nothing(deploys: _Deploys):
    response = await deploys.deploy(model_catalog_revision_id=deploys.commits["x1"], dry_run=True)

    assert response.status_code == 200, response.text
    assert response.json()["dry_run_result"]["model_catalog_revision_id"] == deploys.commits["x1"]
    assert await deploys.service_count() == 0


async def test_a_redeploy_at_a_revision_moves_the_service_and_answers_both_revisions(deploys: _Deploys):
    deployed = (await deploys.deploy()).json()["inference_service"]

    response = await deploys.client.post(
        f"{SERVICES}/redeploy",
        json={
            "inference_service_id": deployed["inference_service_id"],
            "model_catalog_revision_id": deploys.commits["x2"],
        },
    )

    assert response.status_code == 202, response.text
    body = response.json()
    assert body["previous_model_catalog_revision_id"] == deploys.commits["x3"]
    assert body["model_catalog_revision_id"] == deploys.commits["x2"]
    row = await deploys.service_row(deployed["inference_service_id"])
    assert row.model_catalog_revision_id == deploys.commits["x2"]
    assert row.routing_model_id == "model-x-2"
    async with deploys.catalogs.sessions() as database_session:
        record = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == "inference-service.redeploy")
            )
        ).one()
    assert record.parameters["previous_model_catalog_revision_id"] == deploys.commits["x3"]
    assert record.parameters["model_catalog_revision_id"] == deploys.commits["x2"]


async def test_a_redeploy_without_a_revision_answers_the_catalogs_current_one(deploys: _Deploys):
    deployed = (await deploys.deploy(model_catalog_revision_id=deploys.commits["x1"])).json()["inference_service"]

    response = await deploys.client.post(
        f"{SERVICES}/redeploy", json={"inference_service_id": deployed["inference_service_id"]}
    )

    assert response.status_code == 202, response.text
    assert response.json()["previous_model_catalog_revision_id"] == deploys.commits["x1"]
    assert response.json()["model_catalog_revision_id"] == deploys.commits["x3"]


async def test_set_replicas_answers_no_revision_change(deploys: _Deploys):
    deployed = (await deploys.deploy()).json()["inference_service"]

    response = await deploys.client.post(
        f"{SERVICES}/set-replicas",
        json={
            "inference_service_id": deployed["inference_service_id"],
            "replicas": [{"inference_node_id": str(deploys.inference_node_id), "gpu_uuids": [GPU_UUID]}],
        },
    )

    assert response.status_code == 202, response.text
    assert response.json()["previous_model_catalog_revision_id"] is None
    assert response.json()["model_catalog_revision_id"] is None


async def test_a_service_with_an_edited_profile_is_not_moved_to_a_revision(deploys: _Deploys):
    edit = await deploys.client.post(
        f"{SERVICES}/propose-gpu-memory-edit",
        json={"model_catalog_id": GITHUB, "deploy_profile_path": PROFILE, "memory_bytes_per_device": 6 << 30},
    )
    assert edit.status_code == 200, edit.text
    deployed = await deploys.deploy(deploy_profile_file_replacements=edit.json()["deploy_profile_file_replacements"])
    assert deployed.status_code == 202, deployed.text

    response = await deploys.client.post(
        f"{SERVICES}/redeploy",
        json={
            "inference_service_id": deployed.json()["inference_service"]["inference_service_id"],
            "model_catalog_revision_id": deploys.commits["x1"],
        },
    )

    assert response.status_code == 409
    assert "edited at deploy" in response.json()["detail"]


async def test_a_revision_the_catalog_has_not_been_updated_to_is_refused_everywhere_naming_the_update(
    deploys: _Deploys,
):
    deployed = (await deploys.deploy()).json()["inference_service"]
    await deploys.catalogs.set_current_revision(GITHUB, deploys.commits["readme"])
    available = deploys.commits["x3"]
    profile = {"model_catalog_id": GITHUB, "deploy_profile_path": PROFILE, "model_catalog_revision_id": available}

    refusals = {
        "deploy": await deploys.deploy(model_catalog_revision_id=available),
        "redeploy": await deploys.client.post(
            f"{SERVICES}/redeploy",
            json={"inference_service_id": deployed["inference_service_id"], "model_catalog_revision_id": available},
        ),
        "placement": await deploys.client.post(f"{SERVICES}/propose-replica-placement", json=profile),
        "memory edit": await deploys.client.post(
            f"{SERVICES}/propose-gpu-memory-edit", json={**profile, "memory_bytes_per_device": 6 << 30}
        ),
        "list-files": await deploys.client.get(f"{PROFILES}/list-files", params=profile),
        "read-file": await deploys.client.get(f"{PROFILES}/read-file", params={**profile, "path": "ai-deploy.yaml"}),
    }

    for name, response in refusals.items():
        assert response.status_code == 422, (name, response.text)
        assert "/api/v1/model-catalog/catalogs/fetch-updates" in response.json()["detail"], name
    assert await deploys.service_count() == 1


async def test_a_revision_that_is_no_commit_id_is_refused_by_the_request(deploys: _Deploys):
    response = await deploys.deploy(model_catalog_revision_id="main")

    assert response.status_code == 422
    assert await deploys.service_count() == 0


async def test_placement_and_the_memory_edit_plan_with_the_revisions_profile(deploys: _Deploys):
    profile = {"model_catalog_id": GITHUB, "deploy_profile_path": PROFILE}
    at_x1 = {**profile, "model_catalog_revision_id": deploys.commits["x1"]}

    current = await deploys.client.post(f"{SERVICES}/propose-replica-placement", json=profile)
    older = await deploys.client.post(f"{SERVICES}/propose-replica-placement", json=at_x1)
    edit = await deploys.client.post(
        f"{SERVICES}/propose-gpu-memory-edit", json={**at_x1, "memory_bytes_per_device": 6 << 30}
    )

    assert current.status_code == 200, current.text
    assert older.status_code == 200, older.text
    assert current.json()["vram_allocated_bytes_per_gpu"] == LATER_MEMORY_BYTES_PER_DEVICE
    assert older.json()["vram_allocated_bytes_per_gpu"] == X1_MEMORY_BYTES_PER_DEVICE
    assert edit.status_code == 200, edit.text
    assert edit.json()["deploy_profile_memory_bytes_per_device"] == X1_MEMORY_BYTES_PER_DEVICE


async def test_the_files_of_a_profile_are_listed_and_read_at_a_revision(deploys: _Deploys):
    repository = deploys.catalogs.repositories[GITHUB]
    newer = repository.commit(f"{PROFILE}/README.md", "# Model X\n", "docs: describe model-x")
    repository.push()
    await deploys.catalogs.set_current_revision(GITHUB, newer)
    profile = {"model_catalog_id": GITHUB, "deploy_profile_path": PROFILE}
    at_x1 = {**profile, "model_catalog_revision_id": deploys.commits["x1"]}

    current_files = await deploys.client.get(f"{PROFILES}/list-files", params=profile)
    older_files = await deploys.client.get(f"{PROFILES}/list-files", params=at_x1)
    current_marker = await deploys.client.get(f"{PROFILES}/read-file", params={**profile, "path": "ai-deploy.yaml"})
    older_marker = await deploys.client.get(f"{PROFILES}/read-file", params={**at_x1, "path": "ai-deploy.yaml"})
    missing = await deploys.client.get(f"{PROFILES}/read-file", params={**at_x1, "path": "README.md"})

    assert older_files.status_code == 200, older_files.text
    assert sorted(node["path"] for node in current_files.json()["files"]) == [
        "README.md",
        "ai-deploy.yaml",
        "compose.yaml",
    ]
    assert sorted(node["path"] for node in older_files.json()["files"]) == ["ai-deploy.yaml", "compose.yaml"]
    assert older_files.json()["model_catalog_revision_id"] == deploys.commits["x1"]
    assert older_files.json()["default_open_path"] == "compose.yaml"
    assert current_marker.json()["content"] == test_profile_marker("model-x-3")
    assert older_marker.status_code == 200, older_marker.text
    assert older_marker.json()["content"] == X1_MARKER
    assert missing.status_code == 404
    assert deploys.commits["x1"] in missing.json()["detail"]


async def test_the_service_and_each_replica_answer_the_revision_they_run(deploys: _Deploys):
    deployed = await deploys.deploy(model_catalog_revision_id=deploys.commits["x1"])
    assert deployed.status_code == 202, deployed.text
    answered = deployed.json()["inference_service"]

    listed = (await deploys.client.get(f"{SERVICES}/list")).json()["inference_services"]
    overview = (await deploys.client.get(f"{SERVICES}/overview")).json()["inference_services"]

    assert answered["model_catalog_revision_id"] == deploys.commits["x1"]
    assert [service["model_catalog_revision_id"] for service in listed] == [deploys.commits["x1"]]
    assert [replica["model_catalog_revision_id"] for replica in listed[0]["replicas"]] == [deploys.commits["x1"]]
    assert [service["model_catalog_revision_id"] for service in overview] == [deploys.commits["x1"]]
