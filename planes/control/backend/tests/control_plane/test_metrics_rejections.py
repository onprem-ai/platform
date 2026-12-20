"""The rejections timeline: attribution, the traffic-family split, and provable zeros.

The canned answers mirror the real series' grouping -- ``sum by (routing_model_id,
operation)`` and ``sum by (api_gateway_key_name, operation)`` -- so the client-side
family split is exercised exactly as the endpoint performs it.
"""

from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.metrics_rejections import (
    PASSTHROUGH_OPERATIONS,
    router as metrics_rejections_router,
)
from control_plane.metrics_usage import PASSTHROUGH_OPERATION_SELECTOR

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_metrics_usage import FakeVictoriaMetrics, _series
from tests.control_plane.accounts import operator


@pytest.fixture
async def rejections_api(tmp_path: Path):
    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "rejections.sqlite"
    )

    application = FastAPI()
    application.include_router(metrics_rejections_router)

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


def _samples(*values: float) -> list[tuple[datetime, float]]:
    now = datetime.now(UTC)
    return [(now - timedelta(minutes=index * 5), value) for index, value in enumerate(values)]


GATE_BY_MODEL = (
    'sum by (routing_model_id, operation) '
    '(increase(onprem_ai_api_gateway_rejections_total{reason="concurrency_budget"}[30m]))'
)
KV_GUARD_BY_MODEL = (
    'sum by (routing_model_id, operation) '
    '(increase(onprem_ai_api_gateway_rejections_total{reason="kv_cache_utilization"}[30m]))'
)
DEADLINE_BY_MODEL = (
    'sum by (routing_model_id, operation) '
    '(increase(onprem_ai_api_gateway_rejections_total{reason="ttft_deadline"}[30m]))'
)
GATE_BY_KEY = (
    'sum by (api_gateway_key_name, operation) '
    '(increase(onprem_ai_api_gateway_rejections_total{reason="concurrency_budget"}[30m]))'
)
KV_GUARD_BY_KEY = (
    'sum by (api_gateway_key_name, operation) '
    '(increase(onprem_ai_api_gateway_rejections_total{reason="kv_cache_utilization"}[30m]))'
)
DEADLINE_BY_KEY = (
    'sum by (api_gateway_key_name, operation) '
    '(increase(onprem_ai_api_gateway_rejections_total{reason="ttft_deadline"}[30m]))'
)
REQUESTS_BY_MODEL = (
    "sum by (routing_model_id, operation) (increase(onprem_ai_api_gateway_requests_total[30m]))"
)
REFUSALS_BY_REASON = "sum by (reason) (increase(onprem_ai_api_gateway_rejections_total[30m]))"


async def test_an_empty_window_still_carries_both_aggregate_lanes(rejections_api) -> None:
    client, application, _sessions = rejections_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics()

    response = await client.get("/api/v1/usage/gateway/rejections-timeline", params={"days": 3, "include_segments": True})

    assert response.status_code == 200
    body = response.json()
    assert set(body) == {
        "rejections_by_reason",
        "by_model",
        "by_api_gateway_key_name",
        "by_routing_model_id",
        "passthrough_by_api_gateway_key_name",
        "llm_total",
        "passthrough_total",
        "segment_minutes",
        "timezone",
    }
    # Nothing was rejected, and the page can prove it: both aggregate lanes carry the
    # window's grid with zero totals, rather than an absent lane that would read as
    # "unknown".
    for lane in (body["llm_total"], body["passthrough_total"]):
        assert lane["days"]
        assert (lane["gate_total"], lane["deadline_total"], lane["kv_guard_total"]) == (0, 0, 0)
    assert body["by_model"] == []
    assert body["by_api_gateway_key_name"] == []
    assert body["by_routing_model_id"] == []
    assert body["passthrough_by_api_gateway_key_name"] == []
    assert body["segment_minutes"] == 30


async def test_without_segments_every_series_answers_its_totals_only(rejections_api) -> None:
    """A fresh agent read 29,000 characters of zero segments to learn that nothing was
    refused: the default answers the totals, and the page asks for its grid."""
    client, application, _sessions = rejections_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics()

    totals = await client.get("/api/v1/usage/gateway/rejections-timeline", params={"days": 3})
    grid = await client.get(
        "/api/v1/usage/gateway/rejections-timeline", params={"days": 3, "include_segments": True}
    )

    assert totals.status_code == 200, totals.text
    body = totals.json()
    for lane in (body["llm_total"], body["passthrough_total"]):
        assert lane["days"] == []
        assert (lane["gate_total"], lane["deadline_total"], lane["kv_guard_total"]) == (0, 0, 0)
    assert len(totals.text) < 1000, len(totals.text)
    assert len(grid.text) > 10 * len(totals.text)


