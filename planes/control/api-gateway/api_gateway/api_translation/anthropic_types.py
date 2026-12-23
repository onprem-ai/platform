"""Anthropic Messages API shapes, as the translation layer reads and writes them.

Implements Anthropic API version 2023-06-01, the current stable version. The request side is tolerant of fields the translation does not map --
``thinking``, ``metadata``, vendor extensions -- because rejecting a client over a field
the gateway merely does not *use* would break working code for no reason. The response
side is exact: every byte of it is synthesized here, so its shape is this module's
responsibility alone, and it follows Anthropic's documented wire format field for field,
including the fields that must appear as explicit ``null``.

Request fields with no OpenAI equivalent (``top_k``, ``thinking``) are dropped by the
translation, not approximated; the request translation documents that.
"""

from __future__ import annotations

from typing import Any, Literal

from pydantic import BaseModel, ConfigDict, Field, RootModel

#: Tolerant on parse (client-side and vendor fields beyond the mapped subset), strict
#: about every field that is mapped.
_TOLERANT = ConfigDict(extra="ignore", strict=True)
#: Synthesized by this gateway, so nothing unknown may appear in it.
_EXACT = ConfigDict(extra="forbid", strict=True)

#: The API version this gateway's translation implements.
SUPPORTED_ANTHROPIC_API_VERSION = "2023-06-01"


class AnthropicCacheControl(BaseModel):
    model_config = _TOLERANT

    type: str


class AnthropicSystemBlock(BaseModel):
    model_config = _TOLERANT

    type: Literal["text"] = "text"
    text: str
    cache_control: AnthropicCacheControl | None = None


class AnthropicSystem(RootModel[str | list[AnthropicSystemBlock]]):
    """`system` as Anthropic accepts it: a string, or content blocks with cache hints."""

    def to_text(self) -> str:
        """The system prompt's text. Blocks join with a blank line, as Anthropic renders them."""
        value = self.root
        if isinstance(value, str):
            return value
        return "\n\n".join(block.text for block in value)


class AnthropicTool(BaseModel):
    model_config = _TOLERANT

    name: str
    description: str | None = None
    input_schema: dict[str, Any]


class AnthropicToolChoiceAuto(BaseModel):
    model_config = _TOLERANT

    type: Literal["auto", "any"]


class AnthropicToolChoiceSpecific(BaseModel):
    model_config = _TOLERANT

    type: Literal["tool"] = "tool"
    name: str


AnthropicToolChoice = AnthropicToolChoiceAuto | AnthropicToolChoiceSpecific


class AnthropicImageSource(BaseModel):
    model_config = _TOLERANT

    type: str
    media_type: str
    data: str


class AnthropicToolResultBlock(BaseModel):
    """Content allowed inside a tool result: text, or an image."""

    model_config = _TOLERANT

    type: Literal["text", "image"]
    text: str | None = None
    source: AnthropicImageSource | None = None


class AnthropicToolResultContent(RootModel[str | list[AnthropicToolResultBlock]]):
    """A tool result's content, as Anthropic accepts it: a string or content blocks."""

    def to_text(self) -> str:
        value = self.root
        if isinstance(value, str):
            return value
        return "".join(block.text or "" for block in value)


class AnthropicToolUseBlock(BaseModel):
    model_config = _TOLERANT

    type: Literal["tool_use"] = "tool_use"
    id: str
    name: str
    input: dict[str, Any]


class AnthropicTextBlock(BaseModel):
    model_config = _TOLERANT

    type: Literal["text"] = "text"
    text: str
    cache_control: AnthropicCacheControl | None = None


class AnthropicImageBlock(BaseModel):
    model_config = _TOLERANT

    type: Literal["image"] = "image"
    source: AnthropicImageSource
    cache_control: AnthropicCacheControl | None = None


class AnthropicToolResultMessageBlock(BaseModel):
    model_config = _TOLERANT

    type: Literal["tool_result"] = "tool_result"
    tool_use_id: str
    content: AnthropicToolResultContent
    is_error: bool | None = None
    cache_control: AnthropicCacheControl | None = None


AnthropicContentBlock = (
    AnthropicTextBlock | AnthropicImageBlock | AnthropicToolUseBlock | AnthropicToolResultMessageBlock
)


