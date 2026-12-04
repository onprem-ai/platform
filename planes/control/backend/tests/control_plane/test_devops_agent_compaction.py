"""Compaction of a DevOps agent conversation: what is summarized and what is kept, what
the model reads afterwards, and that a run, the /compact message and threads/compact
compact a conversation without deleting a message.

The model is a scripted chat model (no network), as in test_devops_agent: the loop, the
store and the events are the real ones, over the real application and a SQLite database.
"""

import asyncio
import uuid
from datetime import UTC, datetime
from unittest.mock import AsyncMock

import httpx
import openai
import pytest
from langchain_core.messages import (
    AIMessage,
    AIMessageChunk,
    BaseMessage,
    HumanMessage,
    SystemMessage,
    ToolMessage,
)
from langchain_core.outputs import ChatGeneration, ChatGenerationChunk, ChatResult

from control_plane.devops_agent import compaction
from control_plane.devops_agent.compaction import (
    SUMMARY_INSTRUCTIONS,
    CompactionFailed,
    CompactionOutcome,
    CompactionPlan,
    compact_thread,
    context_overflow,
    context_window_in_error,
    parse_compact_command,
    plan_compaction,
    summarize,
    transcript_parts,
)
from control_plane.devops_agent.export import thread_markdown
from control_plane.devops_agent.runner import DevopsAgentRunFailure
from control_plane.devops_agent.service import DevopsAgentService
from control_plane.devops_agent.threads import (
    COMPACTION_SUMMARY_ROLE,
    DevopsAgentMessageView,
    DevopsAgentThreadStore,
    DevopsAgentToolCallView,
    conversation_for_model,
    message_text,
)
from tests.control_plane.test_devops_agent import (  # noqa: F401 -- the fixtures by name
    ScriptedChatModel,
    _owner_id,
    _run,
    harness,
    socket_emits,
)

SUMMARY = "## Goal\nCheck the accounts.\n\n## Done and found\n- one account: admin"
LIMIT = "Do not restart anything until I say so."

#: What vLLM answers a request longer than its context window.
VLLM_TOO_LONG = (
    "Error code: 400 - {'error': {'message': \"This model's maximum context length is 2000 "
    "tokens. However, you requested 0 output tokens and your prompt contains at least 2001 "
    "input tokens, for a total of at least 2001 tokens.\", 'type': 'BadRequestError'}}"
)


def _too_long() -> Exception:
    request = httpx.Request("POST", "http://___probe___-gateway/v1/chat/completions")
    return openai.APIStatusError(
        VLLM_TOO_LONG, response=httpx.Response(400, request=request), body=None
    )


class CompactingChatModel(ScriptedChatModel):
    """The scripted model, which also writes summaries (``summaries``, in order), can
    refuse a call (``failures``: one entry per call, None to answer) and can report the
    tokens of a call (``reported_total_tokens``: one entry per answered call)."""

    summaries: list[str] = []
    summary_requests: list[list[BaseMessage]] = []
    summary_failure: Exception | None = None
    failures: list[Exception | None] = []
    reported_total_tokens: list[int | None] = []

    async def _astream(self, messages, stop=None, run_manager=None, **kwargs):
        failure = self.failures.pop(0) if self.failures else None
        if failure is not None:
            raise failure
        async for chunk in super()._astream(messages, stop, run_manager, **kwargs):
            yield chunk
        total = self.reported_total_tokens.pop(0) if self.reported_total_tokens else None
        if total is not None:
            yield ChatGenerationChunk(
                message=AIMessageChunk(
                    content="",
                    usage_metadata={
                        "input_tokens": total - 1,
                        "output_tokens": 1,
                        "total_tokens": total,
                    },
                )
            )

    async def _agenerate(self, messages, stop=None, run_manager=None, **kwargs) -> ChatResult:
        is_summary = (
            bool(messages)
            and isinstance(messages[0], SystemMessage)
            and messages[0].content == SUMMARY_INSTRUCTIONS
        )
        if not is_summary:
            return await super()._agenerate(messages, stop, run_manager, **kwargs)
        self.summary_requests.append(list(messages))
        if self.summary_failure is not None:
            raise self.summary_failure
        return ChatResult(
            generations=[ChatGeneration(message=AIMessage(content=self.summaries.pop(0)))]
        )


