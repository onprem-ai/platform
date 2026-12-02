"""The operator's own certificate authorities: one folder, every PEM file in it
trusted, on every outbound connection, loaded once at start and kept for the
process's life -- a change takes effect at restart (decision C6), which these
tests perform by loading the folder again -- with every file it cannot use named
and given one error report that says the next step (decision E7), coalesced per
file and reason across starts, and the two retired settings reported instead of
refusing a start."""

import hashlib
import http.server
import json
import logging
import os
import ssl
import subprocess
import sys
import tempfile
import threading
from collections.abc import AsyncIterator, Iterator
from contextlib import contextmanager
from datetime import timedelta
from pathlib import Path

import pytest
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

import control_plane
from control_plane.config import Settings, settings
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.error_reports.store import list_error_reports
from control_plane.models import ErrorReportRow
from control_plane.oidc import IdentityProviderClient
from control_plane.package_store import MemoryPackageStore
import control_plane.trusted_certificate_authorities as trust_module
from control_plane.trusted_certificate_authorities import (
    FILE_IGNORED_CODE,
    FILE_NOT_REGULAR_CODE,
    FILE_OWNER_DIFFERS_CODE,
    FILE_TOO_LARGE_CODE,
    FILE_UNREADABLE_CODE,
    FILE_WITHOUT_PEM_CERTIFICATE_CODE,
    FILE_WRITABLE_BY_OTHERS_CODE,
    FOLDER_NOT_A_FOLDER_CODE,
    FOLDER_UNREADABLE_CODE,
    FOLDER_WRITABLE_BY_OTHERS_CODE,
    MAXIMUM_FILE_SIZE,
    load_trusted_certificate_authorities_at_start,
    loaded_trusted_certificate_authorities,
    read_trusted_certificate_authorities_now,
    report_unusable_trusted_certificate_authorities,
    retired_settings_in_use,
    ssl_context,
)
from tests.control_plane.git_https_server import _write_certificate as _write_certificate_into
from tests.control_plane.operator_message_support import assert_is_operator_layout
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.tls_http_server import TLSThreadingHTTPServer


def _write_certificate(directory: Path) -> tuple[Path, Path]:
    """A throwaway certificate for 127.0.0.1 and its key, in a new directory."""
    directory.mkdir(parents=True, exist_ok=True)
    return _write_certificate_into(directory)


def _folder(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    folder = tmp_path / "trusted-certificate-authorities"
    folder.mkdir(mode=0o755)
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(folder))
    return folder


@pytest.fixture
async def error_report_store(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[async_sessionmaker[AsyncSession]]:
    """The error report machinery as the lifespan configures it, on this test's own
    SQLite database and with its scratch under the test's temporary directory: the
    reports the start writes for unusable files land where every other report lands
    (decision E7), so the tests assert what an operator reads in the report list."""
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path / "scratch"))
    engine, sessions = await create_sqlite_sessions(tmp_path / "error-reports.sqlite")

    async def _no_collector(error_report_id: str) -> None:
        return None

    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_no_collector,
    )
    yield sessions
    configure_error_reports()
    await engine.dispose()


