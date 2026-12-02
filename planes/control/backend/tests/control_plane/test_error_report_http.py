"""An unexpected failure in an HTTP handler, from the operator's side (docs/architecture/error-reports.md, "Operator surfaces").

The response is a 500 that names the report, keeps the complete message in ``detail`` so
the existing frontend still shows something, and carries the frames only for someone who
is signed in. A 409 refusal of an operator command is recorded too, without changing the
409 the caller receives (error-reports.md, "What writes a report"). Which other refusals write a report is the error
trace policy's decision (docs/architecture/error-trace-policy.md).
"""

import base64
import json
import tempfile
import logging
import uuid

import pytest
from fastapi import HTTPException, status
from httpx import ASGITransport, AsyncClient
from itsdangerous import TimestampSigner
from starlette.requests import Request

from control_plane.config import settings
from control_plane.database import get_session
from control_plane.error_reports import http as http_module
from control_plane.error_reports.http import BODY_STATE_KEY, REQUEST_BODY_MAXIMUM_BYTES
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.scratch import scratch_directory_for
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.error_reports.domain import ExpectedWaitRefusal
from control_plane.error_reports.store import get_error_report, list_error_reports
from control_plane.package_store import MemoryPackageStore
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import store_account
from control_plane.permissions import Role

REPORTED_BODY = {"deploy_profile_path": "rtx6k/model-a", "password": "hunter2"}
SECRET_LOCAL_VALUE = "hunter2-in-a-local"


class UnprintableFailure(Exception):
    """A failure whose own message cannot be rendered.

    Rare, but real: a ``__str__`` that touches a half-initialised object, or a lazily
    translated message whose catalogue is missing. The operator must still get the 500 and
    the report; a handler that dies here drops the connection and the failure with it.
    """

    def __str__(self) -> str:
        raise ValueError("this exception cannot be rendered")


def fail_holding_a_local() -> None:
    """Raise from a frame that holds a secret in a local, so the frames test is not vacuous."""
    secret_local = SECRET_LOCAL_VALUE
    if secret_local:
        raise RuntimeError("boom while rendering frames")


async def chunks_of(body: bytes, chunk_bytes: int):
    """``body`` as an async iterator, so httpx streams it as many ``http.request`` messages."""
    for start in range(0, len(body), chunk_bytes):
        yield body[start : start + chunk_bytes]


def signed_session_cookie(session: dict) -> str:
    """The cookie ``SessionMiddleware`` would have written for this session.

    The inverse of ``control_plane.socketio_server._read_browser_session``: a
    signed-in caller is one whose request carries this, and nothing else makes one.
    """
    signed = TimestampSigner(application_session_secret()).sign(
        base64.b64encode(json.dumps(session).encode("utf-8"))
    )
    return signed.decode("utf-8")


def application_session_secret() -> str:
    """The secret the application's ``SessionMiddleware`` signs with.

    The middleware reads ``settings.session_secret_key`` once, when ``control_plane.main``
    is first imported -- in whichever test module imports it first, with that module's
    secret file. A cookie signed with this module's own file then fails verification
    whenever another module ran first, and every "signed-in" call silently became
    anonymous (no report, the wrong sentence). The application's own value is the one
    that verifies.
    """
    from control_plane.main import fastapi_app

    for middleware in fastapi_app.user_middleware:
        if middleware.cls.__name__ == "SessionMiddleware":
            return str(middleware.kwargs["secret_key"])
    raise AssertionError("the application has no SessionMiddleware")


def _signed_in_session(user_id: str) -> dict:
    """The session a sign-in starts, as ``control_plane.sessions.start_session`` writes it."""
    from control_plane.sessions import start_session

    session: dict = {}
    start_session(session, user_id, None)
    return session


