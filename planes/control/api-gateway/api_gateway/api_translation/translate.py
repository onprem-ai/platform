"""The Anthropic-to-OpenAI translation.

Each of these mappings is a fix the translation needs, and each one is stated here with
its reason:

- **Requests.** A top-level Anthropic ``system`` (string or blocks) becomes the first
  OpenAI system message. Content blocks are classified rather than converted in order:
  ``tool_use`` blocks become ``tool_calls`` on the assistant message, ``tool_result``
  blocks become separate ``role: "tool"`` messages keyed by ``tool_call_id`` -- OpenAI
  has no way to express a tool result inside an assistant turn, and getting this wrong is
  how a model loses the ability to answer about its own tool output. Base64 images become
  ``data:`` URLs. A single text part is unwrapped to a plain string, because that is the
  shape every engine accepts without question. ``tool_choice`` maps ``any`` to ``required``
  and a named tool to OpenAI's specific form.
- **Responses.** Tool-call arguments are parsed as JSON; malformed arguments become an
  empty object with a logged warning carrying a bounded excerpt of the raw string, never
  a failed response -- a model that emitted slightly broken JSON still produced text the
  client should see. A response with no content at all gets one empty text block, because
  Anthropic's schema requires at least one. ``finish_reason`` maps to Anthropic's
  ``stop_reason`` vocabulary (``end_turn`` / ``max_tokens`` / ``tool_use``). The ``model``
  echoed back is the name the client sent, not the engine's internal one, so a client
  that validates the echo agrees with what it asked for.
- **Streaming.** The state machine emits Anthropic's event sequence: a lazy text
  block that starts only when text actually arrives; tool blocks keyed by OpenAI's
  fragment ``index``, started once on the fragment that carries the id and name, streamed
  into by later fragments; the text block closed when a tool block opens; every open
  block closed at the finish.

**``message_delta`` and ``message_stop`` are emitted when the stream ends, not the
moment ``finish_reason`` arrives.** We do not emit them at ``finish_reason`` and read
usage from that chunk, because that chunk carries no counts and
``message_delta.usage.output_tokens`` would be zero: an OpenAI engine asked to include
usage sends the counts in a *later* chunk with an empty ``choices`` list, after
``finish_reason`` and before ``[DONE]``. Anthropic's own stream puts ``message_delta``
after all content anyway, so holding it to the true end of the stream is both legal and
the only way the counts are real. ``content_block_stop`` events still go out immediately
at ``finish_reason``, so a client rendering incrementally sees blocks close on time.

Anthropic request fields with no OpenAI equivalent (``top_k``, ``thinking``) are dropped,
not approximated: inventing a mapping would silently change what the model does.
"""

from __future__ import annotations

import json
import logging
from dataclasses import dataclass, field
from typing import Any

from pydantic import ValidationError

from api_gateway.api_translation.anthropic_types import (
    AnthropicContentBlockDeltaEvent,
    AnthropicContentBlockStartEvent,
    AnthropicContentBlockStartText,
    AnthropicContentBlockStartToolUse,
    AnthropicContentBlockStopEvent,
    AnthropicDeltaUsage,
    AnthropicImageBlock,
    AnthropicInputJsonDelta,
    AnthropicMessage,
    AnthropicMessageDeltaData,
    AnthropicMessageDeltaEvent,
    AnthropicMessagesRequest,
    AnthropicMessagesResponse,
    AnthropicMessageStart,
    AnthropicMessageStartMessage,
    AnthropicMessageStopEvent,
    AnthropicResponseTextBlock,
    AnthropicResponseToolUseBlock,
    AnthropicStreamEvent,
    AnthropicTextBlock,
    AnthropicTextDelta,
    AnthropicToolChoiceAuto,
    AnthropicToolChoiceSpecific,
    AnthropicToolResultMessageBlock,
    AnthropicToolUseBlock,
    AnthropicUsage,
)
from api_gateway.api_translation.openai_types import (
    OpenAiChatRequest,
    OpenAiChatResponse,
    OpenAiContentPartImageUrl,
    OpenAiContentPartText,
    OpenAiFunction,
    OpenAiFunctionCall,
    OpenAiMessage,
    OpenAiStreamChunk,
    OpenAiTool,
    OpenAiToolCall,
    OpenAiToolCallDelta,
    OpenAiToolChoice,
    OpenAiToolChoiceSpecific,
    OpenAiUsage,
)
from api_gateway.outside_json import InvalidJson, parse_outside_json