def test_every_pem_file_is_trusted_and_every_other_file_is_named(tmp_path, monkeypatch) -> None:
    folder = _folder(tmp_path, monkeypatch)
    first, _ = _write_certificate(tmp_path / "a")
    second, _ = _write_certificate(tmp_path / "b")
    (folder / "identity-provider.pem").write_bytes(first.read_bytes())
    (folder / "git-server.crt").write_bytes(second.read_bytes())
    (folder / "notes.txt").write_text("not a certificate")
    (folder / "broken.pem").write_text("no certificate here")
    (folder / ".hidden.pem").write_text("an editor's backup, ignored")

    trusted = read_trusted_certificate_authorities_now()

    assert trusted.folder_present is True
    assert trusted.trusted_files == ["git-server.crt", "identity-provider.pem"]
    assert trusted.pem.count("-----BEGIN CERTIFICATE-----") == 2
    # Each trusted file's fingerprint is the SHA-256 of its PEM text as the read
    # loads it, so a read of the folder now can be told from a loaded set file by
    # file, not only by name.
    assert set(trusted.fingerprints) == {"git-server.crt", "identity-provider.pem"}
    for name in trusted.trusted_files:
        expected = hashlib.sha256(
            (folder / name).read_text(encoding="ascii").strip().encode("ascii")
        ).hexdigest()
        assert trusted.fingerprints[name] == expected, name
    assert any("notes.txt is ignored" in problem.reason for problem in trusted.problems)
    assert any(
        "broken.pem holds no PEM certificate" in problem.reason
        and "openssl x509" in problem.reason
        for problem in trusted.problems
    )
    assert not any(".hidden" in problem.reason for problem in trusted.problems)
    # Each problem names its file and the stable code of its reason, and carries no
    # error report id yet: a read states the folder, the reports are a start's.
    assert {(problem.file_name, problem.code) for problem in trusted.problems} == {
        ("notes.txt", FILE_IGNORED_CODE),
        ("broken.pem", FILE_WITHOUT_PEM_CERTIFICATE_CODE),
    }
    assert all(problem.error_report_id is None for problem in trusted.problems)
    # The context trusts both, on top of the system's store. The count is read
    # in a fresh interpreter with the injection undone, because truststore's
    # SSLContext -- every context in this process, from the injection at the
    # control plane package's start (issue #350's backstop) -- cannot list the
    # certificates it verifies with: get_ca_certs raises NotImplementedError.
    # With the original class back for a moment, the count is the difference the
    # folder makes: the system's store alone, and the system's store plus the
    # folder's two certificates. The fresh interpreter is a process that never
    # ran a lifespan, so its ssl_context loads the folder at its first use, as
    # a test's or a script's would.
    answer = subprocess.run(
        [
            sys.executable,
            "-c",
            "import ssl\n"
            "import control_plane\n"
            "import truststore\n"
            "truststore.extract_from_ssl()\n"
            "from control_plane.trusted_certificate_authorities import ssl_context\n"
            "system_store_alone = len(ssl.create_default_context().get_ca_certs())\n"
            "print(len(ssl_context().get_ca_certs()) - system_store_alone)\n",
        ],
        capture_output=True,
        text=True,
        cwd=Path(control_plane.__file__).resolve().parents[1],
        check=False,
        env={**os.environ, "TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY": str(folder)},
    )
    assert answer.returncode == 0, f"the exit was {answer.returncode}: {answer.stderr}"
    assert answer.stdout.strip() == "2", (
        f"the folder added {answer.stdout!r} certificates on top of the system's "
        f"store: {answer.stderr}"
    )


def test_a_missing_folder_trusts_nothing_and_says_so(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(tmp_path / "absent"))
    trusted = read_trusted_certificate_authorities_now()
    assert trusted.folder_present is False
    assert trusted.pem == ""
    assert trusted.fingerprints == {}
    assert trusted.problems == []


def test_the_loaded_set_is_the_start_s_until_the_next_start(tmp_path, monkeypatch) -> None:
    folder = _folder(tmp_path, monkeypatch)
    first, _ = _write_certificate(tmp_path / "a")
    (folder / "authority.pem").write_bytes(first.read_bytes())

    # A process that has not loaded the set -- no lifespan ran, as in a test or a
    # script -- gets it loaded at the first use, so nothing breaks.
    loaded = loaded_trusted_certificate_authorities()
    assert loaded.trusted_files == ["authority.pem"]

    # The operator copies a second file in: the loaded set stays the start's,
    # never the folder's now, until the next start (decision C6).
    second, _ = _write_certificate(tmp_path / "b")
    (folder / "proxy-ca.crt").write_bytes(second.read_bytes())
    assert loaded_trusted_certificate_authorities() == loaded
    assert read_trusted_certificate_authorities_now().trusted_files == [
        "authority.pem",
        "proxy-ca.crt",
    ]

    # The restart, which the test performs as the start would: the load reads the
    # folder again, and only then does the process's set change.
    reloaded = load_trusted_certificate_authorities_at_start()
    assert reloaded.trusted_files == ["authority.pem", "proxy-ca.crt"]
    assert loaded_trusted_certificate_authorities() is reloaded


