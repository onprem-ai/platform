"""Stage 1: small, bounded, guarded (docs/architecture/error-reports.md, "Capture in two stages").

The seed's job is to hold on to what only this process knows -- the trace with its locals,
the rings, the request -- before anything else can lose it, and to be incapable of making
the failure worse.
"""

import asyncio
import gc
import json
import os
import stat
import sys
import tempfile
import uuid
import weakref
from pathlib import Path

import pytest

from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import PackageLocation, PackageState, RequestCapture
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports import seed as seed_module
from control_plane.error_reports.seed import (
    LOCAL_REPR_MAXIMUM_CHARACTERS,
    STACK_TRACE_MAXIMUM_BYTES,
    STACK_TRACE_TRUNCATION_MARKER,
    configure_error_reports,
    drain_seed_tasks,
    record_error_report,
    render_stack_frames,
)
from control_plane.error_reports.scratch import scratch_directory_for
from control_plane.error_reports.store import get_error_report, get_error_report_record
from control_plane.package_store import MemoryPackageStore

from control_plane.permissions import Role
from tests.control_plane.accounts import store_account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

LICENSE_KEY = "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"
OPERATOR_USER_ID = uuid.UUID("1b9d4f2a-0000-0000-0000-000000000001")


class _ReprRaises:
    def __repr__(self) -> str:
        raise ValueError("this repr is broken")


def _boom(secret_local: str, broken_local: object) -> None:
    raise RuntimeError("deploy failed: FOREIGN KEY constraint failed")


def _raised() -> BaseException:
    try:
        _boom(f"license {LICENSE_KEY}", _ReprRaises())
    except RuntimeError as exc:
        return exc
    raise AssertionError("expected _boom to raise")


SECRET_LOCAL_VALUES = {
    "password": "pw-9f3a2b",
    "api_key": "ak-4c7e11",
    "authorization": "Basic ZGVtbzpkZW1v",
}


def _raised_holding_secret_named_locals() -> BaseException:
    """A frame whose locals are short values under names that name a secret."""
    password = SECRET_LOCAL_VALUES["password"]  # noqa: F841 -- the point of the test
    api_key = SECRET_LOCAL_VALUES["api_key"]  # noqa: F841 -- the point of the test
    authorization = SECRET_LOCAL_VALUES["authorization"]  # noqa: F841 -- ditto
    inference_node_id = "gpu-1-2f4c"  # noqa: F841 -- not a secret, must survive
    try:
        raise RuntimeError("boom with secret-named locals")
    except RuntimeError as exc:
        return exc


class _WatchableFailure(RuntimeError):
    """A failure a test can hold a weak reference to; a builtin one cannot be watched."""


def _raised_watchable() -> BaseException:
    padding = "x" * 4096  # noqa: F841 -- a frame worth not holding on to
    try:
        raise _WatchableFailure("boom, and then held on to for a minute")
    except _WatchableFailure as exc:
        return exc


def _rejected_by_the_standard_library() -> BaseException:
    """A failure whose innermost frames are in ``json``, not in ours."""
    try:
        json.loads("{not json at all}")
    except ValueError as exc:
        return exc
    raise AssertionError("expected json.loads to raise")


def _request_capture(body: str) -> RequestCapture:
    return RequestCapture(
        method="POST",
        path_template="/api/v1/inference-services/deploy",
        path="/api/v1/inference-services/deploy",
        query={},
        headers={"content-type": "application/json"},
        body=body,
        body_truncated=False,
    )


@pytest.fixture
async def seeded(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    """A configured writer, and the temporary directory its scratch lands in.

    The scratch root is its own directory rather than ``tmp_path`` itself, so a test that
    lists it sees the packages this seed wrote and not the database beside them.
    """
    scratch_root = tmp_path / "scratch"
    scratch_root.mkdir()
    monkeypatch.setattr(tempfile, "tempdir", str(scratch_root))
    engine, sessions = await create_sqlite_sessions(tmp_path / "seed.sqlite")
    async with sessions() as session:
        await store_account(session, "operator", Role.ADMINISTRATOR, user_id=OPERATOR_USER_ID)
        await session.commit()
    spawned: list[str] = []

    async def _spawn(error_report_id: str) -> None:
        spawned.append(error_report_id)

    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_spawn,
    )
    yield sessions, scratch_root, spawned
    configure_error_reports()
    await engine.dispose()


