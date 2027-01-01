"""The /usage page's reads: shape, segmentation, attribution, and failure honesty.

The VictoriaMetrics answers are canned per query text and mounted on the application's
state, which is the real access path the endpoints take; the failures are raised the
way the real client raises them, so the 502 translation is exercised end to end. The
data-fill cases place samples near "now" and assert on sums across a day's segments,
because the exact segment a "now" sample lands in is the grid's own computation -- the
test pins the values that survive it, not the clock.
"""

import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any
from unittest.mock import AsyncMock

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane import socketio_server
from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.metrics_unsuccessful_requests import router as metrics_unsuccessful_requests_router
from control_plane.metrics_segment_grid import SegmentQueryWindow
from control_plane.metrics_usage import _elapsed_minutes
from control_plane.metrics_usage import router as metrics_usage_router
from control_plane.api_gateway_sparklines import (
    API_GATEWAY_CHART_WINDOWS,
    _snapshot_of,
    window_extent,
)
from control_plane.usage_agent_reads import UsageOverviewResponse, live_traffic, router as usage_agent_reads_router
from control_plane.models import ControlPlaneSettingsRow, InferenceNodeRow

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import operator
from tests.control_plane.test_mcp_endpoint import MAXIMUM_DEFAULT_ANSWER_CHARACTERS
from tests.control_plane.model_weight_test_support import (
    hardware_inventory_row,
    inference_node_row,
)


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
        latency_offset: str,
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
    application.include_router(usage_agent_reads_router)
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


LLM_OPERATIONS = 'operation!~"passthrough_route|debug"'
PASSTHROUGH_OPERATIONS = 'operation=~"passthrough_route|debug"'


def _total_requests_query(label: str, operations: str) -> str:
    return (
        f"sum by ({label}) (increase_pure("
        '{__name__=~"onprem_ai_api_gateway_(requests|rejections)_total",'
        f"{operations}}}[30m]))"
    )


def _median_in_flight_query(operations: str, window: str = "30m:15s") -> str:
    return (
        f"median_over_time((sum(onprem_ai_api_gateway_in_flight_requests{{{operations}}}) > 0)"
        f"[{window}])"
    )


def _busiest_minute_query(labels: str) -> str:
    return (
        f"max_over_time(sum by ({labels}) "
        "(increase_pure(onprem_ai_api_gateway_tokens_total[1m]))[30m:1m])"
    )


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
        "sum by (routing_model_id, token_type) (increase_pure(onprem_ai_api_gateway_tokens_total[30m]))",
        "sum by (api_gateway_key_name, token_type) (increase_pure(onprem_ai_api_gateway_tokens_total[30m]))",
        _busiest_minute_query("token_type"),
        _busiest_minute_query("routing_model_id, token_type"),
        _busiest_minute_query("api_gateway_key_name, token_type"),
        _total_requests_query("routing_model_id", LLM_OPERATIONS),
        _total_requests_query("api_gateway_key_name", LLM_OPERATIONS),
        _median_in_flight_query(LLM_OPERATIONS),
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
            "sum by (routing_model_id, token_type) (increase_pure(onprem_ai_api_gateway_tokens_total[30m]))": [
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
            "sum by (api_gateway_key_name, token_type) (increase_pure(onprem_ai_api_gateway_tokens_total[30m]))": [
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


async def test_token_usage_reports_average_and_maximum_tokens_per_second(usage_api) -> None:
    client, application, _sessions = usage_api
    # A closed segment: 36,000 tokens in 30 minutes, 6,000 of them in the busiest one.
    closed = [(datetime.now(UTC) - timedelta(hours=2), 36_000.0)]
    busiest = [(datetime.now(UTC) - timedelta(hours=2), 6_000.0)]
    llama = {"routing_model_id": "llama-3.1-8b", "token_type": "input"}
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            "sum by (routing_model_id, token_type) (increase_pure(onprem_ai_api_gateway_tokens_total[30m]))": [
                _series(llama, closed),
            ],
            _busiest_minute_query("token_type"): [_series({"token_type": "input"}, busiest)],
            _busiest_minute_query("routing_model_id, token_type"): [_series(llama, busiest)],
        }
    )

    response = await client.get("/api/v1/usage/gateway/token-usage", params={"days": 3})

    assert response.status_code == 200
    body = response.json()
    for series in (body["by_type"], body["by_model"][0]):
        assert _summed(series, "average_input_tokens_per_second") == pytest.approx(20)
        assert _summed(series, "maximum_input_tokens_per_second") == pytest.approx(100)
        assert _summed(series, "average_output_tokens_per_second") == 0
        assert _summed(series, "maximum_output_tokens_per_second") == 0


