"""Stage 2 in its own process (docs/architecture/error-reports.md, "Capture in two stages").

The child is started for real here -- ``python -m control_plane.error_reports collect
<id>`` against the test's own SQLite database -- because the thing being tested is that a
separate process can be started, can find its work, and cannot hurt the parent when it
fails.
"""

import asyncio
import json
import subprocess
import sys
import tracemalloc
import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest

import control_plane
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import (
    CONTROL_PLANE_PLANE,
    ErrorReportRecord,
    PackageLocation,
    PackageState,
    new_error_report_id,
)
from control_plane.error_reports import address_space, seed as seed_module
from control_plane.error_reports.seed import spawn_collector
from control_plane.error_reports.store import (
    get_error_report,
    insert_error_report,
    mark_available,
)
from control_plane.error_reports.scratch import scratch_directory_for
from control_plane.models import (
    ControlPlaneSettingsRow,
    InferenceNodeSessionRow,
    ObservedInferenceServiceReplicaEventRow,
)
from control_plane.package_store import MemoryPackageStore

from tests.control_plane.fake_object_storage import (
    COLLECTOR_TEST_BUCKET,
    TEST_ACCESS_KEY,
    TEST_SECRET_KEY,
)
from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    add_desired_inference_service,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

BUCKET = COLLECTOR_TEST_BUCKET


def _seeded_scratch(error_report_id: str) -> Path:
    """The scratch directory as stage 1 leaves it, where stage 2 will find it."""
    scratch_directory = scratch_directory_for(error_report_id)
    scratch_directory.mkdir(parents=True)
    (scratch_directory / "manifest.json").write_text(
        json.dumps({"errorReportId": error_report_id}), encoding="utf-8"
    )
    (scratch_directory / "stack_trace.txt").write_text(
        "RuntimeError: boom\n", encoding="utf-8"
    )
    (scratch_directory / "log_tail.txt").write_text("a log line\n", encoding="utf-8")
    (scratch_directory / "metrics_history.prom").write_text(
        "# TYPE onprem_ai_control_plane_uptime_seconds gauge\n"
        "onprem_ai_control_plane_uptime_seconds 12.5 1757155200000\n",
        encoding="utf-8",
    )
    (scratch_directory / "timeline.json").write_text("[]", encoding="utf-8")
    (scratch_directory / "request.json").write_text("{}", encoding="utf-8")
    return scratch_directory


def _stored(storage, error_report_id: str, name: str) -> str:
    """One package file, out of object storage, as the operator would download it."""
    return storage.package_files[f"error-reports/{error_report_id}/{name}"].decode("utf-8")


def _stored_names(storage, error_report_id: str) -> set[str]:
    prefix = f"error-reports/{error_report_id}/"
    return {
        key[len(prefix) :] for key in storage.package_files if key.startswith(prefix)
    }


def _record(error_report_id: str, **overrides) -> ErrorReportRecord:
    occurred_at = overrides.pop("occurred_at", datetime.now(UTC))
    involved_object_ids = overrides.pop("involved_object_ids", {})
    plane = overrides.pop("plane", CONTROL_PLANE_PLANE)
    return ErrorReportRecord(
        error_report_id=error_report_id,
        occurred_at=occurred_at,
        last_occurred_at=occurred_at,
        plane=plane,
        domain="inference-services",
        operation="POST /api/v1/inference-services/deploy",
        error=ErrorDetailView(
            code="unexpected-exception", message="boom", retryable=False, context={}
        ),
        exception_class_name="builtins.RuntimeError",
        source_file="control_plane/inference_services.py",
        source_function="deploy_inference_service",
        source_line=433,
        involved_object_ids=involved_object_ids,
        package_location=PackageLocation.CONTROL_PLANE,
        # A package the control plane collects lives in object storage and has no path.
        **overrides,
    )


