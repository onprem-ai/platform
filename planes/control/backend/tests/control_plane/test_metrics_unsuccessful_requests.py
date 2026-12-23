"""The unsuccessful requests timeline: every reason counted once, the percentage of all
requests, the attribution to models and keys, and the traffic-family split.

The canned answers mirror the real series' grouping, so the client-side family split is
exercised exactly as the endpoint performs it.
"""

from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.metrics_unsuccessful_requests import (
    PASSTHROUGH_OPERATIONS,
    router as metrics_unsuccessful_requests_router,
)
from control_plane.metrics_usage import PASSTHROUGH_OPERATION_SELECTOR

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_metrics_usage import FakeVictoriaMetrics, _series
from tests.control_plane.accounts import operator


@pytest.fixture
async def unsuccessful_requests_api(tmp_path: Path):
    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "unsuccessful-requests.sqlite"
    )

    application = FastAPI()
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


def _samples(*values: float) -> list[tuple[datetime, float]]:
    now = datetime.now(UTC)
    return [(now - timedelta(minutes=index * 5), value) for index, value in enumerate(values)]


REFUSALS = "(increase_pure(onprem_ai_api_gateway_rejections_total[30m]))"
ANSWERED = "(increase_pure(onprem_ai_api_gateway_requests_total[30m]))"
REFUSALS_BY_MODEL = f"sum by (routing_model_id, operation, reason) {REFUSALS}"
ANSWERED_BY_MODEL = f"sum by (routing_model_id, operation, status_class, outcome) {ANSWERED}"
REFUSALS_BY_KEY = f"sum by (api_gateway_key_name, operation, reason) {REFUSALS}"
ANSWERED_BY_KEY = f"sum by (api_gateway_key_name, operation, status_class, outcome) {ANSWERED}"

PATH = "/api/v1/usage/gateway/unsuccessful-requests-timeline"


def _refused(reason: str, *values: float, operation: str = "chat_completions", **label: str):
    return _series({"operation": operation, "reason": reason, **label}, _samples(*values))


def _answered(
    status_class: str,
    outcome: str,
    *values: float,
    operation: str = "chat_completions",
    **label: str,
):
    return _series(
        {"operation": operation, "status_class": status_class, "outcome": outcome, **label},
        _samples(*values),
    )


def _by_reason(series: dict) -> dict[str, int]:
    return {each["reason"]: each["total"] for each in series["unsuccessful_requests_by_reason"]}


async def _read(client: AsyncClient, *, include_segments: bool = True) -> dict:
    response = await client.get(PATH, params={"days": 3, "include_segments": include_segments})
    assert response.status_code == 200, response.text
    return response.json()


async def test_an_empty_window_still_carries_both_totals_with_their_grid(unsuccessful_requests_api) -> None:
    client, application, _sessions = unsuccessful_requests_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics()

    body = await _read(client)

    assert set(body) == {"llm", "passthrough", "segment_minutes", "timezone"}
    assert body["segment_minutes"] == 30
    for family in (body["llm"], body["passthrough"]):
        assert family["total"]["days"]
        assert family["total"]["total_requests"] == 0
        assert family["total"]["unsuccessful_requests"] == 0
        # No requests have no percentage: 0 % would say that all of them succeeded.
        assert family["total"]["unsuccessful_percent"] is None
        assert family["by_routing_model_id"] == []
        assert family["by_api_gateway_key_name"] == []


async def test_without_segments_every_series_answers_its_totals_only(unsuccessful_requests_api) -> None:
    """A fresh agent read 29,000 characters of zero segments to learn that nothing was
    refused: the default answers the totals, and the page asks for its grid."""
    client, application, _sessions = unsuccessful_requests_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics()

    totals = await client.get(PATH, params={"days": 3})
    grid = await client.get(PATH, params={"days": 3, "include_segments": True})

    assert totals.status_code == 200, totals.text
    for family in ("llm", "passthrough"):
        assert totals.json()[family]["total"]["days"] == []
    assert len(totals.text) < 1000, len(totals.text)
    assert len(grid.text) > 10 * len(totals.text)


async def test_the_window_reads_both_counters_by_model_and_by_key(unsuccessful_requests_api) -> None:
    client, application, _sessions = unsuccessful_requests_api
    queries = FakeVictoriaMetrics()
    application.state.victoria_metrics_queries = queries

    await _read(client)

    assert queries.queries_seen == [
        REFUSALS_BY_MODEL,
        ANSWERED_BY_MODEL,
        REFUSALS_BY_KEY,
        ANSWERED_BY_KEY,
    ]


async def test_every_reason_is_counted_the_most_frequent_first(unsuccessful_requests_api) -> None:
    client, application, _sessions = unsuccessful_requests_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            REFUSALS_BY_MODEL: [
                _refused("model_not_available", 20, 10, routing_model_id="llama-3.1-8b"),
                _refused("no_such_route", 9),
                _refused("missing_api_key", 0),
                # A reason this code has never heard of is counted, never left out.
                _refused("___probe___new_reason", 1),
            ],
            ANSWERED_BY_MODEL: [
                _answered("2xx", "served", 100, routing_model_id="llama-3.1-8b"),
                _answered("2xx", "aborted", 7, routing_model_id="llama-3.1-8b"),
                _answered("2xx", "failed", 6, routing_model_id="llama-3.1-8b"),
                _answered("4xx", "served", 5, routing_model_id="llama-3.1-8b"),
                _answered("5xx", "served", 4, routing_model_id="llama-3.1-8b"),
                # The client left during an error answer: one request, one reason.
                _answered("5xx", "aborted", 1, routing_model_id="llama-3.1-8b"),
            ],
        }
    )

    total = (await _read(client, include_segments=False))["llm"]["total"]

    assert total["unsuccessful_requests_by_reason"] == [
        {"reason": "model_not_available", "total": 30},
        {"reason": "no_such_route", "total": 9},
        {"reason": "client_disconnected_during_answer", "total": 8},
        {"reason": "answer_broke_off", "total": 6},
        {"reason": "engine_answered_4xx", "total": 5},
        {"reason": "engine_answered_5xx", "total": 4},
        {"reason": "___probe___new_reason", "total": 1},
    ]
    assert total["unsuccessful_requests"] == 63
    assert total["total_requests"] == 163


