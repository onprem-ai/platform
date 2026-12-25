"""logs/list and logs/read: the logs there are, like ls /var/log, and one log read the
way grep, head and tail read a file. These tests pin the options' meaning against the
tools they are named after, the limits of an answer, and that every refusal says what
to do next."""

from __future__ import annotations

import re
from typing import Any
import uuid
from datetime import UTC, datetime, timedelta

import pytest
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.console_logs.archive import console_log_archive_object_key
from control_plane.database import get_session
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.logs import (
    LOG_READ_MAXIMUM_LINES,
    LogSelector,
    ReadLogRequest,
    _numbered,
    _select,
)
from control_plane.models import ConsoleLogStreamRow
from control_plane.permissions import Role
from tests.control_plane.replica_deploy_record_test_support import deploy_record
from tests.control_plane.test_mcp_endpoint import MAXIMUM_DEFAULT_ANSWER_CHARACTERS
from tests.control_plane.accounts import account
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_console_log_archive import assert_operator_words


def _parts(line: str) -> dict[str, Any]:
    """One answered line, written like ``grep -n``, as its parts."""
    found = re.match(r"(\d+)([:-])(?:\[([^\]]+)\] )?(.*)", line, re.DOTALL)
    assert found is not None, line
    return {
        "line_number": int(found.group(1)),
        "is_match": found.group(2) == ":",
        "output_source": found.group(3),
        "text": found.group(4),
    }

DEPLOYMENT = "CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_DEPLOYMENT"
FOLLOWED = "CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_OUTPUT"

#: A vLLM start-up as the inference node keeps it: each line prefixed with its container.
VLLM_START = "\n".join(
    [
        "[inference] INFO Starting vLLM API server",
        "[inference] INFO Loading weights took 12.41 seconds",
        "[inference] INFO Model loading took 18.5 GiB memory and 14.2 seconds",
        "[inference] INFO Graph capturing finished in 9 secs, took 0.98 GiB",
        "[inference] INFO Available KV cache memory: 29.0 GiB",
        "[inference] INFO GPU KV cache size: 1,080,000 tokens",
        "[inference] WARNING Error rate is high",
        "[inference] INFO Application startup complete.",
    ]
) + "\n"


class Harness:
    def __init__(self, client: AsyncClient, sessions, inference_node_id: uuid.UUID, object_store):
        self.client = client
        self.sessions = sessions
        self.inference_node_id = inference_node_id
        self.object_store: MemoryDocumentObjectStore = object_store

    async def kept_log(
        self,
        text: str | None,
        *,
        source: str = DEPLOYMENT,
        replica: str = "___probe___-replica-1",
        started_at: datetime | None = None,
        finished: bool = True,
        reason: str | None = None,
        outcome: str = "SUCCEEDED",
    ) -> uuid.UUID:
        console_log_stream_id = uuid.uuid4()
        object_key = console_log_archive_object_key(console_log_stream_id)
        data = text.encode() if text is not None else None
        if data is not None:
            await self.object_store.write_object(object_key, data)
        started = started_at or datetime.now(UTC)
        async with self.sessions() as session:
            session.add(
                ConsoleLogStreamRow(
                    console_log_stream_id=str(console_log_stream_id),
                    inference_node_id=self.inference_node_id,
                    console_log_source=source,
                    operation_reference=replica,
                    started_at=started,
                    start_observed=True,
                    finished_at=started + timedelta(minutes=2) if finished else None,
                    outcome=f"CONSOLE_LOG_STREAM_OUTCOME_{outcome}" if finished else None,
                    archive_object_key=object_key if data is not None else None,
                    archive_byte_size=len(data) if data is not None else None,
                    archive_sha256="a" * 64 if data is not None else None,
                    archive_unavailable_reason=reason,
                )
            )
            await session.commit()
        return console_log_stream_id

    async def read(self, console_log_stream_id: uuid.UUID, **options) -> dict:
        response = await self.client.post(
            "/api/v1/logs/read",
            json={"log": {"console_log_stream_id": str(console_log_stream_id)}, **options},
        )
        assert response.status_code == 200, response.text
        return response.json()


@pytest.fixture
async def harness(tmp_path, monkeypatch):
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "logs.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    object_store = MemoryDocumentObjectStore()

    async def override_get_session():
        async with sessions() as session:
            yield session

    fastapi_app.dependency_overrides[get_session] = override_get_session
    fastapi_app.dependency_overrides[require_user] = lambda: account("___probe___-a", Role.VIEWER)
    fastapi_app.state.document_object_store = object_store
    async with AsyncClient(transport=ASGITransport(app=fastapi_app), base_url="http://test") as client:
        yield Harness(client, sessions, inference_node_id, object_store)
    fastapi_app.dependency_overrides.clear()
    await engine.dispose()


