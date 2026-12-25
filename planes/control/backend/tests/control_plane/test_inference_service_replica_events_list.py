"""``POST /api/v1/inference-services/replica-events/list``: a replica's phase changes,
readable after the replica is removed, filtered by replica, service, node and time.

And the ingest half that makes the service filter work: an event stores the inference
service the node names, or, from a node that names none, the one the replica's desired
row names."""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.error_detail import ErrorDetailView
from control_plane.inference_service_replica_events import (
    SEARCH_DEFAULT_LIMIT,
    InferenceServiceReplicaEventView,
    SearchReplicaEventsResponse,
    replica_event_search_row,
)
from control_plane.inference_service_replica_ingest import record_inference_service_replica_event
from control_plane.replica_deploy_records import DeployedModel
from control_plane.models import ObservedInferenceServiceReplicaEventRow
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.accounts import operator
from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    add_desired_inference_service,
)
from tests.control_plane.replica_deploy_record_test_support import deploy_record
from tests.control_plane.test_mcp_endpoint import MAXIMUM_DEFAULT_ANSWER_CHARACTERS
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

STOPPING_AT = datetime(2026, 11, 9, 12, 58, 33, 475000, tzinfo=UTC)


def _event(
    event_id: str,
    *,
    inference_node_id: uuid.UUID,
    replica_id: str,
    service_id: str | None,
    phase_from: str,
    phase_to: str,
    occurred_at: datetime,
    error: dict | None = None,
    error_report_id: str | None = None,
) -> ObservedInferenceServiceReplicaEventRow:
    return ObservedInferenceServiceReplicaEventRow(
        event_id=event_id,
        inference_node_id=inference_node_id,
        inference_service_replica_id=replica_id,
        inference_service_id=service_id,
        event_sequence=1,
        desired_state_revision=53,
        spec_fingerprint="fingerprint",
        transition_id=f"transition-{event_id}",
        occurred_at=occurred_at,
        phase_from=f"INFERENCE_SERVICE_REPLICA_PHASE_{phase_from}",
        phase_to=f"INFERENCE_SERVICE_REPLICA_PHASE_{phase_to}",
        kind="phase-changed",
        error=error,
        context={},
        error_report_id=error_report_id,
        received_at=occurred_at,
    )


@pytest.fixture
async def events_api(tmp_path: Path) -> AsyncIterator[tuple[AsyncClient, uuid.UUID]]:
    engine, sessions = await create_sqlite_sessions(tmp_path / "replica-events.sqlite")
    inference_node_id = uuid.uuid4()
    other_inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    await add_connected_inference_node(sessions, other_inference_node_id, display_name="gpu-2")
    async with sessions() as session:
        session.add_all(
            [
                # A removed replica: no desired or observed row names it any more.
                _event("e-stopping", inference_node_id=inference_node_id, replica_id="replica-removed",
                       service_id="service-a", phase_from="READY", phase_to="STOPPING",
                       occurred_at=STOPPING_AT),
                _event("e-stopped", inference_node_id=inference_node_id, replica_id="replica-removed",
                       service_id="service-a", phase_from="STOPPING", phase_to="STOPPED",
                       occurred_at=STOPPING_AT + timedelta(milliseconds=926)),
                _event("e-sibling", inference_node_id=inference_node_id, replica_id="replica-kept",
                       service_id="service-a", phase_from="STARTING", phase_to="READY",
                       occurred_at=STOPPING_AT - timedelta(hours=1)),
                _event("e-failed", inference_node_id=other_inference_node_id,
                       replica_id="replica-other", service_id="service-b",
                       phase_from="STARTING", phase_to="FAILED",
                       occurred_at=STOPPING_AT - timedelta(minutes=5),
                       error={"code": "inference-service-replica-container-exited",
                              "message": "the engine exited with code 1", "retryable": False,
                              "context": {}},
                       error_report_id="01a1c063-9294-7c8b-8f31-5f55fd51974e"),
                deploy_record("replica-other", "replica-other-2", model="___probe___-model", service_id="service-b"),
                deploy_record("replica-other", model="___probe___-refused", action="inference-service.undeploy"),
            ]
        )
        await session.commit()

    application = FastAPI()
    from control_plane.inference_service_replica_events import router

    application.include_router(router)
    application.dependency_overrides[require_user] = lambda: operator()

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with sessions() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield client, inference_node_id
    await engine.dispose()


async def _list(client: AsyncClient, **filters) -> list[dict]:
    response = await client.post("/api/v1/inference-services/replica-events/list", json=filters)
    assert response.status_code == 200, response.text
    return response.json()["inference_service_replica_events"]


