"""The capability tests' client of one OpenAI-compatible endpoint: one request, one
typed answer.

The endpoint is a base address that ends in ``/v1``: the API gateway for a deployed
model, the gateway's path to one replica, or an address outside this deployment. A
case sends a chat completion or an embeddings request the way a client does, and
reads the answer as a ``ChatAnswer``: the text, the reasoning, the tool calls and the finish reason, the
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

#: Paths below an OpenAI-compatible base address, which ends in ``/v1``.
CHAT_COMPLETIONS_PATH = "/chat/completions"
EMBEDDINGS_PATH = "/embeddings"
MODELS_PATH = "/models"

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


class EndpointRequestFailed(Exception):
    """A request the endpoint did not answer with a 2xx, with the complete reason: the
    status and the answer's body, or the transport error."""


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


class OpenAiEndpoint:
    """One model at one OpenAI-compatible endpoint, with the key it asks for, if any."""

    def __init__(
        self,
        *,
        client: AsyncHttpClient,
        openai_base_url: str,
        api_key: str | None,
        model: str,
        extra_request_fields: dict[str, Any],
    ) -> None:
        self._client = client
        self._base_url = openai_base_url.rstrip("/")
        self._api_key = api_key
        self._model = model
        self._extra_request_fields = extra_request_fields

    @staticmethod
    async def first_served_model(
        client: AsyncHttpClient, openai_base_url: str, api_key: str | None
    ) -> str:
        """The first model name the endpoint lists (``GET <base>/models``): the name
        to send to an engine that is reached directly and serves one model.

        Raises ``EndpointRequestFailed`` with the complete reason.
        """
        url = openai_base_url.rstrip("/") + MODELS_PATH
        try:
            response = await client.get(url, headers=_headers(api_key))
        except httpx.HTTPError as error:
            raise _transport_failure(error, api_key) from error
        if not 200 <= response.status_code < 300:
            raise _failure(response.status_code, response.text, api_key)
        data = _json_of(response.text).get("data")
        first = data[0] if isinstance(data, list) and data else None
        name = first.get("id") if isinstance(first, dict) else None
        if not isinstance(name, str) or not name:
            raise EndpointRequestFailed(
                f"the model list names no model: {cropped(_without_the_key(response.text, api_key))}"
            )
        return name

    def _headers(self) -> dict[str, str]:
        return _headers(self._api_key)

    def _failure(self, status_code: int, body: str) -> EndpointRequestFailed:
        return _failure(status_code, body, self._api_key)

    def _transport_failure(self, error: httpx.HTTPError) -> EndpointRequestFailed:
        return _transport_failure(error, self._api_key)

    async def chat(self, body: dict[str, Any], *, streaming: bool) -> ChatAnswer:
        """Send one chat completion and answer what the model said.

        The caller's extra request fields go into every request; a field the case
        sets itself wins. Raises ``EndpointRequestFailed`` with the complete reason.
        """
        request = {
            **self._extra_request_fields,
            **body,
            "model": self._model,
            "stream": streaming,
        }
        url = self._base_url + CHAT_COMPLETIONS_PATH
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

        Raises ``EndpointRequestFailed`` with the complete reason.
        """
        request = {"model": self._model, "input": texts}
        try:
            response = await self._client.post(
                self._base_url + EMBEDDINGS_PATH, json=request, headers=self._headers()
            )
        except httpx.HTTPError as error:
            raise self._transport_failure(error) from error
        if not 200 <= response.status_code < 300:
            raise self._failure(response.status_code, response.text)
        data = _json_of(response.text).get("data")
        if not isinstance(data, list):
            raise EndpointRequestFailed(
                f"the embeddings answer holds no data list: {cropped(response.text)}"
            )
        vectors: list[list[float]] = []
        for entry in data:
            embedding = entry.get("embedding") if isinstance(entry, dict) else None
            if not isinstance(embedding, list) or not all(
                isinstance(value, (int, float)) and not isinstance(value, bool)
                for value in embedding
            ):
                raise EndpointRequestFailed(
                    "an entry of the embeddings answer holds no list of numbers as its "
                    f"embedding: {cropped(json.dumps(entry))}"
                )
            vectors.append([float(value) for value in embedding])
        return vectors


def _headers(api_key: str | None) -> dict[str, str]:
    return {"Authorization": f"Bearer {api_key}"} if api_key else {}


def _without_the_key(text: str, api_key: str | None) -> str:
    return text.replace(api_key, "[the API key]") if api_key else text


def _failure(status_code: int, body: str, api_key: str | None) -> EndpointRequestFailed:
    answered = cropped(_without_the_key(body, api_key)) if body.strip() else "an empty body"
    return EndpointRequestFailed(f"HTTP {status_code}: {answered}")


def _transport_failure(error: httpx.HTTPError, api_key: str | None) -> EndpointRequestFailed:
    return EndpointRequestFailed(
        _without_the_key(f"no answer from the endpoint: {type(error).__name__}: {error}", api_key)
    )


def _json_of(text: str) -> dict[str, Any]:
    try:
        parsed = json.loads(text)
    except ValueError as error:
        raise EndpointRequestFailed(
            f"the answer is not JSON ({error}): {cropped(text)}"
        ) from error
    if not isinstance(parsed, dict):
        raise EndpointRequestFailed(f"the answer is not a JSON object: {cropped(text)}")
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
        raise EndpointRequestFailed(f"the answer holds no choice: {cropped(json.dumps(body))}")
    choice = choices[0]
    message = choice.get("message")
    if not isinstance(message, dict):
        raise EndpointRequestFailed(
            f"the answer's choice holds no message: {cropped(json.dumps(body))}"
        )
    tool_calls: list[ToolCall] = []
    for entry in message.get("tool_calls") or []:
        function = entry.get("function") if isinstance(entry, dict) else None
        if not isinstance(function, dict):
            raise EndpointRequestFailed(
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
