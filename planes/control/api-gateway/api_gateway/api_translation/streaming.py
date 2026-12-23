"""Translating an engine's OpenAI SSE stream into an Anthropic SSE stream, live.

Each of these behaviors is a fix a translated stream needs to fail honestly and stay
alive through intermediaries:

**Hold the response until the first event, or fail before headers exist.** A client that
has already received ``200`` and SSE headers can never be told the generation failed via
the status line, so the hold is what keeps early failures *refusals* instead of committed
empty streams. On the deadline the upstream is dropped and the caller answers 503; on an
upstream error before any event the caller answers 502 with the preserved reason. Both
raise out of :meth:`AnthropicTranslatedStream.first_frame` before a single byte reaches
the client.

**A failure after the first event is an event, not silence.** A stream that truncates
quietly after a committed 200 is indistinguishable from a finished one, which is the
worst failure mode a gateway can have: the client believes it got the whole answer. The
upstream reason is carried verbatim inside an ``event: error`` frame, the stream stops
there, and the failure is reported through ``on_in_band_failure`` exactly once so it is
counted as the failure it is rather than as a served request.

**Keep-alive while the engine thinks.** Intermediaries time out idle connections; a
``ping`` event -- Anthropic's own keep-alive vocabulary -- resets them without disturbing
a client's event dispatch.

**An idle limit while the engine thinks.** A stream that produces nothing for
``chunk_idle_timeout_seconds`` is a stalled generation, not a slow one; it gets the same
in-band error as any other failure rather than pinning a connection open forever.

**The stream ends exactly once, and only well.** ``[DONE]`` is the OpenAI sentinel; an
upstream that ends without it and without a finish is reported as an in-band error --
"the connection closed" is a reason, not a completion. The deferred ``message_delta`` and
``message_stop`` (see :mod:`api_gateway.api_translation.translate`) are emitted on every
well-ended stream, so a client's usage aggregation carries the engine's real counts.

The upstream iterator is always closed on exit, including when the client disconnects:
the tunnel request is cancelled at that moment rather than whenever garbage collection
happens to notice, which is the difference between an engine freeing its slot now and
freeing it minutes later.
"""

from __future__ import annotations

import asyncio
import json
import logging
from collections.abc import AsyncIterator, Callable
from contextlib import suppress

from api_gateway.api_translation.anthropic_types import (
    AnthropicErrorDetail,
    AnthropicErrorEvent,
    AnthropicPingEvent,
    anthropic_event_wire,
)
from api_gateway.api_translation.sse import (
    OPENAI_DONE_SENTINEL,
    SseEvent,
    SseParser,
    named_frame,
)
from api_gateway.api_translation.translate import (
    OpenAiToAnthropicStreamState,
    anthropic_finish_events,
    openai_chunk_to_anthropic_events,
    parse_openai_stream_chunk,
)

logger = logging.getLogger("uvicorn.error")

#: How much of an unparseable upstream payload reaches the error message. Model output is
#: unbounded; an operator needs enough to recognize the failure, not all of it.
_PAYLOAD_EXCERPT_CHARACTERS = 200

#: The Anthropic error type for a generation that failed mid-stream. Anthropic's
#: documented vocabulary has no "upstream" type; ``api_error`` is the documented type a
#: client may retry on.
_IN_BAND_ERROR_TYPE = "api_error"


class UpstreamFailedBeforeFirstEvent(RuntimeError):
    """The engine failed before producing anything translatable.

    Raised before any response byte exists, so the caller answers with a refusal that
    carries the reason instead of a committed empty stream.
    """


class UpstreamEndedBeforeFirstEvent(RuntimeError):
    """The engine closed the stream without producing a single event."""


class FirstEventDeadlineExceeded(RuntimeError):
    """No first event within the deadline; the caller answers 503 and the upstream is
    dropped so the engine stops generating for a client that is no longer waiting."""

    def __init__(self, seconds: float) -> None:
        super().__init__(
            f"the inference engine produced no first event within {seconds:.0f}s; the "
            "request was dropped so the engine stops generating"
        )
        self.seconds = seconds