logger = logging.getLogger("uvicorn.error")

#: How much of an unparseable tool-call argument string reaches the log line. The full
#: string is model output of unbounded length; a bounded excerpt is enough to recognize
#: the failure, and unbounded model output has no place in a log line.
_TOOL_ARGUMENT_EXCERPT_CHARACTERS = 200


def anthropic_request_to_openai(request: AnthropicMessagesRequest) -> OpenAiChatRequest:
    """Translate one Messages API request into a Chat Completions request.

    The ``model`` value passes through untouched: the engine sees the name the client
    sent, which is the same rule the gateway's passthrough paths follow.
    """
    messages: list[OpenAiMessage] = []
    if request.system is not None:
        messages.append(OpenAiMessage(role="system", content=request.system.to_text()))
    for message in request.messages:
        messages.extend(_anthropic_message_to_openai(message))

    tools = (
        [
            OpenAiTool(
                function=OpenAiFunction(
                    name=tool.name, description=tool.description, parameters=tool.input_schema
                )
            )
            for tool in request.tools
        ]
        if request.tools is not None
        else None
    )
    tool_choice = (
        _anthropic_tool_choice_to_openai(request.tool_choice)
        if request.tool_choice is not None
        else None
    )
    return OpenAiChatRequest(
        model=request.model,
        messages=messages,
        stream=request.stream,
        temperature=request.temperature,
        max_tokens=request.max_tokens,
        top_p=request.top_p,
        stop=request.stop_sequences,
        tools=tools,
        tool_choice=tool_choice,
    )


def _anthropic_message_to_openai(message: AnthropicMessage) -> list[OpenAiMessage]:
    """One Anthropic message as one or more OpenAI messages.

    More than one comes out only for tool results, which OpenAI expresses as separate
    ``role: "tool"`` messages rather than blocks inside the turn.
    """
    blocks = message.content.root if not isinstance(message.content.root, str) else None
    if blocks is None:
        return [OpenAiMessage(role=message.role, content=message.content.root)]

    text_parts: list[OpenAiContentPartText] = []
    image_parts: list[OpenAiContentPartImageUrl] = []
    tool_uses: list[OpenAiToolCall] = []
    tool_results: list[AnthropicToolResultMessageBlock] = []
    for block in blocks:
        if isinstance(block, AnthropicTextBlock):
            text_parts.append(OpenAiContentPartText(text=block.text))
        elif isinstance(block, AnthropicImageBlock):
            image_parts.append(
                OpenAiContentPartImageUrl(
                    image_url={"url": f"data:{block.source.media_type};base64,{block.source.data}"}
                )
            )
        elif isinstance(block, AnthropicToolUseBlock):
            tool_uses.append(
                OpenAiToolCall(
                    id=block.id,
                    function=OpenAiFunctionCall(
                        name=block.name, arguments=json.dumps(block.input)
                    ),
                )
            )
        elif isinstance(block, AnthropicToolResultMessageBlock):
            tool_results.append(block)

    if tool_uses:
        # An assistant turn that used tools: text (if any) plus the calls, in one message.
        content = (
            "".join(part.text for part in text_parts) if text_parts else None
        )
        return [
            OpenAiMessage(role="assistant", content=content, tool_calls=tool_uses),
        ]
    if tool_results:
        return [
            OpenAiMessage(
                role="tool",
                content=block.content.to_text(),
                tool_call_id=block.tool_use_id,
            )
            for block in tool_results
        ]
    parts: list[OpenAiContentPartText | OpenAiContentPartImageUrl] = [
        *text_parts,
        *image_parts,
    ]
    if len(parts) == 1 and isinstance(parts[0], OpenAiContentPartText):
        return [OpenAiMessage(role=message.role, content=parts[0].text)]
    if not parts:
        return [OpenAiMessage(role=message.role, content="")]
    return [OpenAiMessage(role=message.role, content=parts)]


