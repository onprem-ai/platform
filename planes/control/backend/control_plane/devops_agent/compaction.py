"""Compaction of a DevOps agent conversation: a summary takes the place of old messages
in what the model reads, so a long conversation stays inside the model's context.

One compaction (``compact_thread``) reads the thread, chooses the oldest message the
model keeps reading in full (``plan_compaction``), has the model write a summary of
what lies before it (``summarize``), and appends the summary as one more message of the
thread (``DevopsAgentThreadStore.append_compaction_summary``). No message is deleted:
the page and the export keep the whole conversation.

It runs in two ways, with the same code: on its own, when the operator sends
``/compact`` or a client calls ``threads/compact`` (``DevopsAgentService``), and inside
a run, before a model call whose context is close to the model's limit (``runner``).

What the design guards against, each a failure other agents reported
(docs/architecture/devops-agent.md, "Compaction"):

- A summary loses the operator's limits ("do not restart anything until I say so").
  The operator's messages are never summarized: the model reads them word for word
  beside the summary (``threads.compacted_context``).
- A summary that drops conclusions makes the agent do finished work again. The summary's
  form asks for what is done and found first, and names open confirmations as open.
- A summary read as an instruction. It is framed as a record, and it carries no
  "continue" message of its own.
- A cut between a tool call and its result. The kept part starts at an operator message
  or an answer, never at a tool result.
- A history too long for one summary request. It is summarized in parts, each part with
  the summary so far.
"""

import json
import re
import uuid
from collections.abc import Awaitable, Callable
from enum import StrEnum

import openai
from langchain_core.messages import BaseMessage, HumanMessage, SystemMessage
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.devops_agent.threads import (
    COMPACTION_SUMMARY_ROLE,
    ConversationChanged,
    DevopsAgentMessageView,
    DevopsAgentThreadStore,
    message_text,
    newest_compaction_summary,
)
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import UNEXPECTED_EXCEPTION_CODE
from control_plane.error_reports.seed import record_error_report
from control_plane.service_uptime import deployed_model_context_lengths
from control_plane.smoke_test_failures import operator_message

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The operator's message that compacts the conversation instead of asking the agent.
COMPACT_COMMAND = "/compact"

#: A run compacts before a model call whose context is larger than this part of the
#: model's context window. The rest is room for the answer, its thinking, and the tool
#: results of the next step.
COMPACTION_TRIGGER_FRACTION = 0.8

#: The newest messages the model keeps reading in full: this part of the model's context
#: window, measured from the end of the conversation.
KEPT_FRACTION = 0.2

#: The size of the kept part when the model's context window is not known.
KEPT_TOKENS_WITHOUT_WINDOW = 20_000

#: How many characters count as one token where no model reported a count. Lower than
#: the usual 4 for English prose, because tool results are JSON, ids and log lines.
CHARACTERS_PER_TOKEN = 3

#: The ceiling of one summary completion. A reasoning model spends tokens before it
#: writes, so the ceiling is well above the summary's own length.
SUMMARY_COMPLETION_MAXIMUM_TOKENS = 6_000

#: The most characters of one message or tool result the summary request carries: its
#: start and its end, with the number of characters left out between them.
TRANSCRIPT_ENTRY_CHARACTER_LIMIT = 6_000
_TRANSCRIPT_ENTRY_HEAD_CHARACTERS = 4_000

#: The transcript characters of one summary request when the model's context window is
#: not known, and the least a request carries however small the window is.
TRANSCRIPT_CHARACTERS_WITHOUT_WINDOW = 120_000
MINIMUM_TRANSCRIPT_CHARACTERS = 8_000

#: Tokens of one summary request that are not transcript: the instructions and the
#: request's framing.
_SUMMARY_REQUEST_OVERHEAD_TOKENS = 1_500

#: The error code of a compaction that failed for a reason the operator acts on.
COMPACTION_FAILED_CODE = "devops-agent-compaction-failed"

