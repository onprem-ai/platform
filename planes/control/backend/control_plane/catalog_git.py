"""Fetching a git catalog: the `git` program, hardened, in a child process.

A git catalog is a repository, a ref (a branch, a tag or a commit) and, optionally, a
subdirectory that is the catalog's root, so one repository can hold several catalogs
and be registered once for each. The control plane
resolves the ref to a commit (`resolve_git_commit`, also the update check: a few hundred
bytes) and fetches exactly that commit without its history into a temporary directory
(`fetch_git_commit_files`), which it deletes whatever happens. The commit is the catalog
revision's id.

Why the program and not a library (``docs/proposals/catalogs.md``, "Why the `git`
program"): it is the implementation every git server is tested against, it runs as an
asyncio subprocess under the control plane's async contract, and a hung or hostile fetch
is a child we kill, never a thread stuck inside the control plane. We considered dulwich
and pygit2: both are synchronous (network I/O in a worker thread, which the API rules
forbid) and run inside this process.

Every call is hardened the same way:

- ``--`` before every URL and ref, and a URL or ref starting with ``-`` refused, so
  neither can be read as an option;
- HTTPS only: ``protocol.allow=never`` with ``https`` allowed, so ``ext::``, ``file://``,
  plain ``http://`` and ``ssh`` are refused by git itself;
- no configuration from outside: an empty environment but for named variables,
  ``GIT_CONFIG_NOSYSTEM``, ``GIT_CONFIG_GLOBAL=/dev/null``, no hooks, no prompts
  (``GIT_TERMINAL_PROMPT=0``), no LFS smudge, no redirects to another host;
- a timeout per call and the same address-space cap the error report collector runs
  under, set in the child before git starts.

A repository whose server presents a certificate from a private certificate authority
(common on-premises, and the only kind an address that is a plain IP can carry) is
trusted when that authority's PEM file is in the machine's
/etc/onprem-ai/trusted-certificate-authorities/ folder, in addition to the system's trust store, as for
single sign-on (``control_plane.trusted_certificate_authorities``).

Authentication is a later phase; a repository that asks for it fails at once with a
message that says so and what to do instead.
"""

import asyncio
import hashlib
import os
import posixpath
import re
import shutil
import tempfile
from pathlib import Path
from urllib.parse import urlsplit

from typing import TYPE_CHECKING

from pydantic import BaseModel, ConfigDict

from control_plane.trusted_certificate_authorities import (
    OPERATOR_FOLDER,
    loaded_trusted_certificate_authorities,
)
from control_plane.redaction import redact_text

#: The address space a git child may use, the error report collector's cap.
GIT_ADDRESS_SPACE_LIMIT_BYTES = 512 * (1 << 20)
#: The longest git's standard error kept for a reason; the reason is cropped beyond.
_STDERR_LIMIT_BYTES = 4096
#: A full commit SHA, which is what a resolved ref and a revision id are.
GIT_COMMIT_PATTERN = re.compile(r"^[0-9a-f]{40}\Z")
#: A ref we pass to git: branch, tag or commit names, no option-looking or odd characters.
_GIT_REF_PATTERN = re.compile(r"^[A-Za-z0-9._/][A-Za-z0-9._/-]{0,254}\Z")
#: One part of a subdirectory path: no option-looking or odd characters, never empty.
_GIT_SUBDIRECTORY_PART_PATTERN = re.compile(r"^[A-Za-z0-9._][A-Za-z0-9._-]{0,254}\Z")
#: The longest subdirectory path, the registry column's length.
_GIT_SUBDIRECTORY_MAX_LENGTH = 1024
#: The system's trust store, which git's own certificate check would use by default.
_SYSTEM_CA_BUNDLE_CANDIDATES = (
    Path("/etc/ssl/certs/ca-certificates.crt"),
    Path("/etc/pki/tls/certs/ca-bundle.crt"),
    Path("/usr/lib/ssl/cert.pem"),
)


class GitCatalogError(Exception):
    """A git catalog could not be resolved or fetched; the message is the whole reason,
    in operator terms, with git's own words (credentials removed) where it gave any."""


