"""A database transaction that stays open too long is reported with the code that holds
it (control_plane/long_transactions.py)."""

import asyncio
import gc
from pathlib import Path

import pytest
from sqlalchemy import text
from sqlalchemy.ext.asyncio import AsyncSession

import control_plane.long_transactions as long_transactions
from control_plane.database import end_transaction_before_waiting
from control_plane.long_transactions import (
    LONG_TRANSACTION_CODE,
    REPORT_AFTER_SECONDS,
    LongTransactionWatch,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


class Clock:
    """The watch's clock, moved by the test."""

    def __init__(self) -> None:
        self.now = 1000.0

    def __call__(self) -> float:
        return self.now


@pytest.fixture
def reports(monkeypatch) -> list[dict]:
    written: list[dict] = []

    async def record(**arguments) -> str:
        written.append(arguments)
        return f"___probe___-report-{len(written)}"

    monkeypatch.setattr(long_transactions, "record_error_report", record)
    return written


@pytest.fixture
def clock() -> Clock:
    return Clock()


@pytest.fixture
async def database(tmp_path, clock):
    engine, sessions = await create_sqlite_sessions(tmp_path / "db.sqlite")
    # The tests stand in for the control plane's code, so their directory is the one
    # whose places are named.
    watch = LongTransactionWatch(engine, code_directory=Path(__file__).parent, clock=clock)
    await watch.start()
    yield watch, sessions
    await watch.stop()
    await engine.dispose()


async def _read_a_secret(session: AsyncSession) -> None:
    await session.execute(text("SELECT :secret"), {"secret": "___probe___-value"})


async def _wait_for_another_server(reached: asyncio.Event, answered: asyncio.Event) -> None:
    reached.set()
    await answered.wait()


async def test_a_transaction_open_while_the_code_waits_is_reported_once(
    database, clock, reports
) -> None:
    watch, sessions = database
    reached, answered = asyncio.Event(), asyncio.Event()

    async def request() -> None:
        async with sessions() as session:
            await _read_a_secret(session)
            await _wait_for_another_server(reached, answered)

    task = asyncio.create_task(request())
    await reached.wait()
    clock.now += REPORT_AFTER_SECONDS - 1
    assert await watch.report_long_transactions() == []

    clock.now += 5
    assert await watch.report_long_transactions() == ["___probe___-report-1"]
    clock.now += 60
    assert await watch.report_long_transactions() == []
    answered.set()
    await task

    [report] = reports
    assert report["error"].code == LONG_TRANSACTION_CODE
    context = report["error"].context
    assert context["open_seconds"] == "64"
    assert "_read_a_secret" in context["last_statement_in"]
    assert "_wait_for_another_server" in context["waiting_in"]
    assert context["last_statement"].startswith("SELECT")
    assert "___probe___-value" not in str(report), "a statement's values never reach the report"
    # The place is part of what a repeat is matched by; its line number is not.
    assert report["operation"].endswith("_read_a_secret)")
    assert report["coalesce_across_starts"] is True


async def test_a_transaction_ended_before_the_wait_is_not_reported(
    database, clock, reports
) -> None:
    watch, sessions = database
    async with sessions() as session:
        await _read_a_secret(session)
        await end_transaction_before_waiting(session)
        clock.now += REPORT_AFTER_SECONDS * 10
        assert await watch.report_long_transactions() == []
    async with sessions() as session:
        await _read_a_secret(session)
    clock.now += REPORT_AFTER_SECONDS * 10
    assert await watch.report_long_transactions() == []
    assert reports == []


async def test_a_new_transaction_on_the_same_session_starts_its_own_time(
    database, clock, reports
) -> None:
    watch, sessions = database
    async with sessions() as session:
        await _read_a_secret(session)
        clock.now += REPORT_AFTER_SECONDS - 1
        await session.commit()
        await _read_a_secret(session)
        clock.now += REPORT_AFTER_SECONDS - 1
        assert await watch.report_long_transactions() == []
    assert reports == []


async def test_a_transaction_whose_task_has_ended_is_reported_without_a_waiting_place(
    database, clock, reports
) -> None:
    watch, sessions = database
    session = sessions()
    await asyncio.create_task(_read_a_secret(session))
    gc.collect()
    clock.now += REPORT_AFTER_SECONDS
    assert len(await watch.report_long_transactions()) == 1
    await session.close()

    context = reports[0]["error"].context
    assert "_read_a_secret" in context["last_statement_in"]
    assert "waiting_in" not in context


async def test_a_stopped_watch_follows_nothing(tmp_path, clock, reports) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "db.sqlite")
    watch = LongTransactionWatch(engine, clock=clock)
    await watch.start()
    await watch.stop()
    async with sessions() as session:
        await _read_a_secret(session)
        clock.now += REPORT_AFTER_SECONDS
        assert await watch.report_long_transactions() == []
    await engine.dispose()
    assert reports == []