def _view(
    position: int,
    role: str,
    content: str = "",
    *,
    tool_calls: list[tuple[str, str, dict]] | None = None,
    tool_call_id: str | None = None,
    tool_name: str | None = None,
    first_kept_position: int | None = None,
) -> DevopsAgentMessageView:
    return DevopsAgentMessageView(
        position=position,
        role=role,
        content=content,
        created_at=datetime(2026, 1, 1, tzinfo=UTC),
        stopped_by_operator=False,
        tool_calls=[
            DevopsAgentToolCallView(tool_call_id=call_id, tool_name=name, arguments=arguments)
            for call_id, name, arguments in tool_calls or []
        ],
        tool_call_id=tool_call_id,
        tool_name=tool_name,
        first_kept_position=first_kept_position,
    )


def _two_turns() -> list[DevopsAgentMessageView]:
    """A first turn with a long tool result, and a second turn that ends on a short one."""
    arguments = {"operation": "list", "arguments": {}}
    return [
        _view(0, "user", "task"),
        _view(1, "assistant", tool_calls=[("call-1", "users_read", arguments)]),
        _view(2, "tool", "x" * 3000, tool_call_id="call-1", tool_name="users_read"),
        _view(3, "assistant", "found"),
        _view(4, "user", "next"),
        _view(5, "assistant", tool_calls=[("call-2", "users_read", arguments)]),
        _view(6, "tool", "y" * 300, tool_call_id="call-2", tool_name="users_read"),
    ]


# --- The command -------------------------------------------------------------------


def test_the_compact_command_is_the_word_alone_or_followed_by_what_to_keep() -> None:
    assert parse_compact_command("/compact") == (True, None)
    assert parse_compact_command("  /compact  ") == (True, None)
    assert parse_compact_command("/compact keep the replica ids") == (True, "keep the replica ids")
    assert parse_compact_command("/compact\nthe failed commands") == (True, "the failed commands")
    # Another word, and the command inside a sentence, are ordinary messages.
    assert parse_compact_command("/compaction") == (False, None)
    assert parse_compact_command("what does /compact do?") == (False, None)


# --- What is summarized and what is kept -------------------------------------------


def test_the_newest_messages_that_fit_are_kept_and_the_rest_is_summarized() -> None:
    plan = plan_compaction(_two_turns(), kept_token_budget=150, forced=False)

    assert plan is not None
    assert [view.position for view in plan.summarized] == [0, 1, 2]
    assert plan.first_kept_position == 3
    assert plan.previous_summary is None
    assert plan.next_position == 7


def test_the_kept_part_never_starts_at_a_tool_result() -> None:
    """The budget ends between the last tool call and its result: the result is not kept
    without its call, so nothing of that step is kept."""
    plan = plan_compaction(_two_turns(), kept_token_budget=110, forced=False)

    assert plan is not None
    assert len(plan.summarized) == 7
    assert plan.first_kept_position is None


def test_messages_that_all_fit_are_summarized_only_when_the_operator_asked() -> None:
    assert plan_compaction(_two_turns(), kept_token_budget=10**6, forced=False) is None

    forced = plan_compaction(_two_turns(), kept_token_budget=10**6, forced=True)

    assert forced is not None
    assert len(forced.summarized) == 7 and forced.first_kept_position is None


def test_operator_messages_alone_are_never_worth_a_summary() -> None:
    """They are carried word for word in any case, so a summary would save nothing."""
    views = [_view(0, "user", "a" * 9000), _view(1, "user", "b" * 9000)]

    assert plan_compaction(views, kept_token_budget=10, forced=True) is None


def test_a_second_compaction_continues_the_first_summary() -> None:
    views = [
        *_two_turns()[:4],
        _view(4, COMPACTION_SUMMARY_ROLE, "first summary", first_kept_position=3),
        _view(5, "user", "next"),
        _view(6, "assistant", "z" * 3000),
        _view(7, "user", "and now?"),
    ]

    plan = plan_compaction(views, kept_token_budget=50, forced=False)

    assert plan is not None
    assert plan.previous_summary == "first summary"
    # From the first summary's kept message on; the summary itself is no message.
    assert [view.position for view in plan.summarized] == [3, 5, 6]
    assert plan.first_kept_position == 7
    assert plan.next_position == 8


# --- What the model reads -----------------------------------------------------------


