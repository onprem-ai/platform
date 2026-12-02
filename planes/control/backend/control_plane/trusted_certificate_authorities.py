"""The operator's own certificate authorities, trusted in addition to the system's.

Each machine has one folder for them, ``/etc/onprem-ai/trusted-certificate-authorities/``
(on a Mac ``/Users/Shared/onprem-ai/trusted-certificate-authorities/``;
docs/proposals/trusted-certificate-authorities-per-machine.md). An identity provider
or a git server whose certificate comes from the operator's own certificate authority
is trusted once that authority's certificate is in the control plane machine's
folder: the release's compose file mounts it read-only into the control plane at
``TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY``, and directory-preparation keeps its
owner, mode and SELinux label at every start. Nothing else is set: every ``*.pem``
and ``*.crt`` file in the folder is trusted, on every outbound connection alike. The
same folder feeds the machine's image pulls and its inference node, which read it
with the shared Go reader (``trustedauthorities`` in container-admission-control);
this reader implements the same rules:

1. only files that end in ``.pem`` or ``.crt`` are read; a dot file is skipped in
   silence, every other file is named as ignored;
2. a file holds at least one PEM certificate, and every certificate in it parses;
3. the folder is not writable by group or others (else no file of it is trusted);
   a file is a regular file (a link is not followed), not writable by group or
   others, owned by the folder's owner, and at most 1 MiB;
4. a folder that does not exist is silent: only the system roots are trusted.

The container cannot know the folder's path on its machine, so the messages name
the Linux path, ``OPERATOR_FOLDER``; the guide gives the path on a Mac.

The control-plane backend reads the folder once, at start
(``load_trusted_certificate_authorities_at_start``, called from the lifespan before
any outbound client is built), and keeps that one loaded set for its own TLS context.
The same reader feeds ``control_plane.trusted_certificate_authorities_bundle``, the
one-shot writer that publishes the system roots plus these certificates as the shared
bundle every control-plane image's ``SSL_CERT_FILE`` names. A file copied into the
folder is trusted everywhere after ``sudo onprem-ai-ctl restart``. A process that has not loaded the set, a test or a
script, loads it at its first use (``loaded_trusted_certificate_authorities``), so
nothing breaks.
``read_trusted_certificate_authorities_now`` reads the folder as it is now, for the
views that compare it with the loaded set and say when a restart would change the
trust. Each read also states every trusted certificate's own facts (subject,
SHA-256 fingerprint, expiry, whether it really is a certificate authority, and the
file and position that hold it): the certificates list (issue #350, decision E11)
shows them per certificate, never per file name, so a file that only moved, was
renamed or was replaced keeps its certificate's state. A file that is not a PEM
certificate is named, never skipped in silence, and the rest are still trusted.

Every file the folder holds that cannot be used is an expected error and writes one
error report at start (issue #350, decision E7,
``report_unusable_trusted_certificate_authorities``):
the message is the operator layout (``operator_message``,
control_plane.smoke_test_failures): the reason this module's reader states split
into the first line and the Cause lines, then the next step as numbered Fix steps
-- one exact command and ``sudo onprem-ai-ctl restart``, decision C6 -- and, for a
file, that the other files are still trusted. One report per file and reason,
across starts: the
file's name and the problem's code are the parts of the report's coalescing key that
differ, and the report is recorded with ``coalesce_across_starts``, which joins the
report an earlier start wrote however long ago it last occurred, so the same problem
at the next start joins the existing report instead of writing a new one. The
loaded set keeps each problem's report id (``error_report_id``), so a view can link
each unusable file to its report.
"""

import hashlib
import logging
import os
import ssl
import stat
from datetime import UTC, datetime
from pathlib import Path

from cryptography import x509
from pydantic import BaseModel, ConfigDict

from control_plane.certificate_authority import sha256_fingerprint_of
from control_plane.config import Settings, settings
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports import record_error_report
from control_plane.log_expectations import log_expected_exception
from control_plane.smoke_test_failures import operator_message

