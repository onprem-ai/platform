"""A smoke test check's outcome: its reason, its delivery to the series, and its message.

- The reason: the API gateway's own rejection reason where it refused, the smoke
  test's own word where no refusal came back.
- The samples: held and sent again while the metrics store cannot take them.
- The message of a failed check: redacted, bounded, coalesced, and within retention.
- ``operator_message``, which this module keeps beside the crop: the one layout
  every operator message on the control plane is rendered with.
"""

import ast
import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path

import httpx
import pytest
import sqlalchemy as sa

from control_plane.models import ControlPlaneSettingsRow, SmokeTestFailureRow
from control_plane.smoke_test_failures import (
    DEFAULT_ERROR_MESSAGE_MAX_CHARACTERS,
    SmokeTestFailure,
    bounded_error_message,
    enforce_smoke_test_failure_retention,
    operator_message,
    record_smoke_test_failure,
)
from control_plane.smoke_test_reasons import (
    API_GATEWAY_REASON_BY_CODE,
    REASON_CONNECTION_FAILED,
    REASON_CONNECTION_LOST,
    REASON_EMPTY_ANSWER,
    REASON_ENGINE_ERROR,
    REASON_TIMEOUT,
    reason_of_answer,
)
from control_plane.smoke_tests import (
    SmokeTestRequest,
    SmokeTestSeriesWriter,
    run_smoke_test,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

_REQUEST = SmokeTestRequest(
    request_target="default:openai", path="/v1/chat/completions", headers={}, body={}
)


async def _run(handler) -> object:
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        return await run_smoke_test(client, "http://api-gateway:8080", "___probe___key", _REQUEST)


# --- the operator layout -------------------------------------------------------------


def test_operator_message_lays_out_what_cause_and_fix() -> None:
    """The one layout of an operator message (DEVELOPMENT.md, "Error messages:
    layout, length and cropping"): the first line says what failed, the Cause
    keyword line follows with the reason, one line per cause, and the Fix
    keyword line holds the first numbered step, every further step numbered and
    aligned under the keyword's text."""
    message = operator_message(
        "Could not reach the registry.",
        [
            "connection reset by peer",
            "no proxy is set. This install uses proxy.example.com:3128.",
        ],
        [
            "Set the proxy in /etc/systemd/system/docker.service.d/http-proxy.conf",
            "systemctl daemon-reload",
            "systemctl restart docker",
        ],
    )
    assert message == (
        "Could not reach the registry.\n"
        "Cause:   connection reset by peer\n"
        "         no proxy is set. This install uses proxy.example.com:3128.\n"
        "Fix:     1. Set the proxy in /etc/systemd/system/docker.service.d/http-proxy.conf\n"
        "         2. systemctl daemon-reload\n"
        "         3. systemctl restart docker"
    )


def test_operator_message_names_the_report_when_one_was_written() -> None:
    """The Report line rides last, with the error report's id, only when the
    caller passes one: the message of a failure that wrote no report carries no
    Report line to point nowhere."""
    with_report = operator_message(
        "The check failed.",
        ["the connection was refused"],
        ["Run the check again"],
        report_id="___probe___-report",
    )
    assert with_report.split("\n")[-1] == "Report:  ___probe___-report"
    without_report = operator_message(
        "The check failed.",
        ["the connection was refused"],
        ["Run the check again"],
    )
    assert "Report:" not in without_report


def test_an_operator_message_without_a_cause_or_a_fix_is_refused() -> None:
    """The layout requires both: a message that states no reason, or no next
    step, is a defect, refused here rather than rendered half-laid-out."""
    with pytest.raises(ValueError, match="always states its Cause and its Fix"):
        operator_message("The check failed.", [], ["Run the check again"])
    with pytest.raises(ValueError, match="always states its Cause and its Fix"):
        operator_message("The check failed.", ["the connection was refused"], [])


# --- the reason -------------------------------------------------------------------


def _gateway_rejection_reasons() -> dict[str, str]:
    """``RejectionReason``'s (error code, metrics label) pairs, read from the API
    gateway's source: the two planes are separate packages, so the pin is textual."""
    source = (
        Path(__file__).resolve().parents[3] / "api-gateway/api_gateway/gateway_metrics.py"
    ).read_text(encoding="utf-8")
    tree = ast.parse(source)
    pairs: dict[str, str] = {}
    for node in ast.walk(tree):
        if isinstance(node, ast.ClassDef) and node.name == "RejectionReason":
            for statement in node.body:
                if isinstance(statement, ast.Assign) and isinstance(statement.value, ast.Tuple):
                    _error_type, error_code, metrics_label = (
                        element.value  # type: ignore[attr-defined]
                        for element in statement.value.elts
                    )
                    pairs[error_code] = metrics_label
    assert pairs, "RejectionReason was not found in the API gateway's source"
    return pairs


def test_the_reason_map_is_the_api_gateways_own_vocabulary() -> None:
    gateway = _gateway_rejection_reasons()
    for code, label in API_GATEWAY_REASON_BY_CODE.items():
        assert gateway.get(code) == label, f"{code} is not the API gateway's {label}"
    # Every code the API gateway can answer a test request with is mapped. The
    # client-disconnect code is the gateway's view of our own timeout; the KV cache
    # code is defined there but refused by nothing.
    unmapped = set(gateway) - set(API_GATEWAY_REASON_BY_CODE)
    assert unmapped == {"client_disconnected", "kv_cache_utilization_exceeded"}


@pytest.mark.parametrize(
    ("body", "reason"),
    [
        ('{"error": {"message": "m", "type": "model_not_available", '
         '"code": "model_not_available"}}', "model_not_available"),
        # The Anthropic shape carries the exact code beside its coarser type.
        ('{"type": "error", "error": {"type": "overloaded_error", "message": "m", '
         '"code": "ttft_deadline_exceeded"}}', "ttft_deadline"),
        ('{"error": {"message": "m", "code": "revoked_api_key"}}', "revoked_api_key"),
        # An engine's own error body: its code is not the API gateway's.
        ('{"error": {"message": "CUDA out of memory", "code": 500}}', REASON_ENGINE_ERROR),
        ('{"object": "error", "message": "max_tokens too large"}', REASON_ENGINE_ERROR),
        ("Internal Server Error", REASON_ENGINE_ERROR),
    ],
)
def test_an_answer_is_classified_by_the_api_gateways_code(body: str, reason: str) -> None:
    assert reason_of_answer(body) == reason


async def test_a_refused_answer_carries_its_reason_and_complete_body() -> None:
    body = '{"error": {"message": "no replica for m", "code": "model_not_available"}}'
    outcome = await _run(lambda request: httpx.Response(503, text=body))
    assert outcome.ok is False
    assert outcome.status_code == 503
    assert outcome.reason == "model_not_available"
    assert outcome.error_message == f"HTTP 503: {body}"
    assert outcome.latency_ms is not None


async def test_a_passing_check_has_no_reason_and_no_message() -> None:
    outcome = await _run(
        lambda request: httpx.Response(
            200, json={"choices": [{"message": {"role": "assistant", "content": "Hello"}}]}
        )
    )
    assert (outcome.ok, outcome.reason, outcome.error_message) == (True, None, None)


@pytest.mark.parametrize(
    ("path", "answer"),
    [
        # A reasoning model's short cap ends inside its reasoning: it works.
        ("/v1/chat/completions", {"choices": [{"message": {"content": None, "reasoning": "We need to"}}]}),
        ("/v1/chat/completions", {"choices": [{"message": {"content": None, "reasoning_content": "Hmm"}}]}),
        ("/v1/messages", {"content": [{"type": "thinking", "thinking": "We need to respond"}]}),
        ("/v1/messages", {"content": [{"type": "text", "text": "Hello"}]}),
    ],
)
async def test_an_answer_with_content_or_reasoning_passes(path: str, answer: dict) -> None:
    request = SmokeTestRequest(request_target="default:openai", path=path, headers={}, body={})
    async with httpx.AsyncClient(
        transport=httpx.MockTransport(lambda _: httpx.Response(200, json=answer))
    ) as client:
        outcome = await run_smoke_test(client, "http://api-gateway:8080", "___probe___key", request)
    assert outcome.ok is True, outcome.error_message


@pytest.mark.parametrize(
    ("path", "body"),
    [
        ("/v1/chat/completions", '{"choices": []}'),
        ("/v1/chat/completions", '{"choices": [{"message": {"content": "  ", "reasoning": null}}]}'),
        ("/v1/messages", '{"content": []}'),
        ("/v1/chat/completions", "not json"),
    ],
)
async def test_a_2xx_answer_without_generated_text_fails_as_an_empty_answer(
    path: str, body: str
) -> None:
    request = SmokeTestRequest(request_target="default:openai", path=path, headers={}, body={})
    async with httpx.AsyncClient(
        transport=httpx.MockTransport(lambda _: httpx.Response(200, text=body))
    ) as client:
        outcome = await run_smoke_test(client, "http://api-gateway:8080", "___probe___key", request)
    assert outcome.ok is False
    assert outcome.reason == REASON_EMPTY_ANSWER
    assert outcome.status_code == 200
    assert outcome.latency_ms is not None
    # The operator sees what came back, not only that it was empty.
    assert body in outcome.error_message
    assert "no generated text" in outcome.error_message


_EMBEDDINGS_REQUEST = SmokeTestRequest(
    request_target="default:openai-embeddings", path="/v1/embeddings", headers={}, body={}
)


async def _run_embeddings(status: int, body: str) -> object:
    async with httpx.AsyncClient(
        transport=httpx.MockTransport(lambda _: httpx.Response(status, text=body))
    ) as client:
        return await run_smoke_test(
            client, "http://api-gateway:8080", "___probe___key", _EMBEDDINGS_REQUEST
        )


@pytest.mark.parametrize(
    "body",
    [
        '{"object": "list", "data": [{"object": "embedding", "index": 0, '
        '"embedding": [0.01, -0.2, 3]}], "model": "m"}',
        # A declared smoke test may ask for base64-encoded vectors.
        '{"data": [{"embedding": "AACAPwAAAEA="}]}',
    ],
)
async def test_an_embeddings_answer_with_a_vector_passes(body: str) -> None:
    outcome = await _run_embeddings(200, body)
    assert (outcome.ok, outcome.reason, outcome.error_message) == (True, None, None)


@pytest.mark.parametrize(
    "body",
    [
        '{"data": []}',
        '{"data": [{"embedding": []}]}',
        '{"data": [{"embedding": [null, 0.1]}]}',
        '{"data": [{"embedding": [true]}]}',
        '{"data": [{"embedding": "  "}]}',
        '{"object": "list"}',
        # The engine's refusal of a chat request, sent with HTTP 200: no vector.
        '{"error":{"message":"The model does not support Embeddings API",'
        '"type":"BadRequestError","param":null,"code":400}}',
        "not json",
    ],
)
async def test_a_2xx_embeddings_answer_without_a_vector_fails_as_an_empty_answer(
    body: str,
) -> None:
    outcome = await _run_embeddings(200, body)
    assert outcome.ok is False
    assert outcome.reason == REASON_EMPTY_ANSWER
    assert outcome.status_code == 200
    assert outcome.latency_ms is not None
    # The operator sees what came back and where the vector was looked for.
    assert body in outcome.error_message
    assert "data[0].embedding" in outcome.error_message


async def test_an_empty_2xx_embeddings_body_names_the_empty_body() -> None:
    outcome = await _run_embeddings(200, "")
    assert outcome.reason == REASON_EMPTY_ANSWER
    assert outcome.error_message == "HTTP 200 with an empty body"


async def test_a_refused_embeddings_request_is_classified_like_any_other_answer() -> None:
    body = '{"error": {"message": "no replica for m", "code": "model_not_available"}}'
    outcome = await _run_embeddings(503, body)
    assert (outcome.ok, outcome.reason) == (False, "model_not_available")
    assert outcome.error_message == f"HTTP 503: {body}"


async def test_a_passthrough_api_answer_is_judged_by_its_status_only() -> None:
    request = SmokeTestRequest(
        request_target="declared:/ocr", path="/paddleocr/ocr", headers={}, body={}
    )
    async with httpx.AsyncClient(
        transport=httpx.MockTransport(lambda _: httpx.Response(200, json={"result": []}))
    ) as client:
        outcome = await run_smoke_test(client, "http://api-gateway:8080", "___probe___key", request)
    assert outcome.ok is True


@pytest.mark.parametrize(
    ("error", "reason"),
    [
        (httpx.ReadTimeout("timed out"), REASON_TIMEOUT),
        (httpx.ConnectError("connection refused"), REASON_CONNECTION_FAILED),
        (httpx.ConnectTimeout("connect timed out"), REASON_CONNECTION_FAILED),
        (httpx.RemoteProtocolError("peer closed connection"), REASON_CONNECTION_LOST),
    ],
)
async def test_no_answer_is_the_smoke_tests_own_reason_without_a_latency(
    error: httpx.HTTPError, reason: str
) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise error

    outcome = await _run(handler)
    assert outcome.reason == reason
    assert outcome.status_code is None
    assert outcome.latency_ms is None, "no answer has no response time, never an invented one"
    assert str(error) in outcome.error_message
    assert type(error).__name__ in outcome.error_message


# --- the series writer --------------------------------------------------------------


async def test_samples_the_store_could_not_take_are_sent_again_with_the_next_check() -> None:
    received: list[str] = []
    refuse = True

    def handler(request: httpx.Request) -> httpx.Response:
        if refuse:
            return httpx.Response(503, text="storage is overloaded")
        received.append(request.content.decode())
        return httpx.Response(204)

    writer = SmokeTestSeriesWriter(
        import_url="http://victoria-metrics:8428/api/v1/import/prometheus",
        client=httpx.AsyncClient(transport=httpx.MockTransport(handler)),
    )
    try:
        await writer.write("first 0 1\n")
        await writer.write("second 1 2\n")
        assert writer.pending_payloads == 2
        refuse = False
        await writer.write("third 1 3\n")
    finally:
        await writer.aclose()
    assert received == ["first 0 1\nsecond 1 2\nthird 1 3\n"], "oldest first, in one batch"
    assert writer.pending_payloads == 0


async def test_an_unreachable_store_holds_samples_and_logs_the_reason(caplog) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("connection refused")

    writer = SmokeTestSeriesWriter(
        import_url="http://victoria-metrics:8428/api/v1/import/prometheus",
        client=httpx.AsyncClient(transport=httpx.MockTransport(handler)),
    )
    try:
        await writer.write("first 0 1\n")
    finally:
        await writer.aclose()
    assert writer.pending_payloads == 1
    assert "connection refused" in caplog.text
    assert "held and sent again" in caplog.text


async def test_past_the_bound_the_oldest_checks_go_and_the_loss_is_reported(
    caplog, monkeypatch
) -> None:
    import control_plane.smoke_tests as smoke_tests

    monkeypatch.setattr(smoke_tests, "MAX_PENDING_PAYLOADS", 2)
    received: list[str] = []
    refuse = True

    def handler(request: httpx.Request) -> httpx.Response:
        if refuse:
            return httpx.Response(503, text="overloaded")
        received.append(request.content.decode())
        return httpx.Response(204)

    writer = SmokeTestSeriesWriter(
        import_url="http://victoria-metrics:8428/api/v1/import/prometheus",
        client=httpx.AsyncClient(transport=httpx.MockTransport(handler)),
    )
    try:
        for index in range(3):
            await writer.write(f"check{index} 1 {index}\n")
        refuse = False
        await writer.flush()
    finally:
        await writer.aclose()
    assert received == ["check1 1 1\ncheck2 1 2\n"]
    assert "the 1 oldest check(s) were lost" in caplog.text


# --- the failures table -------------------------------------------------------------


@pytest.fixture
async def sessions(tmp_path: Path):
    engine, session_factory = await create_sqlite_sessions(tmp_path / "failures.sqlite")
    try:
        yield session_factory
    finally:
        await engine.dispose()


def _failure(
    *,
    occurred_at: datetime,
    error_message: str = "HTTP 503: no replica for model m (request req-1a2b3c)",
    routing_model_id: str = "m",
    inference_service_id: str = "svc-1",
    reason: str = "model_not_available",
) -> SmokeTestFailure:
    return SmokeTestFailure(
        inference_service_id=inference_service_id,
        routing_model_id=routing_model_id,
        request_target="default:openai",
        reason=reason,
        status_code=503,
        error_message=error_message,
        occurred_at=occurred_at,
    )


async def _record(sessions, *failures: SmokeTestFailure) -> None:
    for failure in failures:
        async with sessions() as session:
            await record_smoke_test_failure(session, failure)
            await session.commit()


async def _rows(sessions) -> list[SmokeTestFailureRow]:
    async with sessions() as session:
        return list(
            (
                await session.scalars(
                    sa.select(SmokeTestFailureRow).order_by(SmokeTestFailureRow.occurred_at)
                )
            ).all()
        )


async def test_the_same_failure_again_is_one_row_counting_its_occurrences(sessions) -> None:
    start = datetime(2026, 9, 30, 12, 0, tzinfo=UTC)
    await _record(
        sessions,
        _failure(occurred_at=start),
        # The same failure, its per-request id and time different.
        _failure(
            occurred_at=start + timedelta(minutes=1),
            error_message="HTTP 503: no replica for model m (request req-9f8e7d)",
        ),
        _failure(occurred_at=start + timedelta(minutes=2)),
    )
    [row] = await _rows(sessions)
    assert row.occurrence_count == 3
    assert row.occurred_at.replace(tzinfo=UTC) == start
    assert row.last_occurred_at.replace(tzinfo=UTC) == start + timedelta(minutes=2)
    assert row.reason == "model_not_available"


async def test_messages_that_differ_only_in_numbers_are_one_failure(sessions) -> None:
    """Numbers, ids, and times differ per request; the failure is the same."""
    start = datetime(2026, 9, 30, 12, 0, tzinfo=UTC)
    await _record(
        sessions,
        _failure(occurred_at=start, error_message="HTTP 503: queue full (41 waiting)"),
        _failure(
            occurred_at=start + timedelta(minutes=1),
            error_message="HTTP 503: queue full (57 waiting)",
        ),
    )
    [row] = await _rows(sessions)
    assert row.occurrence_count == 2
    assert row.error_message == "HTTP 503: queue full (57 waiting)", "the newest wording"


async def test_a_different_failure_is_its_own_row(sessions) -> None:
    start = datetime(2026, 9, 30, 12, 0, tzinfo=UTC)
    await _record(
        sessions,
        _failure(occurred_at=start),
        _failure(
            occurred_at=start + timedelta(minutes=1),
            reason="upstream_failure",
            error_message="HTTP 502: the inference node closed the connection",
        ),
        _failure(occurred_at=start + timedelta(minutes=2), inference_service_id="svc-2"),
    )
    assert len(await _rows(sessions)) == 3


async def test_a_stored_message_is_redacted() -> None:
    message = bounded_error_message(
        "HTTP 401: Authorization: Bearer sk-live-abcdef0123456789 was refused",
        DEFAULT_ERROR_MESSAGE_MAX_CHARACTERS,
    )
    assert "sk-live-abcdef0123456789" not in message
    assert "was refused" in message, "everything but the secret survives"


def test_a_long_message_keeps_its_beginning_and_its_end_within_the_limit() -> None:
    message = "HEAD " + "x" * 30_000 + " Traceback: CUDA out of memory"
    bounded = bounded_error_message(message, 10_000)
    assert len(bounded) <= 10_000
    assert bounded.startswith("HEAD ")
    assert bounded.endswith("CUDA out of memory"), "the end is where the exception is"
    assert "characters removed to fit the 10000-character limit" in bounded


async def test_the_configured_message_length_applies(sessions) -> None:
    async with sessions() as session:
        session.add(
            ControlPlaneSettingsRow(
                singleton_key=1, smoke_test_failure_error_message_max_characters=500
            )
        )
        await session.commit()
    await _record(
        sessions,
        _failure(occurred_at=datetime.now(UTC), error_message="e" * 5_000),
    )
    [row] = await _rows(sessions)
    assert len(row.error_message) <= 500


async def test_retention_drops_old_rows_then_bounds_each_model_then_the_total(sessions) -> None:
    now = datetime(2026, 9, 30, 12, 0, tzinfo=UTC)
    async with sessions() as session:
        session.add(
            ControlPlaneSettingsRow(
                singleton_key=1,
                smoke_test_failure_retention_days=30,
                smoke_test_failure_max_count=4,
                smoke_test_failure_max_count_per_routing_model=2,
            )
        )
        await session.commit()
    await _record(
        sessions,
        _failure(occurred_at=now - timedelta(days=31), error_message="ancient"),
        *[
            _failure(occurred_at=now - timedelta(minutes=minute), error_message=f"a {word}")
            for minute, word in ((1, "one"), (2, "two"), (3, "three"))
        ],
        *[
            _failure(
                occurred_at=now - timedelta(minutes=10 + minute),
                error_message=f"b {word}",
                routing_model_id="other",
            )
            for minute, word in ((1, "one"), (2, "two"))
        ],
        _failure(
            occurred_at=now - timedelta(minutes=30),
            error_message="c1",
            routing_model_id="third",
        ),
    )
    async with sessions() as session:
        deleted = await enforce_smoke_test_failure_retention(session, now)
        await session.commit()
    kept = sorted(row.error_message for row in await _rows(sessions))
    # "ancient" is past 30 days, "a three" past the per-model 2, "c1" past the total 4.
    assert kept == ["a one", "a two", "b one", "b two"]
    assert deleted == 3


async def test_retention_defaults_apply_without_a_settings_row(sessions) -> None:
    now = datetime.now(UTC)
    await _record(
        sessions,
        _failure(occurred_at=now - timedelta(days=31), error_message="old"),
        _failure(occurred_at=now, error_message="new"),
    )
    async with sessions() as session:
        await enforce_smoke_test_failure_retention(session, now)
        await session.commit()
    assert [row.error_message for row in await _rows(sessions)] == ["new"]
    assert uuid.UUID(str((await _rows(sessions))[0].smoke_test_failure_id))


# --- the decisions check --------------------------------------------------------------


def _decisions_request():
    from control_plane.smoke_tests import build_decisions_smoke_test_request

    return build_decisions_smoke_test_request("jev-27b-vl")


async def _run_decisions(handler) -> object:
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        return await run_smoke_test(client, "http://api-gateway:8080", "___probe___key", _decisions_request())


def test_the_decisions_check_asks_one_unambiguous_predicate() -> None:
    request = _decisions_request()
    assert (request.request_target, request.path) == ("default:decisions", "/v1/decisions")
    assert request.body["model"] == "jev-27b-vl"
    assert [question["type"] for question in request.body["questions"]] == ["predicate"]


async def test_a_confident_yes_passes_the_decisions_check() -> None:
    outcome = await _run_decisions(
        lambda _: httpx.Response(200, json={"answers": [{"type": "predicate", "probability": 0.998}]})
    )
    assert (outcome.ok, outcome.reason) == (True, None)


@pytest.mark.parametrize(
    ("answer", "problem"),
    [
        ({"answers": [{"type": "predicate", "probability": 0.41}]}, "probability of yes of 0.410, below 0.9"),
        ({"answers": []}, "not a Decisions API predicate answer"),
        ({"answers": [{"type": "predicate", "probability": 3}]}, "not a number from 0 to 1"),
    ],
)
async def test_a_wrong_or_malformed_decision_fails_with_the_reason(answer, problem) -> None:
    from control_plane.smoke_test_reasons import REASON_WRONG_DECISION

    outcome = await _run_decisions(lambda _: httpx.Response(200, json=answer))
    assert (outcome.ok, outcome.reason, outcome.status_code) == (False, REASON_WRONG_DECISION, 200)
    assert problem in outcome.error_message


def test_a_decision_model_gets_a_decisions_check_beside_its_main_one() -> None:
    from control_plane.ai_deploy_profiles import AiDeployApis
    from control_plane.smoke_tests import SmokeTestRunner, _ServiceTarget

    def target(decisions: bool):
        apis = AiDeployApis.model_validate(
            {
                "routing_model_id": "m",
                "openai": {
                    "container": "inference",
                    "port": 8080,
                    "endpoints": ["POST /v1/chat/completions"],
                },
            }
        )
        return _ServiceTarget(
            inference_service_id="svc", routing_model_id="m", model_catalog_id="c",
            deploy_profile_path="p", api_entries=apis.entries(),
            decisions=decisions,
        )

    runner = SmokeTestRunner.__new__(SmokeTestRunner)
    assert [r.request_target for r in runner._requests_for(target(True))] == ["default:openai", "default:decisions"]
    assert [r.request_target for r in runner._requests_for(target(False))] == ["default:openai"]
