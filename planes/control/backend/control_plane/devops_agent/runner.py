"""One run of the DevOps agent: the operator's message, the tool-calling loop, the answer.

The loop is LangGraph's: a model node that answers or asks for tool calls, a tool node
that runs them, and back to the model until it answers without a tool call. The model is
the one the operator chose on the page, reached through this deployment's API gateway
with the control plane's own ``devops-agent`` service key, the way the smoke test and
the playground reach it.

The conversation lives in PostgreSQL (``threads``), not in the graph: a run reads the
thread, runs the graph over it with no checkpointer, and appends every completed step
-- the model's answer with its tool calls, each tool result -- as LangGraph reports it.
A run stopped by the operator stores what the operator already saw: the text streamed
so far, and a stopped result for each tool call that never finished.

What a run emits, in order, through ``emit``:

- ``thinking_chunk`` ``{content}``: the next piece of the model's reasoning, while it
  thinks before it answers or calls a tool (engines that stream it apart from the
  answer, such as vLLM with a reasoning parser). Shown live, not stored.
- ``message_chunk`` ``{content}``: the next piece of the answer's text.
- ``tool_start`` ``{tool, tool_call_id, input}``: a tool call begins.
- ``tool_end`` ``{tool, tool_call_id, output, success}``: it answered.
- ``thread_title`` ``{thread_id, title}``: the thread got its title (first answer only).
- ``model_call_retried`` ``{attempt, maximum_attempts, reason}``: a model call failed with a
  retryable error before it showed anything, and is made again.
- one terminal event: ``done``, ``cancelled`` (the operator stopped it), or ``error``
  ``{message, error_report_id}``.
"""

import asyncio
import logging
import uuid
from collections.abc import Awaitable, Callable
from typing import Any

import httpx
import openai
from langchain_core.messages import (
    AIMessage,
    AIMessageChunk,
    BaseMessage,
    HumanMessage,
    SystemMessage,
    ToolMessage,
)
from langchain_core.tools import BaseTool
from langchain_core.outputs import ChatGenerationChunk
from langchain_openai import ChatOpenAI
from langgraph.graph import START, MessagesState, StateGraph
from langgraph.prebuilt import ToolNode, tools_condition

from control_plane.devops_agent.prompt import (
    build_system_prompt,
    current_time_section,
    own_model_section,
    own_model_services,
)
from control_plane.devops_agent.threads import (
    STOPPED_TOOL_RESULT,
    DevopsAgentThreadStore,
    message_text,
)
from control_plane.devops_agent.titles import (
    title_from_completion,
    title_from_first_message,
    title_prompt,
)
from control_plane.devops_agent.tools import TOOL_FAILURE_PREFIX, tool_result_failed
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import UNEXPECTED_EXCEPTION_CODE
from control_plane.error_reports.seed import record_error_report
from control_plane.log_expectations import log_expected_exception
from control_plane.outbound_http import AsyncHttpClient

logger = logging.getLogger("uvicorn.error")

#: The most model and tool steps one run takes before it stops and says so.
RECURSION_LIMIT = 1000

#: The ceiling of the title completion. A reasoning model spends tokens before it
#: answers, so the ceiling is generous; the title itself is cut to a line.
TITLE_COMPLETION_MAXIMUM_TOKENS = 500

#: How long one model call may take before the run stops with the reason.
MODEL_CALL_TIMEOUT_SECONDS = 300.0

#: How many times a model call that failed with a retryable error is made again, and
#: the wait before the first retry (each further one waits that much longer).
MODEL_CALL_MAXIMUM_RETRIES = 2
MODEL_CALL_RETRY_BACKOFF_SECONDS = 1.0

#: The HTTP statuses a model call is retried on: the API gateway or the model could
#: not answer now, and a moment later another replica or the same one can.
_RETRYABLE_STATUSES = frozenset({502, 503, 504})

Emit = Callable[[str, dict[str, Any]], Awaitable[None]]


