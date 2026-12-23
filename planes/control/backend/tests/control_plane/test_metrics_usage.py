"""The /usage page's reads: shape, segmentation, attribution, and failure honesty.

The VictoriaMetrics answers are canned per query text and mounted on the application's
state, which is the real access path the endpoints take; the failures are raised the
way the real client raises them, so the 502 translation is exercised end to end. The
data-fill cases place samples near "now" and assert on sums across a day's segments,
because the exact segment a "now" sample lands in is the grid's own computation -- the
test pins the values that survive it, not the clock.
"""

from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.metrics_unsuccessful_requests import router as metrics_unsuccessful_requests_router
from control_plane.metrics_usage import router as metrics_usage_router
from control_plane.models import ControlPlaneSettingsRow

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import operator


class FakeVictoriaMetrics:
    """The query pool with canned answers, recording every query it was asked."""

    def __init__(
        self,
        results_by_query: dict[str, list[dict]] | None = None,
        error: Exception | None = None,
    ) -> None:
        self.results_by_query = results_by_query or {}
        self.error = error
        self.queries_seen: list[str] = []
        self.windows_seen: list[tuple[datetime, datetime, str, bool]] = []

    async def query_range(
        self,
        query: str,
        *,
        start: datetime,
        end: datetime,
        step: str,
        timeout: float = 10.0,
        bypass_result_cache: bool = False,
    ) -> list[dict]:
        self.queries_seen.append(query)
        self.windows_seen.append((start, end, step, bypass_result_cache))
        if self.error is not None:
            raise self.error
        return self.results_by_query.get(query, [])


@pytest.fixture
async def usage_api(tmp_path: Path):
    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "usage.sqlite")

    application = FastAPI()
    application.include_router(metrics_usage_router)
    application.include_router(metrics_unsuccessful_requests_router)

    async def override_session() -> AsyncSession:
        async with session_factory() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: operator()

    async with AsyncClient(
        transport=ASGITransport(app=application),
        base_url="http://test",
    ) as client:
        yield client, application, session_factory

    await database_engine.dispose()


def _series(metric: dict[str, str], samples: list[tuple[datetime, float]]) -> dict:
    """One range-query series: a label set and (timestamp, value) samples."""
    return {
        "metric": metric,
        "values": [[moment.timestamp(), str(value)] for moment, value in samples],
    }


def _recent_samples(*values: float) -> list[tuple[datetime, float]]:
    """Samples spaced through the last hour, all inside the window any view carries."""
    now = datetime.now(UTC)
    return [(now - timedelta(minutes=index * 5), value) for index, value in enumerate(values)]