async def test_the_window_reads_eight_queries_grouped_by_operation_and_reason(rejections_api) -> None:
    client, application, _sessions = rejections_api
    queries = FakeVictoriaMetrics()
    application.state.victoria_metrics_queries = queries

    await client.get("/api/v1/usage/gateway/rejections-timeline", params={"days": 3, "include_segments": True})

    assert queries.queries_seen == [
        GATE_BY_MODEL,
        KV_GUARD_BY_MODEL,
        DEADLINE_BY_MODEL,
        GATE_BY_KEY,
        KV_GUARD_BY_KEY,
        DEADLINE_BY_KEY,
        REQUESTS_BY_MODEL,
        REFUSALS_BY_REASON,
    ]


async def test_every_refusal_is_counted_by_its_reason(rejections_api) -> None:
    """A fresh agent asked why a colleague's endpoint did not answer and could not see
    whether requests were refused for a missing key: every reason is counted, the most
    refused first, also without the segments."""
    client, application, _sessions = rejections_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            REFUSALS_BY_REASON: [
                {"metric": {"reason": "missing_api_key"}, "values": [[100, "2"], [130, "3"]]},
                {"metric": {"reason": "no_such_route"}, "values": [[100, "1"]]},
                {"metric": {"reason": "ttft_deadline"}, "values": [[100, "0"]]},
            ]
        }
    )

    response = await client.get("/api/v1/usage/gateway/rejections-timeline", params={"days": 3})

    assert response.status_code == 200, response.text
    assert response.json()["rejections_by_reason"] == [
        {"reason": "missing_api_key", "total": 5},
        {"reason": "no_such_route", "total": 1},
    ]


async def test_rejections_are_attributed_and_split_by_traffic_family(rejections_api) -> None:
    client, application, _sessions = rejections_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            GATE_BY_MODEL: [
                # An LLM refusal attributed to the model a route matched.
                _series(
                    {"routing_model_id": "llama-3.1-8b", "operation": "chat_completions"},
                    _samples(3, 2),
                ),
                # The same model, refused on its passthrough path: the model's row
                # carries all ingresses it is reachable by.
                _series(
                    {"routing_model_id": "llama-3.1-8b", "operation": "passthrough_route"},
                    _samples(4),
                ),
                # A passthrough-only model.
                _series(
                    {"routing_model_id": "paddleocr", "operation": "passthrough_route"},
                    _samples(5),
                ),
            ],
            KV_GUARD_BY_MODEL: [],
            DEADLINE_BY_MODEL: [
                _series(
                    {"routing_model_id": "llama-3.1-8b", "operation": "messages"},
                    _samples(1),
                ),
            ],
            GATE_BY_KEY: [
                _series(
                    {"api_gateway_key_name": "ops-key", "operation": "chat_completions"},
                    _samples(2),
                ),
                _series(
                    {"api_gateway_key_name": "batch-key", "operation": "passthrough_route"},
                    _samples(7),
                ),
            ],
            KV_GUARD_BY_KEY: [
                _series(
                    {"api_gateway_key_name": "ops-key", "operation": "chat_completions"},
                    _samples(6),
                ),
            ],
            DEADLINE_BY_KEY: [
                _series(
                    {"api_gateway_key_name": "ops-key", "operation": "messages"},
                    _samples(1),
                ),
            ],
            REQUESTS_BY_MODEL: [
                _series(
                    {"routing_model_id": "llama-3.1-8b", "operation": "chat_completions"},
                    _samples(100),
                ),
                _series(
                    {"routing_model_id": "paddleocr", "operation": "passthrough_route"},
                    _samples(50),
                ),
            ],
        }
    )

    response = await client.get("/api/v1/usage/gateway/rejections-timeline", params={"days": 3, "include_segments": True})

    assert response.status_code == 200
    body = response.json()

    by_model = {series["routing_model_id"]: series for series in body["by_model"]}
    # A model that only ever hit the deadline is still listed, with zero segments for
    # the other kinds; a model with rejections from two ingresses carries both.
    assert set(by_model) == {"llama-3.1-8b", "paddleocr"}
    assert by_model["llama-3.1-8b"]["gate_total"] == 9
    assert by_model["llama-3.1-8b"]["deadline_total"] == 1
    assert by_model["llama-3.1-8b"]["kv_guard_total"] == 0
    assert by_model["paddleocr"]["gate_total"] == 5
    # The request count rides along: the denominator of a rejection share.
    assert _summed(by_model["llama-3.1-8b"], "total_requests") == 100

    by_key = {series["api_gateway_key_name"]: series for series in body["by_api_gateway_key_name"]}
    # Per-key rows are per family: the /v1 lane carries ops-key only, and the passthrough
    # lane carries batch-key only -- neither grows a zero row for the other family.
    assert set(by_key) == {"ops-key"}
    assert by_key["ops-key"]["gate_total"] == 2
    assert by_key["ops-key"]["kv_guard_total"] == 6
    assert by_key["ops-key"]["deadline_total"] == 1
    passthrough_by_key = {
        series["api_gateway_key_name"]: series
        for series in body["passthrough_by_api_gateway_key_name"]
    }
    assert set(passthrough_by_key) == {"batch-key"}
    assert passthrough_by_key["batch-key"]["gate_total"] == 7
    # The passthrough family structurally records no first-token deadline: the total is a
    # provable zero, not an absent field the page would guess at.
    assert passthrough_by_key["batch-key"]["deadline_total"] == 0

    by_passthrough_model = {
        series["routing_model_id"]: series for series in body["by_routing_model_id"]
    }
    assert set(by_passthrough_model) == {"llama-3.1-8b", "paddleocr"}
    assert by_passthrough_model["llama-3.1-8b"]["gate_total"] == 4
    assert by_passthrough_model["paddleocr"]["gate_total"] == 5
    assert "deadline_total" not in by_passthrough_model["paddleocr"]

    # The aggregate lanes: the /v1 family carries the chat-completions gate rejections
    # and the deadline; the passthrough family carries both passthrough-route gates.
    assert body["llm_total"]["gate_total"] == 5
    assert body["llm_total"]["deadline_total"] == 1
    assert body["llm_total"]["kv_guard_total"] == 0
    assert _summed(body["llm_total"], "total_requests") == 100
    assert body["passthrough_total"]["gate_total"] == 9
    assert body["passthrough_total"]["kv_guard_total"] == 0
    assert body["passthrough_total"]["deadline_total"] == 0
    assert _summed(body["passthrough_total"], "total_requests") == 50


