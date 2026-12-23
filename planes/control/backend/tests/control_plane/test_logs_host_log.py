"""logs/read of a log of an inference node's machine: the node's own service, the kernel
and the out-of-memory daemon, read from the node on request over a time window, and what
a running replica prints, read from the node the replica runs on.

These tests pin the request's shape, that the node is asked for exactly the window and
log named, that the grep options apply to its answer, and that every failure reaches the
operator with its complete reason: an offline node, a node that does not answer, and the
node's own refusal. A secret in a line never reaches the answer.
"""

from __future__ import annotations

import re
from typing import Any
import uuid
from collections.abc import Callable
from datetime import UTC, datetime

import pytest
from google.protobuf.timestamp_pb2 import Timestamp
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.error_reports.domain import REFUSAL_CODE_HEADER
from control_plane.host_log_read.broker import HostLogReadBroker
from control_plane.host_log_read.domain import (
    HOST_LOG_READ_MAXIMUM_BYTES,
    HOST_LOG_READ_MAXIMUM_LINES,
    OOM_DAEMON_NOT_INSTALLED_CODE,
    PERMISSION_DENIED_CODE,
    READ_FAILED_CODE,
    REPLICA_OUTPUT_UNAVAILABLE_CODE,
    REQUEST_INVALID_CODE,
)
from control_plane.models import (
    DeploymentPlanRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
)
from control_plane.permissions import Role
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.accounts import account
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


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

SINCE = "2026-12-01T07:45:00Z"
UNTIL = "2026-12-01T08:00:00Z"
OBSERVED_AT = datetime(2026, 12, 1, 8, 0, 5, tzinfo=UTC)

KERNEL_LINES = [
    "2026-12-01T07:51:43.000000Z earlyoom[811]: sending SIGKILL to process 3515806",
    "2026-12-01T07:51:52.000000Z kernel: Out of memory: Killed process 1540464 (systemd)",
    "2026-12-01T07:52:33.000000Z kernel: Out of memory: Killed process 3051524 (VLLM::Worker_TP)",
    "2026-12-01T07:53:00.000000Z kernel: NVRM: Xid 79",
]

REPLICA_ID = "___probe___-replica"
REPLICA_LINES = [
    "2026-12-01T07:51:43.000000Z vllm: INFO: 3 requests running",
    "2026-12-01T07:51:44.000000Z router: listening",
    "2026-12-01T07:51:45.000000Z vllm: ERROR: a request was preempted",
]

Answer = Callable[[pb.HostLogReadRequest], pb.InferenceNodeMessage]


def _observed_at() -> Timestamp:
    timestamp = Timestamp()
    timestamp.FromDatetime(OBSERVED_AT)
    return timestamp


def answered(
    lines: list[str], *, cropped: bool = False, units: list[str] | None = None
) -> Answer:
    def answer(request: pb.HostLogReadRequest) -> pb.InferenceNodeMessage:
        return pb.InferenceNodeMessage(
            host_log_read_result=pb.HostLogReadResult(
                request_id=request.request_id,
                observed_at=_observed_at(),
                lines=lines,
                cropped=cropped,
                units=units or [],
            )
        )

    return answer


def refused(code: str, message: str) -> Answer:
    def answer(request: pb.HostLogReadRequest) -> pb.InferenceNodeMessage:
        return pb.InferenceNodeMessage(
            host_log_read_result=pb.HostLogReadResult(
                request_id=request.request_id,
                observed_at=_observed_at(),
                error=pb.ErrorDetail(code=code, message=message),
            )
        )

    return answer


class FakeManagementService:
    """Stands in for the management service; answers from inside the send, as the
    inbound loop delivers an answer relative to the request that prompted it."""

    def __init__(self, broker: HostLogReadBroker) -> None:
        self._broker = broker
        self.answer: Answer | None = None
        self.accepts = True
        self.requests: list[pb.HostLogReadRequest] = []

    def send_host_log_read_request(
        self, inference_node_id: uuid.UUID, host_log_read_request: pb.HostLogReadRequest
    ) -> bool:
        del inference_node_id
        if not self.accepts:
            return False
        self.requests.append(host_log_read_request)
        if self.answer is not None:
            self._broker.resolve(self.answer(host_log_read_request))
        return True