def catalog_git_token() -> str:
    """The control plane's token for the catalog git server: derived from the object
    storage secret key, which the catalog git server holds too (start-catalog-git.sh
    derives the same), so no secret file of its own must exist before an update. It
    grants nothing that key does not: the key reads and writes that server's bucket."""
    from control_plane.config import settings

    return hashlib.sha256(f"{settings.object_storage_secret_key}:catalog-git".encode()).hexdigest()


if TYPE_CHECKING:
    from control_plane.models import ModelCatalogRow


def repository_catalog_id(registry_row: "ModelCatalogRow") -> str:
    """Whose repository on the catalog git server holds the catalog's content: its own,
    or for a draft, the catalog it drafts for."""
    return registry_row.draft_of_model_catalog_id or registry_row.model_catalog_id


def catalog_git_repository(model_catalog_id: str) -> "CatalogGitServer":
    """One catalog's repository on the catalog git server, as a git call reaches it."""
    from control_plane.config import settings

    return CatalogGitServer(
        repository_url=f"{settings.catalog_git_url.rstrip('/')}/catalogs/{model_catalog_id}.git",
        token=catalog_git_token(),
    )


class CatalogGitServer(BaseModel):
    """The control plane's own catalog git server, as a git call reaches it: the
    internal address of one catalog's repository and the control plane's token."""

    model_config = ConfigDict(extra="forbid", frozen=True)

    repository_url: str
    token: str


def git_hardening_arguments() -> list[str]:
    """The ``-c`` options every git call starts with."""
    return [
        "-c", "protocol.allow=never",
        "-c", "protocol.https.allow=always",
        "-c", "core.hooksPath=/dev/null",
        "-c", "http.followRedirects=false",
        "-c", "submodule.recurse=false",
        "-c", "credential.helper=",
        "-c", "core.askPass=",
        "-c", "advice.detachedHead=false",
    ]


async def _trusted_certificate_authorities(scratch: Path) -> Path | None:
    """The certificate authorities git verifies the repository's server against: the
    system's, plus every certificate authority this process loaded at start from the
    trusted-certificate-authorities folder; None when that set holds none and git's
    own default applies.

    git's ``http.sslCAInfo`` replaces the system store instead of adding to it, so the
    two are written into one file in the fetch's scratch directory. The set is the one
    loaded at start (issue #350, decision C6): a file the operator copies into the
    folder is trusted after ``sudo onprem-ai-ctl restart``, never at the next fetch.
    """
    return await asyncio.to_thread(_write_trusted_certificate_authorities, scratch)


def _write_trusted_certificate_authorities(scratch: Path) -> Path | None:
    trusted = loaded_trusted_certificate_authorities()
    if not trusted.pem:
        return None
    system_pem = next(
        (path.read_bytes() for path in _SYSTEM_CA_BUNDLE_CANDIDATES if path.is_file()), b""
    )
    combined = scratch / "trusted-certificate-authorities.pem"
    combined.write_bytes(system_pem + b"\n" + trusted.pem.encode("ascii"))
    return combined


def git_environment(home: Path, trusted_certificate_authorities: Path | None = None) -> dict[str, str]:
    """The child's whole environment: nothing inherited but ``PATH``."""
    environment = {
        "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
        "HOME": str(home),
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_CONFIG_GLOBAL": os.devnull,
        "GIT_TERMINAL_PROMPT": "0",
        "GIT_ASKPASS": "/bin/false",
        "SSH_ASKPASS": "/bin/false",
        "GIT_LFS_SKIP_SMUDGE": "1",
        "LC_ALL": "C",
    }
    if trusted_certificate_authorities is not None:
        environment["GIT_SSL_CAINFO"] = str(trusted_certificate_authorities)
    return environment


def validate_git_repository_url(url: str) -> str:
    """The URL as git will receive it, or a refusal naming what is wrong and the fix."""
    if url.startswith("-"):
        raise GitCatalogError(
            f"The repository address {url!r} starts with '-', which git would read as an "
            "option; write the repository's https:// address."
        )
    parts = urlsplit(url)
    if parts.scheme != "https" or not parts.hostname:
        raise GitCatalogError(
            f"The repository address {url!r} is not an https:// address. Catalogs are "
            "fetched over HTTPS only, for example https://10.0.4.12/acme/catalog.git."
        )
    if parts.username is not None or parts.password is not None:
        raise GitCatalogError(
            "The repository address carries a user name or password. Credentials are "
            "never part of a catalog's address: they would be stored and shown with it. "
            "Remove them; a repository that needs sign-in is not supported yet, so make "
            "it readable without sign-in or push the catalog from a local directory."
        )
    return url