def test_the_load_logs_every_trusted_file_and_the_count(
    tmp_path, monkeypatch, caplog
) -> None:
    folder = _folder(tmp_path, monkeypatch)
    first, _ = _write_certificate(tmp_path / "a")
    second, _ = _write_certificate(tmp_path / "b")
    (folder / "corp-root-ca.pem").write_bytes(first.read_bytes())

    with caplog.at_level(logging.INFO, logger="uvicorn.error"):
        loaded = load_trusted_certificate_authorities_at_start()
    assert loaded.trusted_files == ["corp-root-ca.pem"]
    assert (
        "Trusting 1 certificate authority from "
        "/etc/onprem-ai/trusted-certificate-authorities/: "
        "corp-root-ca.pem" in caplog.text
    )

    (folder / "proxy-ca.crt").write_bytes(second.read_bytes())
    with caplog.at_level(logging.INFO, logger="uvicorn.error"):
        loaded = load_trusted_certificate_authorities_at_start()
    assert loaded.trusted_files == ["corp-root-ca.pem", "proxy-ca.crt"]
    assert (
        "Trusting 2 certificate authorities from "
        "/etc/onprem-ai/trusted-certificate-authorities/: "
        "corp-root-ca.pem, proxy-ca.crt" in caplog.text
    )

    # A start with an empty folder logs the count zero and names no file.
    (folder / "corp-root-ca.pem").unlink()
    (folder / "proxy-ca.crt").unlink()
    with caplog.at_level(logging.INFO, logger="uvicorn.error"):
        load_trusted_certificate_authorities_at_start()
    assert (
        "Trusting 0 certificate authorities from /etc/onprem-ai/trusted-certificate-authorities/"
        in caplog.text
    )


# -- the reports for the files the folder holds that cannot be used (decision E7) ----


async def test_an_unusable_file_at_start_writes_one_report_with_the_next_step(
    tmp_path, monkeypatch, error_report_store
) -> None:
    """A file the control plane cannot use is an expected error: one report whose
    message is the operator layout -- the reader's reason split into the first
    line and the Cause lines, then the next step as numbered Fix steps (the
    concrete command and the restart), and that the other files are still
    trusted. The message names no internal component. A valid file next to it
    stays trusted."""
    folder = _folder(tmp_path, monkeypatch)
    certificate, _ = _write_certificate(tmp_path / "a")
    (folder / "corp-root-ca.pem").write_bytes(certificate.read_bytes())
    (folder / "proxy-ca.der").write_bytes(b"not a pem file")

    load_trusted_certificate_authorities_at_start()
    await report_unusable_trusted_certificate_authorities()
    await drain_seed_tasks()

    async with error_report_store() as session:
        reports = await list_error_reports(session)
    assert len(reports) == 1
    report = reports[0]
    assert report.error.code == FILE_IGNORED_CODE
    assert report.involved_object_ids == {"file_name": "proxy-ca.der"}
    message = report.error.message
    assert_is_operator_layout(message)
    # What happened and why: the reader's reason, its first clause the first line
    # and its remainder the Cause lines.
    assert message.split("\n")[0] == (
        "/etc/onprem-ai/trusted-certificate-authorities/proxy-ca.der is ignored."
    )
    assert "only files ending in .pem or .crt are read" in message
    assert "The other files in the folder are still trusted." in message
    # The Fix steps: one exact command, then the restart that applies it (C6, E7).
    assert (
        "sudo openssl x509 -inform der -in "
        "/etc/onprem-ai/trusted-certificate-authorities/proxy-ca.der -out "
        "/etc/onprem-ai/trusted-certificate-authorities/proxy-ca.pem" in message
    )
    assert "sudo onprem-ai-ctl restart" in message
    # The message names no internal component, only what an operator can act on.
    for internal in (
        "backend",
        "server",
        "management stream",
        "lifecycle manager",
        "compute device",
        "reconciler",
        "outbox",
    ):
        assert internal not in message.lower(), internal
    # The valid file next to it stays trusted, and the loaded set keeps the report
    # id per problem, so a later view can link the file to its report.
    loaded = loaded_trusted_certificate_authorities()
    assert loaded.trusted_files == ["corp-root-ca.pem"]
    assert [problem.error_report_id for problem in loaded.problems] == [
        report.error_report_id
    ]


async def test_the_report_message_is_logged_with_its_report_id(
    tmp_path, monkeypatch, error_report_store, caplog
) -> None:
    """The log line is the one surface that shows the message without the answer's
    report-id field, so it is the one that carries the Report line with the id;
    the message stored in the report carries none, because a report does not cite
    itself."""
    folder = _folder(tmp_path, monkeypatch)
    (folder / "proxy-ca.der").write_bytes(b"not a pem file")

    load_trusted_certificate_authorities_at_start()
    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        await report_unusable_trusted_certificate_authorities()
        await drain_seed_tasks()

    async with error_report_store() as session:
        reports = await list_error_reports(session)
    assert len(reports) == 1
    assert "Report:" not in reports[0].error.message

    logged = next(
        record.getMessage()
        for record in caplog.records
        if record.getMessage().startswith("/etc/onprem-ai/trusted-certificate-authorities/")
    )
    assert_is_operator_layout(logged)
    assert logged.split("\n")[-1] == f"Report:  {reports[0].error_report_id}"