async def test_a_removed_replica_s_phase_changes_are_readable(events_api) -> None:
    client, inference_node_id = events_api
    events = await _list(client, inference_service_replica_id="replica-removed")
    assert [(event["phase_from"], event["phase_to"]) for event in events] == [
        ("INFERENCE_SERVICE_REPLICA_PHASE_STOPPING", "INFERENCE_SERVICE_REPLICA_PHASE_STOPPED"),
        ("INFERENCE_SERVICE_REPLICA_PHASE_READY", "INFERENCE_SERVICE_REPLICA_PHASE_STOPPING"),
    ]
    assert events[1]["occurred_at"].startswith("2026-11-09T12:58:33.475")
    assert events[1]["inference_node_id"] == str(inference_node_id)
    assert events[1]["inference_service_id"] == "service-a"
    assert events[1]["desired_state_revision"] == 53


async def test_a_service_s_events_include_its_removed_replicas(events_api) -> None:
    client, _ = events_api
    events = await _list(client, inference_service_id="service-a")
    assert {event["event_id"] for event in events} == {"e-stopping", "e-stopped", "e-sibling"}


async def test_the_window_and_the_node_narrow_the_answer(events_api) -> None:
    client, inference_node_id = events_api
    events = await _list(
        client,
        inference_node_id=str(inference_node_id),
        occurred_after=(STOPPING_AT - timedelta(seconds=1)).isoformat(),
        occurred_before=(STOPPING_AT + timedelta(seconds=1)).isoformat(),
    )
    assert [event["event_id"] for event in events] == ["e-stopped", "e-stopping"]


async def test_a_failure_carries_its_reason_and_its_error_report(events_api) -> None:
    client, _ = events_api
    (event,) = await _list(client, inference_service_id="service-b")
    assert event["error"]["message"] == "the engine exited with code 1"
    assert event["error_report_id"] == "01a1c063-9294-7c8b-8f31-5f55fd51974e"


async def test_the_page_size_bounds_the_answer_newest_first(events_api) -> None:
    client, _ = events_api
    (event,) = await _list(client, page_size=1)
    assert event["event_id"] == "e-stopped"


async def test_paging_skips_no_event_that_shares_its_moment(tmp_path: Path) -> None:
    """Three events at one moment, read one per page: the cursor's event id keeps the
    rest of the moment for the next page."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "paging.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        session.add_all(
            [
                _event(event_id, inference_node_id=inference_node_id, replica_id="replica-a",
                       service_id="service-a", phase_from="READY", phase_to="STOPPING",
                       occurred_at=STOPPING_AT)
                for event_id in ("e-a", "e-b", "e-c")
            ]
        )
        await session.commit()
    application = FastAPI()
    from control_plane.inference_service_replica_events import router

    application.include_router(router)
    application.dependency_overrides[require_user] = lambda: operator()

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with sessions() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    seen: list[str] = []
    cursor: dict = {}
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        for _page in range(4):
            page = await _list(client, page_size=1, **cursor)
            if not page:
                break
            seen.append(page[0]["event_id"])
            cursor = {
                "occurred_before": page[0]["occurred_at"],
                "before_event_id": page[0]["event_id"],
            }
    assert seen == ["e-a", "e-b", "e-c"]
    await engine.dispose()


async def _search(client: AsyncClient, **arguments) -> dict:
    response = await client.post("/api/v1/inference-services/replica-events/search", json=arguments)
    assert response.status_code == 200, response.text
    return response.json()


async def test_the_search_pages_the_events_the_list_answers(events_api) -> None:
    client, inference_node_id = events_api
    for filters in (
        {},
        {"inference_service_id": "service-a"},
        {"inference_service_replica_id": "replica-removed"},
        {"inference_node_id": str(inference_node_id)},
        {"occurred_after": (STOPPING_AT - timedelta(minutes=30)).isoformat()},
        {"occurred_before": STOPPING_AT.isoformat()},
    ):
        listed = await _list(client, **filters)
        walked: list[dict] = []
        cursor = None
        while True:
            page = await _search(client, **filters, limit=1, cursor=cursor)
            assert page["total"] == len(listed), filters
            walked += page["replica_events"]
            cursor = page["next_cursor"]
            if cursor is None:
                break
        for row, event in zip(walked, listed, strict=True):
            error = event["error"] or {"code": None, "message": None}
            named = row["inference_service_replica_id"] == "replica-other"
            assert row.pop("routing_model_id") == ("___probe___-model" if named else None)
            assert (row.pop("deploy_profile_path") is not None) == named
            assert row.pop("error_code") == error["code"]
            assert row.pop("error_message") == error["message"]
            assert row == {name: event[name] for name in row}


async def test_the_search_finds_the_events_of_a_model(events_api) -> None:
    client, _ = events_api
    found = await _search(client, query="MODEL hardware")
    assert [row["inference_service_id"] for row in found["replica_events"]] == ["service-b"]
    assert (await _search(client, query="model nothing"))["total"] == 0


async def test_the_search_finds_failures_by_phase(events_api) -> None:
    client, _ = events_api
    for phase in ("FAILED", "failed", "INFERENCE_SERVICE_REPLICA_PHASE_FAILED"):
        found = await _search(client, phase_to=phase)
        [row] = found["replica_events"]
        assert row["inference_service_replica_id"] == "replica-other"
        assert row["routing_model_id"] == "___probe___-model"
        assert row["deploy_profile_path"] == "___probe___-hardware/___probe___-model"
    url = "/api/v1/inference-services/replica-events/search"
    unknown = await client.post(url, json={"phase_to": "___probe___"})
    assert unknown.status_code == 422 and "DRAINING_VRAM" in unknown.json()["detail"]
    lost = await client.post(url, json={"cursor": "___probe___"})
    assert lost.status_code == 422 and "names no replica event" in lost.json()["detail"]


def test_the_search_s_default_answer_stays_short_with_heavy_events() -> None:
    """Every row a failure with a long message and the engine's log beside it."""
    event = InferenceServiceReplicaEventView(
        event_id=str(uuid.uuid4()),
        occurred_at=STOPPING_AT,
        inference_node_id=str(uuid.uuid4()),
        inference_service_id=str(uuid.uuid4()),
        inference_service_replica_id=str(uuid.uuid4()),
        kind="cancelled-by-newer-revision",
        phase_from="INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING",
        phase_to="INFERENCE_SERVICE_REPLICA_PHASE_FAILED",
        error=ErrorDetailView(
            code="inference-service-replica-engine-log-declared-failure",
            message="m" * 5000, retryable=False, context={"log_output": "l" * 10_000},
        ),
        error_report_id=str(uuid.uuid4()),
        desired_state_revision=53,
        transition_id=str(uuid.uuid4()),
    )
    model = DeployedModel(routing_model_id="m" * 60, deploy_profile_path="p" * 100)
    answer = SearchReplicaEventsResponse(
        replica_events=[replica_event_search_row(event, model)] * SEARCH_DEFAULT_LIMIT,
        total=5000,
        next_cursor=event.event_id,
    )
    assert len(answer.model_dump_json()) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS


