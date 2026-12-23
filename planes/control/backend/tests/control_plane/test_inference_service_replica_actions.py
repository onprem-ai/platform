"""Undeploy, restart and retry act on the replicas they name, and on no other.

Pinned here: one replica of several leaves without its service, several replicas (also of
several services) go in one call, the last replica takes its service with it, and an id
that cannot be acted on refuses the whole call.
"""

import json
import uuid
from unittest.mock import AsyncMock

import pytest
from sqlalchemy import select
from starlette.requests import Request

from control_plane import inference_services
from control_plane.audit_refusals import AUDIT_ACTION_KEY, _routing_model_of, _targets_and_node, audit_ids_of
from control_plane.desired_state import DesiredStateBuilder
from control_plane.models import (
    ControlPlaneAuditLogRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
)
from tests.control_plane.test_inference_services_api import (
    ServicesHarness,
    _give_eight_gpus,
    _node_confirms_the_stops,
    _on,
    api,  # noqa: F401 -- the fixture
)

REPLICAS = "/api/v1/inference-services/replicas"


def _ids(service: dict) -> list[str]:
    return [replica["inference_service_replica_id"] for replica in service["replicas"]]


async def _act(api: ServicesHarness, command: str, *replica_ids: str):  # noqa: F811
    return await api.client.post(
        f"{REPLICAS}/{command}", json={"inference_service_replica_ids": list(replica_ids)}
    )


async def _deployed_on(api: ServicesHarness, *gpu_uuids: str) -> dict:  # noqa: F811
    await _give_eight_gpus(api, api.inference_node_id)
    service, _ = await api.deployed(replicas=[_on(api, gpu_uuid) for gpu_uuid in gpu_uuids])
    api.service.push_desired_state.reset_mock()
    return service


async def _wanted_ids(api: ServicesHarness) -> set[str]:  # noqa: F811
    """The replicas the inference node is told to run."""
    state = await DesiredStateBuilder(api.sessions).build(api.inference_node_id)
    return {spec.inference_service_replica_id for spec in state.inference_service_replicas}


async def _audit_records(api: ServicesHarness, action: str) -> list[ControlPlaneAuditLogRow]:  # noqa: F811
    async with api.sessions() as session:
        return list(
            (
                await session.scalars(
                    select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == action)
                )
            ).all()
        )


@pytest.fixture
def operator_actions(monkeypatch: pytest.MonkeyPatch) -> AsyncMock:
    """The planned maintenance samples the commands write: (request, action, model)."""
    recorded = AsyncMock()
    monkeypatch.setattr(inference_services, "record_operator_action", recorded)
    return recorded


async def test_undeploying_one_of_four_replicas_keeps_the_other_three(
    api: ServicesHarness,  # noqa: F811
    operator_actions: AsyncMock,
) -> None:
    service = await _deployed_on(api, "GPU-0", "GPU-1", "GPU-2", "GPU-3")
    first, *others = _ids(service)
    operator_actions.reset_mock()

    response = await _act(api, "undeploy", first)

    assert response.status_code == 202, response.text
    body = response.json()
    assert body["removed_inference_service_replica_ids"] == [first]
    assert body["undeployed_inference_service_ids"] == []
    (row,) = body["inference_services"]
    stages = {
        replica["inference_service_replica_id"]: replica["deploy_stage"]
        for replica in row["replicas"]
    }
    assert set(stages) == {first, *others}
    assert [replica_id for replica_id, stage in stages.items() if stage == "STOPPING"] == [first]
    assert await _wanted_ids(api) == set(others)
    api.service.push_desired_state.assert_awaited_once()
    # The model still answers: an outage in the next minutes is a real one.
    operator_actions.assert_not_awaited()
    assert await _audit_records(api, "inference-service.undeploy") == []
    (record,) = await _audit_records(api, "inference-service-replica.undeploy")
    assert {"kind": "inference-service-replica", "id": first} in record.targets
    assert record.inference_node_id == api.inference_node_id
    assert record.routing_model_id == service["routing_model_id"]


async def test_undeploying_several_replicas_of_several_services_in_one_call(
    api: ServicesHarness,  # noqa: F811
    operator_actions: AsyncMock,
) -> None:
    kept = await _deployed_on(api, "GPU-0", "GPU-1", "GPU-2")
    gone, _ = await api.deployed(gpu_uuids=["GPU-3"], deploy_profile_path="rtx6k/converted")
    api.service.push_desired_state.reset_mock()
    operator_actions.reset_mock()
    named = [*_ids(kept)[:2], *_ids(gone)]

    response = await _act(api, "undeploy", *named)

    assert response.status_code == 202, response.text
    body = response.json()
    assert set(body["removed_inference_service_replica_ids"]) == set(named)
    assert body["undeployed_inference_service_ids"] == [gone["inference_service_id"]]
    assert await _wanted_ids(api) == {_ids(kept)[2]}
    # One desired state change for the node, whatever the number of replicas.
    api.service.push_desired_state.assert_awaited_once()
    assert [call.args[1:] for call in operator_actions.await_args_list] == [
        ("undeploy", gone["routing_model_id"])
    ]
    assert len(await _audit_records(api, "inference-service-replica.undeploy")) == 2
    (service_record,) = await _audit_records(api, "inference-service.undeploy")
    assert service_record.trigger["route"] == f"{REPLICAS}/undeploy"

    await _node_confirms_the_stops(api)
    async with api.sessions() as session:
        services = (await session.scalars(select(DesiredInferenceServiceRow))).all()
    assert [row.inference_service_id for row in services] == [kept["inference_service_id"]]