async def test_a_file_with_a_pem_name_that_holds_no_pem_certificate_gets_the_exact_command(
    tmp_path, monkeypatch, error_report_store
) -> None:
    """The next step is one exact command the operator can run (decision E7): a file
    whose name already ends in .pem, but that holds no PEM certificate, gets the
    openssl command with its own name and an output name that differs from it,
    then the removal and the restart, each its own numbered step. The message
    names no internal component."""
    folder = _folder(tmp_path, monkeypatch)
    (folder / "proxy-ca.pem").write_bytes(b"DER bytes under a pem name")

    load_trusted_certificate_authorities_at_start()
    await report_unusable_trusted_certificate_authorities()
    await drain_seed_tasks()

    async with error_report_store() as session:
        reports = await list_error_reports(session)
    assert len(reports) == 1
    assert reports[0].error.code == FILE_WITHOUT_PEM_CERTIFICATE_CODE
    message = reports[0].error.message
    assert_is_operator_layout(message)
    # What happened and why: the reader's reason, kept as it is, with the PEM
    # marker the file lacks.
    assert message.split("\n")[0] == (
        "/etc/onprem-ai/trusted-certificate-authorities/proxy-ca.pem holds no PEM certificate."
    )
    assert "-----BEGIN CERTIFICATE-----" in message
    # The Fix steps: the exact command with this file's name, an output name that
    # differs from it, the removal of the original, then the restart that applies
    # the change (C6, E7).
    assert (
        "sudo openssl x509 -inform der -in "
        "/etc/onprem-ai/trusted-certificate-authorities/proxy-ca.pem -out "
        "/etc/onprem-ai/trusted-certificate-authorities/proxy-ca-pem.pem" in message
    )
    assert (
        "Remove the original file: sudo rm "
        "/etc/onprem-ai/trusted-certificate-authorities/proxy-ca.pem" in message
    )
    assert "sudo onprem-ai-ctl restart" in message
    assert "The other files in the folder are still trusted." in message
    # The message names no internal component, only what an operator can act on.
    for internal in (
        "backend",
        "server",
        "management stream",
        "lifecycle manager",
        "compute device",
        "reconciler",
        "outbox",
    ):
        assert internal not in message.lower(), internal


async def test_the_same_file_at_the_next_start_joins_its_report(
    tmp_path, monkeypatch, error_report_store
) -> None:
    """One report per file and reason, across starts (decision E7): a real restart
    comes minutes or days after the start before it, so the repeat joins the report
    the earlier start wrote however long ago that report last occurred -- the
    sixty-second window that coalesces a streak of failures does not apply -- and
    the repeat is counted on it, never a second row."""
    folder = _folder(tmp_path, monkeypatch)
    (folder / "proxy-ca.der").write_bytes(b"not a pem file")

    load_trusted_certificate_authorities_at_start()
    first = await report_unusable_trusted_certificate_authorities()
    await drain_seed_tasks()

    # A day passes before the next start: the report's last occurrence now lies
    # outside the sixty-second window, where a streak of failures ends and a repeat
    # writes a report of its own.
    async with error_report_store() as session:
        row = (
            await session.scalars(
                select(ErrorReportRow).where(
                    ErrorReportRow.error_report_id == first[0]
                )
            )
        ).one()
        row.last_occurred_at -= timedelta(days=1)
        await session.commit()

    # The next start, which the test performs as the start would: the same file,
    # still unusable, a day later.
    load_trusted_certificate_authorities_at_start()
    second = await report_unusable_trusted_certificate_authorities()
    await drain_seed_tasks()
    assert second == first

    async with error_report_store() as session:
        reports = await list_error_reports(session)
    assert [report.error_report_id for report in reports] == first
    assert reports[0].occurrence_count == 2


