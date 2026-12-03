"""Stopping the API gateway's background tasks at shutdown."""

import asyncio


async def stop_background_task[T](task: asyncio.Future[T]) -> None:
    """Cancel ``task`` and wait until it has ended.

    The task's own cancellation is the expected end. A failure the task raised before
    it ended propagates. A cancellation of the caller propagates too: ``asyncio.wait``
    raises it, where ``await task`` inside ``except CancelledError: pass`` would take it
    for the task's own and swallow it.
    """
    task.cancel()
    await asyncio.wait({task})
    if not task.cancelled():
        task.result()


__all__ = ["stop_background_task"]
