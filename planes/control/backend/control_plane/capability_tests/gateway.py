"""The capability tests' client of the API gateway: one request, one typed answer.

A case sends a chat completion or an embeddings request the way a client does,
through the API gateway with an API gateway key, and reads the answer as a
``ChatAnswer``: the text, the reasoning, the tool calls and the finish reason, the
same shape whether the answer was streamed or not. A streamed answer is put together
the way the OpenAI client libraries do it (a tool call's parts are joined by their
``index``), and it also keeps the ``index`` every call started with, in arrival
order: that is what a case needs to tell an engine that numbers its calls wrongly.
"""

from __future__ import annotations

import json
from typing import Any

import httpx
from pydantic import BaseModel, ConfigDict

from control_plane.outbound_http import AsyncHttpClient

OPENAI_CHAT_COMPLETIONS_PATH = "/v1/chat/completions"
OPENAI_EMBEDDINGS_PATH = "/v1/embeddings"

#: The longest answer text a failure's detail quotes: enough to show what the engine
#: answered, short enough that a whole run stays readable.
MAXIMUM_QUOTED_CHARACTERS = 600
SHORTENED_MARK = " (shortened)"

_STRICT = ConfigDict(extra="forbid", strict=True)


def cropped(text: str, limit: int = MAXIMUM_QUOTED_CHARACTERS) -> str:
    """``text`` within ``limit`` characters, marked when it was shortened."""
    if len(text) <= limit:
        return text
    return text[:limit] + SHORTENED_MARK


class GatewayRequestFailed(Exception):
    """A request the API gateway did not answer with a 2xx, with the complete reason:
    the status and the answer's body, or the transport error."""


class ToolCall(BaseModel):
    """One tool call of an answer."""

    model_config = _STRICT

    #: The call's id; None when the engine sent none.
    id: str | None
    name: str
    #: The arguments as the engine wrote them: JSON text, not yet parsed.
    arguments: str


class StreamedCallStart(BaseModel):
    """Where one streamed tool call began: the ``index`` of the chunk that named it."""

    model_config = _STRICT

    #: None when the chunk carried no index.
    index: int | None
    name: str


class ChatAnswer(BaseModel):
    """One chat completion's answer, streamed or not."""

    model_config = _STRICT

    content: str
    reasoning: str
    tool_calls: list[ToolCall]
    #: None when the answer carried none.
    finish_reason: str | None
    prompt_tokens: int | None
    completion_tokens: int | None
    #: Every streamed tool call's start, in arrival order; None for an answer that
    #: was not streamed.
    streamed_call_starts: list[StreamedCallStart] | None

    def text(self) -> str:
        """What the model said: the content, or the reasoning when a reasoning model
        used its whole answer for it and left the content empty."""
        return self.content if self.content.strip() else self.reasoning

    def assistant_message(self) -> dict[str, Any]:
        """The answer as the assistant message of the next request of a tool loop."""
        message: dict[str, Any] = {"role": "assistant", "content": self.content}
        if self.tool_calls:
            message["tool_calls"] = [
                {
                    "id": call.id,
                    "type": "function",
                    "function": {"name": call.name, "arguments": call.arguments},
                }
                for call in self.tool_calls
            ]
        return message


