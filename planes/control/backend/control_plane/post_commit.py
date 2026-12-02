"""The guarded dispatcher for the work that follows a commit.

A route's commit is the point of no return: the data is the truth now, and
what follows it -- the desired-state push, the bus publish, the operator
action series write -- are side effects that make other components catch up.
A failure in one of them must cost exactly that one: the committed data stays,
the failure is logged with its complete reason, and the remaining steps still
run. Unguarded, one failing step aborted the rest, leaving the committed data
and every side effect after the failure diverged with nothing named -- the
review's finding across the routes and the shutdown sequence.

The shutdown sequence runs through the same guard: a teardown step that
raises is logged and the rest of the shutdown still happens, so one refusing
resource can never cost the lifetime of another (the distribution service
client's close must run in every shutdown path).
"""

import logging
from collections.abc import Awaitable, Callable

from control_plane.log_expectations import log_expected_exception

logger = logging.getLogger("uvicorn.error")


async def run_post_commit_steps(
    steps: list[tuple[str, Callable[[], Awaitable[None]]]],
) -> list[str]:
    """Run every post-commit step; each failure is logged whole, the rest run.

    Returns the names of the steps that failed, for a caller that has more to
    say about the divergence than the log already does. The caller owns what
    counts as a step: the dispatcher guards, it never decides.
    """
    failed: list[str] = []
    for name, step in steps:
        try:
            await step()
        except Exception as exc:  # noqa: BLE001 -- the guard this module is
            failed.append(name)
            log_expected_exception(
                "The post-commit step %s failed (%s): %s; the committed data "
                "stands, the steps after it still ran, and this side effect "
                "stays behind until the next change or the next start",
                name,
                type(exc).__name__,
                exc,
            )
    return failed
