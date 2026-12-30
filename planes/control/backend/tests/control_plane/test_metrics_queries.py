"""The metrics query reads: one answer shape for instant and range queries, a refused
query answered as the caller's mistake, a store failure as the store's."""

import httpx
import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.metrics_queries import labeled_series, router
from control_plane.victoria_metrics import VictoriaMetricsQueries
from tests.control_plane.accounts import operator


def _application(handler) -> FastAPI:
    application = FastAPI()
    application.include_router(router)
    application.dependency_overrides[require_user] = lambda: operator()
    application.state.victoria_metrics_queries = VictoriaMetricsQueries(
        query_url="http://victoria-metrics:8428",
        client=httpx.AsyncClient(transport=httpx.MockTransport(handler)),
    )
    return application


async def _get(application: FastAPI, path: str, params: dict) -> httpx.Response:
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        return await client.get(path, params=params)


def test_instant_and_range_results_are_one_shape() -> None:
    assert labeled_series(
        [
            {"metric": {"gpu_uuid": "GPU-1"}, "value": [100, "42.5"]},
            {"metric": {"gpu_uuid": "GPU-2"}, "values": [[100, "1"], [130, "NaN"], [160, "x"]]},
        ]
    )[1].model_dump()["points"][0] == {"timestamp": 100.0, "value": 1.0}
    instant = labeled_series([{"metric": {"a": "b"}, "value": [100, "42.5"]}])[0]
    assert instant.labels == {"a": "b"}
    assert [point.value for point in instant.points] == [42.5]


async def test_a_range_query_passes_the_window_and_answers_series() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(
            200,
            json={
                "status": "success",
                "data": {"result": [{"metric": {"gpu_uuid": "GPU-1"}, "values": [[100, "1"], [130, "2"]]}]},
            },
        )

    response = await _get(
        _application(handler),
        "/api/v1/time-series/query-range",
        {"query": "onprem_ai_gpu_temperature_celsius", "start": 100, "end": 130, "step": "30s"},
    )

    assert response.status_code == 200, response.text
    assert seen[0].url.path == "/api/v1/query_range"
    assert seen[0].url.params["step"] == "30s"
    # Stated on the query, never left to the store's own setting.
    assert seen[0].url.params["latency_offset"] == "30s"
    assert response.json() == {
        "series": [
            {
                "labels": {"gpu_uuid": "GPU-1"},
                "points": [{"timestamp": 100.0, "value": 1.0}, {"timestamp": 130.0, "value": 2.0}],
            }
        ]
    }


async def test_a_query_the_store_refuses_is_the_callers_mistake_with_its_reason() -> None:
    application = _application(
        lambda request: httpx.Response(422, text='cannot parse "sum(": unexpected end')
    )

    response = await _get(application, "/api/v1/time-series/query", {"query": "sum("})

    assert response.status_code == 422
    assert "unexpected end" in response.json()["detail"]


async def test_a_store_that_fails_is_a_502_with_its_reason() -> None:
    application = _application(lambda request: httpx.Response(503, text="storage is overloaded"))

    response = await _get(application, "/api/v1/time-series/query", {"query": "up"})

    assert response.status_code == 502
    assert "storage is overloaded" in response.json()["detail"]


async def test_a_window_that_ends_before_it_starts_is_refused() -> None:
    application = _application(lambda request: pytest.fail("the store must not be asked"))

    response = await _get(
        application, "/api/v1/time-series/query-range", {"query": "up", "start": 200, "end": 100, "step": "30s"}
    )

    assert response.status_code == 422
    assert "before it starts" in response.json()["detail"]


def _store_with_metadata(request: httpx.Request) -> httpx.Response:
    if request.url.path == "/api/v1/metadata":
        histogram = {"type": "histogram", "help": "Time to the first byte."}
        data: object = {
            "onprem_ai_wait_seconds": [histogram],
            "onprem_ai_gpu_temperature_celsius": [{"type": "gauge", "help": "How hot it is."}],
            "onprem_ai_tokens_total": [{"type": "counter", "help": "Tokens."}],
            "vm_rows": [{"type": "gauge", "help": "Internal."}],
        }
    else:
        data = [
            "onprem_ai_gpu_temperature_celsius",
            "onprem_ai_GPU_x",
            "onprem_ai_tokens_created",
            "onprem_ai_tokens_total",
            "onprem_ai_wait_seconds_bucket",
            "onprem_ai_wait_seconds_count",
            "onprem_ai_wait_seconds_created",
            "onprem_ai_wait_seconds_sum",
            "vm_rows",
        ]
    return httpx.Response(200, json={"status": "success", "data": data})