#: The delta fields engines stream a reasoning model's thinking in, apart from its
#: answer: ``reasoning`` (vLLM's reasoning parsers) and ``reasoning_content`` (SGLang,
#: DeepSeek-style servers).
REASONING_DELTA_FIELDS = ("reasoning", "reasoning_content")

#: Where a streamed chunk carries its reasoning text (``AIMessageChunk.additional_kwargs``).
REASONING_KWARG = "reasoning"


class ChatOpenAIWithReasoning(ChatOpenAI):
    """ChatOpenAI that keeps a reasoning model's streamed thinking.

    langchain-openai reads only ``content`` and the tool calls of a streamed delta; it
    drops the reasoning field an engine sends beside them (its documentation says so and
    points to a subclass). This keeps it in the chunk's ``additional_kwargs`` under
    ``REASONING_KWARG``, so the run can show it while the model thinks. The answer text
    and the tool calls are unchanged, and the thinking is never sent back to the model.
    """

    def _convert_chunk_to_generation_chunk(
        self, chunk: dict, default_chunk_class: type, base_generation_info: dict | None
    ) -> ChatGenerationChunk | None:
        generation_chunk = super()._convert_chunk_to_generation_chunk(
            chunk, default_chunk_class, base_generation_info
        )
        choices = chunk.get("choices") or chunk.get("chunk", {}).get("choices") or []
        if generation_chunk is None or not choices:
            return generation_chunk
        delta = choices[0].get("delta") or {}
        reasoning = next(
            (delta[field] for field in REASONING_DELTA_FIELDS if isinstance(delta.get(field), str) and delta[field]),
            None,
        )
        if reasoning is not None and isinstance(generation_chunk.message, AIMessageChunk):
            generation_chunk.message.additional_kwargs[REASONING_KWARG] = reasoning
        return generation_chunk


class DevopsAgentRunFailure(Exception):
    """A run that cannot answer for a reason the operator acts on: the message says
    what happened and the next step."""


class ModelCallAttemptsFailed(Exception):
    """Every attempt of one model call failed with a retryable error; the last error is
    the cause, and each attempt is named."""

    def __init__(self, attempts: list[str]) -> None:
        super().__init__(
            f"{len(attempts)} attempts failed: "
            + "; ".join(f"attempt {number}: {reason}" for number, reason in enumerate(attempts, 1))
        )
        self.attempts = attempts


def model_call_retryable(error: BaseException) -> bool:
    """Whether a model call that failed this way may succeed when made again: HTTP 502,
    503 or 504, a connection failure or a timeout, or an error body that says
    ``retryable: true``. Never a 4xx: the request itself is refused."""
    if isinstance(error, openai.APIStatusError):
        if error.status_code in _RETRYABLE_STATUSES:
            return True
        body = error.body if isinstance(error.body, dict) else {}
        detail = body.get("error", body) if isinstance(body.get("error", body), dict) else {}
        return error.status_code >= 500 and detail.get("retryable") is True
    return isinstance(error, openai.APIConnectionError | httpx.TransportError)


async def report_tool_defect(tool_name: str, error: Exception, owner_user_id: uuid.UUID) -> str:
    """Write the error report of a tool that failed with a defect, and answer the model
    with its id, so the run continues and the operator can send the report."""
    error_report_id = await record_error_report(
        domain="devops-agent",
        operation=f"devops agent tool: {tool_name}",
        error=ErrorDetailView(
            code=UNEXPECTED_EXCEPTION_CODE,
            message=f"The DevOps agent's tool {tool_name} failed ({type(error).__name__}): {error}",
            retryable=False,
            context={"tool": tool_name},
        ),
        exception=error,
        involved_object_ids={},
        request_capture=None,
        authenticated_user_id=str(owner_user_id),
        client_ip=None,
    )
    return (
        f"{TOOL_FAILURE_PREFIX}: the tool {tool_name} failed with a defect of the control "
        f"plane, not of your call. Error report {error_report_id} was written; tell the "
        "operator its id so they can send it to support."
    )


