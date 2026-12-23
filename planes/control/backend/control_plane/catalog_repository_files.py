"""Reading and changing the files of a catalog's own repository on the catalog git server.

Any file of the repository, not only deploy profiles: an agent or an operator adds a new
profile directory, edits a ``compose.yaml``, writes a journal entry. A change is one git
commit on the branch the catalog imports (``imported_branch``), made by the control
plane on behalf of the person or key that asked, and imported at once, so the catalog,
its deploy profile index and its check results follow the commit.

A catalog that follows an upstream refuses changes, as it refuses pushes: the next
fetch from the upstream would overwrite them. Its files are still readable here: they
are the catalog git server's copy of the upstream.

Each change names the commit it was made against (``base_revision``); a change made
against an older commit than the branch holds now is refused, so two editors never
overwrite each other unseen. A scratch clone lives in a temporary directory deleted on
every outcome; nothing stays on the control-plane backend instance.
"""

import asyncio
import base64
import binascii
import posixpath
import shutil
import tempfile
from pathlib import Path

from pydantic import BaseModel, ConfigDict, Field, model_validator

from control_plane.catalog_checksums import CatalogChecksumsError, require_safe_catalog_path
from control_plane.catalog_git import (
    GIT_COMMIT_PATTERN,
    GitCatalogError,
    _run_git,
    catalog_git_repository,
    repository_catalog_id,
    repository_path,
    resolve_git_commit,
)
from control_plane.catalog_repositories import imported_branch
from control_plane.config import settings
from control_plane.models import ModelCatalogRow

#: The largest file the API reads or writes in one request; a profile's files
#: are compose files, markers, notes and small container files.
MAX_REPOSITORY_FILE_BYTES = 1 << 20
#: The most files one change may set or delete.
MAX_FILES_PER_CHANGE = 200
#: A commit message's longest form.
MAX_COMMIT_MESSAGE_LENGTH = 2000

UPSTREAM_CHANGE_REFUSED_REASON = (
    "This catalog follows an upstream repository, so its files cannot be changed here: "
    "the next fetch from the upstream would overwrite the change. Change them in the "
    "upstream repository, or duplicate the deploy profile into a catalog without an "
    "upstream and change it there."
)


class RepositoryFileChangeError(Exception):
    """A change cannot be made; the message is the complete reason and the next step."""


class RepositoryFileConflictError(RepositoryFileChangeError):
    """The branch moved since the change's base revision."""


class RepositoryFileEntry(BaseModel):
    """One file of the repository at one commit."""

    model_config = ConfigDict(extra="forbid", strict=True)

    path: str = Field(description="The file's path from the repository's root, '/' between parts.")
    size_bytes: int


class RepositoryDirectoryCopy(BaseModel):
    """One directory a change copies in from a commit of a catalog's repository (the
    same catalog or another one), byte for byte, file modes included."""

    model_config = ConfigDict(extra="forbid", strict=True)

    #: The catalog whose repository holds the source (a draft's is its parent's).
    source_model_catalog_id: str
    source_revision: str
    source_directory: str
    target_directory: str


class RepositoryFileWrite(BaseModel):
    """One file a change sets: created when it does not exist, replaced when it does."""

    model_config = ConfigDict(extra="forbid", strict=True)

    path: str = Field(
        min_length=1,
        max_length=1024,
        description=(
            "The file's path from the repository's root, '/' between parts, such as "
            "'nvidia-rtx-pro-6000-blackwell/my-model/compose.yaml'. Directories are made as needed."
        ),
    )
    content: str | None = Field(
        default=None,
        description=(
            f"The file's whole new content as UTF-8 text, at most {MAX_REPOSITORY_FILE_BYTES} "
            "bytes. A binary file is sent in content_base64 instead: exactly one of the two."
        ),
    )
    content_base64: str | None = Field(
        default=None,
        description=(
            "The whole new content of a binary file (a logo, a sample audio file), its bytes "
            f"base64-encoded, at most {MAX_REPOSITORY_FILE_BYTES} bytes before the encoding."
        ),
    )

    @model_validator(mode="after")
    def _one_content(self) -> "RepositoryFileWrite":
        if (self.content is None) == (self.content_base64 is None):
            raise ValueError(
                f"send the content of {self.path!r} once: a text file in content, a binary file "
                "in content_base64"
            )
        return self

    def content_bytes(self) -> bytes:
        """The bytes to write, or a ``RepositoryFileChangeError`` when they are not base64."""
        if self.content is not None:
            return self.content.encode("utf-8")
        try:
            return base64.b64decode(self.content_base64 or "", validate=True)
        except binascii.Error as error:
            raise RepositoryFileChangeError(
                f"The content_base64 of {self.path!r} is not base64 ({error}); encode the "
                "file's bytes, without line breaks."
            ) from error