def _fields(**overrides) -> dict:
    fields = {
        "domain": "inference-services",
        "operation": "POST /api/v1/inference-services/deploy",
        "error": ErrorDetailView(
            code="unexpected-exception",
            message="deploy failed: FOREIGN KEY constraint failed",
            retryable=False,
            context={},
        ),
        "exception": _raised(),
        "involved_object_ids": {"deploy_profile_path": "rtx6k/model-a"},
        "request_capture": _request_capture(
            json.dumps({"deploy_profile_path": "rtx6k/model-a", "password": "hunter2"})
        ),
        # The caller knows who is signed in, not what they are called: stage 1 resolves
        # the name with its own session (ruling 3), so the session cookie is untouched.
        "authenticated_user_id": str(OPERATOR_USER_ID),
        "client_ip": "10.0.0.4",
    }
    fields.update(overrides)
    return fields


async def _record(**overrides) -> str:
    error_report_id = await record_error_report(**_fields(**overrides))
    # The seed runs as a background task; wait for it before asserting what it wrote.
    await drain_seed_tasks()
    return error_report_id


@pytest.mark.asyncio
async def test_the_seed_writes_its_files_inserts_pending_and_asks_for_stage_two(
    seeded,
) -> None:
    sessions, scratch_root, spawned = seeded
    error_report_id = await _record()
    assert uuid.UUID(error_report_id).version == 7

    scratch_directory = scratch_directory_for(error_report_id)
    written = {path.name for path in scratch_directory.iterdir()}
    assert written == {
        "manifest.json",
        "stack_trace.txt",
        "log_tail.txt",
        "metrics_history.prom",
        "request.json",
        "timeline.json",
    }

    manifest = json.loads((scratch_directory / "manifest.json").read_text(encoding="utf-8"))
    assert manifest["errorReportId"] == error_report_id
    assert manifest["plane"] == "ERROR_REPORT_PLANE_CONTROL_PLANE"
    assert manifest["involvedObjectIds"] == {"deploy_profile_path": "rtx6k/model-a"}

    request = json.loads((scratch_directory / "request.json").read_text(encoding="utf-8"))
    assert request["body"] is not None
    assert "hunter2" not in request["body"]  # redacted before it was written

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.PENDING
    async with sessions() as session:
        record = await get_error_report_record(session, error_report_id)
    # A package the control plane collects lives in object storage, and the index on the
    # row is the only thing that says which files are in it.
    assert record.package_location is PackageLocation.CONTROL_PLANE
    assert "stack_trace.txt" in [package_file.path for package_file in record.package_files]
    # Written through the one helper that applies the mode: the temporary directory is
    # shared, and a stack trace with every local in it is nobody else's to read.
    assert stat.S_IMODE(scratch_directory.stat().st_mode) == 0o700
    assert all(
        stat.S_IMODE(path.stat().st_mode) == 0o600
        for path in scratch_directory.iterdir()
    ), sorted((path.name, oct(path.stat().st_mode)) for path in scratch_directory.iterdir())
    # Stage 1 turned the session's user id into the name an operator recognises.
    assert stored.username == "operator"
    assert stored.source_function == "_boom"
    assert stored.source_file.endswith("test_error_report_seed.py")
    assert spawned == [error_report_id]


@pytest.mark.asyncio
async def test_locals_are_expanded_guarded_capped_and_redacted(seeded) -> None:
    _sessions, scratch_root, _spawned = seeded
    error_report_id = await _record()
    trace = (scratch_directory_for(error_report_id) / "stack_trace.txt").read_text(
        encoding="utf-8"
    )

    assert "RuntimeError: deploy failed: FOREIGN KEY constraint failed" in trace
    assert "secret_local" in trace
    assert LICENSE_KEY not in trace  # every local goes through the redactor
    # A local whose repr raises costs that local, not the trace.
    assert "<repr failed: ValueError: this repr is broken>" in trace
    assert len(trace.encode("utf-8")) <= STACK_TRACE_MAXIMUM_BYTES

    frames_only = render_stack_frames(_raised())
    assert "secret_local" not in frames_only  # the response never carries locals
    assert "RuntimeError" in frames_only