async def test_a_file_whose_problem_changed_gets_a_report_of_its_own(
    tmp_path, monkeypatch, error_report_store
) -> None:
    """The reason is part of what makes a problem its own: a file the operator makes
    readable, but that still holds no certificate, gets a new report at the next
    start, never a repeat counted on the report whose message no longer says what
    is wrong."""
    if os.geteuid() == 0:
        pytest.skip("root ignores file permissions, so the file would be readable")
    folder = _folder(tmp_path, monkeypatch)
    unreadable = folder / "proxy-ca.pem"
    unreadable.write_bytes(b"anything at all")
    unreadable.chmod(0o000)

    load_trusted_certificate_authorities_at_start()
    await report_unusable_trusted_certificate_authorities()
    await drain_seed_tasks()

    async with error_report_store() as session:
        reports = await list_error_reports(session)
    # The message is the operator layout: the reader's reason with the original
    # error text kept in the Cause lines, and the next step as one exact command
    # -- the chmod with the file's path in the folder -- then the restart that
    # applies it (decision E7).
    assert len(reports) == 1
    message = reports[0].error.message
    assert_is_operator_layout(message)
    assert message.split("\n")[0] == (
        "/etc/onprem-ai/trusted-certificate-authorities/proxy-ca.pem cannot be read."
    )
    assert "PermissionError" in message
    assert (
        "sudo chmod 0644 /etc/onprem-ai/trusted-certificate-authorities/proxy-ca.pem"
        in message
    )
    assert "sudo onprem-ai-ctl restart" in message

    unreadable.chmod(0o644)
    load_trusted_certificate_authorities_at_start()
    await report_unusable_trusted_certificate_authorities()
    await drain_seed_tasks()

    async with error_report_store() as session:
        reports = await list_error_reports(session)
    assert {report.error.code for report in reports} == {
        FILE_UNREADABLE_CODE,
        FILE_WITHOUT_PEM_CERTIFICATE_CODE,
    }
    assert all(report.occurrence_count == 1 for report in reports)
    assert {report.involved_object_ids["file_name"] for report in reports} == {
        "proxy-ca.pem"
    }


async def test_a_folder_that_cannot_be_read_writes_one_report(
    tmp_path, monkeypatch, error_report_store
) -> None:
    """The folder itself, unreadable, is one problem with one report: no certificate
    authority of the operator's is trusted, and the next step says how to make the
    folder listable again and to restart."""
    if os.geteuid() == 0:
        pytest.skip("root ignores directory permissions, so the folder would be listable")
    folder = _folder(tmp_path, monkeypatch)
    folder.chmod(0o000)
    try:
        load_trusted_certificate_authorities_at_start()
        await report_unusable_trusted_certificate_authorities()
        await drain_seed_tasks()

        async with error_report_store() as session:
            reports = await list_error_reports(session)
        assert len(reports) == 1
        assert reports[0].error.code == FOLDER_UNREADABLE_CODE
        assert reports[0].involved_object_ids == {}
        message = reports[0].error.message
        assert_is_operator_layout(message)
        # The reader's reason with the original error text kept, and the
        # consequence: nothing of the operator's is trusted until the folder can
        # be read -- so the message says nothing about other files.
        assert message.split("\n")[0] == (
            "The folder /etc/onprem-ai/trusted-certificate-authorities/ cannot be read."
        )
        assert "no certificate authority of yours is trusted until it can" in message
        assert "The other files in the folder are still trusted." not in message
        assert "sudo chmod 0755 /etc/onprem-ai/trusted-certificate-authorities/" in message
        assert "sudo onprem-ai-ctl restart" in message
    finally:
        folder.chmod(0o755)


async def test_the_written_report_ids_do_not_make_an_unchanged_folder_read_as_changed(
    tmp_path, monkeypatch, error_report_store
) -> None:
    """The report ids a start writes are this process's, not files in the folder:
    the comparison that says when a restart would change the trust ignores them, so
    an operator with an unchanged folder is not told to restart."""
    folder = _folder(tmp_path, monkeypatch)
    (folder / "proxy-ca.der").write_bytes(b"not a pem file")
    load_trusted_certificate_authorities_at_start()
    await report_unusable_trusted_certificate_authorities()
    await drain_seed_tasks()

    assert read_trusted_certificate_authorities_now().same_folder(
        loaded_trusted_certificate_authorities()
    )
    (folder / "another-ca.der").write_bytes(b"not a pem file either")
    assert not read_trusted_certificate_authorities_now().same_folder(
        loaded_trusted_certificate_authorities()
    )


# -- rule 3: the folder's and each file's mode, owner, kind and size ---------------
#
# The same cases as the shared Go reader's tests (trustedauthorities/folder_test.go).


_FOLDER_ON_THE_MACHINE = "/etc/onprem-ai/trusted-certificate-authorities/"


def _messages_of(trusted) -> dict[str, str]:
    """Each problem's report message, by its code."""
    return {
        problem.code: trust_module._problem_report_message(problem)
        for problem in trusted.problems
    }


