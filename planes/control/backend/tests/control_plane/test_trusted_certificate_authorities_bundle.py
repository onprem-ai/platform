"""The one-shot shared trust bundle writer and its readiness marker.

The bundle contains the system roots and every usable operator certificate. An
unusable operator file is named and skipped. A missing or incomplete bundle is a
start failure. The marker is the set of operator certificates in the complete
bundle, not the files or certificates one answering control-plane process loaded.
"""

import asyncio
import logging
import subprocess
import sys
from datetime import UTC, datetime
from pathlib import Path

import pytest
from cryptography.hazmat.primitives import hashes

from control_plane.config import settings
from control_plane.trusted_certificate_authorities_bundle import (
    _read_trusted_certificate_authorities_bundle_marker_now,
    TrustedCertificateAuthoritiesBundleWriteError,
    main,
    read_trusted_certificate_authorities_bundle_marker,
    write_trusted_certificate_authorities_bundle,
)
from tests.control_plane.operator_certificate_support import OperatorCertificateAuthority
from tests.control_plane.operator_message_support import assert_is_operator_layout


def _inputs(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> tuple[Path, Path, Path]:
    folder = tmp_path / "trusted-certificate-authorities"
    folder.mkdir()
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(folder))
    system_file = tmp_path / "system.pem"
    system_file.write_text("___probe___ system roots\n", encoding="ascii")
    bundle_directory = tmp_path / "bundle"
    return folder, system_file, bundle_directory


def _marker_lines(started_at: datetime, *fingerprints: str) -> str:
    return "".join(
        [f"started_at={started_at.isoformat()}\n"]
        + [f"certificate_sha256_fingerprint={fingerprint}\n" for fingerprint in fingerprints]
    )


async def test_the_writer_merges_roots_and_usable_certificates_then_marks_them_ready(
    tmp_path, monkeypatch, caplog
) -> None:
    folder, system_file, bundle_directory = _inputs(tmp_path, monkeypatch)
    operator = OperatorCertificateAuthority()
    (folder / "root.pem").write_text(operator.root_pem, encoding="ascii")
    (folder / "intermediate.crt").write_text(operator.intermediate_pem(), encoding="ascii")
    (folder / "broken.pem").write_text("no certificate", encoding="ascii")
    caplog.set_level(logging.INFO)

    await write_trusted_certificate_authorities_bundle(bundle_directory, system_file)

    bundle = (bundle_directory / "ca-bundle.pem").read_text(encoding="ascii")
    assert bundle.startswith("___probe___ system roots\n")
    assert operator.root_pem in bundle
    assert operator.intermediate_pem() in bundle
    assert "no certificate" not in bundle
    assert (bundle_directory / "ca-bundle.pem").stat().st_mode & 0o777 == 0o644
    assert (bundle_directory / "ca-bundle.ready").stat().st_mode & 0o777 == 0o644
    assert not list(bundle_directory.glob("*.partial"))
    marker = await read_trusted_certificate_authorities_bundle_marker(
        bundle_directory / "ca-bundle.ready"
    )
    assert marker is not None
    assert marker.started_at.tzinfo is not None
    assert marker.certificate_sha256_fingerprints == {
        operator.root.fingerprint(hashes.SHA256()).hex(),
        operator.intermediate.fingerprint(hashes.SHA256()).hex(),
    }
    assert "Trusting certificate authority file root.pem" in caplog.text
    assert "Trusting 2 certificate authorities" in caplog.text
    assert "broken.pem" in caplog.text
    assert "holds no PEM certificate" in caplog.text


async def test_the_writer_accepts_an_absent_folder_and_an_empty_system_file_is_fatal(
    tmp_path, monkeypatch, capsys
) -> None:
    folder, system_file, bundle_directory = _inputs(tmp_path, monkeypatch)
    folder.rmdir()
    await write_trusted_certificate_authorities_bundle(bundle_directory, system_file)
    assert (bundle_directory / "ca-bundle.pem").read_text(encoding="ascii") == (
        "___probe___ system roots\n"
    )
    marker = await read_trusted_certificate_authorities_bundle_marker(
        bundle_directory / "ca-bundle.ready"
    )
    assert marker is not None
    assert marker.certificate_sha256_fingerprints == frozenset()

    system_file.write_text("", encoding="ascii")
    monkeypatch.setattr(
        "control_plane.trusted_certificate_authorities_bundle.SYSTEM_CERTIFICATE_AUTHORITIES_FILE",
        system_file,
    )
    monkeypatch.setattr(
        "control_plane.trusted_certificate_authorities_bundle.BUNDLE_DIRECTORY", bundle_directory
    )
    assert await asyncio.to_thread(main, []) == 1
    error = capsys.readouterr().err
    assert_is_operator_layout(error)
    assert "system certificate file" in error
    assert "is empty" in error


