"""Waiting for something that takes a while: the ``wait-for-change`` reads.

Adding a model is mostly waiting: for a download, a replica, a benchmark, a catalog
import. Each has one read that answers when its state is another than the one the caller
knows, or when the wait ends, so a caller follows it with one call per change instead of
one per poll. Every answer has the same short shape, whose ``progress`` says without
parsing any text whether to wait on, go on, or act.

The state is read from its authoritative record, again and again: the change may arrive
through another control-plane backend instance, and Redis carries no authoritative
state. Between two reads nothing is held: no transaction, no connection, no thread.
"""

import asyncio
from collections.abc import Awaitable, Callable
from typing import Literal

from pydantic import BaseModel, ConfigDict, Field

#: The longest one call waits. A client's own request limit is often 60 seconds, so the
#: default stays below that; a caller that waits longer says so.
LONGEST_WAIT_SECONDS = 120
DEFAULT_WAIT_SECONDS = 50

Progress = Literal["running", "finished", "failed"]


class WaitForChangeRequest(BaseModel):
    """What every wait-for-change read takes, beside what it waits for."""

    model_config = ConfigDict(extra="forbid", strict=True)

    known_state: str | None = Field(
        default=None,
        max_length=500,
        description=(
            "The state of the answer before this one, as it was answered: the call answers "
            "as soon as the state is another one. Left out on the first call: that one "
            "answers at once when nothing is running any more, else at the next change."
        ),
    )
    wait_seconds: int = Field(
        default=DEFAULT_WAIT_SECONDS,
        ge=0,
        le=LONGEST_WAIT_SECONDS,
        description=(
            "How long to wait for a change at most. The answer then carries the state "
            "as it still is. 0 answers the state now, at once. Your "
            "client's own time limit for a call must be longer."
        ),
    )


class StateNow(BaseModel):
    """One reading of what a caller waits for."""

    model_config = ConfigDict(extra="forbid", strict=True)

    progress: Progress = Field(
        description=(
            "running: call again to go on waiting. finished: it is where it should be, go "
            "on. failed: it does not get there on its own, act on detail."
        )
    )
    state: str = Field(description="The state now: known_state of the next call.")
    detail: str | None = Field(
        description="What it does, waits for or failed with, in words; null when there is nothing to add."
    )


class WaitedState(StateNow):
    """The answer of a wait-for-change read."""

    changed: bool = Field(
        description=(
            "Whether the state is another than known_state (without one: than at the start "
            "of the call). False when nothing changed: nothing is wrong, and progress says "
            "whether to go on waiting."
        )
    )


async def wait_for_change(
    read: Callable[[], Awaitable[StateNow]],
    known_state: str | None,
    wait_seconds: float,
    *,
    poll_seconds: float,
) -> WaitedState:
    """Read until the state is not ``known_state``, or ``wait_seconds`` are over.

    ``read`` releases what it used before it returns. What it raises (the thing does not
    exist, its inference node is not connected) is the call's answer."""
    loop = asyncio.get_running_loop()
    deadline = loop.time() + wait_seconds
    now = await read()
    if known_state is None and now.progress != "running":
        return WaitedState(**now.model_dump(), changed=False)
    known = now.state if known_state is None else known_state
    while now.state == known and loop.time() < deadline:
        await asyncio.sleep(min(poll_seconds, max(0.0, deadline - loop.time())))
        now = await read()
    return WaitedState(**now.model_dump(), changed=now.state != known)