logger = logging.getLogger("uvicorn.error")

#: The file names read from the folder; anything else in it is named as ignored.
CERTIFICATE_SUFFIXES = (".pem", ".crt")

#: Where the operator puts the files, as they find the folder on a Linux machine: the
#: path every message names (the module docstring says why the Linux one).
OPERATOR_FOLDER = "/etc/onprem-ai/trusted-certificate-authorities/"

_PEM_BEGIN = "-----BEGIN CERTIFICATE-----"

#: The largest file the reader loads: a certificate authority file is a few
#: kilobytes, and the reader never loads a large file someone left there.
MAXIMUM_FILE_SIZE = 1 << 20

#: The mode bits that let group or others write: a folder or a file with one of them
#: set is not trusted (rule 3).
_WRITABLE_BY_OTHERS = 0o022

#: The settings that named one file before the folder existed. A control plane that
#: still sets one starts normally; the value is not read, and the log and the
#: connection test say where the file belongs instead.
RETIRED_SETTINGS = ("OIDC_CA_BUNDLE_FILE", "CATALOG_GIT_CA_BUNDLE_FILE")

#: The error code of the report a file with a name this module does not read writes
#: (issue #350, decision E7). The codes are contract vocabulary, one per way a file
#: cannot be used, and the code is part of the report's coalescing key: a file whose
#: problem changed at the next start gets a new report, never a repeat counted on the
#: earlier one whose message no longer says what is wrong.
FILE_IGNORED_CODE = "trusted-certificate-authority-file-ignored"
#: The error code of the report a file the control plane cannot read writes.
FILE_UNREADABLE_CODE = "trusted-certificate-authority-file-unreadable"
#: The error code of the report a file that holds no PEM certificate writes.
FILE_WITHOUT_PEM_CERTIFICATE_CODE = (
    "trusted-certificate-authority-file-without-pem-certificate"
)
#: The error code of the report a file whose certificate does not parse writes.
FILE_INVALID_CERTIFICATE_CODE = "trusted-certificate-authority-file-invalid-certificate"
#: The error code of the report a file that is not a regular file -- a link, a
#: folder -- writes.
FILE_NOT_REGULAR_CODE = "trusted-certificate-authority-file-not-regular"
#: The error code of the report a file that group or others can write writes.
FILE_WRITABLE_BY_OTHERS_CODE = "trusted-certificate-authority-file-writable-by-others"
#: The error code of the report a file whose owner is not the folder's owner writes.
FILE_OWNER_DIFFERS_CODE = "trusted-certificate-authority-file-owner-differs"
#: The error code of the report a file larger than ``MAXIMUM_FILE_SIZE`` writes.
FILE_TOO_LARGE_CODE = "trusted-certificate-authority-file-too-large"
#: The error code of the report a folder the control plane cannot list writes.
FOLDER_UNREADABLE_CODE = "trusted-certificate-authorities-folder-unreadable"
#: The error code of the report a folder's path that is not a folder writes.
FOLDER_NOT_A_FOLDER_CODE = "trusted-certificate-authorities-folder-not-a-folder"
#: The error code of the report a folder that group or others can write writes: then
#: no file of it is trusted.
FOLDER_WRITABLE_BY_OTHERS_CODE = "trusted-certificate-authorities-folder-writable-by-others"


