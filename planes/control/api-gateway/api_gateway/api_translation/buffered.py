"""Collect an engine's SSE answer for a client that requested one JSON document.

Only the active request holds answer data. Never retry a stream after the engine has
answered, and never turn an incomplete stream into a successful partial response.
"""

from __future__ import annotations

import asyncio
import json
from contextlib import aclosing
from io import StringIO
from typing import Any

from api_gateway.api_translation.sse import OPENAI_DONE_SENTINEL, SseParser
from api_gateway.gateway_metrics import RequestAccounting, ResponseLimitExceeded
from api_gateway.outside_json import InvalidJson, parse_outside_json
from api_gateway.request_timing import STREAM_CHUNK_IDLE_TIMEOUT_SECONDS

# Same response budget as the gateway's non-streaming Messages translation.
MAX_TRANSLATED_RESPONSE_BYTES = 32 * 1024 * 1024


class InvalidEngineStream(ValueError):
    """An engine response that cannot be returned as one complete answer."""


def engine_stream_body(payload: dict[str, Any], operation: str) -> bytes | None:
    """Return the rewritten request only for supported non-streaming operations."""
    if operation not in ("chat_completions", "completions", "messages"):
        return None
    if payload.get("stream", False) is not False:
        return None
    # Server-side selection among multiple candidates requires a complete answer.
    if payload.get("best_of") not in (None, 1):
        return None
    rewritten = {**payload, "stream": True}
    if operation != "messages":
        options = payload.get("stream_options")
        if options is not None and not isinstance(options, dict):
            return None
        rewritten["stream_options"] = {**(options or {}), "include_usage": True}
    return json.dumps(rewritten).encode("utf-8")


def _index(data: dict[str, Any]) -> int:
    index = data.get("index", 0)
    if type(index) is not int or index < 0:
        raise InvalidEngineStream("The engine sent an invalid choice or content block index.")
    return index


def _append(target: dict[str, Any], field: str, text: Any) -> None:
    if not isinstance(text, str):
        raise InvalidEngineStream(f"The engine sent a non-text {field} fragment.")
    if target.get(field) is None:
        target[field] = StringIO()
    target[field].write(text)


def _finish_text(value: Any) -> str:
    if isinstance(value, StringIO):
        return value.getvalue()
    raise InvalidEngineStream(f"Cannot assemble an engine field of type {type(value).__name__}.")


def _merge_delta(target: dict[str, Any], delta: dict[str, Any]) -> None:
    for name, value in delta.items():
        if value is None or name == "index":
            continue
        if name in ("content", "refusal", "reasoning", "reasoning_content", "arguments"):
            _append(target, name, value)
        elif name == "tool_calls":
            if not value:
                continue
            calls = target.setdefault(name, {})
            for call in value:
                _merge_delta(calls.setdefault(_index(call), {}), call)
        elif name in ("function", "function_call"):
            function = target.setdefault(name, {})
            for field, fragment in value.items():
                if field in ("name", "arguments") and fragment is not None:
                    _append(function, field, fragment)
                elif fragment is not None:
                    function[field] = fragment
        elif isinstance(value, list):
            target.setdefault(name, []).extend(value)
        else:
            target[name] = value


class _Completions:
    """One accumulator per choice, including interleaved tool calls and logprobs."""

    def __init__(self, *, chat: bool) -> None:
        self.chat = chat
        self.response: dict[str, Any] = {}
        self.choices: dict[int, dict[str, Any]] = {}
        self.done = False

    def add(self, payload: dict[str, Any]) -> None:
        for name, value in payload.items():
            if name != "choices" and value is not None:
                self.response[name] = value
        for part in payload.get("choices", []):
            index = _index(part)
            choice = self.choices.setdefault(index, {"index": index})
            if part.get("finish_reason") == "error":
                raise InvalidEngineStream(f"The engine reported an error in choice {index}.")
            for name, value in part.items():
                if name == "delta" and self.chat:
                    message = choice.setdefault("message", {"role": "assistant", "content": None})
                    _merge_delta(message, value or {})
                elif name == "text" and not self.chat:
                    _append(choice, name, value)
                elif name == "logprobs" and value is not None:
                    if choice.get(name) is None:
                        choice[name] = {}
                    for key, items in value.items():
                        if isinstance(items, list):
                            if choice[name].get(key) is None:
                                choice[name][key] = []
                            choice[name][key].extend(items)
                        else:
                            choice[name][key] = items
                elif value is not None or name not in choice:
                    choice[name] = value

    def result(self) -> dict[str, Any]:
        if not self.choices or not self.done:
            raise InvalidEngineStream("The engine stream ended without choices or the [DONE] marker.")
        choices = [self.choices[i] for i in sorted(self.choices)]
        for choice in choices:
            if ("message" if self.chat else "text") not in choice:
                raise InvalidEngineStream("The engine stream omitted the answer for a choice.")
            message = choice.get("message", {})
            calls = message.get("tool_calls")
            if calls:
                message["tool_calls"] = [calls[i] for i in sorted(calls)]
        self.response["object"] = "chat.completion" if self.chat else "text_completion"
        self.response["choices"] = choices
        return self.response