SUMMARY_INSTRUCTIONS = """\
You write the summary of the earlier part of a conversation between an operator and the \
DevOps agent of an onprem.ai control plane. The agent will read your summary instead of \
that part, and continue the work from it. The operator's own messages are kept word for \
word beside your summary, so do not copy them.

Write under these headings, in this order. Write "(none)" under a heading with nothing \
to say.

## Goal
What the operator wants, in one or two lines.

## Done and found
What the agent finished and what it found out, each with its evidence: the exact ids, \
names, values, error texts and error report ids. State a finished thing as finished, so \
it is not done again.

## Changes made
Every command that changed something on the control plane, and its result.

## Waiting for the operator
Every change the agent proposed that the operator has not confirmed yet. Say that it is \
not confirmed. Never turn a proposal into a task.

## Failed approaches
What was tried and did not work, with the reason, so it is not tried again.

## Next step
The one next step, only when the conversation itself states it.

Rules:
- Short lines and lists, no prose paragraphs. At most 700 words.
- Copy ids, names, numbers and commands exactly as they are written.
- Write only what the transcript says. Leave out what you are not sure of.
- This is a record. Do not write instructions to the agent.
"""


class CompactionTrigger(StrEnum):
    """Why a conversation is compacted."""

    #: A run's context came close to the model's limit, or the model refused it as too
    #: long.
    AUTOMATIC = "automatic"
    #: The operator sent /compact, or a client called threads/compact.
    OPERATOR = "operator"


class CompactionOutcome(StrEnum):
    """What a compaction did."""

    #: A summary was written; the model reads it from now on.
    COMPACTED = "compacted"
    #: Nothing was written: no earlier answer or tool result is left to summarize.
    NOTHING_TO_COMPACT = "nothing-to-compact"


class CompactionResult(BaseModel):
    """What one compaction did, as threads/compact and the ``compaction_finished`` event
    answer it."""

    model_config = _STRICT

    outcome: CompactionOutcome
    #: The position of the summary among the thread's messages; null when nothing was
    #: written.
    summary_position: int | None
    #: The position of the oldest earlier message the agent still reads in full. Equal
    #: to summary_position when it reads none of them. Null when nothing was written.
    first_kept_position: int | None
    #: How many earlier messages the summary covers. The agent no longer reads the
    #: answers and tool results among them; the operator's messages among them it still
    #: reads word for word beside the summary.
    summarized_message_count: int
    #: The summary's text; null when nothing was written.
    summary: str | None


class CompactionFailed(Exception):
    """A compaction that stopped for a reason the operator acts on; the message says
    what happened."""


class CompactionPlan(BaseModel):
    """Which messages one compaction summarizes, and where the model's full reading
    starts after it."""

    model_config = _STRICT

    #: The summary this one continues, when the thread was compacted before.
    previous_summary: str | None
    #: The messages the new summary stands for, oldest first.
    summarized: list[DevopsAgentMessageView]
    #: The oldest message the model keeps reading in full; null when it keeps none.
    first_kept_position: int | None
    #: The thread's next position when it was read: where the summary is written.
    next_position: int


def estimated_tokens(characters: int) -> int:
    """Tokens of a text of this many characters, where no model reported a count."""
    return characters // CHARACTERS_PER_TOKEN + 1


def _view_characters(view: DevopsAgentMessageView) -> int:
    calls = sum(
        len(call.tool_name)
        + len(call.arguments if isinstance(call.arguments, str) else json.dumps(call.arguments))
        for call in view.tool_calls
    )
    return len(view.content) + calls


def kept_tokens(context_window_tokens: int | None) -> int:
    """The size of the part the model keeps reading in full."""
    if context_window_tokens is None:
        return KEPT_TOKENS_WITHOUT_WINDOW
    return int(context_window_tokens * KEPT_FRACTION)