@pytest.fixture
async def http(tmp_path, monkeypatch: pytest.MonkeyPatch):
    # The same secret every fixture in this suite writes, so the cookie this test signs is
    # the one the SessionMiddleware built at import time will accept.
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "http.sqlite")
    access_ring = ApiAccessRing()
    spawned: list[str] = []

    async def _spawn(error_report_id: str) -> None:
        spawned.append(error_report_id)

    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=access_ring,
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_spawn,
    )

    # These routes are added to the one application main.py builds, because the middleware
    # and the handlers under test are wired into that application and nowhere else. The
    # list is restored in the teardown so no other test module sees them.
    routes_before = list(fastapi_app.router.routes)

    # Four failing routes with four messages: two failures raised from one line within
    # sixty seconds would coalesce into one report, and each test here wants its own.
    @fastapi_app.post("/api/v1/testing/raise-runtime-error")
    async def _raise_runtime_error(body: dict) -> dict:
        raise RuntimeError("boom")

    @fastapi_app.post("/api/v1/testing/raise-runtime-error-for-frames")
    async def _raise_runtime_error_for_frames(body: dict) -> dict:
        fail_holding_a_local()
        return {}

    @fastapi_app.post("/api/v1/testing/raise-runtime-error-oversized")
    async def _raise_runtime_error_oversized(body: dict) -> dict:
        raise RuntimeError("boom with an oversized body")

    @fastapi_app.post("/api/v1/testing/raise-runtime-error-redacted")
    async def _raise_runtime_error_redacted(body: dict) -> dict:
        raise RuntimeError("boom with a secret in the body")

    @fastapi_app.post("/api/v1/testing/raise-http-502-for-the-status-test")
    async def _raise_http_502() -> dict:
        raise HTTPException(status_code=502, detail="the upstream service is down")

    @fastapi_app.post("/api/v1/testing/{inference_node_id}/raise")
    async def _raise_with_a_path_parameter(inference_node_id: uuid.UUID) -> dict:
        raise RuntimeError("boom for a path parameter")

    @fastapi_app.post("/api/v1/testing/raise-unprintable")
    async def _raise_unprintable() -> dict:
        raise UnprintableFailure()

    captured_states: list[dict] = []

    @fastapi_app.post("/api/v1/testing/raise-runtime-error-streamed")
    async def _raise_runtime_error_streamed(request: Request) -> dict:
        # Read the stream chunk by chunk and note which object the middleware is buffering
        # into after each one: what it retains per in-flight request, and how often it
        # rebuilds it, is the point of the test.
        buffer_identities: list[int] = []
        async for _chunk in request.stream():
            buffer_identities.append(id(request.scope["state"][BODY_STATE_KEY]))
        captured_states.append(
            {"state": request.scope["state"], "buffer_identities": buffer_identities}
        )
        raise RuntimeError("boom with a streamed body")

    @fastapi_app.post("/api/v1/testing/refuse")
    async def _refuse(body: dict) -> dict:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail="already deployed")

    @fastapi_app.post("/api/v1/testing/{inference_node_id}/refuse-naming-objects")
    async def _refuse_naming_objects(inference_node_id: uuid.UUID, body: dict) -> dict:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT, detail=str(body["detail"])
        )

    @fastapi_app.post("/api/v1/testing/refuse-while-the-node-reconnects")
    async def _refuse_while_the_node_reconnects(body: dict) -> dict:
        raise ExpectedWaitRefusal(
            "Inference node gpu-07 is not connected to the control plane right now, so it "
            "was not restarted. Check under Servers that the node shows as connected, then "
            "try again."
        )

    @fastapi_app.post("/api/v1/testing/refuse-unknown-object")
    async def _refuse_unknown_object(body: dict) -> dict:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND, detail="No inference node with id x is known."
        )

    @fastapi_app.post("/api/v1/testing/fail-explicitly")
    async def _fail_explicitly(body: dict) -> dict:
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail="the license server said no",
        )

    # raise_app_exceptions=False: Starlette's ServerErrorMiddleware sends the handler's
    # response and then re-raises, which is how uvicorn logs it; the test client must read
    # the response rather than the re-raise.
    # Every call is a signed-in operator's, unless a test clears the cookie: the error
    # trace policy writes no report for an unauthenticated request by default, and the
    # page's own calls are signed in.
    signed_in_user_id = uuid.uuid4()
    async with sessions() as session:
        await store_account(session, "___probe___operator", Role.ADMINISTRATOR, user_id=signed_in_user_id)
        await session.commit()
    async with AsyncClient(
        transport=ASGITransport(app=fastapi_app, raise_app_exceptions=False),
        base_url="http://test",
    ) as client:
        client.cookies.set(
            settings.session_cookie_name,
            signed_session_cookie(_signed_in_session(str(signed_in_user_id))),
        )
        yield client, sessions, access_ring, spawned, captured_states
    fastapi_app.router.routes[:] = routes_before
    fastapi_app.openapi_schema = None
    fastapi_app.dependency_overrides.clear()
    configure_error_reports()
    await engine.dispose()