def _texts(answer: dict) -> list[str]:
    return [line["text"] for line in map(_parts, answer["lines"])]


# --------------------------------------------------------------------------------------
# logs/read: the tools' meaning
# --------------------------------------------------------------------------------------


async def test_without_options_it_reads_every_line_like_cat(harness: Harness) -> None:
    log = await harness.kept_log(VLLM_START)
    answer = await harness.read(log)
    assert len(answer["lines"]) == 8
    first = _parts(answer["lines"][0])
    assert first == {
        "line_number": 1,
        "output_source": "inference",
        "text": "INFO Starting vLLM API server",
        "is_match": True,
    }
    assert answer["matched_line_count"] == 8
    assert answer["scanned_line_count"] == 8
    assert answer["truncated"] is False and answer["truncation_reason"] is None
    assert answer["log_starts_at"] is not None and answer["log_ends_at"] is not None


async def test_a_pattern_selects_lines_like_grep_e(harness: Harness) -> None:
    log = await harness.kept_log(VLLM_START)
    answer = await harness.read(log, pattern=r"KV cache (memory|size)")
    assert _texts(answer) == [
        "INFO Available KV cache memory: 29.0 GiB",
        "INFO GPU KV cache size: 1,080,000 tokens",
    ]
    assert [line["line_number"] for line in map(_parts, answer["lines"])] == [5, 6]
    assert answer["matched_line_count"] == 2


async def test_ignore_case_and_invert_match_are_grep_i_and_grep_v(harness: Harness) -> None:
    log = await harness.kept_log(VLLM_START)
    assert _texts(await harness.read(log, pattern="error")) == []
    assert _texts(await harness.read(log, pattern="error", ignore_case=True)) == [
        "WARNING Error rate is high"
    ]
    inverted = await harness.read(log, pattern="INFO", invert_match=True)
    assert _texts(inverted) == ["WARNING Error rate is high"]


async def test_the_pattern_matches_the_text_not_the_process_prefix(harness: Harness) -> None:
    log = await harness.kept_log(VLLM_START)
    assert _texts(await harness.read(log, pattern=r"^\[inference\]")) == []
    assert len((await harness.read(log, pattern="^INFO"))["lines"]) == 7


async def test_tail_after_a_pattern_is_grep_then_tail(harness: Harness) -> None:
    """"pattern": "INFO", "tail_lines": 2 is grep INFO | tail -n 2."""
    log = await harness.kept_log(VLLM_START)
    answer = await harness.read(log, pattern="INFO", tail_lines=2)
    assert _texts(answer) == [
        "INFO GPU KV cache size: 1,080,000 tokens",
        "INFO Application startup complete.",
    ]
    assert answer["matched_line_count"] == 7
    # Two lines were asked for and answered: nothing is missing.
    assert answer["truncated"] is False and answer["truncation_reason"] is None


async def test_head_without_a_pattern_is_head_n(harness: Harness) -> None:
    log = await harness.kept_log(VLLM_START)
    answer = await harness.read(log, head_lines=2)
    assert [line["line_number"] for line in map(_parts, answer["lines"])] == [1, 2]


async def test_context_lines_are_grep_c_and_are_marked(harness: Harness) -> None:
    log = await harness.kept_log(VLLM_START)
    answer = await harness.read(log, pattern="Graph capturing", context_lines=1)
    assert [(line["line_number"], line["is_match"]) for line in map(_parts, answer["lines"])] == [
        (3, False),
        (4, True),
        (5, False),
    ]


async def test_overlapping_context_is_shown_once(harness: Harness) -> None:
    log = await harness.kept_log(VLLM_START)
    answer = await harness.read(log, pattern="KV cache", context_lines=2)
    assert [line["line_number"] for line in map(_parts, answer["lines"])] == [3, 4, 5, 6, 7, 8]
    assert [line["line_number"] for line in map(_parts, answer["lines"]) if line["is_match"]] == [5, 6]


async def test_tail_with_context_keeps_the_context_of_the_last_matches(harness: Harness) -> None:
    """At most tail_lines * (1 + 2 * context_lines) lines: here 1 * 3."""
    log = await harness.kept_log(VLLM_START)
    answer = await harness.read(log, pattern="INFO", tail_lines=1, context_lines=1)
    assert [(line["line_number"], line["is_match"]) for line in map(_parts, answer["lines"])] == [
        (7, False),
        (8, True),
    ]


