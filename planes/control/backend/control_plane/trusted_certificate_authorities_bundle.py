"""Build the trust bundle shared by the control plane's outbound clients.

``python -m control_plane.trusted_certificate_authorities_bundle`` is the command of
Compose's one-shot ``trusted-certificate-authorities-bundle-writer`` service. It reads
the image's Alpine system roots, then the machine's own trust store (the operating
system's bundle, with every certificate authority the machine's administrator added to
it; the compose file mounts its folder read-only), then the operator folder through the
control plane's one authoritative reader, and writes one bundle that every
control-plane image mounts. The six TLS-library variables are image environment
variables, so ``docker compose exec`` has the same trust as the service command.

The writer needs no database, Redis connection, or secret. A bad operator file is an
expected folder problem: the authoritative reader names it, the writer skips it, and
the control-plane backend writes its usual error report after PostgreSQL is ready.
The writer exits nonzero only when it cannot produce a complete bundle. It never
starts a service with a partial or silently missing trust bundle.
"""

import argparse
import asyncio
import logging
import os
import re
import sys
from collections.abc import Sequence
from datetime import UTC, datetime
from pathlib import Path
from typing import Annotated, NoReturn

from pydantic import (
    AwareDatetime,
    BaseModel,
    ConfigDict,
    Field,
    StringConstraints,
    ValidationError,
)

from control_plane.smoke_test_failures import operator_message
from control_plane.trusted_certificate_authorities import (
    read_trusted_certificate_authorities_now,
)

logger = logging.getLogger(__name__)

BUNDLE_DIRECTORY = Path("/var/lib/onprem-ai/trusted-certificate-authorities-bundle")
BUNDLE_FILE = BUNDLE_DIRECTORY / "ca-bundle.pem"
BUNDLE_READY_FILE = BUNDLE_DIRECTORY / "ca-bundle.ready"
SYSTEM_CERTIFICATE_AUTHORITIES_FILE = Path("/etc/ssl/certs/ca-certificates.crt")
# The machine's trust store: the compose file mounts its folder here, and names the
# bundle's file in MACHINE_TRUST_STORE_FILE and the folder on the machine in
# MACHINE_TRUST_STORE_HOST_DIRECTORY (for the messages). No file name: the machine has
# no trust store the control plane can read (a Mac keeps it in the keychain).
MACHINE_TRUST_STORE_DIRECTORY = Path("/var/lib/onprem-ai/machine-trust-store")
_PEM_CERTIFICATE_BEGIN = "-----BEGIN CERTIFICATE-----"
_PEM_CERTIFICATE_BLOCK = re.compile(
    r"-----BEGIN CERTIFICATE-----\r?\n[A-Za-z0-9+/=\r\n]+?-----END CERTIFICATE-----"
)
_CERTIFICATE_FINGERPRINT_PREFIX = "certificate_sha256_fingerprint="


class TrustedCertificateAuthoritiesBundleWriteError(RuntimeError):
    """The shared bundle could not be written; its dependent services must not start."""


class TrustedCertificateAuthoritiesBundleMarker(BaseModel):
    """The operator certificates present in the last successfully written bundle."""

    model_config = ConfigDict(strict=True, extra="forbid", frozen=True)

    started_at: AwareDatetime
    certificate_sha256_fingerprints: frozenset[
        Annotated[str, StringConstraints(pattern=r"^[0-9a-f]{64}$")]
    ] = Field(default_factory=frozenset)


_FIX_IMAGE = [
    "Install the installed release again to restore its images: curl -fsSL "
    "https://get.onprem.ai/control-plane/v<the installed release> | sh",
]
_FIX_VOLUME = [
    "Make sure the trusted-certificate-authorities-bundle volume is writable by user 1000.",
    "Start the control plane again, which prepares the volume first: sudo onprem-ai-ctl restart",
]