class _Messages:
    """Native Messages events carry ordered blocks and usage split over two events."""

    def __init__(self) -> None:
        self.message: dict[str, Any] = {}
        self.blocks: dict[int, dict[str, Any]] = {}
        self.done = False

    def add(self, payload: dict[str, Any]) -> None:
        kind = payload.get("type")
        if kind == "ping":
            return
        if kind == "message_start" and not self.message:
            self.message = payload["message"]
            if not isinstance(self.message, dict) or not isinstance(self.message.get("content"), list):
                raise InvalidEngineStream("The engine sent message_start without a content array.")
        elif not self.message:
            raise InvalidEngineStream("The engine omitted message_start.")
        elif kind == "content_block_start":
            index = _index(payload)
            if index != len(self.message["content"]) or self.blocks:
                raise InvalidEngineStream("The engine sent content blocks out of sequence.")
            block = payload["content_block"]
            if not isinstance(block, dict):
                raise InvalidEngineStream("The engine sent an invalid Messages content block.")
            self.blocks[index] = block
        elif kind == "content_block_delta":
            block = self.blocks[_index(payload)]
            delta = payload["delta"]
            if delta["type"] == "citations_delta":
                block.setdefault("citations", []).append(delta["citation"])
                return
            field = {
                "text_delta": "text", "thinking_delta": "thinking",
                "signature_delta": "signature", "input_json_delta": "partial_json",
            }.get(delta["type"])
            if not field:
                raise InvalidEngineStream(f"Unsupported Messages delta {delta['type']!r}.")
            if not isinstance(block.get(field), StringIO):
                block[field] = StringIO(block.get(field, ""))
                block[field].seek(0, 2)
            _append(block, field, delta[field])
        elif kind == "content_block_stop":
            block = self.blocks.pop(_index(payload))
            fragments = block.pop("partial_json", None)
            if fragments:
                block["input"] = parse_outside_json(fragments.getvalue() or "{}")
            self.message["content"].append(block)
        elif kind == "message_delta":
            self.message.update(payload["delta"])
            self.message.setdefault("usage", {}).update(payload.get("usage", {}))
        elif kind == "message_stop":
            self.done = True
        else:
            raise InvalidEngineStream(f"Unexpected Messages event {kind!r}.")

    def result(self) -> dict[str, Any]:
        if not self.done or self.blocks or not self.message:
            raise InvalidEngineStream("The engine stream ended before the complete message_stop.")
        return self.message


async def collect_engine_stream(
    body: Any, operation: str, accounting: RequestAccounting, first_data_deadline: float
) -> bytes:
    """Consume a bounded stream, including when the client disconnects during generation."""
    assembler = _Messages() if operation == "messages" else _Completions(chat=operation == "chat_completions")
    parser = SseParser()
    size = 0
    loop = asyncio.get_running_loop()
    async with aclosing(body), asyncio.timeout_at(first_data_deadline) as timeout:
        async for chunk in body:
            size += len(chunk)
            if size > MAX_TRANSLATED_RESPONSE_BYTES:
                raise ResponseLimitExceeded(
                    f"The engine stream exceeded the {MAX_TRANSLATED_RESPONSE_BYTES}-byte "
                    "limit for assembling a non-streaming response."
                )
            for event in parser.feed(chunk):
                timeout.reschedule(loop.time() + STREAM_CHUNK_IDLE_TIMEOUT_SECONDS)
                if event.data.strip() == OPENAI_DONE_SENTINEL and isinstance(assembler, _Completions):
                    assembler.done = True
                    break
                try:
                    payload = parse_outside_json(event.data)
                    if not isinstance(payload, dict):
                        raise InvalidEngineStream("Expected a JSON object in the engine stream.")
                    if event.event == "error" or payload.get("error") is not None or payload.get("type") == "error":
                        error = payload.get("error", payload)
                        detail = error.get("message", error) if isinstance(error, dict) else error
                        raise InvalidEngineStream(f"The engine reported a stream error: {detail}")
                    accounting.observe_engine_event(payload)
                    assembler.add(payload)
                except (InvalidJson, KeyError, TypeError, AttributeError, RecursionError) as exc:
                    raise InvalidEngineStream(
                        f"Invalid engine stream event ({type(exc).__name__}): {exc}"
                    ) from exc
                if assembler.done:
                    break
            if assembler.done:
                break
    return json.dumps(assembler.result(), default=_finish_text, allow_nan=False).encode("utf-8")