def _anthropic_tool_choice_to_openai(
    tool_choice: AnthropicToolChoiceAuto | AnthropicToolChoiceSpecific,
) -> OpenAiToolChoice:
    """Anthropic's tool_choice into OpenAI's.

    ``any`` means the model must use some tool, which is OpenAI's ``required``; a named
    tool is OpenAI's specific form. Anthropic's ``auto`` is OpenAI's ``auto``.
    """
    type_name = tool_choice.type
    if type_name == "any":
        return "required"
    if type_name == "auto":
        return "auto"
    if type_name == "tool":
        return OpenAiToolChoiceSpecific.model_validate(
            {"type": "function", "function": {"name": tool_choice.name}}
        )
    raise ValueError(f"unknown Anthropic tool_choice type {type_name!r}")


def openai_response_to_anthropic(
    response: OpenAiChatResponse, original_model: str
) -> AnthropicMessagesResponse:
    """Translate one Chat Completions response into a Messages API response."""
    content: list[AnthropicResponseTextBlock | AnthropicResponseToolUseBlock] = []
    choice = response.choices[0] if response.choices else None
    if choice is not None:
        text = choice.message.content_text()
        if text:
            content.append(AnthropicResponseTextBlock(text=text))
        for tool_call in choice.message.tool_calls or []:
            content.append(
                AnthropicResponseToolUseBlock(
                    id=tool_call.id,
                    name=tool_call.function.name,
                    input=_tool_call_arguments_as_object(
                        tool_call.id, tool_call.function.name, tool_call.function.arguments
                    ),
                )
            )
    if not content:
        # Anthropic's schema requires at least one content block; an empty text block is
        # the honest representation of a model that said nothing.
        content.append(AnthropicResponseTextBlock(text=""))

    usage = response.usage or OpenAiUsage()
    stop_reason = (
        translate_openai_finish_reason(choice.finish_reason)
        if choice is not None and choice.finish_reason is not None
        else None
    )
    return AnthropicMessagesResponse(
        id=response.id,
        content=content,
        model=original_model,
        stop_reason=stop_reason,
        usage=AnthropicUsage(
            input_tokens=_uncached_prompt_tokens(usage),
            output_tokens=usage.completion_tokens,
            cache_read_input_tokens=_cached_prompt_tokens(usage),
        ),
    )


def _cached_prompt_tokens(usage: OpenAiUsage) -> int | None:
    """What the engine's prefix cache answered, None when the engine does not state it."""
    return usage.prompt_tokens_details.cached_tokens if usage.prompt_tokens_details else None


def _uncached_prompt_tokens(usage: OpenAiUsage) -> int:
    """Anthropic's ``input_tokens``: the prompt without what the cache answered, where
    OpenAI's ``prompt_tokens`` is the whole prompt."""
    return max(usage.prompt_tokens - (_cached_prompt_tokens(usage) or 0), 0)


