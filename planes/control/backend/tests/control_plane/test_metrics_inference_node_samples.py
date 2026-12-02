"""Whether an inference node's metrics arrive: the newest sample time per metric family.

The VictoriaMetrics answer is canned and mounted on the application's state, the access
path the route takes; failures are raised the way the real client raises them. The
answer is bounded and every family the node never wrote is None, never a placeholder.
"""

import json
import re
import uuid
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

import httpx
import pytest
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy.ext.asyncio import AsyncSession

import control_plane.database as database_module
from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.metrics_inference_node_samples import (
    INFERENCE_NODE_METRIC_FAMILIES,
    UNLISTED_METRIC_FAMILY_LIMIT,
    latest_sample_times_query,
    router,
)
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import operator
from tests.control_plane.test_mcp_endpoint import (  # noqa: F401 -- the fixture by name
    _create_control_plane_api_key,
    _mcp_client,
    _text_of,
    harness,
)

ROUTE = "/api/v1/time-series/inference-nodes/list-latest-sample-times"

TELEMETRY_SOURCES = [
    Path(__file__).resolve().parents[5]
    / "planes"
    / "inference"
    / "lifecycle-manager"
    / "internal"
    / "telemetry"
    / name
    for name in ("prometheus.go", "container_series.go")
]


class FakeVictoriaMetrics:
    """The query pool's instant query with a canned answer, recording each query."""

    def __init__(self, result: list[dict[str, Any]] | None = None, error: Exception | None = None):
        self.result = result or []
        self.error = error
        self.queries_seen: list[str] = []

    async def instant_query(
        self, query: str, *, at: datetime | None = None, timeout: float = 10.0
    ) -> list[dict[str, Any]]:
        self.queries_seen.append(query)
        if self.error is not None:
            raise self.error
        return self.result


def _sample(metric_family: str, moment: datetime) -> dict[str, Any]:
    return {"metric": {"__name__": metric_family}, "value": [moment.timestamp(), str(moment.timestamp())]}


@pytest.fixture
async def samples_api(tmp_path: Path):
    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "samples.sqlite")
    application = FastAPI()
    application.include_router(router)

    async def override_session() -> AsyncSession:
        async with session_factory() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: operator()
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield client, application, session_factory
    await database_engine.dispose()


def test_the_vocabulary_is_every_family_the_node_writes() -> None:
    """A family the node adds must be named here, or the read would list it as unknown."""
    written: set[str] = set()
    for source in TELEMETRY_SOURCES:
        written |= set(re.findall(r'"(onprem_ai_[a-z_]+)"', source.read_text(encoding="utf-8")))
    assert written == set(INFERENCE_NODE_METRIC_FAMILIES)


def test_the_query_selects_the_node_and_keeps_family_names() -> None:
    inference_node_id = uuid.UUID("2c690b4d-fa27-4e1e-b88f-685c6955f6dd")
    query = latest_sample_times_query(inference_node_id)
    assert f'inference_node_id="{inference_node_id}"' in query
    assert query.startswith("max by (__name__) (tlast_over_time(")
    assert "keep_metric_names" in query


async def test_each_family_answers_its_newest_sample_or_none(samples_api) -> None:
    client, application, sessions = samples_api
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    moment = datetime(2026, 10, 7, 10, 3, 49, tzinfo=UTC)
    fake = FakeVictoriaMetrics(
        [
            _sample("onprem_ai_inference_node_cpu_utilization_percent", moment),
            _sample("onprem_ai_future_family", moment),
        ]
    )
    application.state.victoria_metrics_queries = fake

    response = await client.get(ROUTE, params={"inference_node_id": str(inference_node_id)})

    assert response.status_code == 200, response.text
    body = response.json()
    assert body["inference_node_id"] == str(inference_node_id)
    assert body["lookback_days"] == 30
    assert body["unlisted_metric_families_omitted"] == 0
    by_family = {entry["metric_family"]: entry for entry in body["metric_families"]}
    # Bounded: the vocabulary once each, plus the one unlisted family.
    assert len(body["metric_families"]) == len(INFERENCE_NODE_METRIC_FAMILIES) + 1
    assert datetime.fromisoformat(
        by_family["onprem_ai_inference_node_cpu_utilization_percent"]["latest_sample_at"]
    ) == moment
    # Never written: None, never a placeholder time.
    assert by_family["onprem_ai_gpu_temperature_celsius"]["latest_sample_at"] is None
    assert by_family["onprem_ai_gpu_temperature_celsius"]["listed_in_metrics_contract"] is True
    assert by_family["onprem_ai_future_family"]["listed_in_metrics_contract"] is False
    assert fake.queries_seen == [latest_sample_times_query(inference_node_id)]


