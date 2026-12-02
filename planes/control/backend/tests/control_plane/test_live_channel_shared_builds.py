"""Reads of one live channel that arrive while its build runs share that build.

Ten browsers opening a page at once, or the heartbeat and an agent's read in the
same moment, cost one build, not ten: the first read starts it, the others await
it, and everyone gets the same payload or the same failure. Nothing is kept once
the build ends, so the next read builds afresh.
"""

import asyncio

import pytest

from control_plane.live_chart_windows import LiveChartWindow, LiveChartWindowChoices
from control_plane.live_channels import SnapshotChannel

FIVE = LiveChartWindow(window_minutes=5, step_seconds=3)
FIFTEEN = LiveChartWindow(window_minutes=15, step_seconds=6)


class GatedBuilder:
    """A builder that counts its builds and finishes only when the test says so."""

    def __init__(self) -> None:
        self.builds: list[LiveChartWindow | None] = []
        self.release = asyncio.Event()
        self.started = asyncio.Event()
        self.error: Exception | None = None

    async def __call__(self, window: LiveChartWindow | None) -> dict:
        self.builds.append(window)
        self.started.set()
        await self.release.wait()
        if self.error is not None:
            raise self.error
        return {"build": len(self.builds), "window": window.window_minutes if window else None}


def chart_channel(builder: GatedBuilder) -> SnapshotChannel:
    return SnapshotChannel(
        name="___probe___chart",
        description="test",
        snapshot=builder,
        window_choices=LiveChartWindowChoices(windows=(FIVE, FIFTEEN), default_window_minutes=5),
    )


@pytest.mark.asyncio
async def test_reads_while_a_build_runs_share_it() -> None:
    builder = GatedBuilder()
    channel = chart_channel(builder)

    readers = [asyncio.create_task(channel.snapshot(FIVE)) for _ in range(10)]
    await builder.started.wait()
    builder.release.set()
    payloads = await asyncio.gather(*readers)

    assert len(builder.builds) == 1
    assert all(payload == {"build": 1, "window": 5} for payload in payloads)


@pytest.mark.asyncio
async def test_each_window_builds_on_its_own_and_the_default_is_its_window() -> None:
    builder = GatedBuilder()
    channel = chart_channel(builder)

    named_default = asyncio.create_task(channel.snapshot(FIVE))
    unnamed = asyncio.create_task(channel.snapshot(None))
    longer = asyncio.create_task(channel.snapshot(FIFTEEN))
    await builder.started.wait()
    builder.release.set()
    await asyncio.gather(named_default, unnamed, longer)

    # The read naming no window shares the default window's build; 15 minutes
    # builds on its own.
    assert sorted(window.window_minutes for window in builder.builds) == [5, 15]


@pytest.mark.asyncio
async def test_nothing_is_kept_once_the_build_ends() -> None:
    builder = GatedBuilder()
    builder.release.set()
    channel = chart_channel(builder)

    first = await channel.snapshot(FIVE)
    second = await channel.snapshot(FIVE)

    assert (first["build"], second["build"]) == (1, 2)


@pytest.mark.asyncio
async def test_a_failed_build_fails_every_reader_with_its_reason_and_the_next_read_retries() -> None:
    builder = GatedBuilder()
    builder.error = RuntimeError("VictoriaMetrics answered HTTP 503: storage is read-only")
    channel = chart_channel(builder)

    readers = [asyncio.create_task(channel.snapshot(FIVE)) for _ in range(3)]
    await builder.started.wait()
    builder.release.set()
    outcomes = await asyncio.gather(*readers, return_exceptions=True)

    assert len(builder.builds) == 1
    assert all(isinstance(outcome, RuntimeError) and "storage is read-only" in str(outcome) for outcome in outcomes)
    builder.error = None
    assert (await channel.snapshot(FIVE))["build"] == 2


@pytest.mark.asyncio
async def test_a_reader_that_leaves_does_not_cancel_the_build_the_others_await() -> None:
    builder = GatedBuilder()
    channel = chart_channel(builder)

    leaving = asyncio.create_task(channel.snapshot(FIVE))
    staying = asyncio.create_task(channel.snapshot(FIVE))
    await builder.started.wait()
    leaving.cancel()
    builder.release.set()

    assert await staying == {"build": 1, "window": 5}
    assert leaving.cancelled()
