"""Env files attached at deploy: pinned on the replica, named in the plan, sent inline.

The properties these tests pin:

- A deploy pins each attached env file's newest version on the replica, the
  service's attachments first, and the plan's compose names them by filename in that
  order in every service's ``env_file:`` list.
- The desired state carries the pinned versions' bytes with their SHA-256; the plan,
  the audit record, the log, the inventory view, and an error report's captured locals
  never carry a value.
- A restart pins the newest versions, which changes the desired state's fingerprint.
- A hard-deleted pinned version is shown and sent as removed, never dropped silently.
- An env file attached twice, an unknown one, or one whose newest version was deleted
  is refused with the next step.
"""

import hashlib
import json
import logging
import uuid
from datetime import UTC, datetime
from pathlib import Path

import pytest
import yaml
from sqlalchemy import select

from control_plane.config import settings
from control_plane.deployment_plans import deployment_plan_object_key
from control_plane.desired_state import (
    DesiredStateBuilder,
    desired_state_fingerprint,
    inference_service_replica_specs,
)
from control_plane.error_reports.seed import _repr_of_local
from control_plane.inference_service_replica_ingest import (
    replace_inference_service_replica_statuses,
)
from control_plane.models import (
    ControlPlaneAuditLogRow,
    DesiredInferenceServiceEnvFileAttachmentRow,
    DesiredInferenceServiceReplicaEnvFileAttachmentRow,
    DesiredInferenceServiceReplicaPinnedEnvFileRow,
    DesiredInferenceServiceReplicaRow,
)

from control_plane.permissions import Role
from tests.control_plane.accounts import store_account
from tests.control_plane.catalog_test_support import TEST_MODEL_CATALOG_ID
from tests.control_plane.test_inference_services_api import ServicesHarness, api  # noqa: F401

# Values no legitimate output ever contains: if one shows up, a value leaked.
_SECRET_VALUE = "___probe___attached-env-file-value-3d71"
_SECOND_SECRET_VALUE = "___probe___attached-env-file-value-8be4"