def _raise_bundle_write_error(cause: list[str], fix: list[str]) -> NoReturn:
    raise TrustedCertificateAuthoritiesBundleWriteError(
        operator_message(
            what="The control plane cannot prepare its certificate trust bundle.",
            cause=cause,
            fix=fix,
        )
    )


def _read_system_certificate_authorities(system_file: Path) -> str:
    try:
        system_pem = system_file.read_text(encoding="ascii")
    except (OSError, UnicodeError) as exc:
        _raise_bundle_write_error(
            [
                f"The system certificate file {system_file} cannot be read "
                f"({type(exc).__name__}): {exc}.",
                "The installed control-plane image is incomplete.",
            ],
            _FIX_IMAGE,
        )
    if not system_pem.strip():
        _raise_bundle_write_error(
            [
                f"The system certificate file {system_file} is empty.",
                "The installed control-plane image is incomplete.",
            ],
            _FIX_IMAGE,
        )
    return system_pem


def _read_machine_trust_store(machine_trust_store_file: Path | None, host_path: str) -> str:
    """The machine's trust store's PEM text, or "" with a warning when it cannot be read.

    The trust store adds to the image's roots; a machine whose store cannot be read
    still starts, with the image's roots and the operator folder, and the warning says
    which file and why.
    """
    if machine_trust_store_file is None:
        logger.info(
            "This machine has no trust store file the control plane can read; trusting "
            "the image's public certificate authorities and the folder "
            "/etc/onprem-ai/trusted-certificate-authorities/"
        )
        return ""
    try:
        # The operating system's bundle may carry comments in UTF-8 (RHEL names
        # each certificate authority above its block); only the blocks are taken.
        text = machine_trust_store_file.read_text(encoding="utf-8")
    except (OSError, UnicodeError) as exc:
        logger.warning(
            "%s",
            operator_message(
                what=f"The control plane does not trust the machine's trust store {host_path}.",
                cause=[f"It cannot be read ({type(exc).__name__}): {exc}."],
                fix=[
                    f"Check that {host_path} is a PEM bundle every user may read "
                    "(mode 0644), as the operating system writes it",
                    "Restart the control plane: sudo onprem-ai-ctl restart",
                ],
            ),
        )
        return ""
    blocks = _PEM_CERTIFICATE_BLOCK.findall(text)
    count = len(blocks)
    if count == 0:
        logger.warning(
            "%s",
            operator_message(
                what=f"The control plane does not trust the machine's trust store {host_path}.",
                cause=[f"It holds no PEM certificate (no {_PEM_CERTIFICATE_BEGIN} line)."],
                fix=[
                    "Rebuild the machine's trust store: sudo update-ca-trust "
                    "(RHEL, Rocky Linux, Fedora) or sudo update-ca-certificates "
                    "(Debian, Ubuntu)",
                    "Restart the control plane: sudo onprem-ai-ctl restart",
                ],
            ),
        )
        return ""
    logger.info(
        "Trusting the machine's trust store %s: %d certificate authorit%s",
        host_path,
        count,
        "y" if count == 1 else "ies",
    )
    return "\n".join(blocks) + "\n"


def _machine_trust_store_from_environment() -> tuple[Path | None, str]:
    """The trust store file as the compose file names it, and its path on the machine."""
    file_name = os.environ.get("MACHINE_TRUST_STORE_FILE", "").strip()
    host_directory = os.environ.get("MACHINE_TRUST_STORE_HOST_DIRECTORY", "").strip()
    if not file_name or "/" in file_name:
        return None, ""
    return MACHINE_TRUST_STORE_DIRECTORY / file_name, f"{host_directory}/{file_name}"