class TrustedCertificateAuthority(BaseModel):
    """One certificate a read of the folder trusts: the file that holds it (a file
    may hold several), and the facts the certificates list shows -- its subject,
    its SHA-256 fingerprint, when it expires, and whether it really is a
    certificate authority. A leaf certificate is trusted like an authority when
    the operator puts it in the folder, and is shown as what it is."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: The file's name in the folder.
    file_name: str
    #: The certificate's 1-based place in its file, which may hold several.
    position_in_file: int
    #: The certificate's subject, RFC 4514.
    subject: str
    #: The certificate's SHA-256 fingerprint, lowercase hex: the identity the
    #: comparison between the loaded set and the folder now reads, so a moved,
    #: renamed or replaced file keeps its certificate's state.
    sha256_fingerprint: str
    #: When the certificate expires.
    not_valid_after: datetime
    #: Whether the certificate says basicConstraints CA=true; a certificate
    #: without the extension, or with CA=false, is a leaf.
    is_certificate_authority: bool


class TrustedCertificateAuthorityProblem(BaseModel):
    """One file in the folder that cannot be used, or the folder itself: the reason
    in operator terms, and the error report this start wrote for it."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: The file's name in the folder; None when the problem is the folder itself.
    file_name: str | None
    #: The stable code of the way this file cannot be used: the error report's code
    #: and the part of its coalescing key that separates one reason from another.
    code: str
    #: Why the file cannot be used, in operator terms, with the complete reason
    #: where the machine gave one.
    reason: str
    #: The error report this start wrote for the problem; None until it is written.
    error_report_id: str | None = None