def test_a_folder_others_may_write_trusts_no_file(tmp_path, monkeypatch) -> None:
    folder = _folder(tmp_path, monkeypatch)
    certificate, _ = _write_certificate(tmp_path / "a")
    (folder / "root.pem").write_bytes(certificate.read_bytes())
    folder.chmod(0o777)

    trusted = read_trusted_certificate_authorities_now()

    assert trusted.folder_present is True
    assert trusted.trusted_files == []
    assert trusted.pem == ""
    assert [(problem.file_name, problem.code) for problem in trusted.problems] == [
        (None, FOLDER_WRITABLE_BY_OTHERS_CODE)
    ]
    message = _messages_of(trusted)[FOLDER_WRITABLE_BY_OTHERS_CODE]
    assert_is_operator_layout(message)
    assert message.split("\n")[0] == f"{_FOLDER_ON_THE_MACHINE} is writable by other users."
    assert "mode 0777" in message
    assert "no certificate authority of yours is trusted" in message
    assert "The other files in the folder are still trusted." not in message
    assert f"sudo chmod 0755 {_FOLDER_ON_THE_MACHINE}" in message
    assert "sudo onprem-ai-ctl restart" in message


def test_a_group_writable_folder_trusts_no_file(tmp_path, monkeypatch) -> None:
    folder = _folder(tmp_path, monkeypatch)
    certificate, _ = _write_certificate(tmp_path / "a")
    (folder / "root.pem").write_bytes(certificate.read_bytes())
    folder.chmod(0o775)

    trusted = read_trusted_certificate_authorities_now()

    assert trusted.trusted_files == []
    assert [problem.code for problem in trusted.problems] == [FOLDER_WRITABLE_BY_OTHERS_CODE]


def test_a_file_others_may_write_is_refused_and_the_rest_are_trusted(
    tmp_path, monkeypatch
) -> None:
    folder = _folder(tmp_path, monkeypatch)
    first, _ = _write_certificate(tmp_path / "a")
    second, _ = _write_certificate(tmp_path / "b")
    (folder / "root.pem").write_bytes(first.read_bytes())
    writable = folder / "writable.pem"
    writable.write_bytes(second.read_bytes())
    writable.chmod(0o666)
    group_writable = folder / "group-writable.crt"
    group_writable.write_bytes(second.read_bytes())
    group_writable.chmod(0o664)

    trusted = read_trusted_certificate_authorities_now()

    assert trusted.trusted_files == ["root.pem"]
    assert {(problem.file_name, problem.code) for problem in trusted.problems} == {
        ("writable.pem", FILE_WRITABLE_BY_OTHERS_CODE),
        ("group-writable.crt", FILE_WRITABLE_BY_OTHERS_CODE),
    }
    problem = next(p for p in trusted.problems if p.file_name == "writable.pem")
    message = trust_module._problem_report_message(problem)
    assert_is_operator_layout(message)
    assert message.split("\n")[0] == (
        f"{_FOLDER_ON_THE_MACHINE}writable.pem is writable by other users."
    )
    assert "mode 0666" in message
    assert f"sudo chmod 0644 {_FOLDER_ON_THE_MACHINE}writable.pem" in message
    assert "The other files in the folder are still trusted." in message
    assert "sudo onprem-ai-ctl restart" in message


def test_a_file_whose_owner_is_not_the_folder_s_is_refused(tmp_path, monkeypatch) -> None:
    """Every file a test writes is the test user's, like its folder, so the owner
    the reader sees is changed for one file: the reader's one owner function."""
    folder = _folder(tmp_path, monkeypatch)
    first, _ = _write_certificate(tmp_path / "a")
    second, _ = _write_certificate(tmp_path / "b")
    (folder / "root.pem").write_bytes(first.read_bytes())
    (folder / "someone-else.pem").write_bytes(second.read_bytes())
    real_owner_of = trust_module._owner_of

    def owner_of(path: Path, status: os.stat_result) -> int:
        if path.name == "someone-else.pem":
            return 4242
        return real_owner_of(path, status)

    monkeypatch.setattr(trust_module, "_owner_of", owner_of)

    trusted = read_trusted_certificate_authorities_now()

    assert trusted.trusted_files == ["root.pem"]
    assert [(problem.file_name, problem.code) for problem in trusted.problems] == [
        ("someone-else.pem", FILE_OWNER_DIFFERS_CODE)
    ]
    message = _messages_of(trusted)[FILE_OWNER_DIFFERS_CODE]
    assert_is_operator_layout(message)
    assert message.split("\n")[0] == (
        f"{_FOLDER_ON_THE_MACHINE}someone-else.pem belongs to another user than the folder."
    )
    assert f"user id 4242, the folder's is user id {os.getuid()}" in message
    assert (
        f"sudo chown --reference={_FOLDER_ON_THE_MACHINE} "
        f"{_FOLDER_ON_THE_MACHINE}someone-else.pem"
    ) in message