async def test_the_percentage_is_of_all_requests_the_refused_ones_included(unsuccessful_requests_api) -> None:
    """Divided by the answered requests alone, 30 refusals beside 10 answers read as 300 %."""
    client, application, _sessions = unsuccessful_requests_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            REFUSALS_BY_MODEL: [
                _refused("model_not_available", 30, routing_model_id="llama-3.1-8b")
            ],
            ANSWERED_BY_MODEL: [
                _answered("2xx", "served", 10, routing_model_id="llama-3.1-8b")
            ],
            REFUSALS_BY_KEY: [
                _refused("model_not_available", 30, api_gateway_key_name="ops-key")
            ],
            ANSWERED_BY_KEY: [_answered("2xx", "served", 10, api_gateway_key_name="ops-key")],
        }
    )

    family = (await _read(client))["llm"]

    for series in (
        family["total"],
        family["by_routing_model_id"][0],
        family["by_api_gateway_key_name"][0],
    ):
        assert (series["unsuccessful_requests"], series["total_requests"]) == (30, 40)
        assert series["unsuccessful_percent"] == 75.0
        (segment,) = [
            segment
            for day in series["days"]
            for segment in day["segments"]
            if segment["total_requests"]
        ]
        assert segment == {
            "total_requests": 40,
            "unsuccessful_requests": 30,
            "unsuccessful_percent": 75.0,
            "unsuccessful_requests_by_reason": {"model_not_available": 30},
        }


async def test_the_two_traffic_families_never_mix(unsuccessful_requests_api) -> None:
    client, application, _sessions = unsuccessful_requests_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            REFUSALS_BY_MODEL: [
                _refused("ttft_deadline", 1, routing_model_id="llama-3.1-8b"),
                _refused(
                    "concurrency_budget",
                    4,
                    operation="passthrough_route",
                    routing_model_id="llama-3.1-8b",
                ),
                _refused("upstream_failure", 3, operation="debug", routing_model_id="paddleocr"),
                # No route of the API gateway matched: it belongs to neither family's paths.
                _refused("no_such_route", 2, operation="unrouted"),
            ],
            REFUSALS_BY_KEY: [
                _refused("ttft_deadline", 1, api_gateway_key_name="ops-key"),
                _refused(
                    "concurrency_budget",
                    4,
                    operation="passthrough_route",
                    api_gateway_key_name="batch-key",
                ),
            ],
        }
    )

    body = await _read(client, include_segments=False)

    llm, passthrough = body["llm"], body["passthrough"]
    assert _by_reason(llm["total"]) == {"no_such_route": 2, "ttft_deadline": 1}
    assert _by_reason(passthrough["total"]) == {"concurrency_budget": 4, "upstream_failure": 3}
    assert {
        each["routing_model_id"]: _by_reason(each) for each in llm["by_routing_model_id"]
    } == {"llama-3.1-8b": {"ttft_deadline": 1}}
    assert {
        each["routing_model_id"]: _by_reason(each) for each in passthrough["by_routing_model_id"]
    } == {
        "llama-3.1-8b": {"concurrency_budget": 4},
        "paddleocr": {"upstream_failure": 3},
    }
    assert [each["api_gateway_key_name"] for each in llm["by_api_gateway_key_name"]] == ["ops-key"]
    assert [
        each["api_gateway_key_name"] for each in passthrough["by_api_gateway_key_name"]
    ] == ["batch-key"]


def test_the_passthrough_family_is_exactly_the_operations_the_gateway_records() -> None:
    """The API gateway records ``passthrough_route`` on the passthrough paths and
    ``debug`` on the debug paths, and no other non-``/v1`` operation: both spellings of
    the family (the client-side split and the PromQL selector) name exactly those two,
    so no operation label the gateway no longer records is read."""
    assert PASSTHROUGH_OPERATIONS == frozenset({"passthrough_route", "debug"})
    assert PASSTHROUGH_OPERATION_SELECTOR == 'operation=~"passthrough_route|debug"'


async def test_requests_without_a_model_or_a_key_count_in_the_total_only(unsuccessful_requests_api) -> None:
    client, application, _sessions = unsuccessful_requests_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        {
            REFUSALS_BY_MODEL: [_refused("invalid_api_key", 11, routing_model_id="")],
            REFUSALS_BY_KEY: [_refused("invalid_api_key", 11, api_gateway_key_name="")],
        }
    )

    family = (await _read(client))["llm"]

    assert _by_reason(family["total"]) == {"invalid_api_key": 11}
    assert family["by_routing_model_id"] == []
    assert family["by_api_gateway_key_name"] == []


async def test_a_victoria_metrics_failure_is_a_502_with_the_reason(unsuccessful_requests_api) -> None:
    client, application, _sessions = unsuccessful_requests_api
    application.state.victoria_metrics_queries = FakeVictoriaMetrics(
        error=RuntimeError("Cannot reach VictoriaMetrics: ConnectError: connection refused")
    )

    response = await client.get(PATH, params={"days": 3})

    assert response.status_code == 502
    assert "Cannot reach VictoriaMetrics" in response.json()["detail"]