class Harness:
    def __init__(
        self, client: AsyncClient, inference_node_id: uuid.UUID, node: FakeManagementService
    ) -> None:
        self.client = client
        self.inference_node_id = inference_node_id
        self.node = node

    async def read_replica(self, replica_id: str | None = None, **options):
        body = {
            "log": {"inference_service_replica_id": replica_id or REPLICA_ID},
            **options,
        }
        return await self.client.post("/api/v1/logs/read", json=body)

    async def read(self, host_log: str = "kernel", **options):
        body = {
            "log": {"inference_node_id": str(self.inference_node_id), "host_log": host_log},
            "since": SINCE,
            "until": UNTIL,
            **options,
        }
        return await self.client.post("/api/v1/logs/read", json=body)


@pytest.fixture
async def harness(tmp_path, monkeypatch):
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "host-log.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    now = datetime.now(UTC)
    async with sessions() as session:
        session.add(
            DeploymentPlanRow(
                deployment_plan_digest="tree-___probe___",
                deployment_plan_format_version=1,
                stored_at=now,
            )
        )
        session.add(
            DesiredInferenceServiceRow(
                deployed_profile_snapshot_digest="tree-" + "0" * 64,
                deploy_profile_digest="tree-" + "0" * 64,
                inference_service_id="___probe___-service",
                model_catalog_id="___probe___-catalog",
                deploy_profile_path="___probe___-profile",
                requested_at=now,
                deploy_request_id=uuid.uuid4(),
            )
        )
        await session.flush()
        session.add(
            DesiredInferenceServiceReplicaRow(
                inference_service_replica_id=REPLICA_ID,
                inference_service_id="___probe___-service",
                inference_node_id=inference_node_id,
                deployment_plan_digest="tree-___probe___",
                requested_at=now,
            )
        )
        await session.commit()

    async def override_get_session():
        async with sessions() as session:
            yield session

    broker = HostLogReadBroker()
    node = FakeManagementService(broker)
    fastapi_app.dependency_overrides[get_session] = override_get_session
    fastapi_app.dependency_overrides[require_user] = lambda: account("___probe___-a", Role.VIEWER)
    previous_service = getattr(fastapi_app.state, "inference_management_service", None)
    previous_broker = getattr(fastapi_app.state, "host_log_read_broker", None)
    fastapi_app.state.inference_management_service = node
    fastapi_app.state.host_log_read_broker = broker
    transport = ASGITransport(app=fastapi_app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        yield Harness(client, inference_node_id, node)
    fastapi_app.state.inference_management_service = previous_service
    fastapi_app.state.host_log_read_broker = previous_broker
    fastapi_app.dependency_overrides.clear()
    await engine.dispose()


async def test_the_node_is_asked_for_the_named_log_and_window_at_its_own_bounds(
    harness: Harness,
) -> None:
    harness.node.answer = answered(KERNEL_LINES)

    response = await harness.read("kernel")

    assert response.status_code == 200, response.text
    (sent,) = harness.node.requests
    assert sent.host_log == pb.HOST_LOG_KERNEL
    assert sent.since.ToDatetime(tzinfo=UTC) == datetime(2026, 12, 1, 7, 45, tzinfo=UTC)
    assert sent.until.ToDatetime(tzinfo=UTC) == datetime(2026, 12, 1, 8, 0, tzinfo=UTC)
    assert sent.max_lines == HOST_LOG_READ_MAXIMUM_LINES
    assert sent.max_bytes == HOST_LOG_READ_MAXIMUM_BYTES
    answer = response.json()
    assert [line["text"] for line in map(_parts, answer["lines"])] == KERNEL_LINES
    assert answer["log"] == {
        "inference_service_replica_id": None,
        "console_log_stream_id": None,
        "inference_node_id": str(harness.inference_node_id),
        "host_log": "kernel",
    }
    assert answer["log_starts_at"].startswith("2026-12-01T07:45:00")
    assert answer["log_ends_at"].startswith("2026-12-01T08:00:00")
    assert answer["truncated"] is False


async def test_each_host_log_name_is_its_contract_value(harness: Harness) -> None:
    harness.node.answer = answered([], units=["earlyoom.service"])
    for name, value in (
        ("inference-node-service", pb.HOST_LOG_INFERENCE_NODE_SERVICE),
        ("kernel", pb.HOST_LOG_KERNEL),
        ("oom-daemon", pb.HOST_LOG_OOM_DAEMON),
    ):
        response = await harness.read(name)
        assert response.status_code == 200, response.text
        assert harness.node.requests[-1].host_log == value
    assert response.json()["units"] == ["earlyoom.service"]


async def test_the_grep_options_apply_to_the_nodes_lines(harness: Harness) -> None:
    harness.node.answer = answered(KERNEL_LINES)

    response = await harness.read("kernel", pattern="Killed process", tail_lines=1)

    answer = response.json()
    assert [line["text"] for line in map(_parts, answer["lines"])] == [KERNEL_LINES[2]]
    assert answer["matched_line_count"] == 2
    # A pattern can match the time at the start of the line, like grep on a journal.
    by_time = (await harness.read("kernel", pattern="T07:53")).json()
    assert [line["text"] for line in map(_parts, by_time["lines"])] == [KERNEL_LINES[3]]


async def test_a_window_the_node_cropped_says_to_narrow_it(harness: Harness) -> None:
    harness.node.answer = answered(KERNEL_LINES, cropped=True)

    answer = (await harness.read("kernel")).json()

    assert answer["truncated"] is True
    assert "oldest lines of the window" in answer["truncation_reason"]
    assert "narrower window" in answer["truncation_reason"]


async def test_a_full_tail_of_a_cropped_window_misses_nothing(harness: Harness) -> None:
    """The node leaves out the oldest lines; the last two asked for are all there."""
    harness.node.answer = answered(KERNEL_LINES, cropped=True)

    full = (await harness.read("kernel", tail_lines=2)).json()
    short = (await harness.read("kernel", tail_lines=100)).json()

    assert (full["truncated"], full["truncation_reason"], len(full["lines"])) == (False, None, 2)
    assert short["truncated"] is True


async def test_a_secret_in_a_line_never_reaches_the_answer(harness: Harness) -> None:
    secret = "ONPRM-ABCDE-FGHIJ-KLMNO-PQRST-UVWXY"
    harness.node.answer = answered(
        [f"2026-12-01T07:50:00.000000Z onprem-ai-node[42]: license {secret} Bearer sekrit-token-1"]
    )

    response = await harness.read("inference-node-service")

    assert response.status_code == 200
    assert secret not in response.text
    assert "sekrit-token-1" not in response.text


async def test_a_node_refusal_reaches_the_operator_with_its_complete_reason(
    harness: Harness,
) -> None:
    reason = (
        "The kernel log was not read.\nCause: the inference node's service account onprem-ai "
        "may not read the system journal: it is not in the systemd-journal group.\nFix: 1. Run "
        "the install command from Servers, Add Inference Node on this machine again, with "
        "--if-installed reinstall: it lets the inference node read the system journal"
    )
    harness.node.answer = refused(PERMISSION_DENIED_CODE, reason)

    response = await harness.read("kernel")

    assert response.status_code == 409
    assert response.headers[REFUSAL_CODE_HEADER] == PERMISSION_DENIED_CODE
    detail = response.json()["detail"]
    assert PERMISSION_DENIED_CODE in detail
    assert "--if-installed reinstall" in detail


async def test_no_oom_daemon_is_an_expected_refusal_not_an_empty_log(harness: Harness) -> None:
    harness.node.answer = refused(
        OOM_DAEMON_NOT_INSTALLED_CODE,
        "No out-of-memory daemon (earlyoom, systemd-oomd) is installed on this machine.",
    )

    response = await harness.read("oom-daemon")

    assert response.status_code == 409
    assert "earlyoom" in response.json()["detail"]


async def test_a_reader_that_failed_is_a_bad_gateway_with_its_reason(harness: Harness) -> None:
    harness.node.answer = refused(READ_FAILED_CODE, "journalctl failed: Too many open files")

    response = await harness.read("kernel")

    assert response.status_code == 502
    assert "Too many open files" in response.json()["detail"]


async def test_an_offline_node_is_told_in_operator_words(harness: Harness) -> None:
    harness.node.accepts = False

    response = await harness.read("kernel")

    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "not connected" in detail
    assert "Servers" in detail
    assert "management stream" not in detail


async def test_an_unknown_node_is_404_and_nothing_is_sent(harness: Harness) -> None:
    response = await harness.client.post(
        "/api/v1/logs/read",
        json={
            "log": {"inference_node_id": str(uuid.uuid4()), "host_log": "kernel"},
            "since": SINCE,
        },
    )

    assert response.status_code == 404
    assert harness.node.requests == []


@pytest.mark.parametrize(
    ("body", "says"),
    [
        ({"log": {"host_log": "kernel"}, "since": SINCE}, "inference_node_id and host_log"),
        ({"log": {"inference_node_id": "NODE"}, "since": SINCE}, "inference_node_id and host_log"),
        ({"log": {"inference_node_id": "NODE", "host_log": "kernel"}}, "give since"),
        (
            {
                "log": {"inference_node_id": "NODE", "host_log": "kernel"},
                "since": "2026-12-01T07:45:00",
            },
            "time zone offset",
        ),
        (
            {
                "log": {"inference_node_id": "NODE", "host_log": "kernel"},
                "since": UNTIL,
                "until": SINCE,
            },
            "ends before it starts",
        ),
        (
            {"log": {"console_log_stream_id": str(uuid.uuid4())}, "since": SINCE},
            "since and until apply to",
        ),
        (
            {
                "log": {
                    "console_log_stream_id": str(uuid.uuid4()),
                    "inference_node_id": "NODE",
                    "host_log": "kernel",
                },
                "since": SINCE,
            },
            "log names one log",
        ),
        ({"log": {"inference_node_id": "NODE", "host_log": "dmesg"}, "since": SINCE}, "kernel"),
    ],
)
async def test_a_request_of_the_wrong_shape_is_refused_saying_why(
    harness: Harness, body: dict, says: str
) -> None:
    log = dict(body["log"])
    if log.get("inference_node_id") == "NODE":
        log["inference_node_id"] = str(harness.inference_node_id)
    response = await harness.client.post("/api/v1/logs/read", json={**body, "log": log})

    assert response.status_code == 422
    assert says in response.text
    assert harness.node.requests == []


async def test_an_error_report_submitter_may_not_read_a_host_log(harness: Harness) -> None:
    from control_plane.main import fastapi_app

    fastapi_app.dependency_overrides[require_user] = lambda: account(
        "___probe___-b", Role.ERROR_REPORT_SUBMITTER
    )
    response = await harness.read("kernel")

    assert response.status_code == 403
    assert "inference-node-logs:read" in response.text
    assert harness.node.requests == []


async def test_a_replicas_newest_output_is_read_without_a_window(harness: Harness) -> None:
    harness.node.answer = answered(REPLICA_LINES)

    response = await harness.read_replica(pattern="error", ignore_case=True, tail_lines=5)

    assert response.status_code == 200, response.text
    (sent,) = harness.node.requests
    assert sent.host_log == pb.HOST_LOG_INFERENCE_SERVICE_REPLICA_OUTPUT
    assert sent.inference_service_replica_id == REPLICA_ID
    assert not sent.HasField("since") and not sent.HasField("until")
    answer = response.json()
    (line,) = map(_parts, answer["lines"])
    assert (line["line_number"], line["text"]) == (
        3,
        REPLICA_LINES[2],
    )
    assert answer["log_starts_at"] is None
    assert datetime.fromisoformat(answer["log_ends_at"]) == OBSERVED_AT


async def test_a_replicas_output_is_read_over_a_window(harness: Harness) -> None:
    harness.node.answer = answered(REPLICA_LINES, cropped=True)

    response = await harness.read_replica(since=SINCE, until=UNTIL)

    assert response.status_code == 200, response.text
    (sent,) = harness.node.requests
    assert sent.since.ToDatetime(tzinfo=UTC) == datetime(2026, 12, 1, 7, 45, tzinfo=UTC)
    assert sent.until.ToDatetime(tzinfo=UTC) == datetime(2026, 12, 1, 8, 0, tzinfo=UTC)
    assert response.json()["truncated"] is True


async def test_a_replica_that_is_not_deployed_is_named_and_nothing_is_sent(
    harness: Harness,
) -> None:
    response = await harness.read_replica("___probe___-gone")

    assert response.status_code == 404
    assert "___probe___-gone" in response.json()["detail"]
    assert "logs/list" in response.json()["detail"]
    assert harness.node.requests == []


async def test_the_nodes_reason_for_no_output_reaches_the_caller(harness: Harness) -> None:
    harness.node.answer = refused(
        REPLICA_OUTPUT_UNAVAILABLE_CODE,
        "The replica's output was not read.\nCause: nothing of it runs right now.",
    )

    response = await harness.read_replica()

    assert response.status_code == 409
    assert response.headers[REFUSAL_CODE_HEADER] == REPLICA_OUTPUT_UNAVAILABLE_CODE
    assert "nothing of it runs right now" in response.json()["detail"]


async def test_a_node_of_an_earlier_release_is_answered_with_the_update_step(
    harness: Harness,
) -> None:
    harness.node.answer = refused(
        REQUEST_INVALID_CODE, "No log was read.\nCause: the request names no start of its window."
    )

    response = await harness.read_replica()

    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "Fix: update the inference node under Servers" in detail
    assert "names no start" not in detail


async def test_a_replica_cannot_be_named_together_with_another_log(harness: Harness) -> None:
    response = await harness.client.post(
        "/api/v1/logs/read",
        json={"log": {"inference_service_replica_id": REPLICA_ID, "host_log": "kernel"}},
    )

    assert response.status_code == 422
    assert "log names one log" in response.text