def validate_git_ref(ref: str) -> str:
    """A branch, tag or commit as git will receive it, or a refusal."""
    if _GIT_REF_PATTERN.match(ref) is None or ".." in ref or ref.endswith((".lock", "/")):
        raise GitCatalogError(
            f"The git ref {ref!r} is not a branch, tag or commit name: use letters, "
            "digits, '.', '_', '/' and '-', not starting with '-'."
        )
    return ref


def validate_git_subdirectory(subdirectory: str) -> str:
    """A directory inside the repository, relative to its root, or a refusal.

    Written with '/' between its parts, without a leading or trailing '/', and without
    '.' or '..' parts, so it can never name anything outside the repository.
    """
    parts = subdirectory.split("/")
    if (
        len(subdirectory) > _GIT_SUBDIRECTORY_MAX_LENGTH
        or any(_GIT_SUBDIRECTORY_PART_PATTERN.match(part) is None for part in parts)
        or any(part in (".", "..") for part in parts)
    ):
        raise GitCatalogError(
            f"The subdirectory {subdirectory!r} is not a directory inside the repository: "
            "write its path from the repository's root with '/' between the parts, for "
            "example 'nvidia-rtx-pro-6000-blackwell', without a leading or trailing '/' and "
            "without '.' "
            "or '..' (letters, digits, '.', '_' and '-' in each part). Leave it out to "
            "use the whole repository."
        )
    return subdirectory


def repository_path(catalog_path: str, git_subdirectory: str | None) -> str:
    """A path relative to a catalog's root, as a path from its repository's root.

    A catalog reads its repository's ``git_subdirectory`` (or the whole repository),
    and its files are stored and parsed relative to that directory. Everything that
    names a place to a person or a client -- a deploy profile path, a page address, a
    commit's paths -- is the path from the repository's root, the way git and its
    hosting sites write it: one place has one path, whichever directory the catalog
    reads.
    """
    if not git_subdirectory:
        return catalog_path
    return posixpath.join(git_subdirectory, catalog_path) if catalog_path else git_subdirectory


#: The launcher every git call starts through: the shell caps its own address space,
#: then replaces itself with git (``exec``), so git runs under the cap and nothing else
#: runs between the control plane's fork and git.
#:
#: We do not set the cap with ``preexec_fn``: that runs Python in the forked copy of
#: the control plane between fork and exec, where the gRPC threads' state can abort
#: the copy before git starts (exit status -6 and no output, issue #86). Python's
#: documentation calls ``preexec_fn`` unsafe with threads, and its maintainers name
#: this launcher as the replacement (https://github.com/python/cpython/issues/82616).
#: Ruff's PLW1509 refuses ``preexec_fn``.
_GIT_LAUNCHER = (
    f"ulimit -v {GIT_ADDRESS_SPACE_LIMIT_BYTES // 1024} || exit; "
    'command -v "$0" >/dev/null || { echo "$0: git program not installed" >&2; exit 127; }; '
    'exec "$0" "$@"'
)

#: What the launcher writes when the git program is missing, so that a "not found"
#: git itself prints is never read as a missing git.
_GIT_NOT_INSTALLED = b"git: git program not installed"

_GIT_MISSING = (
    "The control plane cannot run git, so it cannot fetch git catalogs: the git "
    "program is missing from its image. This is a defect of the image, not of "
    "your catalog; an error report has been generated, so contact support with "
    "its id."
)

#: The launcher's exit status when the git program does not exist.
_COMMAND_NOT_FOUND = 127