@pytest.mark.parametrize(
    ("path", "operations", "total_field", "model_field"),
    [
        ("token-usage", LLM_OPERATIONS, "by_type", "by_model"),
        (
            "passthrough-request-usage",
            PASSTHROUGH_OPERATIONS,
            "by_status",
            "by_routing_model_id",
        ),
    ],
)
async def test_usage_reports_total_requests_and_the_median_in_flight(
    usage_api, path: str, operations: str, total_field: str, model_field: str
) -> None:
    client, application, _sessions = usage_api
    model = {"routing_model_id": "llama-3.1-8b"}
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            "sum by (routing_model_id, token_type) (increase_pure(onprem_ai_api_gateway_tokens_total[30m]))": [
                _series({**model, "token_type": "input"}, _recent_samples(10)),
            ],
            "sum by (routing_model_id, status_class) (increase_pure(onprem_ai_api_gateway_requests_total"
            '{operation=~"passthrough_route|debug"}[30m]))': [
                _series({**model, "status_class": "2xx"}, _recent_samples(40)),
            ],
            _total_requests_query("routing_model_id", operations): [
                _series(model, _recent_samples(42)),
                # Refused before a deployed model was known: in the total only.
                _series({"routing_model_id": ""}, _recent_samples(3)),
            ],
            _median_in_flight_query(operations): [_series({}, _recent_samples(7))],
        }
    )

    response = await client.get(f"/api/v1/usage/gateway/{path}", params={"days": 3})

    assert response.status_code == 200
    total, by_model = response.json()[total_field], response.json()[model_field][0]
    assert _summed(total, "total_requests") == 45
    assert _summed(by_model, "total_requests") == 42

    def medians(series: dict[str, Any]) -> set[float | None]:
        return {
            segment["median_requests_in_flight_while_busy"]
            for day in series["days"]
            for segment in day["segments"]
        }

    # The segments without a request in flight have no median, never 0.
    assert medians(total) == {7, None}
    # The gateway does not record it per model.
    assert medians(by_model) == {None}


async def test_the_long_view_reads_the_requests_in_flight_once_a_minute(usage_api) -> None:
    client, application, _sessions = usage_api
    queries = FakeVictoriaMetrics()
    application.state.victoria_metrics_queries = queries

    await client.get("/api/v1/usage/gateway/token-usage", params={"days": 30})

    assert _median_in_flight_query(LLM_OPERATIONS, "360m:1m") in queries.queries_seen


def test_the_running_segment_is_averaged_over_the_minutes_elapsed() -> None:
    start = datetime(2026, 12, 23, 10, 0, tzinfo=UTC)

    def elapsed(**since_start: int) -> int:
        return _elapsed_minutes(
            SegmentQueryWindow(
                grid_start_utc=start,
                grid_end_utc=start + timedelta(**since_start),
                segment_minutes=30,
            )
        )

    assert elapsed(minutes=64, seconds=30) == 5
    assert elapsed(minutes=60) == 1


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
            'sum by (routing_model_id, status_class) (increase_pure(onprem_ai_api_gateway_requests_total'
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
            'sum by (api_gateway_key_name, status_class) (increase_pure(onprem_ai_api_gateway_requests_total'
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
    assert _summed(paddleocr, "answered_requests") == 111

    key_series = body["by_api_gateway_key_name"][0]
    assert key_series["api_gateway_key_name"] == "ops-key"
    assert key_series["status_2xx"] == 4

    assert body["by_status"]["status_2xx"] == 10
    assert body["by_status"]["status_5xx"] == 2
    assert _summed(body["by_status"], "answered_requests") == 111


GPU_POWER_QUERY = (
    'aggr_over_time(("sum_over_time", "avg_over_time", "max_over_time"), '
    "sum(avg_over_time(onprem_ai_gpu_power_usage_watts[1m]))[30m:1m])"
)