def _write_bundle_and_marker(
    bundle_directory: Path,
    system_certificate_authorities_file: Path,
    started_at: datetime,
    machine_trust_store_file: Path | None = None,
    machine_trust_store_host_path: str = "",
) -> None:
    system_pem = _read_system_certificate_authorities(system_certificate_authorities_file)
    machine_pem = _read_machine_trust_store(machine_trust_store_file, machine_trust_store_host_path)
    trusted = read_trusted_certificate_authorities_now()
    for problem in trusted.problems:
        # The reason names the file, or the folder when the folder is the problem.
        logger.warning("%s", problem.reason)
    for file_name in trusted.trusted_files:
        logger.info("Trusting certificate authority file %s", file_name)
    logger.info(
        "Trusting %d certificate authorit%s%s",
        len(trusted.trusted_files),
        "y" if len(trusted.trusted_files) == 1 else "ies",
        f": {', '.join(trusted.trusted_files)}" if trusted.trusted_files else "",
    )
    marker = TrustedCertificateAuthoritiesBundleMarker(
        started_at=started_at,
        certificate_sha256_fingerprints=frozenset(
            certificate.sha256_fingerprint for certificate in trusted.certificates
        ),
    )
    bundle_file = bundle_directory / BUNDLE_FILE.name
    ready_file = bundle_directory / BUNDLE_READY_FILE.name
    partial_bundle_file = bundle_directory / f"{BUNDLE_FILE.name}.partial"
    partial_ready_file = bundle_directory / f"{BUNDLE_READY_FILE.name}.partial"
    try:
        bundle_directory.mkdir(parents=True, exist_ok=True)
        # The previous marker describes the previous bundle: it goes first, so a
        # write that stops halfway leaves no marker that names the wrong bundle.
        ready_file.unlink(missing_ok=True)
        with partial_bundle_file.open("w", encoding="ascii") as output:
            output.write(system_pem)
            if not system_pem.endswith("\n"):
                output.write("\n")
            output.write(machine_pem)
            if machine_pem and not machine_pem.endswith("\n"):
                output.write("\n")
            output.write(trusted.pem)
            if trusted.pem and not trusted.pem.endswith("\n"):
                output.write("\n")
        partial_bundle_file.chmod(0o644)
        partial_bundle_file.replace(bundle_file)
        marker_lines = [f"started_at={marker.started_at.isoformat()}"]
        marker_lines.extend(
            f"{_CERTIFICATE_FINGERPRINT_PREFIX}{fingerprint}"
            for fingerprint in sorted(marker.certificate_sha256_fingerprints)
        )
        partial_ready_file.write_text("\n".join(marker_lines) + "\n", encoding="ascii")
        partial_ready_file.chmod(0o644)
        # Readers may see the previous bundle until this last atomic rename. A service
        # that depends on this writer starts only after the marker has been committed.
        partial_ready_file.replace(ready_file)
    except OSError as exc:
        cause = [f"Cannot write {bundle_file} or {ready_file} ({type(exc).__name__}): {exc}."]
        # A half-written file is taken away; when that fails too, its reason joins
        # the cause, and the next start writes it again.
        for partial in (partial_bundle_file, partial_ready_file):
            try:
                if partial.is_file():
                    partial.unlink()
            except OSError as cleanup_exc:
                cause.append(
                    f"Cannot remove {partial} ({type(cleanup_exc).__name__}): {cleanup_exc}."
                )
        _raise_bundle_write_error(cause, _FIX_VOLUME)


async def write_trusted_certificate_authorities_bundle(
    bundle_directory: Path | None = None,
    system_certificate_authorities_file: Path | None = None,
    machine_trust_store: tuple[Path | None, str] | None = None,
) -> None:
    """Merge the image's, the machine's and the operator's roots, then atomically
    publish bundle and marker. ``machine_trust_store`` is the trust store file and its
    path on the machine; None reads them from the environment the compose file sets."""
    started_at = datetime.now(UTC)
    machine_trust_store_file, machine_trust_store_host_path = (
        _machine_trust_store_from_environment() if machine_trust_store is None else machine_trust_store
    )
    bundle_directory = BUNDLE_DIRECTORY if bundle_directory is None else bundle_directory
    system_certificate_authorities_file = (
        SYSTEM_CERTIFICATE_AUTHORITIES_FILE
        if system_certificate_authorities_file is None
        else system_certificate_authorities_file
    )
    await asyncio.to_thread(
        _write_bundle_and_marker,
        bundle_directory,
        system_certificate_authorities_file,
        started_at,
        machine_trust_store_file,
        machine_trust_store_host_path,
    )