async def _run_git(
    arguments: list[str],
    *,
    cwd: Path,
    home: Path,
    timeout_seconds: float,
    what: str,
    trusted_certificate_authorities: Path | None,
    catalog_git_server: CatalogGitServer | None = None,
) -> bytes:
    """One git call; its standard output, or a `GitCatalogError` with git's reason.

    With ``catalog_git_server``, the call reaches the control plane's own catalog git
    server: over its internal http address, with the control plane's token in an
    Authorization header given through the environment, never on the command line."""
    environment = git_environment(home, trusted_certificate_authorities)
    hardening = git_hardening_arguments()
    if catalog_git_server is not None:
        hardening += ["-c", "protocol.http.allow=always"]
        environment.update(
            {
                "GIT_CONFIG_COUNT": "1",
                "GIT_CONFIG_KEY_0": "http.extraHeader",
                "GIT_CONFIG_VALUE_0": f"Authorization: Bearer {catalog_git_server.token}",
            }
        )
    try:
        child = await asyncio.create_subprocess_exec(
            "/bin/sh",
            "-c",
            _GIT_LAUNCHER,
            "git",
            *hardening,
            *arguments,
            cwd=cwd,
            env=environment,
            stdin=asyncio.subprocess.DEVNULL,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
        )
    except FileNotFoundError as exc:
        raise GitCatalogError(_GIT_MISSING) from exc
    try:
        stdout, stderr = await asyncio.wait_for(child.communicate(), timeout=timeout_seconds)
    except TimeoutError as exc:
        child.kill()
        await child.wait()
        raise GitCatalogError(
            f"git did not finish {what} within {timeout_seconds:.0f} seconds and was "
            "stopped. Check that the repository's host answers from the control plane's "
            "network, or raise CATALOG_GIT_TIMEOUT_SECONDS for a very large repository, "
            "then check the catalog for updates again."
        ) from exc
    if child.returncode == _COMMAND_NOT_FOUND and _GIT_NOT_INSTALLED in stderr:
        raise GitCatalogError(_GIT_MISSING)
    if child.returncode != 0:
        raise GitCatalogError(_git_failure_reason(what, child.returncode, stderr))
    return stdout


def _git_failure_reason(what: str, returncode: int | None, stderr: bytes) -> str:
    """git's refusal in operator terms, with git's own words kept (credentials removed)."""
    text = stderr[-_STDERR_LIMIT_BYTES:].decode("utf-8", errors="replace").strip()
    said = redact_text(text) or f"git exited with status {returncode} and said nothing"
    lowered = text.lower()
    if (
        "terminal prompts disabled" in lowered
        or "could not read username" in lowered
        or "authentication failed" in lowered
        # git's own words for an HTTP status, never the bare digits: the message carries
        # the repository's address, whose port or path can hold "401" or "403".
        or "returned error: 401" in lowered
        or "returned error: 403" in lowered
    ):
        return (
            f"The repository asked for sign-in while {what}, which catalogs do not "
            f"support yet. Make the repository readable without sign-in. git said: {said}"
        )
    if (
        "not found" in lowered
        or "returned error: 404" in lowered
        or "does not appear to be a git repository" in lowered
    ):
        return (
            f"The repository was not found while {what}. Check the repository address "
            f"under Configuration → Catalogs. git said: {said}"
        )
    if "certificate" in lowered or "ssl" in lowered:
        return (
            f"The repository's server presented a certificate the control plane does not "
            f"trust while {what}. If the server uses a private certificate authority, copy "
            f"that authority's PEM file into {OPERATOR_FOLDER} on the control plane's "
            "machine, then run sudo onprem-ai-ctl restart: the control "
            "plane trusts the file from its next start. "
            f"git said: {said}"
        )
    if "could not resolve host" in lowered or "failed to connect" in lowered:
        return (
            f"The control plane could not reach the repository's host while {what}. "
            "Check that the host answers from the control plane's network. "
            f"git said: {said}"
        )
    if "redirect" in lowered or re.search(r"returned error: 30[1278]", lowered):
        return (
            f"The repository's host answered with a redirect while {what}, which "
            "catalogs do not follow: a redirect could lead to a host the deployment "
            "does not allow. Register the address the redirect points to instead. "
            f"git said: {said}"
        )
    return f"git could not finish {what} (exit status {returncode}). git said: {said}"