async def test_an_unexpected_failure_answers_500_with_the_report_and_the_message(http) -> None:
    client, sessions, access_ring, spawned, _states = http
    response = await client.post("/api/v1/testing/raise-runtime-error", json=REPORTED_BODY)
    await drain_seed_tasks()

    assert response.status_code == 500
    body = response.json()
    assert uuid.UUID(body["error_report_id"]).version == 7
    assert body["detail"] == "boom"
    assert body["error"]["code"] == "unexpected-exception"
    assert body["error"]["message"] == "boom"

    async with sessions() as session:
        stored = await get_error_report(session, body["error_report_id"])
    assert stored is not None
    assert stored.operation == "POST /api/v1/testing/raise-runtime-error"
    assert stored.involved_object_ids["deploy_profile_path"] == "rtx6k/model-a"
    assert spawned == [body["error_report_id"]]
    # The handler, not the middleware, records the failed call: by the time the middleware
    # sees a response the exception has already passed it (error-reports.md, "The package").
    assert [entry.status_code for entry in access_ring.snapshot()] == [500]
    assert access_ring.snapshot()[-1].route_template == "/api/v1/testing/raise-runtime-error"


async def test_an_anonymous_500_answers_the_message_and_writes_no_report_by_default(
    http,
) -> None:
    """Anonymous: the code and the message, nothing that says where in this system the
    failure was (error-reports.md, "Operator surfaces"), and -- by the error trace policy's shipped default --
    no error report, since anyone who can reach the control plane could send one. The
    answer carries no id rather than one nothing can open."""
    client, sessions, access_ring, spawned, _states = http
    client.cookies.clear()

    response = await client.post("/api/v1/testing/raise-runtime-error", json=REPORTED_BODY)
    await drain_seed_tasks()

    assert response.status_code == 500
    body = response.json()
    assert "error_report_id" not in body
    assert body["detail"] == "boom"
    assert body["error"]["message"] == "boom"
    assert body["stack_trace"] is None
    assert body["domain"] is None
    assert body["operation"] is None
    assert body["exception_class_name"] is None
    assert body["error"]["context"] == {}
    async with sessions() as session:
        assert await list_error_reports(session) == []
    assert spawned == []
    assert [entry.status_code for entry in access_ring.snapshot()] == [500]


async def test_an_authenticated_caller_gets_the_frames(http, tmp_path) -> None:
    """A signed-in caller sees the frames; the session cookie is what makes them signed in.

    ``dependency_overrides`` does not put anything in the session, so the request carries a
    real signed session cookie for a real user row -- which is also what makes the row's
    ``username`` column meaningful.
    """
    client, sessions, _ring, _spawned, _states = http
    user_id = uuid.uuid4()
    async with sessions() as session:
        await store_account(session, "operator", Role.ADMINISTRATOR, user_id=user_id)
        await session.commit()
    client.cookies.set(
        settings.session_cookie_name,
        signed_session_cookie(_signed_in_session(str(user_id))),
    )

    response = await client.post(
        "/api/v1/testing/raise-runtime-error-for-frames", json=REPORTED_BODY
    )
    await drain_seed_tasks()
    body = response.json()
    assert "RuntimeError" in body["stack_trace"]
    assert "boom while rendering frames" in body["stack_trace"]
    # Signed in: where the failure was, as well as what it was.
    assert body["domain"] == "testing"
    assert body["operation"] == "POST /api/v1/testing/raise-runtime-error-for-frames"
    assert body["exception_class_name"] == "builtins.RuntimeError"
    # Frames only: the raising frame really does hold a secret in a local, and neither its
    # name nor its value is in the response (error-reports.md, "Operator surfaces").
    assert "secret_local" not in body["stack_trace"]

    # The package is where the locals do live, so that is where the assertion has to be
    # made: the name is kept, the value is gone (error-reports.md, "Redaction and access").
    package_trace = (
        scratch_directory_for(body["error_report_id"]) / "stack_trace.txt"
    ).read_text(encoding="utf-8")
    assert "secret_local = [REDACTED]" in package_trace
    assert SECRET_LOCAL_VALUE not in package_trace

    async with sessions() as session:
        stored = await get_error_report(session, body["error_report_id"])
    assert stored.username == "operator"

    # The middleware's own redaction boundary: the session cookie that authenticated this
    # call never reaches the package (error-reports.md, "The package").
    request = json.loads(
        (scratch_directory_for(body["error_report_id"]) / "request.json").read_text(
            encoding="utf-8"
        )
    )
    assert request["headers"]["cookie"] == "[REDACTED]"
    assert settings.session_cookie_name not in json.dumps(request["headers"])