def plan_compaction(
    views: list[DevopsAgentMessageView], *, kept_token_budget: int, forced: bool
) -> CompactionPlan | None:
    """Choose what one compaction summarizes; None when there is nothing to summarize.

    The messages in question are the ones the model reads in full now: all of them, or
    those from the newest summary's ``first_kept_position`` on. Counted from the newest,
    as many as fit ``kept_token_budget`` stay; the rest is summarized. The kept part
    starts at an operator message or an answer, never at a tool result, so a tool call
    and its result stay together.

    A summary is worth its model call only when it stands for at least one answer or
    tool result: the operator's messages are carried word for word in any case. When the
    kept part leaves no such message and ``forced`` is set (the operator asked), every
    message is summarized and none is kept."""
    previous = newest_compaction_summary(views)
    since = previous.first_kept_position if previous is not None else 0
    assert since is not None
    readable = [
        view
        for view in views
        if view.role != COMPACTION_SUMMARY_ROLE and view.position >= since
    ]
    next_position = views[-1].position + 1 if views else 0

    cut = len(readable)
    budget = kept_token_budget
    while cut > 0:
        cost = estimated_tokens(_view_characters(readable[cut - 1]))
        if cost > budget:
            break
        budget -= cost
        cut -= 1
    while cut < len(readable) and readable[cut].role == "tool":
        cut += 1

    def worth_a_summary(summarized: list[DevopsAgentMessageView]) -> bool:
        return any(view.role in ("assistant", "tool") for view in summarized)

    if not worth_a_summary(readable[:cut]):
        if not forced or not worth_a_summary(readable):
            return None
        cut = len(readable)
    return CompactionPlan(
        previous_summary=previous.content if previous is not None else None,
        summarized=readable[:cut],
        first_kept_position=readable[cut].position if cut < len(readable) else None,
        next_position=next_position,
    )


def _cut_entry(text: str) -> str:
    if len(text) <= TRANSCRIPT_ENTRY_CHARACTER_LIMIT:
        return text
    tail_characters = TRANSCRIPT_ENTRY_CHARACTER_LIMIT - _TRANSCRIPT_ENTRY_HEAD_CHARACTERS
    left_out = len(text) - TRANSCRIPT_ENTRY_CHARACTER_LIMIT
    return (
        text[:_TRANSCRIPT_ENTRY_HEAD_CHARACTERS]
        + f"\n... ({left_out} characters left out) ...\n"
        + text[-tail_characters:]
    )


def transcript_entries(views: list[DevopsAgentMessageView]) -> list[str]:
    """The messages as the lines of a transcript the summarizing model reads: who said
    what, each tool call with its arguments, each result with its tool's name."""
    entries: list[str] = []
    for view in views:
        if view.role == "user":
            entries.append(f"Operator: {_cut_entry(view.content)}")
        elif view.role == "tool":
            entries.append(f"Result of {view.tool_name or 'a tool'}: {_cut_entry(view.content)}")
        elif view.role == "assistant":
            if view.content.strip():
                stopped = " (stopped by the operator)" if view.stopped_by_operator else ""
                entries.append(f"Agent{stopped}: {_cut_entry(view.content)}")
            for call in view.tool_calls:
                arguments = (
                    call.arguments
                    if isinstance(call.arguments, str)
                    else json.dumps(call.arguments)
                )
                entries.append(f"Agent called {call.tool_name}: {_cut_entry(arguments)}")
    return entries


def transcript_parts(entries: list[str], part_characters: int) -> list[str]:
    """The transcript in parts of at most ``part_characters`` each (one entry alone may
    be longer: an entry is never split), in order."""
    parts: list[str] = []
    current: list[str] = []
    size = 0
    for entry in entries:
        if current and size + len(entry) > part_characters:
            parts.append("\n\n".join(current))
            current, size = [], 0
        current.append(entry)
        size += len(entry) + 2
    if current:
        parts.append("\n\n".join(current))
    return parts


def transcript_part_characters(context_window_tokens: int | None, previous_summary: str | None) -> int:
    """How many transcript characters one summary request carries, so the request, the
    summary so far and the summary's own ceiling fit the model's context window."""
    if context_window_tokens is None:
        return TRANSCRIPT_CHARACTERS_WITHOUT_WINDOW
    room_tokens = (
        context_window_tokens
        - SUMMARY_COMPLETION_MAXIMUM_TOKENS
        - _SUMMARY_REQUEST_OVERHEAD_TOKENS
        - estimated_tokens(len(previous_summary or ""))
        # The summary so far grows to at most one completion.
        - SUMMARY_COMPLETION_MAXIMUM_TOKENS
    )
    return max(MINIMUM_TRANSCRIPT_CHARACTERS, room_tokens * CHARACTERS_PER_TOKEN)


