"""Keeping a long request alive -- and stopping it the moment nobody waits for it.

Two things go wrong with a request that takes minutes, and this module is where both
are handled for every path the gateway forwards:

**Silence looks like death.** A proxy between the client and the gateway that sees no
bytes for a while (Envoy's defaults, a cloud load balancer's 60-second idle limit)
closes the connection, and the client sees a transport error in the middle of a
perfectly healthy prefill. A streamed response therefore commits within
``EARLY_COMMIT_SECONDS`` with an SSE comment and keeps sending a comment every
``STREAM_KEEPALIVE_INTERVAL_SECONDS`` while nothing flows, before the first token as
well as between chunks. SSE comments are part of the format: every client ignores them.

**A client that left is still being served.** The gateway learns that a client left
only when it next writes to it, and before the response starts nothing is written. A
request waiting for its response head therefore watches the client's connection itself
and, when the client leaves, cancels the request on the inference node -- the engine
stops generating for nobody instead of running to the end.
"""

from __future__ import annotations

import asyncio
import json
import logging
from collections.abc import AsyncIterator, Awaitable, Callable
from contextlib import suppress

from api_gateway import error_reports
from api_gateway.request_timing import (
    STREAM_CHUNK_IDLE_TIMEOUT_SECONDS,
    STREAM_KEEPALIVE_INTERVAL_SECONDS,
)

logger = logging.getLogger("uvicorn.error")

#: The first bytes of an early-committed stream. A comment, so no client dispatches it;
#: its purpose is to put a DATA frame on the wire so an HTTP/2 proxy forwards the
#: response headers now rather than holding them until the first token.
STREAM_OPEN_COMMENT = b": stream-open\n\n"

#: What goes out while a stream carries nothing.
KEEPALIVE_COMMENT = b": keepalive\n\n"

#: The headers that stop an intermediary from buffering or rewriting a stream. A
#: buffering proxy delivers nothing until the generation is over; a compressing one
#: holds bytes back until it has enough to compress.
STREAMING_RESPONSE_HEADERS: tuple[tuple[str, str], ...] = (
    ("cache-control", "no-cache, no-transform"),
    ("x-accel-buffering", "no"),
)


class ClientDisconnected(Exception):
    """The client closed its connection before the response started."""


async def until_client_disconnects(receive: Callable[[], Awaitable[dict]]) -> None:
    """Return when the ASGI server reports the client's connection closed.

    Only for a request whose body was already read in full: from then on the ASGI
    receive channel carries nothing but the disconnect.
    """
    while True:
        message = await receive()
        if message.get("type") == "http.disconnect":
            return


async def unless_client_disconnects[T](
    work: Awaitable[T], receive: Callable[[], Awaitable[dict]]
) -> T:
    """Await ``work``; if the client disconnects first, cancel it and raise.

    Cancelling the forward is what cancels the request on the inference node: the
    tunnel sends the node a cancel for a request whose wait was abandoned.
    """
    task = asyncio.ensure_future(work)
    try:
        while not await wait_briefly(task, receive, STREAM_KEEPALIVE_INTERVAL_SECONDS):
            pass
    except BaseException:
        await cancel_and_wait(task)
        raise
    return task.result()


class KeptAliveStream:
    """An engine's streamed body, forwarded chunk by chunk with keepalives in between.

    Every gap without engine data longer than the keepalive interval gets a comment.
    Until the first data arrives the gap may last until ``first_data_deadline`` (a loop
    time: a long prefill is not a stall); after it, a gap of ``idle_limit_seconds`` is a
    stalled generation, and the stream ends with ``on_stall``'s frame, which is told the
    reason and whether the engine had sent any data before. The upstream read
    is never cancelled by a keepalive -- ``asyncio.wait`` leaves a timed-out read running,
    where ``wait_for`` would kill it and, with it, the request on the inference node.
    """

    def __init__(
        self,
        upstream: AsyncIterator[bytes],
        *,
        on_stall: Callable[[str, bool], bytes],
        first_data_deadline: float,
        idle_limit_seconds: float | None = None,
        keepalive_interval_seconds: float | None = None,
    ) -> None:
        self._upstream = upstream
        self._on_stall = on_stall
        self._first_data_deadline = first_data_deadline
        self._idle_limit_seconds = (
            STREAM_CHUNK_IDLE_TIMEOUT_SECONDS if idle_limit_seconds is None else idle_limit_seconds
        )
        self._keepalive_interval_seconds = min(
            STREAM_KEEPALIVE_INTERVAL_SECONDS
            if keepalive_interval_seconds is None
            else keepalive_interval_seconds,
            self._idle_limit_seconds / 2.0,
        )
        self._pending_read: asyncio.Task[bytes] | None = None

    async def frames(self) -> AsyncIterator[bytes]:
        loop = asyncio.get_running_loop()
        last_data_at: float | None = None
        try:
            while True:
                if self._pending_read is None:
                    self._pending_read = asyncio.ensure_future(anext(self._upstream))
                now = loop.time()
                if last_data_at is None:
                    give_up_at = self._first_data_deadline
                    stall = "the inference engine produced no output before the first-token deadline"
                else:
                    give_up_at = last_data_at + self._idle_limit_seconds
                    stall = (
                        f"the inference engine produced no data for "
                        f"{self._idle_limit_seconds:.0f} seconds"
                    )
                if now >= give_up_at:
                    yield self._on_stall(stall, last_data_at is not None)
                    return
                done, _running = await asyncio.wait(
                    {self._pending_read},
                    timeout=min(self._keepalive_interval_seconds, give_up_at - now),
                )
                if not done:
                    if loop.time() < give_up_at:
                        yield KEEPALIVE_COMMENT
                    continue
                read, self._pending_read = self._pending_read, None
                try:
                    chunk = read.result()
                except StopAsyncIteration:
                    return
                last_data_at = loop.time()
                yield chunk
        finally:
            await self.aclose()

    async def aclose(self) -> None:
        """Release the upstream now: cancelling the tunnel request frees the engine."""
        if self._pending_read is not None:
            self._pending_read.cancel()
            with suppress(asyncio.CancelledError, StopAsyncIteration, Exception):
                await self._pending_read
            self._pending_read = None
        close = getattr(self._upstream, "aclose", None)
        if close is not None:
            await close()