async def test_a_refusal_keeps_its_body_and_a_deliberate_500_is_reported(http) -> None:
    client, sessions, _ring, _spawned, _states = http

    refusal = await client.post("/api/v1/testing/refuse", json={})
    await drain_seed_tasks()
    # Recorded (error-reports.md, "What writes a report"): the sentence an API consumer reads is unchanged, and the
    # report's id rides beside it so every surface showing the refusal can open it.
    assert refusal.status_code == 409
    body = refusal.json()
    assert body["detail"] == "already deployed"
    assert set(body) == {"detail", "error_report_id"}
    async with sessions() as session:
        stored_refusal = await get_error_report(session, body["error_report_id"])
    assert stored_refusal is not None
    assert stored_refusal.error.message == "already deployed"

    failure = await client.post("/api/v1/testing/fail-explicitly", json={})
    await drain_seed_tasks()
    assert failure.status_code == 500
    body = failure.json()
    assert body["detail"] == "the license server said no"
    assert body["error"]["code"] == "unexpected-exception"
    async with sessions() as session:
        assert await get_error_report(session, body["error_report_id"]) is not None


async def test_the_captured_body_is_redacted_and_truncated(http, tmp_path) -> None:
    client, _sessions, _ring, _spawned, _states = http
    oversized = {"deploy_profile_path": "rtx6k/model-a", "filler": "z" * (2 * (1 << 20))}
    response = await client.post(
        "/api/v1/testing/raise-runtime-error-oversized", json=oversized
    )
    await drain_seed_tasks()
    error_report_id = response.json()["error_report_id"]
    request = json.loads(
        (scratch_directory_for(error_report_id) / "request.json").read_text(
            encoding="utf-8"
        )
    )
    assert request["method"] == "POST"
    assert request["path_template"] == "/api/v1/testing/raise-runtime-error-oversized"
    assert request["body_truncated"] is True
    assert len(request["body"].encode("utf-8")) <= 1 << 20

    redacted = await client.post(
        "/api/v1/testing/raise-runtime-error-redacted", json=REPORTED_BODY
    )
    await drain_seed_tasks()
    redacted_scratch = scratch_directory_for(redacted.json()["error_report_id"])
    request = json.loads((redacted_scratch / "request.json").read_text(encoding="utf-8"))
    assert "hunter2" not in request["body"]


async def test_a_handler_that_itself_fails_still_answers_with_the_complete_reason(
    http, monkeypatch: pytest.MonkeyPatch, caplog
) -> None:
    """The operator must never lose the original failure to a second one (CLAUDE.md)."""
    client, _sessions, _ring, _spawned, _states = http

    async def _explode(**_keywords: object) -> str:
        raise OSError("the error report database is unreachable")

    monkeypatch.setattr(http_module, "record_error_report", _explode)

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        response = await client.post("/api/v1/testing/raise-runtime-error", json={})
    await drain_seed_tasks()

    assert response.status_code == 500
    body = response.json()
    assert uuid.UUID(body["error_report_id"]).version == 7
    assert body["error"]["code"] == "unexpected-exception"
    assert body["detail"] == "boom"
    # The reason the report could not be written is in the log in full, not reduced to a
    # class name.
    assert "the error report database is unreachable" in caplog.text