def test_the_model_reads_the_summary_the_operators_words_and_the_kept_messages() -> None:
    views = [
        _view(0, "user", LIMIT),
        _view(1, "assistant", tool_calls=[("skill-1", "read_skill", {"name": "triage-alert"})]),
        _view(2, "tool", "the skill's body", tool_call_id="skill-1", tool_name="read_skill"),
        _view(3, "assistant", "the old answer"),
        _view(4, "user", "And node-a?"),
        _view(5, "assistant", "It is fine."),
        _view(6, COMPACTION_SUMMARY_ROLE, SUMMARY, first_kept_position=4),
        _view(7, "user", "Thanks"),
    ]

    messages = conversation_for_model(views)

    assert [type(message) for message in messages] == [HumanMessage, AIMessage, HumanMessage]
    context = message_text(messages[0])
    assert SUMMARY in context
    # The operator's limit survives word for word, and the kept message follows it.
    assert f"1. {LIMIT}" in context
    assert context.endswith("And node-a?")
    # What the summary stands for is not sent, and the skill is named for a new read.
    assert "the old answer" not in context and "the skill's body" not in context
    assert "Call read_skill again" in context and "triage-alert" in context
    assert [message_text(message) for message in messages[1:]] == ["It is fine.", "Thanks"]


def test_only_the_newest_summary_is_sent_and_it_joins_the_next_operator_message() -> None:
    """A compaction that kept no message ends on its summary; the operator's next
    message is joined to it, so the model never reads two user messages in a row."""
    views = [
        _view(0, "user", "first"),
        _view(1, "assistant", "answer"),
        _view(2, COMPACTION_SUMMARY_ROLE, "the older summary", first_kept_position=2),
        _view(3, "user", "second"),
        _view(4, "assistant", "answer"),
        _view(5, COMPACTION_SUMMARY_ROLE, SUMMARY, first_kept_position=5),
        _view(6, "user", "third"),
    ]

    (message,) = conversation_for_model(views)

    text = message_text(message)
    assert SUMMARY in text and "the older summary" not in text
    assert "1. first" in text and "2. second" in text
    assert text.endswith("third")


def test_a_skill_still_in_the_kept_messages_is_not_named_for_a_new_read() -> None:
    call = [("skill-1", "read_skill", {"name": "triage-alert"})]
    views = [
        _view(0, "user", "task"),
        _view(1, "assistant", tool_calls=call),
        _view(2, "tool", "body", tool_call_id="skill-1", tool_name="read_skill"),
        _view(3, "user", "again"),
        _view(4, "assistant", tool_calls=[("skill-2", "read_skill", {"name": "triage-alert"})]),
        _view(5, "tool", "body", tool_call_id="skill-2", tool_name="read_skill"),
        _view(6, COMPACTION_SUMMARY_ROLE, SUMMARY, first_kept_position=3),
    ]

    messages = conversation_for_model(views)

    assert "Call read_skill again" not in message_text(messages[0])
    assert isinstance(messages[-1], ToolMessage)


def test_many_long_operator_messages_keep_the_first_and_the_newest() -> None:
    views = [_view(position, "user", f"message-{position} " + "a" * 1900) for position in range(15)]
    views += [
        _view(15, "assistant", "answer"),
        _view(16, COMPACTION_SUMMARY_ROLE, SUMMARY, first_kept_position=16),
    ]

    text = message_text(conversation_for_model(views)[0])

    assert "1. message-0 " in text and "message-14 " in text
    assert "message-1 " not in text
    assert "messages between the first and the next one are left out here" in text


# --- The summary --------------------------------------------------------------------


def test_a_transcript_is_cut_into_parts_at_its_entries() -> None:
    entries = ["a" * 40, "b" * 40, "c" * 40]

    assert transcript_parts(entries, 100) == ["a" * 40 + "\n\n" + "b" * 40, "c" * 40]
    # One entry longer than a part is a part of its own, never split.
    assert transcript_parts(["a" * 300, "b"], 100) == ["a" * 300, "b"]


