"""The operator-action series writer: the samples the model test request rule
suppresses on, written on deploy, restart, and undeploy.

The contract under test is the exact line the rule joins on -- the series
name, the action vocabulary, the routing model id label, and the escapes --
plus the loud-but-never-fatal failure path: a failed write logs its complete
reason and costs one suppression window, never the action's own record.
"""

from types import SimpleNamespace

import httpx
import pytest

from control_plane.operator_actions import (
    ACTION_DEPLOY,
    SERIES,
    OperatorActionSeriesWriter,
    record_operator_action,
)


@pytest.fixture
def written() -> list[tuple[httpx.Request, bytes]]:
    """Every POST the writer made: (request, body)."""
    recorded: list[tuple[httpx.Request, bytes]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        recorded.append((request, request.read()))
        return httpx.Response(204)

    return recorded, handler


def _writer(handler, status: int = 204) -> OperatorActionSeriesWriter:
    def sized(request: httpx.Request) -> httpx.Response:
        response = handler(request)
        response.status_code = status
        return response

    return OperatorActionSeriesWriter(
        import_url="http://victoria-metrics:8428/api/v1/import/prometheus",
        client=httpx.AsyncClient(transport=httpx.MockTransport(sized)),
    )


class TestWriter:
    async def test_one_action_writes_one_sample_with_the_rule_labels(self, written) -> None:
        recorded, handler = written
        writer = _writer(handler)
        try:
            await writer.record(ACTION_DEPLOY, "qwen3.8-27b")
        finally:
            await writer.aclose()
        assert len(recorded) == 1
        request, body = recorded[0]
        assert str(request.url) == (
            "http://victoria-metrics:8428/api/v1/import/prometheus"
        )
        assert body.decode() == (
            f'{SERIES}{{action="deploy",routing_model_id="qwen3.8-27b"}} 1\n'
        )

    async def test_label_values_are_escaped(self, written) -> None:
        recorded, handler = written
        writer = _writer(handler)
        try:
            await writer.record(ACTION_DEPLOY, 'weird"model\\name')
        finally:
            await writer.aclose()
        _request, body = recorded[0]
        assert 'routing_model_id="weird\\"model\\\\name"' in body.decode()

    async def test_an_error_status_is_loud_and_not_fatal(self, written, caplog) -> None:
        recorded, handler = written
        writer = _writer(handler, status=500)
        try:
            await writer.record(ACTION_DEPLOY, "qwen3.8-27b")
        finally:
            await writer.aclose()
        assert len(recorded) == 1
        assert any("HTTP 500" in message for message in caplog.messages)

    async def test_a_transport_failure_is_loud_and_not_fatal(self, caplog) -> None:
        def refuse(request: httpx.Request) -> httpx.Response:
            raise httpx.ConnectError("the metric store is unreachable")

        writer = OperatorActionSeriesWriter(
            import_url="http://victoria-metrics:8428/api/v1/import/prometheus",
            client=httpx.AsyncClient(transport=httpx.MockTransport(refuse)),
        )
        try:
            await writer.record(ACTION_DEPLOY, "qwen3.8-27b")
        finally:
            await writer.aclose()
        assert any("ConnectError" in message for message in caplog.messages)


class TestRecordFromAHandler:
    @staticmethod
    def _request_with(writer: object | None) -> SimpleNamespace:
        state = SimpleNamespace(operator_action_series_writer=writer)
        return SimpleNamespace(app=SimpleNamespace(state=state))

    async def test_it_records_through_the_state_writer(self, written) -> None:
        recorded, handler = written
        writer = _writer(handler)
        try:
            request = self._request_with(writer)
            await record_operator_action(request, ACTION_DEPLOY, "qwen3.8-27b")
        finally:
            await writer.aclose()
        assert len(recorded) == 1

    async def test_no_writer_writes_nothing_quietly(self, written) -> None:
        recorded, _handler = written
        request = self._request_with(None)
        await record_operator_action(request, ACTION_DEPLOY, "qwen3.8-27b")
        assert recorded == []

    async def test_no_routing_model_id_writes_nothing_quietly(self, written) -> None:
        recorded, handler = written
        writer = _writer(handler)
        try:
            request = self._request_with(writer)
            await record_operator_action(request, ACTION_DEPLOY, None)
        finally:
            await writer.aclose()
        assert recorded == []
