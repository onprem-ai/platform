"""The wait-for-change reads (issue #82): one call answers when a state changed or the
wait ended, and says in one field whether to wait on, go on or act."""

import uuid
from datetime import UTC, datetime, timedelta

import pytest
from fastapi import HTTPException

from control_plane import catalog_sources, inference_services, model_weights
from control_plane.model_artifact_states import ModelArtifactDisplayState
from control_plane.models import ModelCatalogRow
from control_plane.wait_for_change import StateNow, WaitedState, wait_for_change
from tests.control_plane.catalog_test_support import TEST_MODEL_CATALOG_ID
from tests.control_plane.test_inference_services_api import (  # noqa: F401 (the fixture)
    ServicesHarness,
    _node_confirms_the_stops,
    api,
)
from tests.control_plane.test_replica_benchmark_ocr_start import (  # noqa: F401 (the fixture)
    REPLICA_ID,
    StartHarness,
    harness,
)

pytestmark = pytest.mark.asyncio

SERVICES = "/api/v1/inference-services"


def _reads(*states: StateNow | Exception):
    """A reader that answers these states in turn, the last one for ever."""
    left = list(states)

    async def read() -> StateNow:
        answer = left.pop(0) if len(left) > 1 else left[0]
        if isinstance(answer, Exception):
            raise answer
        return answer

    return read


RUNNING = StateNow(progress="running", state="PREPARING", detail=None)
STARTING = StateNow(progress="running", state="STARTING", detail=None)
SERVING = StateNow(progress="finished", state="SERVING", detail=None)


async def _wait(read, known: str | None, seconds: float = 60) -> WaitedState:
    return await wait_for_change(read, known, seconds, poll_seconds=0)


async def test_it_answers_at_the_change_and_at_once_for_a_state_the_caller_does_not_know() -> None:
    changed = await _wait(_reads(RUNNING, RUNNING, STARTING), "PREPARING")
    assert (changed.state, changed.changed, changed.progress) == ("STARTING", True, "running")
    missed = await _wait(_reads(SERVING), "PREPARING")
    assert (missed.state, missed.changed, missed.progress) == ("SERVING", True, "finished")


async def test_the_first_call_answers_at_once_when_nothing_runs_and_else_at_the_change() -> None:
    settled = await _wait(_reads(SERVING), None)
    assert (settled.state, settled.changed) == ("SERVING", False)
    followed = await _wait(_reads(RUNNING, RUNNING, SERVING), None)
    assert (followed.state, followed.changed) == ("SERVING", True)


async def test_the_end_of_the_wait_answers_the_state_as_it_still_is() -> None:
    still = await _wait(_reads(RUNNING), "PREPARING", seconds=0)
    assert (still.state, still.changed, still.progress) == ("PREPARING", False, "running")


async def test_what_the_read_refuses_is_the_answer() -> None:
    with pytest.raises(HTTPException):
        await _wait(_reads(RUNNING, HTTPException(status_code=409)), "PREPARING")


async def test_a_replica_is_followed_by_its_stage_and_its_removal_is_an_end(
    api: ServicesHarness, monkeypatch: pytest.MonkeyPatch  # noqa: F811
) -> None:
    monkeypatch.setattr(inference_services, "_REPLICA_WAIT_POLL_SECONDS", 0.0)
    view, _warnings = await api.deployed()
    replica_id = view["replicas"][0]["inference_service_replica_id"]
    path = f"{SERVICES}/replicas/wait-for-change"

    async def wait(**body):
        return await api.client.post(path, json={"inference_service_replica_id": replica_id, **body})

    preparing = (await wait(wait_seconds=0)).json()
    assert (preparing["state"], preparing["progress"], preparing["changed"]) == ("PREPARING", "running", False)
    assert preparing["detail"]

    undeployed = await api.client.post(
        f"{SERVICES}/undeploy", json={"inference_service_id": view["inference_service_id"]}
    )
    assert undeployed.status_code == 204, undeployed.text
    stopping = (await wait(known_state="PREPARING", wait_seconds=0)).json()
    assert (stopping["state"], stopping["progress"], stopping["changed"]) == ("STOPPING", "running", True)
    await _node_confirms_the_stops(api)
    gone = (await wait(known_state="STOPPING")).json()
    assert (gone["state"], gone["progress"], gone["changed"]) == ("REMOVED", "finished", True)
    unknown = await wait(known_state="PREPARING")
    assert unknown.status_code == 404
    assert "is not deployed" in unknown.json()["detail"]


