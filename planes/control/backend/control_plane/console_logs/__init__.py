"""The console log stream, end to end (docs/proposals/console-log-streaming.md).

One package owns the concept: the one record shape that crosses the bus, the buffer,
and the browser; the registry store; the replay window; the notification bus; the
management stream's ingest seam; and the Socket.IO channel with its per-stream rooms.
Producers are ``ConsoleLogSource`` values on the inference node -- a new producer is a
new enum value and node wiring, never a new transport.
"""
