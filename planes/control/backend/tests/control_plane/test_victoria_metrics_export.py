"""The raw export read: one-shot event samples exactly as written, or the reason."""

import json
from datetime import UTC, datetime, timedelta

import httpx
import pytest

from control_plane.victoria_metrics import VictoriaMetricsQueries


def _queries(handler) -> VictoriaMetricsQueries:
    return VictoriaMetricsQueries(
        query_url="http://victoria-metrics:8428",
        client=httpx.AsyncClient(transport=httpx.MockTransport(handler)),
    )


async def test_each_series_comes_back_with_every_sample_moment() -> None:
    first = datetime(2026, 9, 28, 10, 0, tzinfo=UTC)
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        lines = [
            {
                "metric": {"__name__": "onprem_ai_control_plane_operator_action", "action": "restart",
                           "routing_model_id": "qwen3.8-27b"},
                "values": [1, 1],
                "timestamps": [int(first.timestamp() * 1000),
                               int((first + timedelta(minutes=5)).timestamp() * 1000)],
            },
        ]
        return httpx.Response(200, text="\n".join(json.dumps(line) for line in lines) + "\n")

    queries = _queries(handler)
    try:
        series = await queries.export_raw_samples(
            "onprem_ai_control_plane_operator_action", start=first - timedelta(hours=1), end=first
        )
    finally:
        await queries.aclose()
    assert seen[0].url.path == "/api/v1/export"
    assert seen[0].url.params["match[]"] == "onprem_ai_control_plane_operator_action"
    [(labels, moments)] = series
    assert labels["action"] == "restart"
    assert moments == [first, first + timedelta(minutes=5)]


async def test_a_refused_export_raises_with_the_status_and_body() -> None:
    queries = _queries(lambda request: httpx.Response(503, text="storage is overloaded"))
    try:
        with pytest.raises(RuntimeError, match="HTTP 503.*storage is overloaded"):
            await queries.export_raw_samples(
                "onprem_ai_control_plane_operator_action",
                start=datetime.now(UTC) - timedelta(hours=1),
                end=datetime.now(UTC),
            )
    finally:
        await queries.aclose()


async def test_a_line_that_is_not_a_series_raises_with_the_line() -> None:
    queries = _queries(lambda request: httpx.Response(200, text='{"metric": {}}\n'))
    try:
        with pytest.raises(RuntimeError, match="not a series.*timestamps"):
            await queries.export_raw_samples(
                "onprem_ai_control_plane_operator_action",
                start=datetime.now(UTC) - timedelta(hours=1),
                end=datetime.now(UTC),
            )
    finally:
        await queries.aclose()