async def resolve_git_commit(
    url: str,
    ref: str,
    *,
    timeout_seconds: float,
    catalog_git_server: CatalogGitServer | None = None,
) -> str:
    """The commit a branch, tag or commit names in the repository now: ``url``, or the
    control plane's own ``catalog_git_server`` when one is named.

    A ref that is already a full commit SHA is that commit, and no network is used.
    """
    if catalog_git_server is None:
        validate_git_repository_url(url)
    else:
        url = catalog_git_server.repository_url
    validate_git_ref(ref)
    if GIT_COMMIT_PATTERN.match(ref):
        return ref
    nothing_pushed = (
        f"Nothing was pushed to this catalog's branch {ref!r} yet. Push a commit to it "
        "with git: the clone command is in the catalog's Edit dialog under "
        "Configuration → Catalogs."
    )
    with tempfile.TemporaryDirectory(prefix="catalog-git-") as scratch:
        try:
            stdout = await _run_git(
                ["ls-remote", "--", url, ref, f"refs/tags/{ref}^{{}}"],
                cwd=Path(scratch),
                home=Path(scratch),
                timeout_seconds=timeout_seconds,
                what=f"looking up {ref!r} in the repository",
                trusted_certificate_authorities=await _trusted_certificate_authorities(Path(scratch)),
                catalog_git_server=catalog_git_server,
            )
        except GitCatalogError as error:
            # The catalog git server makes a catalog's repository at its first push.
            if catalog_git_server is not None and "not found" in str(error):
                raise GitCatalogError(nothing_pushed) from error
            raise
    commits: dict[str, str] = {}
    for line in stdout.decode("utf-8", errors="replace").splitlines():
        commit, _, name = line.partition("\t")
        if GIT_COMMIT_PATTERN.match(commit):
            commits[name] = commit
    # A peeled annotated tag names the commit itself; prefer it over the tag object.
    for name in (f"refs/tags/{ref}^{{}}", f"refs/heads/{ref}", f"refs/tags/{ref}", ref):
        if name in commits:
            return commits[name]
    if commits:
        return next(iter(commits.values()))
    if catalog_git_server is not None:
        raise GitCatalogError(nothing_pushed)
    raise GitCatalogError(
        f"The repository has no branch or tag named {ref!r}. Check the catalog's git ref "
        "under Configuration → Catalogs; a commit is written as its full 40-character SHA."
    )


async def fetch_git_commit_files(
    url: str,
    commit: str,
    *,
    timeout_seconds: float,
    max_file_count: int,
    max_file_bytes: int,
    max_total_bytes: int,
    subdirectory: str | None = None,
    catalog_git_server: CatalogGitServer | None = None,
) -> dict[str, bytes]:
    """Every file of one commit, path -> bytes, without the repository's history: of
    ``url``, or of the control plane's own ``catalog_git_server`` when one is named.

    With ``subdirectory``, only the files below that directory, with paths relative to
    it: the directory is the catalog's root, and the rest of the repository is not
    catalog content. A subdirectory the commit does not hold is refused.

    The working copy lives in a temporary directory deleted on every outcome; nothing
    stays on the control-plane backend instance. The bounds are checked from the file
    sizes before a byte is read into this process. Symbolic links and files git marks
    as anything but regular are not catalog content and are refused.
    """
    if catalog_git_server is None:
        validate_git_repository_url(url)
    else:
        url = catalog_git_server.repository_url
    if subdirectory is not None:
        validate_git_subdirectory(subdirectory)
    if GIT_COMMIT_PATTERN.match(commit) is None:
        raise GitCatalogError(f"{commit!r} is not a full 40-character commit SHA.")
    scratch = Path(tempfile.mkdtemp(prefix="catalog-git-"))
    try:
        checkout = scratch / "checkout"
        checkout.mkdir()
        home = scratch / "home"
        home.mkdir()
        trusted = await _trusted_certificate_authorities(scratch)
        for arguments, what in (
            (["init", "--quiet", "--", str(checkout)], "preparing the fetch"),
            (["-C", str(checkout), "fetch", "--quiet", "--depth", "1", "--no-tags",
              "--", url, commit], f"fetching commit {commit}"),
        ):
            await _run_git(
                arguments,
                cwd=scratch,
                home=home,
                timeout_seconds=timeout_seconds,
                what=what,
                trusted_certificate_authorities=trusted,
                catalog_git_server=catalog_git_server,
            )
        # Every entry of the commit's tree with its mode, before anything is written:
        # a symbolic link (120000) or a submodule (160000) is not catalog content, and
        # a checkout would turn the first into a file or follow it.
        tree = await _run_git(
            ["-C", str(checkout), "ls-tree", "-r", "-z", "--full-tree", commit],
            cwd=scratch,
            home=home,
            timeout_seconds=timeout_seconds,
            what=f"listing commit {commit}",
            trusted_certificate_authorities=trusted,
        )
        for entry in tree.split(b"\0"):
            if not entry:
                continue
            mode, _, rest = entry.partition(b" ")
            path = rest.partition(b"\t")[2].decode("utf-8", errors="replace")
            if subdirectory is not None and not _inside_or_above(path, subdirectory):
                # Outside the catalog's root: not catalog content. A link at the root
                # or above it is checked, since it would lead the root elsewhere.
                continue
            if mode == b"120000":
                raise GitCatalogError(
                    f"The catalog holds a symbolic link, {path}; a catalog's files are "
                    "regular files. Replace the link with the file it points to."
                )
            if mode == b"160000":
                raise GitCatalogError(
                    f"The catalog holds a git submodule, {path}; a catalog's content lives "
                    "in its own repository. Copy the submodule's files in instead."
                )
        await _run_git(
            ["-C", str(checkout), "checkout", "--quiet", "--detach", commit],
            cwd=scratch,
            home=home,
            timeout_seconds=timeout_seconds,
            what=f"checking out commit {commit}",
            trusted_certificate_authorities=trusted,
        )
        catalog_root = checkout
        if subdirectory is not None:
            catalog_root = checkout / subdirectory
            if not await asyncio.to_thread(_is_directory_inside, catalog_root, checkout):
                raise GitCatalogError(
                    f"Commit {commit} has no directory {subdirectory!r}. Check the "
                    "catalog's subdirectory under Configuration → Catalogs: it is the "
                    "path from the repository's root, for example 'nvidia-rtx-pro-6000-blackwell'."
                )
        return await asyncio.to_thread(
            _read_checkout, catalog_root, max_file_count, max_file_bytes, max_total_bytes
        )
    finally:
        await asyncio.to_thread(shutil.rmtree, scratch, True)