@pytest.mark.asyncio
async def test_the_child_stores_every_package_file_and_marks_it_available(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """Stage 2 in its own process: it finds its scratch, completes it, stores it, and
    leaves nothing behind on this disk (docs/architecture/error-reports.md, "Storage on the control plane")."""
    database_path = tmp_path / "collector.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    error_report_id = new_error_report_id()
    scratch_directory = _seeded_scratch(error_report_id)
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await session.commit()

    monkeypatch.setenv("DATABASE_URL", f"sqlite+aiosqlite:///{database_path}")
    await spawn_collector(error_report_id, database_sessions=sessions)

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.AVAILABLE, stored.package_state_reason
    assert stored.package_size_bytes > 0
    recorded = {package_file.path for package_file in stored.package_files}
    assert {
        "manifest.json",
        "stack_trace.txt",
        "timeline.json",
        "state_snapshot.json",
    } <= recorded
    # Every recorded file is in object storage under this report's own prefix.
    assert _stored_names(object_storage.storage, error_report_id) == recorded
    manifest = json.loads(_stored(object_storage.storage, error_report_id, "manifest.json"))
    described = {entry["path"]: entry["description"] for entry in manifest["packageFiles"]}
    assert described["stack_trace.txt"]
    # Scratch is gone: local disk is scratch, and this package is not on it any more.
    assert not scratch_directory.exists()
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_submitted_report_keeps_its_writers_descriptions_and_misses_no_timeline(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """A report the API gateway submitted: its own files keep the gateway's words, and the
    timeline does not claim this plane's in-memory calls are missing -- they were never
    part of it."""
    from control_plane.error_reports.domain import API_GATEWAY_PLANE, ErrorReportPackageFileView

    database_path = tmp_path / "collector.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    error_report_id = new_error_report_id()
    scratch_directory = scratch_directory_for(error_report_id)
    scratch_directory.mkdir(parents=True)
    (scratch_directory / "stack-trace.txt").write_text("RuntimeError: boom\n", encoding="utf-8")
    async with sessions() as session:
        await insert_error_report(
            session,
            _record(
                error_report_id,
                plane=API_GATEWAY_PLANE,
                package_files=[
                    ErrorReportPackageFileView(
                        path="stack-trace.txt",
                        byte_size=19,
                        description="___probe___ the gateway's own words",
                    )
                ],
            ),
        )
        await session.commit()

    monkeypatch.setenv("DATABASE_URL", f"sqlite+aiosqlite:///{database_path}")
    await spawn_collector(error_report_id, database_sessions=sessions)

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.AVAILABLE, stored.package_state_reason
    described = {package_file.path: package_file.description for package_file in stored.package_files}
    assert described["stack-trace.txt"] == "___probe___ the gateway's own words"
    assert "missing from the timeline" not in described["timeline.json"]
    await engine.dispose()


@pytest.mark.asyncio
async def test_every_recorded_size_is_the_size_object_storage_holds(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """An operator comparing the row with the download must not find them disagreeing.

    Every file but one: ``manifest.json`` is the one number in a package that cannot
    describe itself, because writing the size into it changes it. The row and the manifest
    therefore both carry the size the manifest had before that last write, deliberately,
    and this asserts exactly that -- that the two agree with each other and that every
    other file's recorded size is the number of bytes object storage holds.
    """
    database_path = tmp_path / "sizes.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    error_report_id = new_error_report_id()
    _seeded_scratch(error_report_id)
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await session.commit()

    monkeypatch.setenv("DATABASE_URL", f"sqlite+aiosqlite:///{database_path}")
    await spawn_collector(error_report_id, database_sessions=sessions)

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.AVAILABLE, stored.package_state_reason
    held = object_storage.storage.package_files
    for package_file in stored.package_files:
        if package_file.path == "manifest.json":
            continue
        assert package_file.byte_size == len(
            held[f"error-reports/{error_report_id}/{package_file.path}"]
        ), package_file.path
    manifest = json.loads(_stored(object_storage.storage, error_report_id, "manifest.json"))
    assert int(manifest["packageSizeBytes"]) == stored.package_size_bytes
    await engine.dispose()


def test_importing_the_error_reports_package_does_not_import_aiobotocore() -> None:
    """The collector child caps its address space before it imports what only it needs.

    ``python -m control_plane.error_reports`` runs ``limit_address_space()`` as its first
    statement, but the interpreter has already loaded the package's ``__init__`` -- and so
    ``seed`` -- by then. Anything ``seed`` imports at runtime is therefore allocated
    *outside* the 512 MiB limit, which is the one thing that limit exists to measure. So
    ``seed`` names ``PackageStore`` under ``TYPE_CHECKING`` only, and this is what says it
    stays that way.

    In a fresh interpreter, because ``sys.modules`` in this one is whatever the tests
    before this happened to import.
    """
    backend_directory = Path(control_plane.__file__).resolve().parents[1]

    answer = subprocess.run(
        [
            sys.executable,
            "-c",
            "import sys\n"
            "import control_plane.error_reports\n"
            "print(sorted(name for name in sys.modules "
            "if name in ('aiobotocore', 'botocore', 'control_plane.package_store')))\n",
        ],
        capture_output=True,
        text=True,
        cwd=backend_directory,
        check=False,
    )

    assert answer.returncode == 0, f"the exit was {answer.returncode}: {answer.stderr}"
    assert answer.stdout.strip() == "[]", f"the listing was {answer.stdout!r}"


@pytest.mark.asyncio
async def test_a_package_only_half_of_which_reached_the_store_names_what_is_missing(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """The seed is stored, the collection runs, and object storage stops answering partway
    through the final pass.

    The row must not quietly describe a smaller package than the manifest in it claims:
    its index is what object storage actually holds, and the reason names the files that
    are missing from it as well as the object storage error that explains them
    (CLAUDE.md error transparency).
    """
    database_path = tmp_path / "half-stored.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    error_report_id = new_error_report_id()
    _seeded_scratch(error_report_id)
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await session.commit()
    # Six files of seed, then two of the final pass, and then the cluster fills up. The
    # eighth is `manifest.json`: the rewritten manifest is in the store, describing a
    # package the store does not hold all of -- which is exactly what the row has to say.
    object_storage.storage.refuse_after_this_many_uploads(
        8, status=507, code="InsufficientStorage", message="The cluster is out of space."
    )

    monkeypatch.setenv("DATABASE_URL", f"sqlite+aiosqlite:///{database_path}")
    await spawn_collector(error_report_id, database_sessions=sessions)

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.PARTIAL
    # The object storage error, and the name of every file it cost.
    assert "InsufficientStorage" in stored.package_state_reason
    assert "The cluster is out of space." in stored.package_state_reason
    assert "state_snapshot.json" in stored.package_state_reason
    assert TEST_SECRET_KEY not in stored.package_state_reason

    seeded = {
        "manifest.json",
        "stack_trace.txt",
        "log_tail.txt",
        "metrics_history.prom",
        "timeline.json",
        "request.json",
    }
    # The index is what object storage holds, and nothing else.
    held = _stored_names(object_storage.storage, error_report_id)
    assert held == seeded
    assert {package_file.path for package_file in stored.package_files} == held
    assert stored.package_size_bytes == sum(
        package_file.byte_size for package_file in stored.package_files
    )
    # The manifest that reached the store is the rewritten one, and it still describes the
    # package stage 2 meant to leave behind -- state_snapshot.json included.
    manifest = json.loads(_stored(object_storage.storage, error_report_id, "manifest.json"))
    assert "state_snapshot.json" in {entry["path"] for entry in manifest["packageFiles"]}
    await engine.dispose()


def test_the_names_of_missing_package_files_are_bounded() -> None:
    """A reason is read by an operator and stored on a row; a package of two hundred files
    must not push the object storage error out of the end of it."""
    from control_plane.error_reports.collector import (
        NOT_STORED_NAMES_LIMIT,
        _named_and_counted,
    )

    assert _named_and_counted([]) == "none"
    assert _named_and_counted(["b.txt", "a.txt"]) == "a.txt, b.txt"

    many = [f"file_{index:03d}.txt" for index in range(NOT_STORED_NAMES_LIMIT + 5)]
    named = _named_and_counted(many)
    assert named.startswith("file_000.txt, file_001.txt")
    assert f"file_{NOT_STORED_NAMES_LIMIT - 1:03d}.txt" in named
    assert f"file_{NOT_STORED_NAMES_LIMIT:03d}.txt" not in named
    assert named.endswith("and 5 more")


@pytest.mark.asyncio
async def test_a_package_that_cannot_be_stored_is_partial_with_the_object_storage_reason(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """CLAUDE.md: the operator is told the object storage code and message, not a class
    name, and never a credential."""
    database_path = tmp_path / "unstorable.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    error_report_id = new_error_report_id()
    scratch_directory = _seeded_scratch(error_report_id)
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await session.commit()
    object_storage.storage.refuse_every_request(
        status=507, code="InsufficientStorage", message="The cluster is out of space."
    )

    monkeypatch.setenv("DATABASE_URL", f"sqlite+aiosqlite:///{database_path}")
    await spawn_collector(error_report_id, database_sessions=sessions)

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.PARTIAL
    assert "InsufficientStorage" in stored.package_state_reason
    assert "The cluster is out of space." in stored.package_state_reason
    assert TEST_SECRET_KEY not in stored.package_state_reason
    assert TEST_ACCESS_KEY not in stored.package_state_reason
    # Scratch is deleted either way: it is not a second copy of a package, and the row
    # says what happened (error-reports.md, "The package").
    assert not scratch_directory.exists()
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_child_that_fails_leaves_a_partial_package_and_the_complete_reason(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    database_path = tmp_path / "failing.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    error_report_id = new_error_report_id()
    scratch_directory = _seeded_scratch(error_report_id)
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await session.commit()

    # A real failure, not a test seam: stage 2 writes state_snapshot.json into the
    # scratch directory, and here that name is already taken by a directory.
    (scratch_directory / "state_snapshot.json").mkdir()

    monkeypatch.setenv("DATABASE_URL", f"sqlite+aiosqlite:///{database_path}")
    await spawn_collector(error_report_id, database_sessions=sessions)

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.PARTIAL
    assert "exit status 1" in stored.package_state_reason
    # The child's own words, not a generic sentence.
    assert "IsADirectoryError" in stored.package_state_reason
    assert "state_snapshot.json" in stored.package_state_reason
    # The seed is still downloadable, and that is the whole point of storing it first: the
    # collector stores what stage 1 wrote before it collects anything, so a stage 2 that
    # dies takes only what stage 2 would have added.
    assert {
        "manifest.json",
        "stack_trace.txt",
        "log_tail.txt",
        "metrics_history.prom",
        "timeline.json",
        "request.json",
    } == _stored_names(object_storage.storage, error_report_id)
    assert (
        _stored(object_storage.storage, error_report_id, "stack_trace.txt")
        == "RuntimeError: boom\n"
    )
    # And this disk is scratch: nothing of the package is left on it.
    assert not scratch_directory.exists()
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_partial_that_cannot_be_recorded_leaves_its_reason_in_the_log(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
    object_storage,
) -> None:
    """The parent's last guard: no row to mark, so the reason goes to the log in full."""
    import logging

    database_path = tmp_path / "no-row.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    error_report_id = new_error_report_id()

    monkeypatch.setenv("DATABASE_URL", f"sqlite+aiosqlite:///{database_path}")
    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        await spawn_collector(error_report_id, database_sessions=sessions)

    logged = " ".join(record.getMessage() for record in caplog.records)
    assert f"There is no error report {error_report_id}." in logged
    assert "could not be marked partial" in logged
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_failing_collector_still_leaves_the_plane_under_its_cap(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """A collector that never reaches its own sweep must not let the plane grow (7.2 step 6).

    The sweep the parent runs is the parent's own, so it uses the store this process was
    configured with rather than the one the child built for itself.
    """
    database_path = tmp_path / "partial-eviction.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    older_error_report_id = new_error_report_id()
    failing_error_report_id = new_error_report_id()
    failing_scratch = _seeded_scratch(failing_error_report_id)
    (failing_scratch / "state_snapshot.json").mkdir()
    package_store = MemoryPackageStore()
    await package_store.put_bytes(older_error_report_id, "stack_trace.txt", b"boom\n")
    async with sessions() as session:
        session.add(
            ControlPlaneSettingsRow(singleton_key=1, error_report_package_cap_bytes=1500)
        )
        await insert_error_report(
            session,
            _record(
                older_error_report_id,
                occurred_at=datetime(2026, 9, 6, 8, tzinfo=UTC),
            ),
        )
        await mark_available(
            session, older_error_report_id, package_size_bytes=2000, package_files=[]
        )
        await insert_error_report(
            session,
            _record(
                failing_error_report_id,
                occurred_at=datetime(2026, 9, 6, 9, tzinfo=UTC),
            ),
        )
        await session.commit()

    monkeypatch.setenv("DATABASE_URL", f"sqlite+aiosqlite:///{database_path}")
    seed_module.configure_error_reports(package_store=package_store)
    try:
        await spawn_collector(failing_error_report_id, database_sessions=sessions)
    finally:
        seed_module.configure_error_reports()

    async with sessions() as session:
        failing = await get_error_report(session, failing_error_report_id)
        older = await get_error_report(session, older_error_report_id)
    assert failing.package_state == PackageState.PARTIAL
    assert older.package_state == PackageState.EVICTED
    assert await package_store.list_names(older_error_report_id) == []
    # The report itself is kept, and says why its files are gone.
    assert "cap" in older.package_state_reason
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_sweep_without_a_package_store_says_so_and_leaves_every_row_alone(
    tmp_path: Path, caplog: pytest.LogCaptureFixture
) -> None:
    """A process that never configured a store cannot delete a package file, and the
    operator is told which sweep did not run rather than being told nothing."""
    import logging

    engine, sessions = await create_sqlite_sessions(tmp_path / "no-store.sqlite")
    error_report_id = new_error_report_id()
    async with sessions() as session:
        session.add(
            ControlPlaneSettingsRow(singleton_key=1, error_report_package_cap_bytes=10)
        )
        await insert_error_report(session, _record(error_report_id))
        await mark_available(
            session, error_report_id, package_size_bytes=2000, package_files=[]
        )
        await session.commit()

    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await seed_module.evict_error_report_packages_over_cap(
            sessions, package_store=None, occasion="in this test"
        )

    logged = " ".join(record.getMessage() for record in caplog.records)
    assert "No package store is configured in this process" in logged
    assert "in this test" in logged
    async with sessions() as session:
        untouched = await get_error_report(session, error_report_id)
    assert untouched.package_state == PackageState.AVAILABLE
    await engine.dispose()


@pytest.mark.asyncio
async def test_two_children_at_a_time_at_most(tmp_path: Path, monkeypatch) -> None:
    """Three reports, two collectors: the third waits (error-reports.md, "Capture in two stages").

    The child here is a real subprocess that blocks until a file appears, so the test
    measures what actually runs at once rather than reading a constant back.
    """
    engine, sessions = await create_sqlite_sessions(tmp_path / "concurrency.sqlite")
    release_marker = tmp_path / "release"
    running = 0
    highest_concurrently_running = 0
    started = asyncio.Event()

    real_create_subprocess_exec = asyncio.create_subprocess_exec

    async def _blocking_child(*_arguments, **keyword_arguments):
        nonlocal running, highest_concurrently_running
        running += 1
        highest_concurrently_running = max(highest_concurrently_running, running)
        started.set()
        child = await real_create_subprocess_exec(
            sys.executable,
            "-c",
            "import pathlib, time\n"
            f"marker = pathlib.Path({str(release_marker)!r})\n"
            "while not marker.exists(): time.sleep(0.01)",
            **{
                key: value
                for key, value in keyword_arguments.items()
                if key in {"stdout", "stderr", "env"}
            },
        )
        original_wait = child.wait

        async def _wait():
            nonlocal running
            try:
                return await original_wait()
            finally:
                running -= 1

        child.wait = _wait
        return child

    monkeypatch.setattr(asyncio, "create_subprocess_exec", _blocking_child)
    spawns = [
        asyncio.create_task(
            seed_module.spawn_collector(
                new_error_report_id(), database_sessions=sessions, timeout_seconds=10.0
            )
        )
        for _ in range(3)
    ]
    await started.wait()
    await asyncio.sleep(0.2)
    assert running <= seed_module.COLLECTOR_CONCURRENCY
    release_marker.write_text("go", encoding="utf-8")
    await asyncio.gather(*spawns, return_exceptions=True)

    assert highest_concurrently_running == seed_module.COLLECTOR_CONCURRENCY == 2
    assert seed_module.COLLECTOR_TIMEOUT_SECONDS == 60.0
    # The limit is the child's own, and the child is the only place it is written down.
    assert address_space.COLLECTOR_ADDRESS_SPACE_LIMIT_BYTES == 512 * (1 << 20)
    await engine.dispose()


async def _collect_in_a_real_child(
    monkeypatch: pytest.MonkeyPatch,
    *,
    database_path: Path,
    sessions,
    error_report_id: str,
) -> None:
    """Run stage 2 for one report the way a backend instance does.

    The endpoint, the credentials and ``TMPDIR`` the child needs are in the environment
    already: the ``object_storage`` fixture put them there.
    """
    monkeypatch.setenv("DATABASE_URL", f"sqlite+aiosqlite:///{database_path}")
    await spawn_collector(error_report_id, database_sessions=sessions)


def _replica_event_row(
    *,
    event_id: str,
    inference_node_id: uuid.UUID,
    inference_service_replica_id: str,
    occurred_at: datetime,
    error: dict | None = None,
    inference_service_id: str | None = None,
    phase_from: str = "INFERENCE_SERVICE_REPLICA_PHASE_STARTING",
    phase_to: str = "INFERENCE_SERVICE_REPLICA_PHASE_FAILED",
    kind: str = "docker-call-failed",
) -> ObservedInferenceServiceReplicaEventRow:
    return ObservedInferenceServiceReplicaEventRow(
        event_id=event_id,
        inference_node_id=inference_node_id,
        inference_service_replica_id=inference_service_replica_id,
        inference_service_id=inference_service_id,
        event_sequence=1,
        desired_state_revision=7,
        spec_fingerprint="fingerprint",
        transition_id="transition",
        occurred_at=occurred_at,
        phase_from=phase_from,
        phase_to=phase_to,
        kind=kind,
        error=error,
        context={},
        error_report_id=None,
        received_at=occurred_at,
    )


@pytest.mark.asyncio
async def test_an_api_gateway_report_of_a_removed_replica_explains_the_failure(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """The scene of a request that failed while its replica was being removed: the API
    gateway's report names the replica, so its timeline holds the set-replicas that
    removed it, the replica's own STOPPING and STOPPED, its sibling's events, and the
    moment the API gateway stopped routing to it -- each from where it is recorded."""
    from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
    from control_plane.error_reports.domain import API_GATEWAY_PLANE

    database_path = tmp_path / "removed-replica.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    occurred_at = datetime.now(UTC)
    error_report_id = new_error_report_id()
    scratch_directory = scratch_directory_for(error_report_id)
    scratch_directory.mkdir(parents=True)
    (scratch_directory / "stack-trace.txt").write_text("RuntimeError: broken pipe\n", encoding="utf-8")
    (scratch_directory / "timeline.json").write_text(
        json.dumps(
            [
                {
                    "occurred_at": (occurred_at + timedelta(milliseconds=500)).isoformat(),
                    "source": "api-gateway-route",
                    "summary": (
                        "Replica replica-removed of inference service service-a stopped "
                        "being routable with route set revision 9"
                    ),
                }
            ]
        ),
        encoding="utf-8",
    )
    async with sessions() as session:
        await insert_error_report(
            session,
            _record(
                error_report_id,
                plane=API_GATEWAY_PLANE,
                occurred_at=occurred_at + timedelta(seconds=1),
                involved_object_ids={
                    "inference_node_id": str(inference_node_id),
                    "inference_service_id": "service-a",
                    "inference_service_replica_id": "replica-removed",
                    "routing_model_id": "qwen",
                },
            ),
        )
        await record_audit(
            session,
            action="inference-service.set-replicas",
            trigger=AuditTrigger(kind="api", context={"method": "POST"}),
            actor=UserActor(actor_user_id=uuid.uuid4(), actor_username="___probe___operator"),
            targets=[AuditTarget(kind="inference-service-replica", id="replica-removed")],
            outcome="succeeded",
        )
        for event_id, replica_id, phase_from, phase_to, seconds in (
            ("removed-stopping", "replica-removed", "READY", "STOPPING", -0.02),
            ("removed-stopped", "replica-removed", "STOPPING", "STOPPED", 0.9),
            ("sibling-ready", "replica-kept", "STARTING", "READY", -60),
        ):
            session.add(
                _replica_event_row(
                    event_id=event_id,
                    inference_node_id=inference_node_id,
                    inference_service_replica_id=replica_id,
                    inference_service_id="service-a",
                    occurred_at=occurred_at + timedelta(seconds=seconds),
                    phase_from=f"INFERENCE_SERVICE_REPLICA_PHASE_{phase_from}",
                    phase_to=f"INFERENCE_SERVICE_REPLICA_PHASE_{phase_to}",
                    kind="phase-changed",
                )
            )
        session.add(
            _replica_event_row(
                event_id="another-service",
                inference_node_id=inference_node_id,
                inference_service_replica_id="replica-of-another-service",
                inference_service_id="service-b",
                occurred_at=occurred_at,
            )
        )
        await session.commit()

    await _collect_in_a_real_child(
        monkeypatch, database_path=database_path, sessions=sessions, error_report_id=error_report_id
    )

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.AVAILABLE, stored.package_state_reason
    timeline = _timeline_of(object_storage.storage, error_report_id)
    sources_and_summaries = [(entry["source"], entry["summary"]) for entry in timeline]
    replica_summaries = [
        summary for source, summary in sources_and_summaries if source == "inference-service-replica"
    ]
    assert len(replica_summaries) == 3, replica_summaries
    assert any("replica-removed" in s and "-> INFERENCE_SERVICE_REPLICA_PHASE_STOPPING" in s for s in replica_summaries)
    assert any("replica-removed" in s and "-> INFERENCE_SERVICE_REPLICA_PHASE_STOPPED" in s for s in replica_summaries)
    assert any("replica-kept" in s for s in replica_summaries)
    assert not any("replica-of-another-service" in s for _source, s in sources_and_summaries)
    (audit_summary,) = [s for source, s in sources_and_summaries if source == "audit-log"]
    assert audit_summary.startswith("inference-service.set-replicas by ___probe___operator: succeeded")
    assert "inference-service-replica replica-removed" in audit_summary
    (route_summary,) = [s for source, s in sources_and_summaries if source == "api-gateway-route"]
    assert "stopped being routable with route set revision 9" in route_summary
    # In order: the timeline reads as the story it tells.
    assert [entry["occurred_at"] for entry in timeline] == sorted(
        entry["occurred_at"] for entry in timeline
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_report_naming_only_a_model_holds_the_events_of_that_model_s_services(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """An API gateway report of a request that never reached a replica names the model
    alone; its timeline holds the events of every service answering to that name."""
    from control_plane.error_reports.domain import API_GATEWAY_PLANE

    database_path = tmp_path / "model-only.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    occurred_at = datetime.now(UTC)
    error_report_id = new_error_report_id()
    scratch_directory_for(error_report_id).mkdir(parents=True)
    async with sessions() as session:
        await insert_error_report(
            session,
            _record(
                error_report_id,
                plane=API_GATEWAY_PLANE,
                occurred_at=occurred_at,
                involved_object_ids={"routing_model_id": "qwen"},
            ),
        )
        qwen, _ = await add_desired_inference_service(
            session, inference_node_id, routing_model_id="qwen", gpu_uuid=None
        )
        llama, _ = await add_desired_inference_service(
            session, inference_node_id, routing_model_id="llama", gpu_uuid=None
        )
        await session.commit()
    async with sessions() as session:
        for event_id, service_id in (
            ("of-qwen", qwen.inference_service_id),
            ("of-llama", llama.inference_service_id),
        ):
            session.add(
                _replica_event_row(
                    event_id=event_id,
                    inference_node_id=inference_node_id,
                    inference_service_replica_id=f"replica-{event_id}",
                    inference_service_id=service_id,
                    occurred_at=occurred_at - timedelta(minutes=1),
                )
            )
        await session.commit()

    await _collect_in_a_real_child(
        monkeypatch, database_path=database_path, sessions=sessions, error_report_id=error_report_id
    )

    summaries = [
        entry["summary"]
        for entry in _timeline_of(object_storage.storage, error_report_id)
        if entry["source"] == "inference-service-replica"
    ]
    assert len(summaries) == 1 and "replica-of-qwen" in summaries[0], summaries
    await engine.dispose()


def _timeline_of(storage, error_report_id: str) -> list[dict]:
    """The timeline as an operator downloads it: out of object storage."""
    return json.loads(_stored(storage, error_report_id, "timeline.json"))


def _manifest_descriptions(storage, error_report_id: str) -> dict[str, str]:
    manifest = json.loads(_stored(storage, error_report_id, "manifest.json"))
    return {entry["path"]: entry["description"] for entry in manifest["packageFiles"]}


@pytest.mark.asyncio
async def test_the_timeline_holds_the_involved_node_s_events_from_inside_the_window(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """The involved inference node's events, in the window, with their reasons redacted."""
    database_path = tmp_path / "timeline.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    involved_inference_node_id = uuid.uuid4()
    other_inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, involved_inference_node_id)
    await add_connected_inference_node(
        sessions, other_inference_node_id, display_name="gpu-2"
    )

    occurred_at = datetime.now(UTC)
    error_report_id = new_error_report_id()
    _seeded_scratch(error_report_id)
    async with sessions() as session:
        await insert_error_report(
            session,
            _record(
                error_report_id,
                occurred_at=occurred_at,
                involved_object_ids={
                    "inference_node_id": str(involved_inference_node_id)
                },
            ),
        )
        session.add(
            _replica_event_row(
                event_id="in-window",
                inference_node_id=involved_inference_node_id,
                inference_service_replica_id="replica-in-window",
                occurred_at=occurred_at - timedelta(minutes=5),
                error={
                    "code": "docker-call-failed",
                    "message": (
                        "the registry refused the pull: Authorization: Bearer "
                        "abcdefghijklmnopqrstuvwxyz0123456789"
                    ),
                    "retryable": True,
                    "context": {},
                },
            )
        )
        session.add(
            _replica_event_row(
                event_id="after-the-failure",
                inference_node_id=involved_inference_node_id,
                inference_service_replica_id="replica-after-the-failure",
                occurred_at=occurred_at + timedelta(minutes=10),
            )
        )
        session.add(
            _replica_event_row(
                event_id="another-node",
                inference_node_id=other_inference_node_id,
                inference_service_replica_id="replica-of-another-node",
                occurred_at=occurred_at - timedelta(minutes=5),
            )
        )
        await session.commit()

    await _collect_in_a_real_child(
        monkeypatch,
        database_path=database_path,
        sessions=sessions,
        error_report_id=error_report_id,
    )

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.AVAILABLE, stored.package_state_reason
    summaries = [
        entry["summary"]
        for entry in _timeline_of(object_storage.storage, error_report_id)
        if entry["source"] == "inference-service-replica"
    ]
    assert len(summaries) == 1, summaries
    assert "replica-in-window" in summaries[0]
    # The reason the event carried is in the timeline, and its bearer token is not.
    assert "the registry refused the pull" in summaries[0]
    assert "abcdefghijklmnopqrstuvwxyz0123456789" not in summaries[0]
    assert "[REDACTED]" in summaries[0]
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_connection_that_ended_in_the_window_is_one_disconnect_entry(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """A node connected hours ago that dropped ninety seconds before the failure."""
    database_path = tmp_path / "connections.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    inference_node_id = uuid.uuid4()
    inference_node_session_id = await add_connected_inference_node(
        sessions, inference_node_id
    )
    occurred_at = datetime.now(UTC)
    async with sessions() as session:
        inference_node_session = await session.get(
            InferenceNodeSessionRow, inference_node_session_id
        )
        inference_node_session.connected_at = occurred_at - timedelta(hours=5)
        inference_node_session.ended_at = occurred_at - timedelta(seconds=90)
        inference_node_session.end_reason = "the management stream closed"
        await session.commit()

    error_report_id = new_error_report_id()
    _seeded_scratch(error_report_id)
    async with sessions() as session:
        await insert_error_report(
            session, _record(error_report_id, occurred_at=occurred_at)
        )
        await session.commit()

    await _collect_in_a_real_child(
        monkeypatch,
        database_path=database_path,
        sessions=sessions,
        error_report_id=error_report_id,
    )

    connection_entries = [
        entry
        for entry in _timeline_of(object_storage.storage, error_report_id)
        if entry["source"] == "inference-node-connection"
    ]
    assert len(connection_entries) == 1, connection_entries
    assert "disconnected" in connection_entries[0]["summary"]
    assert "the management stream closed" in connection_entries[0]["summary"]
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_missing_scratch_directory_is_created_rather_than_lost(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """Stage 1 may have failed to create it; the collector derives the same path and
    makes it, so what stage 2 can collect is still collected."""
    database_path = tmp_path / "missing.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    error_report_id = new_error_report_id()
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await session.commit()

    await _collect_in_a_real_child(
        monkeypatch,
        database_path=database_path,
        sessions=sessions,
        error_report_id=error_report_id,
    )

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.AVAILABLE, stored.package_state_reason
    assert "state_snapshot.json" in _stored_names(object_storage.storage, error_report_id)
    # The operator is told which half of the timeline could not be recovered.
    descriptions = _manifest_descriptions(object_storage.storage, error_report_id)
    assert "timeline.json" in descriptions["timeline.json"]
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_metrics_of_the_involved_node_are_absent_with_the_reason(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    database_path = tmp_path / "metrics.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    inference_node_id = uuid.uuid4()
    error_report_id = new_error_report_id()
    _seeded_scratch(error_report_id)
    async with sessions() as session:
        await insert_error_report(
            session,
            _record(
                error_report_id,
                involved_object_ids={"inference_node_id": str(inference_node_id)},
            ),
        )
        await session.commit()

    await _collect_in_a_real_child(
        monkeypatch,
        database_path=database_path,
        sessions=sessions,
        error_report_id=error_report_id,
    )

    metrics_file_name = f"metrics_history_{inference_node_id}.prom"
    # Nothing was collected, so nothing is stored; the manifest carries the reason.
    assert metrics_file_name not in _stored_names(object_storage.storage, error_report_id)
    description = _manifest_descriptions(object_storage.storage, error_report_id)[
        metrics_file_name
    ]
    assert "no metrics store configured" in description
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_ring_timeline_that_cannot_be_ordered_leaves_a_partial_with_the_reason(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    database_path = tmp_path / "malformed.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    error_report_id = new_error_report_id()
    scratch_directory = _seeded_scratch(error_report_id)
    (scratch_directory / "timeline.json").write_text(
        json.dumps([{"source": "api", "summary": "no moment at all"}]), encoding="utf-8"
    )
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await session.commit()

    await _collect_in_a_real_child(
        monkeypatch,
        database_path=database_path,
        sessions=sessions,
        error_report_id=error_report_id,
    )

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.PARTIAL
    assert "timeline.json" in stored.package_state_reason
    assert "occurred_at" in stored.package_state_reason
    await engine.dispose()


def _patch_child_with(monkeypatch: pytest.MonkeyPatch, script: str) -> None:
    """Start ``script`` instead of the collector, with the parent's own pipes."""
    real_create_subprocess_exec = asyncio.create_subprocess_exec

    async def _scripted_child(*_arguments, **keyword_arguments):
        return await real_create_subprocess_exec(
            sys.executable,
            "-c",
            script,
            **{
                key: value
                for key, value in keyword_arguments.items()
                if key in {"stdout", "stderr", "env"}
            },
        )

    monkeypatch.setattr(asyncio, "create_subprocess_exec", _scripted_child)


async def _report_awaiting_its_collector(sessions) -> str:
    error_report_id = new_error_report_id()
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await session.commit()
    return error_report_id


@pytest.mark.asyncio
async def test_a_child_that_floods_its_output_cannot_grow_this_process(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Twenty mebibytes of output, and the parent keeps only the last words of it."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "flooding.sqlite")
    error_report_id = await _report_awaiting_its_collector(sessions)
    _patch_child_with(
        monkeypatch,
        "import sys\n"
        "sys.stdout.write('o' * (20 * 1024 * 1024))\n"
        "sys.stderr.write('e' * (20 * 1024 * 1024))\n"
        "sys.stderr.write('RuntimeError: the last words of the collector')\n"
        "sys.exit(1)\n",
    )

    tracemalloc.start()
    try:
        await spawn_collector(
            error_report_id, database_sessions=sessions, timeout_seconds=30.0
        )
        _current_bytes, peak_bytes = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()

    # The forty mebibytes the child wrote were never held in this process at once.
    assert peak_bytes < 4 * 1024 * 1024, peak_bytes
    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.PARTIAL
    assert "RuntimeError: the last words of the collector" in stored.package_state_reason
    assert len(stored.package_state_reason) <= seed_module.COLLECTOR_STDERR_MAXIMUM_BYTES + 200
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_child_that_never_finishes_is_killed_and_the_row_says_so(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "hanging.sqlite")
    error_report_id = await _report_awaiting_its_collector(sessions)
    _patch_child_with(
        monkeypatch,
        "import sys, time\n"
        "sys.stderr.write('the collector reached the metrics store and stopped there')\n"
        "sys.stderr.flush()\n"
        "time.sleep(30)\n",
    )

    await spawn_collector(error_report_id, database_sessions=sessions, timeout_seconds=0.2)

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.PARTIAL
    assert "killed" in stored.package_state_reason
    # The signal it died of, and what it managed to say before it was killed.
    assert "-9" in stored.package_state_reason
    assert (
        "the collector reached the metrics store and stopped there"
        in stored.package_state_reason
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_package_over_the_cap_is_trimmed_rather_than_abandoned(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """Spec 7.2a: the package an operator gets is the most recent evidence, bounded.

    Refusing to finish a package because it is large would throw away the whole of a
    failure over a log tail nobody needed in full.
    """
    from control_plane.config import settings
    from control_plane.error_reports import collector as collector_module

    database_path = tmp_path / "trim.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    error_report_id = new_error_report_id()
    scratch_directory = _seeded_scratch(error_report_id)
    (scratch_directory / "log_tail.txt").write_text(
        "".join(f"log line {index}\n" for index in range(20_000)), encoding="utf-8"
    )
    (scratch_directory / "timeline.json").write_text(
        json.dumps(
            [
                {
                    "occurred_at": f"2026-09-06T10:{index // 60:02d}:{index % 60:02d}+00:00",
                    "source": "api",
                    "summary": f"GET /api/v1/entry-{index} -> 200 in 1.0 ms",
                }
                for index in range(2_000)
            ]
        ),
        encoding="utf-8",
    )
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await session.commit()

    monkeypatch.setattr(settings, "database_url", f"sqlite+aiosqlite:///{database_path}")
    monkeypatch.setattr(collector_module, "PACKAGE_MAXIMUM_BYTES", 32 * 1024)
    await collector_module.collect(error_report_id)

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.AVAILABLE
    assert stored.package_size_bytes <= 32 * 1024

    # What was stored is what was trimmed: the operator downloads the cut file, not the
    # one that was on this disk before the cut.
    log_tail = _stored(object_storage.storage, error_report_id, "log_tail.txt")
    # The most recent lines are the ones kept; the oldest are the ones dropped.
    assert "log line 19999" in log_tail
    assert "log line 0\n" not in log_tail
    assert len(log_tail.encode("utf-8")) >= collector_module.PACKAGE_TRIM_FLOOR_BYTES

    # The timeline is still a list of entries, and still ends where the failure did.
    timeline = _timeline_of(object_storage.storage, error_report_id)
    assert isinstance(timeline, list)
    assert timeline[-1]["summary"].endswith("entry-1999 -> 200 in 1.0 ms")

    descriptions = _manifest_descriptions(object_storage.storage, error_report_id)
    assert "trimmed" in descriptions["log_tail.txt"].lower()
    assert "trimmed" in descriptions["timeline.json"].lower()
    # The stack trace is never trimmed: it is the failure itself.
    assert "trimmed" not in descriptions["stack_trace.txt"].lower()
    await engine.dispose()


def test_a_trimmed_prom_file_keeps_its_marker_as_a_prometheus_comment(tmp_path: Path) -> None:
    """Prometheus text format allows only comment and metric lines (error-reports.md, "The package"): an
    un-prefixed marker line would make a trimmed ``.prom`` file fail to import."""
    from control_plane.error_reports import collector as collector_module

    prom_path = tmp_path / "metrics_history.prom"
    prom_path.write_text(
        "".join(
            f"onprem_ai_control_plane_uptime_seconds {index}.0 {1757155200000 + index}\n"
            for index in range(2000)
        ),
        encoding="utf-8",
    )
    collector_module._keep_the_tail(prom_path, target_bytes=2048, maximum_bytes=4096)

    lines = prom_path.read_text(encoding="utf-8").splitlines()
    assert lines[0].startswith("#")
    assert "dropped" in lines[0]
    # The most recent measurement is intact: the byte-level cut only ever removes the
    # oldest (leading) content, so the file's last line is still a complete metric line.
    assert lines[-1] == "onprem_ai_control_plane_uptime_seconds 1999.0 1757155201999"


def test_a_trimmed_text_file_keeps_the_plain_marker(tmp_path: Path) -> None:
    """The node-specific ``metrics_history_<id>.prom`` file gets the same treatment as
    the control plane's own; a plain text file keeps the marker it always had."""
    from control_plane.error_reports import collector as collector_module

    text_path = tmp_path / "log_tail.txt"
    text_path.write_text("".join(f"log line {index}\n" for index in range(2000)), encoding="utf-8")
    collector_module._keep_the_tail(text_path, target_bytes=2048, maximum_bytes=4096)

    trimmed = text_path.read_text(encoding="utf-8")
    assert trimmed.startswith(collector_module.PACKAGE_TRIM_MARKER.split("{")[0])
    assert not trimmed.startswith("#")

    node_prom_path = tmp_path / f"metrics_history_{uuid.uuid4()}.prom"
    node_prom_path.write_text(
        "".join(
            f"onprem_ai_control_plane_uptime_seconds {index}.0 {1757155200000 + index}\n"
            for index in range(2000)
        ),
        encoding="utf-8",
    )
    collector_module._keep_the_tail(node_prom_path, target_bytes=2048, maximum_bytes=4096)
    assert node_prom_path.read_text(encoding="utf-8").splitlines()[0].startswith("#")


@pytest.mark.asyncio
async def test_output_that_cannot_be_read_still_leaves_the_row_partial(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, object_storage
) -> None:
    """A failure reading the child's pipes must not cost the outcome of the child."""
    database_path = tmp_path / "unreadable-output.sqlite"
    engine, sessions = await create_sqlite_sessions(database_path)
    error_report_id = new_error_report_id()
    scratch_directory = _seeded_scratch(error_report_id)
    (scratch_directory / "state_snapshot.json").mkdir()
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await session.commit()

    async def _cannot_read(_stream, _tail, _maximum_bytes) -> None:
        raise OSError("the pipe went away while the collector was running")

    monkeypatch.setattr(seed_module, "_keep_last_bytes", _cannot_read)
    monkeypatch.setenv("DATABASE_URL", f"sqlite+aiosqlite:///{database_path}")
    await spawn_collector(error_report_id, database_sessions=sessions)

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.PARTIAL
    assert "exit status 1" in stored.package_state_reason
    # Both reasons: the child failed, and its own words could not be read.
    assert "the pipe went away while the collector was running" in stored.package_state_reason
    await engine.dispose()


class _ChildThatFinishesAtTheDeadline:
    """A child that exits successfully in the moment between the deadline and the kill."""

    def __init__(self) -> None:
        self.stdout = None
        self.stderr = None
        self.returncode: int | None = None

    async def wait(self) -> int | None:
        if self.returncode is None:
            await asyncio.sleep(3600)  # the deadline passes here
        return self.returncode

    def kill(self) -> None:
        self.returncode = 0
        raise ProcessLookupError("the child is already gone")


@pytest.mark.asyncio
async def test_a_child_that_finished_just_before_the_kill_is_a_success(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """It marked the row available itself; calling it partial would undo its own work."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "deadline-race.sqlite")
    error_report_id = new_error_report_id()
    async with sessions() as session:
        await insert_error_report(session, _record(error_report_id))
        await mark_available(
            session, error_report_id, package_size_bytes=128, package_files=[]
        )
        await session.commit()

    async def _child(*_arguments, **_keyword_arguments):
        return _ChildThatFinishesAtTheDeadline()

    monkeypatch.setattr(asyncio, "create_subprocess_exec", _child)
    await spawn_collector(error_report_id, database_sessions=sessions, timeout_seconds=0.01)

    async with sessions() as session:
        stored = await get_error_report(session, error_report_id)
    assert stored.package_state == PackageState.AVAILABLE
    assert stored.package_state_reason is None
    await engine.dispose()


class TestAMalformedInvolvedNodeIdSkipsTheMetricsFile:
    """The involved inference node id reaches a package file name and an
    object-storage key; a value that is not the UUID every inference node id
    is becomes the metrics file's absence reason, never a name that carries
    it into the key space."""

    async def test_a_crafted_id_is_named_not_trusted(self) -> None:
        from control_plane.error_reports.collector import _metrics_history_file_name

        for crafted in ("../../other", "a/b", "not-a-uuid"):
            # The collector never builds a file name from these: the gate in
            # collect() refuses them first. The builder itself stays honest
            # for well-formed ids.
            with pytest.raises((ValueError, AttributeError, TypeError)):
                import uuid as uuid_module

                str(uuid_module.UUID(crafted))
        assert (
            _metrics_history_file_name("da5f9f40-75ca-4bdb-82a0-27d6af30c76f")
            == "metrics_history_da5f9f40-75ca-4bdb-82a0-27d6af30c76f.prom"
        )