async def test_a_failure_under_a_path_parameter_reports_the_template_and_the_id(http) -> None:
    """The operation is the route template; the concrete id is an involved object.

    Two failures on the same endpoint for two different inference nodes must read as one
    endpoint, or the operation column becomes a list of paths nobody can group.
    """
    client, sessions, _ring, _spawned, _states = http
    inference_node_id = uuid.uuid4()

    response = await client.post(f"/api/v1/testing/{inference_node_id}/raise")
    await drain_seed_tasks()

    body = response.json()
    async with sessions() as session:
        stored = await get_error_report(session, body["error_report_id"])
    # The row is where the operation lives; this call is anonymous, so the body does not
    # carry it.
    assert stored.operation == "POST /api/v1/testing/{inference_node_id}/raise"
    assert str(inference_node_id) not in stored.operation
    assert stored.involved_object_ids["inference_node_id"] == str(inference_node_id)


async def test_an_exception_whose_message_cannot_be_rendered_still_answers_500(http) -> None:
    """A hostile ``__str__`` must not cost the operator the response (CLAUDE.md)."""
    client, _sessions, _ring, _spawned, _states = http

    response = await client.post("/api/v1/testing/raise-unprintable")
    await drain_seed_tasks()

    assert response.status_code == 500
    body = response.json()
    assert uuid.UUID(body["error_report_id"]).version == 7
    assert body["error"]["code"] == "unexpected-exception"
    # No message could be rendered, so the operator is told the class instead of nothing.
    assert body["detail"] == "UnprintableFailure"
    assert body["error"]["message"] == "UnprintableFailure"


async def test_a_streamed_body_is_buffered_once_and_capped(http, tmp_path) -> None:
    """Three megabytes in sixty-four kilobyte chunks cost one megabyte of memory, not more.

    Re-copying the buffer on every chunk would make a large upload quadratic in the number
    of chunks, and every in-flight request holds its buffer for the whole request.
    """
    client, _sessions, _ring, _spawned, captured_states = http
    body_bytes = b"z" * (3 * (1 << 20))

    response = await client.post(
        "/api/v1/testing/raise-runtime-error-streamed",
        content=chunks_of(body_bytes, 64 * 1024),
        headers={"content-type": "application/octet-stream"},
    )
    await drain_seed_tasks()

    assert response.status_code == 500
    assert len(captured_states) == 1
    retained = captured_states[0]["state"][BODY_STATE_KEY]
    assert len(retained) == REQUEST_BODY_MAXIMUM_BYTES
    # One buffer, extended in place. Rebuilding it per chunk makes a large upload
    # quadratic in the number of chunks for no gain.
    buffer_identities = captured_states[0]["buffer_identities"]
    assert len(buffer_identities) > 16
    assert len(set(buffer_identities)) == 1

    request = json.loads(
        (
            scratch_directory_for(response.json()["error_report_id"]) / "request.json"
        ).read_text(encoding="utf-8")
    )
    assert request["body_truncated"] is True
    assert len(request["body"].encode("utf-8")) == REQUEST_BODY_MAXIMUM_BYTES


async def test_a_validation_refusal_keeps_fastapis_own_422_and_names_its_report(
    http,
) -> None:
    """FastAPI's 422 keeps its body, which names the field; a signed-in page's 422 is a
    report too (the support email), and the body names it beside the detail."""
    client, sessions, access_ring, _spawned, _states = http

    response = await client.post("/api/v1/testing/raise-runtime-error", json=[1, 2])
    await drain_seed_tasks()

    assert response.status_code == 422
    body = response.json()
    assert isinstance(body["detail"], list)
    assert body["detail"][0]["loc"] == ["body"]
    async with sessions() as session:
        stored = await get_error_report(session, body["error_report_id"])
    assert stored is not None
    assert stored.error.code == "request-refused-422"
    assert "body" in stored.error.message
    # A refusal is an ordinary call as far as the timeline is concerned.
    assert [entry.status_code for entry in access_ring.snapshot()] == [422]


REFUSAL_ROUTE = "/api/v1/testing/{inference_node_id}/refuse-naming-objects"


def _refusal_detail(inference_node_id, replica_id, service_id) -> str:
    """The sentence the model weight removal command refuses with (`_still_needed_detail`)."""
    return (
        f"Model weight huggingface/org--repo--main on inference node {inference_node_id} "
        f"is used by inference service replicas {replica_id}; undeploy inference "
        f"services {service_id} before removing it"
    )