async def wait_briefly[T](
    task: asyncio.Future[T], receive: Callable[[], Awaitable[dict]], seconds: float
) -> bool:
    """Wait up to ``seconds`` for ``task``: True when it finished, False when not yet.

    A client that disconnects meanwhile cancels the task -- and with it the request on
    the inference node -- and raises :class:`ClientDisconnected`.
    """
    watcher = asyncio.ensure_future(until_client_disconnects(receive))
    try:
        done, _pending = await asyncio.wait(
            {task, watcher}, timeout=seconds, return_when=asyncio.FIRST_COMPLETED
        )
    finally:
        watcher.cancel()
        with suppress(asyncio.CancelledError):
            await watcher
    if task in done:
        return True
    if watcher in done:
        await cancel_and_wait(task)
        raise ClientDisconnected()
    return False


async def keepalives_until[T](task: asyncio.Future[T]) -> AsyncIterator[bytes]:
    """A keepalive comment every interval until ``task`` finishes; its result is left
    for the caller. The task's own deadline decides when waiting ends."""
    while not task.done():
        done, _pending = await asyncio.wait({task}, timeout=STREAM_KEEPALIVE_INTERVAL_SECONDS)
        if not done:
            yield KEEPALIVE_COMMENT


async def cancel_and_wait[T](task: asyncio.Future[T]) -> None:
    """Cancel ``task`` and let its cleanup run: for a forward, that cleanup is what
    tells the inference node to stop the engine request.

    Only the forward's own cancellation is its normal end. ``asyncio.wait`` never raises
    the task's outcome, so a cancellation aimed at the caller still reaches the caller
    (it is never absorbed with the forward's), and the outcome is read below. A cleanup
    that failed may have left the engine generating for a request nobody waits for,
    occupying GPU capacity: it is logged and reported (coalesced by cause), never
    discarded.
    """
    if task.done():
        return
    task.cancel()
    await asyncio.wait({task})
    if task.cancelled():
        return
    failure = task.exception()
    if failure is None:
        return
    error_reports.report_failure(
        domain="inference-request",
        operation="cancel an abandoned request",
        message=(
            "The API gateway stopped waiting for a request (its client left, or its "
            "first-token deadline passed), and telling the inference node to stop the "
            "engine request failed, so the engine may still be generating the answer "
            f"({type(failure).__name__}): {failure}"
        ),
        exception=failure,
    )


def stream_error_frame(path: str, message: str, code: str) -> bytes:
    """An error event for a failure after a stream was committed, in the stream's API.

    A committed ``200`` cannot become an error status, and a stream that simply stops is
    indistinguishable from a finished one. OpenAI clients read an ``error`` object on a
    data line as a failed stream; Anthropic clients read an ``error`` event.
    """
    if path.split("?", 1)[0].startswith("/v1/messages"):
        payload = {"type": "error", "error": {"type": "api_error", "message": message}}
        return f"event: error\ndata: {json.dumps(payload)}\n\n".encode()
    payload = {"error": {"message": message, "type": "api_error", "code": code}}
    return f"data: {json.dumps(payload)}\n\n".encode()


__all__ = [
    "KEEPALIVE_COMMENT",
    "STREAMING_RESPONSE_HEADERS",
    "STREAM_OPEN_COMMENT",
    "ClientDisconnected",
    "KeptAliveStream",
    "cancel_and_wait",
    "keepalives_until",
    "stream_error_frame",
    "unless_client_disconnects",
    "wait_briefly",
]
