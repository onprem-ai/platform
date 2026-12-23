"""A benchmark is refused on a replica clients use, not on every replica the API gateway
can route to (issue #132)."""

from typing import Any

import pytest

from control_plane.replica_benchmarks.client_traffic import recent_client_traffic
from tests.control_plane.test_replica_benchmark_chosen_levels import _start
from tests.control_plane.test_replica_benchmark_ocr_start import (  # noqa: F401 (the fixture)
    REPLICA_ID,
    StartHarness,
    harness,
)

LAST_REQUEST_AT = 1_797_000_000.0
WORKLOADS = ["mixed-load/1.1.0"]


class FakeQueries:
    """A metrics store that answers how many requests ended and when the last one did."""

    def __init__(self, requests: float | None, failure: str | None = None) -> None:
        self.requests = requests
        self.failure = failure
        self.asked: list[str] = []

    async def instant_query(self, query: str, **_options: Any) -> list[dict[str, Any]]:
        self.asked.append(query)
        if self.failure is not None:
            raise RuntimeError(self.failure)
        if not self.requests:
            return []
        value = LAST_REQUEST_AT if "tlast_change" in query else self.requests
        return [{"metric": {}, "value": [LAST_REQUEST_AT, str(value)]}]


def _use(monkeypatch: pytest.MonkeyPatch, queries: FakeQueries | None) -> None:
    from control_plane.main import fastapi_app

    monkeypatch.setattr(fastapi_app.state, "victoria_metrics_queries", queries, raising=False)


async def test_a_routable_replica_nobody_calls_is_measured(
    harness: StartHarness, monkeypatch: pytest.MonkeyPatch  # noqa: F811
) -> None:
    harness.routable = True
    _use(monkeypatch, FakeQueries(None))
    response = await _start(harness, workloads=WORKLOADS)
    assert response.status_code == 200, response.text
    assert len(harness.sent) == 1


async def test_a_replica_clients_use_is_refused_with_how_many_and_when(
    harness: StartHarness, monkeypatch: pytest.MonkeyPatch  # noqa: F811
) -> None:
    harness.routable = True
    _use(monkeypatch, FakeQueries(42))
    refused = await _start(harness, workloads=WORKLOADS)
    assert refused.status_code == 409
    detail = refused.json()["detail"]
    assert "42 client requests in the last 15 minutes, the last one at 2026-12-11T" in detail
    assert "measure_while_serving_clients set to true" in detail
    assert harness.sent == []

    accepted = await _start(harness, workloads=WORKLOADS, measure_while_serving_clients=True)
    assert accepted.status_code == 200, accepted.text


@pytest.mark.parametrize(
    ("queries", "reason"),
    [(None, "no metrics store configured"), (FakeQueries(None, failure="HTTP 503: ___probe___"), "HTTP 503: ___probe___")],
)
async def test_unknown_traffic_is_never_read_as_no_traffic(
    harness: StartHarness, monkeypatch: pytest.MonkeyPatch, queries: FakeQueries | None, reason: str  # noqa: F811
) -> None:
    harness.routable = True
    _use(monkeypatch, queries)
    refused = await _start(harness, workloads=WORKLOADS)
    assert refused.status_code == 409
    assert "it is not known whether clients use" in refused.json()["detail"]
    assert reason in refused.json()["detail"]
    assert harness.sent == []


async def test_the_control_planes_own_requests_are_not_clients() -> None:
    queries = FakeQueries(None)
    traffic = await recent_client_traffic(queries, REPLICA_ID)  # type: ignore[arg-type]
    assert traffic.requests == 0 and traffic.last_request_at is None
    for query in queries.asked:
        assert f'inference_service_replica_id="{REPLICA_ID}"' in query
        assert 'api_gateway_key_name!~"service-smoke-test|service-playground|' in query