async def test_a_line_without_a_process_prefix_has_none(harness: Harness) -> None:
    log = await harness.kept_log("plain line\n[engine] from the engine\n")
    answer = await harness.read(log)
    assert [line["output_source"] for line in map(_parts, answer["lines"])] == [None, "engine"]
    assert _texts(answer) == ["plain line", "from the engine"]


# --------------------------------------------------------------------------------------
# logs/read: limits, paging and refusals
# --------------------------------------------------------------------------------------


async def test_a_long_answer_is_cut_and_after_line_number_reads_on(harness: Harness) -> None:
    total = 300
    log = await harness.kept_log("".join(f"line {number}\n" for number in range(1, total + 1)))
    first = await harness.read(log)
    assert 0 < len(first["lines"]) < total
    assert "tail_lines" in first["truncation_reason"]
    assert first["truncated"] is True
    last = _parts(first["lines"][-1])["line_number"]
    assert f"after_line_number {last}" in first["truncation_reason"]
    assert first["matched_line_count"] == total

    rest = await harness.read(log, after_line_number=last)
    assert _parts(rest["lines"][0])["line_number"] == last + 1
    assert _parts(rest["lines"][-1])["text"] == f"line {total}"
    assert rest["truncated"] is False


async def test_without_a_number_of_lines_the_answer_stays_short(harness: Harness) -> None:
    log = await harness.kept_log("".join(f"{number} {'x' * 150}\n" for number in range(1, 5001)))
    short = await harness.client.post(
        "/api/v1/logs/read", json={"log": {"console_log_stream_id": str(log)}}
    )
    assert len(short.text) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS
    asked = await harness.read(log, head_lines=1000)
    assert len(asked["lines"]) == 1000 and asked["truncated"] is False
    whole = await harness.read(log, head_lines=LOG_READ_MAXIMUM_LINES)
    assert "256 KiB" in whole["truncation_reason"]


async def test_a_line_longer_than_the_answer_is_still_answered(harness: Harness) -> None:
    log = await harness.kept_log("x" * 20_000 + "\nlast\n")
    first = await harness.read(log)
    assert len(first["lines"]) == 1 and "after_line_number 1" in first["truncation_reason"]
    assert _texts(await harness.read(log, after_line_number=1)) == ["last"]


async def test_tail_of_a_long_log_reads_its_end(harness: Harness) -> None:
    log = await harness.kept_log("".join(f"line {number}\n" for number in range(1, 10_001)))
    answer = await harness.read(log, tail_lines=3)
    assert _texts(answer) == ["line 9998", "line 9999", "line 10000"]


async def test_head_and_tail_together_are_refused(harness: Harness) -> None:
    log = await harness.kept_log(VLLM_START)
    response = await harness.client.post(
        "/api/v1/logs/read",
        json={"log": {"console_log_stream_id": str(log)}, "head_lines": 1, "tail_lines": 1},
    )
    assert response.status_code == 422
    assert "head_lines and tail_lines cannot be given together" in response.text


async def test_a_pattern_that_does_not_compile_says_why(harness: Harness) -> None:
    log = await harness.kept_log(VLLM_START)
    response = await harness.client.post(
        "/api/v1/logs/read",
        json={"log": {"console_log_stream_id": str(log)}, "pattern": "KV (cache"},
    )
    assert response.status_code == 422
    detail = response.json()["detail"]
    assert "is not a regular expression" in detail and "escaping" in detail


async def test_a_pattern_that_backtracks_without_end_is_refused(harness: Harness) -> None:
    log = await harness.kept_log("x" * 5000 + "\n")
    response = await harness.client.post(
        "/api/v1/logs/read",
        json={"log": {"console_log_stream_id": str(log)}, "pattern": "(x+x+)+y"},
    )
    assert response.status_code == 422
    assert "took too long" in response.json()["detail"]


