"""Reading the token usage an engine reports, out of responses this gateway forwards.

The gateway counts tokens from the engine's own numbers, never from an estimate: exact
usage is the whole point (the old gateway's estimate-only fallback produced records a
dashboard could not trust). Both API families report usage in their responses:

- OpenAI: a ``usage`` object (``prompt_tokens`` / ``completion_tokens``) on non-streaming
  responses, and on a final stream chunk -- present when the request asked for it, which
  this gateway ensures for every streaming request it forwards on `/v1` paths.
- Anthropic: a ``usage`` object on non-streaming responses; on a stream,
  ``message_start`` carries the input count and ``message_delta`` the final output count
  (and the input counts again, when the engine states them there).

Both also state how much of the prompt the engine's prefix cache answered, when the
engine is started with the option for it (vLLM ``--enable-prompt-tokens-details``, SGLang
``--enable-cache-report``).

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

import time
from typing import Any

from api_gateway.api_translation.sse import SseEvent, SseParser
from api_gateway.outside_json import InvalidJson, parse_outside_json
from api_gateway.token_experience import GenerationCounters

#: The largest non-streaming response body scanned for a usage object. A response bigger
#: than this is almost never a chat completion, and buffering unbounded model output to
#: look for two integers is a memory leak with extra steps.
MAX_SCANNED_JSON_RESPONSE_BYTES = 4 * 1024 * 1024


class ReportedUsage:
    """The token counts one response reported, as the metrics record them.

    ``input_tokens`` is the whole prompt, ``cached_input_tokens`` the part of it the
    engine's prefix cache answered. ``None`` is an engine that states no cached count,
    which is not a cache that answered nothing.
    """

    __slots__ = ("cached_input_tokens", "input_tokens", "output_tokens")

    def __init__(
        self, *, input_tokens: int, output_tokens: int, cached_input_tokens: int | None = None
    ) -> None:
        self.input_tokens = input_tokens
        self.output_tokens = output_tokens
        self.cached_input_tokens = cached_input_tokens


def _count(usage: dict[str, Any], name: str) -> int | None:
    value = usage.get(name)
    return value if isinstance(value, int) else None


def _usage_from_openai(payload: dict[str, Any]) -> ReportedUsage | None:
    usage = payload.get("usage")
    if not isinstance(usage, dict):
        return None
    prompt_tokens = _count(usage, "prompt_tokens")
    completion_tokens = _count(usage, "completion_tokens")
    if prompt_tokens is None or completion_tokens is None:
        return None
    details = usage.get("prompt_tokens_details")
    return ReportedUsage(
        input_tokens=prompt_tokens,
        output_tokens=completion_tokens,
        cached_input_tokens=(
            _count(details, "cached_tokens") if isinstance(details, dict) else None
        ),
    )


def _usage_from_anthropic(payload: dict[str, Any]) -> ReportedUsage | None:
    """The usage of a complete Messages response or of a ``message_delta`` (both at the
    top level), or of a ``message_start`` (inside its message)."""
    usage = payload.get("usage")
    if payload.get("type") == "message_start":
        message = payload.get("message")
        usage = message.get("usage") if isinstance(message, dict) else None
    if not isinstance(usage, dict):
        return None
    uncached = _count(usage, "input_tokens")
    output_tokens = _count(usage, "output_tokens")
    if uncached is None and output_tokens is None:
        return None
    # Anthropic's input_tokens leaves out what its cache read and what it wrote, so the
    # whole prompt is the sum of the three.
    cache_read = _count(usage, "cache_read_input_tokens")
    cache_creation = _count(usage, "cache_creation_input_tokens")
    return ReportedUsage(
        input_tokens=(uncached or 0) + (cache_read or 0) + (cache_creation or 0),
        output_tokens=output_tokens or 0,
        cached_input_tokens=cache_read,
    )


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
        self._cached_input_tokens: int | None = None
        self._seen_any = False
        self.generation: GenerationCounters | None = None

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
            input_tokens=self._input_tokens,
            output_tokens=self._output_tokens,
            cached_input_tokens=self._cached_input_tokens,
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
        if usage.cached_input_tokens is not None:
            self._cached_input_tokens = max(
                self._cached_input_tokens or 0, usage.cached_input_tokens
            )


def observe_output_event(sample: GenerationCounters, payload: dict[str, Any]) -> None:
    """Read the existing scan's decoded event once, counting at most one output per event."""
    kind = payload.get("type")
    if payload.get("error") is not None or kind == "error":
        sample.response_error = True
    if kind == "message_stop":
        sample.stream_completed = True

    output = False
    choices = payload.get("choices")
    if isinstance(choices, list):
        for choice in choices:
            if not isinstance(choice, dict):
                continue
            reason = choice.get("finish_reason")
            if reason:
                sample.stream_completed = True
                if reason == "error":
                    sample.response_error = True
            # Later choices may still signal an error, even after the first output.
            if output or choice.get("text"):
                output = True
                continue
            delta = choice.get("delta")
            if isinstance(delta, dict) and (
                delta.get("content")
                or delta.get("reasoning")
                or delta.get("reasoning_content")
                or delta.get("refusal")
                or delta.get("tool_calls")
                or delta.get("function_call")
            ):
                output = True
    elif kind in ("content_block_start", "content_block_delta"):
        block = payload.get("content_block") or payload.get("delta")
        if isinstance(block, dict) and (
            block.get("type") == "tool_use"
            or block.get("text")
            or block.get("thinking")
            or block.get("partial_json")
        ):
            output = True
    if output:
        if not sample.output_events:
            sample.first_token_at = time.perf_counter()
        sample.output_events += 1


class StreamingResponseUsageScan(ResponseUsageScan):
    """Usage out of an SSE stream, event by event, in either API family's events."""

    def __init__(self) -> None:
        super().__init__()
        self._parser = SseParser()

    def feed(self, chunk: bytes) -> None:
        for event in self._parser.feed(chunk):
            self._absorb_event(event)

    def finish(self) -> ReportedUsage | None:
        for event in self._parser.finish():
            self._absorb_event(event)
        return super().finish()

    def _absorb_event(self, event: SseEvent) -> None:
        sample = self.generation
        if sample is not None and event.event == "error":
            sample.response_error = True
        if event.data.strip() == "[DONE]":
            if sample is not None:
                sample.stream_completed = True
            return
        try:
            payload = parse_outside_json(event.data)
        except InvalidJson:
            # A stream event that is not JSON is a stream event this scan cannot use;
            # the bytes still flow to the client unchanged.
            return
        if isinstance(payload, dict):
            # Usage is top-level except on an Anthropic message_start. Ordinary text
            # deltas need neither family's usage decoder.
            if "usage" in payload or payload.get("type") == "message_start":
                self._absorb(usage_from_payload(payload))
            if sample is not None:
                observe_output_event(sample, payload)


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
            payload = parse_outside_json(bytes(self._buffer))
        except InvalidJson:
            return None
        self._buffer.clear()
        if not isinstance(payload, dict):
            return None
        if self.generation is not None:
            self.generation.response_error = (
                payload.get("error") is not None or payload.get("type") == "error"
            )
        self._absorb(usage_from_payload(payload))
        return super().finish()