async def test_undeploying_a_replica_being_removed_changes_nothing(
    api: ServicesHarness,  # noqa: F811
) -> None:
    service = await _deployed_on(api, "GPU-0", "GPU-1")
    first, second = _ids(service)
    await _act(api, "undeploy", first)
    api.service.push_desired_state.reset_mock()

    again = await _act(api, "undeploy", first)

    assert again.status_code == 202, again.text
    assert again.json()["removed_inference_service_replica_ids"] == []
    api.service.push_desired_state.assert_not_awaited()
    assert len(await _audit_records(api, "inference-service-replica.undeploy")) == 1

    # The one still wanted is the last: its service goes with it.
    last = await _act(api, "undeploy", first, second)
    assert last.json()["removed_inference_service_replica_ids"] == [second]
    assert last.json()["undeployed_inference_service_ids"] == [service["inference_service_id"]]


async def test_restarting_two_of_three_replicas_leaves_the_third_alone(
    api: ServicesHarness,  # noqa: F811
    operator_actions: AsyncMock,
) -> None:
    service = await _deployed_on(api, "GPU-0", "GPU-1", "GPU-2")
    first, second, third = _ids(service)
    operator_actions.reset_mock()

    # An id named twice is one replica.
    response = await _act(api, "restart", first, second, first)

    assert response.status_code == 202, response.text
    (row,) = response.json()["inference_services"]
    assert row["inference_service_id"] == service["inference_service_id"]
    async with api.sessions() as session:
        stamps = {
            replica.inference_service_replica_id: replica.restarted_at
            for replica in (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
        }
    assert stamps[first] is not None and stamps[second] is not None
    assert stamps[third] is None
    api.service.push_desired_state.assert_awaited_once()
    assert [call.args[1:] for call in operator_actions.await_args_list] == [
        ("restart", service["routing_model_id"])
    ]
    records = await _audit_records(api, "inference-service-replica.restart")
    restarted = {
        target["id"]
        for record in records
        for target in record.targets
        if target["kind"] == "inference-service-replica"
    }
    assert len(records) == 2
    assert restarted == {first, second}


async def test_retrying_several_replicas_asks_their_inference_node_once(
    api: ServicesHarness,  # noqa: F811
) -> None:
    service = await _deployed_on(api, "GPU-0", "GPU-1")
    response = await _act(api, "retry", *_ids(service))
    assert response.status_code == 202, response.text
    api.service.push_desired_state.assert_awaited_once()
    assert api.service.push_desired_state.await_args.kwargs["force_new_revision"] is True


@pytest.mark.parametrize("command", ["undeploy", "restart", "retry"])
async def test_an_unknown_replica_refuses_the_whole_call(
    api: ServicesHarness,  # noqa: F811
    command: str,
) -> None:
    service = await _deployed_on(api, "GPU-0", "GPU-1")
    unknown = str(uuid.uuid4())

    response = await _act(api, command, _ids(service)[0], unknown)

    assert response.status_code == 404, response.text
    assert unknown in response.json()["detail"]
    assert "Nothing was changed" in response.json()["detail"]
    assert await _wanted_ids(api) == set(_ids(service))
    async with api.sessions() as session:
        rows = (await session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
    assert all(row.restarted_at is None and row.removal_requested_at is None for row in rows)
    api.service.push_desired_state.assert_not_awaited()


@pytest.mark.parametrize("command", ["restart", "retry"])
async def test_a_replica_being_removed_refuses_restart_and_retry(
    api: ServicesHarness,  # noqa: F811
    command: str,
) -> None:
    service = await _deployed_on(api, "GPU-0", "GPU-1")
    removed, running = _ids(service)
    await _act(api, "undeploy", removed)

    response = await _act(api, command, removed, running)

    assert response.status_code == 409, response.text
    detail = response.json()["detail"]
    assert removed in detail and running not in detail
    async with api.sessions() as session:
        assert (await session.get(DesiredInferenceServiceReplicaRow, running)).restarted_at is None


@pytest.mark.parametrize("command", ["undeploy", "restart", "retry"])
async def test_naming_no_replica_is_refused(api: ServicesHarness, command: str) -> None:  # noqa: F811
    assert (await _act(api, command)).status_code == 422


async def test_a_refused_call_is_audited_with_every_replica_it_named(
    api: ServicesHarness,  # noqa: F811
) -> None:
    first_service = await _deployed_on(api, "GPU-0", "GPU-1")
    other_service, _ = await api.deployed(gpu_uuids=["GPU-2"], deploy_profile_path="rtx6k/converted")
    body = json.dumps({"inference_service_replica_ids": _ids(first_service)}).encode()
    ids = audit_ids_of(Request({"type": "http", "path_params": {}}), body)
    targets, _node = _targets_and_node(ids)
    assert [(target.kind, target.id) for target in targets] == [
        ("inference-service-replica", replica_id) for replica_id in _ids(first_service)
    ]
    async with api.sessions() as session:
        assert await _routing_model_of(session, ids) == first_service["routing_model_id"]
        # Replicas of two models: the record names no single model rather than one of them.
        both = {"inference_service_replica_id": [*_ids(first_service), *_ids(other_service)]}
        assert await _routing_model_of(session, both) is None


def test_the_undeploy_route_declares_its_audit_action() -> None:
    [route] = [
        route
        for route in inference_services.router.routes
        if getattr(route, "path", "").endswith("/replicas/undeploy")
    ]
    assert (route.openapi_extra or {}).get(AUDIT_ACTION_KEY) == "inference-service-replica.undeploy"