def _summary_request(
    summary_so_far: str | None, part: str, what_to_keep: str | None
) -> list[BaseMessage]:
    sections: list[str] = []
    if summary_so_far:
        sections.append(
            "The summary so far, of what came before this transcript. Write one summary "
            "that covers both: keep what still holds, and change what the transcript "
            "changes (a waiting change that was confirmed and made moves to Changes "
            f"made).\n\n{summary_so_far}"
        )
    sections.append(f"The transcript:\n\n{part}")
    if what_to_keep:
        sections.append(
            "The operator asked that the summary keeps this in particular:\n\n" + what_to_keep
        )
    sections.append("Write the summary now, under the headings.")
    return [
        SystemMessage(content=SUMMARY_INSTRUCTIONS),
        HumanMessage(content="\n\n---\n\n".join(sections)),
    ]


#: One summary completion: the request's messages in, the model's answer out.
SummaryCompletion = Callable[[list[BaseMessage]], Awaitable[BaseMessage]]


async def summarize(
    plan: CompactionPlan,
    *,
    complete: SummaryCompletion,
    context_window_tokens: int | None,
    what_to_keep: str | None,
) -> str:
    """The summary of the plan's messages, written by the model: one request when the
    transcript fits, else one request per part, each with the summary so far."""
    parts = transcript_parts(
        transcript_entries(plan.summarized),
        transcript_part_characters(context_window_tokens, plan.previous_summary),
    )
    summary = plan.previous_summary
    for number, part in enumerate(parts, start=1):
        answer = await complete(_summary_request(summary, part, what_to_keep))
        text = message_text(answer).strip()
        if not text:
            finish = (answer.response_metadata or {}).get("finish_reason")
            raise CompactionFailed(
                f"the model wrote no summary for part {number} of {len(parts)} "
                f"(finish reason {finish!r}): its thinking took the whole answer, or it "
                "answered nothing"
            )
        summary = text
    assert summary is not None
    return summary


async def compact_thread(
    *,
    store: DevopsAgentThreadStore,
    owner_user_id: uuid.UUID,
    thread_id: uuid.UUID,
    complete: SummaryCompletion,
    context_window_tokens: int | None,
    what_to_keep: str | None,
    forced: bool,
) -> CompactionResult:
    """Compact one thread: summarize what lies before the kept part, and append the
    summary as the thread's next message. Nothing is written when there is nothing to
    summarize, or when the model call fails (the failure is raised)."""
    views = await store.message_views(owner_user_id, thread_id)
    plan = plan_compaction(
        views, kept_token_budget=kept_tokens(context_window_tokens), forced=forced
    )
    if plan is None:
        return CompactionResult(
            outcome=CompactionOutcome.NOTHING_TO_COMPACT,
            summary_position=None,
            first_kept_position=None,
            summarized_message_count=0,
            summary=None,
        )
    summary = await summarize(
        plan,
        complete=complete,
        context_window_tokens=context_window_tokens,
        what_to_keep=what_to_keep,
    )
    try:
        summary_position = await store.append_compaction_summary(
            owner_user_id,
            thread_id,
            summary=summary,
            first_kept_position=plan.first_kept_position,
            expected_position=plan.next_position,
        )
    except ConversationChanged as error:
        raise CompactionFailed(
            f"a message was added to the conversation while its summary was written ({error})"
        ) from error
    return CompactionResult(
        outcome=CompactionOutcome.COMPACTED,
        summary_position=summary_position,
        first_kept_position=(
            summary_position if plan.first_kept_position is None else plan.first_kept_position
        ),
        summarized_message_count=len(plan.summarized),
        summary=summary,
    )


async def model_context_window_tokens(
    session_factory: async_sessionmaker[AsyncSession], routing_model_id: str
) -> int | None:
    """The context window of a deployed model, as its deploy profile declares it; None
    when the profile declares none, or the model is not deployed."""
    async with session_factory() as database_session:
        return (await deployed_model_context_lengths(database_session)).get(routing_model_id)