def _gpu_power_answer() -> FakeVictoriaMetrics:
    """One segment with 20 reported minutes at 300 W on average, the highest at 900 W."""
    return FakeVictoriaMetrics(
        {
            GPU_POWER_QUERY: [
                _series({"rollup": "sum_over_time"}, _recent_samples(6000.0)),
                _series({"rollup": "avg_over_time"}, _recent_samples(300.0)),
                _series({"rollup": "max_over_time"}, _recent_samples(900.0)),
            ],
        }
    )


def _measured_segment(body: dict[str, Any]) -> dict[str, Any]:
    [segment] = [
        segment
        for day in body["days"]
        for segment in day["segments"]
        if segment["average_watts"] is not None
    ]
    return segment


async def test_gpu_power_usage_reports_energy_and_draw(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = _gpu_power_answer()

    response = await client.get("/api/v1/usage/gpu/power-usage", params={"days": 3})

    assert response.status_code == 200
    body = response.json()
    assert set(body) == {"days", "gpu_power_limit_watts", "segment_minutes", "timezone"}
    # Only the 20 reported minutes count: 20 minutes at 300 W are 100 Wh, not 150 Wh.
    assert _measured_segment(body) == {
        "watt_hours": pytest.approx(100.0),
        "average_watts": 300.0,
        "maximum_watts": 900.0,
        # No GPU's limit is known, so there is no percentage to show.
        "average_percent_of_power_limit": None,
        "maximum_percent_of_power_limit": None,
    }
    assert body["gpu_power_limit_watts"] is None


def _node_with_gpus(
    *power_limits_default_watts: float | None,
    inference_node_id: uuid.UUID | None = None,
    administrative_state: str = "active",
) -> InferenceNodeRow:
    """A node with one GPU per limit, and a partition of the first GPU, which draws from
    that GPU's limit and has none of its own."""
    inventory = hardware_inventory_row(gpu_uuid="GPU-0", capacity_bytes=96 * 1024**3)
    first = inventory["compute_devices"][0]
    devices = [
        {**first, "compute_device_id": f"gpu-{index}", "power_limit_default_watts": watts}
        for index, watts in enumerate(power_limits_default_watts)
    ]
    devices.append(
        {**first, "compute_device_id": "mig-0", "parent_compute_device_id": "gpu-0"}
    )
    row = inference_node_row(
        inference_node_id or uuid.uuid4(), administrative_state=administrative_state
    )
    row.hardware_inventory = {**inventory, "compute_devices": devices}
    return row


class FakeTelemetryCache:
    def __init__(self, samples: list[dict] | None = None, error: Exception | None = None) -> None:
        self._samples = samples or []
        self._error = error

    async def read_all_latest_telemetry(self) -> list[dict]:
        if self._error is not None:
            raise self._error
        return self._samples


@pytest.mark.parametrize(
    ("telemetry", "expected_limit"),
    [
        # The limit the driver enforces now wins over the one the GPU starts with.
        ("enforced", 1000.0),
        ("absent", 1200.0),
        ("redis-down", 1200.0),
    ],
)
async def test_gpu_power_percentages_are_of_the_power_limit(
    usage_api, telemetry: str, expected_limit: float
) -> None:
    client, application, sessions = usage_api
    application.state.victoria_metrics_queries = _gpu_power_answer()
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(_node_with_gpus(600.0, 600.0, inference_node_id=inference_node_id))
        # A removed node draws nothing any more, so its limit does not count.
        session.add(_node_with_gpus(600.0, administrative_state="removed"))
        await session.commit()
    application.state.inference_node_telemetry_cache = {
        "enforced": FakeTelemetryCache(
            [
                {
                    "inference_node_id": str(inference_node_id),
                    "gpu_devices": [
                        {"power_limit_enforced_watts": 500.0},
                        {"power_limit_enforced_watts": 500.0},
                    ],
                }
            ]
        ),
        "absent": FakeTelemetryCache(),
        "redis-down": FakeTelemetryCache(error=ConnectionError("___probe___ refused")),
    }[telemetry]

    response = await client.get("/api/v1/usage/gpu/power-usage", params={"days": 3})

    assert response.status_code == 200
    body = response.json()
    assert body["gpu_power_limit_watts"] == expected_limit
    segment = _measured_segment(body)
    assert segment["average_percent_of_power_limit"] == pytest.approx(30_000 / expected_limit)
    assert segment["maximum_percent_of_power_limit"] == pytest.approx(90_000 / expected_limit)


async def test_an_unknown_gpu_power_limit_gives_no_percentage(usage_api) -> None:
    client, application, sessions = usage_api
    application.state.victoria_metrics_queries = _gpu_power_answer()
    async with sessions() as session:
        session.add(_node_with_gpus(600.0, None))
        await session.commit()

    response = await client.get("/api/v1/usage/gpu/power-usage", params={"days": 3})

    assert response.status_code == 200
    assert response.json()["gpu_power_limit_watts"] is None


def _readings(series: dict[str, Any]) -> list[float]:
    """The KV cache utilizations of the segments that have a reading."""
    return [
        segment["utilization"]
        for day in series["days"]
        for segment in day["segments"]
        if segment["utilization"] is not None
    ]


async def test_kv_cache_utilization_averages_and_skips_nameless_services(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            "avg(avg_over_time(onprem_ai_inference_service_replica_engine_kv_cache_utilization[30m]))": [
                _series({}, _recent_samples(0.5)),
            ],
            "avg by (routing_model_id) "
            "(avg_over_time(onprem_ai_inference_service_replica_engine_kv_cache_utilization[30m]))": [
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
    # A segment without a reading is null, never an empty cache: only the one
    # segment with a reading has a value.
    assert _readings(body["by_model"][0]) == [pytest.approx(0.25)]
    # The aggregate is the average across every replica, the nameless one included.
    assert _readings(body) == [pytest.approx(0.5)]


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


class _EverySeries:
    """A store in which 30 models and 30 keys used every kind of thing in every segment."""

    async def query_range(self, query: str, *, start: datetime, end: datetime, step: str, **_: Any) -> list[dict]:
        moments = [start + timedelta(minutes=30 * index) for index in range(200)]
        samples = [(moment, 1234.5) for moment in moments if moment <= end]
        if "rollup" in query or "aggr_over_time" in query:
            return [
                _series({"rollup": rollup}, samples)
                for rollup in ("sum_over_time", "avg_over_time", "max_over_time")
            ]
        if "kv_cache" in query:
            samples = [(moment, 0.5) for moment, _value in samples]
        grouped = [label for label in ("routing_model_id", "api_gateway_key_name") if f"({label}" in query]
        rows = [{label: f"{label}-{index:02d}-{'x' * 12}" for label in grouped} for index in range(30)] if grouped else [{}]
        kinds = [{"token_type": kind} for kind in ("input", "output")] if "token_type" in query else [{}]
        if "status_class" in query:
            kinds = [{"status_class": "2xx"}]
        return [_series(row | kind, samples) for row in rows for kind in kinds]


async def test_the_overview_adds_up_what_the_charts_draw(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = _EverySeries()

    async def read(path: str, **query: str) -> dict:
        response = await client.get(f"/api/v1/usage/{path}", params=query)
        assert response.status_code == 200, response.text
        return response.json()

    tokens = await read("gateway/token-usage")
    passthrough = await read("gateway/passthrough-request-usage")
    power = await read("gpu/power-usage")
    kv_cache = await read("gateway/kv-cache-utilization")
    overview = await read("overview")
    UsageOverviewResponse.model_validate(overview)

    def added(days: list[dict], name: str) -> float:
        return sum(segment[name] for day in days for segment in day["segments"])

    def agrees(figures: dict, token_days: list[dict], passthrough_days: list[dict]) -> None:
        for name in ("input_tokens", "output_tokens", "total_requests"):
            assert figures[name] == pytest.approx(added(token_days, name), abs=1)
        assert figures["passthrough_requests"] == pytest.approx(
            added(passthrough_days, "total_requests"), abs=1
        )

    agrees(overview["total"], tokens["by_type"]["days"], passthrough["by_status"]["days"])
    for index, day in enumerate(overview["by_day"]):
        assert day["date"] == tokens["by_type"]["days"][index]["date"]
        agrees(day, [tokens["by_type"]["days"][index]], [passthrough["by_status"]["days"][index]])
    assert (overview["model_count"], overview["api_gateway_key_count"]) == (30, 30)
    for label, rows, token_series, passthrough_series in (
        ("routing_model_id", "by_model", tokens["by_model"], passthrough["by_routing_model_id"]),
        ("api_gateway_key_name", "by_api_gateway_key", tokens["by_api_gateway_key_name"],
         passthrough["by_api_gateway_key_name"]),
    ):
        days = {each[label]: each["days"] for each in token_series}
        other = {each[label]: each["days"] for each in passthrough_series}
        assert len(overview[rows]) == 10
        for row in overview[rows]:
            agrees(row, days[row[label]], other[row[label]])
        one = await read("overview", **{label: overview[rows][0][label]})
        agrees(one["total"], days[one[rows][0][label]], other[one[rows][0][label]])
        assert len(one[rows]) == 1
    assert overview["by_model"][0]["kv_cache_utilization_average"] == 0.5 == max(
        segment["utilization"] or 0 for day in kv_cache["by_model"][0]["days"] for segment in day["segments"]
    )
    energy = await read("gpu-power-and-energy")
    assert energy["all_gpus_power_limit_watts"] == power["gpu_power_limit_watts"]
    for short, day in zip(energy["by_day"], power["days"], strict=True):
        assert short["date"] == day["date"]
        assert short["watt_hours"] == pytest.approx(added([day], "watt_hours"), abs=0.1)
    assert len(UsageOverviewResponse.model_validate(overview).model_dump_json()) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS


async def test_the_overview_refuses_what_it_cannot_answer_with_the_way_on(usage_api) -> None:
    client, application, _sessions = usage_api
    application.state.victoria_metrics_queries = _EverySeries()
    unknown = await client.get("/api/v1/usage/overview", params={"routing_model_id": "___probe___"})
    assert unknown.status_code == 404 and "routing_model_id-00" in unknown.json()["detail"]
    both = await client.get(
        "/api/v1/usage/overview",
        params={"routing_model_id": "a", "api_gateway_key_name": "b"},
    )
    assert both.status_code == 422 and "not both" in both.json()["detail"]


def test_live_traffic_averages_the_charts_over_the_whole_window() -> None:
    """The API gateway charts only steps with a measurement: an average over the points
    alone would answer a burst of 2 steps as the traffic of the whole window."""
    window = API_GATEWAY_CHART_WINDOWS.default()
    now = datetime(2026, 12, 25, 10, 0, tzinfo=UTC)
    start, end = window_extent(now, window)
    buckets = [
        (end - 2 * each, {"gateway_bytes": 600, "models": {
            f"model-{index:02}-{'n' * 40}": {"requests": 3, "tokens": 300 * (index + 1), "bytes": 100}
            for index in range(60)
        }})
        for each in (1, 2)
    ]
    traffic = live_traffic(_snapshot_of(buckets, window, now, start, end))
    assert (len(traffic.models), traffic.model_count) == (30, 60)
    busiest = traffic.models[0]
    seconds = window.window_minutes * 60
    assert busiest.routing_model_id.startswith("model-59")
    assert busiest.tokens_per_second == pytest.approx(2 * 300 * 60 / seconds, abs=0.1)
    assert busiest.requests_per_minute == pytest.approx(6 / window.window_minutes, abs=0.01)
    assert traffic.gateway_bytes_per_second == pytest.approx(1200 / seconds, abs=0.1)
    assert len(traffic.model_dump_json()) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS


async def test_live_traffic_opts_in_to_the_selected_token_experience_window(
    usage_api, monkeypatch: pytest.MonkeyPatch,
) -> None:
    client, _, _ = usage_api
    build = AsyncMock(return_value=None)
    monkeypatch.setattr(socketio_server, "_build_api_gateway_sparklines", build)
    url = "/api/v1/usage/live-traffic"
    rejected = await client.get(url, params={"include_token_experience": True, "window_minutes": 3})
    assert rejected.status_code == 422 and "window_minutes" in rejected.json()["detail"]
    build.assert_not_awaited()
    unavailable = await client.get(url, params={"include_token_experience": True})
    assert unavailable.status_code == 503
    window = build.await_args.args[0]
    assert window.window_minutes == 5 and window.include_token_experience
    for minutes in (10, 15):
        response = await client.get(url, params={"include_token_experience": True, "window_minutes": minutes})
        assert response.status_code == 503
        selected = build.await_args.args[0]
        assert selected.window_minutes == minutes and selected.include_token_experience
    now = datetime.now(UTC)
    build.return_value = _snapshot_of([], window, now, *window_extent(now, window))
    normal = await client.get(url)
    assert normal.status_code == 200 and normal.json().get("token_experience") is None
    assert not build.await_args.args[0].include_token_experience