@pytest.fixture(autouse=True)
def _config_encryption_key(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("test-only-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))


@pytest.fixture(autouse=True)
async def _operator_user_row(api: ServicesHarness) -> None:  # noqa: F811
    """The saving administrator's row: an env file version records who saved it."""
    async with api.sessions() as session:
        await store_account(session, "operator", Role.ADMINISTRATOR, created_at=datetime.now(UTC))
        await session.commit()


async def _create_env_file(
    services_harness: ServicesHarness, env_file_name: str, env_file_text: str
) -> dict:
    response = await services_harness.client.post(
        "/api/v1/env-files/create",
        json={"env_file_name": env_file_name, "env_file_text": env_file_text},
    )
    assert response.status_code == 201, response.text
    return response.json()


async def _replica_specs(services_harness: ServicesHarness):
    async with services_harness.sessions() as session:
        replicas = (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
        return await inference_service_replica_specs(session, replicas)


@pytest.mark.asyncio
async def test_a_deploy_pins_the_newest_versions_and_the_plan_names_them_in_order(
    api: ServicesHarness,  # noqa: F811
    caplog: pytest.LogCaptureFixture,
) -> None:
    caplog.set_level(logging.DEBUG)
    shared = await _create_env_file(api, "shared.env", f"HF_TOKEN={_SECRET_VALUE}\n")
    own = await _create_env_file(api, "replica-own.env", f"LOG_LEVEL={_SECOND_SECRET_VALUE}\n")

    view, _ = await api.deployed(
        inference_service_env_file_ids=[shared["env_file_id"]],
        inference_service_replica_env_file_ids=[own["env_file_id"]],
    )

    (replica,) = view["replicas"]
    assert [
        (pinned["position"], pinned["env_file_name_as_rendered"], pinned["env_file_version_number"])
        for pinned in replica["pinned_env_files"]
    ] == [(0, "shared.env", 1), (1, "replica-own.env", 1)]
    assert (
        replica["pinned_env_files"][0]["env_file_sha256"]
        == hashlib.sha256(f"HF_TOKEN={_SECRET_VALUE}\n".encode()).hexdigest()
    )
    assert not any(
        pinned["behind_newest_env_file_version"] for pinned in replica["pinned_env_files"]
    )

    async with api.sessions() as session:
        replica_row = await session.get(
            DesiredInferenceServiceReplicaRow, replica["inference_service_replica_id"]
        )
        service_attachments = (
            await session.scalars(select(DesiredInferenceServiceEnvFileAttachmentRow))
        ).all()
        replica_attachments = (
            await session.scalars(select(DesiredInferenceServiceReplicaEnvFileAttachmentRow))
        ).all()
        audit_rows = (await session.scalars(select(ControlPlaneAuditLogRow))).all()
    assert [str(row.env_file_id) for row in service_attachments] == [shared["env_file_id"]]
    assert [str(row.env_file_id) for row in replica_attachments] == [own["env_file_id"]]

    compose_bytes = await api.object_store.read_object(
        deployment_plan_object_key(replica_row.deployment_plan_digest, "compose.yaml")
    )
    compose = yaml.safe_load(compose_bytes)
    for service in compose["services"].values():
        assert service["env_file"] == ["shared.env", "replica-own.env"]

    (spec,) = await _replica_specs(api)
    pinned_env_files = spec.deployment_plan.pinned_env_files
    assert [pinned.env_file_bytes for pinned in pinned_env_files] == [
        f"HF_TOKEN={_SECRET_VALUE}\n".encode(),
        f"LOG_LEVEL={_SECOND_SECRET_VALUE}\n".encode(),
    ]
    for pinned in pinned_env_files:
        assert pinned.env_file_sha256 == hashlib.sha256(pinned.env_file_bytes).hexdigest()
        assert not pinned.env_file_version_deleted

    (deploy_audit,) = [row for row in audit_rows if row.action == "inference-service.deploy"]
    (audited_replica,) = deploy_audit.parameters["replicas"]
    assert [pinned["env_file_name"] for pinned in audited_replica["pinned_env_files"]] == [
        "shared.env",
        "replica-own.env",
    ]
    listed = await api.client.get("/api/v1/inference-services/list")
    for text in (
        compose_bytes.decode(),
        json.dumps(view),
        listed.text,
        caplog.text,
        json.dumps([row.parameters for row in audit_rows]),
        _repr_of_local(spec),
    ):
        assert _SECRET_VALUE not in text
        assert _SECOND_SECRET_VALUE not in text


@pytest.mark.asyncio
async def test_a_restart_pins_the_newest_version_and_changes_the_fingerprint(
    api: ServicesHarness,  # noqa: F811
) -> None:
    created = await _create_env_file(api, "tokens.env", "HF_TOKEN=___probe___first\n")
    view, _ = await api.deployed(inference_service_env_file_ids=[created["env_file_id"]])
    replica_id = view["replicas"][0]["inference_service_replica_id"]
    builder = DesiredStateBuilder(api.sessions)
    fingerprint_before = desired_state_fingerprint(await builder.build(api.inference_node_id))

    saved = await api.client.post(
        "/api/v1/env-files/create-version",
        json={
            "env_file_id": created["env_file_id"],
            "based_on_env_file_version_number": 1,
            "env_file_text": "HF_TOKEN=___probe___second\n",
        },
    )
    assert saved.status_code == 200, saved.text
    behind = (await api.client.get("/api/v1/inference-services/list")).json()
    (pinned,) = behind["inference_services"][0]["replicas"][0]["pinned_env_files"]
    assert pinned["env_file_version_number"] == 1
    assert pinned["newest_env_file_version_number"] == 2
    assert pinned["behind_newest_env_file_version"] is True

    restarted = await api.client.post(
        "/api/v1/inference-services/replicas/restart",
        json={"inference_service_replica_ids": [replica_id]},
    )
    assert restarted.status_code == 202, restarted.text
    (spec,) = await _replica_specs(api)
    (pinned_env_file,) = spec.deployment_plan.pinned_env_files
    assert pinned_env_file.env_file_version_number == 2
    assert pinned_env_file.env_file_bytes == b"HF_TOKEN=___probe___second\n"
    assert pinned_env_file.env_file_name_as_rendered == "tokens.env"
    assert desired_state_fingerprint(await builder.build(api.inference_node_id)) != (
        fingerprint_before
    )


@pytest.mark.asyncio
async def test_a_deleted_pinned_version_is_shown_and_sent_as_removed(
    api: ServicesHarness,  # noqa: F811
) -> None:
    created = await _create_env_file(api, "tokens.env", "HF_TOKEN=___probe___first\n")
    await api.deployed(inference_service_env_file_ids=[created["env_file_id"]])
    deleted = await api.client.post(
        "/api/v1/env-files/delete-version",
        json={"env_file_version_id": created["env_file_versions"][0]["env_file_version_id"]},
    )
    assert deleted.status_code == 200, deleted.text

    listed = (await api.client.get("/api/v1/inference-services/list")).json()
    (pinned,) = listed["inference_services"][0]["replicas"][0]["pinned_env_files"]
    assert pinned["env_file_version_deleted"] is True
    assert pinned["newest_env_file_version_number"] is None
    (spec,) = await _replica_specs(api)
    (pinned_env_file,) = spec.deployment_plan.pinned_env_files
    assert pinned_env_file.env_file_version_deleted is True
    assert pinned_env_file.env_file_bytes == b""
    assert pinned_env_file.env_file_sha256 == created["env_file_versions"][0]["env_file_sha256"]

    refused = await api.deploy(
        deploy_profile_path="rtx6k/converted",
        inference_service_env_file_ids=[created["env_file_id"]],
    )
    assert refused.status_code == 409
    assert "Save a new version of it under Configuration → Env files" in refused.json()["detail"]


@pytest.mark.asyncio
async def test_an_env_file_attached_twice_or_unknown_is_refused_and_undeploy_clears_pins(
    api: ServicesHarness,  # noqa: F811
) -> None:
    created = await _create_env_file(api, "tokens.env", "HF_TOKEN=___probe___first\n")
    twice = await api.deploy(
        inference_service_env_file_ids=[created["env_file_id"]],
        inference_service_replica_env_file_ids=[created["env_file_id"]],
    )
    assert twice.status_code == 422
    assert "attached more than once" in twice.json()["detail"]
    unknown = await api.deploy(inference_service_env_file_ids=[str(uuid.uuid4())])
    assert unknown.status_code == 404
    assert "under Configuration → Env files" in unknown.json()["detail"]

    view, _ = await api.deployed(inference_service_env_file_ids=[created["env_file_id"]])
    undeployed = await api.client.post(
        "/api/v1/inference-services/undeploy",
        json={"inference_service_id": view["inference_service_id"]},
    )
    assert undeployed.status_code == 204, undeployed.text
    # The pins stay while the node stops the replica (it still runs with them), and go
    # with the replica once the node confirms the stop.
    async with api.sessions() as session:
        assert (await session.scalars(select(DesiredInferenceServiceReplicaPinnedEnvFileRow))).all() != []
        await replace_inference_service_replica_statuses(
            session, api.inference_node_id, [], datetime.now(UTC)
        )
        await session.commit()
    async with api.sessions() as session:
        for row_class in (
            DesiredInferenceServiceEnvFileAttachmentRow,
            DesiredInferenceServiceReplicaEnvFileAttachmentRow,
            DesiredInferenceServiceReplicaPinnedEnvFileRow,
        ):
            assert (await session.scalars(select(row_class))).all() == []
    # The env file itself is the operator's and stays.
    assert (await api.client.get("/api/v1/env-files/list")).status_code == 200


@pytest.mark.asyncio
async def test_each_replica_pins_its_own_env_files_after_the_services(
    api: ServicesHarness,  # noqa: F811
) -> None:
    """One service, two replicas: both read the service's env files first, and each then
    reads only the env files attached to it."""
    from tests.control_plane.test_inference_services_api import GPU_UUID, SECOND_GPU_UUID
    from tests.control_plane.test_inference_services_api import _two_gpu_hardware_inventory
    from control_plane.models import InferenceNodeRow

    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.hardware_inventory = _two_gpu_hardware_inventory()
        await session.commit()
    shared = await _create_env_file(api, "shared.env", "HF_TOKEN=shared\n")
    first_own = await _create_env_file(api, "first-own.env", "LOG_LEVEL=debug\n")
    second_own = await _create_env_file(api, "second-own.env", "LOG_LEVEL=info\n")

    view, _ = await api.deployed(
        inference_service_env_file_ids=[shared["env_file_id"]],
        replicas=[
            {
                "inference_node_id": str(api.inference_node_id),
                "gpu_uuids": [GPU_UUID],
                "inference_service_replica_env_file_ids": [first_own["env_file_id"]],
            },
            {
                "inference_node_id": str(api.inference_node_id),
                "gpu_uuids": [SECOND_GPU_UUID],
                "inference_service_replica_env_file_ids": [second_own["env_file_id"]],
            },
        ],
    )

    pinned_by_gpu = {
        replica["desired_gpu_allocations"][0]["gpu_uuid"]: [
            pinned["env_file_name_as_rendered"] for pinned in replica["pinned_env_files"]
        ]
        for replica in view["replicas"]
    }
    assert pinned_by_gpu == {
        GPU_UUID: ["shared.env", "first-own.env"],
        SECOND_GPU_UUID: ["shared.env", "second-own.env"],
    }


async def _create_mounted_env_file(
    services_harness: ServicesHarness, env_file_name: str, env_file_text: str
) -> dict:
    response = await services_harness.client.post(
        "/api/v1/env-files/create",
        json={
            "env_file_name": env_file_name,
            "env_file_usage": "mounted",
            "env_file_text": env_file_text,
        },
    )
    assert response.status_code == 201, response.text
    return response.json()


# Not KEY=value text: a mounted env file's content is never read as variables.
_MOUNTED_TEXT = f"-----BEGIN TOKEN-----\n{_SECRET_VALUE}\n-----END TOKEN-----\n"


@pytest.mark.asyncio
async def test_a_mounted_env_file_keeps_any_text_and_lists_no_variables(
    api: ServicesHarness,  # noqa: F811
) -> None:
    created = await _create_mounted_env_file(api, "hf-token.txt", _MOUNTED_TEXT)

    assert created["env_file_usage"] == "mounted"
    (version,) = created["env_file_versions"]
    assert version["env_file_variable_names"] == []
    assert _SECRET_VALUE not in json.dumps(created)
    # The same text as a variables env file is refused by line, never quoted.
    refused = await api.client.post(
        "/api/v1/env-files/create",
        json={"env_file_name": "hf-token.env", "env_file_text": _MOUNTED_TEXT},
    )
    assert refused.status_code == 422
    assert "line 1" in refused.json()["detail"]
    assert _SECRET_VALUE not in refused.text


@pytest.mark.parametrize("env_file_name", [".", "..", "a/b.txt", "x" * 129, ""])
@pytest.mark.asyncio
async def test_an_env_file_name_that_is_not_one_filename_is_refused(
    api: ServicesHarness,  # noqa: F811
    env_file_name: str,
) -> None:
    response = await api.client.post(
        "/api/v1/env-files/create",
        json={"env_file_name": env_file_name, "env_file_text": "A=1\n"},
    )

    assert response.status_code == 422, response.text


@pytest.mark.asyncio
async def test_a_deploy_mounts_an_env_file_at_its_container_path(
    api: ServicesHarness,  # noqa: F811
) -> None:
    variables = await _create_env_file(api, "Engine.conf", "LOG_LEVEL=debug\n")
    mounted = await _create_mounted_env_file(api, "hf-token.txt", _MOUNTED_TEXT)

    view, _ = await api.deployed(
        inference_service_replica_env_file_ids=[variables["env_file_id"]],
        inference_service_replica_env_file_mounts=[
            {"env_file_id": mounted["env_file_id"], "container_path": "/run/secrets/hf-token.txt"}
        ],
    )

    (replica,) = view["replicas"]
    assert [
        (pinned["env_file_name_as_rendered"], pinned["container_path"])
        for pinned in replica["pinned_env_files"]
    ] == [("Engine.conf", None), ("hf-token.txt", "/run/secrets/hf-token.txt")]
    async with api.sessions() as session:
        replica_row = await session.get(
            DesiredInferenceServiceReplicaRow, replica["inference_service_replica_id"]
        )
    compose = yaml.safe_load(
        await api.object_store.read_object(
            deployment_plan_object_key(replica_row.deployment_plan_digest, "compose.yaml")
        )
    )
    for service in compose["services"].values():
        assert service["env_file"] == ["Engine.conf"]
    (spec,) = await _replica_specs(api)
    assert spec.deployment_plan.deployment_plan_format_version == 5
    variables_pin, mounted_pin = spec.deployment_plan.pinned_env_files
    assert variables_pin.container_path == ""
    assert mounted_pin.container_path == "/run/secrets/hf-token.txt"
    assert mounted_pin.env_file_bytes == _MOUNTED_TEXT.encode()

    # The deploy page starts a running service's list from these attachments.
    proposal = await api.client.post(
        "/api/v1/inference-services/propose-replica-placement",
        json={"model_catalog_id": TEST_MODEL_CATALOG_ID, "deploy_profile_path": "rtx6k/model-a"},
    )
    assert proposal.status_code == 200, proposal.text
    (existing,) = proposal.json()["existing_inference_services"]
    (existing_replica,) = existing["replicas"]
    assert existing_replica["inference_service_replica_env_file_ids"] == [
        variables["env_file_id"]
    ]
    assert existing_replica["inference_service_replica_env_file_mounts"] == [
        {"env_file_id": mounted["env_file_id"], "container_path": "/run/secrets/hf-token.txt"}
    ]

    # A restart pins the newest version and keeps the container path.
    saved = await api.client.post(
        "/api/v1/env-files/create-version",
        json={
            "env_file_id": mounted["env_file_id"],
            "based_on_env_file_version_number": 1,
            "env_file_text": "second token\n",
        },
    )
    assert saved.status_code == 200, saved.text
    restarted = await api.client.post(
        "/api/v1/inference-services/replicas/restart",
        json={"inference_service_replica_ids": [replica["inference_service_replica_id"]]},
    )
    assert restarted.status_code == 202, restarted.text
    (spec,) = await _replica_specs(api)
    _, mounted_pin = spec.deployment_plan.pinned_env_files
    assert mounted_pin.env_file_version_number == 2
    assert mounted_pin.container_path == "/run/secrets/hf-token.txt"


@pytest.mark.asyncio
async def test_an_env_file_attached_with_the_wrong_usage_is_refused_with_the_next_step(
    api: ServicesHarness,  # noqa: F811
) -> None:
    variables = await _create_env_file(api, "engine.env", "LOG_LEVEL=debug\n")
    mounted = await _create_mounted_env_file(api, "hf-token.txt", "token\n")

    as_variables = await api.deploy(inference_service_replica_env_file_ids=[mounted["env_file_id"]])
    as_service_variables = await api.deploy(inference_service_env_file_ids=[mounted["env_file_id"]])
    as_mount = await api.deploy(
        inference_service_replica_env_file_mounts=[
            {"env_file_id": variables["env_file_id"], "container_path": "/run/secrets/engine.env"}
        ]
    )

    for refused in (as_variables, as_service_variables):
        assert refused.status_code == 422, refused.text
        assert "is a mounted env file" in refused.json()["detail"]
        assert "container path" in refused.json()["detail"]
    assert as_mount.status_code == 422, as_mount.text
    assert "holds variables, so it cannot be mounted" in as_mount.json()["detail"]
    assert "Configuration → Env files" in as_mount.json()["detail"]


@pytest.mark.parametrize(
    ("container_path", "reason"),
    [
        ("run/secrets/token", "not an absolute path"),
        ("/run/../etc/passwd", "'.' or '..'"),
        ("/run/secrets/token ", "not an absolute path"),
        ("/" + "a" * 512, "longer than 512"),
    ],
)
@pytest.mark.asyncio
async def test_a_container_path_that_is_not_a_plain_absolute_path_is_refused(
    api: ServicesHarness,  # noqa: F811
    container_path: str,
    reason: str,
) -> None:
    mounted = await _create_mounted_env_file(api, "token.txt", "token\n")

    refused = await api.deploy(
        inference_service_replica_env_file_mounts=[
            {"env_file_id": mounted["env_file_id"], "container_path": container_path}
        ]
    )

    assert refused.status_code == 422, refused.text
    assert reason in refused.json()["detail"]
    assert "Enter an absolute path" in refused.json()["detail"]


@pytest.mark.asyncio
async def test_a_node_that_runs_only_format_4_gets_plain_deploys_and_is_asked_to_update_for_a_mount(
    api: ServicesHarness,  # noqa: F811
) -> None:
    from sqlalchemy import delete

    from control_plane.models import InferenceNodeDeploymentPlanFormatVersionRow

    async with api.sessions() as session:
        await session.execute(
            delete(InferenceNodeDeploymentPlanFormatVersionRow).where(
                InferenceNodeDeploymentPlanFormatVersionRow.inference_node_id
                == api.inference_node_id,
                InferenceNodeDeploymentPlanFormatVersionRow.deployment_plan_format_version == 5,
            )
        )
        await session.commit()
    plain = await _create_env_file(api, "engine.env", "LOG_LEVEL=debug\n")
    other_name = await _create_env_file(api, "engine.conf", "LOG_LEVEL=debug\n")
    mounted = await _create_mounted_env_file(api, "token.txt", "token\n")

    await api.deployed(inference_service_replica_env_file_ids=[plain["env_file_id"]])
    for refused in (
        await api.deploy(
            deploy_profile_path="rtx6k/converted",
            inference_service_replica_env_file_ids=[other_name["env_file_id"]],
        ),
        await api.deploy(
            deploy_profile_path="rtx6k/converted",
            inference_service_replica_env_file_mounts=[
                {"env_file_id": mounted["env_file_id"], "container_path": "/run/secrets/token.txt"}
            ],
        ),
    ):
        assert refused.status_code == 409, refused.text
        detail = refused.json()["detail"]
        assert "deployment plan format 5 is needed; the node reports only 4" in detail
        assert "Software update" in detail


@pytest.mark.asyncio
async def test_set_replicas_deploys_a_new_replica_with_its_own_mounted_env_file(
    api: ServicesHarness,  # noqa: F811
) -> None:
    from tests.control_plane.test_inference_services_api import GPU_UUID, SECOND_GPU_UUID
    from tests.control_plane.test_inference_services_api import _two_gpu_hardware_inventory
    from control_plane.models import InferenceNodeRow

    async with api.sessions() as session:
        inference_node = await session.get(InferenceNodeRow, api.inference_node_id)
        inference_node.hardware_inventory = _two_gpu_hardware_inventory()
        await session.commit()
    mounted = await _create_mounted_env_file(api, "token.txt", "token\n")
    view, _ = await api.deployed(gpu_uuids=[GPU_UUID])
    on_node = {"inference_node_id": str(api.inference_node_id)}

    response = await api.client.post(
        "/api/v1/inference-services/set-replicas",
        json={
            "inference_service_id": view["inference_service_id"],
            "replicas": [
                {**on_node, "gpu_uuids": [GPU_UUID]},
                {
                    **on_node,
                    "gpu_uuids": [SECOND_GPU_UUID],
                    "inference_service_replica_env_file_mounts": [
                        {"env_file_id": mounted["env_file_id"], "container_path": "/run/token"}
                    ],
                },
            ],
        },
    )

    assert response.status_code == 202, response.text
    body = response.json()
    assert len(body["kept_inference_service_replica_ids"]) == 1
    pins_by_gpu = {
        replica["desired_gpu_allocations"][0]["gpu_uuid"]: [
            (pinned["env_file_name_as_rendered"], pinned["container_path"])
            for pinned in replica["pinned_env_files"]
        ]
        for replica in body["inference_service"]["replicas"]
    }
    assert pins_by_gpu == {GPU_UUID: [], SECOND_GPU_UUID: [("token.txt", "/run/token")]}
