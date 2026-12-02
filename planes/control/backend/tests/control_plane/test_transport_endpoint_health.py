"""The inference node transport endpoint's health check: one error report per streak of
failures, the endpoint's own reason in it, a recovery that ends the streak, and an
operator message without internal component names.

control_plane/transport_endpoint_health.py.
"""

import httpx
import pytest

from control_plane import transport_endpoint_health
from control_plane.transport_endpoint_health import (
    TRANSPORT_ENDPOINT_UNHEALTHY_CODE,
    TransportEndpointHealthCheck,
)


class _Endpoint:
    """A scripted endpoint: each check answers the next scripted response."""

    def __init__(self) -> None:
        self.answers: list[httpx.Response | Exception] = []
        self.requests: list[str] = []

    def handle(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(str(request.url))
        answer = self.answers.pop(0)
        if isinstance(answer, Exception):
            raise answer
        return answer


@pytest.fixture
def endpoint() -> _Endpoint:
    return _Endpoint()


@pytest.fixture
def reports(monkeypatch) -> list[dict]:
    written: list[dict] = []

    async def record(**kwargs) -> str:
        written.append(kwargs)
        return f"___probe___-report-{len(written)}"

    monkeypatch.setattr(transport_endpoint_health, "record_error_report", record)
    return written


@pytest.mark.asyncio
async def test_a_streak_of_failures_writes_one_report_and_a_recovery_ends_it(
    endpoint: _Endpoint, reports: list[dict]
) -> None:
    endpoint.answers = [
        httpx.Response(200, text="ok\n"),
        httpx.Response(503, text="the certificate writer has not delivered this endpoint's certificates"),
        httpx.Response(503, text="the certificate writer has not delivered this endpoint's certificates"),
        httpx.ConnectError("connection refused"),
        httpx.Response(503, text="still not"),
        httpx.Response(200, text="ok\n"),
        httpx.ConnectError("connection refused"),
        httpx.ConnectError("connection refused"),
    ]
    async with httpx.AsyncClient(transport=httpx.MockTransport(endpoint.handle)) as client:
        check = TransportEndpointHealthCheck(client)
        assert await check.run_once() is None
        # One failed check is not yet a report: a starting control plane's first check
        # may run before the endpoint's container is up.
        assert await check.run_once() is None
        first = await check.run_once()
        assert first == "___probe___-report-1"
        assert await check.run_once() is None
        assert await check.run_once() is None
        assert len(reports) == 1
        assert await check.run_once() is None
        assert await check.run_once() is None
        second = await check.run_once()
        assert second == "___probe___-report-2"
    assert len(reports) == 2
    assert endpoint.requests[0] == "http://inference-node-transport-endpoint:8460/healthz"
    error = reports[0]["error"]
    assert error.code == TRANSPORT_ENDPOINT_UNHEALTHY_CODE
    assert error.retryable is True
    # The endpoint's own reason reaches the report, with the next step.
    assert "has not delivered this endpoint's certificates" in error.message
    assert "Restart the control plane" in error.message
    assert "connection refused" in reports[1]["error"].message


@pytest.mark.asyncio
async def test_one_failed_check_at_start_writes_no_report(
    endpoint: _Endpoint, reports: list[dict]
) -> None:
    """The control plane's containers start together: a backend instance's first check
    can run before the endpoint's container resolves, and the next one finds it up."""
    endpoint.answers = [
        httpx.ConnectError("[Errno -3] Temporary failure in name resolution"),
        httpx.Response(200, text="ok\n"),
    ]
    async with httpx.AsyncClient(transport=httpx.MockTransport(endpoint.handle)) as client:
        check = TransportEndpointHealthCheck(client)
        assert await check.run_once() is None
        assert not check.healthy
        assert await check.run_once() is None
        assert check.healthy
    assert reports == []


@pytest.mark.asyncio
async def test_the_operator_message_names_no_internal_component(endpoint: _Endpoint) -> None:
    endpoint.answers = [httpx.ConnectError("refused"), httpx.Response(500, text="x")]
    async with httpx.AsyncClient(transport=httpx.MockTransport(endpoint.handle)) as client:
        for _ in range(2):
            reason = await transport_endpoint_health.transport_endpoint_unhealthy_reason(client)
            assert reason is not None
            for internal in ("transport endpoint", "edge proxy", "inner TLS", "WebSocket", "lifecycle manager"):
                assert internal not in reason
            assert "inference node" in reason


def _node(node_id: str, *, current: dict | None, ended: list[dict] | None = None) -> dict:
    return {"inference_node_id": node_id, "current": current, "ended": ended or []}


def _connection(**facts) -> dict:
    return {
        "opened_at": "2026-10-11T06:33:22Z",
        "requests_sent": 120,
        "requests_failed": 0,
        "requests_in_flight": 0,
        "failed_in_a_row": 0,
        "takes_requests": True,
        **facts,
    }


@pytest.mark.asyncio
async def test_failing_tunnel_requests_write_one_report_per_node_and_streak(
    endpoint: _Endpoint, reports: list[dict]
) -> None:
    node = "___probe___-node-1"
    failing = _connection(
        requests_failed=3,
        failed_in_a_row=3,
        failing_since="2026-10-11T06:37:28Z",
        last_succeeded_at="2026-10-11T06:36:51Z",
        last_failure="http2: client conn not usable (this connection: ...)",
        takes_requests=False,
        unusable_at="2026-10-11T06:37:28Z",
        unusable="http2: client conn not usable",
    )
    endpoint.answers = [
        httpx.Response(200, json=[_node(node, current=_connection())]),
        httpx.Response(200, json=[_node(node, current=failing)]),
        httpx.Response(200, json=[_node(node, current=failing)]),
        httpx.Response(200, json=[_node(node, current=_connection(requests_failed=3))]),
        httpx.Response(200, json=[_node(node, current=None, ended=[failing])]),
    ]
    async with httpx.AsyncClient(transport=httpx.MockTransport(endpoint.handle)) as client:
        check = TransportEndpointHealthCheck(client)
        assert await check.check_tunnels() == []
        assert await check.check_tunnels() == ["___probe___-report-1"]
        # The streak continues: its one report stands.
        assert await check.check_tunnels() == []
        # A request succeeded: the streak ended.
        assert await check.check_tunnels() == []
        # The connection ended while its requests were failing: a new streak.
        assert await check.check_tunnels() == ["___probe___-report-2"]
    assert endpoint.requests[0] == (
        "http://inference-node-transport-endpoint:8460/inference-node/v1/tunnel/connections"
    )
    report = reports[0]
    assert report["involved_object_ids"] == {"inference_node_id": node}
    error = report["error"]
    assert error.code == "inference-api-tunnel-requests-failing"
    # The connection's facts are in the context, for support.
    assert error.context["connection_failing_since"] == "2026-10-11T06:37:28Z"
    assert error.context["connection_last_succeeded_at"] == "2026-10-11T06:36:51Z"
    assert error.context["connection_requests_failed"] == "3"
    assert error.context["connection_unusable"] == "http2: client conn not usable"
    assert error.context["connection_takes_requests"] == "False"
    # The operator message names the node and the next step, and no internals.
    assert node in error.message
    assert "Servers" in error.message
    for internal in ("http2", "tunnel", "endpoint", "client conn", "stream"):
        assert internal not in error.message.lower()
