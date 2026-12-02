"""A control-plane backend instance keeps its own lease current while its process lives.

Every inference node session this instance holds counts as connected only while the
instance's lease in ``control_plane_backend_instances`` is current
(``control_plane/inference_node_liveness.py``). A renewal that fails (the database is
full, restarting, unreachable) is retried at the next heartbeat; the loop ends only when
the instance stops. A streak of failed renewals writes one error report, with the
complete reason, and the next success ends the streak.

The heartbeat interval is set to zero, so each heartbeat runs at once, and the fake
session factory sets the registry's stop event at the renewal the test asserts on: no
test here waits for time to pass.

control_plane/control_plane_instances.py
(ControlPlaneInstanceRegistry.maintain_cp_backend_instance_lease).
"""

import asyncio
from contextlib import asynccontextmanager
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import pytest
from sqlalchemy import update
from sqlalchemy.exc import OperationalError

from control_plane import control_plane_instances
from control_plane.config import settings
from control_plane.control_plane_instances import ControlPlaneInstanceRegistry
from control_plane.models import ControlPlaneBackendInstanceRow

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

#: A failure watchdog only: a loop that never ends fails the test after this long
#: instead of hanging it. Nothing waits for it to pass.
WATCHDOG_SECONDS = 30

#: The reason PostgreSQL gave in the incident, as the driver words it.
DISK_FULL_REASON = (
    "___probe___ could not extend file \"base/16384/16420\": No space left on device"
)


def _disk_full() -> OperationalError:
    return OperationalError(
        "UPDATE control_plane_backend_instances SET lease_renewed_at=...",
        {},
        Exception(DISK_FULL_REASON),
    )


class _RenewalScript:
    """The registry's session factory, failing the renewals the script names.

    ``outcomes`` holds one entry per renewal: ``"fail"`` raises the disk-full error from
    the renewal's UPDATE, ``"ok"`` runs it against the real database. At the last entry
    the registry's stop event is set, so the loop finishes that renewal and returns.
    """

    def __init__(
        self, sessions: Any, registry: ControlPlaneInstanceRegistry, outcomes: list[str]
    ) -> None:
        self._sessions = sessions
        self._registry = registry
        self._outcomes = outcomes
        self.renewals = 0

    @asynccontextmanager
    async def __call__(self):
        outcome = self._outcomes[self.renewals]
        self.renewals += 1
        if self.renewals == len(self._outcomes):
            self._registry._stop_requested.set()
        async with self._sessions() as database_session:
            if outcome == "fail":

                async def failing_execute(*_args: Any, **_kwargs: Any) -> None:
                    raise _disk_full()

                database_session.execute = failing_execute  # type: ignore[method-assign]
            yield database_session


@pytest.fixture
async def registry(tmp_path: Path, monkeypatch: pytest.MonkeyPatch, machine_addresses_file):
    engine, sessions = await create_sqlite_sessions(tmp_path / "lease.sqlite")
    monkeypatch.setattr(settings, "control_plane_address", None)
    machine_addresses_file.write("192.0.2.50", ["192.0.2.50"])
    monkeypatch.setattr(settings, "cp_backend_instance_heartbeat_seconds", 0)
    registry = ControlPlaneInstanceRegistry(sessions)
    await registry.register_cp_backend_instance()
    yield registry, sessions
    await engine.dispose()


@pytest.fixture
def reports(monkeypatch: pytest.MonkeyPatch) -> list[dict[str, Any]]:
    written: list[dict[str, Any]] = []

    async def recording_report(**report: Any) -> str:
        written.append(report)
        return f"___probe___-report-{len(written)}"

    monkeypatch.setattr(
        "control_plane.error_reports.seed.record_error_report", recording_report
    )
    return written