async def test_unlisted_families_are_capped_and_counted(samples_api) -> None:
    client, application, sessions = samples_api
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    moment = datetime(2026, 10, 7, 10, tzinfo=UTC)
    extra = UNLISTED_METRIC_FAMILY_LIMIT + 5
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        [_sample(f"onprem_ai_probe_family_{index:04d}", moment) for index in range(extra)]
    )

    body = (await client.get(ROUTE, params={"inference_node_id": str(inference_node_id)})).json()

    assert len(body["metric_families"]) == (
        len(INFERENCE_NODE_METRIC_FAMILIES) + UNLISTED_METRIC_FAMILY_LIMIT
    )
    assert body["unlisted_metric_families_omitted"] == 5


async def test_an_unknown_node_is_refused_naming_where_ids_come_from(samples_api) -> None:
    client, application, _sessions = samples_api
    fake = FakeVictoriaMetrics()
    application.state.victoria_metrics_queries = fake
    unknown = uuid.uuid4()

    response = await client.get(ROUTE, params={"inference_node_id": str(unknown)})

    assert response.status_code == 404
    assert str(unknown) in response.json()["detail"]
    assert "/api/v1/inference-nodes/list" in response.json()["detail"]
    assert fake.queries_seen == []


async def test_no_metrics_database_is_a_503(samples_api) -> None:
    client, _application, sessions = samples_api
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)

    response = await client.get(ROUTE, params={"inference_node_id": str(inference_node_id)})

    assert response.status_code == 503
    assert "VICTORIA_METRICS_QUERY_URL" in response.json()["detail"]


@pytest.mark.parametrize(
    "error",
    [
        RuntimeError("VictoriaMetrics answered HTTP 422 to 'q': unsupported rollup"),
        httpx.ConnectError("connection refused by victoria-metrics:8428"),
    ],
)
async def test_an_unreadable_store_is_a_502_with_its_reason(samples_api, error) -> None:
    client, application, sessions = samples_api
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(error=error)

    response = await client.get(ROUTE, params={"inference_node_id": str(inference_node_id)})

    assert response.status_code == 502
    assert str(error) in response.json()["detail"]


async def test_a_malformed_store_answer_is_a_502_naming_it(samples_api) -> None:
    client, application, sessions = samples_api
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        [{"metric": {"__name__": "onprem_ai_gpu_temperature_celsius"}, "value": [1, "not-a-time"]}]
    )

    response = await client.get(ROUTE, params={"inference_node_id": str(inference_node_id)})

    assert response.status_code == 502
    assert "not-a-time" in response.json()["detail"]
    assert "onprem_ai_gpu_temperature_celsius" in response.json()["detail"]


async def test_mcp_offers_the_read_and_answers_what_the_route_answers(  # noqa: F811
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    main, browser = harness
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(database_module.session_factory, inference_node_id)
    moment = datetime(2026, 10, 7, 10, tzinfo=UTC)
    monkeypatch.setattr(
        main.fastapi_app.state,
        "victoria_metrics_queries",
        FakeVictoriaMetrics([_sample("onprem_ai_gpu_power_usage_watts", moment)]),
        raising=False,
    )
    control_plane_api_key = await _create_control_plane_api_key(main)
    direct = await browser.get(ROUTE, params={"inference_node_id": str(inference_node_id)})
    assert direct.status_code == status.HTTP_200_OK, direct.text

    async with _mcp_client(main, control_plane_api_key) as client:
        described = await client.call_tool(
            "describe_operation",
            {"area": "time_series", "operation": "inference_nodes_list_latest_sample_times"},
        )
        result = await client.call_tool(
            "time_series_read",
            {
                "operation": "inference_nodes_list_latest_sample_times",
                "arguments": {"inference_node_id": str(inference_node_id)},
            },
        )

    assert not described.is_error, _text_of(described)
    assert json.loads(_text_of(described))["only_reads"] is True
    assert not result.is_error, _text_of(result)
    answered = json.loads(_text_of(result))
    assert answered == direct.json()
    by_family = {entry["metric_family"]: entry for entry in answered["metric_families"]}
    assert by_family["onprem_ai_gpu_power_usage_watts"]["latest_sample_at"] is not None
    assert by_family["onprem_ai_gpu_temperature_celsius"]["latest_sample_at"] is None
