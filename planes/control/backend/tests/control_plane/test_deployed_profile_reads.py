"""The files a deploy ran, also after the service is removed."""

import hashlib
from typing import Any

import pytest
from sqlalchemy import delete, select, text, update

from control_plane import deployed_profile_reads
from control_plane.deployed_profile_reads import (
    DEPLOYS_MAXIMUM_ROWS,
    DIFFS_MAXIMUM_CHARACTERS,
    FILES_MAXIMUM_ROWS,
    DeployedProfileAnswer,
    DeployOfTheseFiles,
    deployed_profile_files,
)
from control_plane.deployed_profile_snapshots import (
    deployed_profile_snapshot_prefix,
    read_deployed_profile_snapshot,
)
from control_plane.models import ControlPlaneAuditLogRow, DesiredInferenceServiceRow, ModelCatalogRow
from control_plane.permissions import Role
from tests.control_plane.catalog_test_support import TEST_MODEL_CATALOG_ID, remove_built_deploy_profiles
from tests.control_plane.test_deploy_sent_profile import _sent
from tests.control_plane.test_inference_services_api import (  # noqa: F401 (the fixture)
    ServicesHarness,
    _as_account,
    _give_eight_gpus,
    _gpu_memory_replacement,
    _on,
    _set_replicas,
    api,
)
from tests.control_plane.test_mcp_endpoint import MAXIMUM_DEFAULT_ANSWER_CHARACTERS

URL = "/api/v1/inference-services/deployed-profiles/get"


async def _get(api: ServicesHarness, name: str, **options: Any) -> dict[str, Any]:  # noqa: F811
    response = await api.client.post(URL, json={"deployed_profile": name, **options})
    assert response.status_code == 200, response.text
    return response.json()


async def _forget_the_services(api: ServicesHarness) -> None:  # noqa: F811
    """What is left once the inference node confirmed the stop: the records alone."""
    async with api.sessions() as session:
        await session.execute(text("PRAGMA foreign_keys=OFF"))
        await session.execute(delete(DesiredInferenceServiceRow))
        await session.commit()
        await session.execute(text("PRAGMA foreign_keys=ON"))


async def test_a_removed_service_s_edited_files_are_readable_by_every_name(api: ServicesHarness) -> None:  # noqa: F811
    replacement = _gpu_memory_replacement(12)
    view, _ = await api.deployed(deploy_profile_file_replacements=[replacement])
    digest, service_id = view["deployed_profile_snapshot_digest"], view["inference_service_id"]
    [replica] = view["replicas"]
    running = await _get(api, service_id)
    await _forget_the_services(api)
    _as_account(Role.VIEWER)  # it only reads

    answer = await _get(api, digest)
    assert answer == await _get(api, service_id) == await _get(api, replica["inference_service_replica_id"])
    assert (answer["edited_at_deploy"], answer["compared_with"]) == (True, "catalog")
    first, second = answer["files"]
    assert (first["path"], first["change"]) == ("ai-deploy.yaml", "edited")
    assert any(line.startswith("+") and "12" in line for line in first["diff"].splitlines()), first["diff"]
    assert (second["path"], second["change"], second["diff"], second["content"]) == ("compose.yaml", None, None, None)
    [deploy] = answer["deploys_of_these_files"]
    assert deploy["removed"] is True and running["deploys_of_these_files"][0]["removed"] is False
    assert deploy["routing_model_id"] == view["routing_model_id"]
    assert deploy["model_catalog_revision_id"] == view["model_catalog_revision_id"]

    whole = await _get(api, digest, content_paths=["ai-deploy.yaml"])
    assert [each["content"] for each in whole["files"]] == [replacement["content"], None]


async def test_two_deploys_are_compared_from_the_other_to_this_one(api: ServicesHarness) -> None:  # noqa: F811
    await _give_eight_gpus(api, api.inference_node_id)
    edits = [_gpu_memory_replacement(12), _gpu_memory_replacement(20)]
    small, _ = await api.deployed(gpu_uuids=["GPU-0"], deploy_profile_file_replacements=[edits[0]])
    large, _ = await api.deployed(gpu_uuids=["GPU-1"], deploy_profile_file_replacements=[edits[1]])
    answer = await _get(api, small["inference_service_id"], compare_with=large["inference_service_id"])
    assert answer["compared_with"] == large["deployed_profile_snapshot_digest"]
    diff = answer["files"][0]["diff"].splitlines()
    lines = [set(edit["content"].splitlines()) for edit in edits]
    assert {line[1:] for line in diff if line.startswith("-")} == lines[1] - lines[0] != set()
    assert {line[1:] for line in diff if line.startswith("+")} == lines[0] - lines[1] != set()