def _inside_or_above(path: str, subdirectory: str) -> bool:
    """Whether a repository path lies below the subdirectory, is it, or is above it."""
    return (
        path == subdirectory
        or path.startswith(f"{subdirectory}/")
        or subdirectory.startswith(f"{path}/")
    )


def _is_directory_inside(directory: Path, checkout: Path) -> bool:
    """Whether the directory exists as a real directory within the checkout; runs in a
    worker thread (real disk reads)."""
    return directory.is_dir() and directory.resolve().is_relative_to(checkout.resolve())


def _read_checkout(
    checkout: Path, max_file_count: int, max_file_bytes: int, max_total_bytes: int
) -> dict[str, bytes]:
    """The checked-out files, bounded; runs in a worker thread (real disk reads)."""
    paths: list[Path] = []
    for path in sorted(checkout.rglob("*")):
        relative = path.relative_to(checkout)
        if relative.parts[0] == ".git":
            continue
        if path.is_symlink():
            raise GitCatalogError(
                f"The catalog holds a symbolic link, {relative.as_posix()}; a catalog's "
                "files are regular files. Replace the link with the file it points to."
            )
        if path.is_file():
            paths.append(path)
    if len(paths) > max_file_count:
        raise GitCatalogError(
            f"The commit holds {len(paths)} files, more than the {max_file_count} the "
            "control plane imports from one catalog; split the catalog or remove content."
        )
    sizes = {path: path.stat().st_size for path in paths}
    for path, size in sizes.items():
        if size > max_file_bytes:
            raise GitCatalogError(
                f"The file {path.relative_to(checkout).as_posix()} is {size} bytes, more "
                f"than the {max_file_bytes} the control plane imports from one catalog "
                "file; split or trim it."
            )
    total = sum(sizes.values())
    if total > max_total_bytes:
        raise GitCatalogError(
            f"The commit's files total {total} bytes, more than the {max_total_bytes} the "
            "control plane imports from one catalog; split the catalog or remove content."
        )
    return {path.relative_to(checkout).as_posix(): path.read_bytes() for path in paths}


__all__ = [
    "GIT_COMMIT_PATTERN",
    "GitCatalogError",
    "fetch_git_commit_files",
    "git_environment",
    "git_hardening_arguments",
    "resolve_git_commit",
    "validate_git_ref",
    "validate_git_repository_url",
    "repository_path",
    "validate_git_subdirectory",
]