@pytest.mark.asyncio
async def test_a_local_whose_name_names_a_secret_is_replaced_whatever_its_value(
    seeded,
) -> None:
    """A password is short and looks like nothing; only its name gives it away."""
    _sessions, scratch_root, _spawned = seeded
    error_report_id = await _record(exception=_raised_holding_secret_named_locals())
    trace = (scratch_directory_for(error_report_id) / "stack_trace.txt").read_text(
        encoding="utf-8"
    )

    for value in SECRET_LOCAL_VALUES.values():
        assert value not in trace
    assert "password = [REDACTED]" in trace
    assert "api_key = [REDACTED]" in trace
    assert "authorization = [REDACTED]" in trace
    # The name is kept -- an operator must see that the frame held one -- and every local
    # whose name names nothing secret keeps its value.
    assert "inference_node_id = 'gpu-1-2f4c'" in trace


@pytest.mark.asyncio
async def test_the_trace_says_what_failed_on_its_first_line(seeded) -> None:
    """The one line that must survive truncation is the one that names the failure."""
    _sessions, scratch_root, _spawned = seeded
    error_report_id = await _record()
    trace = (scratch_directory_for(error_report_id) / "stack_trace.txt").read_text(
        encoding="utf-8"
    )
    assert trace.splitlines()[0] == (
        "RuntimeError: deploy failed: FOREIGN KEY constraint failed"
    )


@pytest.mark.asyncio
async def test_a_long_local_is_capped(seeded) -> None:
    _sessions, scratch_root, _spawned = seeded

    def _long_local() -> BaseException:
        very_long_value = "x" * 10_000  # noqa: F841 -- it is the point of the test
        try:
            raise RuntimeError("boom")
        except RuntimeError as exc:
            return exc

    error_report_id = await _record(exception=_long_local())
    trace = (scratch_directory_for(error_report_id) / "stack_trace.txt").read_text(
        encoding="utf-8"
    )
    assert "x" * LOCAL_REPR_MAXIMUM_CHARACTERS in trace
    assert "x" * (LOCAL_REPR_MAXIMUM_CHARACTERS + 20) not in trace
    assert "truncated" in trace


@pytest.mark.asyncio
async def test_the_same_failure_within_sixty_seconds_coalesces(seeded) -> None:
    sessions, scratch_root, spawned = seeded
    first = await _record()
    second = await _record()
    assert second == first  # the response carries the existing id
    assert spawned == [first]  # no second package
    assert list(scratch_root.iterdir()) == [scratch_directory_for(first)]
    async with sessions() as session:
        stored = await get_error_report(session, first)
    assert stored.occurrence_count == 2


@pytest.mark.asyncio
async def test_a_seed_that_cannot_write_logs_the_reason_and_never_raises(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    import logging

    if os.geteuid() == 0:
        pytest.skip("root ignores directory permissions, so there would be no failure to log")
    engine, sessions = await create_sqlite_sessions(tmp_path / "unwritable.sqlite")
    unwritable = tmp_path / "read-only"
    unwritable.mkdir()
    unwritable.chmod(0o500)
    monkeypatch.setattr(tempfile, "tempdir", str(unwritable))
    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=None,
    )
    try:
        with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
            error_report_id = await _record()
        assert uuid.UUID(error_report_id).version == 7  # the caller still got its id
        logged = " ".join(record.getMessage() for record in caplog.records)
        assert error_report_id in logged
        # The complete reason, not "could not write package".
        assert "PermissionError" in logged
        assert "Permission denied" in logged
    finally:
        unwritable.chmod(0o700)
        configure_error_reports()
        await engine.dispose()


@pytest.mark.asyncio
async def test_recording_without_configuration_still_returns_an_id(
    caplog: pytest.LogCaptureFixture,
) -> None:
    import logging

    configure_error_reports()
    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        error_report_id = await _record()
    assert uuid.UUID(error_report_id).version == 7
    assert "not configured" in " ".join(record.getMessage() for record in caplog.records)


_SEED_FILE_NAMES = {
    "manifest.json",
    "stack_trace.txt",
    "log_tail.txt",
    "metrics_history.prom",
    "request.json",
    "timeline.json",
}