async def test_a_409_refusal_of_an_operator_command_is_captured(http, tmp_path) -> None:
    """The operator clicked something and was refused; that is a report too (error-reports.md, "What writes a report")."""
    client, sessions, access_ring, spawned, _states = http
    inference_node_id = uuid.uuid4()
    replica_id = uuid.uuid4()
    service_id = uuid.uuid4()
    detail = _refusal_detail(inference_node_id, replica_id, service_id)

    response = await client.post(
        f"/api/v1/testing/{inference_node_id}/refuse-naming-objects", json={"detail": detail}
    )
    await drain_seed_tasks()

    assert response.status_code == 409
    assert response.json()["detail"] == detail

    async with sessions() as session:
        stored_reports = await list_error_reports(session)
    assert len(stored_reports) == 1
    stored = stored_reports[0]
    # The id in the body is the report that was written, not a new one.
    assert response.json()["error_report_id"] == stored.error_report_id
    assert stored.error.code == "operator-command-refused"
    assert stored.error.message == detail
    assert stored.error.retryable is False
    assert stored.domain == "testing"
    assert stored.operation == f"POST {REFUSAL_ROUTE}"
    assert stored.involved_object_ids["inference_node_id"] == str(inference_node_id)
    # The replicas and the inference services the refusal named, so two refusals about
    # different objects do not coalesce into one report (error-reports.md, "Coalescing").
    named = stored.involved_object_ids["object_ids_named_in_the_refusal"]
    assert str(replica_id) in named
    assert str(service_id) in named
    # A refusal is not a crash: no exception, no frames, and no empty file pretending
    # otherwise. The collector still runs, because what the UI sent is worth having.
    assert stored.exception_class_name == ""
    scratch_directory = scratch_directory_for(stored.error_report_id)
    assert not (scratch_directory / "stack_trace.txt").exists()
    request = json.loads((scratch_directory / "request.json").read_text(encoding="utf-8"))
    assert request["path_template"] == REFUSAL_ROUTE
    assert spawned == [stored.error_report_id]
    # One ordinary 409 in the timeline, recorded by the middleware as any other answer.
    assert [entry.status_code for entry in access_ring.snapshot()] == [409]


async def test_two_refusals_about_the_same_objects_coalesce(http) -> None:
    """The operator clicks the refused button twice; that is one report with two hits."""
    client, sessions, _ring, _spawned, _states = http
    inference_node_id = uuid.uuid4()
    detail = _refusal_detail(inference_node_id, uuid.uuid4(), uuid.uuid4())
    path = f"/api/v1/testing/{inference_node_id}/refuse-naming-objects"

    await client.post(path, json={"detail": detail})
    await drain_seed_tasks()
    await client.post(path, json={"detail": detail})
    await drain_seed_tasks()

    async with sessions() as session:
        stored_reports = await list_error_reports(session)
    assert len(stored_reports) == 1
    assert stored_reports[0].occurrence_count == 2


async def test_the_get_command_says_why_a_refusal_has_no_frames(http) -> None:
    """An operator is never shown an empty stack trace box without a reason (CLAUDE.md)."""
    client, sessions, _ring, _spawned, _states = http
    from control_plane.main import fastapi_app

    inference_node_id = uuid.uuid4()
    response = await client.post(
        f"/api/v1/testing/{inference_node_id}/refuse-naming-objects",
        json={"detail": "Model weight is still in use; undeploy the inference service"},
    )
    await drain_seed_tasks()
    assert response.status_code == 409
    async with sessions() as session:
        stored = (await list_error_reports(session))[0]

    async def _override_get_session():
        async with sessions() as database_session:
            yield database_session

    fastapi_app.dependency_overrides[get_session] = _override_get_session
    report = await client.post(
        "/api/v1/error-reports/get", json={"error_report_id": stored.error_report_id}
    )

    assert report.status_code == 200
    body = report.json()
    assert body["stack_trace"] is None
    reason = body["stack_trace_absent_reason"]
    assert "refused" in reason
    assert "stack trace" in reason