async def _expire_the_lease(sessions: Any) -> datetime:
    """Let the lease run out, as it does while renewals fail; returns the moment."""
    expired_at = datetime.now(UTC) - timedelta(minutes=5)
    async with sessions() as database_session:
        await database_session.execute(
            update(ControlPlaneBackendInstanceRow)
            .where(
                ControlPlaneBackendInstanceRow.cp_backend_instance_id
                == settings.cp_backend_instance_id
            )
            .values(lease_renewed_at=expired_at, lease_expires_at=expired_at)
        )
        await database_session.commit()
    return expired_at


async def _lease_expires_at(sessions: Any) -> datetime:
    async with sessions() as database_session:
        row = await database_session.get(
            ControlPlaneBackendInstanceRow, settings.cp_backend_instance_id
        )
        assert row is not None
        expires_at = row.lease_expires_at
    return expires_at if expires_at.tzinfo else expires_at.replace(tzinfo=UTC)


async def _run(registry_under_test: ControlPlaneInstanceRegistry, sessions: Any, outcomes: list[str]) -> _RenewalScript:
    script = _RenewalScript(sessions, registry_under_test, outcomes)
    registry_under_test._database_sessions = script  # type: ignore[assignment]
    await asyncio.wait_for(
        registry_under_test.maintain_cp_backend_instance_lease(), WATCHDOG_SECONDS
    )
    registry_under_test._database_sessions = sessions
    return script


async def test_one_failed_renewal_is_retried_and_the_lease_moves_forward(
    registry, reports
) -> None:
    """The incident: one renewal fails, and the next heartbeat renews the lease again."""
    registry_under_test, sessions = registry
    await _expire_the_lease(sessions)
    before = datetime.now(UTC)

    script = await _run(registry_under_test, sessions, ["fail", "ok"])

    assert script.renewals == 2
    assert await _lease_expires_at(sessions) > before
    assert len(reports) == 1


async def test_a_streak_of_failed_renewals_writes_one_report_with_the_complete_reason(
    registry, reports
) -> None:
    registry_under_test, sessions = registry
    await _expire_the_lease(sessions)
    before = datetime.now(UTC)

    script = await _run(registry_under_test, sessions, ["fail"] * 5 + ["ok"])

    assert script.renewals == 6
    assert await _lease_expires_at(sessions) > before
    assert len(reports) == 1
    report = reports[0]
    error = report["error"]
    assert error.code == control_plane_instances.CP_BACKEND_INSTANCE_LEASE_RENEWAL_FAILED_CODE
    assert error.retryable is True
    assert DISK_FULL_REASON in error.message
    assert "OperationalError" in error.message
    assert isinstance(report["exception"], OperationalError)
    assert report["involved_object_ids"] == {
        "cp_backend_instance_id": str(settings.cp_backend_instance_id)
    }
    assert report["domain"] == "control-plane"


async def test_each_streak_writes_its_own_report(registry, reports) -> None:
    """A success ends the streak; the next failure starts a new one with a new report."""
    registry_under_test, sessions = registry

    await _run(registry_under_test, sessions, ["fail", "fail", "ok", "fail", "ok"])

    assert len(reports) == 2


async def test_no_report_while_every_renewal_succeeds(registry, reports) -> None:
    registry_under_test, sessions = registry
    before = datetime.now(UTC)

    await _run(registry_under_test, sessions, ["ok", "ok", "ok"])

    assert reports == []
    assert await _lease_expires_at(sessions) > before


INTERNAL_WORDS = ("lease", "backend instance", "management stream", "lifecycle manager")


def test_the_message_names_no_internal_component_and_keeps_the_reason() -> None:
    """The control plane's own words speak operator language; the database's reason is
    kept whole beside them, whatever it says."""
    reason = RuntimeError("___probe___ connection refused")
    message = control_plane_instances.lease_renewal_failure_message(reason)
    assert "(RuntimeError): ___probe___ connection refused" in message
    own_words = message.replace(str(reason), "").lower()
    for word in INTERNAL_WORDS:
        assert word not in own_words, (word, message)
    assert "shows disconnected" in own_words
    assert "free disk space" in own_words
    assert len(message) < 1000