@pytest.mark.asyncio
async def test_one_file_that_cannot_be_rendered_costs_that_file_and_nothing_else(
    seeded, monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    """Spec 7.2a: every step is guarded and the capture continues with the rest."""
    import logging

    _sessions, scratch_root, _spawned = seeded

    def _cannot_render(_samples) -> str:
        raise RuntimeError("the metrics renderer is broken")

    monkeypatch.setattr(seed_module, "render_prometheus_text", _cannot_render)
    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        error_report_id = await _record()

    scratch_directory = scratch_directory_for(error_report_id)
    written = {path.name for path in scratch_directory.iterdir()}
    assert written == _SEED_FILE_NAMES - {"metrics_history.prom"}
    logged = " ".join(record.getMessage() for record in caplog.records)
    assert "the metrics renderer is broken" in logged  # the complete reason, not a class name
    assert "stage 1" in logged

    # The manifest lists what is on disk, so an operator reading it is never sent to a
    # file the capture could not write.
    manifest = json.loads((scratch_directory / "manifest.json").read_text(encoding="utf-8"))
    listed = {package_file["path"] for package_file in manifest["packageFiles"]}
    assert listed == written - {"manifest.json"}


@pytest.mark.asyncio
async def test_a_body_the_redactor_cannot_walk_still_leaves_the_other_files(seeded) -> None:
    """A 5000-deep JSON body exhausts the redactor's recursion; the capture continues."""
    _sessions, scratch_root, _spawned = seeded
    nested_body = "[" * 5000 + "]" * 5000
    error_report_id = await _record(request_capture=_request_capture(nested_body))

    scratch_directory = scratch_directory_for(error_report_id)
    written = {path.name for path in scratch_directory.iterdir()}
    assert written == _SEED_FILE_NAMES
    request = json.loads((scratch_directory / "request.json").read_text(encoding="utf-8"))
    # The structured walk failed, so the body was kept as redacted text rather than lost.
    assert request["body"].startswith("[[[")


@pytest.mark.asyncio
async def test_the_innermost_frame_is_ours_and_never_the_standard_library(seeded) -> None:
    sessions, _scratch_root, _spawned = seeded
    error_report_id = await _record(exception=_rejected_by_the_standard_library())
    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    # json/decoder.py raised it; the frame an operator can act on is ours.
    assert stored.source_function == "_rejected_by_the_standard_library"
    assert stored.source_file == "tests/control_plane/test_error_report_seed.py"


@pytest.mark.asyncio
async def test_a_stack_trace_over_the_cap_stops_at_one_mebibyte(seeded) -> None:
    _sessions, scratch_root, _spawned = seeded

    def _deep(depth: int) -> None:
        filler_one = "y" * LOCAL_REPR_MAXIMUM_CHARACTERS  # noqa: F841 -- bulk, on purpose
        filler_two = "z" * LOCAL_REPR_MAXIMUM_CHARACTERS  # noqa: F841 -- bulk, on purpose
        filler_three = "w" * LOCAL_REPR_MAXIMUM_CHARACTERS  # noqa: F841 -- bulk, on purpose
        if depth == 0:
            raise RuntimeError("the innermost frame of a very deep failure")
        _deep(depth - 1)

    previous_limit = sys.getrecursionlimit()
    sys.setrecursionlimit(4000)
    try:
        try:
            _deep(1500)
        except RuntimeError as exc:
            deep_exception: BaseException = exc
    finally:
        sys.setrecursionlimit(previous_limit)

    error_report_id = await _record(exception=deep_exception)
    stack_trace_path = scratch_directory_for(error_report_id) / "stack_trace.txt"
    assert stack_trace_path.stat().st_size <= STACK_TRACE_MAXIMUM_BYTES
    assert STACK_TRACE_TRUNCATION_MARKER in stack_trace_path.read_text(encoding="utf-8")


@pytest.mark.asyncio
async def test_the_seed_lets_go_of_the_failure_before_the_collector_starts(
    tmp_path: Path,
) -> None:
    """Spec 7.2a: what stage 1 holds is large, and stage 2 takes a minute.

    The failure carries its traceback, and every frame of it carries every local; the
    captured request carries up to a mebibyte of body. Waiting for the collector while
    holding all of that would keep it alive for as long as the child runs, for every
    failure in flight.
    """
    engine, sessions = await create_sqlite_sessions(tmp_path / "release.sqlite")
    collector_may_finish = asyncio.Event()
    spawned: list[str] = []

    async def _spawn(error_report_id: str) -> None:
        spawned.append(error_report_id)
        await collector_may_finish.wait()

    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_spawn,
    )
    try:
        failure = _raised_watchable()
        weak_failure = weakref.ref(failure)
        await record_error_report(
            domain="inference-services",
            operation="POST /api/v1/inference-services/deploy",
            error=ErrorDetailView(
                code="unexpected-exception", message="boom", retryable=False, context={}
            ),
            exception=failure,
            involved_object_ids={},
            request_capture=_request_capture("{}"),
            authenticated_user_id=None,
            client_ip=None,
        )
        del failure
        for _ in range(500):
            if spawned:
                break
            await asyncio.sleep(0.01)
        assert spawned, "the collector was never asked for"

        # The collector has not finished, and the failure is already gone.
        gc.collect()
        assert weak_failure() is None
    finally:
        collector_may_finish.set()
        await drain_seed_tasks()
        configure_error_reports()
        await engine.dispose()


