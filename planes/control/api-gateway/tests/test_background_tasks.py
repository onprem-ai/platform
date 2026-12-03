"""Stopping a background task at shutdown: its own cancellation is the expected end, its
failure and a cancellation of the caller are not swallowed."""

import asyncio

import pytest

from api_gateway.background_tasks import stop_background_task


async def test_a_running_task_is_cancelled_and_awaited() -> None:
    started = asyncio.Event()

    async def forever() -> None:
        started.set()
        await asyncio.Event().wait()

    task = asyncio.create_task(forever())
    await started.wait()

    await stop_background_task(task)

    assert task.cancelled()


async def test_a_failure_the_task_raised_propagates() -> None:
    async def fails() -> None:
        raise RuntimeError("the refresh failed: database unreachable")

    task = asyncio.create_task(fails())
    await asyncio.wait({task})

    with pytest.raises(RuntimeError, match="database unreachable"):
        await stop_background_task(task)


async def test_a_cancellation_of_the_caller_is_not_swallowed() -> None:
    """The task ignores its cancellation for a while (a slow cleanup); the caller is
    cancelled meanwhile and must end cancelled, not carry on with its shutdown."""
    cleanup_started = asyncio.Event()
    release = asyncio.Event()

    async def slow_cleanup() -> None:
        try:
            await asyncio.Event().wait()
        finally:
            cleanup_started.set()
            await release.wait()

    task = asyncio.create_task(slow_cleanup())
    await asyncio.sleep(0)
    carried_on = False

    async def shutdown() -> None:
        nonlocal carried_on
        await stop_background_task(task)
        carried_on = True

    caller = asyncio.create_task(shutdown())
    await cleanup_started.wait()
    caller.cancel()

    with pytest.raises(asyncio.CancelledError):
        await caller
    assert not carried_on
    release.set()
    await asyncio.wait({task})