def _tool_call_arguments_as_object(
    tool_call_id: str, tool_name: str, arguments: str
) -> dict[str, Any]:
    """Tool-call arguments as a JSON object, or an empty object with a logged reason.

    Failing the whole response because a model emitted slightly malformed JSON in one tool
    call would throw away text the client should have seen; an empty object keeps the
    response alive and the log line says exactly what was wrong.
    """
    try:
        parsed = parse_outside_json(arguments)
    except InvalidJson as error:
        excerpt = (
            arguments[:_TOOL_ARGUMENT_EXCERPT_CHARACTERS]
            if len(arguments) > _TOOL_ARGUMENT_EXCERPT_CHARACTERS
            else arguments
        )
        logger.warning(
            "Malformed tool-call arguments in OpenAI-to-Anthropic translation "
            "(tool_call_id=%s tool_name=%s raw_arguments=%s%s error=%s): the tool_use "
            "block carries an empty input object",
            tool_call_id,
            tool_name,
            excerpt,
            "..." if len(arguments) > _TOOL_ARGUMENT_EXCERPT_CHARACTERS else "",
            error,
        )
        return {}
    return parsed if isinstance(parsed, dict) else {}


def translate_openai_finish_reason(finish_reason: str) -> str:
    """One vocabulary into the other. Unknown reasons pass through: inventing a mapping
    would tell a client the model stopped for a reason it did not give."""
    if finish_reason == "stop":
        return "end_turn"
    if finish_reason == "length":
        return "max_tokens"
    if finish_reason == "tool_calls":
        return "tool_use"
    return finish_reason


@dataclass
class OpenAiToAnthropicStreamState:
    """Where the translated stream stands, across chunks.

    The text block starts lazily and has one index, tool
    blocks are keyed by OpenAI's fragment index (the only stable identity a streaming
    tool call has), and ``next_block_index`` keeps Anthropic's block numbering dense.
    """

    text_block_started: bool = False
    text_block_index: int = 0
    tool_blocks: dict[int, tuple[int, str, str]] = field(default_factory=dict)
    next_block_index: int = 0
    # The deferred finish (see module docstring): stop_reason and the final usage are
    # held until the stream really ends so message_delta can carry real token counts.
    pending_stop_reason: str | None = None
    #: The engine's exact usage, once it reports it.
    pending_usage: OpenAiUsage | None = None
    finish_seen: bool = False
    finished: bool = False


def openai_chunk_to_anthropic_events(
    chunk: OpenAiStreamChunk,
    *,
    original_model: str,
    is_first: bool,
    state: OpenAiToAnthropicStreamState,
) -> list[AnthropicStreamEvent]:
    """Translate one stream chunk into the Anthropic events it stands for.

    Returns the events in wire order. A chunk usually becomes zero or two events; the
    first chunk also opens the message, and the finish closes every open block.
    """
    events: list[AnthropicStreamEvent] = []
    if is_first:
        events.append(
            AnthropicMessageStart(
                message=AnthropicMessageStartMessage(
                    id=chunk.id,
                    model=original_model,
                    stop_reason=None,
                    usage=AnthropicUsage(input_tokens=0, output_tokens=0),
                )
            )
        )

    for choice in chunk.choices:
        if choice.delta.content:
            if not state.text_block_started:
                state.text_block_index = state.next_block_index
                state.next_block_index += 1
                state.text_block_started = True
                events.append(
                    AnthropicContentBlockStartEvent(
                        index=state.text_block_index,
                        content_block=AnthropicContentBlockStartText(),
                    )
                )
            events.append(
                AnthropicContentBlockDeltaEvent(
                    index=state.text_block_index,
                    delta=AnthropicTextDelta(text=choice.delta.content),
                )
            )
        for tool_call in choice.delta.tool_calls or []:
            events.extend(_tool_call_events(tool_call, state))
        if choice.finish_reason is not None and not state.finish_seen:
            state.finish_seen = True
            state.pending_stop_reason = translate_openai_finish_reason(choice.finish_reason)
            if state.text_block_started:
                events.append(
                    AnthropicContentBlockStopEvent(index=state.text_block_index)
                )
                state.text_block_started = False
            for block_index, _tool_id, _tool_name in state.tool_blocks.values():
                events.append(AnthropicContentBlockStopEvent(index=block_index))

    # Usage may ride on the finish chunk (some engines) or on a later choices-empty chunk
    # (OpenAI's documented include_usage shape). Either way it is remembered, not spent.
    if chunk.usage is not None and state.finish_seen:
        state.pending_usage = chunk.usage
    return events