def validate_repository_path(path: str) -> str:
    """A path inside the repository, or a ``RepositoryFileChangeError`` naming why not."""
    try:
        require_safe_catalog_path(path, context="The change")
    except CatalogChecksumsError as error:
        raise RepositoryFileChangeError(str(error)) from error
    if path == ".git" or path.startswith(".git/"):
        raise RepositoryFileChangeError(f"The path {path!r} is inside git's own directory, which no change may touch.")
    return path


def refuse_a_change_to_a_followed_catalog(registry_row: ModelCatalogRow) -> None:
    if registry_row.source_location is not None:
        raise RepositoryFileChangeError(UPSTREAM_CHANGE_REFUSED_REASON)


async def current_branch_commit(registry_row: ModelCatalogRow) -> str | None:
    """The commit the catalog's imported branch holds now; None when nothing was pushed
    to it yet."""
    try:
        return await resolve_git_commit(
            "",
            imported_branch(registry_row),
            timeout_seconds=settings.catalog_git_timeout_seconds,
            catalog_git_server=catalog_git_repository(repository_catalog_id(registry_row)),
        )
    except GitCatalogError as error:
        if "Nothing was pushed to this catalog's branch" in str(error):
            return None
        raise


class _Scratch:
    """A temporary bare-less clone of one commit, deleted on exit."""

    def __init__(self, registry_row: ModelCatalogRow) -> None:
        self.registry_row = registry_row
        self.own = catalog_git_repository(repository_catalog_id(registry_row))
        self.timeout = settings.catalog_git_timeout_seconds

    async def __aenter__(self) -> "_Scratch":
        self.root = Path(tempfile.mkdtemp(prefix="catalog-files-"))
        self.home = self.root / "home"
        self.home.mkdir()
        self.work = self.root / "work"
        await self.git(["init", "--quiet", "--initial-branch", imported_branch(self.registry_row), "--", str(self.work)], "preparing the change", cwd=self.root)
        return self

    async def __aexit__(self, *_exc_info: object) -> None:
        await asyncio.to_thread(shutil.rmtree, self.root, True)

    async def git(self, arguments: list[str], what: str, *, cwd: Path | None = None, remote: bool = False) -> bytes:
        return await _run_git(
            arguments,
            cwd=cwd or self.work,
            home=self.home,
            timeout_seconds=self.timeout,
            what=what,
            trusted_certificate_authorities=None,
            catalog_git_server=self.own if remote else None,
        )

    async def fetch(self, commit: str) -> None:
        await self.git(
            ["fetch", "--quiet", "--depth", "1", "--no-tags", "--", self.own.repository_url, commit],
            f"fetching commit {commit}",
            remote=True,
        )

    async def fetch_history(self, commit: str) -> None:
        """Every commit ``commit`` descends from, with its trees and without file
        contents: what ``git log`` on a path and an ancestry question need."""
        await self.git(
            ["fetch", "--quiet", "--filter=blob:none", "--no-tags", "--", self.own.repository_url, commit],
            f"fetching the history of commit {commit}",
            remote=True,
        )


async def list_repository_files(registry_row: ModelCatalogRow, commit: str) -> list[RepositoryFileEntry]:
    """Every regular file of the repository at ``commit``, with its size."""
    async with _Scratch(registry_row) as scratch:
        await scratch.fetch(commit)
        listing = await scratch.git(["ls-tree", "-r", "-z", "--long", "--full-tree", commit], f"listing commit {commit}")
    entries: list[RepositoryFileEntry] = []
    for entry in listing.split(b"\0"):
        if not entry:
            continue
        meta, _, path = entry.partition(b"\t")
        mode, _kind, _object, size = meta.split()
        if mode not in (b"100644", b"100755"):
            continue
        entries.append(RepositoryFileEntry(path=path.decode("utf-8", errors="replace"), size_bytes=int(size)))
    return sorted(entries, key=lambda entry: entry.path)