def test_a_link_in_the_folder_is_not_followed(tmp_path, monkeypatch) -> None:
    folder = _folder(tmp_path, monkeypatch)
    certificate, _ = _write_certificate(tmp_path / "elsewhere")
    (folder / "linked.pem").symlink_to(certificate)
    (folder / "folder.crt").mkdir()

    trusted = read_trusted_certificate_authorities_now()

    assert trusted.trusted_files == []
    assert {(problem.file_name, problem.code) for problem in trusted.problems} == {
        ("linked.pem", FILE_NOT_REGULAR_CODE),
        ("folder.crt", FILE_NOT_REGULAR_CODE),
    }
    problem = next(p for p in trusted.problems if p.file_name == "linked.pem")
    message = trust_module._problem_report_message(problem)
    assert_is_operator_layout(message)
    assert message.split("\n")[0] == (
        f"{_FOLDER_ON_THE_MACHINE}linked.pem is not a regular file."
    )
    assert (
        f"sudo cp --remove-destination <the PEM file> {_FOLDER_ON_THE_MACHINE}linked.pem"
        in message
    )


def test_a_file_larger_than_one_mebibyte_is_refused_unread(tmp_path, monkeypatch) -> None:
    folder = _folder(tmp_path, monkeypatch)
    certificate, _ = _write_certificate(tmp_path / "a")
    pem = certificate.read_bytes()
    (folder / "large.pem").write_bytes(pem + b"\n" * (MAXIMUM_FILE_SIZE + 1 - len(pem)))
    (folder / "at-the-limit.pem").write_bytes(pem + b"\n" * (MAXIMUM_FILE_SIZE - len(pem)))

    trusted = read_trusted_certificate_authorities_now()

    assert trusted.trusted_files == ["at-the-limit.pem"]
    assert [(problem.file_name, problem.code) for problem in trusted.problems] == [
        ("large.pem", FILE_TOO_LARGE_CODE)
    ]
    message = _messages_of(trusted)[FILE_TOO_LARGE_CODE]
    assert_is_operator_layout(message)
    assert message.split("\n")[0] == f"{_FOLDER_ON_THE_MACHINE}large.pem is too large."
    assert f"{MAXIMUM_FILE_SIZE + 1} bytes" in message


def test_a_folder_that_is_a_file_is_refused(tmp_path, monkeypatch) -> None:
    path = tmp_path / "trusted-certificate-authorities"
    path.write_text("x")
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(path))

    trusted = read_trusted_certificate_authorities_now()

    assert trusted.folder_present is True
    assert trusted.trusted_files == []
    assert [(problem.file_name, problem.code) for problem in trusted.problems] == [
        (None, FOLDER_NOT_A_FOLDER_CODE)
    ]
    message = _messages_of(trusted)[FOLDER_NOT_A_FOLDER_CODE]
    assert_is_operator_layout(message)
    assert message.split("\n")[0] == f"{_FOLDER_ON_THE_MACHINE} is not a folder."
    assert f"sudo install -d -m 0755 {_FOLDER_ON_THE_MACHINE}" in message


def test_a_linked_folder_is_followed(tmp_path, monkeypatch) -> None:
    """A symbolic link in the folder's place is how an operator keeps the files
    elsewhere (decision A3): the folder is followed, its files are not."""
    elsewhere = tmp_path / "elsewhere"
    elsewhere.mkdir(mode=0o755)
    certificate, _ = _write_certificate(tmp_path / "a")
    (elsewhere / "root.pem").write_bytes(certificate.read_bytes())
    linked = tmp_path / "trusted-certificate-authorities"
    linked.symlink_to(elsewhere)
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(linked))

    assert read_trusted_certificate_authorities_now().trusted_files == ["root.pem"]