async def test_a_log_that_was_not_kept_says_why(harness: Harness) -> None:
    removed = await harness.kept_log(None, reason="It was removed to keep the newest 1000 logs.")
    response = await harness.client.post(
        "/api/v1/logs/read", json={"log": {"console_log_stream_id": str(removed)}}
    )
    assert response.status_code == 404
    assert "removed to keep the newest 1000 logs" in response.json()["detail"]

    running = await harness.kept_log(None, finished=False)
    response = await harness.client.post(
        "/api/v1/logs/read", json={"log": {"console_log_stream_id": str(running)}}
    )
    assert response.status_code == 404
    assert "still running" in response.json()["detail"]

    unknown = await harness.client.post(
        "/api/v1/logs/read", json={"log": {"console_log_stream_id": str(uuid.uuid4())}}
    )
    assert unknown.status_code == 404
    assert "logs/list answers the logs there are" in unknown.json()["detail"]
    for detail in (response.json()["detail"], unknown.json()["detail"]):
        assert_operator_words(detail)


async def test_a_log_gone_from_object_storage_says_why(harness: Harness) -> None:
    log = await harness.kept_log(VLLM_START)
    await harness.object_store.delete_prefix("console-log-archives/")
    response = await harness.client.post(
        "/api/v1/logs/read", json={"log": {"console_log_stream_id": str(log)}}
    )
    assert response.status_code == 404
    assert "no longer in object storage" in response.json()["detail"]


# --------------------------------------------------------------------------------------
# logs/list
# --------------------------------------------------------------------------------------


async def test_list_answers_the_logs_newest_first_with_a_selector_for_read(
    harness: Harness,
) -> None:
    older = await harness.kept_log(VLLM_START, started_at=datetime.now(UTC) - timedelta(days=2))
    newer = await harness.kept_log(
        "update\n", source="CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE", replica=""
    )
    response = await harness.client.post("/api/v1/logs/list", json={})
    assert response.status_code == 200
    logs = response.json()["logs"]
    assert [entry["log"]["console_log_stream_id"] for entry in logs] == [str(newer), str(older)]
    deployment = logs[1]
    assert deployment["kind"] == "inference-service-replica-deployment"
    assert deployment["inference_service_replica_id"] == "___probe___-replica-1"
    assert deployment["readable"] is True and deployment["unreadable_reason"] is None
    assert "KV cache" in deployment["description"]
    one = await harness.client.post("/api/v1/logs/list", json={"limit": 1})
    assert (len(one.json()["logs"]), one.json()["total"]) == (1, 2)
    assert logs[0]["kind"] == "node-software-update"
    assert logs[0]["inference_service_replica_id"] is None

    answer = await harness.read(uuid.UUID(deployment["log"]["console_log_stream_id"]), head_lines=1)
    assert _parts(answer["lines"][0])["line_number"] == 1


async def test_list_filters_by_replica_node_and_time(harness: Harness) -> None:
    wanted = await harness.kept_log(VLLM_START, replica="___probe___-replica-2")
    await harness.kept_log(VLLM_START, replica="___probe___-replica-3")
    await harness.kept_log(
        VLLM_START,
        replica="___probe___-replica-2",
        started_at=datetime.now(UTC) - timedelta(days=3),
    )
    response = await harness.client.post(
        "/api/v1/logs/list",
        json={
            "inference_service_replica_id": "___probe___-replica-2",
            "since": (datetime.now(UTC) - timedelta(days=1)).isoformat(),
        },
    )
    assert [entry["log"]["console_log_stream_id"] for entry in response.json()["logs"]] == [
        str(wanted)
    ]
    other_node = await harness.client.post(
        "/api/v1/logs/list", json={"inference_node_id": str(uuid.uuid4())}
    )
    assert other_node.json()["logs"] == []


async def test_list_finds_the_failed_deployments_of_a_day_with_their_models(harness: Harness) -> None:
    day = datetime(2026, 1, 2, tzinfo=UTC)
    failed = await harness.kept_log(VLLM_START, replica="replica-1", started_at=day, outcome="FAILED")
    await harness.kept_log(VLLM_START, replica="replica-2", started_at=day)
    await harness.kept_log(
        VLLM_START, replica="replica-3", started_at=day + timedelta(days=1), outcome="FAILED"
    )
    async with harness.sessions() as session:
        session.add(deploy_record("replica-1", model="___probe___-model"))
        await session.commit()
    response = await harness.client.post(
        "/api/v1/logs/list",
        json={
            "outcome": "failed",
            "since": day.isoformat(),
            "until": (day + timedelta(days=1)).isoformat(),
        },
    )
    [entry] = response.json()["logs"]
    assert entry["log"]["console_log_stream_id"] == str(failed)
    assert entry["routing_model_id"] == "___probe___-model"
    assert entry["deploy_profile_path"] == "___probe___-hardware/___probe___-model"


