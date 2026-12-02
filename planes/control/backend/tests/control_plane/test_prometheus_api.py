"""The metrics store's reads in the Prometheus HTTP API: forwarded as asked, answered as
the store answered, only the read paths, and a store that could not answer is an error
in the Prometheus shape with its reason."""

import asyncio

import httpx
import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient

from control_plane import prometheus_api
from control_plane.auth import require_user
from control_plane.prometheus_api import router
from control_plane.victoria_metrics import VictoriaMetricsQueries
from tests.control_plane.accounts import operator

BASE = "/api/v1/prometheus"


def _application(handler) -> FastAPI:
    application = FastAPI()
    application.include_router(router)
    application.dependency_overrides[require_user] = lambda: operator()
    application.state.victoria_metrics_queries = VictoriaMetricsQueries(
        query_url="http://victoria-metrics:8428",
        client=httpx.AsyncClient(transport=httpx.MockTransport(handler)),
    )
    return application


def _client(application: FastAPI) -> AsyncClient:
    return AsyncClient(transport=ASGITransport(app=application), base_url="http://test")


def _never_asked(request: httpx.Request) -> httpx.Response:
    pytest.fail(f"the store must not be asked, but was asked {request.method} {request.url}")


async def test_a_get_query_reaches_the_store_and_its_answer_comes_back_unchanged() -> None:
    seen: list[httpx.Request] = []
    body = b'{"status":"success","data":{"resultType":"vector","result":[]}}'

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, content=body, headers={"content-type": "application/json"})

    async with _client(_application(handler)) as client:
        response = await client.get(f"{BASE}/api/v1/query", params={"query": "up", "time": "100"})

    assert response.status_code == 200, response.text
    assert response.content == body
    assert response.headers["content-type"] == "application/json"
    assert seen[0].method == "GET"
    assert seen[0].url.path == "/api/v1/query"
    assert dict(seen[0].url.params) == {"query": "up", "time": "100"}


async def test_a_post_form_reaches_the_store_as_a_form_with_repeated_names_kept() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json={"status": "success", "data": []})

    async with _client(_application(handler)) as client:
        response = await client.post(
            f"{BASE}/api/v1/series",
            params={"start": "100"},
            data={"match[]": ["onprem_ai_gpu_temperature_celsius", "up"], "end": "200"},
        )

    assert response.status_code == 200, response.text
    assert seen[0].method == "POST"
    assert seen[0].url.path == "/api/v1/series"
    assert seen[0].headers["content-type"] == "application/x-www-form-urlencoded"
    assert httpx.QueryParams(seen[0].content.decode()).multi_items() == [
        ("start", "100"),
        ("match[]", "onprem_ai_gpu_temperature_celsius"),
        ("match[]", "up"),
        ("end", "200"),
    ]


async def test_the_stores_own_error_answer_comes_back_unchanged() -> None:
    refusal = {"status": "error", "errorType": "bad_data", "error": 'cannot parse "sum(": unexpected end'}

    async with _client(_application(lambda request: httpx.Response(422, json=refusal))) as client:
        response = await client.post(f"{BASE}/api/v1/query_range", data={"query": "sum("})

    assert response.status_code == 422
    assert response.json() == refusal


@pytest.mark.parametrize(
    ("path", "store_path"),
    [
        ("/api/v1/labels", "/api/v1/labels"),
        ("/api/v1/label/__name__/values", "/api/v1/label/__name__/values"),
        ("/api/v1/metadata", "/api/v1/metadata"),
        ("/api/v1/status/buildinfo", "/api/v1/status/buildinfo"),
    ],
)
async def test_each_read_path_reaches_the_same_path_of_the_store(path: str, store_path: str) -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json={"status": "success", "data": []})

    async with _client(_application(handler)) as client:
        response = await client.get(f"{BASE}{path}")

    assert response.status_code == 200, response.text
    assert seen[0].url.path == store_path


@pytest.mark.parametrize(
    "path",
    ["/api/v1/import", "/api/v1/import/prometheus", "/api/v1/admin/tsdb/delete_series", "/api/v1/export"],
)
async def test_no_write_deletion_or_export_path_reaches_the_store(path: str) -> None:
    async with _client(_application(_never_asked)) as client:
        get = await client.get(f"{BASE}{path}")
        post = await client.post(f"{BASE}{path}", content=b"up 1")

    assert get.status_code in (404, 405)
    assert post.status_code in (404, 405)


async def test_a_label_name_that_is_no_label_name_is_refused_before_the_store_is_asked() -> None:
    async with _client(_application(_never_asked)) as client:
        response = await client.get(f"{BASE}/api/v1/label/not-a-label/values")
        # A slash, encoded or not, makes the path match no route at all.
        across = await client.get(f"{BASE}/api/v1/label/..%2F..%2Fadmin/values")

    assert across.status_code == 404
    assert response.status_code == 400
    assert response.json()["errorType"] == "bad_data"
    assert "is not a label name" in response.json()["error"]