async def test_token_usage_empty_answer_carries_the_grid_shape(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics()

    response = await client.get("/api/v1/usage/gateway/token-usage", params={"days": 3})

    assert response.status_code == 200
    body = response.json()
    assert set(body) == {
        "by_model",
        "by_api_gateway_key_name",
        "by_type",
        "segment_minutes",
        "timezone",
    }
    assert body["by_model"] == []
    assert body["by_api_gateway_key_name"] == []
    # The aggregate series still carries the calendar-day segment grid: an operator
    # sees the window's shape with zero traffic, not an empty page.
    assert body["by_type"]["days"]
    assert body["segment_minutes"] == 30
    assert body["timezone"] == "UTC"


async def test_token_usage_groups_by_the_gateway_label_vocabulary(usage_api) -> None:
    client, application, _sessions = usage_api
    queries = FakeVictoriaMetrics()
    application.state.victoria_metrics_queries = queries

    await client.get("/api/v1/usage/gateway/token-usage", params={"days": 3})

    assert queries.queries_seen == [
        "sum by (routing_model_id, token_type) (increase(onprem_ai_api_gateway_tokens_total[30m]))",
        "sum by (api_gateway_key_name, token_type) (increase(onprem_ai_api_gateway_tokens_total[30m]))",
    ]


async def test_the_range_query_asks_for_the_running_segment(usage_api) -> None:
    client, application, _sessions = usage_api
    queries = FakeVictoriaMetrics()
    application.state.victoria_metrics_queries = queries
    before = datetime.now(UTC)

    await client.get("/api/v1/usage/gateway/token-usage", params={"days": 1})

    after = datetime.now(UTC)
    for start, end, step, bypass_result_cache in queries.windows_seen:
        assert step == "10m"
        # The last point is the end of the segment now falls in: in the future, on a
        # segment boundary, at most one segment away.
        assert before < end <= after + timedelta(minutes=10)
        assert end.timestamp() % 600 == 0
        assert start.timestamp() % 600 == 0
        assert bypass_result_cache is False


async def test_segment_minutes_follow_the_day_range_map(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics()

    for days, expected_segment_minutes in ((1, 10), (3, 30), (30, 360)):
        response = await client.get(
            "/api/v1/usage/gateway/token-usage", params={"days": days}
        )
        assert response.status_code == 200
        assert response.json()["segment_minutes"] == expected_segment_minutes


async def test_a_day_range_outside_the_map_is_refused(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics()

    response = await client.get("/api/v1/usage/gateway/token-usage", params={"days": 7})

    assert response.status_code == 422
    assert "days must be one of" in response.json()["detail"]


async def test_a_victoria_metrics_failure_is_a_502_with_the_reason(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        error=RuntimeError(
            "VictoriaMetrics answered HTTP 503 to 'sum by (model) (...)': no space left"
        )
    )

    response = await client.get("/api/v1/usage/gateway/token-usage", params={"days": 1})

    assert response.status_code == 502
    assert "VictoriaMetrics answered HTTP 503" in response.json()["detail"]
    assert "no space left" in response.json()["detail"]


async def test_a_control_plane_without_a_metrics_store_says_so(usage_api) -> None:
    client, application, _sessions = usage_api
    # No victoria_metrics_queries on the application state: the deployment named none.

    for path in (
        "/api/v1/usage/gateway/token-usage",
        "/api/v1/usage/gateway/passthrough-request-usage",
        "/api/v1/usage/gpu/power-usage",
        "/api/v1/usage/gateway/unsuccessful-requests-timeline",
        "/api/v1/usage/gateway/kv-cache-utilization",
        "/api/v1/usage/prefix-cache-hit-rate",
    ):
        response = await client.get(path, params={"days": 3})
        assert response.status_code == 503
        assert "VICTORIA_METRICS_QUERY_URL" in response.json()["detail"]


async def test_token_usage_fills_model_key_and_aggregate_grids(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            "sum by (routing_model_id, token_type) (increase(onprem_ai_api_gateway_tokens_total[30m]))": [
                _series(
                    {"routing_model_id": "llama-3.1-8b", "token_type": "input"},
                    _recent_samples(60, 40),
                ),
                _series(
                    {"routing_model_id": "llama-3.1-8b", "token_type": "output"},
                    _recent_samples(25),
                ),
                _series(
                    {"routing_model_id": "qwen-2.5-72b", "token_type": "input"},
                    _recent_samples(10),
                ),
            ],
            "sum by (api_gateway_key_name, token_type) (increase(onprem_ai_api_gateway_tokens_total[30m]))": [
                _series(
                    {"api_gateway_key_name": "ops-key", "token_type": "input"},
                    _recent_samples(100),
                ),
            ],
        }
    )

    response = await client.get("/api/v1/usage/gateway/token-usage", params={"days": 3})

    assert response.status_code == 200
    body = response.json()
    assert [series["routing_model_id"] for series in body["by_model"]] == [
        "llama-3.1-8b",
        "qwen-2.5-72b",
    ]
    llama = body["by_model"][0]
    assert _summed(llama, "input_tokens") == 100
    assert _summed(llama, "output_tokens") == 25
    qwen = body["by_model"][1]
    assert _summed(qwen, "input_tokens") == 10
    assert _summed(qwen, "output_tokens") == 0

    assert [series["api_gateway_key_name"] for series in body["by_api_gateway_key_name"]] == [
        "ops-key"
    ]
    assert _summed(body["by_api_gateway_key_name"][0], "input_tokens") == 100

    # The aggregate is the sum across every model and key: input 110, output 25.
    assert _summed(body["by_type"], "input_tokens") == 110
    assert _summed(body["by_type"], "output_tokens") == 25


def _summed(series: dict[str, Any], field: str) -> float:
    return sum(
        segment[field] for day in series["days"] for segment in day["segments"]
    )


async def test_the_timezone_is_the_stored_operator_setting(usage_api) -> None:
    client, _application, session_factory = usage_api
    async with session_factory() as session:
        session.add(
            ControlPlaneSettingsRow(
                singleton_key=1,
                timezone="Europe/Zurich",
                api_gateway_lan_base_url_mode="automatic",
            )
        )
        await session.commit()
    _application.state.victoria_metrics_queries = FakeVictoriaMetrics()

    response = await client.get("/api/v1/usage/gateway/token-usage", params={"days": 1})

    assert response.status_code == 200
    assert response.json()["timezone"] == "Europe/Zurich"


async def test_passthrough_request_usage_sums_status_classes_server_side(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            'sum by (routing_model_id, status_class) (increase(onprem_ai_api_gateway_requests_total'
            '{operation=~"passthrough_route|debug"}[30m]))': [
                _series(
                    {"routing_model_id": "paddleocr", "status_class": "2xx"},
                    _recent_samples(7, 3),
                ),
                _series(
                    {"routing_model_id": "paddleocr", "status_class": "5xx"},
                    _recent_samples(2),
                ),
                # A class the response does not model (a 3xx) is not surfaced.
                _series(
                    {"routing_model_id": "paddleocr", "status_class": "3xx"},
                    _recent_samples(99),
                ),
            ],
            'sum by (api_gateway_key_name, status_class) (increase(onprem_ai_api_gateway_requests_total'
            '{operation=~"passthrough_route|debug"}[30m]))': [
                _series(
                    {"api_gateway_key_name": "ops-key", "status_class": "2xx"},
                    _recent_samples(4),
                ),
            ],
        }
    )

    response = await client.get(
        "/api/v1/usage/gateway/passthrough-request-usage", params={"days": 3}
    )

    assert response.status_code == 200
    body = response.json()
    assert set(body) == {
        "by_routing_model_id",
        "by_api_gateway_key_name",
        "by_status",
        "segment_minutes",
        "timezone",
    }
    paddleocr = body["by_routing_model_id"][0]
    assert paddleocr["routing_model_id"] == "paddleocr"
    assert paddleocr["status_2xx"] == 10
    assert paddleocr["status_5xx"] == 2
    assert paddleocr["status_4xx"] == 0
    # The request count carries every status class -- the bar is total traffic -- while
    # the status totals carry the three the response models; a 3xx is real traffic that
    # belongs to no status field.
    assert _summed(paddleocr, "request_count") == 111

    key_series = body["by_api_gateway_key_name"][0]
    assert key_series["api_gateway_key_name"] == "ops-key"
    assert key_series["status_2xx"] == 4

    assert body["by_status"]["status_2xx"] == 10
    assert body["by_status"]["status_5xx"] == 2
    assert _summed(body["by_status"], "request_count") == 111


async def test_gpu_power_usage_reports_watt_hours(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            "sum(avg_over_time(onprem_ai_gpu_power_usage_watts[30m]))": [
                _series({}, _recent_samples(400.0, 200.0)),
            ],
        }
    )

    response = await client.get("/api/v1/usage/gpu/power-usage", params={"days": 3})

    assert response.status_code == 200
    body = response.json()
    assert set(body) == {"days", "segment_minutes", "timezone"}
    # Average watts in a segment times the segment's duration in hours: two 30-minute
    # segments at 400 W and 200 W are 200 Wh and 100 Wh.
    assert _summed(body, "watt_hours") == pytest.approx(300.0)