async def test_the_writer_does_not_publish_a_bundle_it_cannot_write(tmp_path, monkeypatch) -> None:
    folder, system_file, bundle_directory = _inputs(tmp_path, monkeypatch)
    (folder / "proxy.pem").write_text(OperatorCertificateAuthority().root_pem, encoding="ascii")
    bundle_directory.mkdir()
    (bundle_directory / "ca-bundle.pem.partial").mkdir()
    with pytest.raises(RuntimeError) as caught:
        await write_trusted_certificate_authorities_bundle(bundle_directory, system_file)
    assert_is_operator_layout(str(caught.value))
    assert "Cannot write" in str(caught.value)
    assert "IsADirectoryError" in str(caught.value)
    assert not (bundle_directory / "ca-bundle.pem").exists()
    assert not (bundle_directory / "ca-bundle.ready").exists()
    # The half-written marker is taken away; the partial bundle here is a directory,
    # not a file, so it stays and nothing else is removed.
    assert not (bundle_directory / "ca-bundle.ready.partial").exists()
    assert (bundle_directory / "ca-bundle.pem.partial").is_dir()


async def test_a_bundle_directory_that_cannot_be_created_is_an_operator_message(
    tmp_path, monkeypatch
) -> None:
    """A volume the writer cannot create its directory in fails with the operator
    layout and the volume fix, never a bare traceback."""
    _folder, system_file, _bundle_directory = _inputs(tmp_path, monkeypatch)
    not_a_directory = tmp_path / "___probe___ a file"
    not_a_directory.write_text("", encoding="ascii")
    with pytest.raises(TrustedCertificateAuthoritiesBundleWriteError) as caught:
        await write_trusted_certificate_authorities_bundle(not_a_directory / "bundle", system_file)
    message = str(caught.value)
    assert_is_operator_layout(message)
    assert "NotADirectoryError" in message or "FileExistsError" in message
    assert "trusted-certificate-authorities-bundle volume is writable" in message


async def test_the_marker_uses_certificate_identities_not_file_names(tmp_path) -> None:
    ready_file = tmp_path / "ca-bundle.ready"
    first = "a" * 64
    second = "b" * 64
    started_at = datetime(2026, 1, 2, 3, 4, 5, tzinfo=UTC)
    ready_file.write_text(_marker_lines(started_at, second, first), encoding="ascii")
    marker = await read_trusted_certificate_authorities_bundle_marker(ready_file)
    assert marker is not None
    assert marker.started_at == started_at
    assert marker.certificate_sha256_fingerprints == {first, second}


@pytest.mark.parametrize(
    "marker_text",
    [
        "",
        "not-a-start-time\n",
        "started_at=not-a-time\n",
        "started_at=2026-01-02T03:04:05\n",
        f"started_at={datetime(2026, 1, 2, tzinfo=UTC).isoformat()}\nwrong=value\n",
        f"started_at={datetime(2026, 1, 2, tzinfo=UTC).isoformat()}\n"
        "certificate_sha256_fingerprint=not-a-sha256\n",
    ],
)
def test_a_malformed_marker_requires_a_restart(tmp_path, marker_text, caplog) -> None:
    ready_file = tmp_path / "ca-bundle.ready"
    ready_file.write_text(marker_text, encoding="ascii")
    caplog.set_level(logging.WARNING)
    assert _read_trusted_certificate_authorities_bundle_marker_now(ready_file) is None
    assert str(ready_file) in caplog.text


async def test_a_missing_or_unreadable_marker_requires_a_restart(tmp_path, caplog) -> None:
    ready_file = tmp_path / "ca-bundle.ready"
    assert await read_trusted_certificate_authorities_bundle_marker(ready_file) is None
    assert caplog.text == ""
    ready_file.write_bytes(b"\xff")
    caplog.set_level(logging.WARNING)
    assert await read_trusted_certificate_authorities_bundle_marker(ready_file) is None
    assert "UnicodeDecodeError" in caplog.text
    assert "a restart is required" in caplog.text


def test_the_writer_command_help_names_the_inputs_and_publication() -> None:
    result = subprocess.run(
        [sys.executable, "-m", "control_plane.trusted_certificate_authorities_bundle", "--help"],
        check=False,
        capture_output=True,
        text=True,
    )
    assert result.returncode == 0, result.stderr
    help_text = " ".join(result.stdout.split())
    # A newcomer reads from the help alone what is read, what is written and where,
    # what happens to a bad file, and what a failure stops (the cold read).
    for fact in (
        "/etc/ssl/certs/ca-certificates.crt",
        "trusted-certificate-authorities/",
        "ca-bundle.pem",
        "ca-bundle.ready",
        "/var/lib/onprem-ai/trusted-certificate-authorities-bundle/",
        "named in the log and skipped",
        "fails only when it cannot write the bundle",
        "the services that trust the bundle do not start",
    ):
        assert fact in help_text, fact
    assert result.stderr == ""