def _read_trusted_certificate_authorities_bundle_marker_now(
    ready_file: Path,
) -> TrustedCertificateAuthoritiesBundleMarker | None:
    try:
        text = ready_file.read_text(encoding="ascii")
    except FileNotFoundError:
        return None
    except (OSError, UnicodeError) as exc:
        logger.warning(
            "Cannot read certificate trust bundle marker %s (%s): %s; a restart is required",
            ready_file,
            type(exc).__name__,
            exc,
        )
        return None
    lines = text.splitlines()
    if not lines or not lines[0].startswith("started_at="):
        logger.warning("Certificate trust bundle marker %s has no start time", ready_file)
        return None
    fingerprints: list[str] = []
    for line in lines[1:]:
        if not line.startswith(_CERTIFICATE_FINGERPRINT_PREFIX):
            logger.warning(
                "Certificate trust bundle marker %s has an invalid line: %s", ready_file, line
            )
            return None
        fingerprints.append(line.removeprefix(_CERTIFICATE_FINGERPRINT_PREFIX))
    try:
        return TrustedCertificateAuthoritiesBundleMarker(
            started_at=datetime.fromisoformat(lines[0].removeprefix("started_at=")),
            certificate_sha256_fingerprints=frozenset(fingerprints),
        )
    except (ValueError, ValidationError) as exc:
        logger.warning(
            "Cannot parse certificate trust bundle marker %s (%s): %s",
            ready_file,
            type(exc).__name__,
            exc,
        )
        return None


async def read_trusted_certificate_authorities_bundle_marker(
    ready_file: Path | None = None,
) -> TrustedCertificateAuthoritiesBundleMarker | None:
    """Read the last complete bundle's marker; absence or damage requires a restart."""
    ready_file = BUNDLE_DIRECTORY / BUNDLE_READY_FILE.name if ready_file is None else ready_file
    return await asyncio.to_thread(
        _read_trusted_certificate_authorities_bundle_marker_now, ready_file
    )


def _argument_parser() -> argparse.ArgumentParser:
    return argparse.ArgumentParser(
        prog="python -m control_plane.trusted_certificate_authorities_bundle",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        description=(
            "Write the shared CA bundle that every control-plane container trusts.\n"
            "\n"
            "Reads:  the image's public roots (/etc/ssl/certs/ca-certificates.crt), the\n"
            "        machine's trust store (MACHINE_TRUST_STORE_FILE in\n"
            "        /var/lib/onprem-ai/machine-trust-store/, the operating system's\n"
            "        bundle), and every .pem and .crt file in\n"
            "        TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY (the machine's\n"
            "        /etc/onprem-ai/trusted-certificate-authorities/).\n"
            "Writes: ca-bundle.pem (the public roots, the machine's trust store and your\n"
            "        certificates), then\n"
            "        ca-bundle.ready (the SHA-256 fingerprints of your certificates), in\n"
            "        /var/lib/onprem-ai/trusted-certificate-authorities-bundle/. Each file\n"
            "        replaces the previous one in one rename.\n"
            "\n"
            "A file that is not a usable certificate is named in the log and skipped.\n"
            "An empty or absent folder gives the public roots alone. The command fails\n"
            "only when it cannot write the bundle; then the services that trust the\n"
            "bundle do not start. Running services read the new bundle after a restart."
        ),
    )


def main(argv: Sequence[str] | None = None) -> int:
    _argument_parser().parse_args(argv)
    logging.basicConfig(level=logging.WARNING, format="%(levelname)s [%(name)s] %(message)s")
    logging.getLogger(__name__).setLevel(logging.INFO)
    try:
        asyncio.run(write_trusted_certificate_authorities_bundle())
    except TrustedCertificateAuthoritiesBundleWriteError as exc:
        sys.stderr.write(str(exc))
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