class ModelGateway:
    """One deployed model, reached through the API gateway with one key."""

    def __init__(
        self,
        *,
        client: AsyncHttpClient,
        gateway_base_url: str,
        api_key: str,
        routing_model_id: str,
        extra_request_fields: dict[str, Any],
    ) -> None:
        self._client = client
        self._base_url = gateway_base_url.rstrip("/")
        self._api_key = api_key
        self._routing_model_id = routing_model_id
        self._extra_request_fields = extra_request_fields

    def _headers(self) -> dict[str, str]:
        return {"Authorization": f"Bearer {self._api_key}"}

    def _without_the_key(self, text: str) -> str:
        return text.replace(self._api_key, "[the API gateway key]")

    def _failure(self, status_code: int, body: str) -> GatewayRequestFailed:
        answered = cropped(self._without_the_key(body)) if body.strip() else "an empty body"
        return GatewayRequestFailed(f"HTTP {status_code}: {answered}")

    def _transport_failure(self, error: httpx.HTTPError) -> GatewayRequestFailed:
        return GatewayRequestFailed(
            self._without_the_key(f"no answer from the API gateway: {type(error).__name__}: {error}")
        )

    async def chat(self, body: dict[str, Any], *, streaming: bool) -> ChatAnswer:
        """Send one chat completion and answer what the model said.

        The caller's extra request fields go into every request; a field the case
        sets itself wins. Raises ``GatewayRequestFailed`` with the complete reason.
        """
        request = {
            **self._extra_request_fields,
            **body,
            "model": self._routing_model_id,
            "stream": streaming,
        }
        url = self._base_url + OPENAI_CHAT_COMPLETIONS_PATH
        try:
            if not streaming:
                response = await self._client.post(url, json=request, headers=self._headers())
                if not 200 <= response.status_code < 300:
                    raise self._failure(response.status_code, response.text)
                return _whole_answer(_json_of(response.text))
            # The usage of a streamed answer arrives only when it is asked for.
            request["stream_options"] = {"include_usage": True}
            async with self._client.stream(
                "POST", url, json=request, headers=self._headers()
            ) as response:
                if not 200 <= response.status_code < 300:
                    raise self._failure(
                        response.status_code, (await response.aread()).decode(errors="replace")
                    )
                return await _streamed_answer(response)
        except httpx.HTTPError as error:
            raise self._transport_failure(error) from error

    async def embeddings(self, texts: str | list[str]) -> list[list[float]]:
        """The vectors of ``texts``, in the order of the answer's ``index``.

        Raises ``GatewayRequestFailed`` with the complete reason.
        """
        request = {"model": self._routing_model_id, "input": texts}
        try:
            response = await self._client.post(
                self._base_url + OPENAI_EMBEDDINGS_PATH, json=request, headers=self._headers()
            )
        except httpx.HTTPError as error:
            raise self._transport_failure(error) from error
        if not 200 <= response.status_code < 300:
            raise self._failure(response.status_code, response.text)
        data = _json_of(response.text).get("data")
        if not isinstance(data, list):
            raise GatewayRequestFailed(
                f"the embeddings answer holds no data list: {cropped(response.text)}"
            )
        vectors: list[list[float]] = []
        for entry in data:
            embedding = entry.get("embedding") if isinstance(entry, dict) else None
            if not isinstance(embedding, list) or not all(
                isinstance(value, (int, float)) and not isinstance(value, bool)
                for value in embedding
            ):
                raise GatewayRequestFailed(
                    "an entry of the embeddings answer holds no list of numbers as its "
                    f"embedding: {cropped(json.dumps(entry))}"
                )
            vectors.append([float(value) for value in embedding])
        return vectors


def _json_of(text: str) -> dict[str, Any]:
    try:
        parsed = json.loads(text)
    except ValueError as error:
        raise GatewayRequestFailed(
            f"the answer is not JSON ({error}): {cropped(text)}"
        ) from error
    if not isinstance(parsed, dict):
        raise GatewayRequestFailed(f"the answer is not a JSON object: {cropped(text)}")
    return parsed


def _token_count(usage: Any, name: str) -> int | None:
    value = usage.get(name) if isinstance(usage, dict) else None
    return value if isinstance(value, int) and not isinstance(value, bool) else None


def _text_of(value: Any) -> str:
    return value if isinstance(value, str) else ""


def _reasoning_of(message: dict[str, Any]) -> str:
    """The reasoning text of a message or a streamed delta: engines name it
    ``reasoning_content`` or ``reasoning``."""
    return _text_of(message.get("reasoning_content")) or _text_of(message.get("reasoning"))