class TrustedCertificateAuthorities(BaseModel):
    """One read of the folder: what it held at that read, which is what a process
    that loaded it trusts."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: The PEM text of every certificate that was read, concatenated.
    pem: str
    #: The file names that were read, sorted.
    trusted_files: list[str]
    #: One entry per file that could not be used, with the reason; the folder itself
    #: when the folder could not be read.
    problems: list[TrustedCertificateAuthorityProblem]
    #: Whether the folder is mounted at all (a control plane without the release's
    #: compose file, such as a development stack, may have none).
    folder_present: bool
    #: Each trusted file's SHA-256 fingerprint, of the file's PEM text as this read
    #: loaded it: one entry per trusted file, so the read that loaded a set and a
    #: read of the folder now can be told apart file by file.
    fingerprints: dict[str, str]
    #: One entry per certificate the trusted files hold (a file may hold several),
    #: in the files' sorted name order and each file's order of certificates: the
    #: facts the certificates list shows and the fingerprints its comparison reads,
    #: per certificate, never per file name.
    certificates: list[TrustedCertificateAuthority]

    def same_folder(self, other: "TrustedCertificateAuthorities") -> bool:
        """Whether this read and ``other`` saw the same folder: every field the
        folder decides, never the error report ids a start wrote for the problems
        (they name this process's reports about the problems, not files in the
        folder), so a start that wrote them does not make an unchanged folder read
        as changed."""
        return self._without_error_report_ids() == other._without_error_report_ids()

    def _without_error_report_ids(self) -> "TrustedCertificateAuthorities":
        """This read as a fresh read of the same folder looks: the problems without
        the error report ids a start attached to them."""
        return self.model_copy(
            update={
                "problems": [
                    problem.model_copy(update={"error_report_id": None})
                    for problem in self.problems
                ]
            }
        )


#: The process's loaded set, read once at start
#: (``load_trusted_certificate_authorities_at_start``); None until then, which a
#: process that never started -- a test, a script -- fills at the first use.
_loaded: TrustedCertificateAuthorities | None = None

#: When this process loaded its set: its start, or the first use in a process that
#: never started. None until then, always set together with ``_loaded``.
_loaded_at: datetime | None = None


def _directory() -> Path | None:
    directory = settings.trusted_certificate_authorities_directory
    return Path(directory) if directory else None


def load_trusted_certificate_authorities_at_start() -> TrustedCertificateAuthorities:
    """Read the folder once and keep the result as this process's loaded set, with
    the time of that load beside it -- the start the certificates list names
    (issue #350, decision E11) -- and with one INFO line naming every trusted file
    and the count (issue #350, decision E8).
    Blocking file I/O: the lifespan calls it through ``asyncio.to_thread``, before
    any outbound client is built, so every connection this process makes trusts the
    one set the folder held at start (decision C6): a file copied in later is
    trusted after ``sudo onprem-ai-ctl restart``, never at the next connection.

    A test that changed the folder calls this again to load the change, which is the
    restart a real deployment runs; nothing else re-reads the folder.
    """
    global _loaded, _loaded_at
    _loaded = read_trusted_certificate_authorities_now()
    _loaded_at = datetime.now(UTC)
    count = len(_loaded.trusted_files)
    names = ", ".join(_loaded.trusted_files)
    logger.info(
        "Trusting %d certificate authorit%s from %s%s",
        count,
        "y" if count == 1 else "ies",
        OPERATOR_FOLDER,
        f": {names}" if names else "",
    )
    return _loaded


def loaded_trusted_certificate_authorities() -> TrustedCertificateAuthorities:
    """The trusted certificate authorities this process loaded at start: every TLS
    verification this process makes reads this one set, never the folder. A process
    that has not loaded it yet, a test or a script, loads it at this first use, so
    nothing breaks. Blocking file I/O on that first use: call it through
    ``asyncio.to_thread`` from async code.
    """
    if _loaded is None:
        return load_trusted_certificate_authorities_at_start()
    return _loaded


def trusted_certificate_authorities_loaded_at() -> datetime:
    """When this process loaded the trusted certificate authorities it trusts: its
    start, or the first use in a process that never started, which loads them the
    way the loaded set's own accessor does. Blocking file I/O on that first use:
    call it through ``asyncio.to_thread`` from async code.
    """
    if _loaded is None:
        load_trusted_certificate_authorities_at_start()
    assert _loaded_at is not None  # the load above set it; narrows for the type checker
    return _loaded_at


def read_trusted_certificate_authorities_now() -> TrustedCertificateAuthorities:
    """The folder as it is now, read afresh: never what this process trusts, which
    is the set it loaded at start. For the views that compare the two and say when
    a restart would change the trust. Blocking file I/O: call it through
    ``asyncio.to_thread`` from async code. The rules are the module docstring's.
    """
    directory = _directory()
    if directory is None:
        return _folder_read(folder_present=False)
    try:
        # stat, not lstat: a symbolic link or a bind mount in the folder's place is
        # how an operator keeps the files elsewhere (decision A3).
        folder_status = os.stat(directory)
    except FileNotFoundError:
        return _folder_read(folder_present=False)
    except OSError as exc:
        return _folder_read(problem=_folder_unreadable(exc))
    if not stat.S_ISDIR(folder_status.st_mode):
        return _folder_read(
            problem=TrustedCertificateAuthorityProblem(
                file_name=None,
                code=FOLDER_NOT_A_FOLDER_CODE,
                reason=(
                    f"{OPERATOR_FOLDER} is not a folder: the certificate authorities "
                    "are files in a folder of this name."
                ),
            )
        )
    folder_mode = stat.S_IMODE(folder_status.st_mode)
    if folder_mode & _WRITABLE_BY_OTHERS:
        return _folder_read(
            problem=TrustedCertificateAuthorityProblem(
                file_name=None,
                code=FOLDER_WRITABLE_BY_OTHERS_CODE,
                reason=(
                    f"{OPERATOR_FOLDER} is writable by other users: mode "
                    f"{folder_mode:04o}, group or others may add a certificate "
                    "authority; no certificate authority of yours is trusted until "
                    "only its owner may write it."
                ),
            )
        )
    folder_owner = _owner_of(directory, folder_status)
    texts: list[str] = []
    trusted: list[str] = []
    problems: list[TrustedCertificateAuthorityProblem] = []
    fingerprints: dict[str, str] = {}
    certificates: list[TrustedCertificateAuthority] = []
    try:
        entries = sorted(directory.iterdir(), key=lambda path: path.name)
    except OSError as exc:
        return _folder_read(problem=_folder_unreadable(exc))
    for path in entries:
        if path.name.startswith("."):
            continue
        refusal, text = _read_file(path, folder_owner)
        if refusal is not None:
            problems.append(refusal)
            continue
        assert text is not None  # _read_file answers the text when it refuses nothing
        loaded_text = text.strip()
        # The gate in _read_file is what the process trusts (its context loads this
        # text); this parse reads the same certificates' facts for the certificates
        # list (issue #350, decision E11). Both read PEM the same way, but should the
        # parser refuse a file the gate accepted, the file is a named problem like
        # any other the reader states -- never a trusted file the list cannot show.
        try:
            parsed = x509.load_pem_x509_certificates(loaded_text.encode("ascii"))
        except ValueError as exc:
            problems.append(_invalid_certificate(path.name, exc))
            continue
        texts.append(loaded_text)
        trusted.append(path.name)
        fingerprints[path.name] = hashlib.sha256(loaded_text.encode("ascii")).hexdigest()
        certificates.extend(
            TrustedCertificateAuthority(
                file_name=path.name,
                position_in_file=position,
                subject=certificate.subject.rfc4514_string(),
                sha256_fingerprint=sha256_fingerprint_of(certificate),
                not_valid_after=certificate.not_valid_after_utc,
                is_certificate_authority=_is_certificate_authority(certificate),
            )
            for position, certificate in enumerate(parsed, start=1)
        )
    pem = "\n".join(texts) + ("\n" if texts else "")
    return TrustedCertificateAuthorities(
        pem=pem,
        trusted_files=trusted,
        problems=problems,
        folder_present=True,
        fingerprints=fingerprints,
        certificates=certificates,
    )


def _folder_read(
    *,
    folder_present: bool = True,
    problem: TrustedCertificateAuthorityProblem | None = None,
) -> TrustedCertificateAuthorities:
    """A read that trusts no file of the folder: the folder is absent (the one
    silent case), or the folder itself is the one problem."""
    return TrustedCertificateAuthorities(
        pem="",
        trusted_files=[],
        problems=[] if problem is None else [problem],
        folder_present=folder_present,
        fingerprints={},
        certificates=[],
    )


def _folder_unreadable(exc: OSError) -> TrustedCertificateAuthorityProblem:
    return TrustedCertificateAuthorityProblem(
        file_name=None,
        code=FOLDER_UNREADABLE_CODE,
        reason=(
            f"The folder {OPERATOR_FOLDER} cannot be read "
            f"({type(exc).__name__}: {exc}); no certificate authority of "
            "yours is trusted until it can."
        ),
    )


def _owner_of(path: Path, status: os.stat_result) -> int:
    """The user id that owns ``path``, as ``status`` states it: the owner rule
    (rule 3) compares a file's with the folder's. One function, so a test can
    give a file another owner than the user that runs the test."""
    return status.st_uid


def _invalid_certificate(name: str, exc: Exception) -> TrustedCertificateAuthorityProblem:
    return TrustedCertificateAuthorityProblem(
        file_name=name,
        code=FILE_INVALID_CERTIFICATE_CODE,
        reason=f"{OPERATOR_FOLDER}{name} is not a valid certificate: {exc}.",
    )


def _read_file(
    path: Path, folder_owner: int
) -> tuple[TrustedCertificateAuthorityProblem | None, str | None]:
    """One file of the folder with the rules, in the shared reader's order: its
    name, that it is a regular file, its mode, its owner, its size, then its
    content. Answers the refusal, or the file's text when it may be trusted."""
    name = path.name

    def refused(code: str, reason: str) -> tuple[TrustedCertificateAuthorityProblem, None]:
        return TrustedCertificateAuthorityProblem(file_name=name, code=code, reason=reason), None

    if not name.endswith(CERTIFICATE_SUFFIXES):
        return refused(
            FILE_IGNORED_CODE,
            f"{OPERATOR_FOLDER}{name} is ignored: only files ending in .pem or .crt "
            "are read.",
        )
    try:
        # lstat: a link in the folder is judged as the link, never followed to a
        # file someone else may write.
        status = os.lstat(path)
    except OSError as exc:
        return refused(FILE_UNREADABLE_CODE, _unreadable_reason(name, exc))
    if not stat.S_ISREG(status.st_mode):
        return refused(
            FILE_NOT_REGULAR_CODE,
            f"{OPERATOR_FOLDER}{name} is not a regular file: a link or a folder is "
            "not read; copy the certificate file itself in.",
        )
    mode = stat.S_IMODE(status.st_mode)
    if mode & _WRITABLE_BY_OTHERS:
        return refused(
            FILE_WRITABLE_BY_OTHERS_CODE,
            f"{OPERATOR_FOLDER}{name} is writable by other users: mode {mode:04o}, "
            "group or others may change the certificate authority.",
        )
    owner = _owner_of(path, status)
    if owner != folder_owner:
        return refused(
            FILE_OWNER_DIFFERS_CODE,
            f"{OPERATOR_FOLDER}{name} belongs to another user than the folder: its "
            f"owner is user id {owner}, the folder's is user id {folder_owner}; that "
            "user may change the certificate authority.",
        )
    if status.st_size > MAXIMUM_FILE_SIZE:
        return refused(
            FILE_TOO_LARGE_CODE,
            f"{OPERATOR_FOLDER}{name} is too large: {status.st_size} bytes; a "
            f"certificate authority file has at most {MAXIMUM_FILE_SIZE}.",
        )
    try:
        text = path.read_text(encoding="ascii")
    except (OSError, UnicodeDecodeError) as exc:
        return refused(FILE_UNREADABLE_CODE, _unreadable_reason(name, exc))
    if _PEM_BEGIN not in text:
        return refused(
            FILE_WITHOUT_PEM_CERTIFICATE_CODE,
            f"{OPERATOR_FOLDER}{name} holds no PEM certificate ({_PEM_BEGIN}); "
            "convert it with: openssl x509 -inform der -in <file> -out <file>.pem",
        )
    try:
        ssl.create_default_context(cadata=text)
    except ssl.SSLError as exc:
        return _invalid_certificate(name, exc), None
    return None, text


def _unreadable_reason(name: str, exc: Exception) -> str:
    return (
        f"{OPERATOR_FOLDER}{name} cannot be read ({type(exc).__name__}: {exc}); "
        "give it mode 0644, so the control plane can read it."
    )


def _is_certificate_authority(certificate: x509.Certificate) -> bool:
    """Whether the certificate says basicConstraints CA=true (issue #350, decision
    E11): a leaf certificate the operator puts in the folder is trusted like an
    authority, and the certificates list shows it as the leaf it is. A certificate
    without the extension is a leaf; one that states it twice is malformed, and no
    single basicConstraints answers for it, so it is shown as a leaf too."""
    try:
        constraints = certificate.extensions.get_extension_for_class(
            x509.BasicConstraints
        ).value
    except (x509.ExtensionNotFound, x509.DuplicateExtension):
        return False
    return constraints.ca


def _converted_pem_name(file_name: str) -> str:
    """The .pem name the openssl conversion command writes for ``file_name``: the
    file's stem with the .pem ending, and a second ``-pem`` before that ending when
    the file already has the name, so the command never writes over the file it
    reads."""
    stem = Path(file_name).stem
    converted = f"{stem}.pem"
    if converted == file_name:
        converted = f"{stem}-pem.pem"
    return converted


def _folder_problem_report_message(
    problem: TrustedCertificateAuthorityProblem, *, report_id: str | None
) -> str:
    """The operator message of a problem with the folder itself: no file of it is
    trusted, so the message says nothing about other files."""
    if problem.code == FOLDER_UNREADABLE_CODE:
        what = f"The folder {OPERATOR_FOLDER} cannot be read."
        cause = problem.reason.removeprefix(f"The folder {OPERATOR_FOLDER} cannot be read ")
        fix = f"sudo chmod 0755 {OPERATOR_FOLDER}"
    elif problem.code == FOLDER_NOT_A_FOLDER_CODE:
        what = f"{OPERATOR_FOLDER} is not a folder."
        cause = problem.reason.removeprefix(f"{OPERATOR_FOLDER} is not a folder: ")
        fix = (
            "Move the file away, then create the folder: sudo install -d -m 0755 "
            f"{OPERATOR_FOLDER}"
        )
    elif problem.code == FOLDER_WRITABLE_BY_OTHERS_CODE:
        what = f"{OPERATOR_FOLDER} is writable by other users."
        cause = problem.reason.removeprefix(f"{OPERATOR_FOLDER} is writable by other users: ")
        fix = f"sudo chmod 0755 {OPERATOR_FOLDER}"
    else:
        raise ValueError(f"unknown trusted certificate authority problem code: {problem.code}")
    return operator_message(what, [cause], [fix, "sudo onprem-ai-ctl restart"], report_id)


def _problem_report_message(
    problem: TrustedCertificateAuthorityProblem, *, report_id: str | None = None
) -> str:
    """The operator message of the report one problem writes (issue #350, decision
    E7), in the operator layout: the reader's reason split into the first line --
    the reason's own first clause, so it stays the reader's words -- and the Cause
    lines, the original error text kept in them, then the next step as numbered
    Fix steps: one exact command and the restart that applies it (decision C6),
    and, for a file, that the folder's other files are still trusted.

    ``report_id`` adds the Report line with the id the report returned. The
    message stored in the report carries none -- a report does not cite itself,
    and its id is the row's own identity in the error report list -- while the log
    line does, because the log shows the message without that field."""
    if problem.file_name is None:
        return _folder_problem_report_message(problem, report_id=report_id)
    name = problem.file_name
    path = f"{OPERATOR_FOLDER}{name}"

    def split(first_clause: str, separator: str) -> tuple[str, list[str]]:
        """The first line, the reason's own first clause, and the rest of the reason
        as the Cause line."""
        return f"{path} {first_clause}.", [
            problem.reason.removeprefix(f"{path} {first_clause}{separator}")
        ]

    if problem.code == FILE_IGNORED_CODE:
        what, cause = split("is ignored", ": ")
        fix = [
            "Rename it so its name ends in .pem or .crt, or remove it (a DER file "
            f"first becomes PEM: sudo openssl x509 -inform der -in {path} -out "
            f"{OPERATOR_FOLDER}{_converted_pem_name(name)})"
        ]
    elif problem.code == FILE_UNREADABLE_CODE:
        what, cause = split("cannot be read", " ")
        fix = [f"sudo chmod 0644 {path}"]
    elif problem.code == FILE_NOT_REGULAR_CODE:
        what, cause = split("is not a regular file", ": ")
        fix = [
            "Replace it with the file: sudo cp --remove-destination "
            f"<the PEM file> {path}"
        ]
    elif problem.code == FILE_WRITABLE_BY_OTHERS_CODE:
        what, cause = split("is writable by other users", ": ")
        fix = [f"sudo chmod 0644 {path}"]
    elif problem.code == FILE_OWNER_DIFFERS_CODE:
        what, cause = split("belongs to another user than the folder", ": ")
        fix = [f"sudo chown --reference={OPERATOR_FOLDER} {path}"]
    elif problem.code == FILE_TOO_LARGE_CODE:
        what, cause = split("is too large", ": ")
        fix = ["Copy only the certificate authority's PEM file into the folder"]
    elif problem.code == FILE_WITHOUT_PEM_CERTIFICATE_CODE:
        what, cause = split("holds no PEM certificate", " ")
        fix = [
            f"Convert it with sudo openssl x509 -inform der -in {path} -out "
            f"{OPERATOR_FOLDER}{_converted_pem_name(name)}",
            f"Remove the original file: sudo rm {path}",
        ]
    elif problem.code == FILE_INVALID_CERTIFICATE_CODE:
        what, cause = split("is not a valid certificate", ": ")
        fix = ["Replace it with the certificate authority's PEM file"]
    else:
        raise ValueError(f"unknown trusted certificate authority problem code: {problem.code}")
    return operator_message(
        what,
        [*cause, "The other files in the folder are still trusted."],
        [*fix, "sudo onprem-ai-ctl restart"],
        report_id,
    )


async def report_unusable_trusted_certificate_authorities() -> list[str]:
    """Write one error report per file in the folder that cannot be used, through
    the control plane's one way of reporting a failure, and keep each report's id on
    its problem in the loaded set (issue #350, decision E7). Returns the ids.

    An expected error: each message keeps the reason the folder's reader states and
    names the next step, one exact command and ``sudo onprem-ai-ctl restart``
    (decision C6). One report per file and reason, across starts: the file's name in
    the report's involved object ids and the problem's code in its error code are
    the parts of its coalescing key that differ, and each report is recorded with
    ``coalesce_across_starts``, which joins the report an earlier start wrote
    however long ago it last occurred, so the same problem at the next start joins
    the existing report instead of writing a new one, and a file whose problem
    changed gets a report of its own. The other files in the folder stay trusted:
    this writes reports, it changes no trust.

    The lifespan calls this once the error report store is ready, after the start
    loaded the folder: the load runs before any outbound client is built, earlier
    than the store, so the reports are written from the loaded set's problems here.
    """
    global _loaded
    loaded = loaded_trusted_certificate_authorities()
    if not loaded.problems:
        return []
    reported: list[TrustedCertificateAuthorityProblem] = []
    error_report_ids: list[str] = []
    for problem in loaded.problems:
        message = _problem_report_message(problem)
        error_report_id = await record_error_report(
            domain="certificates",
            operation="load the trusted certificate authorities at start",
            error=ErrorDetailView(
                code=problem.code,
                message=message,
                retryable=False,
                context={},
            ),
            exception=None,
            involved_object_ids=(
                {} if problem.file_name is None else {"file_name": problem.file_name}
            ),
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
            # One report across starts (issue #350, decision E7): a real restart comes
            # minutes or days after the start before it, outside the sixty-second
            # window that coalesces a streak of failures, so this repeat joins the
            # report the earlier start wrote instead of writing one per start.
            coalesce_across_starts=True,
        )
        # The log line shows the message without the answer's report-id field, so
        # it is the one surface that carries the Report line with the id.
        log_expected_exception(
            "%s", _problem_report_message(problem, report_id=error_report_id)
        )
        error_report_ids.append(error_report_id)
        reported.append(problem.model_copy(update={"error_report_id": error_report_id}))
    _loaded = loaded.model_copy(update={"problems": reported})
    return error_report_ids


def retired_settings_in_use(control_plane_settings: Settings | None = None) -> list[str]:
    """The retired settings this control plane still sets, each with where its file
    belongs now."""
    current = control_plane_settings or settings
    named = {
        "OIDC_CA_BUNDLE_FILE": current.retired_oidc_ca_bundle_file,
        "CATALOG_GIT_CA_BUNDLE_FILE": current.retired_catalog_git_ca_bundle_file,
    }
    return [
        f"{name} is set ({value}) but no longer read: copy the certificate authority's "
        f"PEM file into the folder {OPERATOR_FOLDER} on the control plane's machine, "
        f"where every file is trusted, and remove {name} from settings.env."
        for name, value in named.items()
        if value
    ]


def ssl_context() -> ssl.SSLContext:
    """The system's trust store plus every certificate authority this process loaded
    at start from the trusted-certificate-authorities folder. Blocking cryptographic
    work, and blocking file I/O when the set is not loaded yet: call it through
    ``asyncio.to_thread`` from async code."""
    context = ssl.create_default_context()
    trusted = loaded_trusted_certificate_authorities()
    if trusted.pem:
        context.load_verify_locations(cadata=trusted.pem)
    return context