async def read_repository_file(registry_row: ModelCatalogRow, commit: str, path: str) -> bytes:
    """One file of the repository at ``commit``, byte for byte."""
    validate_repository_path(path)
    async with _Scratch(registry_row) as scratch:
        await scratch.fetch(commit)
        try:
            size = int((await scratch.git(["cat-file", "-s", f"{commit}:{path}"], f"reading {path!r}")).strip())
        except GitCatalogError as error:
            raise RepositoryFileChangeError(
                f"The repository holds no file {path!r} at commit {commit}. List the files "
                "with list-files to see what it holds."
            ) from error
        if size > MAX_REPOSITORY_FILE_BYTES:
            raise RepositoryFileChangeError(
                f"The file {path!r} has {size} bytes, more than the {MAX_REPOSITORY_FILE_BYTES} "
                "bytes read-file answers. Clone the repository with git to read it."
            )
        return await scratch.git(["cat-file", "blob", f"{commit}:{path}"], f"reading {path!r}")


async def read_repository_directory(
    registry_row: ModelCatalogRow, commit: str, directory: str, *, max_total_bytes: int
) -> dict[str, bytes]:
    """Every regular file under ``directory`` (a path from the repository's root) at
    ``commit``, by its path relative to the directory.

    Raises ``RepositoryFileChangeError`` with the reason when the repository holds no
    such commit or no such directory at it, and when the files hold more than
    ``max_total_bytes`` together: the sizes are read from the tree before any content.
    """
    validate_repository_path(directory)
    prefix = f"{directory}/"
    async with _Scratch(registry_row) as scratch:
        try:
            await scratch.fetch(commit)
        except GitCatalogError as error:
            raise RepositoryFileChangeError(
                f"Commit {commit} could not be read from the catalog's repository: {error}"
            ) from error
        listing = await scratch.git(
            ["ls-tree", "-r", "-z", "--long", "--full-tree", commit, "--", prefix],
            f"listing {directory!r} at commit {commit}",
        )
        objects: dict[str, tuple[bytes, int]] = {}
        for entry in listing.split(b"\0"):
            if not entry:
                continue
            meta, _, path = entry.partition(b"\t")
            mode, _kind, object_id, size = meta.split()
            if mode not in (b"100644", b"100755"):
                continue
            objects[path.decode("utf-8", errors="replace")[len(prefix) :]] = (object_id, int(size))
        if not objects:
            raise RepositoryFileChangeError(
                f"The repository holds no directory {directory!r} at commit {commit}: the "
                "directory was added by a later commit, or removed by an earlier one."
            )
        total = sum(size for _object_id, size in objects.values())
        if total > max_total_bytes:
            raise RepositoryFileChangeError(
                f"The directory {directory!r} at commit {commit} holds {total} bytes, more "
                f"than the {max_total_bytes} read of one directory; keep large files out of it."
            )
        return {
            path: await scratch.git(["cat-file", "blob", object_id.decode()], f"reading {path!r}")
            for path, (object_id, _size) in sorted(objects.items())
        }


