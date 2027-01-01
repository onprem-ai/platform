"""Server-Sent Events framing and parsing for translated inference streams.

Two jobs, both of which the passthrough paths never need because they forward bytes
unchanged: frame events this gateway *synthesizes* (a translated Anthropic stream is a new
stream, in a new event vocabulary), and parse the engine's OpenAI SSE back into events so
they can be translated at all.

The parser is incremental on purpose. The engine's bytes arrive over the inference API
tunnel in arbitrary chunk boundaries, and an SSE event is only complete at its blank line;
a parser that assumed one chunk per event would corrupt every translation the first time a
TCP segment split a JSON payload.

Each of these behaviors is a fix the parser needs, not a preference:

- ``data:`` lines may be split across chunks and multiple per event; their values join
  with newlines, exactly as the SSE specification defines.
- ``event:`` names are preserved. Anthropic's protocol is named events; dropping the name
  turns a client's event dispatch into a guess.
- Comment lines (leading ``:``) are ignored -- keep-alive comments from an engine or an
  intermediary must not become parse errors.
- CRLF and lone CR line endings are accepted; engines behind proxies rewrite them.
- An incomplete event at end-of-stream is discarded, per the specification: the caller
  treats a stream that ended before its terminal event as a failure, which is the honest
  report, rather than shipping a half-line as if it were an answer.
"""

from __future__ import annotations

from pydantic import BaseModel, ConfigDict

_STRICT = ConfigDict(extra="forbid", frozen=True)


class SseEvent(BaseModel):
    """One parsed SSE event. ``event`` is empty when the sender sent no event name."""

    model_config = _STRICT

    event: str = ""
    data: str
    id: str | None = None


class SseParser:
    """Incremental SSE parser: feed bytes, receive complete events.

    Not a generator so a caller can hold one across arbitrary await points without losing
    buffered state, and so the tests can drive it chunk-by-chunk through the same splits a
    real tunnel produces.
    """

    def __init__(self) -> None:
        self._line_buffer = bytearray()
        self._pending_data_lines: list[str] = []
        self._pending_event = ""
        self._pending_id: str | None = None

    def feed(self, chunk: bytes | str) -> list[SseEvent]:
        """Accept one chunk of the byte stream; return every event it completed."""
        if isinstance(chunk, str):
            chunk = chunk.encode("utf-8")
        self._line_buffer.extend(chunk)
        events: list[SseEvent] = []
        while self._line_buffer and (line := self._next_line()) is not None:
            if line == "":
                self._dispatch(events)
            elif line.startswith(":"):
                continue
            elif line.startswith("data:"):
                self._pending_data_lines.append(_field_value(line, len("data:")))
            elif line.startswith("event:"):
                self._pending_event = _field_value(line, len("event:"))
            elif line.startswith("id:"):
                self._pending_id = _field_value(line, len("id:"))
            # Any other field name is ignored per the SSE specification: unknown fields
            # are for future revisions, and a translator must not choke on one.
        return events

    def finish(self) -> list[SseEvent]:
        """End of stream: drop any event still awaiting its blank line, per the spec.

        An engine that ends mid-event ended badly, and the caller reports that -- a
        half-line dispatched as if it were an answer is the failure this parser exists
        not to create. Complete events were already returned by ``feed``; there is
        nothing legitimate left to flush.
        """
        self._line_buffer.clear()
        self._pending_data_lines = []
        self._pending_event = ""
        self._pending_id = None
        return []

    def _next_line(self) -> str | None:
        """The next complete line, or None when the chunk ended mid-line.

        Line terminators are CRLF, LF, or a CR not followed by LF, exactly as the SSE
        specification defines. The subtlety is incremental: a chunk that ends on a bare
        CR has not ended a line at all, because the next chunk may complete that CR into
        a CRLF -- treating it as a terminator the moment it is seen would splice two
        events together whenever a payload splits between the CR and the LF, which the
        tunnel does routinely.
        """
        newline_index = self._line_buffer.find(b"\n")
        if newline_index != -1:
            line_end = newline_index
            if line_end > 0 and self._line_buffer[line_end - 1] == ord("\r"):
                line_end -= 1
            line = self._line_buffer[:line_end].decode("utf-8", errors="replace") if line_end else ""
            del self._line_buffer[: newline_index + 1]
            return line
        carriage_index = self._line_buffer.find(b"\r")
        # A CR followed by anything but LF is a terminator on its own; a CR at the very
        # end of the buffer waits, because the next chunk may complete it into a CRLF.
        if (
            carriage_index != -1
            and carriage_index < len(self._line_buffer) - 1
            and self._line_buffer[carriage_index + 1] != ord("\n")
        ):
            line = self._line_buffer[:carriage_index].decode("utf-8", errors="replace")
            del self._line_buffer[: carriage_index + 1]
            return line
        return None

    def _dispatch(self, events: list[SseEvent]) -> None:
        """Emit the pending event at a blank line, per the SSE specification."""
        if not self._pending_data_lines:
            # An event with no data lines is not dispatched. This is also what makes
            # keep-alive comment lines and bare `event:` announcements harmless.
            self._pending_event = ""
            self._pending_id = None
            return
        event = SseEvent(
            event=self._pending_event,
            data="\n".join(self._pending_data_lines),
            id=self._pending_id,
        )
        self._pending_data_lines = []
        self._pending_event = ""
        self._pending_id = None
        events.append(event)


def _field_value(line: str, prefix_length: int) -> str:
    """A field's value: one optional leading space after the colon, per the specification."""
    value = line[prefix_length:]
    value = value.removeprefix(" ")
    return value


#: The OpenAI sentinel that ends a stream. Anthropic's protocol has no equivalent: it ends
#: with a ``message_stop`` event and closes the connection.
OPENAI_DONE_SENTINEL = "[DONE]"

_DONE_FRAME = b"data: [DONE]\n\n"


def data_frame(data: str) -> bytes:
    """Frame one `data:`-only event, the OpenAI wire shape."""
    return _frame(event_name=None, data=data)


def named_frame(event_name: str, data: str) -> bytes:
    """Frame one named event, the Anthropic wire shape.

    The event name is a separate field rather than folded into the JSON because Anthropic's
    own stream sends it that way and their SDK dispatches on it.
    """
    return _frame(event_name=event_name, data=data)


def keep_alive_frame() -> bytes:
    """A comment frame: legal SSE, ignored by every conformant parser, keeps intermediaries
    from deciding an idle stream is dead."""
    return b": keep-alive\n\n"


def openai_done_frame() -> bytes:
    return _DONE_FRAME


def _frame(*, event_name: str | None, data: str) -> bytes:
    lines = []
    if event_name is not None:
        lines.append(f"event: {event_name}")
    # A payload containing newlines is split across `data:` lines, which the specification
    # defines as joining back to the original string; a single-line JSON payload takes the
    # common path.
    for line in data.split("\n"):
        lines.append(f"data: {line}")
    return ("\n".join(lines) + "\n\n").encode("utf-8")