async def test_a_debug_path_series_counts_with_the_passthrough_family(rejections_api) -> None:
    """The debug paths (``/_debug/services/...``, ``/_debug/replicas/...``) record the
    ``debug`` operation: path-routed requests that did not travel the ``/v1`` APIs, so
    their rejections and requests belong to the passthrough lane, never the ``/v1`` one."""
    client, application, _sessions = rejections_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            GATE_BY_MODEL: [
                _series({"routing_model_id": "paddleocr", "operation": "debug"}, _samples(3)),
            ],
            GATE_BY_KEY: [
                _series({"api_gateway_key_name": "ops-key", "operation": "debug"}, _samples(3)),
            ],
            REQUESTS_BY_MODEL: [
                _series({"routing_model_id": "paddleocr", "operation": "debug"}, _samples(20)),
            ],
        }
    )

    response = await client.get("/api/v1/usage/gateway/rejections-timeline", params={"days": 3, "include_segments": True})

    assert response.status_code == 200
    body = response.json()
    assert body["passthrough_total"]["gate_total"] == 3
    assert _summed(body["passthrough_total"], "total_requests") == 20
    assert body["llm_total"]["gate_total"] == 0
    assert _summed(body["llm_total"], "total_requests") == 0
    assert [series["routing_model_id"] for series in body["by_routing_model_id"]] == [
        "paddleocr"
    ]
    assert [
        series["api_gateway_key_name"] for series in body["passthrough_by_api_gateway_key_name"]
    ] == ["ops-key"]
    assert body["by_api_gateway_key_name"] == []


def test_the_passthrough_family_is_exactly_the_operations_the_gateway_records() -> None:
    """The API gateway records ``passthrough_route`` on the passthrough paths and
    ``debug`` on the debug paths, and no other non-``/v1`` operation: both spellings of
    the family (the client-side split and the PromQL selector) name exactly those two,
    so no operation label the gateway no longer records is read."""
    assert PASSTHROUGH_OPERATIONS == frozenset({"passthrough_route", "debug"})
    assert PASSTHROUGH_OPERATION_SELECTOR == 'operation=~"passthrough_route|debug"'


async def test_unattributed_refusals_count_in_the_aggregate_lanes(rejections_api) -> None:
    """A refusal before a route matched carries no model label -- the gateway's honest
    empty -- and the aggregate lane is where it stays visible."""
    client, application, _sessions = rejections_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            GATE_BY_MODEL: [
                _series({"routing_model_id": "", "operation": "other"}, _samples(11)),
            ],
        }
    )

    response = await client.get("/api/v1/usage/gateway/rejections-timeline", params={"days": 3, "include_segments": True})

    assert response.status_code == 200
    body = response.json()
    # The empty label is not a model: no per-model row, but the lane counts the refusal.
    assert body["by_model"] == []
    assert body["llm_total"]["gate_total"] == 11


async def test_a_victoria_metrics_failure_is_a_502_with_the_reason(rejections_api) -> None:
    client, application, _sessions = rejections_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        error=RuntimeError("Cannot reach VictoriaMetrics: ConnectError: connection refused")
    )

    response = await client.get("/api/v1/usage/gateway/rejections-timeline", params={"days": 3, "include_segments": True})

    assert response.status_code == 502
    assert "Cannot reach VictoriaMetrics" in response.json()["detail"]


def _summed(series: dict, field: str) -> float:
    return sum(segment[field] for day in series["days"] for segment in day["segments"])