async def test_a_refused_file_at_start_writes_its_report(
    tmp_path, monkeypatch, error_report_store
) -> None:
    """A file refused by rule 3 is an expected error like every other unusable
    file: one report with its own code, the file named."""
    folder = _folder(tmp_path, monkeypatch)
    certificate, _ = _write_certificate(tmp_path / "a")
    writable = folder / "writable.pem"
    writable.write_bytes(certificate.read_bytes())
    writable.chmod(0o666)

    load_trusted_certificate_authorities_at_start()
    await report_unusable_trusted_certificate_authorities()
    await drain_seed_tasks()

    async with error_report_store() as session:
        reports = await list_error_reports(session)
    assert [report.error.code for report in reports] == [FILE_WRITABLE_BY_OTHERS_CODE]
    assert reports[0].involved_object_ids == {"file_name": "writable.pem"}
    assert_is_operator_layout(reports[0].error.message)


def test_the_retired_settings_are_reported_with_where_the_file_belongs() -> None:
    configured = Settings.model_validate(
        {"OIDC_CA_BUNDLE_FILE": "/etc/onprem-ai/identity-provider-ca.pem", "CATALOG_GIT_CA_BUNDLE_FILE": "/x.pem"}
    )
    lines = retired_settings_in_use(configured)
    assert len(lines) == 2
    assert all("no longer read" in line and "trusted-certificate-authorities/" in line for line in lines)
    assert "OIDC_CA_BUNDLE_FILE is set (/etc/onprem-ai/identity-provider-ca.pem)" in lines[0]
    assert retired_settings_in_use(Settings.model_validate({})) == []


def test_a_retired_setting_does_not_stop_the_start(caplog) -> None:
    from control_plane.single_sign_on_settings import verify_deployment_single_sign_on_settings

    configured = Settings.model_validate({"OIDC_CA_BUNDLE_FILE": "/nowhere/ca.pem"})
    verify_deployment_single_sign_on_settings(configured)
    assert "OIDC_CA_BUNDLE_FILE is set (/nowhere/ca.pem) but no longer read" in caplog.text


@contextmanager
def _discovery_server(tmp_path: Path) -> Iterator[tuple[str, Path]]:
    """An identity provider's discovery document over HTTPS with a private certificate."""
    certificate, key = _write_certificate(tmp_path / "provider")
    port_holder: dict[str, int] = {}

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self) -> None:  # noqa: N802 -- the base class's name
            issuer = f"https://127.0.0.1:{port_holder['port']}"
            body = json.dumps(
                {
                    "issuer": issuer,
                    "authorization_endpoint": f"{issuer}/authorize",
                    "token_endpoint": f"{issuer}/token",
                    "jwks_uri": f"{issuer}/keys",
                }
            ).encode()
            self.send_response(200)
            self.send_header("content-type", "application/json")
            self.send_header("content-length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, format: str, *args: object) -> None:  # noqa: A002
            return

    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certificate, key)
    server = TLSThreadingHTTPServer(("127.0.0.1", 0), Handler, context)
    port_holder["port"] = server.server_address[1]
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"https://127.0.0.1:{port_holder['port']}", certificate
    finally:
        server.shutdown()
        server.server_close()


async def test_the_identity_provider_is_trusted_after_the_restart(
    tmp_path, monkeypatch
) -> None:
    folder = _folder(tmp_path, monkeypatch)
    with _discovery_server(tmp_path) as (issuer, certificate):
        client_source = IdentityProviderClient()
        untrusted = await client_source.client_for(issuer, "___probe___-client", "___probe___-secret")
        with pytest.raises(Exception) as refusal:
            await untrusted.load_server_metadata()
        assert "CERTIFICATE_VERIFY_FAILED" in str(refusal.value)

        # The operator copies the file in. Nothing changes until the restart: the
        # control plane keeps the set it loaded at start (decision C6), and the
        # same client answers the next sign-in.
        (folder / "identity-provider.pem").write_bytes(certificate.read_bytes())
        same = await client_source.client_for(issuer, "___probe___-client", "___probe___-secret")
        assert same is untrusted
        with pytest.raises(Exception) as still_refused:
            await same.load_server_metadata()
        assert "CERTIFICATE_VERIFY_FAILED" in str(still_refused.value)

        # The restart, which the test performs as the start would: the load reads
        # the folder again, and the next client trusts the file.
        load_trusted_certificate_authorities_at_start()
        trusted = await client_source.client_for(issuer, "___probe___-client", "___probe___-secret")
        assert trusted is not untrusted
        metadata = await trusted.load_server_metadata()
        assert metadata["issuer"] == issuer
