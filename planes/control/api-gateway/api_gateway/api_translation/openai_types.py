"""OpenAI Chat API shapes, as the translation layer reads and writes them.

Only the subset the Anthropic-to-OpenAI translation maps. Unknown fields are ignored on
parse -- deliberately: engines extend this API constantly (vLLM adds reasoning fields,
tools vary), and a translator that rejected an unknown field would break a working client
on the day an engine ships one. Fields the translation *produces* are always the standard
spellings, because the engine on the other side is the strictest reader in the chain.

Numbers stay strict. An engine that sends a float where the API defines an integer is a
bug worth seeing, not worth quietly rounding.
"""

from __future__ import annotations

from typing import Any, Literal

from pydantic import BaseModel, ConfigDict, Field

#: Tolerant of vendor extensions on parse; strict about every field it does map.
_TOLERANT = ConfigDict(extra="ignore", strict=True)


class OpenAiFunction(BaseModel):
    model_config = _TOLERANT

    name: str
    description: str | None = None
    parameters: dict[str, Any] | None = None


class OpenAiTool(BaseModel):
    model_config = _TOLERANT

    type: Literal["function"] = "function"
    function: OpenAiFunction


class OpenAiToolChoiceFunctionName(BaseModel):
    model_config = _TOLERANT

    name: str


class OpenAiToolChoiceSpecific(BaseModel):
    """`tool_choice` naming one function: {"type": "function", "function": {"name": ...}}."""

    model_config = _TOLERANT

    type: Literal["function"] = "function"
    function: OpenAiToolChoiceFunctionName


#: `tool_choice` is a bare string for the modes and an object for the specific case, which
#: is OpenAI's own shape; flattening it to one form would emit a body engines reject.
OpenAiToolChoice = Literal["auto", "required", "none"] | OpenAiToolChoiceSpecific


class OpenAiContentPartText(BaseModel):
    model_config = _TOLERANT

    type: Literal["text"] = "text"
    text: str


class OpenAiImageUrl(BaseModel):
    model_config = _TOLERANT

    url: str


class OpenAiContentPartImageUrl(BaseModel):
    model_config = _TOLERANT

    type: Literal["image_url"] = "image_url"
    image_url: OpenAiImageUrl


OpenAiContentPart = OpenAiContentPartText | OpenAiContentPartImageUrl


class OpenAiFunctionCall(BaseModel):
    model_config = _TOLERANT

    name: str
    arguments: str


class OpenAiToolCall(BaseModel):
    model_config = _TOLERANT

    id: str
    type: Literal["function"] = "function"
    function: OpenAiFunctionCall


class OpenAiMessage(BaseModel):
    """One chat message as the translation builds it for the engine.

    ``content`` is a plain string whenever it can be, because that is the shape every
    engine accepts without question; the parts list appears only when images force it.
    """

    model_config = _TOLERANT

    role: str
    content: str | list[OpenAiContentPart] | None = None
    tool_calls: list[OpenAiToolCall] | None = None
    tool_call_id: str | None = None

    def content_text(self) -> str:
        """The text of the content, whatever container it arrived in."""
        if self.content is None:
            return ""
        if isinstance(self.content, str):
            return self.content
        return "".join(
            part.text for part in self.content if isinstance(part, OpenAiContentPartText)
        )


class OpenAiChatRequest(BaseModel):
    """A Chat Completions request the translation sends to an engine.

    The ``model`` value is the name the client sent, verbatim. That is the same rule the
    passthrough paths follow -- the engine sees the name the client asked for -- and it is
    what makes the gateway's behaviour one rule instead of two. A deploy profile whose
    engine was not served under its routing label rejects the request itself, and that
    rejection is surfaced to the client rather than hidden by a rewrite.
    """

    model_config = _TOLERANT

    model: str
    messages: list[OpenAiMessage]
    stream: bool = False
    stream_options: dict[str, Any] | None = None
    temperature: float | None = None
    max_tokens: int | None = None
    top_p: float | None = None
    stop: list[str] | None = None
    tools: list[OpenAiTool] | None = None
    tool_choice: OpenAiToolChoice | None = None


class OpenAiPromptTokensDetails(BaseModel):
    model_config = _TOLERANT

    cached_tokens: int | None = None


class OpenAiUsage(BaseModel):
    model_config = _TOLERANT

    prompt_tokens: int = 0
    completion_tokens: int = 0
    total_tokens: int = 0
    #: Absent or null when the engine is started without the option that states it.
    prompt_tokens_details: OpenAiPromptTokensDetails | None = None


class OpenAiResponseMessage(BaseModel):
    model_config = _TOLERANT

    role: str
    content: str | list[OpenAiContentPart] | None = None
    tool_calls: list[OpenAiToolCall] | None = None

    def content_text(self) -> str:
        if self.content is None:
            return ""
        if isinstance(self.content, str):
            return self.content
        return "".join(
            part.text for part in self.content if isinstance(part, OpenAiContentPartText)
        )


class OpenAiChoice(BaseModel):
    model_config = _TOLERANT

    index: int
    message: OpenAiResponseMessage
    finish_reason: str | None = None


class OpenAiChatResponse(BaseModel):
    model_config = _TOLERANT

    id: str
    object: str = "chat.completion"
    created: int
    model: str
    choices: list[OpenAiChoice]
    usage: OpenAiUsage | None = None


class OpenAiFunctionCallDelta(BaseModel):
    model_config = _TOLERANT

    name: str | None = None
    arguments: str | None = None


class OpenAiToolCallDelta(BaseModel):
    """One streaming tool-call fragment.

    ``index`` is the only stable identity across fragments: the first fragment carries
    ``id`` and ``function.name``, the rest carry only more ``function.arguments`` under the
    same index. Anthropic's protocol has no such concept -- its tool blocks are started
    once and streamed into -- which is why the translation keeps a map from this index to
    the Anthropic block it opened.
    """

    model_config = _TOLERANT

    index: int
    id: str | None = None
    type: str | None = None
    function: OpenAiFunctionCallDelta | None = None


class OpenAiDelta(BaseModel):
    model_config = _TOLERANT

    role: str | None = None
    content: str | None = None
    tool_calls: list[OpenAiToolCallDelta] | None = None


class OpenAiStreamChoice(BaseModel):
    model_config = _TOLERANT

    index: int
    delta: OpenAiDelta
    finish_reason: str | None = None


class OpenAiStreamChunk(BaseModel):
    """One Chat Completions stream chunk.

    ``choices`` is empty on the final usage-only chunk an engine sends when asked to
    include usage -- that chunk is not a delta, and treating an empty list as malformed
    would throw away the exact token counts the translation asked for.
    """

    model_config = _TOLERANT

    id: str
    object: str = "chat.completion.chunk"
    created: int
    model: str
    choices: list[OpenAiStreamChoice] = Field(default_factory=list)
    usage: OpenAiUsage | None = None