class AnthropicContent(RootModel[str | list[AnthropicContentBlock]]):
    """A message's content, as Anthropic accepts it: a string or content blocks."""

    def to_text(self) -> str:
        """Every text the message carries, tool results included, in order.

        A tool result's text is part of what the model said, so a caller flattening a
        message to text needs it; images are not text and contribute nothing.
        """
        value = self.root
        if isinstance(value, str):
            return value
        parts: list[str] = []
        for block in value:
            if isinstance(block, AnthropicTextBlock):
                parts.append(block.text)
            elif isinstance(block, AnthropicToolResultMessageBlock):
                text = block.content.to_text()
                if text:
                    parts.append(text)
        return "".join(parts)

    def tool_uses(self) -> list[AnthropicToolUseBlock]:
        value = self.root
        if isinstance(value, str):
            return []
        return [block for block in value if isinstance(block, AnthropicToolUseBlock)]

    def tool_results(self) -> list[AnthropicToolResultMessageBlock]:
        value = self.root
        if isinstance(value, str):
            return []
        return [block for block in value if isinstance(block, AnthropicToolResultMessageBlock)]


class AnthropicMessage(BaseModel):
    model_config = _TOLERANT

    role: str
    content: AnthropicContent


class AnthropicMessagesRequest(BaseModel):
    """One Messages API request, exactly the fields the translation maps.

    ``max_tokens`` is required by Anthropic's API and stays required here, which is also
    why the OpenAI-side default-injection question never arises on this path: a client
    that follows Anthropic's schema always states a cap, and the engine enforces it.
    """

    model_config = _TOLERANT

    model: str
    messages: list[AnthropicMessage]
    max_tokens: int = Field(gt=0)
    stream: bool = False
    system: AnthropicSystem | None = None
    temperature: float | None = None
    top_p: float | None = None
    top_k: int | None = None
    stop_sequences: list[str] | None = None
    tools: list[AnthropicTool] | None = None
    tool_choice: AnthropicToolChoice | None = None


class AnthropicUsage(BaseModel):
    """Usage as Anthropic reports it. Cache fields appear only when they are real."""

    model_config = _EXACT

    input_tokens: int
    output_tokens: int
    cache_creation_input_tokens: int | None = None
    cache_read_input_tokens: int | None = None


class AnthropicResponseTextBlock(BaseModel):
    model_config = _EXACT

    type: Literal["text"] = "text"
    text: str


class AnthropicResponseToolUseBlock(BaseModel):
    model_config = _EXACT

    type: Literal["tool_use"] = "tool_use"
    id: str
    name: str
    input: dict[str, Any]


AnthropicResponseBlock = AnthropicResponseTextBlock | AnthropicResponseToolUseBlock


class AnthropicMessagesResponse(BaseModel):
    """A complete Messages API response, as the translation synthesizes it."""

    model_config = _EXACT

    id: str
    type: Literal["message"] = "message"
    role: Literal["assistant"] = "assistant"
    content: list[AnthropicResponseBlock]
    model: str
    stop_reason: str | None
    stop_sequence: None = None
    usage: AnthropicUsage


class AnthropicErrorDetail(BaseModel):
    model_config = _EXACT

    type: str
    message: str


# --- Streaming events -------------------------------------------------------------------
#
# Each event is a model whose `type` is the wire discriminator. Serialization is
# centralized in `anthropic_event_frame` below rather than scattered across model dumps,
# because two details of Anthropic's wire format would otherwise be lost:
#   1. `message_start.message` carries `stop_reason: null`, `stop_sequence: null` and an
#      empty `content` array -- explicit nulls, not omitted keys.
#   2. `message_delta.delta` carries `stop_sequence: null` beside whatever stop_reason
#      was reached.


class AnthropicMessageStartMessage(BaseModel):
    model_config = _EXACT

    id: str
    type: Literal["message"] = "message"
    role: Literal["assistant"] = "assistant"
    model: str
    stop_reason: str | None = None
    stop_sequence: None = None
    usage: AnthropicUsage


class AnthropicMessageStart(BaseModel):
    model_config = _EXACT

    type: Literal["message_start"] = "message_start"
    message: AnthropicMessageStartMessage


class AnthropicContentBlockStartText(BaseModel):
    model_config = _EXACT

    type: Literal["text"] = "text"
    text: str = ""


class AnthropicContentBlockStartToolUse(BaseModel):
    model_config = _EXACT

    type: Literal["tool_use"] = "tool_use"
    id: str
    name: str
    input: dict[str, Any]


AnthropicContentBlockStart = AnthropicContentBlockStartText | AnthropicContentBlockStartToolUse


class AnthropicContentBlockStartEvent(BaseModel):
    model_config = _EXACT

    type: Literal["content_block_start"] = "content_block_start"
    index: int
    content_block: AnthropicContentBlockStart


class AnthropicTextDelta(BaseModel):
    model_config = _EXACT

    type: Literal["text_delta"] = "text_delta"
    text: str