class DevopsAgentRun:
    """One operator message on one thread, run to its answer."""

    def __init__(
        self,
        *,
        store: DevopsAgentThreadStore,
        owner_user_id: uuid.UUID,
        thread_id: uuid.UUID,
        message: str,
        routing_model_id: str,
        api_gateway_base_url: str,
        api_gateway_key: str,
        tools: list[BaseTool],
        emit: Emit,
        http_client: AsyncHttpClient,
        retry_wait: Callable[[float], Awaitable[None]] = asyncio.sleep,
    ) -> None:
        self._store = store
        # Waits before a model call is made again: asyncio.sleep, a test's gate in tests.
        self._retry_wait = retry_wait
        self._owner_user_id = owner_user_id
        self._thread_id = thread_id
        self._message = message
        self._routing_model_id = routing_model_id
        self._api_gateway_v1_url = f"{api_gateway_base_url.rstrip('/')}/v1"
        self._api_gateway_key = api_gateway_key
        self._tools = tools
        self._emit = emit
        self._http_client = http_client
        self._system_prompt = ""
        #: Text streamed in the model call that is running, not yet stored.
        self._unstored_text: list[str] = []
        #: How many pieces of answer text or thinking the operator was shown in this run:
        #: a model call that showed any is never made again.
        self._shown_chunks = 0
        #: The start of the answer, for the title.
        self._answer_start = ""
        # The model's answers this run, and whether the latest one said nothing.
        self._model_steps = 0
        self._last_answer_empty = False
        self._last_answer_finish_reason: str | None = None

    @property
    def routing_model_id(self) -> str:
        """The model the operator chose for this run."""
        return self._routing_model_id

    def _model(self, *, max_tokens: int | None = None) -> ChatOpenAI:
        return ChatOpenAIWithReasoning(
            base_url=self._api_gateway_v1_url,
            model=self._routing_model_id,
            api_key=self._api_gateway_key,  # type: ignore[arg-type]
            temperature=0.1,
            streaming=max_tokens is None,
            max_completion_tokens=max_tokens,
            timeout=MODEL_CALL_TIMEOUT_SECONDS,
            max_retries=0,
            http_async_client=self._http_client,
        )

    async def _call_with_retries(self, call: Callable[[], Awaitable[BaseMessage]]) -> BaseMessage:
        """One model call, made again when it failed with a retryable error before it
        showed the operator anything, answer text or thinking (model_call_retryable), at most
        MODEL_CALL_MAXIMUM_RETRIES times, after MODEL_CALL_RETRY_BACKOFF_SECONDS times the
        attempt number. Each retry emits ``model_call_retried`` (the conversation shows
        one line); when every attempt failed, the last error is raised carrying every
        attempt (ModelCallAttemptsFailed), and the run's error report names them.

        A hand-rolled loop rather than the OpenAI client's own ``max_retries``: the
        client would retry a stream that already showed text, and the operator would not
        see that a retry happened."""
        attempts: list[str] = []
        while True:
            shown_before = self._shown_chunks
            try:
                return await call()
            except asyncio.CancelledError:
                raise
            except Exception as error:
                showed_output = self._shown_chunks > shown_before
                attempts.append(f"{type(error).__name__}: {error}")
                if (
                    showed_output
                    or not model_call_retryable(error)
                    or len(attempts) > MODEL_CALL_MAXIMUM_RETRIES
                ):
                    if len(attempts) > 1:
                        raise ModelCallAttemptsFailed(attempts) from error
                    raise
                await self._emit(
                    "model_call_retried",
                    {
                        "attempt": len(attempts) + 1,
                        "maximum_attempts": MODEL_CALL_MAXIMUM_RETRIES + 1,
                        "reason": attempts[-1],
                    },
                )
                logger.info(
                    "A DevOps agent model call to %r failed with a retryable error (%s); "
                    "trying again (attempt %d of %d)",
                    self._routing_model_id,
                    attempts[-1],
                    len(attempts) + 1,
                    MODEL_CALL_MAXIMUM_RETRIES + 1,
                )
                await self._retry_wait(MODEL_CALL_RETRY_BACKOFF_SECONDS * len(attempts))

    def _graph(self) -> Any:
        model = self._model().bind_tools(self._tools)

        async def call_model(state: MessagesState) -> dict[str, list[BaseMessage]]:
            prompt = SystemMessage(
                content=f"{self._system_prompt}\n\n{current_time_section()}"
            )
            return {
                "messages": [
                    await self._call_with_retries(
                        lambda: model.ainvoke([prompt, *state["messages"]])
                    )
                ]
            }

        owner_user_id = self._owner_user_id

        async def run_tool_reporting_defects(request: Any, execute: Any) -> Any:
            try:
                return await execute(request)
            except asyncio.CancelledError:
                raise
            except Exception as error:  # noqa: BLE001 -- answered to the model with its report
                tool_call = request.tool_call
                return ToolMessage(
                    content=await report_tool_defect(tool_call["name"], error, owner_user_id),
                    tool_call_id=tool_call["id"],
                    name=tool_call["name"],
                    status="error",
                )

        graph = StateGraph(MessagesState)
        graph.add_node("agent", call_model)
        graph.add_node("tools", ToolNode(self._tools, awrap_tool_call=run_tool_reporting_defects))
        graph.add_edge(START, "agent")
        graph.add_conditional_edges("agent", tools_condition)
        graph.add_edge("tools", "agent")
        return graph.compile()

    async def run(self) -> None:
        """Run the message to its answer and emit its events; raises ``CancelledError``
        when the operator stopped it, after storing what they saw."""
        fixed_prompt = await asyncio.to_thread(build_system_prompt)
        services = await own_model_services(self._store.session_factory, self._routing_model_id)
        self._system_prompt = f"{fixed_prompt}\n\n{own_model_section(self._routing_model_id, services)}"
        await self._store.ensure_thread(self._owner_user_id, self._thread_id)
        conversation = await self._store.conversation(self._owner_user_id, self._thread_id)
        user_message = HumanMessage(content=self._message)
        await self._store.append(self._owner_user_id, self._thread_id, [user_message])
        graph = self._graph()
        try:
            async for mode, data in graph.astream(
                {"messages": [*conversation, user_message]},
                config={"recursion_limit": RECURSION_LIMIT},
                stream_mode=["messages", "updates"],
            ):
                if mode == "messages":
                    await self._on_message(data)
                else:
                    await self._on_update(data)
        except asyncio.CancelledError:
            await asyncio.shield(self._store_stopped_run())
            raise
        # The run ends on the model's last answer. One with no text and no tool call
        # leaves the operator with nothing to read, whatever earlier steps of the same
        # run showed: it fails with the reason, and its error report.
        if self._last_answer_empty:
            raise DevopsAgentRunFailure(self._empty_answer_message())
        await self._title_thread()

    def _empty_answer_message(self) -> str:
        finish = self._last_answer_finish_reason
        if self._model_steps == 1:
            return (
                f"The model {self._routing_model_id!r} answered with nothing: no text and no "
                "tool call. Its serving configuration most likely does not support tool "
                "calling. Choose another model on the DevOps Agent page, or check the "
                "model's deploy profile."
            )
        if finish == "length":
            cause = (
                "it reached its token limit before it wrote anything (finish reason "
                "'length'): its thinking took every token"
            )
        else:
            cause = f"finish reason {finish!r}" if finish is not None else "no finish reason"
            cause = f"the model stopped without writing anything ({cause})"
        return (
            f"The model {self._routing_model_id!r} ended its answer after "
            f"{self._model_steps - 1} earlier steps with no text and no tool call: {cause}. "
            "What it did so far is in the conversation above. Send a message such as "
            "'continue' to let it finish, or ask it to sum up where it stands."
        )

    async def _on_message(self, data: tuple[BaseMessage, dict[str, Any]]) -> None:
        message, metadata = data
        if metadata.get("langgraph_node") != "agent" or not isinstance(message, AIMessageChunk):
            return
        reasoning = message.additional_kwargs.get(REASONING_KWARG)
        if isinstance(reasoning, str) and reasoning:
            # Shown to the operator: a model call that fails after this is not made
            # again (_call_with_retries), or the thinking would show twice.
            self._shown_chunks += 1
            await self._emit("thinking_chunk", {"content": reasoning})
        text = message_text(message)
        if not text:
            return
        self._unstored_text.append(text)
        self._shown_chunks += 1
        if len(self._answer_start) < 4000:
            self._answer_start += text
        await self._emit("message_chunk", {"content": text})

    async def _on_update(self, data: dict[str, Any]) -> None:
        for node, update in data.items():
            messages: list[BaseMessage] = (update or {}).get("messages", [])
            if not messages:
                continue
            await self._store.append(self._owner_user_id, self._thread_id, messages)
            if node == "agent":
                self._unstored_text.clear()
                self._note_answer(messages[-1])
            for message in messages:
                if isinstance(message, AIMessage):
                    for call in message.tool_calls:
                        await self._emit(
                            "tool_start",
                            {
                                "tool": call["name"],
                                "tool_call_id": call.get("id"),
                                "input": call.get("args", {}),
                            },
                        )
                elif isinstance(message, ToolMessage):
                    output = message_text(message)
                    await self._emit(
                        "tool_end",
                        {
                            "tool": message.name,
                            "tool_call_id": message.tool_call_id,
                            "output": output,
                            "success": not tool_result_failed(output),
                        },
                    )

    def _note_answer(self, answer: BaseMessage) -> None:
        """Remember whether the model's latest answer said anything, and why it ended."""
        self._model_steps += 1
        tool_calls = answer.tool_calls if isinstance(answer, AIMessage) else []
        self._last_answer_empty = not message_text(answer).strip() and not tool_calls
        finish = (answer.response_metadata or {}).get("finish_reason")
        self._last_answer_finish_reason = finish if isinstance(finish, str) else None

    async def _store_stopped_run(self) -> None:
        """Store what the operator saw of a stopped run: the streamed text, and a stopped
        result for each tool call that never answered."""
        try:
            stopped: list[BaseMessage] = []
            text = "".join(self._unstored_text)
            if text:
                stopped.append(AIMessage(content=text))
            if stopped:
                await self._store.append(
                    self._owner_user_id, self._thread_id, stopped, stopped_by_operator=True
                )
            unanswered = await self._store.unanswered_tool_calls(
                self._owner_user_id, self._thread_id
            )
            if unanswered:
                await self._store.append(
                    self._owner_user_id,
                    self._thread_id,
                    [
                        ToolMessage(content=STOPPED_TOOL_RESULT, tool_call_id=call_id, name=name)
                        for call_id, name in unanswered
                    ],
                    stopped_by_operator=True,
                )
        except Exception as error:  # noqa: BLE001 -- the stop itself is what propagates
            log_expected_exception(
                "Could not store the stopped DevOps agent run of thread %s (%s): %s; the "
                "thread shows the run up to its last completed step",
                self._thread_id,
                type(error).__name__,
                error,
            )

    async def _title_thread(self) -> None:
        """Give the thread its title after its first answer, and emit it."""
        if await self._store.title_of(self._owner_user_id, self._thread_id) is not None:
            return
        title: str | None = None
        try:
            completion = await self._model(max_tokens=TITLE_COMPLETION_MAXIMUM_TOKENS).ainvoke(
                title_prompt(self._message, self._answer_start)
            )
            title = title_from_completion(message_text(completion))
        except (httpx.HTTPError, ValueError, OSError) as error:
            # Only the title is lost: the answer is already shown. The thread keeps the
            # first words of the operator's message as its title instead.
            log_expected_exception(
                "The title completion for DevOps agent thread %s failed (%s): %s; the "
                "thread is titled from its first message",
                self._thread_id,
                type(error).__name__,
                error,
            )
        title = title or title_from_first_message(self._message)
        if title is None:
            return
        await self._store.set_title(self._owner_user_id, self._thread_id, title)
        await self._emit("thread_title", {"thread_id": str(self._thread_id), "title": title})