async def test_kv_cache_utilization_averages_and_skips_nameless_services(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            "avg(avg_over_time(onprem_ai_api_gateway_backend_kv_cache_utilization[30m]))": [
                _series({}, _recent_samples(0.5)),
            ],
            "avg by (routing_model_id) "
            "(avg_over_time(onprem_ai_api_gateway_backend_kv_cache_utilization[30m]))": [
                _series({"routing_model_id": "llama-3.1-8b"}, _recent_samples(0.25)),
                # A replica of a service with no routing model name: utilization is
                # real, but no model row the page draws can carry it.
                _series({"routing_model_id": ""}, _recent_samples(0.9)),
            ],
        }
    )

    response = await client.get("/api/v1/usage/gateway/kv-cache-utilization", params={"days": 3})

    assert response.status_code == 200
    body = response.json()
    assert set(body) == {"days", "by_model", "segment_minutes", "timezone"}
    assert [series["routing_model_id"] for series in body["by_model"]] == ["llama-3.1-8b"]
    assert _summed(body["by_model"][0], "utilization") > 0
    # The aggregate is the average across every replica, the nameless one included.
    assert _summed(body, "utilization") == pytest.approx(0.5)


async def test_prefix_cache_hit_rate_adds_up_tokens_never_averages_rates(usage_api) -> None:
    """A busy replica weighs more than an idle one: a model's rate is its replicas'
    cached tokens over all their prompt tokens."""
    client, application, _sessions = usage_api

    def tokens(model: str, replica: str, source: str, *counts: float) -> dict:
        return _series(
            {
                "routing_model_id": model,
                "inference_service_replica_id": replica,
                "prompt_token_source": source,
            },
            _recent_samples(*counts),
        )

    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            "sum by (routing_model_id, inference_service_replica_id, prompt_token_source) "
            "(increase(onprem_ai_inference_service_replica_engine_prompt_tokens_total[30m]))": [
                tokens("model-b", "replica-1", "cached", 500, 400),
                tokens("model-b", "replica-1", "computed", 100),
                tokens("model-b", "replica-2", "cached", 0),
                tokens("model-b", "replica-2", "computed", 1000),
                tokens("model-a", "replica-3", "cached", 0),
                tokens("model-a", "replica-3", "computed", 0),
            ],
        }
    )

    response = await client.get("/api/v1/usage/prefix-cache-hit-rate", params={"days": 3})

    assert response.status_code == 200
    assert response.json() == {
        "by_model": [
            {
                "routing_model_id": "model-a",
                "prompt_tokens": 0.0,
                "cached_prompt_tokens": 0.0,
                # No prompt in the window: no rate, never 0 %.
                "hit_rate": None,
                "by_replica": [
                    {
                        "inference_service_replica_id": "replica-3",
                        "prompt_tokens": 0.0,
                        "cached_prompt_tokens": 0.0,
                        "hit_rate": None,
                    }
                ],
            },
            {
                "routing_model_id": "model-b",
                "prompt_tokens": 2000.0,
                "cached_prompt_tokens": 900.0,
                "hit_rate": 0.45,
                "by_replica": [
                    {
                        "inference_service_replica_id": "replica-1",
                        "prompt_tokens": 1000.0,
                        "cached_prompt_tokens": 900.0,
                        "hit_rate": 0.9,
                    },
                    {
                        "inference_service_replica_id": "replica-2",
                        "prompt_tokens": 1000.0,
                        "cached_prompt_tokens": 0.0,
                        "hit_rate": 0.0,
                    },
                ],
            },
        ]
    }