async def test_a_replica_added_later_ran_the_service_s_files(api: ServicesHarness) -> None:  # noqa: F811
    await _give_eight_gpus(api, api.inference_node_id)
    view, _ = await api.deployed(gpu_uuids=["GPU-0"], deploy_profile_file_replacements=[_gpu_memory_replacement(12)])
    grown = await _set_replicas(api, view["inference_service_id"], [_on(api, "GPU-0"), _on(api, "GPU-1")])
    assert grown.status_code == 202, grown.text
    known = {each["inference_service_replica_id"] for each in view["replicas"]}
    [added] = [
        each["inference_service_replica_id"]
        for each in grown.json()["inference_service"]["replicas"]
        if each["inference_service_replica_id"] not in known
    ]
    assert (await _get(api, added))["deployed_profile_snapshot_digest"] == view["deployed_profile_snapshot_digest"]
    # A record from before it named the files: the service's deploy before it does.
    async with api.sessions() as session:
        await session.execute(
            update(ControlPlaneAuditLogRow)
            .where(ControlPlaneAuditLogRow.action == "inference-service.set-replicas")
            .values(parameters={})
        )
        await session.commit()
    assert (await _get(api, added))["deployed_profile_snapshot_digest"] == view["deployed_profile_snapshot_digest"]


async def test_it_says_why_nothing_is_compared(
    api: ServicesHarness,  # noqa: F811
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    unedited, _ = await api.deployed()
    answer = await _get(api, unedited["inference_service_id"])
    assert (answer["edited_at_deploy"], answer["compared_with"]) == (False, "catalog")
    assert answer["catalog_profile_unavailable_reason"] is None
    assert {each["change"] for each in answer["files"]} == {None}
    await _forget_the_services(api)

    sent, _ = await api.deployed(**_sent())
    answer = await _get(api, sent["inference_service_id"])
    assert answer["compared_with"] is None and "in no catalog" in answer["not_compared_reason"]
    assert "No record names a catalog" in answer["catalog_profile_unavailable_reason"]
    await _forget_the_services(api)

    edited, _ = await api.deployed(deploy_profile_file_replacements=[_gpu_memory_replacement(12)])
    # An older deploy: the catalog's version was not kept, and its repository moved on.
    catalog_files = await read_deployed_profile_snapshot(
        api.object_store, unedited["deployed_profile_snapshot_digest"]
    )
    await api.object_store.delete_prefix(deployed_profile_snapshot_prefix(unedited["deployed_profile_snapshot_digest"]))
    held: dict[str, bytes] = {"compose.yaml": b"___probe___: another version"}

    async def repository(*_args: Any, **_options: Any) -> dict[str, bytes]:
        return held

    monkeypatch.setattr(deployed_profile_reads, "read_repository_directory", repository)
    answer = await _get(api, edited["inference_service_id"])
    assert answer["edited_at_deploy"] is True and answer["compared_with"] is None
    assert "no longer holds" in answer["not_compared_reason"]
    # The repository still holds the deployed version: its digest proves it.
    held = catalog_files
    assert (await _get(api, edited["inference_service_id"]))["files"][0]["change"] == "edited"


async def test_an_unknown_name_and_file_are_refused_with_what_there_is(api: ServicesHarness) -> None:  # noqa: F811
    for name in ("___probe___", "tree-" + hashlib.sha256(b"").hexdigest()):
        assert (await api.client.post(URL, json={"deployed_profile": name})).status_code == 404
    view, _ = await api.deployed()
    refused = await api.client.post(
        URL, json={"deployed_profile": view["inference_service_id"], "content_paths": ["___probe___"]}
    )
    assert refused.status_code == 422 and "Its files: ai-deploy.yaml, compose.yaml." in refused.text


async def _page(api: ServicesHarness, route: str, name: str, **options: Any) -> dict[str, Any]:  # noqa: F811
    response = await api.client.post(URL.replace("/get", route), json={"deployed_profile": name, **options})
    assert response.status_code == 200, response.text
    return response.json()


async def test_the_page_reads_the_tree_and_each_file_with_its_whole_diff(api: ServicesHarness) -> None:  # noqa: F811
    replacement = _gpu_memory_replacement(12)
    view, _ = await api.deployed(deploy_profile_file_replacements=[replacement])
    [replica] = view["replicas"]
    _as_account(Role.VIEWER)  # it only reads

    listed = await _page(api, "/list-files", replica["inference_service_replica_id"])
    digest = view["deployed_profile_snapshot_digest"]
    assert listed["deployed_profile_snapshot_digest"] == digest
    assert (listed["changes"], listed["default_open_path"]) == ({"ai-deploy.yaml": "edited"}, "ai-deploy.yaml")
    assert [(node["path"], node["viewable"]) for node in listed["files"]] == [("ai-deploy.yaml", True), ("compose.yaml", True)]
    assert listed["edited_at_deploy"] is True and listed["not_compared_reason"] is None
    assert listed["catalog_profile"] == {
        "model_catalog_id": view["model_catalog_id"],
        "deploy_profile_path": view["deploy_profile_path"],
        "model_catalog_revision_id": view["model_catalog_revision_id"],
        "unavailable_reason": None,
    }

    # A record from before it held the commit: the running service still has it.
    async with api.sessions() as session:
        [record] = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == "inference-service.deploy")
            )
        ).all()
        record.parameters = {**(record.parameters or {}), "model_catalog_revision_id": None}
        await session.commit()
    assert (await _page(api, "/list-files", digest))["catalog_profile"] == listed["catalog_profile"]

    edited = await _page(api, "/read-file", digest, path="ai-deploy.yaml")
    assert (edited["content"], edited["language"], edited["change"]) == (replacement["content"], "yaml", "edited")
    added = {line[1:] for line in edited["diff"].splitlines() if line.startswith("+")}
    assert added and added <= set(replacement["content"].splitlines())
    same = await _page(api, "/read-file", digest, path="compose.yaml")
    assert (same["change"], same["diff"], same["not_compared_reason"]) == (None, None, None)
    unknown = await api.client.post(
        URL.replace("/get", "/read-file"), json={"deployed_profile": digest, "path": "___probe___.yaml"}
    )
    assert unknown.status_code == 404 and "Its files: ai-deploy.yaml, compose.yaml." in unknown.text


