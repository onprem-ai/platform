"""Where a package is written before it is stored (docs/architecture/error-reports.md, "Storage on the control plane").

Scratch is the only local disk a control-plane backend instance uses for error reports.
Losing it costs a retry and never a package, and its name is derived from the error
report id rather than recorded on the row, because the collector is a separate process
that must find it without asking.
"""

import os
import stat
import tempfile
import time
from pathlib import Path

import pytest

from control_plane.error_reports import scratch


def test_a_scratch_directory_is_named_after_the_error_report(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Two processes, one function, one answer: the collector derives the same path."""
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    error_report_id = "01930f2a-6c1a-7c3f-9b0e-2b8f3d1a4c55"

    directory = scratch.scratch_directory_for(error_report_id)

    assert directory == tmp_path / f"onprem-ai-error-report-{error_report_id}"
    assert directory.parent == scratch.scratch_root()


@pytest.mark.asyncio
async def test_creating_a_scratch_directory_twice_is_not_a_failure(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The seed creates it and the collector makes sure of it; both must succeed."""
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))

    first = await scratch.create_scratch_directory("report")
    second = await scratch.create_scratch_directory("report")

    assert first == second
    assert first.is_dir()


@pytest.mark.asyncio
async def test_a_scratch_directory_that_cannot_be_created_says_why(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """CLAUDE.md: the reason is the path and the operating system's own message."""
    unwritable = tmp_path / "unwritable"
    unwritable.mkdir()
    unwritable.chmod(0o500)
    monkeypatch.setattr(tempfile, "tempdir", str(unwritable))
    try:
        with pytest.raises(RuntimeError) as failure:
            await scratch.create_scratch_directory("report")
    finally:
        unwritable.chmod(0o700)

    assert str(unwritable) in str(failure.value)
    assert "Permission denied" in str(failure.value)


@pytest.mark.asyncio
async def test_a_scratch_directory_is_removed_with_everything_in_it(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    directory = await scratch.create_scratch_directory("report")
    (directory / "manifest.json").write_text("{}", encoding="utf-8")

    await scratch.remove_scratch_directory("report")

    assert not directory.exists()


@pytest.mark.asyncio
async def test_removing_a_scratch_directory_that_is_gone_is_not_a_failure(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A collection that never got as far as creating one still runs this on its way out."""
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))

    await scratch.remove_scratch_directory("never-created")

    assert not scratch.scratch_directory_for("never-created").exists()


@pytest.mark.asyncio
async def test_a_scratch_directory_is_readable_only_by_this_service_account(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A package holds a stack trace with every local in it. Whoever else has an account
    on this host does not get to read one out of the temporary directory.

    Asserted on the second call too, because ``mkdir``'s mode is ignored when the
    directory is already there -- which is exactly the call the collector makes.
    """
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))

    first = await scratch.create_scratch_directory("report")
    assert stat.S_IMODE(first.stat().st_mode) == 0o700

    # Widened by something else, the way an operator's umask or a copy would; the second
    # call is the collector's, and it puts the fence back.
    first.chmod(0o755)
    second = await scratch.create_scratch_directory("report")
    assert second == first
    assert stat.S_IMODE(second.stat().st_mode) == 0o700


def test_a_package_file_written_into_scratch_is_readable_only_by_this_account(
    tmp_path: Path,
) -> None:
    """The directory's mode is the fence; the file's mode is the second one, because a
    package file outlives its directory the moment anything copies it."""
    path = tmp_path / "stack_trace.txt"

    assert scratch.write_scratch_file(path, "RuntimeError: boom\n") == 19

    assert stat.S_IMODE(path.stat().st_mode) == 0o600
    assert path.read_text(encoding="utf-8") == "RuntimeError: boom\n"


def test_a_package_file_that_cannot_be_written_says_why(tmp_path: Path) -> None:
    """Its caller is a guarded step, and what that step logs is this reason."""
    directory = tmp_path / "not-a-file"
    directory.mkdir()

    with pytest.raises(OSError) as failure:
        scratch.write_scratch_file(directory, "anything")

    assert str(directory) in str(failure.value)


@pytest.mark.asyncio
async def test_startup_removes_the_scratch_a_stopped_backend_instance_left(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A backend instance that is destroyed mid-collection leaves its scratch behind.

    Nothing else removes it -- the temporary directory of a container is not swept by
    anyone -- so a plane whose instances are replaced often would fill its disk with
    packages that are already in object storage or already lost.
    """
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    orphaned = await scratch.create_scratch_directory("stopped-mid-collection")
    (orphaned / "stack_trace.txt").write_text("RuntimeError: boom\n", encoding="utf-8")
    long_ago = time.time() - 3600
    os.utime(orphaned, (long_ago, long_ago))
    being_collected = await scratch.create_scratch_directory("collected-right-now")
    someone_elses = tmp_path / "not-ours"
    someone_elses.mkdir()
    os.utime(someone_elses, (long_ago, long_ago))

    removed = await scratch.remove_orphaned_scratch_directories(older_than_seconds=60.0)

    assert removed == [orphaned]
    assert not orphaned.exists()
    # A collection that is running right now, and a directory that was never ours.
    assert being_collected.is_dir()
    assert someone_elses.is_dir()


@pytest.mark.asyncio
async def test_scratch_that_cannot_be_swept_leaves_the_reason_and_the_sweep_carries_on(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    """Startup must not depend on this, and one directory that cannot go must not keep
    the next one from going (CLAUDE.md: the whole reason, never a class name)."""
    import logging

    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    long_ago = time.time() - 3600
    undeletable = await scratch.create_scratch_directory("aaa-undeletable")
    (undeletable / "manifest.json").write_text("{}", encoding="utf-8")
    deletable = await scratch.create_scratch_directory("zzz-deletable")
    for directory in (undeletable, deletable):
        os.utime(directory, (long_ago, long_ago))
    undeletable.chmod(0o500)
    try:
        with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
            removed = await scratch.remove_orphaned_scratch_directories(
                older_than_seconds=60.0
            )
    finally:
        undeletable.chmod(0o700)

    assert removed == [deletable]
    logged = " ".join(record.getMessage() for record in caplog.records)
    assert str(undeletable) in logged
    assert "Permission denied" in logged
    assert "PermissionError" in logged


@pytest.mark.asyncio
async def test_a_temporary_directory_that_cannot_be_listed_does_not_stop_a_start(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    import logging

    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path / "never-created"))

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        assert await scratch.remove_orphaned_scratch_directories(older_than_seconds=60.0) == []

    logged = " ".join(record.getMessage() for record in caplog.records)
    assert str(tmp_path / "never-created") in logged
    assert "No such file or directory" in logged


@pytest.mark.asyncio
async def test_a_scratch_directory_that_cannot_be_removed_leaves_the_reason_in_the_log(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    """Nothing is swallowed: the row is already written, so what is left is a disk that
    fills up, and an engineer reading the log is told which directory and why."""
    import logging

    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    directory = await scratch.create_scratch_directory("undeletable")
    (directory / "manifest.json").write_text("{}", encoding="utf-8")
    directory.chmod(0o500)
    try:
        with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
            await scratch.remove_scratch_directory("undeletable")
    finally:
        directory.chmod(0o700)

    logged = " ".join(record.getMessage() for record in caplog.records)
    assert str(directory) in logged
    assert "Permission denied" in logged
    assert "PermissionError" in logged


@pytest.mark.asyncio
async def test_startup_proves_scratch_is_writable(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))

    assert await scratch.ensure_scratch_writable() == tmp_path
    assert list(tmp_path.iterdir()) == [], "the probe file is removed again"


@pytest.mark.asyncio
async def test_a_temporary_directory_that_cannot_be_written_fails_startup(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A control plane that cannot write scratch cannot collect one error report, and an
    operator learns that at startup rather than at the first failure."""
    unwritable = tmp_path / "read-only"
    unwritable.mkdir()
    unwritable.chmod(0o500)
    monkeypatch.setattr(tempfile, "tempdir", str(unwritable))
    try:
        with pytest.raises(RuntimeError) as failure:
            await scratch.ensure_scratch_writable()
    finally:
        unwritable.chmod(0o700)

    assert str(unwritable) in str(failure.value)
    assert "error report packages cannot be collected" in str(failure.value)
    assert "Permission denied" in str(failure.value)


class TestTheSweepSurvivesAVanishingPath:
    """One directory that disappears between the listing and the stat is one
    path skipped, never the whole sweep turned into 'nothing was listed'."""

    def test_a_path_removed_mid_listing_is_skipped_not_fatal(self, tmp_path) -> None:
        import os
        import time

        from control_plane.error_reports.scratch import (
            SCRATCH_DIRECTORY_PREFIX,
            _orphaned_scratch_directories,
        )

        old = tmp_path / f"{SCRATCH_DIRECTORY_PREFIX}old"
        old.mkdir()
        os.utime(old, (time.time() - 3600, time.time() - 3600))
        vanishing = tmp_path / f"{SCRATCH_DIRECTORY_PREFIX}vanishing"
        vanishing.mkdir()
        os.utime(vanishing, (time.time() - 3600, time.time() - 3600))
        young = tmp_path / f"{SCRATCH_DIRECTORY_PREFIX}young"
        young.mkdir()

        original_stat = type(vanishing).stat

        def stat_that_lost_the_race(self, *, follow_symlinks: bool = True):
            if self.name.endswith("vanishing"):
                raise FileNotFoundError(self)
            return original_stat(self, follow_symlinks=follow_symlinks)

        try:
            type(vanishing).stat = stat_that_lost_the_race  # type: ignore[method-assign]
            orphaned = _orphaned_scratch_directories(tmp_path, older_than_seconds=60)
        finally:
            type(vanishing).stat = original_stat  # type: ignore[method-assign]

        assert orphaned == [old]
