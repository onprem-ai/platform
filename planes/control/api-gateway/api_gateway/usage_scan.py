"""Reading the token usage an engine reports, out of responses this gateway forwards.

The gateway counts tokens from the engine's own numbers, never from an estimate: exact
usage is the whole point (the old gateway's estimate-only fallback produced records a
dashboard could not trust). Both API families report usage in their responses:

- OpenAI: a ``usage`` object (``prompt_tokens`` / ``completion_tokens``) on non-streaming
  responses, and on a final stream chunk -- present when the request asked for it, which
  this gateway ensures for every streaming request it forwards on `/v1` paths.
- Anthropic: ``message_start`` carries the input count and ``message_delta`` the final
  output count, on both non-streaming responses and streams.

Scanning happens on the RESPONSE, at the one choke point every path already flows through
(the request accounting's wrapper), so passthrough, translated, and service-addressed
requests are all counted by the same code. The request bodies are not read beyond the
model name -- routing stays scan-don't-parse; only the response, which this process
forwards anyway, is looked into.

What this deliberately does not do: guess. A response that reports no usage records no
tokens, and a response too large to buffer records none either -- an absent number is
honest, an estimated one is not.
"""

from __future__ import annotations

import json
from typing import Any

from api_gateway.api_translation.sse import SseParser

#: The largest non-streaming response body scanned for a usage object. A response bigger
#: than this is almost never a chat completion, and buffering unbounded model output to
#: look for two integers is a memory leak with extra steps.
MAX_SCANNED_JSON_RESPONSE_BYTES = 4 * 1024 * 1024


class ReportedUsage:
    """The token counts one response reported, as the metrics record them."""

    __slots__ = ("input_tokens", "output_tokens")

    def __init__(self, *, input_tokens: int, output_tokens: int) -> None:
        self.input_tokens = input_tokens
        self.output_tokens = output_tokens


def _usage_from_openai(payload: dict[str, Any]) -> ReportedUsage | None:
    usage = payload.get("usage")
    if not isinstance(usage, dict):
        return None
    prompt_tokens = usage.get("prompt_tokens")
    completion_tokens = usage.get("completion_tokens")
    if not isinstance(prompt_tokens, int) or not isinstance(completion_tokens, int):
        return None
    return ReportedUsage(input_tokens=prompt_tokens, output_tokens=completion_tokens)


def _usage_from_anthropic(payload: dict[str, Any]) -> ReportedUsage | None:
    # A complete (non-streaming) Messages response carries usage at the top level.
    top_level = payload.get("usage")
    if isinstance(top_level, dict):
        input_tokens = top_level.get("input_tokens")
        output_tokens = top_level.get("output_tokens")
        if isinstance(input_tokens, int) and isinstance(output_tokens, int):
            return ReportedUsage(input_tokens=input_tokens, output_tokens=output_tokens)
    if payload.get("type") == "message_start":
        message = payload.get("message")
        usage = message.get("usage") if isinstance(message, dict) else None
        if isinstance(usage, dict) and isinstance(usage.get("input_tokens"), int):
            return ReportedUsage(
                input_tokens=usage["input_tokens"], output_tokens=0
            )
    if payload.get("type") == "message_delta":
        usage = payload.get("usage")
        if isinstance(usage, dict) and isinstance(usage.get("output_tokens"), int):
            return ReportedUsage(
                input_tokens=0, output_tokens=usage["output_tokens"]
            )
    return None


def usage_from_payload(payload: dict[str, Any]) -> ReportedUsage | None:
    """One decoded response payload's usage, in either API family's shape."""
    return _usage_from_openai(payload) or _usage_from_anthropic(payload)


class ResponseUsageScan:
    """Incremental usage scan over one response, fed the bytes as they are forwarded.

    Construct via :meth:`for_content_type`; ``finish`` once the response ends. Feeding
    after finish, or finishing what was never fed, both behave: the scan is a pipeline
    stage, not a state machine callers must tiptoe around.
    """

    def __init__(self) -> None:
        self._input_tokens = 0
        self._output_tokens = 0
        self._seen_any = False

    @staticmethod
    def for_content_type(content_type: str | None) -> ResponseUsageScan | None:
        """The right scan for a response's content type, or None when there is nothing
        a response of that type could report."""
        if content_type is None:
            return None
        lowered = content_type.split(";", 1)[0].strip().lower()
        if lowered == "text/event-stream":
            return StreamingResponseUsageScan()
        if lowered == "application/json":
            return JsonBufferingUsageScan()
        return None

    def feed(self, chunk: bytes) -> None:
        raise NotImplementedError

    def finish(self) -> ReportedUsage | None:
        """The usage this response reported, or None when it reported none."""
        if not self._seen_any:
            return None
        if self._input_tokens == 0 and self._output_tokens == 0:
            return None
        return ReportedUsage(
            input_tokens=self._input_tokens, output_tokens=self._output_tokens
        )

    def _absorb(self, usage: ReportedUsage | None) -> None:
        if usage is None:
            return
        self._seen_any = True
        # OpenAI's final chunk carries both counts at once; Anthropic reports each side
        # in a different event. Taking the maximum per side absorbs both: a later,
        # larger, more complete report wins, and a partial early report does not shrink
        # what was already counted.
        self._input_tokens = max(self._input_tokens, usage.input_tokens)
        self._output_tokens = max(self._output_tokens, usage.output_tokens)


class StreamingResponseUsageScan(ResponseUsageScan):
    """Usage out of an SSE stream, event by event, in either API family's events."""

    def __init__(self) -> None:
        super().__init__()
        self._parser = SseParser()

    def feed(self, chunk: bytes) -> None:
        for event in self._parser.feed(chunk):
            self._absorb_payload(event.data)

    def finish(self) -> ReportedUsage | None:
        for event in self._parser.finish():
            self._absorb_payload(event.data)
        return super().finish()

    def _absorb_payload(self, data: str) -> None:
        try:
            payload = json.loads(data)
        except (UnicodeDecodeError, json.JSONDecodeError, ValueError):
            # A stream event that is not JSON is a stream event this scan cannot use;
            # the bytes still flow to the client unchanged.
            return
        if isinstance(payload, dict):
            self._absorb(usage_from_payload(payload))


class JsonBufferingUsageScan(ResponseUsageScan):
    """Usage out of a JSON response body, buffered up to the scan cap."""

    def __init__(self) -> None:
        super().__init__()
        self._buffer = bytearray()
        self._overflowed = False

    def feed(self, chunk: bytes) -> None:
        if self._overflowed:
            return
        self._buffer.extend(chunk)
        if len(self._buffer) > MAX_SCANNED_JSON_RESPONSE_BYTES:
            self._overflowed = True
            self._buffer.clear()

    def finish(self) -> ReportedUsage | None:
        if self._overflowed or not self._buffer:
            return None
        try:
            payload = json.loads(bytes(self._buffer))
        except (UnicodeDecodeError, json.JSONDecodeError, ValueError):
            return None
        self._buffer.clear()
        if not isinstance(payload, dict):
            return None
        self._absorb(usage_from_payload(payload))
        return super().finish()