async def test_the_metric_list_holds_the_platforms_metrics_without_their_text() -> None:
    """A list of every name the store holds was 20,000 characters, most of them the
    store's own."""
    path = "/api/v1/time-series/list-names"

    listed = (await _get(_application(_store_with_metadata), path, {})).json()
    internal = (await _get(_application(_store_with_metadata), path, {"include_internal": True})).json()

    assert [(each["name"], each["type"]) for each in listed["metrics"]] == [
        ("onprem_ai_GPU_x", None),
        ("onprem_ai_gpu_temperature_celsius", "gauge"),
        ("onprem_ai_tokens_total", "counter"),
        ("onprem_ai_wait_seconds", "histogram"),
    ]
    assert all("description" not in each for each in listed["metrics"])
    assert "vm_rows" in [each["name"] for each in internal["metrics"]]


async def test_a_filtered_metric_list_says_what_each_metric_measures() -> None:
    response = await _get(
        _application(_store_with_metadata), "/api/v1/time-series/list-names", {"name_filter": "gpu"}
    )

    assert response.status_code == 200, response.text
    assert response.json() == {
        "metrics": [
            {"name": "onprem_ai_GPU_x", "type": None, "description": None},
            {
                "name": "onprem_ai_gpu_temperature_celsius",
                "type": "gauge",
                "description": "How hot it is.",
            },
        ],
        "total_matching": 2,
    }


async def test_a_range_query_takes_a_window_relative_to_now() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json={"status": "success", "data": {"result": []}})

    path = "/api/v1/time-series/query-range"
    answered = await _get(
        _application(handler), path, {"query": "up", "start": "-15m", "end": "now", "step": "1m"}
    )
    no_unit = await _get(
        _application(handler), path, {"query": "up", "start": "-15", "end": "now", "step": "1m"}
    )

    assert answered.status_code == 200, answered.text
    window = float(seen[0].url.params["end"]) - float(seen[0].url.params["start"])
    assert 899 <= window <= 901
    assert no_unit.status_code == 422
    assert "names no unit" in no_unit.json()["detail"]


async def test_a_range_query_takes_iso_8601_times_with_their_timezone() -> None:
    """A fresh agent wrote ISO times, was refused, and converted dates to unix seconds by
    hand: both spellings name the same window."""
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json={"status": "success", "data": {"result": []}})

    application = _application(handler)
    response = await _get(
        application,
        "/api/v1/time-series/query-range",
        {"query": "up", "start": "2026-12-20T09:00:00+01:00", "end": "2026-12-20T08:30:00Z", "step": "1m"},
    )

    assert response.status_code == 200, response.text
    assert float(seen[0].url.params["start"]) == 1797753600.0
    assert float(seen[0].url.params["end"]) == 1797755400.0


async def test_a_range_query_time_without_a_timezone_is_refused_with_the_spelling() -> None:
    application = _application(lambda request: pytest.fail("the store must not be asked"))

    response = await _get(
        application,
        "/api/v1/time-series/query-range",
        {"query": "up", "start": "2026-12-20T08:00:00", "end": "yesterday", "step": "1m"},
    )

    assert response.status_code == 422
    assert "names no timezone" in response.json()["detail"]


async def test_an_instant_query_is_evaluated_at_the_moment_asked_for() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json={"status": "success", "data": {"result": []}})

    application = _application(handler)
    at_a_time = {"query": "up", "time": "2026-12-20T09:00:00Z"}
    for params in (at_a_time, {"query": "up"}, {"query": "up", "time": "2026-12-20T09:00:00"}):
        last = await _get(application, "/api/v1/time-series/query", params)

    assert float(seen[0].url.params["time"]) == 1797757200.0
    assert "time" not in seen[1].url.params
    assert last.status_code == 422, last.text
    assert len(seen) == 2