async def test_the_writer_trusts_the_machines_trust_store_between_the_image_and_the_folder(
    tmp_path, monkeypatch, caplog
) -> None:
    """Issue #350: the certificate authority an administrator put into the machine's
    own trust store is trusted by every container, with no step of the platform's."""
    folder, system_file, bundle_directory = _inputs(tmp_path, monkeypatch)
    machine = OperatorCertificateAuthority()
    operator = OperatorCertificateAuthority()
    machine_store = tmp_path / "machine-trust-store" / "tls-ca-bundle.pem"
    machine_store.parent.mkdir()
    machine_store.write_text(machine.root_pem, encoding="ascii")
    (folder / "root.pem").write_text(operator.root_pem, encoding="ascii")
    caplog.set_level(logging.INFO)

    await write_trusted_certificate_authorities_bundle(
        bundle_directory,
        system_file,
        (machine_store, "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"),
    )

    bundle = (bundle_directory / "ca-bundle.pem").read_text(encoding="ascii")
    assert bundle.startswith("___probe___ system roots\n")
    assert bundle.index(machine.root_pem) < bundle.index(operator.root_pem)
    assert (
        "Trusting the machine's trust store /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem: "
        "1 certificate authority" in caplog.text
    )


@pytest.mark.parametrize(
    ("content", "cause"),
    [(None, "cannot be read"), ("not a certificate\n", "holds no PEM certificate")],
)
async def test_a_machine_trust_store_that_cannot_be_used_is_named_and_the_start_goes_on(
    tmp_path, monkeypatch, caplog, content, cause
) -> None:
    folder, system_file, bundle_directory = _inputs(tmp_path, monkeypatch)
    operator = OperatorCertificateAuthority()
    (folder / "root.pem").write_text(operator.root_pem, encoding="ascii")
    machine_store = tmp_path / "machine-trust-store" / "ca-certificates.crt"
    if content is not None:
        machine_store.parent.mkdir()
        machine_store.write_text(content, encoding="ascii")
    caplog.set_level(logging.INFO)

    await write_trusted_certificate_authorities_bundle(
        bundle_directory, system_file, (machine_store, "/etc/ssl/certs/ca-certificates.crt")
    )

    bundle = (bundle_directory / "ca-bundle.pem").read_text(encoding="ascii")
    assert bundle.startswith("___probe___ system roots\n")
    assert operator.root_pem in bundle
    warning = next(
        record.getMessage() for record in caplog.records if record.levelno == logging.WARNING
    )
    assert_is_operator_layout(warning)
    assert "does not trust the machine's trust store /etc/ssl/certs/ca-certificates.crt" in warning
    assert cause in warning


async def test_a_machine_without_a_trust_store_trusts_the_image_and_the_folder(
    tmp_path, monkeypatch, caplog
) -> None:
    _, system_file, bundle_directory = _inputs(tmp_path, monkeypatch)
    monkeypatch.delenv("MACHINE_TRUST_STORE_FILE", raising=False)
    caplog.set_level(logging.INFO)

    await write_trusted_certificate_authorities_bundle(bundle_directory, system_file)

    assert (bundle_directory / "ca-bundle.pem").read_text(encoding="ascii") == (
        "___probe___ system roots\n"
    )
    assert "This machine has no trust store file the control plane can read" in caplog.text


async def test_a_machine_trust_store_with_utf8_comments_gives_its_certificates_alone(
    tmp_path, monkeypatch, caplog
) -> None:
    """RHEL's bundle names each certificate authority above its block, some in UTF-8:
    the blocks are trusted, and the bundle every container reads stays plain PEM."""
    _, system_file, bundle_directory = _inputs(tmp_path, monkeypatch)
    machine = OperatorCertificateAuthority()
    machine_store = tmp_path / "machine-trust-store" / "tls-ca-bundle.pem"
    machine_store.parent.mkdir()
    machine_store.write_text(
        "# ___probe___ Certigna Root CA éÅ\n" + machine.root_pem, encoding="utf-8"
    )
    caplog.set_level(logging.INFO)

    await write_trusted_certificate_authorities_bundle(
        bundle_directory, system_file, (machine_store, "/etc/pki/tls-ca-bundle.pem")
    )

    bundle = (bundle_directory / "ca-bundle.pem").read_text(encoding="ascii")
    assert machine.root_pem.strip() in bundle
    assert "Certigna" not in bundle
    assert "Trusting the machine's trust store /etc/pki/tls-ca-bundle.pem: 1 certificate authority" in caplog.text