async def test_a_wait_longer_than_the_limit_is_refused(api: ServicesHarness) -> None:  # noqa: F811
    refused = await api.client.post(
        f"{SERVICES}/replicas/wait-for-change",
        json={"inference_service_replica_id": "x", "wait_seconds": 121},
    )
    assert refused.status_code == 422


async def test_the_downloads_of_a_node_are_one_state(
    api: ServicesHarness, monkeypatch: pytest.MonkeyPatch  # noqa: F811
) -> None:
    monkeypatch.setattr(model_weights, "_DOWNLOADS_WAIT_POLL_SECONDS", 0.0)
    await api.deployed()
    path = "/api/v1/inference-nodes/model-artifacts/wait-for-change"
    node = {"inference_node_id": str(api.inference_node_id)}
    answer = await api.client.post(path, json={**node, "wait_seconds": 0})
    assert answer.status_code == 200, answer.text
    assert answer.json()["progress"] == "running"
    assert answer.json()["state"].startswith("2 ")
    absent = await api.client.post(path, json={**node, "artifact_ids": ["___probe___"]})
    assert absent.status_code == 404 and "___probe___" in absent.json()["detail"]
    unknown = await api.client.post(path, json={"inference_node_id": str(uuid.uuid4())})
    assert unknown.status_code == 404


def _display(kind: str, **fields) -> ModelArtifactDisplayState:
    return ModelArtifactDisplayState.model_validate(
        {
            "kind": kind, "label": kind, "active": False, "latest_transfer_id": None, "error_message": None,
            "error_report_id": None, "error_dismissible": False, "size_bytes": None, "completed_bytes": None,
            "bytes_per_second": None, "eta_seconds": None, **fields,
        }
    )


async def test_downloads_finish_when_all_are_there_and_fail_when_nothing_runs_any_more() -> None:
    there = _display("downloaded")
    failed = _display("failed", error_message="HTTP 403: ___probe___", error_report_id="r-1")
    running = _display("downloading", size_bytes=100, completed_bytes=40, eta_seconds=7)
    state = model_weights._downloads_state
    assert state({"a": there}).progress == "finished"
    assert state({}).progress == "finished"
    both = state({"a": there, "b": failed})
    assert (both.progress, both.state) == ("failed", "1 downloaded, 1 failed")
    assert both.detail == "b: HTTP 403: ___probe___ (error report r-1)"
    going = state({"b": failed, "c": running})
    assert going.progress == "running"
    assert "c: 40 of 100 bytes, about 7 s left" in (going.detail or "")


async def test_a_catalogs_import_is_running_failed_or_over(
    api: ServicesHarness, monkeypatch: pytest.MonkeyPatch  # noqa: F811
) -> None:
    monkeypatch.setattr(catalog_sources, "_CATALOG_WAIT_POLL_SECONDS", 0.0)

    async def set_catalog(**fields) -> None:
        async with api.sessions() as session:
            row = await session.get(ModelCatalogRow, TEST_MODEL_CATALOG_ID)
            for name, value in fields.items():
                setattr(row, name, value)
            await session.commit()

    async def wait(**body):
        return await api.client.post(
            "/api/v1/model-catalog/catalogs/wait-for-change",
            json={"model_catalog_id": TEST_MODEL_CATALOG_ID, "wait_seconds": 0, **body},
        )

    settled = (await wait()).json()
    assert settled["progress"] == "finished" and settled["state"].startswith("no import running, at revision")
    now = datetime.now(UTC)
    await set_catalog(import_started_at=now, import_lease_expires_at=now + timedelta(minutes=5))
    running = (await wait(known_state=settled["state"])).json()
    assert (running["progress"], running["changed"]) == ("running", True)
    await set_catalog(
        import_started_at=None, import_lease_expires_at=None, last_fetch_status="failed", last_fetch_reason="___probe___"
    )
    failed = (await wait(known_state=running["state"])).json()
    assert (failed["progress"], failed["detail"], failed["changed"]) == ("failed", "___probe___", True)
    assert (await wait(model_catalog_id="0199e1a2-0000-7000-8000-00000000dead")).status_code == 404


async def test_a_running_benchmark_is_running(harness: StartHarness) -> None:  # noqa: F811
    answer = await harness.client.post(
        f"{SERVICES}/replicas/benchmark/wait-for-change",
        json={"inference_service_replica_id": REPLICA_ID, "wait_seconds": 0},
    )
    assert answer.status_code == 200, answer.text
    assert answer.json()["progress"] == "running"
    assert answer.json()["state"].startswith("running, results of 0 workloads")