async def test_an_unknown_filter_is_refused_with_its_name(events_api) -> None:
    client, _ = events_api
    response = await client.post(
        "/api/v1/inference-services/replica-events/list", json={"replica_id": "replica-removed"}
    )
    assert response.status_code == 422
    assert "replica_id" in response.text


def _wire_event(event_id: str, replica_id: str, inference_service_id: str = "") -> pb.InferenceServiceReplicaEvent:
    event = pb.InferenceServiceReplicaEvent(
        event_id=event_id,
        inference_service_replica_id=replica_id,
        inference_service_id=inference_service_id,
        desired_state_revision=1,
        spec_fingerprint="a" * 64,
        transition_id="transition",
        phase_from=pb.INFERENCE_SERVICE_REPLICA_PHASE_READY,
        phase_to=pb.INFERENCE_SERVICE_REPLICA_PHASE_STOPPING,
        kind="phase-changed",
        event_sequence=1,
    )
    event.occurred_at.FromDatetime(STOPPING_AT)
    return event


async def test_an_event_stores_the_service_the_node_names_or_its_desired_row_names(
    tmp_path: Path,
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "ingest.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        service, replica = await add_desired_inference_service(session, inference_node_id, gpu_uuid=None)
        await session.commit()
    async with sessions() as session:
        # A current node names the service itself.
        await record_inference_service_replica_event(
            session, inference_node_id, _wire_event("named", "replica-x", "service-named"), STOPPING_AT
        )
        # A node of an earlier release names none: the replica's desired row answers.
        await record_inference_service_replica_event(
            session, inference_node_id, _wire_event("looked-up", replica.inference_service_replica_id), STOPPING_AT
        )
        # Neither: the column stays NULL, never a guessed value.
        await record_inference_service_replica_event(
            session, inference_node_id, _wire_event("unknown", "replica-gone"), STOPPING_AT
        )
        await session.commit()
        stored = dict(
            (
                await session.execute(
                    select(
                        ObservedInferenceServiceReplicaEventRow.event_id,
                        ObservedInferenceServiceReplicaEventRow.inference_service_id,
                    )
                )
            ).all()
        )
    assert stored == {
        "named": "service-named",
        "looked-up": service.inference_service_id,
        "unknown": None,
    }
    await engine.dispose()
