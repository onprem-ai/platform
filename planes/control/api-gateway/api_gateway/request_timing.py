"""Every time limit on a request's path through the API gateway, written down in one place.

LLM calls take minutes: a huge prompt means a long prefill before the first token, and a
reasoning model can pause between chunks. Each value below was chosen against that, most
of them after a limit cut real requests off:

- A proxy that sees no bytes decides the connection is dead. Envoy's 15-second default
  request timeout and its idle timeout both killed long prefills on the previous
  platform; so a stream sends bytes within ``EARLY_COMMIT_SECONDS`` and a keepalive
  every ``STREAM_KEEPALIVE_INTERVAL_SECONDS`` while nothing flows, before the first token
  as well as after it.
- A 30-second gap limit between chunks cut reasoning models off mid-thought; 120
  seconds did not.
- A fixed first-token deadline is either too short for a huge prompt or useless for a
  small one; the deadline grows with the prompt, from a measured curve.

These are code, not configuration: nobody tunes them per deployment, and a value an
operator could set wrong is a way to reintroduce the outage it prevents. What a proxy in
front of the gateway must allow is in the operator documentation
(``docs_content/concepts/concurrency-and-overload.md``).
"""

from __future__ import annotations

import itertools
import math

#: The longest any request may take, end to end: the response must have started by
#: then, and the inference node abandons the engine request at the same moment (it
#: receives this deadline with the request).
REQUEST_TIMEOUT_SECONDS = 600.0

#: How long a streamed request is held before its response is committed. An engine that
#: fails fast (a malformed request, an unknown parameter) answers well inside this, so the
#: client still gets the engine's real status code and body. A request still waiting after
#: this is a long prefill: the response starts with ``200`` and an SSE comment, so no
#: proxy between the client and the gateway sits on headers with nothing to forward, and
#: a failure after this point travels inside the stream as an error event.
EARLY_COMMIT_SECONDS = 2.0

#: While a stream carries nothing -- before the first token or between two chunks -- an
#: SSE comment goes out this often. Proxies commonly reap a connection idle for 30 to 60
#: seconds; 15 stays well inside both.
STREAM_KEEPALIVE_INTERVAL_SECONDS = 15.0

#: How long a stream may go without engine data after its first token before it is a
#: stalled generation rather than a slow one. Reasoning models pause for long stretches;
#: 30 seconds cut them off, 120 did not.
STREAM_CHUNK_IDLE_TIMEOUT_SECONDS = 120.0

#: How long a request may wait for one of an inference node's request slots before it is
#: refused with a retryable overload error. Waiting longer would only hand the client a
#: timeout later instead of a clear answer now.
REQUEST_SLOT_WAIT_SECONDS = 30.0

#: How long a gateway that is stopping lets in-flight requests finish: the longest a
#: request may take. A deploy or restart then never cuts a generation short that would
#: otherwise have completed.
SHUTDOWN_GRACE_SECONDS = REQUEST_TIMEOUT_SECONDS

# --- The first-token deadline -------------------------------------------------------
#
# The expected healthy time to first token for a prompt of a given size, measured at
# concurrency 1 on the largest models this platform serves (the per-size maximum across
# them), as (prompt characters, milliseconds). A request's deadline is this times
# ``_FIRST_TOKEN_DEADLINE_FACTOR``, never below the floor and never beyond the request
# timeout. The factor sits above the measured ~4.7x spread between prose and token-dense
# content of the same length, so dense prompts and ordinary batching never trip it;
# only a gross stall does.
_HEALTHY_FIRST_TOKEN_MS: tuple[tuple[int, float], ...] = (
    (64, 154.0),
    (512, 159.0),
    (2_048, 154.0),
    (8_192, 275.0),
    (16_384, 601.0),
    (32_768, 1_427.0),
    (65_536, 3_176.0),
    (131_072, 7_364.0),
    (262_144, 19_465.0),
    (524_288, 60_553.0),
)
_FIRST_TOKEN_DEADLINE_FACTOR = 5.0

#: The deadline never falls below this: under healthy batched load a short prompt's
#: first token legitimately waits behind other requests' prefills. Below about 50k
#: characters the curve times the factor is under this floor, so for most requests the
#: floor is the whole deadline: 10 seconds without a first token is a stalled engine,
#: and the client gets a 503 with a retry hint instead of an open-ended wait.
FIRST_TOKEN_DEADLINE_FLOOR_SECONDS = 10.0


def _expected_first_token_ms(prompt_characters: int) -> float:
    """The healthy curve at ``prompt_characters``, interpolated log-linearly (the
    measurement grid is geometric) and held at its end points beyond them."""
    points = _HEALTHY_FIRST_TOKEN_MS
    characters = max(prompt_characters, 1)
    if characters <= points[0][0]:
        return points[0][1]
    if characters >= points[-1][0]:
        # Beyond the measured range the curve keeps rising: prefill cost grows at least
        # linearly with length, so extrapolate the last segment rather than flatten it.
        (x0, y0), (x1, y1) = points[-2], points[-1]
        slope = (y1 - y0) / (x1 - x0)
        return y1 + slope * (characters - x1)
    for (x0, y0), (x1, y1) in itertools.pairwise(points):
        if characters <= x1:
            position = (math.log(characters) - math.log(x0)) / (math.log(x1) - math.log(x0))
            return y0 + position * (y1 - y0)
    return points[-1][1]


def first_token_deadline_seconds(prompt_characters: int) -> float:
    """How long a streamed request of this size may wait for its first token.

    ``prompt_characters`` is the size of the request body the client sent: an
    over-estimate of the prompt (it includes the JSON around it), which only ever makes
    the deadline more generous.
    """
    expected_seconds = _expected_first_token_ms(prompt_characters) / 1000.0
    deadline = max(expected_seconds * _FIRST_TOKEN_DEADLINE_FACTOR,
                   FIRST_TOKEN_DEADLINE_FLOOR_SECONDS)
    return min(deadline, REQUEST_TIMEOUT_SECONDS)