def parse_compact_command(message: str) -> tuple[bool, str | None]:
    """Whether an operator message is the /compact command, and the text after it (what
    the summary should keep in particular; None when there is none). ``/compact`` alone
    or followed by white space: ``/compaction`` is an ordinary message."""
    stripped = message.strip()
    if stripped != COMPACT_COMMAND and not re.match(rf"{re.escape(COMPACT_COMMAND)}\s", stripped):
        return False, None
    what_to_keep = stripped[len(COMPACT_COMMAND) :].strip()
    return True, what_to_keep or None


#: What a model server answers when the request is longer than its context window: the
#: texts of vLLM, SGLang, llama.cpp and the OpenAI API.
_CONTEXT_OVERFLOW_PATTERNS = (
    re.compile(r"maximum context length", re.IGNORECASE),
    re.compile(r"context[ _]length[ _]exceeded", re.IGNORECASE),
    re.compile(r"max_model_len", re.IGNORECASE),
    re.compile(r"exceeds? the (available )?context (size|window|length)", re.IGNORECASE),
    re.compile(r"prompt is too long", re.IGNORECASE),
)
_CONTEXT_WINDOW_IN_ERROR = re.compile(
    r"maximum context length is (\d+)|max_model_len(?:\s*=\s*max_total_tokens)?\s*[=:]?\s*(\d+)",
    re.IGNORECASE,
)


def context_overflow(error: BaseException) -> bool:
    """Whether a model call failed because its request is longer than the model's
    context window (an HTTP 400 whose text says so)."""
    if not isinstance(error, openai.APIStatusError) or error.status_code not in (400, 413):
        return False
    return any(pattern.search(str(error)) for pattern in _CONTEXT_OVERFLOW_PATTERNS)


def context_window_in_error(error: BaseException) -> int | None:
    """The context window a model server names in its too-long refusal, when it names
    one."""
    match = _CONTEXT_WINDOW_IN_ERROR.search(str(error))
    if match is None:
        return None
    return int(match.group(1) or match.group(2))


_UNCHANGED = "The conversation is unchanged: continue it, or compact it later."


def compaction_failure_message(error: Exception, routing_model_id: str) -> tuple[str, str]:
    """(error code, operator message) of a compaction that failed: expected when the
    model could not write the summary or the conversation changed meanwhile, a defect of
    the control plane otherwise. The conversation is unchanged in every case."""
    what = "The conversation was not compacted."
    if isinstance(error, CompactionFailed):
        return COMPACTION_FAILED_CODE, operator_message(
            what,
            [str(error)],
            [
                f"Send {COMPACT_COMMAND} again.",
                "If it fails again, choose another model at the top of the DevOps Agent "
                f"page, then send {COMPACT_COMMAND}.",
                _UNCHANGED,
            ],
        )
    if isinstance(error, openai.OpenAIError):
        return COMPACTION_FAILED_CODE, operator_message(
            what,
            [
                f"the model {routing_model_id!r} could not write the summary",
                f"{type(error).__name__}: {error}",
            ],
            [
                "Check on the Status page that the model is serving.",
                f"Send {COMPACT_COMMAND} again, or choose another model at the top of the "
                "DevOps Agent page first.",
                _UNCHANGED,
            ],
        )
    return UNEXPECTED_EXCEPTION_CODE, operator_message(
        what,
        ["a defect of the control plane", f"{type(error).__name__}: {error}"],
        ["Send the error report's id to support.", _UNCHANGED],
    )


async def report_compaction_failure(
    error: Exception,
    *,
    routing_model_id: str,
    owner_user_id: uuid.UUID,
    thread_id: uuid.UUID,
) -> tuple[str, str]:
    """Write the error report of a compaction that failed; answers (operator message,
    error report id) for the event or the response that shows the failure."""
    code, message = compaction_failure_message(error, routing_model_id)
    error_report_id = await record_error_report(
        domain="devops-agent",
        operation="devops agent compaction",
        error=ErrorDetailView(
            code=code,
            message=message,
            retryable=code != UNEXPECTED_EXCEPTION_CODE,
            context={"routing_model_id": routing_model_id},
        ),
        exception=error,
        involved_object_ids={"devops_agent_thread_id": str(thread_id)},
        request_capture=None,
        authenticated_user_id=str(owner_user_id),
        client_ip=None,
    )
    return message, error_report_id