async def commit_repository_change(
    registry_row: ModelCatalogRow,
    *,
    base_revision: str | None,
    writes: list[RepositoryFileWrite],
    deletes: list[str],
    message: str,
    copies: list[RepositoryDirectoryCopy] | None = None,
    author_name: str,
    author_email: str,
) -> str:
    """Make one commit on the catalog's imported branch that copies in ``copies``, sets
    ``writes`` and removes ``deletes`` (a path naming a directory removes everything
    under it), pushed to the catalog git server. ``base_revision`` is the commit the change was made against;
    None for the first commit of an empty repository. Returns the new commit."""
    refuse_a_change_to_a_followed_catalog(registry_row)
    copies = copies or []
    if not writes and not deletes and not copies:
        raise RepositoryFileChangeError("The change sets and deletes no file; name at least one.")
    if len(writes) + len(deletes) > MAX_FILES_PER_CHANGE:
        raise RepositoryFileChangeError(
            f"The change names {len(writes) + len(deletes)} files, more than the "
            f"{MAX_FILES_PER_CHANGE} one change may; split it into several."
        )
    if not message.strip() or len(message) > MAX_COMMIT_MESSAGE_LENGTH:
        raise RepositoryFileChangeError(
            f"The commit message must say what the change does, in 1 to {MAX_COMMIT_MESSAGE_LENGTH} characters."
        )
    contents: dict[str, bytes] = {}
    for write in writes:
        validate_repository_path(write.path)
        contents[write.path] = write.content_bytes()
        if len(contents[write.path]) > MAX_REPOSITORY_FILE_BYTES:
            raise RepositoryFileChangeError(
                f"The file {write.path!r} would have more than {MAX_REPOSITORY_FILE_BYTES} bytes; "
                "keep large files out of the catalog, or push them with git."
            )
    for path in deletes:
        validate_repository_path(path.rstrip("/"))
    written = {write.path for write in writes}
    if len(written) != len(writes) or written & {path.rstrip("/") for path in deletes}:
        raise RepositoryFileChangeError("The change names a path twice; name each path once.")
    if base_revision is not None and GIT_COMMIT_PATTERN.match(base_revision) is None:
        raise RepositoryFileChangeError(f"{base_revision!r} is not a full 40-character commit SHA.")

    current = await current_branch_commit(registry_row)
    if current != base_revision:
        raise RepositoryFileConflictError(
            f"The catalog's branch {imported_branch(registry_row)!r} moved since the change "
            f"was made: it holds {current or 'no commit'} now, the change was made against "
            f"{base_revision or 'an empty repository'}. Read the files again, make the change "
            "on the current content, and save again."
        )
    branch = imported_branch(registry_row)
    async with _Scratch(registry_row) as scratch:
        if current is not None:
            await scratch.fetch(current)
            await scratch.git(["checkout", "--quiet", "-B", branch, current], "checking out the branch")
        for copy in copies:
            validate_repository_path(copy.target_directory)
            if (scratch.work / copy.target_directory).exists():
                raise RepositoryFileChangeError(
                    f"The catalog already holds {copy.target_directory!r}; name a directory "
                    "that does not exist yet."
                )
            source = catalog_git_repository(copy.source_model_catalog_id)
            await _run_git(
                ["fetch", "--quiet", "--depth", "1", "--no-tags", "--", source.repository_url, copy.source_revision],
                cwd=scratch.work,
                home=scratch.home,
                timeout_seconds=scratch.timeout,
                what=f"fetching commit {copy.source_revision} of the profile to copy",
                trusted_certificate_authorities=None,
                catalog_git_server=source,
            )
            try:
                await scratch.git(
                    ["read-tree", f"--prefix={copy.target_directory}/", f"{copy.source_revision}:{copy.source_directory}"],
                    f"copying {copy.source_directory!r}",
                )
            except GitCatalogError as error:
                raise RepositoryFileChangeError(
                    f"The directory {copy.source_directory!r} is not in commit "
                    f"{copy.source_revision} of the source catalog."
                ) from error
        for path in deletes:
            target = path.rstrip("/")
            if not (scratch.work / target).exists():
                raise RepositoryFileChangeError(
                    f"The repository holds no file or directory {target!r} to delete."
                )
            await scratch.git(["rm", "-r", "--quiet", "--", target], f"deleting {target!r}")
        for write in writes:
            target = scratch.work / write.path
            await asyncio.to_thread(_write_file, target, contents[write.path])
            await scratch.git(["add", "--", write.path], f"adding {write.path!r}")
        status = await scratch.git(["diff", "--cached", "--name-only"], "comparing the change")
        if not status.strip():
            raise RepositoryFileChangeError(
                "The change leaves every file as it is: nothing to commit."
            )
        identity = [
            "-c", f"user.name={author_name}",
            "-c", f"user.email={author_email}",
        ]
        await scratch.git([*identity, "commit", "--quiet", "--no-verify", "-m", message], "making the commit")
        new_commit = (await scratch.git(["rev-parse", "HEAD"], "reading the new commit")).decode().strip()
        # Never forced: a branch that moved meanwhile refuses the push, the same
        # conflict as above, found by the catalog git server.
        try:
            await scratch.git(
                ["push", "--quiet", "--", scratch.own.repository_url, f"HEAD:refs/heads/{branch}"],
                "saving the commit to the catalog's repository",
                remote=True,
            )
        except GitCatalogError as error:
            if "rejected" in str(error) or "non-fast-forward" in str(error) or "fetch first" in str(error):
                raise RepositoryFileConflictError(
                    f"The catalog's branch {branch!r} moved while the change was being saved. "
                    "Read the files again, make the change on the current content, and save again."
                ) from error
            raise
    return new_commit


def _write_file(target: Path, content: bytes) -> None:
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_bytes(content)


def profile_directory_of(marker_path: str, git_subdirectory: str | None) -> str:
    """A profile's directory as a path from the repository's root: its deploy profile
    path."""
    return repository_path(posixpath.dirname(marker_path), git_subdirectory)