async def test_a_long_history_is_summarized_in_parts_each_with_the_summary_so_far(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(compaction, "MINIMUM_TRANSCRIPT_CHARACTERS", 100)
    requests: list[str] = []

    async def complete(messages: list[BaseMessage]) -> BaseMessage:
        requests.append(message_text(messages[1]))
        return AIMessage(content=f"summary {len(requests)}")

    plan = CompactionPlan(
        previous_summary="the summary before",
        summarized=[_view(0, "assistant", "a" * 90), _view(1, "assistant", "b" * 90)],
        first_kept_position=None,
        next_position=2,
    )

    # A window so small that only the least a request carries fits: two parts.
    summary = await summarize(
        plan, complete=complete, context_window_tokens=1, what_to_keep="the replica ids"
    )

    assert summary == "summary 2"
    assert len(requests) == 2
    assert "the summary before" in requests[0] and "a" * 90 in requests[0]
    assert "summary 1" in requests[1] and "b" * 90 in requests[1]
    assert all("the replica ids" in request for request in requests)


async def test_a_model_that_writes_no_summary_fails_the_compaction_with_the_reason() -> None:
    async def complete(_messages: list[BaseMessage]) -> BaseMessage:
        return AIMessage(content="  ", response_metadata={"finish_reason": "length"})

    plan = CompactionPlan(
        previous_summary=None,
        summarized=[_view(0, "assistant", "an answer")],
        first_kept_position=None,
        next_position=1,
    )

    with pytest.raises(CompactionFailed, match="wrote no summary.*'length'"):
        await summarize(plan, complete=complete, context_window_tokens=None, what_to_keep=None)


def test_a_too_long_refusal_is_recognized_and_names_the_window() -> None:
    error = _too_long()

    assert context_overflow(error) is True
    assert context_window_in_error(error) == 2000

    request = httpx.Request("POST", "http://___probe___-gateway/v1/chat/completions")
    other = openai.APIStatusError(
        "Error code: 400 - tool choice is not supported",
        response=httpx.Response(400, request=request),
        body=None,
    )
    assert context_overflow(other) is False
    assert context_overflow(RuntimeError("maximum context length")) is False


# --- One compaction of a stored thread ----------------------------------------------


async def _long_thread(sessions, owner: uuid.UUID) -> uuid.UUID:
    """A thread with the operator's limit and one long answer."""
    store = DevopsAgentThreadStore(sessions)
    thread_id = uuid.uuid4()
    await store.ensure_thread(owner, thread_id)
    await store.append(
        owner, thread_id, [HumanMessage(content=LIMIT), AIMessage(content="x" * 30_000)]
    )
    return thread_id


async def test_a_compaction_appends_its_summary_and_deletes_nothing(harness) -> None:
    _main, _browser, sessions = harness
    owner = await _owner_id(sessions)
    store = DevopsAgentThreadStore(sessions)
    thread_id = await _long_thread(sessions, owner)

    async def complete(_messages: list[BaseMessage]) -> BaseMessage:
        return AIMessage(content=SUMMARY)

    result = await compact_thread(
        store=store, owner_user_id=owner, thread_id=thread_id, complete=complete,
        context_window_tokens=None, what_to_keep=None, forced=True,
    )

    assert result.outcome is CompactionOutcome.COMPACTED
    assert (result.summary_position, result.first_kept_position) == (2, 2)
    assert result.summarized_message_count == 2 and result.summary == SUMMARY
    stored = await store.message_views(owner, thread_id)
    assert [view.role for view in stored] == ["user", "assistant", COMPACTION_SUMMARY_ROLE]
    assert stored[1].content == "x" * 30_000
    assert stored[2].first_kept_position == 2

    # Nothing is left to summarize: a second compaction writes nothing.
    again = await compact_thread(
        store=store, owner_user_id=owner, thread_id=thread_id, complete=complete,
        context_window_tokens=None, what_to_keep=None, forced=True,
    )
    assert again.outcome is CompactionOutcome.NOTHING_TO_COMPACT
    assert (again.summary_position, again.first_kept_position, again.summary) == (None, None, None)
    assert len(await store.message_views(owner, thread_id)) == 3


async def test_a_summary_for_a_thread_that_grew_meanwhile_is_not_written(harness) -> None:
    _main, _browser, sessions = harness
    owner = await _owner_id(sessions)
    store = DevopsAgentThreadStore(sessions)
    thread_id = await _long_thread(sessions, owner)

    async def complete(_messages: list[BaseMessage]) -> BaseMessage:
        await store.append(owner, thread_id, [HumanMessage(content="One more thing")])
        return AIMessage(content=SUMMARY)

    with pytest.raises(CompactionFailed, match="a message was added"):
        await compact_thread(
            store=store, owner_user_id=owner, thread_id=thread_id, complete=complete,
            context_window_tokens=None, what_to_keep=None, forced=True,
        )

    roles = [view.role for view in await store.message_views(owner, thread_id)]
    assert roles == ["user", "assistant", "user"]


# --- A run compacts by itself -------------------------------------------------------


def _compacting_run(harness_parts, thread_id, message, model, events, *, window):
    main, browser, sessions, owner = harness_parts
    run = _run(main, browser, sessions, owner, thread_id, message, model, events)
    run._context_window_tokens = window
    return run


def _kinds(events: list[tuple[str, dict]]) -> list[str]:
    return [event for event, _data in events if event.startswith("compaction_")]


async def test_a_run_near_the_models_limit_compacts_before_its_model_call(harness) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = await _long_thread(sessions, owner)
    model = CompactingChatModel(replies=[AIMessage(content="Done.")], summaries=[SUMMARY])
    events: list[tuple[str, dict]] = []

    # The system prompt and the tools alone are more than this window's threshold.
    await _compacting_run(
        (main, browser, sessions, owner), thread_id, "Go on", model, events, window=2000
    ).run()

    assert _kinds(events) == ["compaction_started", "compaction_finished"]
    assert events[0] == ("compaction_started", {"trigger": "automatic"})
    finished = events[1][1]
    assert finished["outcome"] == "compacted" and finished["trigger"] == "automatic"
    assert (finished["first_kept_position"], finished["summary_position"]) == (2, 3)
    assert finished["summarized_message_count"] == 2 and finished["summary"] == SUMMARY

    # The model was sent the summary, the operator's limit word for word and the new
    # message as one user message, not the long answer.
    (system, sent) = model.received[0]
    assert isinstance(system, SystemMessage)
    text = message_text(sent)
    assert SUMMARY in text and f"1. {LIMIT}" in text and text.endswith("Go on")
    assert "x" * 100 not in text
    # The summary request held the transcript of what it stands for.
    assert "x" * 100 in message_text(model.summary_requests[0][1])

    stored = await DevopsAgentThreadStore(sessions).message_views(owner, thread_id)
    assert [view.role for view in stored] == [
        "user", "assistant", "user", COMPACTION_SUMMARY_ROLE, "assistant",
    ]
    assert stored[-1].content == "Done."

    # The next run continues from the compacted conversation.
    second = CompactingChatModel(replies=[AIMessage(content="Still here.")])
    await _run(main, browser, sessions, owner, thread_id, "Next", second, []).run()
    sent_next = [message_text(message) for message in second.received[0][1:]]
    assert sent_next[1:] == ["Done.", "Next"]
    assert SUMMARY in sent_next[0] and sent_next[0].endswith("Go on")


async def test_the_tokens_the_model_reported_start_a_compaction(harness) -> None:
    """The estimate is far below the threshold of this window; the model's own count of
    its first call is above it. The compaction finds nothing to summarize (everything
    fits the kept part) and is not tried again in the same run."""
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = uuid.uuid4()
    list_users = {"operation": "list", "arguments": {}}
    model = CompactingChatModel(
        replies=[
            AIMessage(content="", tool_calls=[{"id": "call-1", "name": "users_read", "args": list_users}]),
            AIMessage(content="", tool_calls=[{"id": "call-2", "name": "users_read", "args": list_users}]),
            AIMessage(content="There is one account."),
        ],
        reported_total_tokens=[900_000, 900_000, 900_000],
    )
    events: list[tuple[str, dict]] = []

    await _compacting_run(
        (main, browser, sessions, owner), thread_id, "Who?", model, events, window=1_000_000
    ).run()

    assert _kinds(events) == ["compaction_started", "compaction_finished"]
    finished = next(data for event, data in events if event == "compaction_finished")
    assert finished["outcome"] == "nothing-to-compact" and finished["summary"] is None
    # It started before the second model call: after the first tool result.
    names = [event for event, _data in events]
    assert names.index("tool_end") < names.index("compaction_started")
    assert len(model.received) == 3 and model.summary_requests == []


async def test_a_call_the_model_refuses_as_too_long_is_made_again_after_a_compaction(
    harness,
) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = await _long_thread(sessions, owner)
    model = CompactingChatModel(
        replies=[AIMessage(content="Done.")], summaries=[SUMMARY], failures=[_too_long(), None]
    )
    events: list[tuple[str, dict]] = []

    # No window is known (no deploy profile declares one): the refusal names it.
    run = _run(main, browser, sessions, owner, thread_id, "Go on", model, events)
    await run.run()

    assert _kinds(events) == ["compaction_started", "compaction_finished"]
    assert events[1][1]["outcome"] == "compacted"
    assert run._context_window_tokens == 2000
    assert SUMMARY in message_text(model.received[0][1])
    assert "".join(data["content"] for event, data in events if event == "message_chunk") == "Done."


async def test_a_conversation_still_too_long_after_its_compaction_ends_the_run(harness) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = await _long_thread(sessions, owner)
    model = CompactingChatModel(
        replies=[], summaries=[SUMMARY], failures=[_too_long(), _too_long()]
    )
    events: list[tuple[str, dict]] = []

    with pytest.raises(DevopsAgentRunFailure) as failure:
        await _run(main, browser, sessions, owner, thread_id, "Go on", model, events).run()

    message = str(failure.value)
    assert "could not read the conversation" in message
    assert "summarized first, and it is still too long" in message
    assert "maximum context length is 2000 tokens" in message
    assert "Fix:" in message and "Start a new conversation" in message
    # One compaction for the call, never a second.
    assert _kinds(events) == ["compaction_started", "compaction_finished"]


async def test_a_too_long_conversation_with_nothing_to_summarize_says_so(harness) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    model = CompactingChatModel(replies=[], failures=[_too_long()])
    events: list[tuple[str, dict]] = []

    with pytest.raises(DevopsAgentRunFailure, match="could not be summarized to make it shorter"):
        await _run(main, browser, sessions, owner, uuid.uuid4(), "Hi", model, events).run()

    assert events[1][1]["outcome"] == "nothing-to-compact"


async def test_a_run_goes_on_after_a_compaction_that_failed(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The failure is shown with its error report, the conversation stays as it was,
    and the compaction is not tried again in the same run."""
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = await _long_thread(sessions, owner)
    report = AsyncMock(return_value="___probe___-report")
    monkeypatch.setattr(compaction, "record_error_report", report)
    list_users = {"operation": "list", "arguments": {}}
    model = CompactingChatModel(
        replies=[
            AIMessage(content="", tool_calls=[{"id": "call-1", "name": "users_read", "args": list_users}]),
            AIMessage(content="Done."),
        ],
        summary_failure=openai.APIConnectionError(
            request=httpx.Request("POST", "http://___probe___-gateway/v1/chat/completions")
        ),
    )
    events: list[tuple[str, dict]] = []

    await _compacting_run(
        (main, browser, sessions, owner), thread_id, "Go on", model, events, window=2000
    ).run()

    assert _kinds(events) == ["compaction_started", "compaction_failed"]
    failed = next(data for event, data in events if event == "compaction_failed")
    assert failed["trigger"] == "automatic"
    assert failed["error_report_id"] == "___probe___-report"
    assert "was not compacted" in failed["message"] and "___probe___-model" in failed["message"]
    assert "Cause:" in failed["message"] and "Status page" in failed["message"]
    assert report.await_args.kwargs["error"].code == "devops-agent-compaction-failed"
    assert report.await_args.kwargs["involved_object_ids"] == {
        "devops_agent_thread_id": str(thread_id)
    }
    # The run answered with the whole conversation, and stored no summary.
    assert "x" * 100 in message_text(model.received[0][2])
    assert len(model.received) == 2 and len(model.summary_requests) == 1
    roles = [
        view.role for view in await DevopsAgentThreadStore(sessions).message_views(owner, thread_id)
    ]
    assert COMPACTION_SUMMARY_ROLE not in roles and roles[-1] == "assistant"


# --- The operator's compaction: the service, threads/compact, /compact ---------------


def _service(main, sessions, monkeypatch: pytest.MonkeyPatch, complete) -> DevopsAgentService:
    from control_plane.devops_agent import service as service_module

    service = DevopsAgentService(
        mcp_server=main.mcp_server,
        in_process_client=main.mcp_server.client,
        api_gateway_key=lambda: "___probe___-key",
        model_client=httpx.AsyncClient(),
    )
    service.store = DevopsAgentThreadStore(sessions)
    monkeypatch.setattr(service, "summary_completion", lambda _routing_model_id: complete)
    monkeypatch.setattr(service_module, "_service", service)
    return service


@pytest.fixture
def api_emits(monkeypatch: pytest.MonkeyPatch) -> list[tuple[str, dict]]:
    from control_plane.devops_agent import api

    emitted: list[tuple[str, dict]] = []

    async def emit_to_thread(_thread_id: uuid.UUID, event: str, data: dict) -> None:
        emitted.append((event, data))

    monkeypatch.setattr(api, "emit_to_thread", emit_to_thread)
    return emitted


async def test_threads_compact_writes_the_summary_and_answers_what_it_did(
    harness, api_emits, monkeypatch: pytest.MonkeyPatch
) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = await _long_thread(sessions, owner)
    requests: list[str] = []

    async def complete(messages: list[BaseMessage]) -> BaseMessage:
        requests.append(message_text(messages[1]))
        return AIMessage(content=SUMMARY)

    _service(main, sessions, monkeypatch, complete)
    body = {
        "devops_agent_thread_id": str(thread_id),
        "routing_model_id": "___probe___-model",
        "what_to_keep": "the account names",
    }

    compacted = await browser.post("/api/v1/devops-agent/threads/compact", json=body)

    assert compacted.status_code == 200, compacted.text
    assert compacted.json() == {
        "outcome": "compacted",
        "summary_position": 2,
        "first_kept_position": 2,
        "summarized_message_count": 2,
        "summary": SUMMARY,
    }
    assert "the account names" in requests[0]
    # Every page that shows the thread is told, with the same answer.
    assert api_emits == [("compaction_finished", {"trigger": "operator", **compacted.json()})]

    # The conversation still answers every message, and the summary beside them.
    read = await browser.post(
        "/api/v1/devops-agent/threads/get", json={"devops_agent_thread_id": str(thread_id)}
    )
    messages = read.json()["messages"]
    assert [each["role"] for each in messages] == ["user", "assistant", "compaction_summary"]
    assert [each["first_kept_position"] for each in messages] == [None, None, 2]
    assert messages[0]["content"] == LIMIT and messages[2]["content"] == SUMMARY

    again = await browser.post("/api/v1/devops-agent/threads/compact", json=body)
    assert again.status_code == 200, again.text
    assert again.json()["outcome"] == "nothing-to-compact"
    assert again.json()["summary_position"] is None


async def test_threads_compact_is_refused_while_the_agent_works_and_for_another_account(
    harness, api_emits, monkeypatch: pytest.MonkeyPatch
) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = await _long_thread(sessions, owner)

    async def complete(_messages: list[BaseMessage]) -> BaseMessage:
        raise AssertionError("a refused compaction calls no model")

    service = _service(main, sessions, monkeypatch, complete)
    body = {"devops_agent_thread_id": str(thread_id), "routing_model_id": "___probe___-model"}
    release = asyncio.Event()
    running = asyncio.create_task(release.wait())
    service._runs_by_thread_id[thread_id] = running

    busy = await browser.post("/api/v1/devops-agent/threads/compact", json=body)

    release.set()
    await running
    del service._runs_by_thread_id[thread_id]
    assert busy.status_code == 409, busy.text
    assert "still working in this conversation" in busy.json()["detail"]
    assert "Fix:" in busy.json()["detail"]

    unknown = await browser.post(
        "/api/v1/devops-agent/threads/compact",
        json={**body, "devops_agent_thread_id": str(uuid.uuid4())},
    )
    assert unknown.status_code == 404
    assert api_emits == []
    roles = [view.role for view in await service.store.message_views(owner, thread_id)]
    assert roles == ["user", "assistant"]


async def test_threads_compact_answers_why_the_summary_could_not_be_written(
    harness, api_emits, monkeypatch: pytest.MonkeyPatch
) -> None:
    main, browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = await _long_thread(sessions, owner)

    async def complete(_messages: list[BaseMessage]) -> BaseMessage:
        raise openai.APIConnectionError(
            request=httpx.Request("POST", "http://___probe___-gateway/v1/chat/completions")
        )

    service = _service(main, sessions, monkeypatch, complete)

    failed = await browser.post(
        "/api/v1/devops-agent/threads/compact",
        json={"devops_agent_thread_id": str(thread_id), "routing_model_id": "___probe___-model"},
    )

    assert failed.status_code == 502, failed.text
    detail = failed.json()["detail"]
    assert "was not compacted" in detail and "___probe___-model" in detail
    assert "Cause:" in detail and "Fix:" in detail and "Status page" in detail
    assert api_emits == []
    assert service.thread_is_running(thread_id) is False
    roles = [view.role for view in await service.store.message_views(owner, thread_id)]
    assert roles == ["user", "assistant"]


async def test_the_compact_message_compacts_and_ends_like_a_run(
    harness, socket_emits, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane.devops_agent import socket_events

    main, _browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = await _long_thread(sessions, owner)

    async def complete(_messages: list[BaseMessage]) -> BaseMessage:
        return AIMessage(content=SUMMARY)

    service = _service(main, sessions, monkeypatch, complete)

    await socket_events._compact_to_end(
        "socket-___probe___", service, owner, thread_id, "___probe___-model", None
    )

    assert [event for event, _data in socket_emits] == [
        "compaction_started", "compaction_finished", "done",
    ]
    assert socket_emits[0][1] == {"trigger": "operator"}
    assert socket_emits[1][1]["outcome"] == "compacted"
    assert service.is_running("socket-___probe___") is False


async def test_a_failed_compact_message_shows_the_reason_and_its_error_report(
    harness, socket_emits, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane.devops_agent import socket_events

    main, _browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = await _long_thread(sessions, owner)
    monkeypatch.setattr(
        compaction, "record_error_report", AsyncMock(return_value="___probe___-report")
    )

    async def complete(_messages: list[BaseMessage]) -> BaseMessage:
        raise KeyError("___probe___")

    service = _service(main, sessions, monkeypatch, complete)

    await socket_events._compact_to_end(
        "socket-___probe___", service, owner, thread_id, "___probe___-model", None
    )

    assert [event for event, _data in socket_emits] == [
        "compaction_started", "compaction_failed", "done",
    ]
    failed = socket_emits[1][1]
    assert failed["error_report_id"] == "___probe___-report"
    assert "defect of the control plane" in failed["message"]
    assert "KeyError" in failed["message"] and "___probe___" in failed["message"]
    assert compaction.record_error_report.await_args.kwargs["error"].retryable is False


async def test_a_stop_ends_a_compaction_before_its_summary_is_written(
    harness, socket_emits, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane.devops_agent import socket_events

    main, _browser, sessions = harness
    owner = await _owner_id(sessions)
    thread_id = await _long_thread(sessions, owner)
    summary_requested = asyncio.Event()

    async def complete(_messages: list[BaseMessage]) -> BaseMessage:
        summary_requested.set()
        await asyncio.Event().wait()  # until the stop cancels the compaction
        raise AssertionError("the compaction was not stopped")

    service = _service(main, sessions, monkeypatch, complete)
    command = asyncio.create_task(
        socket_events._compact_to_end(
            "socket-___probe___", service, owner, thread_id, "___probe___-model", None
        )
    )
    await summary_requested.wait()
    assert service.thread_is_running(thread_id) is True

    assert await service.stop_thread_run(thread_id) is True
    await command

    assert [event for event, _data in socket_emits] == ["compaction_started", "cancelled"]
    roles = [view.role for view in await service.store.message_views(owner, thread_id)]
    assert roles == ["user", "assistant"]


# --- The export ---------------------------------------------------------------------


async def test_the_export_shows_where_the_conversation_was_compacted(harness) -> None:
    _main, _browser, sessions = harness
    owner = await _owner_id(sessions)
    store = DevopsAgentThreadStore(sessions)
    thread_id = await _long_thread(sessions, owner)
    await store.append_compaction_summary(
        owner, thread_id, summary=SUMMARY, first_kept_position=None, expected_position=2
    )
    (thread,) = await store.list_threads(owner)

    markdown = thread_markdown(thread, await store.message_views(owner, thread_id))

    assert "## Conversation compacted (" in markdown
    assert "before message 2:" in markdown and SUMMARY in markdown
    assert LIMIT in markdown