async def test_a_file_in_the_form_is_refused_before_the_store_is_asked() -> None:
    async with _client(_application(_never_asked)) as client:
        response = await client.post(f"{BASE}/api/v1/query", files={"query": ("q.txt", b"up")})

    assert response.status_code == 400
    assert "application/x-www-form-urlencoded" in response.json()["error"]


async def test_a_store_that_cannot_be_reached_is_a_502_with_its_reason() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("Connection refused", request=request)

    async with _client(_application(handler)) as client:
        response = await client.get(f"{BASE}/api/v1/query", params={"query": "up"})

    assert response.status_code == 502
    assert response.json()["status"] == "error"
    assert response.json()["errorType"] == "unavailable"
    assert "ConnectError: Connection refused" in response.json()["error"]
    assert "Fix:" in response.json()["error"]


async def test_a_store_that_does_not_answer_in_time_is_a_504_with_its_reason() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ReadTimeout("timed out reading", request=request)

    async with _client(_application(handler)) as client:
        response = await client.get(f"{BASE}/api/v1/query", params={"query": "up"})

    assert response.status_code == 504
    assert response.json()["errorType"] == "timeout"
    assert "ReadTimeout: timed out reading" in response.json()["error"]
    assert "Narrow the time range" in response.json()["error"]


async def test_a_control_plane_without_a_metrics_store_says_so_in_the_prometheus_shape() -> None:
    application = FastAPI()
    application.include_router(router)
    application.dependency_overrides[require_user] = lambda: operator()

    async with _client(application) as client:
        response = await client.get(f"{BASE}/api/v1/query", params={"query": "up"})

    assert response.status_code == 503
    assert response.json()["errorType"] == "unavailable"
    assert "VICTORIA_METRICS_QUERY_URL" in response.json()["error"]


async def test_a_query_without_a_free_slot_is_refused_with_503_and_the_store_is_not_asked(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(prometheus_api, "PROMETHEUS_API_SLOT_WAIT_SECONDS", 0.0)
    application = _application(_never_asked)
    application.state.prometheus_api_query_slots = asyncio.Semaphore(0)

    async with _client(application) as client:
        response = await client.get(f"{BASE}/api/v1/query", params={"query": "up"})

    assert response.status_code == 503
    assert "Refresh the dashboard less often" in response.json()["error"]


async def test_a_slot_is_given_back_when_the_store_fails() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("Connection refused", request=request)

    application = _application(handler)
    async with _client(application) as client:
        for _ in range(prometheus_api.PROMETHEUS_API_CONCURRENT_QUERIES + 1):
            response = await client.get(f"{BASE}/api/v1/query", params={"query": "up"})
            assert response.status_code == 502

    slots: asyncio.Semaphore = application.state.prometheus_api_query_slots
    assert not slots.locked()


@pytest.fixture
def traced(monkeypatch: pytest.MonkeyPatch) -> list[tuple[int, str]]:
    """Every failure the routes trace, answered with a report id."""
    calls: list[tuple[int, str]] = []

    async def trace(request, *, status_code: int, message: str) -> str:
        calls.append((status_code, message))
        return "___probe___-report"

    monkeypatch.setattr(prometheus_api, "trace_answered_failure", trace)
    return calls


async def test_a_failure_of_its_own_is_traced_and_names_its_error_report(
    traced: list[tuple[int, str]],
) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("Connection refused", request=request)

    async with _client(_application(handler)) as client:
        response = await client.get(f"{BASE}/api/v1/query", params={"query": "up"})

    assert response.status_code == 502
    assert response.json()["error"].endswith("\nReport: ___probe___-report")
    assert traced[0][0] == 502
    assert "Connection refused" in traced[0][1]


async def test_the_stores_error_answer_is_traced_and_names_its_error_report(
    traced: list[tuple[int, str]],
) -> None:
    refusal = {"status": "error", "errorType": "bad_data", "error": 'cannot parse "sum("'}

    async with _client(_application(lambda request: httpx.Response(422, json=refusal))) as client:
        response = await client.get(f"{BASE}/api/v1/query", params={"query": "sum("})

    assert response.status_code == 422
    assert response.json() == {
        "status": "error",
        "errorType": "bad_data",
        "error": 'cannot parse "sum("\nReport: ___probe___-report',
    }
    assert traced == [(422, 'The metrics store answered HTTP 422: cannot parse "sum("')]


async def test_a_successful_read_is_not_traced(traced: list[tuple[int, str]]) -> None:
    async with _client(
        _application(lambda request: httpx.Response(200, json={"status": "success", "data": []}))
    ) as client:
        response = await client.get(f"{BASE}/api/v1/labels")

    assert response.status_code == 200
    assert traced == []