async def test_a_signed_in_pages_404_and_422_are_reported_and_named_in_the_body(
    http,
) -> None:
    """The support email: an operator's page met a 404 or a 422; the body keeps the
    route's sentence and names the report the operator can send."""
    client, sessions, _ring, _spawned, _states = http

    not_found = await client.post("/api/v1/testing/refuse-unknown-object", json={})
    await drain_seed_tasks()

    assert not_found.status_code == 404
    body = not_found.json()
    assert body["detail"] == "No inference node with id x is known."
    assert set(body) == {"detail", "error_report_id"}
    async with sessions() as session:
        stored = await get_error_report(session, body["error_report_id"])
    assert stored is not None
    assert stored.error.code == "request-refused-404"
    assert stored.error.message == "No inference node with id x is known."


async def test_an_anonymous_refusal_writes_no_report_by_default(http) -> None:
    client, sessions, _ring, _spawned, _states = http
    client.cookies.clear()

    not_found = await client.post("/api/v1/testing/refuse-unknown-object", json={})
    await drain_seed_tasks()

    assert not_found.json() == {"detail": "No inference node with id x is known."}
    async with sessions() as session:
        assert await list_error_reports(session) == []


async def test_a_call_to_a_command_the_control_plane_does_not_have_is_reported(http) -> None:
    """The router's bare "Not Found" reached an operator as the whole explanation, with no
    report to send. A call no route serves is a defect: it keeps its 404 and answers with
    an error report that names the command."""
    client, sessions, access_ring, _spawned, _states = http
    inference_node_id = str(uuid.uuid4())

    response = await client.post(
        "/api/v1/testing/there-is-no-such-command",
        json={"inference_node_id": inference_node_id},
    )
    await drain_seed_tasks()

    assert response.status_code == 404
    body = response.json()
    error_report_id = body["error_report_id"]
    assert uuid.UUID(error_report_id)
    detail = body["detail"]
    assert detail != "Not Found"
    assert "POST /api/v1/testing/there-is-no-such-command" in detail
    assert "defect" in detail
    assert "contact support with the error report id" in detail
    assert body["error"]["code"] == "unexpected-exception"
    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored is not None
    assert stored.error.code == "unexpected-exception"
    assert stored.error.message == detail
    assert stored.error.context["path"] == "/api/v1/testing/there-is-no-such-command"
    assert stored.error.context["status_code"] == "404"
    assert stored.error.context["router_detail"] == "Not Found"
    assert stored.operation == "POST /api/v1/testing/there-is-no-such-command"
    assert stored.involved_object_ids["inference_node_id"] == inference_node_id
    # One timeline line, with the status the caller really received.
    assert [entry.status_code for entry in access_ring.snapshot()] == [404]


async def test_a_command_called_with_the_wrong_method_is_reported(http) -> None:
    client, sessions, _ring, _spawned, _states = http

    response = await client.get("/api/v1/testing/refuse")
    await drain_seed_tasks()

    assert response.status_code == 405
    assert response.headers["allow"] == "POST"
    body = response.json()
    assert "GET /api/v1/testing/refuse" in body["detail"]
    assert "not with this method" in body["detail"]
    async with sessions() as session:
        stored = await get_error_report(session, body["error_report_id"])
    assert stored is not None
    assert stored.error.context["status_code"] == "405"


async def test_a_path_outside_the_api_keeps_the_plain_404_and_names_its_report(http) -> None:
    """A stray URL keeps the router's plain 404; the policy decides its traces like any
    failure's, so a signed-in caller's has a report it can send."""
    client, sessions, _ring, _spawned, _states = http

    response = await client.get("/favicon-that-does-not-exist.ico")
    await drain_seed_tasks()

    assert response.status_code == 404
    body = response.json()
    assert body["detail"] == "Not Found"
    async with sessions() as session:
        assert await get_error_report(session, body["error_report_id"]) is not None


async def test_an_unrouted_call_is_answered_even_when_the_recorder_fails(
    http, monkeypatch: pytest.MonkeyPatch, caplog
) -> None:
    client, _sessions, _ring, _spawned, _states = http

    async def _explode(**_keywords: object) -> str:
        raise OSError("the error report database is unreachable")

    monkeypatch.setattr(http_module, "record_error_report", _explode)

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        response = await client.post("/api/v1/testing/no-such-command-either", json={})

    assert response.status_code == 404
    body = response.json()
    assert body["error_report_id"]
    assert "POST /api/v1/testing/no-such-command-either" in body["detail"]
    assert "the error report database is unreachable" in caplog.text


async def test_a_refusal_is_answered_even_when_the_recorder_fails(
    http, monkeypatch: pytest.MonkeyPatch, caplog
) -> None:
    """Capturing a refusal must never turn the 409 into a 500 (CLAUDE.md)."""
    client, _sessions, _ring, _spawned, _states = http

    async def _explode(**_keywords: object) -> str:
        raise OSError("the error report database is unreachable")

    monkeypatch.setattr(http_module, "record_error_report", _explode)

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        response = await client.post("/api/v1/testing/refuse", json={})
    await drain_seed_tasks()

    assert response.status_code == 409
    # No report was started, so the body carries no id: never an invented one.
    assert response.json() == {"detail": "already deployed"}
    # The complete reason, not a class name, and the refused call is in the same line.
    assert "the error report database is unreachable" in caplog.text
    assert "/api/v1/testing/refuse" in caplog.text


async def test_two_coalesced_refusals_carry_the_same_report_id(http) -> None:
    """A repeat of the same refusal joins the first report; its body names that report."""
    client, _sessions, _ring, _spawned, _states = http

    first = await client.post("/api/v1/testing/refuse", json={})
    await drain_seed_tasks()
    second = await client.post("/api/v1/testing/refuse", json={})
    await drain_seed_tasks()

    assert first.json()["error_report_id"] == second.json()["error_report_id"]


async def test_a_deliberately_raised_502_keeps_its_status(http):
    """A route that chose 502 (a dependency down) is not rewritten to 500
    (a defect): the report is written either way, the status is the route's."""
    client = http[0]
    response = await client.post("/api/v1/testing/raise-http-502-for-the-status-test")
    assert response.status_code == 502, response.text
    body = response.json()
    # The report is written for the failure, with the route's own reason.
    assert "error_report_id" in body
    assert "the upstream service is down" in body["error"]["message"]


async def test_a_repeated_query_parameter_keeps_every_value():
    """?id=a&id=b lost its first id from the request capture; the capture now
    holds every value, in order."""
    from control_plane.error_reports.http import _query_parameters_with_every_value
    from starlette.datastructures import QueryParams

    values = _query_parameters_with_every_value(
        QueryParams("id=a&id=b&tag=x&id=c")
    )
    assert values == {"id": ["a", "b", "c"], "tag": ["x"]}


async def test_a_trim_starts_at_a_whole_line():
    """A cut at a raw byte offset started mid-line; the kept part now begins
    at a line boundary, so a trimmed .prom file still imports."""
    import tempfile
    from pathlib import Path

    from control_plane.error_reports.collector import _keep_the_tail

    with tempfile.TemporaryDirectory() as scratch:
        path = Path(scratch) / "metrics_history.prom"
        lines = [f"metric_line_{index}_with_a_long_name {{v}} 1\n" for index in range(50)]
        path.write_bytes(b"".join(line.encode() for line in lines))
        _keep_the_tail(path, target_bytes=300, maximum_bytes=10_000)
        kept = path.read_bytes().decode()
    first_kept_line = kept.split("\n", 1)[1] if "\n" in kept else ""
    assert first_kept_line.startswith("metric_line_")


async def test_a_refusal_only_a_wait_resolves_is_reported_like_every_409(http) -> None:
    """The inference node a command needs is not connected right now: the 409 keeps the
    sentence naming the next step, and -- every failure a person sees leaves a trace --
    a signed-in operator's refusal names its report like any other 409; repeats
    coalesce."""
    client, sessions, _access_ring, _spawned, _states = http

    first = await client.post("/api/v1/testing/refuse-while-the-node-reconnects", json={})
    await drain_seed_tasks()
    second = await client.post("/api/v1/testing/refuse-while-the-node-reconnects", json={})
    await drain_seed_tasks()

    assert first.status_code == 409
    assert first.json()["detail"].startswith("Inference node gpu-07 is not connected")
    assert first.json()["error_report_id"] == second.json()["error_report_id"]
    async with sessions() as session:
        stored_reports = await list_error_reports(session)
    assert len(stored_reports) == 1
    assert stored_reports[0].occurrence_count == 2