async def test_list_shows_a_log_that_was_not_kept_with_the_reason(harness: Harness) -> None:
    await harness.kept_log(None, reason="It was removed to keep the newest 1000 logs.")
    (entry,) = (await harness.client.post("/api/v1/logs/list", json={})).json()["logs"]
    assert entry["readable"] is False
    assert "removed to keep the newest 1000 logs" in entry["unreadable_reason"]


async def test_list_leaves_out_a_followed_output_which_is_never_kept(harness: Harness) -> None:
    await harness.kept_log(None, source=FOLLOWED, finished=False)
    response = await harness.client.post("/api/v1/logs/list", json={})
    assert response.json()["logs"] == []


async def test_list_needs_a_time_zone_on_since(harness: Harness) -> None:
    response = await harness.client.post("/api/v1/logs/list", json={"since": "2026-11-08T10:00:00"})
    assert response.status_code == 422
    assert "time zone offset" in response.text


# --------------------------------------------------------------------------------------
# Who may read
# --------------------------------------------------------------------------------------


async def test_reading_logs_needs_a_signed_in_user(harness: Harness) -> None:
    from control_plane.main import fastapi_app

    del fastapi_app.dependency_overrides[require_user]
    response = await harness.client.post("/api/v1/logs/list", json={})
    assert response.status_code == 401


async def test_an_error_report_submitter_may_not_read_logs(harness: Harness) -> None:
    from control_plane.main import fastapi_app

    fastapi_app.dependency_overrides[require_user] = lambda: account(
        "___probe___-b", Role.ERROR_REPORT_SUBMITTER
    )
    response = await harness.client.post("/api/v1/logs/list", json={})
    assert response.status_code == 403
    assert "inference-node-logs:read" in response.text


async def test_list_filters_by_kind(harness: Harness) -> None:
    await harness.kept_log(VLLM_START)
    cleanup = await harness.kept_log(
        "removed\n", source="CONSOLE_LOG_SOURCE_MODEL_IMAGE_CLEANUP", replica=""
    )
    response = await harness.client.post("/api/v1/logs/list", json={"kind": "model-image-cleanup"})
    assert [entry["log"]["console_log_stream_id"] for entry in response.json()["logs"]] == [
        str(cleanup)
    ]


async def test_invert_match_without_a_pattern_is_refused(harness: Harness) -> None:
    log = await harness.kept_log(VLLM_START)
    response = await harness.client.post(
        "/api/v1/logs/read",
        json={"log": {"console_log_stream_id": str(log)}, "invert_match": True},
    )
    assert response.status_code == 422
    assert "invert_match needs a pattern" in response.text


async def test_head_and_tail_count_from_after_line_number(harness: Harness) -> None:
    log = await harness.kept_log("".join(f"line {number}\n" for number in range(1, 11)))
    answer = await harness.read(log, after_line_number=4, head_lines=2)
    assert _texts(answer) == ["line 5", "line 6"]


_REPLICA_OUTPUT = [
    '2026-12-23T10:00:00Z engine: INFO:     172.18.0.200:41234 - "GET /health HTTP/1.1" 200 OK',
    '2026-12-23T10:00:01Z engine: INFO:     172.18.0.200:41234 - "GET /metrics HTTP/1.1" 200 OK',
    "2026-12-23T10:00:02Z engine: srv log_server_r: request: GET /health 172.18.0.200 200",
    '2026-12-23T10:00:03Z engine: INFO:     172.18.0.200:41234 - "GET /health HTTP/1.1" 503 Service Unavailable',
    "2026-12-23T10:00:04Z engine: srv log_server_r: request: GET /health 172.18.0.200 503",
    "2026-12-23T10:00:05Z engine: request 200 is preempted",
]


def _replica_read(**fields: Any) -> ReadLogRequest:
    return ReadLogRequest(
        log=LogSelector(inference_service_replica_id="___probe___-replica-1"), **fields
    )


async def test_answered_health_checks_are_left_out_and_counted_and_failed_ones_stay() -> None:
    selection = await _select(_numbered(_REPLICA_OUTPUT), _replica_read(tail_lines=3))

    assert [line.line_number for line in selection.kept] == [4, 5, 6]
    assert selection.health_check_lines_left_out == 3
    assert selection.matched_line_count == 3
    assert selection.scanned_line_count == 6


async def test_a_pattern_reads_the_health_checks_too() -> None:
    selection = await _select(_numbered(_REPLICA_OUTPUT), _replica_read(pattern="."))

    assert len(selection.kept) == 6
    assert selection.health_check_lines_left_out == 0