class AnthropicInputJsonDelta(BaseModel):
    model_config = _EXACT

    type: Literal["input_json_delta"] = "input_json_delta"
    partial_json: str


AnthropicDelta = AnthropicTextDelta | AnthropicInputJsonDelta


class AnthropicContentBlockDeltaEvent(BaseModel):
    model_config = _EXACT

    type: Literal["content_block_delta"] = "content_block_delta"
    index: int
    delta: AnthropicDelta


class AnthropicContentBlockStopEvent(BaseModel):
    model_config = _EXACT

    type: Literal["content_block_stop"] = "content_block_stop"
    index: int


class AnthropicMessageDeltaData(BaseModel):
    model_config = _EXACT

    stop_reason: str | None
    stop_sequence: None = None


class AnthropicDeltaUsage(BaseModel):
    """The message's final usage. The input counts appear only when the engine stated
    them."""

    model_config = _EXACT

    input_tokens: int | None = None
    output_tokens: int
    cache_read_input_tokens: int | None = None


class AnthropicMessageDeltaEvent(BaseModel):
    model_config = _EXACT

    type: Literal["message_delta"] = "message_delta"
    delta: AnthropicMessageDeltaData
    usage: AnthropicDeltaUsage


class AnthropicMessageStopEvent(BaseModel):
    model_config = _EXACT

    type: Literal["message_stop"] = "message_stop"


class AnthropicPingEvent(BaseModel):
    model_config = _EXACT

    type: Literal["ping"] = "ping"


class AnthropicErrorEvent(BaseModel):
    """An error inside an already-started stream.

    Once a 200 response has begun, the HTTP status can no longer change, so this event is
    the only way a client learns the generation failed -- a stream that simply ends is
    indistinguishable from one that was truncated by a broken proxy.
    """

    model_config = _EXACT

    type: Literal["error"] = "error"
    error: AnthropicErrorDetail


AnthropicStreamEvent = (
    AnthropicMessageStart
    | AnthropicContentBlockStartEvent
    | AnthropicContentBlockDeltaEvent
    | AnthropicContentBlockStopEvent
    | AnthropicMessageDeltaEvent
    | AnthropicMessageStopEvent
    | AnthropicPingEvent
    | AnthropicErrorEvent
)


def anthropic_event_wire(event: AnthropicStreamEvent) -> tuple[str, dict[str, Any]]:
    """One event as (event name, JSON payload), with the exact wire fields.

    ``model_dump(exclude_none=True)`` is not enough on its own: ``stop_reason`` and
    ``stop_sequence`` inside ``message_start``/``message_delta`` are meaningful nulls that
    Anthropic's documented stream carries explicitly. Those payloads are rebuilt here so
    the nulls are present, and nothing else is.
    """
    if isinstance(event, AnthropicMessageStart):
        payload: dict[str, Any] = {
            "type": "message_start",
            "message": {
                "id": event.message.id,
                "type": "message",
                "role": "assistant",
                "content": [],
                "model": event.message.model,
                "stop_reason": event.message.stop_reason,
                "stop_sequence": None,
                "usage": {
                    "input_tokens": event.message.usage.input_tokens,
                    "output_tokens": event.message.usage.output_tokens,
                },
            },
        }
        return "message_start", payload
    if isinstance(event, AnthropicContentBlockStartEvent):
        return (
            "content_block_start",
            {
                "type": "content_block_start",
                "index": event.index,
                "content_block": event.content_block.model_dump(exclude_none=True),
            },
        )
    if isinstance(event, AnthropicContentBlockDeltaEvent):
        return (
            "content_block_delta",
            {
                "type": "content_block_delta",
                "index": event.index,
                "delta": event.delta.model_dump(),
            },
        )
    if isinstance(event, AnthropicContentBlockStopEvent):
        return "content_block_stop", {"type": "content_block_stop", "index": event.index}
    if isinstance(event, AnthropicMessageDeltaEvent):
        return (
            "message_delta",
            {
                "type": "message_delta",
                "delta": {
                    "stop_reason": event.delta.stop_reason,
                    "stop_sequence": None,
                },
                "usage": event.usage.model_dump(exclude_none=True),
            },
        )
    if isinstance(event, AnthropicMessageStopEvent):
        return "message_stop", {"type": "message_stop"}
    if isinstance(event, AnthropicPingEvent):
        return "ping", {"type": "ping"}
    if isinstance(event, AnthropicErrorEvent):
        return (
            "error",
            {
                "type": "error",
                "error": {"type": event.error.type, "message": event.error.message},
            },
        )
    raise TypeError(f"unknown Anthropic stream event: {type(event).__name__}")