@pytest.mark.asyncio
async def test_more_queued_collectors_than_the_bound_are_refused_with_a_reason(
    seeded, monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    """A burst of failures must not queue an unbounded number of children."""
    import logging

    sessions, _scratch_root, spawned = seeded
    monkeypatch.setattr(seed_module, "MAXIMUM_QUEUED_COLLECTOR_SPAWNS", 1)
    collector_may_finish = asyncio.Event()

    async def _spawn(error_report_id: str) -> None:
        spawned.append(error_report_id)
        await collector_may_finish.wait()

    monkeypatch.setattr(seed_module, "_collector_spawner", _spawn)
    try:
        with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
            # Not through _record: it waits for the collectors, and this one is holding
            # its slot on purpose.
            queued = await record_error_report(
                **_fields(operation="POST /api/v1/testing/first")
            )
            # Wait for the first to take the one slot: two seeds run concurrently, and
            # which of them asks first is otherwise a race.
            for _ in range(500):
                if spawned:
                    break
                await asyncio.sleep(0.01)
            refused = await record_error_report(
                **_fields(operation="POST /api/v1/testing/second")
            )
            stored = None
            for _ in range(500):
                async with sessions() as session:
                    stored = await get_error_report(session, refused)
                if stored is not None and stored.package_state is not PackageState.PENDING:
                    break
                await asyncio.sleep(0.01)
        assert spawned == [queued]
        assert stored.package_state == PackageState.PARTIAL
        assert "were already waiting to start" in stored.package_state_reason
        assert refused in " ".join(record.getMessage() for record in caplog.records)
    finally:
        collector_may_finish.set()
        await drain_seed_tasks()


@pytest.mark.asyncio
async def test_a_repeat_of_an_evicted_report_gets_its_own_row(seeded) -> None:
    """Coalescing into an evicted report would leave the operator no package at all."""
    from control_plane.error_reports.store import mark_evicted

    sessions, scratch_root, _spawned = seeded
    first = await _record()
    async with sessions() as session:
        await mark_evicted(session, first, reason="Deleted to stay under the cap")
        await session.commit()

    second = await _record()
    assert second != first
    assert scratch_directory_for(second).is_dir()
    async with sessions() as session:
        evicted = await get_error_report(session, first)
    assert evicted.occurrence_count == 1


@pytest.mark.asyncio
async def test_a_coalesced_repeat_is_counted_after_the_response(seeded) -> None:
    """The response path does one SELECT; the count moves in the background task."""
    sessions, _scratch_root, _spawned = seeded
    first = await record_error_report(**_fields())
    await drain_seed_tasks()

    second = await record_error_report(**_fields())
    assert second == first
    async with sessions() as session:
        before_the_task_ran = await get_error_report(session, first)
    assert before_the_task_ran.occurrence_count == 1

    await drain_seed_tasks()
    async with sessions() as session:
        counted = await get_error_report(session, first)
    assert counted.occurrence_count == 2