def _whole_answer(body: dict[str, Any]) -> ChatAnswer:
    choices = body.get("choices")
    if not isinstance(choices, list) or not choices or not isinstance(choices[0], dict):
        raise GatewayRequestFailed(f"the answer holds no choice: {cropped(json.dumps(body))}")
    choice = choices[0]
    message = choice.get("message")
    if not isinstance(message, dict):
        raise GatewayRequestFailed(
            f"the answer's choice holds no message: {cropped(json.dumps(body))}"
        )
    tool_calls: list[ToolCall] = []
    for entry in message.get("tool_calls") or []:
        function = entry.get("function") if isinstance(entry, dict) else None
        if not isinstance(function, dict):
            raise GatewayRequestFailed(
                f"a tool call of the answer holds no function: {cropped(json.dumps(body))}"
            )
        call_id = entry.get("id")
        tool_calls.append(
            ToolCall(
                id=call_id if isinstance(call_id, str) and call_id else None,
                name=_text_of(function.get("name")),
                arguments=_text_of(function.get("arguments")),
            )
        )
    finish_reason = choice.get("finish_reason")
    return ChatAnswer(
        content=_text_of(message.get("content")),
        reasoning=_reasoning_of(message),
        tool_calls=tool_calls,
        finish_reason=finish_reason if isinstance(finish_reason, str) else None,
        prompt_tokens=_token_count(body.get("usage"), "prompt_tokens"),
        completion_tokens=_token_count(body.get("usage"), "completion_tokens"),
        streamed_call_starts=None,
    )


class _CallParts(BaseModel):
    """One streamed tool call while its parts arrive."""

    model_config = _STRICT

    id: str | None = None
    name: str = ""
    arguments: str = ""


async def _streamed_answer(response: httpx.Response) -> ChatAnswer:
    content: list[str] = []
    reasoning: list[str] = []
    # Joined by index, as the OpenAI client libraries join them: two calls an engine
    # sends under one index become one call here too, which is what a client sees.
    calls: dict[int, _CallParts] = {}
    starts: list[StreamedCallStart] = []
    finish_reason: str | None = None
    prompt_tokens: int | None = None
    completion_tokens: int | None = None
    async for line in response.aiter_lines():
        line = line.strip()
        if not line.startswith("data:"):
            continue
        data = line[len("data:") :].strip()
        if data == "[DONE]":
            break
        chunk = _json_of(data)
        if isinstance(chunk.get("usage"), dict):
            prompt_tokens = _token_count(chunk["usage"], "prompt_tokens")
            completion_tokens = _token_count(chunk["usage"], "completion_tokens")
        choices = chunk.get("choices")
        if not isinstance(choices, list) or not choices or not isinstance(choices[0], dict):
            continue
        choice = choices[0]
        delta = choice.get("delta")
        if isinstance(delta, dict):
            content.append(_text_of(delta.get("content")))
            reasoning.append(_reasoning_of(delta))
            for part in delta.get("tool_calls") or []:
                if not isinstance(part, dict):
                    continue
                function_part = part.get("function")
                function: dict[str, Any] = function_part if isinstance(function_part, dict) else {}
                index = part.get("index")
                index = index if isinstance(index, int) and not isinstance(index, bool) else None
                name = _text_of(function.get("name"))
                if name:
                    starts.append(StreamedCallStart(index=index, name=name))
                # A part without an index belongs to the call that started last.
                key = index if index is not None else len(starts) - 1
                call = calls.setdefault(key, _CallParts())
                call_id = part.get("id")
                if isinstance(call_id, str) and call_id:
                    call.id = call_id
                call.name += name
                call.arguments += _text_of(function.get("arguments"))
        if isinstance(choice.get("finish_reason"), str):
            finish_reason = choice["finish_reason"]
    return ChatAnswer(
        content="".join(content),
        reasoning="".join(reasoning),
        tool_calls=[
            ToolCall(id=calls[key].id, name=calls[key].name, arguments=calls[key].arguments)
            for key in sorted(calls)
        ],
        finish_reason=finish_reason,
        prompt_tokens=prompt_tokens,
        completion_tokens=completion_tokens,
        streamed_call_starts=starts,
    )