class AnthropicTranslatedStream:
    """One engine SSE stream, translated event by event as it arrives.

    Constructed per request. :meth:`first_frame` runs the hold; :meth:`frames` yields the
    remainder and is only ever called after :meth:`first_frame` succeeded. Once the
    stream has ended well or failed, nothing more is read: ``_terminal`` is what keeps an
    error from being followed by more of a stream that already stopped making sense.
    """

    def __init__(
        self,
        *,
        upstream_body: AsyncIterator[bytes],
        original_model: str,
        first_event_deadline_seconds: float,
        chunk_idle_timeout_seconds: float,
        ping_interval_seconds: float,
        on_in_band_failure: Callable[[Exception | None], None],
    ) -> None:
        self._upstream = upstream_body
        self._original_model = original_model
        self._first_event_deadline_seconds = first_event_deadline_seconds
        self._chunk_idle_timeout_seconds = chunk_idle_timeout_seconds
        # A ping interval at or above the idle limit would mean the timeout never fires;
        # capping the interval at half the limit keeps at least one ping inside every idle
        # window, whatever the deployment sets.
        self._ping_interval_seconds = min(ping_interval_seconds, chunk_idle_timeout_seconds / 2.0)
        self._on_in_band_failure = on_in_band_failure
        self._parser = SseParser()
        self._state = OpenAiToAnthropicStreamState()
        self._is_first_chunk = True
        self._buffered_frames: list[bytes] = []
        self._terminal = False
        # When the last content frame was delivered. Pings keep the connection warm but
        # reset nothing: a stalled generation is still stalled however many pings went by.
        self._last_content_at: float | None = None
        # The in-flight upstream read, if any. Kept as a task so a ping can time out
        # without cancelling it: `asyncio.wait` leaves what it times out on running,
        # while `wait_for` cancels it -- and a ping that killed the engine's read would
        # turn every keep-alive into a stream failure.
        self._pending_read: asyncio.Task[bytes] | None = None

    async def first_frame(self) -> bytes:
        """The first translated frame, or a loud failure before headers exist.

        Reads until one upstream event has been translated, under the first-event
        deadline. Frames the first chunks produced beyond that one stay buffered for
        :meth:`frames`.
        """
        loop = asyncio.get_running_loop()
        deadline = loop.time() + self._first_event_deadline_seconds
        try:
            while not self._buffered_frames:
                remaining = deadline - loop.time()
                if remaining <= 0:
                    raise FirstEventDeadlineExceeded(self._first_event_deadline_seconds)
                try:
                    chunk = await asyncio.wait_for(anext(self._upstream), timeout=remaining)
                except StopAsyncIteration:
                    raise UpstreamEndedBeforeFirstEvent(
                        "the inference engine ended the stream before its first event"
                    ) from None
                except TimeoutError as error:
                    raise FirstEventDeadlineExceeded(self._first_event_deadline_seconds) from error
                # Exception, not BaseException: a cancellation (the client left, the handler
                # is being torn down) is not an upstream failure and must propagate as itself.
                except Exception as error:
                    raise UpstreamFailedBeforeFirstEvent(
                        f"the inference engine failed before the first event "
                        f"({type(error).__name__}): {error}"
                    ) from error
                self._consume_chunk(chunk)
        except BaseException:
            # The hold failed, so no frame will ever be pulled and the generator's own
            # cleanup will never run: close the upstream here. On the deadline this is
            # what drops the request -- the engine stops generating for a client that
            # already got its 503 -- and on an upstream failure it releases the tunnel's
            # request slot immediately instead of at garbage collection.
            await self._close_upstream()
            raise
        self._last_content_at = asyncio.get_running_loop().time()
        return self._buffered_frames.pop(0)

    async def frames(self) -> AsyncIterator[bytes]:
        """Every remaining frame, until the stream ends well or fails loudly."""
        try:
            while True:
                while self._buffered_frames:
                    yield self._buffered_frames.pop(0)
                if self._terminal:
                    return
                yielded = await self._read_one_frame_or_ping()
                if yielded is not None:
                    yield yielded
        finally:
            await self._close_upstream()

    async def _read_one_frame_or_ping(self) -> bytes | None:
        """One frame, or a ping while waiting, or None once the stream is over.

        The idle clock runs from the last delivered *content*: a ping resets nothing, and
        a stalled generation is still a stalled generation no matter how many pings kept
        the connection warm.
        """
        loop = asyncio.get_running_loop()
        while not self._terminal and not self._buffered_frames:
            idle_since = self._last_content_at if self._last_content_at is not None else loop.time()
            waited = loop.time() - idle_since
            if waited >= self._chunk_idle_timeout_seconds:
                self._emit_in_band_error(
                    f"the inference engine produced no data for "
                    f"{self._chunk_idle_timeout_seconds:.0f}s"
                )
                return None
            if self._pending_read is None:
                self._pending_read = asyncio.ensure_future(anext(self._upstream))
            # `asyncio.wait`, never `wait_for`, on this path: a ping that arrives while
            # the engine is thinking must leave the engine's read alone.
            done, _still_reading = await asyncio.wait(
                {self._pending_read}, timeout=self._ping_interval_seconds
            )
            if not done:
                name, payload = anthropic_event_wire(AnthropicPingEvent())
                return named_frame(name, json.dumps(payload))
            read = self._pending_read
            self._pending_read = None
            try:
                chunk = read.result()
            except StopAsyncIteration:
                self._end_of_stream()
                return None
            # Exception, not BaseException: cancellation tears the response down and is
            # not a mid-stream failure -- there is no client left to tell either way.
            except Exception as error:  # noqa: BLE001 -- conversion boundary; the reason is preserved verbatim below
                self._emit_in_band_error(
                    f"the inference engine failed mid-stream ({type(error).__name__}): {error}",
                    error,
                )
                return None
            self._consume_chunk(chunk)
        if self._buffered_frames:
            self._last_content_at = loop.time()
            return self._buffered_frames.pop(0)
        return None

    def _consume_chunk(self, chunk: bytes) -> None:
        """Translate every complete SSE event in one upstream chunk into frames."""
        for event in self._parser.feed(chunk):
            self._consume_event(event)
            if self._terminal:
                return

    def _consume_event(self, event: SseEvent) -> None:
        if event.data == OPENAI_DONE_SENTINEL:
            # The OpenAI sentinel: the finish arrived as a chunk before it, and the
            # close events belong right here -- there is nothing left to wait for.
            self._buffered_frames.extend(self._close_frames())
            self._terminal = True
            return
        stream_chunk = parse_openai_stream_chunk(event.data)
        if stream_chunk is None:
            excerpt = event.data[:_PAYLOAD_EXCERPT_CHARACTERS]
            self._emit_in_band_error(
                "the inference engine sent a chunk the API gateway could not parse as an "
                f"OpenAI stream chunk: {excerpt}"
                + ("..." if len(event.data) > _PAYLOAD_EXCERPT_CHARACTERS else "")
            )
            return
        for translated in openai_chunk_to_anthropic_events(
            stream_chunk,
            original_model=self._original_model,
            is_first=self._is_first_chunk,
            state=self._state,
        ):
            name, payload = anthropic_event_wire(translated)
            self._buffered_frames.append(named_frame(name, json.dumps(payload)))
        self._is_first_chunk = False

    def _end_of_stream(self) -> None:
        """The upstream closed: close the message well, or report the truncation."""
        for event in self._parser.finish():
            if event.data == OPENAI_DONE_SENTINEL:
                self._buffered_frames.extend(self._close_frames())
                self._terminal = True
                return
        if self._state.finish_seen:
            # Ended without the [DONE] sentinel but after a finish: a well-ended stream,
            # and the deferred close carries the usage the engine reported.
            self._buffered_frames.extend(self._close_frames())
            self._terminal = True
            return
        self._emit_in_band_error(
            "the inference engine ended the stream without completing the message"
        )

    def _close_frames(self) -> list[bytes]:
        """The deferred message close: message_delta with the engine's real usage, then
        message_stop. Exactly once -- a second call returns nothing."""
        return [
            named_frame(name, json.dumps(payload))
            for name, payload in (
                anthropic_event_wire(event)
                for event in anthropic_finish_events(
                    self._state, output_tokens=self._state.pending_output_tokens
                )
            )
        ]

    def _emit_in_band_error(self, message: str, error: Exception | None = None) -> None:
        """Buffer an Anthropic ``error`` event for a mid-stream failure and end the stream.

        The failure is counted through ``on_in_band_failure`` here rather than by the
        caller, because only this object knows whether an error frame was actually
        emitted -- a caller counting on its own would double-report a stream that failed
        twice, or miss one that failed inside the buffered first chunks.
        """
        name, payload = anthropic_event_wire(
            AnthropicErrorEvent(
                error=AnthropicErrorDetail(type=_IN_BAND_ERROR_TYPE, message=message)
            )
        )
        self._buffered_frames.append(named_frame(name, json.dumps(payload)))
        self._terminal = True
        self._on_in_band_failure(error)
        logger.warning("A translated inference stream failed mid-stream: %s", message)

    async def _close_upstream(self) -> None:
        """Close the tunnel's response iterator so its request is cancelled now.

        The tunnel sends a cancel to the inference node when a response body is not
        drained to completion; relying on garbage collection to trigger that would leave
        an engine generating for a client that already left. An in-flight read is
        cancelled first, because closing a generator something else is awaiting raises
        rather than closes.
        """
        if self._pending_read is not None:
            self._pending_read.cancel()
            with suppress(asyncio.CancelledError):
                await self._pending_read
            self._pending_read = None
        close = getattr(self._upstream, "aclose", None)
        if close is not None:
            with suppress(Exception):
                await close()