def _tool_call_events(tool_call: OpenAiToolCallDelta, state: OpenAiToAnthropicStreamState) -> list[AnthropicStreamEvent]:
    """One tool-call fragment as block events: a start, argument deltas, or both."""
    events: list[AnthropicStreamEvent] = []
    function = tool_call.function
    if tool_call.id is not None and function is not None and function.name is not None:
        # A genuinely new tool call: close the text block first, because Anthropic's
        # blocks are strictly ordered and a text block left open across a tool block is
        # a protocol violation a client is entitled to reject.
        if state.text_block_started and tool_call.index not in state.tool_blocks:
            events.append(AnthropicContentBlockStopEvent(index=state.text_block_index))
            state.text_block_started = False
        block_index = state.next_block_index
        state.next_block_index += 1
        state.tool_blocks[tool_call.index] = (block_index, tool_call.id, function.name)
        events.append(
            AnthropicContentBlockStartEvent(
                index=block_index,
                content_block=AnthropicContentBlockStartToolUse(
                    id=tool_call.id, name=function.name, input={}
                ),
            )
        )
        if function.arguments:
            events.append(
                AnthropicContentBlockDeltaEvent(
                    index=block_index,
                    delta=AnthropicInputJsonDelta(partial_json=function.arguments),
                )
            )
        return events
    if function is not None and function.arguments:
        mapped = state.tool_blocks.get(tool_call.index)
        if mapped is not None:
            events.append(
                AnthropicContentBlockDeltaEvent(
                    index=mapped[0],
                    delta=AnthropicInputJsonDelta(partial_json=function.arguments),
                )
            )
    return events


def anthropic_finish_events(state: OpenAiToAnthropicStreamState) -> list[AnthropicStreamEvent]:
    """The deferred close of the message: message_delta with the real usage, then stop.

    Called exactly once, when the upstream stream ends. The usage is the engine's exact
    one, the input counts included: ``message_start`` went out before the engine stated
    any. An engine that never reported usage gets zero output tokens (the field is
    required) and no input count -- never an estimate, because a client aggregating usage
    from a zero it cannot distinguish from a real zero is still better off than one
    aggregating a guess.
    """
    if state.finished:
        # A second close would append a second message_delta/message_stop pair to a
        # stream that already ended; the guard lives here, with the state it protects.
        return []
    state.finished = True
    usage = state.pending_usage
    return [
        AnthropicMessageDeltaEvent(
            delta=AnthropicMessageDeltaData(stop_reason=state.pending_stop_reason),
            usage=(
                AnthropicDeltaUsage(output_tokens=0)
                if usage is None
                else AnthropicDeltaUsage(
                    input_tokens=_uncached_prompt_tokens(usage),
                    output_tokens=usage.completion_tokens,
                    cache_read_input_tokens=_cached_prompt_tokens(usage),
                )
            ),
        ),
        AnthropicMessageStopEvent(),
    ]


def inject_stream_usage(body: dict[str, Any]) -> dict[str, Any]:
    """Ask an OpenAI engine to report exact usage in the final stream chunk.

    Applied on every translated streaming request. Without it an engine sends no usage at
    all, and the Anthropic ``message_delta`` -- which clients aggregate usage from --
    would carry zeros forever, including for streams that completed normally. A
    translated streaming request needs it because the client never asked the engine for
    usage itself: the client speaks Anthropic, where usage is always reported.
    """
    body["stream_options"] = {"include_usage": True}
    return body


def parse_openai_stream_chunk(data: str) -> OpenAiStreamChunk | None:
    """One SSE data payload as a stream chunk, or None when it is not one.

    None rather than an exception: the caller decides whether a non-chunk payload is a
    tolerable vendor event or a stream that has stopped making sense, and that decision
    belongs to the streaming pipeline, not the parser.
    """
    try:
        return OpenAiStreamChunk.model_validate_json(data)
    except ValidationError:
        return None