@pytest.mark.parametrize("removed", ["profile", "catalog"])
async def test_the_page_still_works_when_the_original_is_removed(
    api: ServicesHarness,  # noqa: F811
    removed: str,
) -> None:
    replacement = _gpu_memory_replacement(12)
    view, _ = await api.deployed(deploy_profile_file_replacements=[replacement])
    digest = view["deployed_profile_snapshot_digest"]
    await _forget_the_services(api)
    if removed == "profile":
        remove_built_deploy_profiles(TEST_MODEL_CATALOG_ID)
    else:
        async with api.sessions() as session:
            await session.execute(text("PRAGMA foreign_keys=OFF"))
            await session.execute(delete(ModelCatalogRow))
            await session.commit()
            await session.execute(text("PRAGMA foreign_keys=ON"))

    listed = await _page(api, "/list-files", digest)
    reason = listed["catalog_profile"]["unavailable_reason"]
    assert f"{removed} was removed" in reason
    # An agent reads the same, and the changes too.
    answer = await _get(api, digest)
    assert (answer["catalog_profile_unavailable_reason"], answer["compared_with"]) == (reason, "catalog")
    # The pin stays, and so do the changes: the catalog's version was kept with the deploy.
    assert listed["catalog_profile"]["model_catalog_revision_id"] == view["model_catalog_revision_id"]
    assert listed["changes"] == {"ai-deploy.yaml": "edited"}

    # An older deploy kept only its own files: they are shown, and why no change is.
    async with api.sessions() as session:
        [record] = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == "inference-service.deploy")
            )
        ).all()
        assert record.parameters is not None
        catalog_digest = record.parameters["deploy_profile_digest"]
        await session.execute(text("PRAGMA foreign_keys=OFF"))
        await session.execute(delete(ModelCatalogRow))
        await session.commit()
        await session.execute(text("PRAGMA foreign_keys=ON"))
    await api.object_store.delete_prefix(deployed_profile_snapshot_prefix(catalog_digest))
    listed = await _page(api, "/list-files", digest)
    assert listed["changes"] == {} and "no longer holds" in listed["not_compared_reason"]
    shown = await _page(api, "/read-file", digest, path="ai-deploy.yaml")
    assert shown["content"] == replacement["content"] and shown["diff"] is None
    assert "no longer holds" in shown["not_compared_reason"]


def test_the_default_answer_stays_short_with_heavy_profiles() -> None:
    files = {f"licenses/{'n' * 60}-{index}.txt": b"x" * 5000 for index in range(100)}
    edited = {f"container-files/{index}.py": b"y\n" * 5000 for index in range(5)}
    before = {path: b"z\n" * 5000 for path in edited} | files | {"gone.txt": b"g"}
    rows = deployed_profile_files(files | edited, before, [])
    assert [row.change for row in rows[:6]] == ["edited"] * 5 + ["removed"]
    assert sum(len(row.diff or "") for row in rows) <= DIFFS_MAXIMUM_CHARACTERS + 500
    deploy = DeployOfTheseFiles.model_construct(
        deployed_at="2026-01-01T00:00:00.000000Z", inference_service_id="i" * 36, routing_model_id="m" * 60,
        model_catalog_id="c" * 36, deploy_profile_path="p" * 100, model_catalog_revision_id="r" * 40, removed=True,
    )
    answer = DeployedProfileAnswer.model_construct(
        deployed_profile_snapshot_digest="t" * 69, edited_at_deploy=True, compared_with="t" * 69,
        not_compared_reason=None, catalog_profile_unavailable_reason="r" * 100, files=rows[:FILES_MAXIMUM_ROWS], files_total=len(rows),
        deploys_of_these_files=[deploy] * DEPLOYS_MAXIMUM_ROWS, deploys_of_these_files_total=50,
    )
    assert len(answer.model_dump_json(warnings=False)) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS
