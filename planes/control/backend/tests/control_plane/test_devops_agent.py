"""The DevOps agent: its tools act as the signed-in account, its runs are stored step by
step, and every failure reaches the page with its reason and its error report.

The model is a scripted chat model (no network): the loop, the tools, the store and the
events are the real ones, over the real application and a SQLite database.
"""

import asyncio
import json
import uuid
from collections.abc import AsyncIterator
from pathlib import Path
from typing import Any
from unittest.mock import AsyncMock

import httpx
import pytest
from fastapi import status
from httpx import ASGITransport, AsyncClient
from langchain_core.language_models.chat_models import BaseChatModel
from langchain_core.messages import AIMessage, AIMessageChunk, BaseMessage
from langchain_core.outputs import ChatGeneration, ChatGenerationChunk, ChatResult

from control_plane.config import settings
from control_plane.database import get_session
from control_plane.devops_agent import runner as runner_module
from control_plane.devops_agent.runner import DevopsAgentRun, DevopsAgentRunFailure
from control_plane.devops_agent.service import DevopsAgentNotConfigured
from control_plane.devops_agent.threads import STOPPED_TOOL_RESULT, DevopsAgentThreadStore
from control_plane.devops_agent.tools import (
    DevopsAgentTools,
    resolve_moment,
    suggested_step,
    tool_result_failed,
    window_problem,
)
from control_plane.devops_agent.titles import (
    title_from_completion,
    title_from_first_message,
)
from control_plane.permissions import Role
from tests.control_plane.accounts import store_account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

ADMIN_USERNAME = "admin"
ADMIN_PASSWORD = "a-long-enough-password"


class ScriptedChatModel(BaseChatModel):
    """Answers the scripted replies in order, streamed word by word; records what it
    was sent."""

    replies: list[AIMessage]
    received: list[list[BaseMessage]] = []

    @property
    def _llm_type(self) -> str:
        return "scripted"

    def bind_tools(self, tools: Any, **kwargs: Any) -> "ScriptedChatModel":
        del tools, kwargs
        return self

    def _generate(self, messages, stop=None, run_manager=None, **kwargs) -> ChatResult:
        raise NotImplementedError

    async def _astream(self, messages, stop=None, run_manager=None, **kwargs):
        self.received.append(list(messages))
        reply = self.replies.pop(0)
        words = reply.content.split(" ") if isinstance(reply.content, str) and reply.content else []
        for index, word in enumerate(words):
            chunk = ChatGenerationChunk(
                message=AIMessageChunk(content=word if index == 0 else f" {word}")
            )
            if run_manager is not None:
                await run_manager.on_llm_new_token(chunk.text, chunk=chunk)
            yield chunk
        if reply.tool_calls or not words:
            yield ChatGenerationChunk(
                message=AIMessageChunk(
                    content="",
                    tool_call_chunks=[
                        {
                            "id": call["id"],
                            "name": call["name"],
                            "args": json.dumps(call["args"]),
                            "index": index,
                        }
                        for index, call in enumerate(reply.tool_calls)
                    ],
                    response_metadata=dict(reply.response_metadata or {}),
                )
            )

    async def _agenerate(self, messages, stop=None, run_manager=None, **kwargs) -> ChatResult:
        # The title completion.
        return ChatResult(
            generations=[ChatGeneration(message=AIMessage(content='{"title": "GPU check"}'))]
        )


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[tuple]:
    """The application with a SQLite database and a signed-in administrator."""
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane import main
    import control_plane.database as database_module

    engine, sessions = await create_sqlite_sessions(tmp_path / "agent.sqlite")
    monkeypatch.setattr(database_module, "session_factory", sessions)

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    main.fastapi_app.dependency_overrides[get_session] = override_get_session
    async with AsyncClient(
        transport=ASGITransport(app=main.fastapi_app), base_url="http://test"
    ) as browser:
        setup = await browser.post(
            "/api/auth/setup", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert setup.status_code == status.HTTP_201_CREATED, setup.text
        switched = await browser.put(
            "/api/config/beta-features", json={"name": "devops_agent", "enabled": True}
        )
        assert switched.status_code == status.HTTP_200_OK, switched.text
        yield main, browser, sessions
    main.fastapi_app.dependency_overrides.clear()
    await engine.dispose()


def _cookie_header(browser: AsyncClient) -> dict[str, str]:
    return {"Cookie": "; ".join(f"{name}={value}" for name, value in browser.cookies.items())}


async def _owner_id(sessions) -> uuid.UUID:
    from sqlalchemy import select

    from control_plane.models import UserRow

    async with sessions() as database_session:
        return (
            await database_session.scalars(select(UserRow.user_id).where(UserRow.username == ADMIN_USERNAME))
        ).one()


def _tools(main, browser: AsyncClient) -> DevopsAgentTools:
    return DevopsAgentTools(
        mcp_server=main.mcp_server,
        client=main.mcp_server.client,
        credential_headers=_cookie_header(browser),
        source_address=None,
        origin=None,
    )


def _run(
    main, browser, sessions, owner_user_id, thread_id, message, model, events,
    tool_started: asyncio.Event | None = None,
) -> DevopsAgentRun:
    async def emit(event: str, data: dict[str, Any]) -> None:
        events.append((event, data))
        if event == "tool_start" and tool_started is not None:
            tool_started.set()

    run = DevopsAgentRun(
        store=DevopsAgentThreadStore(sessions),
        owner_user_id=owner_user_id,
        thread_id=thread_id,
        message=message,
        routing_model_id="___probe___-model",
        api_gateway_base_url="http://___probe___-gateway",
        api_gateway_key="___probe___-key",
        tools=_tools(main, browser).langchain_tools(),
        emit=emit,
        http_client=httpx.AsyncClient(),
    )
    run._model = lambda **_kwargs: model  # type: ignore[method-assign]
    return run


# --- The tools ---------------------------------------------------------------------


async def test_the_agent_is_offered_the_mcp_tools_and_its_own(harness) -> None:
    main, browser, _sessions = harness
    names = {tool.name for tool in _tools(main, browser).langchain_tools()}

    assert {"describe_operation", "inference_services_read", "inference_services_change"} <= names
    assert {
        "query_metrics",
        "render_chart",
        "list_time_series_names",
        "read_skill",
        "wait_seconds",
    } <= names


async def test_a_control_plane_tool_runs_the_route_as_the_signed_in_account(harness) -> None:
    main, browser, _sessions = harness
    tool = next(
        each for each in _tools(main, browser).langchain_tools() if each.name == "users_read"
    )

    answer = await tool.ainvoke({"operation": "list", "arguments": {}})

    assert not tool_result_failed(answer), answer
    assert ADMIN_USERNAME in answer


async def test_a_control_plane_tool_without_a_session_is_refused_with_the_reason(harness) -> None:
    main, _browser, _sessions = harness
    tools = DevopsAgentTools(
        mcp_server=main.mcp_server,
        client=main.mcp_server.client,
        credential_headers={"Cookie": ""},
        source_address=None,
        origin=None,
    )
    tool = next(each for each in tools.langchain_tools() if each.name == "users_read")

    answer = await tool.ainvoke({"operation": "list", "arguments": {}})

    assert tool_result_failed(answer)
    assert "401" in answer and "Not authenticated" in answer


async def test_wrong_arguments_answer_the_operations_schema(harness) -> None:
    main, browser, _sessions = harness
    tool = next(
        each for each in _tools(main, browser).langchain_tools() if each.name == "users_read"
    )

    answer = await tool.ainvoke({"operation": "no-such-operation", "arguments": {}})

    assert tool_result_failed(answer)
    assert "no operation named" in answer


async def test_metrics_without_a_metrics_store_say_why(harness) -> None:
    main, browser, _sessions = harness
    tools = _tools(main, browser)

    answer = await tools.query_metrics("up")

    assert tool_result_failed(answer)
    assert "503" in answer and "VICTORIA_METRICS_QUERY_URL" in answer


def test_a_result_that_mentions_an_error_is_not_a_failure() -> None:
    assert tool_result_failed("Error: refused")
    assert tool_result_failed("Error 404: not found")
    assert not tool_result_failed("The chart 'GPU Xid errors' is shown")
    assert not tool_result_failed("Errors: none")


def test_moments_and_windows() -> None:
    now = 2_000_000_000.0
    assert resolve_moment("now", now) == now
    assert resolve_moment("-30m", now) == now - 1800
    assert resolve_moment(-60, now) == now - 60
    assert resolve_moment("1999999000", now) == 1_999_999_000
    assert resolve_moment("yesterday", now) is None
    assert window_problem(now - 1800, now, "30s", now) is None
    assert "retention" in (window_problem(1_000, 2_000, "30s", now) or "")
    assert "future" in (window_problem(now + 7200, now + 9000, "30s", now) or "")
    too_many = window_problem(now - 30 * 86400, now, "15s", now) or ""
    assert "points" in too_many and f'step="{suggested_step(30 * 86400)}"' in too_many


# --- The run -----------------------------------------------------------------------


async def test_a_run_streams_its_answer_and_stores_every_step(harness) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = uuid.uuid4()
    model = ScriptedChatModel(
        replies=[
            AIMessage(
                content="",
                tool_calls=[{"id": "call-1", "name": "users_read", "args": {"operation": "list", "arguments": {}}}],
            ),
            AIMessage(content="There is one account."),
        ]
    )
    events: list[tuple[str, dict]] = []

    await _run(main, browser, sessions, owner, thread_id, "Who has an account?", model, events).run()

    kinds = [event for event, _data in events]
    assert kinds[0] == "tool_start" and kinds[1] == "tool_end"
    assert events[1][1]["success"] is True and ADMIN_USERNAME in events[1][1]["output"]
    assert "".join(data["content"] for event, data in events if event == "message_chunk") == (
        "There is one account."
    )
    assert events[-1] == ("thread_title", {"thread_id": str(thread_id), "title": "GPU check"})

    stored = await DevopsAgentThreadStore(sessions).message_views(owner, thread_id)
    assert [message.role for message in stored] == ["user", "assistant", "tool", "assistant"]
    system_prompt = model.received[0][0].content
    assert "## Your own model" in system_prompt
    assert "Keep at least one replica of your model serving" in system_prompt
    assert stored[1].tool_calls[0].tool_name == "users_read"
    assert stored[1].tool_calls[0].arguments == {"operation": "list", "arguments": {}}
    assert stored[2].tool_name == "users_read"
    assert stored[3].content == "There is one account."


async def test_the_next_run_continues_the_stored_conversation(harness) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = uuid.uuid4()
    first = ScriptedChatModel(replies=[AIMessage(content="Hello.")])
    await _run(main, browser, sessions, owner, thread_id, "Hi", first, []).run()
    second = ScriptedChatModel(replies=[AIMessage(content="Still here.")])

    await _run(main, browser, sessions, owner, thread_id, "Again", second, []).run()

    sent = [message.content for message in second.received[0][1:]]
    assert sent == ["Hi", "Hello.", "Again"]


async def test_a_stopped_run_stores_what_the_operator_saw(harness) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = uuid.uuid4()
    model = ScriptedChatModel(
        replies=[
            AIMessage(
                content="",
                tool_calls=[{"id": "call-wait", "name": "wait_seconds", "args": {"seconds": 300, "reason": "___probe___"}}],
            ),
        ]
    )
    events: list[tuple[str, dict]] = []
    tool_started = asyncio.Event()
    run = _run(main, browser, sessions, owner, thread_id, "Wait", model, events, tool_started)
    task = asyncio.create_task(run.run())
    # tool_start is emitted once the call is stored; the tool then waits its 300 seconds.
    await tool_started.wait()

    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task

    store = DevopsAgentThreadStore(sessions)
    stored = await store.message_views(owner, thread_id)
    assert [message.role for message in stored] == ["user", "assistant", "tool"]
    assert stored[2].content == STOPPED_TOOL_RESULT
    assert stored[2].stopped_by_operator is True
    conversation = await store.conversation(owner, thread_id)
    assert conversation[-1].content == STOPPED_TOOL_RESULT


async def test_a_model_that_answers_nothing_says_what_to_check(harness) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    model = ScriptedChatModel(replies=[AIMessage(content="")])

    with pytest.raises(DevopsAgentRunFailure, match="does not support tool calling"):
        await _run(main, browser, sessions, owner, uuid.uuid4(), "Hi", model, []).run()


async def test_an_empty_last_answer_after_earlier_steps_fails_the_run_with_the_reason(harness) -> None:
    """A run that called tools, then ended on an answer with no text and no tool call,
    left the operator with nothing to read and no error report. It fails now: the run's
    failure writes the report, and the message says why the answer was empty and what
    to send next."""
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    model = ScriptedChatModel(
        replies=[
            AIMessage(
                content="",
                tool_calls=[{"id": "call-1", "name": "users_read", "args": {"operation": "list", "arguments": {}}}],
            ),
            AIMessage(content="", response_metadata={"finish_reason": "length"}),
        ]
    )

    with pytest.raises(DevopsAgentRunFailure) as failure:
        await _run(main, browser, sessions, owner, uuid.uuid4(), "Who?", model, []).run()

    message = str(failure.value)
    assert "after 1 earlier steps with no text and no tool call" in message
    assert "token limit" in message and "'length'" in message
    assert "'continue'" in message
    assert "does not support tool calling" not in message


async def test_an_empty_last_answer_names_its_finish_reason(harness) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    model = ScriptedChatModel(
        replies=[
            AIMessage(
                content="",
                tool_calls=[{"id": "call-1", "name": "users_read", "args": {"operation": "list", "arguments": {}}}],
            ),
            AIMessage(content="", response_metadata={"finish_reason": "stop"}),
        ]
    )

    with pytest.raises(DevopsAgentRunFailure, match="stopped without writing anything \\(finish reason 'stop'\\)"):
        await _run(main, browser, sessions, owner, uuid.uuid4(), "Who?", model, []).run()


async def test_text_before_an_empty_last_answer_does_not_hide_it(harness) -> None:
    """Text shown in an earlier step of the run is not the run's answer: the last answer
    is judged on its own."""
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    model = ScriptedChatModel(
        replies=[
            AIMessage(
                content="Checking the accounts.",
                tool_calls=[{"id": "call-1", "name": "users_read", "args": {"operation": "list", "arguments": {}}}],
            ),
            AIMessage(content=""),
        ]
    )

    with pytest.raises(DevopsAgentRunFailure, match="no finish reason"):
        await _run(main, browser, sessions, owner, uuid.uuid4(), "Who?", model, []).run()


async def test_a_tool_defect_answers_the_model_with_its_error_report(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = uuid.uuid4()
    monkeypatch.setattr(
        runner_module, "record_error_report", AsyncMock(return_value="___probe___-report")
    )

    async def broken(*_args, **_kwargs) -> str:
        raise RuntimeError("___probe___ broken invariant")

    monkeypatch.setattr(DevopsAgentTools, "list_time_series_names", broken)
    model = ScriptedChatModel(
        replies=[
            AIMessage(content="", tool_calls=[{"id": "call-x", "name": "list_time_series_names", "args": {}}]),
            AIMessage(content="Sorry."),
        ]
    )
    events: list[tuple[str, dict]] = []

    await _run(main, browser, sessions, owner, thread_id, "Metrics?", model, events).run()

    tool_end = next(data for event, data in events if event == "tool_end")
    assert tool_end["success"] is False
    assert "___probe___-report" in tool_end["output"]


async def test_another_accounts_thread_is_not_found(harness) -> None:
    _main, _browser, sessions = harness
    owner = await _owner_id(sessions)
    other = uuid.uuid4()
    async with sessions() as database_session:
        await store_account(database_session, "___probe___other", Role.OPERATOR, user_id=other)
        await database_session.commit()
    store = DevopsAgentThreadStore(sessions)
    thread_id = uuid.uuid4()
    await store.ensure_thread(owner, thread_id)

    from control_plane.devops_agent.threads import ThreadNotFound

    with pytest.raises(ThreadNotFound):
        await store.message_views(other, thread_id)
    with pytest.raises(ThreadNotFound):
        await store.ensure_thread(other, thread_id)
    assert await store.list_threads(other) == []


# --- The routes --------------------------------------------------------------------


async def test_the_thread_routes_list_read_and_delete_the_accounts_threads(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    main, browser, sessions = harness
    from control_plane.devops_agent import service as service_module

    owner = await _owner_id(sessions)
    store = DevopsAgentThreadStore(sessions)
    running_threads: set[uuid.UUID] = set()
    monkeypatch.setattr(
        service_module,
        "_service",
        type("Service", (), {"store": store, "thread_is_running": staticmethod(lambda thread: thread in running_threads)})(),
    )
    thread_id = uuid.uuid4()
    await store.ensure_thread(owner, thread_id)
    from langchain_core.messages import HumanMessage

    await store.append(owner, thread_id, [HumanMessage(content="Hi"), AIMessage(content="Hello.")])

    listed = await browser.get("/api/v1/devops-agent/threads/list")
    assert listed.status_code == 200, listed.text
    assert [each["devops_agent_thread_id"] for each in listed.json()["threads"]] == [str(thread_id)]
    assert listed.json()["threads"][0]["message_count"] == 2
    assert listed.json()["threads"][0]["running"] is False

    # A run in progress is answered on the list and on the read (#317).
    running_threads.add(thread_id)
    assert (await browser.get("/api/v1/devops-agent/threads/list")).json()["threads"][0]["running"] is True

    read = await browser.post(
        "/api/v1/devops-agent/threads/get", json={"devops_agent_thread_id": str(thread_id)}
    )
    assert read.status_code == 200, read.text
    assert [each["content"] for each in read.json()["messages"]] == ["Hi", "Hello."]
    assert read.json()["thread"]["running"] is True
    running_threads.clear()

    deleted = await browser.post(
        "/api/v1/devops-agent/threads/delete", json={"devops_agent_thread_id": str(thread_id)}
    )
    assert deleted.status_code == 200, deleted.text
    assert deleted.json()["threads"] == []

    missing = await browser.post(
        "/api/v1/devops-agent/threads/get", json={"devops_agent_thread_id": str(thread_id)}
    )
    assert missing.status_code == 404
    assert "threads/list" in missing.json()["detail"]


# --- Titles ------------------------------------------------------------------------


def test_titles() -> None:
    assert title_from_completion('Sure! {"title": "GPU temperature check."} Done') == (
        "GPU temperature check"
    )
    assert title_from_completion("no json") is None
    assert title_from_first_message("Why is node 3 slow? It was fine.") == "Why is node 3 slow"
    assert title_from_first_message("   ") is None


# --- The chat over Socket.IO -------------------------------------------------------


@pytest.fixture
def socket_emits(monkeypatch: pytest.MonkeyPatch) -> list[tuple[str, dict]]:
    from control_plane.devops_agent import socket_events

    emitted: list[tuple[str, dict]] = []

    async def emit(_socket_id: str, event: str, data: dict) -> None:
        emitted.append((event, data))

    async def emit_to_thread(_thread_id: uuid.UUID, event: str, data: dict) -> None:
        emitted.append((event, data))

    monkeypatch.setattr(socket_events, "_emit", emit)
    monkeypatch.setattr(socket_events, "emit_to_thread", emit_to_thread)
    monkeypatch.setattr(
        socket_events, "record_error_report", AsyncMock(return_value="___probe___-report")
    )
    async def enabled() -> bool:
        return True

    monkeypatch.setattr(socket_events, "_devops_agent_enabled", enabled)
    return emitted


async def test_an_empty_last_answer_reaches_the_conversation_with_its_error_report(
    harness, socket_emits
) -> None:
    """The failure is the run's terminal event, with the report's id, to every follower
    of the conversation; the report names the conversation."""
    from control_plane.devops_agent import socket_events

    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = uuid.uuid4()
    model = ScriptedChatModel(
        replies=[
            AIMessage(
                content="",
                tool_calls=[{"id": "call-1", "name": "users_read", "args": {"operation": "list", "arguments": {}}}],
            ),
            AIMessage(content=""),
        ]
    )
    run = _run(main, browser, sessions, owner, thread_id, "Who?", model, [])

    await socket_events._run_to_end("socket-___probe___", owner, thread_id, run)

    (event, data) = socket_emits[-1]
    assert event == "error"
    assert data["error_report_id"] == "___probe___-report"
    assert "no text and no tool call" in data["message"]
    report_call = socket_events.record_error_report.await_args
    assert report_call.kwargs["involved_object_ids"] == {"devops_agent_thread_id": str(thread_id)}


async def test_a_chat_without_the_permission_names_it_and_its_report(
    socket_emits, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane.devops_agent import socket_events

    monkeypatch.setattr(socket_events, "_socket_holds", AsyncMock(return_value=False))

    await socket_events.devops_agent_chat("socket-___probe___", {"message": "Hi"})

    ((event, data),) = socket_emits
    assert event == "error"
    assert "devops-agent:write" in data["message"]
    assert data["error_report_id"] == "___probe___-report"


async def test_a_chat_without_a_model_says_where_to_choose_one(
    socket_emits, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane.devops_agent import socket_events

    monkeypatch.setattr(socket_events, "_socket_holds", AsyncMock(return_value=True))

    await socket_events.devops_agent_chat("socket-___probe___", {"message": "Hi"})

    ((event, data),) = socket_emits
    assert event == "error"
    assert "Choose a model" in data["message"]


async def test_a_chat_with_a_key_the_agent_cannot_use_is_refused_with_the_reason(
    socket_emits, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane.control_plane_api_keys import ControlPlaneApiKeyNotUsable
    from control_plane.devops_agent import socket_events

    monkeypatch.setattr(socket_events, "_socket_holds", AsyncMock(return_value=True))
    monkeypatch.setattr(
        socket_events.socketio_server,
        "get_session",
        AsyncMock(return_value={"user_id": str(uuid.uuid4())}),
    )
    monkeypatch.setattr(socket_events.socketio_server, "get_environ", lambda _socket_id: {})
    monkeypatch.setattr(socket_events, "devops_agent_service", lambda: AsyncMock())
    monkeypatch.setattr(
        socket_events,
        "control_plane_api_key_for_agent",
        AsyncMock(side_effect=ControlPlaneApiKeyNotUsable("The key ___probe___ is revoked.")),
    )

    await socket_events.devops_agent_chat(
        "socket-___probe___",
        {"message": "Hi", "routing_model_id": "___probe___-model", "control_plane_api_key_id": str(uuid.uuid4())},
    )

    ((event, data),) = socket_emits
    assert event == "error"
    assert "The key ___probe___ is revoked." in data["message"]


async def test_an_unreachable_model_names_the_model_and_the_next_step(socket_emits) -> None:
    import openai

    from control_plane.devops_agent import socket_events

    class FailingRun:
        routing_model_id = "___probe___-model"

        async def run(self) -> None:
            raise openai.APIConnectionError(request=httpx.Request("POST", "http://___probe___"))

    await socket_events._run_to_end(
        "socket-___probe___", uuid.uuid4(), uuid.uuid4(), FailingRun()  # type: ignore[arg-type]
    )

    ((event, data),) = socket_emits
    assert event == "error"
    assert "___probe___-model" in data["message"] and "Status page" in data["message"]
    assert data["error_report_id"] == "___probe___-report"


async def test_a_defect_in_a_run_is_reported_as_ours(socket_emits) -> None:
    from control_plane.devops_agent import socket_events

    class BrokenRun:
        routing_model_id = "___probe___-model"

        async def run(self) -> None:
            raise KeyError("___probe___")

    await socket_events._run_to_end(
        "socket-___probe___", uuid.uuid4(), uuid.uuid4(), BrokenRun()  # type: ignore[arg-type]
    )

    ((event, data),) = socket_emits
    assert "defect of the control plane" in data["message"]
    assert "___probe___" in data["message"]
    assert data["error_report_id"] == "___probe___-report"


# --- The beta feature switch --------------------------------------------------------


async def test_a_switched_off_agent_refuses_its_routes_and_says_where_to_switch_it_on(
    harness,
) -> None:
    _main, browser, _sessions = harness
    switched = await browser.put(
        "/api/config/beta-features", json={"name": "devops_agent", "enabled": False}
    )
    assert switched.status_code == status.HTTP_200_OK, switched.text

    refused = await browser.get("/api/v1/devops-agent/threads/list")
    assert refused.status_code == status.HTTP_403_FORBIDDEN
    detail = refused.json()["detail"]
    assert "DevOps agent is a beta feature" in detail
    assert "Configuration → Beta features" in detail

    version = await browser.get("/api/version")
    assert version.json()["features"]["devops_agent"] is False

    # Switched on again, the route passes the gate and reaches the agent itself, which
    # this harness does not start: the refusal is the agent's, no longer the switch's.
    await browser.put("/api/config/beta-features", json={"name": "devops_agent", "enabled": True})
    with pytest.raises(DevopsAgentNotConfigured):
        await browser.get("/api/v1/devops-agent/threads/list")


async def test_a_switched_off_agent_refuses_a_chat_with_the_switch_location(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    _main, browser, _sessions = harness
    from control_plane.devops_agent import socket_events

    await browser.put("/api/config/beta-features", json={"name": "devops_agent", "enabled": False})
    refusals: list[str] = []

    async def refuse(_socket_id: str, message: str) -> None:
        refusals.append(message)

    monkeypatch.setattr(socket_events, "_refuse", refuse)
    await socket_events.devops_agent_chat("___probe___-socket", {"message": "hello"})
    assert len(refusals) == 1
    assert "Configuration → Beta features" in refusals[0]


# --- Retrying a model call -----------------------------------------------------------


def _gateway_error(status_code: int, body: dict | None = None) -> Exception:
    import openai

    request = httpx.Request("POST", "http://___probe___-gateway/v1/chat/completions")
    response = httpx.Response(status_code, request=request, json=body or {"error": {"message": "x"}})
    return openai.APIStatusError(f"HTTP {status_code}", response=response, body=body)


class FlakyChatModel(ScriptedChatModel):
    """Fails each scripted call in ``failures`` (None: answer), optionally after
    streaming some text first."""

    failures: list[Exception | None] = []
    text_before_failure: str = ""

    async def _astream(self, messages, stop=None, run_manager=None, **kwargs):
        failure = self.failures.pop(0) if self.failures else None
        if failure is not None:
            if self.text_before_failure:
                chunk = ChatGenerationChunk(message=AIMessageChunk(content=self.text_before_failure))
                if run_manager is not None:
                    await run_manager.on_llm_new_token(chunk.text, chunk=chunk)
                yield chunk
            raise failure
        async for chunk in super()._astream(messages, stop, run_manager, **kwargs):
            yield chunk


def _retrying_run(harness_parts, model, events, waits):
    main, browser, sessions, owner = harness_parts
    run = _run(main, browser, sessions, owner, uuid.uuid4(), "Hi", model, events)

    async def record_wait(seconds: float) -> None:
        waits.append(seconds)

    run._retry_wait = record_wait
    return run


async def test_a_502_followed_by_an_answer_continues_the_run(harness) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    model = FlakyChatModel(replies=[AIMessage(content="All good.")], failures=[_gateway_error(502), None])
    events: list[tuple[str, dict]] = []
    waits: list[float] = []

    await _retrying_run((main, browser, sessions, owner), model, events, waits).run()

    retried = [data for event, data in events if event == "model_call_retried"]
    assert len(retried) == 1
    assert retried[0]["attempt"] == 2 and retried[0]["maximum_attempts"] == 3
    assert "502" in retried[0]["reason"]
    assert waits == [1.0]
    assert "".join(data["content"] for event, data in events if event == "message_chunk") == "All good."


async def test_a_400_is_not_retried(harness) -> None:
    import openai

    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    model = FlakyChatModel(replies=[AIMessage(content="never")], failures=[_gateway_error(400)])
    events: list[tuple[str, dict]] = []
    with pytest.raises(openai.APIStatusError):
        await _retrying_run((main, browser, sessions, owner), model, events, []).run()
    assert not [event for event, _data in events if event == "model_call_retried"]


async def test_the_attempts_are_bounded_and_named(harness) -> None:
    from control_plane.devops_agent.runner import MODEL_CALL_MAXIMUM_RETRIES, ModelCallAttemptsFailed

    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    model = FlakyChatModel(
        replies=[AIMessage(content="never")],
        failures=[_gateway_error(503) for _ in range(MODEL_CALL_MAXIMUM_RETRIES + 1)],
    )
    events: list[tuple[str, dict]] = []
    waits: list[float] = []
    with pytest.raises(ModelCallAttemptsFailed) as failed:
        await _retrying_run((main, browser, sessions, owner), model, events, waits).run()
    assert len(failed.value.attempts) == MODEL_CALL_MAXIMUM_RETRIES + 1
    assert "attempt 1:" in str(failed.value) and f"attempt {MODEL_CALL_MAXIMUM_RETRIES + 1}:" in str(failed.value)
    assert waits == [1.0, 2.0]


async def test_a_call_that_already_showed_text_is_not_run_again(harness) -> None:
    import openai

    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    model = FlakyChatModel(
        replies=[AIMessage(content="never")], failures=[_gateway_error(502)], text_before_failure="Half an"
    )
    events: list[tuple[str, dict]] = []
    with pytest.raises(openai.APIStatusError):
        await _retrying_run((main, browser, sessions, owner), model, events, []).run()
    assert not [event for event, _data in events if event == "model_call_retried"]


def test_what_is_retryable() -> None:
    import openai

    from control_plane.devops_agent.runner import model_call_retryable

    assert model_call_retryable(_gateway_error(502))
    assert model_call_retryable(_gateway_error(503))
    assert model_call_retryable(_gateway_error(504))
    assert model_call_retryable(_gateway_error(500, {"error": {"message": "x", "retryable": True}}))
    assert not model_call_retryable(_gateway_error(500))
    assert not model_call_retryable(_gateway_error(400))
    assert not model_call_retryable(_gateway_error(429, {"error": {"retryable": True}}))
    assert model_call_retryable(openai.APIConnectionError(request=httpx.Request("POST", "http://___probe___")))


async def test_the_report_after_the_last_attempt_lists_them(
    socket_emits, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane.devops_agent import socket_events
    from control_plane.devops_agent.runner import ModelCallAttemptsFailed

    # The run had started: its error goes to every follower of the thread.
    to_thread: list[str] = []

    async def emit_to_thread(_thread_id: uuid.UUID, event: str, data: dict) -> None:
        to_thread.append(event)
        socket_emits.append((event, data))

    monkeypatch.setattr(socket_events, "emit_to_thread", emit_to_thread)

    class FailingRun:
        routing_model_id = "___probe___-model"

        async def run(self) -> None:
            try:
                raise _gateway_error(502)
            except Exception as last:
                raise ModelCallAttemptsFailed(["APIStatusError: HTTP 502", "APIStatusError: HTTP 502", "APIStatusError: HTTP 502"]) from last

    await socket_events._run_to_end(
        "socket-___probe___", uuid.uuid4(), uuid.uuid4(), FailingRun()  # type: ignore[arg-type]
    )

    ((event, data),) = socket_emits
    assert event == "error"
    assert "HTTP 502" in data["message"] and "tried 3 times" in data["message"]
    assert "attempt 3:" in data["message"]
    assert data["error_report_id"] == "___probe___-report"
    assert to_thread == ["error"]


# --- A run's events follow its thread, not one connection --------------------------


class _RoomRecordingServer:
    """The Socket.IO server's rooms and emits, recorded."""

    def __init__(self, sessions: dict[str, dict]) -> None:
        self.sessions = sessions
        self.rooms: dict[str, set[str]] = {}
        self.delivered: dict[str, list[tuple[str, dict]]] = {}

    async def get_session(self, socket_id: str) -> dict:
        return self.sessions[socket_id]

    def get_environ(self, _socket_id: str) -> dict:
        return {}

    async def enter_room(self, socket_id: str, room: str) -> None:
        self.rooms.setdefault(room, set()).add(socket_id)

    async def leave_room(self, socket_id: str, room: str) -> None:
        self.rooms.get(room, set()).discard(socket_id)

    async def emit(self, _event: str, payload: dict, to: str | None = None, room: str | None = None) -> None:
        for socket_id in ({to} if to else self.rooms.get(room or "", set())):
            self.delivered.setdefault(socket_id, []).append((payload["event"], payload["data"]))


class _ThreadOwnership:
    def __init__(self, owner_user_id: uuid.UUID, thread_id: uuid.UUID) -> None:
        self._owned = (owner_user_id, thread_id)

    async def owns(self, owner_user_id: uuid.UUID, thread_id: uuid.UUID) -> bool:
        return (owner_user_id, thread_id) == self._owned


@pytest.fixture
def thread_rooms(monkeypatch: pytest.MonkeyPatch):
    from control_plane.devops_agent import socket_events
    from control_plane.devops_agent.service import DevopsAgentService

    owner = uuid.uuid4()
    thread_id = uuid.uuid4()
    server = _RoomRecordingServer(
        {
            "tab-before-reconnect": {"user_id": str(owner)},
            "tab-after-reconnect": {"user_id": str(owner)},
            "second-tab": {"user_id": str(owner)},
            "other-account": {"user_id": str(uuid.uuid4())},
        }
    )
    service = DevopsAgentService.__new__(DevopsAgentService)
    service._runs_by_socket_id = {}
    service._runs_by_thread_id = {}
    service.store = _ThreadOwnership(owner, thread_id)  # type: ignore[assignment]
    monkeypatch.setattr(socket_events, "socketio_server", server)
    monkeypatch.setattr(socket_events, "devops_agent_service", lambda: service)
    monkeypatch.setattr(socket_events, "_socket_holds", AsyncMock(return_value=True))
    return socket_events, server, service, thread_id


async def test_a_page_that_reconnects_follows_the_running_run_on(thread_rooms) -> None:
    """A reconnect is a new connection: following the thread again brings the run's
    later events to it, and every tab that follows the thread gets them too (#318)."""
    socket_events, server, service, thread_id = thread_rooms
    release = asyncio.Event()

    async def run_to_end() -> None:
        await release.wait()
        await socket_events.emit_to_thread(thread_id, "message_chunk", {"content": "Done."})
        await socket_events.emit_to_thread(thread_id, "done", {})

    await server.enter_room("tab-before-reconnect", socket_events.thread_room(thread_id))
    task = asyncio.create_task(run_to_end())
    service._runs_by_socket_id["tab-before-reconnect"] = task
    service._runs_by_thread_id[thread_id] = task

    # The page's connection drops; the reconnected page and a second tab follow the thread.
    await server.leave_room("tab-before-reconnect", socket_events.thread_room(thread_id))
    for socket_id in ("tab-after-reconnect", "second-tab"):
        await socket_events.devops_agent_follow(socket_id, {"devops_agent_thread_id": str(thread_id)})
        assert server.delivered[socket_id] == [
            ("following", {"devops_agent_thread_id": str(thread_id), "running": True})
        ]
    release.set()
    await task

    for socket_id in ("tab-after-reconnect", "second-tab"):
        assert [event for event, _data in server.delivered[socket_id][1:]] == ["message_chunk", "done"]
        assert all(data["devops_agent_thread_id"] == str(thread_id) for _event, data in server.delivered[socket_id])
    assert "tab-before-reconnect" not in server.delivered


async def test_the_reconnected_page_stops_the_run_by_its_thread(thread_rooms) -> None:
    socket_events, _server, service, thread_id = thread_rooms
    task = asyncio.create_task(asyncio.sleep(3600))
    service._runs_by_socket_id["tab-before-reconnect"] = task
    service._runs_by_thread_id[thread_id] = task

    await socket_events.devops_agent_stop("tab-after-reconnect", {"devops_agent_thread_id": str(thread_id)})

    assert task.cancelled()


async def test_another_account_neither_follows_nor_stops_a_thread(thread_rooms) -> None:
    socket_events, server, service, thread_id = thread_rooms
    task = asyncio.create_task(asyncio.sleep(3600))
    service._runs_by_thread_id[thread_id] = task

    await socket_events.devops_agent_follow("other-account", {"devops_agent_thread_id": str(thread_id)})
    await socket_events.devops_agent_stop("other-account", {"devops_agent_thread_id": str(thread_id)})

    assert "other-account" not in server.rooms.get(socket_events.thread_room(thread_id), set())
    assert "other-account" not in server.delivered
    assert not task.done()
    task.cancel()


# --- The model's thinking, streamed --------------------------------------------------


def _stream_chunk(delta: dict) -> dict:
    return {"id": "chatcmpl-___probe___", "object": "chat.completion.chunk", "model": "___probe___-model",
            "choices": [{"index": 0, "delta": delta, "finish_reason": None}]}


def test_the_model_keeps_the_thinking_an_engine_streams_beside_the_answer() -> None:
    """vLLM with a reasoning parser streams the thinking in "reasoning", SGLang in
    "reasoning_content"; the stock client drops both (#317)."""
    from langchain_core.messages import AIMessageChunk

    from control_plane.devops_agent.runner import REASONING_KWARG, ChatOpenAIWithReasoning

    model = ChatOpenAIWithReasoning(model="___probe___-model", api_key="___probe___", base_url="http://___probe___")  # type: ignore[arg-type]
    for field in ("reasoning", "reasoning_content"):
        generation = model._convert_chunk_to_generation_chunk(
            _stream_chunk({"role": "assistant", "content": None, field: "The replica is stopping."}), AIMessageChunk, None
        )
        assert generation is not None
        assert generation.message.additional_kwargs[REASONING_KWARG] == "The replica is stopping."
        assert generation.message.content == ""
    answer = model._convert_chunk_to_generation_chunk(_stream_chunk({"content": "Both are ready."}), AIMessageChunk, None)
    assert answer is not None
    assert answer.message.content == "Both are ready."
    assert REASONING_KWARG not in answer.message.additional_kwargs


async def test_a_run_streams_the_thinking_apart_from_the_answer(harness) -> None:
    from langchain_core.messages import AIMessageChunk

    from control_plane.devops_agent.runner import REASONING_KWARG

    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    run = _run(main, browser, sessions, owner, uuid.uuid4(), "Hi", ScriptedChatModel(replies=[]), events := [])
    metadata = {"langgraph_node": "agent"}

    await run._on_message((AIMessageChunk(content="", additional_kwargs={REASONING_KWARG: "Checking the replicas."}), metadata))
    await run._on_message((AIMessageChunk(content="Both are ready."), metadata))

    assert events == [
        ("thinking_chunk", {"content": "Checking the replicas."}),
        ("message_chunk", {"content": "Both are ready."}),
    ]


# --- Export --------------------------------------------------------------------------


async def test_a_conversation_exports_as_markdown_and_as_json(harness, monkeypatch: pytest.MonkeyPatch) -> None:
    main, browser, sessions = harness
    from langchain_core.messages import HumanMessage, ToolMessage

    from control_plane.devops_agent import service as service_module

    owner = await _owner_id(sessions)
    store = DevopsAgentThreadStore(sessions)
    monkeypatch.setattr(
        service_module,
        "_service",
        type("Service", (), {"store": store, "thread_is_running": staticmethod(lambda _thread: False)})(),
    )
    thread_id = uuid.uuid4()
    await store.ensure_thread(owner, thread_id)
    tricky_result = "A log line with a fence:\n```\nnot the end\n```"
    await store.append(
        owner,
        thread_id,
        [
            HumanMessage(content="Which replicas run?"),
            AIMessage(content="", tool_calls=[{"id": "call-1", "name": "inference_services_read", "args": {"operation": "list"}}]),
            ToolMessage(content=tricky_result, tool_call_id="call-1", name="inference_services_read"),
            AIMessage(content="Two replicas run."),
        ],
    )

    markdown = await browser.get(
        "/api/v1/devops-agent/threads/download",
        params={"devops_agent_thread_id": str(thread_id), "format": "markdown"},
    )
    assert markdown.status_code == 200, markdown.text
    assert markdown.headers["content-type"].startswith("text/markdown")
    assert markdown.headers["content-disposition"] == f'attachment; filename="devops-agent-{thread_id}.md"'
    text = markdown.text
    assert "## Operator (" in text and "Which replicas run?" in text
    assert "<summary>Tool call: inference_services_read (" in text
    assert '"operation": "list"' in text
    # The result's own ``` stays inside a longer fence.
    assert "````\n" + tricky_result + "\n````" in text
    assert text.rstrip().endswith("Two replicas run.")

    exported = await browser.get(
        "/api/v1/devops-agent/threads/download",
        params={"devops_agent_thread_id": str(thread_id), "format": "json"},
    )
    assert exported.status_code == 200, exported.text
    assert exported.headers["content-disposition"] == f'attachment; filename="devops-agent-{thread_id}.json"'
    read = await browser.post("/api/v1/devops-agent/threads/get", json={"devops_agent_thread_id": str(thread_id)})
    assert exported.json() == read.json()

    missing = await browser.get(
        "/api/v1/devops-agent/threads/download",
        params={"devops_agent_thread_id": str(uuid.uuid4()), "format": "markdown"},
    )
    assert missing.status_code == 404
    assert "threads/list" in missing.json()["detail"]


async def test_a_call_that_already_showed_thinking_is_not_run_again(harness) -> None:
    import openai

    from control_plane.devops_agent.runner import REASONING_KWARG

    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    events: list[tuple[str, dict]] = []
    run = _retrying_run((main, browser, sessions, owner), ScriptedChatModel(replies=[]), events, [])

    async def thinks_then_fails() -> AIMessage:
        await run._on_message(
            (AIMessageChunk(content="", additional_kwargs={REASONING_KWARG: "Checking."}), {"langgraph_node": "agent"})
        )
        raise _gateway_error(502)

    with pytest.raises(openai.APIStatusError):
        await run._call_with_retries(thinks_then_fails)
    assert [event for event, _data in events] == ["thinking_chunk"]