async def test_a_row_that_accepts_no_renewal_is_reported_in_operator_words(
    registry, reports
) -> None:
    registry_under_test, sessions = registry
    async with sessions() as database_session:
        await database_session.execute(
            update(ControlPlaneBackendInstanceRow)
            .where(
                ControlPlaneBackendInstanceRow.cp_backend_instance_id
                == settings.cp_backend_instance_id
            )
            .values(process_ended_at=datetime.now(UTC))
        )
        await database_session.commit()

    await _run(registry_under_test, sessions, ["ok", "ok"])

    message = reports[0]["error"].message.lower()
    for word in INTERNAL_WORDS:
        assert word not in message, (word, message)
    assert "restart the control plane" in message


async def test_a_renewal_that_changes_no_row_is_a_failure(registry, reports) -> None:
    """A row that no longer accepts renewals (ended, or gone) leaves every node session
    of this instance disconnected: that is reported, never taken for a renewal."""
    registry_under_test, sessions = registry
    async with sessions() as database_session:
        await database_session.execute(
            update(ControlPlaneBackendInstanceRow)
            .where(
                ControlPlaneBackendInstanceRow.cp_backend_instance_id
                == settings.cp_backend_instance_id
            )
            .values(process_ended_at=datetime.now(UTC))
        )
        await database_session.commit()

    await _run(registry_under_test, sessions, ["ok", "ok"])

    assert len(reports) == 1
    assert str(settings.cp_backend_instance_id) in reports[0]["error"].message


async def test_stop_ends_the_loop_while_it_waits(registry, reports) -> None:
    """Shutdown sets the stop event; the loop returns at once and renews nothing more."""
    registry_under_test, sessions = registry
    registry_under_test._stop_requested.set()
    script = _RenewalScript(sessions, registry_under_test, [])
    registry_under_test._database_sessions = script  # type: ignore[assignment]

    await asyncio.wait_for(
        registry_under_test.maintain_cp_backend_instance_lease(), WATCHDOG_SECONDS
    )

    assert script.renewals == 0
    assert reports == []


async def test_stop_ends_the_loop_during_a_failing_streak(registry, reports) -> None:
    """A loop that is retrying failed renewals still ends at shutdown."""
    registry_under_test, sessions = registry

    script = await _run(registry_under_test, sessions, ["fail", "fail", "fail"])

    assert script.renewals == 3
    assert len(reports) == 1


async def test_cancellation_during_a_renewal_ends_the_loop(registry, reports) -> None:
    """The lifespan cancels the task at shutdown; a cancellation that lands while a
    renewal is in flight ends the loop and is never taken for a failed renewal."""
    registry_under_test, _sessions = registry
    renewal_entered = asyncio.Event()

    @asynccontextmanager
    async def renewal_held_open():
        renewal_entered.set()
        await asyncio.Event().wait()  # held until the task is cancelled
        yield None  # pragma: no cover - never reached

    registry_under_test._database_sessions = renewal_held_open  # type: ignore[assignment]
    task = asyncio.create_task(registry_under_test.maintain_cp_backend_instance_lease())
    await asyncio.wait_for(renewal_entered.wait(), WATCHDOG_SECONDS)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await asyncio.wait_for(task, WATCHDOG_SECONDS)
    assert reports == []


async def test_the_instance_records_the_architecture_it_runs_on(registry) -> None:
    _, sessions = registry
    async with sessions() as session:
        row = await session.get(ControlPlaneBackendInstanceRow, settings.cp_backend_instance_id)
    assert row is not None
    assert row.architecture == control_plane_instances.process_architecture()


@pytest.mark.parametrize(
    ("machine", "expected"),
    [("x86_64", "amd64"), ("aarch64", "arm64"), ("AMD64", "amd64"), ("riscv64", "riscv64"), ("", None)],
)
def test_the_architecture_is_spelled_as_the_release_targets_spell_it(
    monkeypatch: pytest.MonkeyPatch, machine: str, expected: str | None
) -> None:
    monkeypatch.setattr(control_plane_instances.platform, "machine", lambda: machine)
    assert control_plane_instances.process_architecture() == expected
